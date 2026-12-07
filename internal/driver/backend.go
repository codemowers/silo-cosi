package driver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	madmin "github.com/minio/madmin-go/v3"
	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/tags"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Backend interface {
	EnsureBucket(context.Context, string, string, bool) error
	DeleteBucket(context.Context, string, string) error
	EnsureAccess(context.Context, string, string, string, []byte) error
	RevokeAccess(context.Context, string, string) error
}
type Factory func(context.Context, Config) (Backend, error)

// NewFactory uses uncached Secret reads, so credential/CA rotation is picked up on every retry.
// Admin Secrets are confined to the driver's namespace, not chosen by applications.
func NewFactory(reader client.Reader, namespace string) Factory {
	return func(ctx context.Context, c Config) (Backend, error) {
		var secret corev1.Secret
		if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: c.AdminSecretName}, &secret); err != nil {
			return nil, fmt.Errorf("read admin Secret: %w", err)
		}
		accessField, secretField := c.secretKeys()
		access, password := string(secret.Data[accessField]), string(secret.Data[secretField])
		if access == "" || password == "" {
			return nil, fmt.Errorf("admin Secret requires keys %q and %q", accessField, secretField)
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.ResponseHeaderTimeout = 30 * time.Second
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		if pem := secret.Data["ca.crt"]; len(pem) != 0 {
			pool, err := x509.SystemCertPool()
			if err != nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("admin Secret ca.crt contains no CA certificates")
			}
			transport.TLSClientConfig.RootCAs = pool
		}
		u, err := url.Parse(c.Endpoint)
		if err != nil {
			return nil, err
		}
		s3, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(access, password, ""), Secure: u.Scheme == "https", Region: c.Region, BucketLookup: minio.BucketLookupPath, Transport: transport})
		if err != nil {
			return nil, err
		}
		admin, err := madmin.New(u.Host, access, password, u.Scheme == "https")
		if err != nil {
			return nil, err
		}
		admin.SetCustomTransport(transport)
		return &siloBackend{s3: s3, admin: admin, region: c.Region}, nil
	}
}

type siloBackend struct {
	s3     *minio.Client
	admin  *madmin.AdminClient
	region string
}

const ownerTag = "silo-cosi-owner"

// Dynamic bucket names end with their claim UUID, reserved exclusively for this driver.
// Reusing the exact name after a crash closes the create/status persistence gap.
func (b *siloBackend) EnsureBucket(ctx context.Context, name, uid string, versioning bool) error {
	if err := validateBucketIdentity(name, uid); err != nil {
		return err
	}
	err := b.s3.MakeBucket(ctx, name, minio.MakeBucketOptions{Region: b.region})
	if err != nil && minio.ToErrorResponse(err).Code != "BucketAlreadyOwnedByYou" {
		return err
	}
	t, err := b.s3.GetBucketTagging(ctx, name)
	if err != nil && minio.ToErrorResponse(err).Code != "NoSuchTagSet" {
		return err
	}
	values := map[string]string{}
	if t != nil {
		values = t.ToMap()
	}
	if owner := values[ownerTag]; owner != "" && owner != uid {
		return fmt.Errorf("bucket ownership tag does not match resource UID")
	}
	values[ownerTag] = uid
	t, err = tags.NewTags(values, false)
	if err != nil {
		return err
	}
	if err := b.s3.SetBucketTagging(ctx, name, t); err != nil {
		return err
	}
	if versioning {
		return b.s3.EnableVersioning(ctx, name)
	}
	return nil
}

func (b *siloBackend) DeleteBucket(ctx context.Context, name, uid string) error {
	if err := validateBucketIdentity(name, uid); err != nil {
		return err
	}
	t, err := b.s3.GetBucketTagging(ctx, name)
	if minio.ToErrorResponse(err).Code == "NoSuchBucket" {
		return nil
	}
	if err != nil && minio.ToErrorResponse(err).Code != "NoSuchTagSet" {
		return err
	}
	if t != nil {
		if owner := t.ToMap()[ownerTag]; owner != "" && owner != uid {
			return fmt.Errorf("bucket ownership mismatch")
		}
	}
	// No object/version removal: a non-empty bucket remains protected and retries.
	err = b.s3.RemoveBucket(ctx, name)
	if minio.ToErrorResponse(err).Code == "NoSuchBucket" {
		return nil
	}
	return err
}

func missingAccount(err error) bool {
	response := madmin.ToErrorResponse(err)
	return response.Code == "XMinioAdminNoSuchServiceAccount" || response.Code == "NoSuchServiceAccount" ||
		// SILO maps this specific IAM lookup failure to a shared error code.
		// Do not treat other InvalidIAMCredentials responses as absence.
		(response.Code == "XMinioInvalidIAMCredentials" && strings.HasPrefix(response.Message, "The specified service account is not found"))
}

func (b *siloBackend) EnsureAccess(ctx context.Context, key, secret, uid string, policy []byte) error {
	owner := "silo-cosi/" + uid
	info, err := b.admin.InfoServiceAccount(ctx, key)
	if err == nil {
		if info.Description != owner {
			return fmt.Errorf("service account ownership mismatch")
		}
		return b.admin.UpdateServiceAccount(ctx, key, madmin.UpdateServiceAccountReq{NewPolicy: policy, NewSecretKey: secret, NewStatus: "on"})
	}
	if !missingAccount(err) {
		return fmt.Errorf("inspect service account (%s): %w", madmin.ToErrorResponse(err).Code, err)
	}
	_, err = b.admin.AddServiceAccount(ctx, madmin.AddServiceAccountReq{AccessKey: key, SecretKey: secret, Policy: policy, Name: "cosi-" + digest(uid)[:24], Description: owner})
	return err
}

func (b *siloBackend) RevokeAccess(ctx context.Context, key, uid string) error {
	info, err := b.admin.InfoServiceAccount(ctx, key)
	if missingAccount(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Description != "silo-cosi/"+uid {
		return fmt.Errorf("refusing deletion of service account with different owner")
	}
	err = b.admin.DeleteServiceAccount(ctx, key)
	if missingAccount(err) {
		return nil
	}
	return err
}
