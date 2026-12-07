package driver

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7/pkg/s3utils"
	"k8s.io/apimachinery/pkg/util/validation"
)

const Name = "silo.cosi.codemowers.io"
const finalizer = Name + "/protection"
const bucketClassAnnotation = Name + "/bucket-class"

// Config is copied from immutable Bucket parameters, never from application annotations.
type Config struct {
	Endpoint          string `json:"endpoint"`
	Region            string `json:"region"`
	AdminSecretName   string `json:"adminSecretName"`
	AdminAccessKeyKey string `json:"adminAccessKeyKey,omitempty"`
	AdminSecretKeyKey string `json:"adminSecretKeyKey,omitempty"`
	// ClientEndpoint may differ when the management network is private.
	ClientEndpoint string `json:"clientEndpoint"`
	Versioning     bool   `json:"versioning"`
}

func ParseConfig(params map[string]string) (Config, error) {
	c := Config{Endpoint: params["endpoint"], Region: params["region"], AdminSecretName: params["adminSecretName"], ClientEndpoint: params["clientEndpoint"], AdminAccessKeyKey: params["adminAccessKeyKey"], AdminSecretKeyKey: params["adminSecretKeyKey"]}
	for k := range params {
		switch k {
		case "endpoint", "region", "adminSecretName", "adminAccessKeyKey", "adminSecretKeyKey", "clientEndpoint", "versioning":
		default:
			return c, fmt.Errorf("unknown BucketClass parameter %q", k)
		}
	}
	if c.Region == "" {
		return c, fmt.Errorf("region is required and must match the server's S3 region")
	}
	if c.AdminSecretName == "" {
		return c, fmt.Errorf("adminSecretName is required")
	}
	if c.AdminAccessKeyKey == "" {
		c.AdminAccessKeyKey = "accessKey"
	}
	if c.AdminSecretKeyKey == "" {
		c.AdminSecretKeyKey = "secretKey"
	}
	var err error
	if c.Endpoint, err = endpoint(c.Endpoint); err != nil {
		return c, err
	}
	if c.ClientEndpoint == "" {
		c.ClientEndpoint = c.Endpoint
	}
	if c.ClientEndpoint, err = endpoint(c.ClientEndpoint); err != nil {
		return c, err
	}
	if v, ok := params["versioning"]; ok {
		c.Versioning, err = strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("versioning must be a boolean")
		}
	}
	return c, nil
}

func endpoint(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("endpoint must be an http(s) URL without credentials, path, query or fragment")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

func digest(s string) string      { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:16]) }
func stateName(uid string) string { return "silo-cosi-access-" + digest(uid) }

var validClaimUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func bucketName(class, claimUID string) (string, error) {
	if len(validation.IsDNS1123Subdomain(class)) != 0 {
		return "", fmt.Errorf("a valid BucketClass name is required")
	}
	prefix := strings.ReplaceAll(class, ".", "-")
	// S3 allows 63 characters; leave 37 for '-' and the unmodified claim UUID.
	if len(prefix) > 26 {
		prefix = prefix[:26]
	}
	prefix = strings.TrimRight(prefix, "-")
	name := prefix + "-" + claimUID
	return name, validateBucketIdentity(name, claimUID)
}

func validateBucketIdentity(name, claimUID string) error {
	if !validClaimUID.MatchString(claimUID) || !strings.HasSuffix(name, "-"+claimUID) || len(name) <= len(claimUID)+1 {
		return fmt.Errorf("bucket name must end with its BucketClaim UUID")
	}
	return s3utils.CheckValidBucketNameStrict(name)
}
func accountName(uid string) string {
	// SILO service-account access keys are limited to 20 characters.
	h := sha256.Sum256([]byte(uid))
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(h[:12])
}

func (c Config) sameBackend(other Config) bool {
	a, s := c.secretKeys()
	otherA, otherS := other.secretKeys()
	return c.Endpoint == other.Endpoint && c.Region == other.Region && c.AdminSecretName == other.AdminSecretName && a == otherA && s == otherS
}

func (c Config) secretKeys() (string, string) {
	a, s := c.AdminAccessKeyKey, c.AdminSecretKeyKey
	if a == "" {
		a = "accessKey"
	}
	if s == "" {
		s = "secretKey"
	}
	return a, s
}

func bucketInfo(c Config, name string) map[string]string {
	return map[string]string{
		"COSI_PROTOCOL": "S3", "BUCKET_NAME": name, "AWS_ENDPOINT_URL": c.ClientEndpoint,
		"AWS_DEFAULT_REGION": c.Region, "AWS_S3_ADDRESSING_STYLE": "path",
	}
}
