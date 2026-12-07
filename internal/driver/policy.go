package driver

import (
	"encoding/json"
	"fmt"
	"regexp"

	cosi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
)

type grant struct {
	Bucket     string                 `json:"bucket"`
	Modes      cosi.BucketAccessModes `json:"modes"`
	SecretName string                 `json:"secretName"`
	Config     Config                 `json:"config"`
}
type statement struct {
	Effect   string   `json:"Effect"`
	Action   []string `json:"Action"`
	Resource []string `json:"Resource"`
}

var validBucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// Actions are deliberately enumerated: no s3:* and no bucket/policy administration.
func accessPolicy(grants []grant) ([]byte, error) {
	statements := []statement{}
	for _, g := range grants {
		if !validBucketName.MatchString(g.Bucket) {
			return nil, fmt.Errorf("invalid bucket name in access grant")
		}
		bucketActions := []string{"s3:GetBucketLocation"}
		objectActions := []string{}
		categories := []struct {
			mode        cosi.BucketAccessMode
			read, write []string
			bucket      bool
		}{
			{g.Modes.ObjectData, []string{"s3:GetObject", "s3:GetObjectVersion"}, []string{"s3:PutObject", "s3:DeleteObject", "s3:DeleteObjectVersion", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts"}, false},
			{g.Modes.ObjectMetadata, []string{"s3:GetObjectTagging", "s3:GetObjectVersionTagging"}, []string{"s3:PutObjectTagging", "s3:DeleteObjectTagging", "s3:PutObjectVersionTagging", "s3:DeleteObjectVersionTagging"}, false},
			{g.Modes.BucketMetadata, []string{"s3:GetBucketTagging"}, []string{"s3:PutBucketTagging"}, true},
		}
		anyMode := false
		for _, cat := range categories {
			if cat.mode == "" {
				continue
			}
			anyMode = true
			if cat.mode != cosi.BucketAccessModeReadOnly && cat.mode != cosi.BucketAccessModeWriteOnly && cat.mode != cosi.BucketAccessModeReadWrite {
				return nil, fmt.Errorf("unsupported access mode %q", cat.mode)
			}
			actions := []string{}
			if cat.mode != cosi.BucketAccessModeWriteOnly {
				actions = append(actions, cat.read...)
			}
			if cat.mode != cosi.BucketAccessModeReadOnly {
				actions = append(actions, cat.write...)
			}
			if cat.bucket {
				bucketActions = append(bucketActions, actions...)
			} else {
				objectActions = append(objectActions, actions...)
			}
		}
		if !anyMode {
			return nil, fmt.Errorf("at least one access mode is required")
		}
		if g.Modes.ObjectData == cosi.BucketAccessModeReadOnly || g.Modes.ObjectData == cosi.BucketAccessModeReadWrite {
			bucketActions = append(bucketActions, "s3:ListBucket", "s3:ListBucketVersions")
		}
		if g.Modes.ObjectData == cosi.BucketAccessModeWriteOnly || g.Modes.ObjectData == cosi.BucketAccessModeReadWrite {
			bucketActions = append(bucketActions, "s3:ListBucketMultipartUploads")
		}
		statements = append(statements, statement{Effect: "Allow", Action: bucketActions, Resource: []string{"arn:aws:s3:::" + g.Bucket}})
		if len(objectActions) != 0 {
			statements = append(statements, statement{Effect: "Allow", Action: objectActions, Resource: []string{"arn:aws:s3:::" + g.Bucket + "/*"}})
		}
	}
	if len(grants) == 0 {
		return nil, fmt.Errorf("at least one bucket is required")
	}
	return json.Marshal(struct {
		Version   string      `json:"Version"`
		Statement []statement `json:"Statement"`
	}{"2012-10-17", statements})
}
