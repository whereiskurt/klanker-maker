package aws

import (
	"fmt"
	"strings"
)

// Model library layout: one bucket per install holding archived Hugging Face
// models under models/<slug>/, with an incoming/ staging area. The bucket name
// is a contract shared with config.GetModelLibraryBucket and the Terraform
// module; change all three together.
const (
	ModelLibraryModelsPrefix   = "models/"
	ModelLibraryIncomingPrefix = "incoming/"
	ModelLibraryManifestFile   = "km-manifest.json"
	ModelLibraryCurrentFile    = "current"
)

// ModelLibraryBucketName returns "{prefix}-models-{accountID}-{regionLabel}".
func ModelLibraryBucketName(prefix, accountID, regionLabel string) string {
	return fmt.Sprintf("%s-models-%s-%s", prefix, accountID, regionLabel)
}

// ModelSlug maps a Hugging Face repo id "owner/name" to "owner--name".
// It returns "" unless the input has exactly one "/" with non-empty halves.
func ModelSlug(repo string) string {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "--" + parts[1]
}
