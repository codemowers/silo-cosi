//go:build integration

package driver

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	cosi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	upstream "sigs.k8s.io/container-object-storage-interface/controller/pkg/reconciler"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var siloBinary = flag.String("silo-binary", "../../.build/server/silo", "Pinned SILO binary for local integration testing")
var envtestAssets = flag.String("envtest-assets", "../../.build/envtest/controller-tools/envtest", "Kubernetes envtest binaries")

func testPassword(t *testing.T) string {
	t.Helper()
	var data [30]byte
	if _, err := rand.Read(data[:]); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(data[:])
}
func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}
func startSILO(t *testing.T) (Config, *corev1.Secret) {
	t.Helper()
	binary, err := filepath.Abs(*siloBinary)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(binary); err != nil {
		t.Fatal("provide -silo-binary pointing to a SILO server binary:", err)
	}
	address, console := freeAddress(t), freeAddress(t)
	dir := t.TempDir()
	log, err := os.Create(filepath.Join(dir, "server.log"))
	if err != nil {
		t.Fatal(err)
	}
	secret := testPassword(t)
	cmd := exec.Command(binary, "server", filepath.Join(dir, "data"), "--address", address, "--console-address", console)
	cmd.Env = append(os.Environ(), "MINIO_ROOT_USER=cosi-integration", "MINIO_ROOT_PASSWORD="+secret, "MINIO_SITE_REGION=eu-tallinn-1", "MINIO_BROWSER=off", "MINIO_UPDATE=off")
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); _ = log.Close() })
	httpClient := &http.Client{Timeout: time.Second}
	waitFor(t, 30*time.Second, func() bool {
		resp, err := httpClient.Get("http://" + address + "/minio/health/ready")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == 200
	})
	return Config{Endpoint: "http://" + address, ClientEndpoint: "http://" + address, Region: "eu-tallinn-1", AdminSecretName: "admin"}, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "admin", Namespace: "silo-cosi-system"}, Data: map[string][]byte{"accessKey": []byte("cosi-integration"), "secretKey": []byte(secret)}}
}
func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("condition did not become true before timeout")
}
func s3Client(t *testing.T, c Config, key, password string) *minio.Client {
	t.Helper()
	s, err := minio.New(strings.TrimPrefix(c.Endpoint, "http://"), &minio.Options{Secure: false, Region: c.Region, Creds: credentials.NewStaticV4(key, password, ""), BucketLookup: minio.BucketLookupPath})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func readObject(ctx context.Context, s *minio.Client, bucket, key string) (string, error) {
	o, err := s.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return "", err
	}
	defer o.Close()
	data, err := io.ReadAll(o)
	return string(data), err
}

func TestSILOIntegration(t *testing.T) {
	ctrl.SetLogger(zap.New())
	c, admin := startSILO(t)
	t.Run("Backend", func(t *testing.T) {
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(admin).Build()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		backend, err := NewFactory(reader, admin.Namespace)(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		uid := "44444444-4444-4444-8444-444444444444"
		otherUID := "55555555-5555-4555-8555-555555555555"
		bucket, other := testBucketName(t, "standard", uid), testBucketName(t, "standard", otherUID)
		for i := 0; i < 2; i++ {
			if err := backend.EnsureBucket(ctx, bucket, uid, false); err != nil {
				t.Fatal(err)
			}
		}
		if err := backend.EnsureBucket(ctx, other, otherUID, false); err != nil {
			t.Fatal(err)
		}
		root := s3Client(t, c, string(admin.Data["accessKey"]), string(admin.Data["secretKey"]))
		for _, b := range []string{bucket, other} {
			if _, err := root.PutObject(ctx, b, "test", strings.NewReader("payload"), 7, minio.PutObjectOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		accessUID := "66666666-6666-4666-8666-666666666666"
		key, password := accountName(accessUID), testPassword(t)
		policy, err := accessPolicy([]grant{{Bucket: bucket, Modes: cosi.BucketAccessModes{ObjectData: cosi.BucketAccessModeReadOnly}}})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if err := backend.EnsureAccess(ctx, key, password, accessUID, policy); err != nil {
				t.Fatal(err)
			}
		}
		app := s3Client(t, c, key, password)
		if body, err := readObject(ctx, app, bucket, "test"); err != nil || body != "payload" {
			t.Fatal("reader cannot read", err)
		}
		if _, err := app.PutObject(ctx, bucket, "forbidden", strings.NewReader("x"), 1, minio.PutObjectOptions{}); minio.ToErrorResponse(err).Code != "AccessDenied" {
			t.Fatal("read-only key can write or unexpected error", err)
		}
		if _, err := readObject(ctx, app, other, "test"); minio.ToErrorResponse(err).Code != "AccessDenied" {
			t.Fatal("key can read another bucket or unexpected error", err)
		}
		if err := app.MakeBucket(ctx, "unauthorized-bucket", minio.MakeBucketOptions{Region: c.Region}); minio.ToErrorResponse(err).Code != "AccessDenied" {
			t.Fatal("key can administer buckets or unexpected error", err)
		}
		if err := backend.EnsureAccess(ctx, key, password, "wrong-owner", policy); err == nil {
			t.Fatal("different owner can update account")
		}
		if err := backend.RevokeAccess(ctx, key, "wrong-owner"); err == nil {
			t.Fatal("different owner can revoke account")
		}
		writerUID := "77777777-7777-4777-8777-777777777777"
		writerKey, writerPassword := accountName(writerUID), testPassword(t)
		writePolicy, _ := accessPolicy([]grant{{Bucket: bucket, Modes: cosi.BucketAccessModes{ObjectData: cosi.BucketAccessModeWriteOnly}}})
		if err := backend.EnsureAccess(ctx, writerKey, writerPassword, writerUID, writePolicy); err != nil {
			t.Fatal(err)
		}
		writer := s3Client(t, c, writerKey, writerPassword)
		if _, err := writer.PutObject(ctx, bucket, "written", strings.NewReader("ok"), 2, minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := readObject(ctx, writer, bucket, "test"); minio.ToErrorResponse(err).Code != "AccessDenied" {
			t.Fatal("write-only key can read", err)
		}
		if err := backend.RevokeAccess(ctx, key, accessUID); err != nil {
			t.Fatal(err)
		}
		if err := backend.RevokeAccess(ctx, key, accessUID); err != nil {
			t.Fatal("revoke is not idempotent", err)
		}
		if _, err := readObject(ctx, app, bucket, "test"); err == nil {
			t.Fatal("revoked key still works")
		}
		if _, err := writer.PutObject(ctx, bucket, "written", strings.NewReader("ok"), 2, minio.PutObjectOptions{}); err != nil {
			t.Fatal("revoking reader affected writer", err)
		}
		if err := backend.DeleteBucket(ctx, bucket, uid); minio.ToErrorResponse(err).Code != "BucketNotEmpty" {
			t.Fatal("nonempty bucket was deleted or unexpected error", err)
		}
		if err := backend.RevokeAccess(ctx, writerKey, writerUID); err != nil {
			t.Fatal(err)
		}
		for _, entry := range [][2]string{{bucket, "test"}, {bucket, "written"}, {other, "test"}} {
			if err := root.RemoveObject(ctx, entry[0], entry[1], minio.RemoveObjectOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := backend.DeleteBucket(ctx, bucket, uid); err != nil {
			t.Fatal(err)
		}
		if err := backend.DeleteBucket(ctx, bucket, uid); err != nil {
			t.Fatal("delete is not idempotent", err)
		}
		if err := backend.DeleteBucket(ctx, other, otherUID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("Kubernetes", func(t *testing.T) { testKubernetes(t, c, admin) })
}

func testKubernetes(t *testing.T, c Config, admin *corev1.Secret) {
	assets, err := filepath.Abs(*envtestAssets)
	if err != nil {
		t.Fatal(err)
	}
	crds, err := filepath.Abs("../../chart/charts/cosi-crds/crds")
	if err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets, CRDDirectoryPaths: []string{crds}, ErrorIfCRDPathMissing: true}
	kubeconfig, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = cosi.AddToScheme(scheme)
	mgr, err := ctrl.NewManager(kubeconfig, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0", Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, setup := range []func(ctrl.Manager) error{
		(&upstream.BucketClaimReconciler{Client: mgr.GetClient(), Scheme: scheme}).SetupWithManager,
		(&upstream.BucketAccessReconciler{Client: mgr.GetClient(), Scheme: scheme}).SetupWithManager,
		(&BucketReconciler{Client: mgr.GetClient(), Factory: NewFactory(mgr.GetAPIReader(), admin.Namespace)}).SetupWithManager,
		(&AccessReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Factory: NewFactory(mgr.GetAPIReader(), admin.Namespace), Namespace: admin.Namespace}).SetupWithManager,
	} {
		if err := setup(mgr); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	k, err := client.New(kubeconfig, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{admin.Namespace, "app"} {
		if err := k.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	adminCopy := admin.DeepCopy()
	adminCopy.ResourceVersion = ""
	adminCopy.UID = ""
	// Reuse a pre-existing server Secret with installation-specific key names.
	adminCopy.Data = map[string][]byte{"S3_ACCESS_KEY": admin.Data["accessKey"], "S3_SECRET_KEY": admin.Data["secretKey"]}
	if err := k.Create(ctx, adminCopy); err != nil {
		t.Fatal(err)
	}
	class := &cosi.BucketClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}, Spec: cosi.BucketClassSpec{DriverName: Name, DeletionPolicy: cosi.BucketDeletionPolicyDelete, Parameters: map[string]string{"endpoint": c.Endpoint, "region": c.Region, "adminSecretName": c.AdminSecretName, "adminAccessKeyKey": "S3_ACCESS_KEY", "adminSecretKeyKey": "S3_SECRET_KEY"}}}
	if err := k.Create(ctx, class); err != nil {
		t.Fatal(err)
	}
	accessClass := &cosi.BucketAccessClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}, Spec: cosi.BucketAccessClassSpec{DriverName: Name, AuthenticationType: cosi.BucketAccessAuthenticationTypeKey}}
	if err := k.Create(ctx, accessClass); err != nil {
		t.Fatal(err)
	}
	claim := &cosi.BucketClaim{ObjectMeta: metav1.ObjectMeta{Name: "uploads", Namespace: "app"}, Spec: cosi.BucketClaimSpec{BucketClassName: "standard", Protocols: []cosi.ObjectProtocol{cosi.ObjectProtocolS3}}}
	if err := k.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	a := &cosi.BucketAccess{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: "app"}, Spec: cosi.BucketAccessSpec{Protocol: cosi.ObjectProtocolS3, BucketAccessClassName: "standard", BucketClaims: []cosi.BucketClaimAccess{{BucketClaimName: claim.Name, AccessSecretName: "uploads-creds", AccessModes: cosi.BucketAccessModes{ObjectData: cosi.BucketAccessModeReadWrite}}}}}
	if err := k.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 60*time.Second, func() bool {
		if err := k.Get(ctx, client.ObjectKeyFromObject(a), a); err != nil {
			return false
		}
		return ready(a.Status.ReadyToUse)
	})
	var output corev1.Secret
	if err := k.Get(ctx, types.NamespacedName{Namespace: "app", Name: "uploads-creds"}, &output); err != nil {
		t.Fatal(err)
	}
	app := s3Client(t, c, string(output.Data["AWS_ACCESS_KEY_ID"]), string(output.Data["AWS_SECRET_ACCESS_KEY"]))
	name := string(output.Data["BUCKET_NAME"])
	if err := k.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
		t.Fatal(err)
	}
	if name != "standard-"+string(claim.UID) {
		t.Fatalf("bucket name %q does not reuse claim UUID %s", name, claim.UID)
	}
	if _, err := app.PutObject(ctx, name, "test", strings.NewReader("payload"), 7, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if body, err := readObject(ctx, app, name, "test"); err != nil || body != "payload" {
		t.Fatal("provisioned credentials failed", err)
	}
	// Platform classes may disappear; already provisioned resources must still clean up.
	if err := k.Delete(ctx, class); err != nil {
		t.Fatal(err)
	}
	if err := k.Delete(ctx, accessClass); err != nil {
		t.Fatal(err)
	}
	if err := k.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, func() bool {
		return apierrors.IsNotFound(k.Get(ctx, client.ObjectKeyFromObject(a), &cosi.BucketAccess{}))
	})
	if _, err := readObject(ctx, app, name, "test"); err == nil {
		t.Fatal("deleted access still authenticates")
	}
	if err := k.Delete(ctx, claim); err != nil {
		t.Fatal(err)
	}
	// Nonempty bucket stays protected. Empty using administrator access, then let retry finish.
	waitFor(t, 10*time.Second, func() bool {
		var b cosi.Bucket
		_ = k.Get(ctx, client.ObjectKey{Name: claim.Status.BoundBucketName}, &b)
		return b.Status.Error != nil
	})
	root := s3Client(t, c, string(admin.Data["accessKey"]), string(admin.Data["secretKey"]))
	if err := root.RemoveObject(ctx, name, "test", minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 60*time.Second, func() bool {
		return apierrors.IsNotFound(k.Get(ctx, client.ObjectKeyFromObject(claim), &cosi.BucketClaim{}))
	})
	if exists, err := root.BucketExists(ctx, name); err != nil || exists {
		t.Fatal("bucket was not deleted", err)
	}
}
