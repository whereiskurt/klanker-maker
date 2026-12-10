package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// modelLibraryMinLauncherVersion is the first gpu-launcher-account module
// version whose box role can read the home model library.
const modelLibraryMinLauncherVersion = "v1.2.0"

// modelLibraryBucketHeader is the one S3 call the export decision makes.
// *s3.Client satisfies it.
type modelLibraryBucketHeader interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
}

// newModelLibraryHeader builds the HeadBucket client for a create. A test seam.
var newModelLibraryHeader = func(cfg awssdk.Config) modelLibraryBucketHeader { return s3.NewFromConfig(cfg) }

// modelLibraryExportFor decides whether a create tells the box about the model
// library (KM_MODEL_LIBRARY_BUCKET → identity export, ec2spot grant,
// service.hcl input). The box is told only when it can read the library:
//
//   - the bucket exists (HeadBucket succeeds), AND
//   - for a linked launch, the link records gpu-launcher-account ≥ v1.2.0
//     (older links have no library read grant on their box role).
//
// km-serve fails closed on any library read error other than a missing key
// (ruling R9), so an export the box cannot honour would take vLLM down; no
// export means the box takes the plain Hugging Face path, as before the library.
//
// It returns the bucket to export ("" = none) and, when the configured bucket
// is withheld, a one-line reason for the operator.
func modelLibraryExportFor(ctx context.Context, bucket string, head modelLibraryBucketHeader, target *LaunchTarget) (string, string) {
	if bucket == "" {
		return "", ""
	}
	if target != nil && !launcherVersionAtLeast(target.GPULauncherModuleVersion, modelLibraryMinLauncherVersion) {
		recorded := target.GPULauncherModuleVersion
		if recorded == "" {
			recorded = "unrecorded (older than " + modelLibraryMinLauncherVersion + ")"
		}
		return "", fmt.Sprintf("launch account %q records gpu-launcher-account %s; its box role cannot read the model library, "+
			"so this box will not use it (Hugging Face path). Re-enroll: `km account add %s ... --force` then `km account register %s`",
			target.LinkName, recorded, target.LinkName, target.LinkName)
	}
	if head == nil {
		return "", fmt.Sprintf("model library bucket %s could not be checked; this box will not use the library", bucket)
	}
	if _, err := head.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awssdk.String(bucket)}); err != nil {
		if isS3BucketNotFound(err) {
			return "", fmt.Sprintf("model library bucket %s does not exist yet (run `km init --dry-run=false`); this box will not use the library", bucket)
		}
		return "", fmt.Sprintf("model library bucket %s is not reachable (%v); this box will not use the library", bucket, err)
	}
	return bucket, ""
}

// applyModelLibraryExport runs modelLibraryExportFor and sets or UNSETS
// KM_MODEL_LIBRARY_BUCKET accordingly. Unset matters: the create-handler Lambda
// carries the variable in its environment, and the compiler (userdata,
// service.hcl) reads it from the process environment, so a withheld bucket must
// be removed, not merely left alone. Every create path calls this one helper so
// the env, the compiler and the module input cannot disagree.
func applyModelLibraryExport(ctx context.Context, bucket string, head modelLibraryBucketHeader, target *LaunchTarget, warn io.Writer) string {
	export, reason := modelLibraryExportFor(ctx, bucket, head, target)
	if export == "" {
		os.Unsetenv("KM_MODEL_LIBRARY_BUCKET") //nolint:errcheck
	} else {
		os.Setenv("KM_MODEL_LIBRARY_BUCKET", export) //nolint:errcheck
	}
	if reason != "" && warn != nil {
		fmt.Fprintf(warn, "  [warn] %s\n", reason)
	}
	return export
}

// isS3BucketNotFound reports a HeadBucket 404 (NotFound / NoSuchBucket).
func isS3BucketNotFound(err error) bool {
	var nf *s3types.NotFound
	if errors.As(err, &nf) {
		return true
	}
	var nsb *s3types.NoSuchBucket
	if errors.As(err, &nsb) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotFound", "NoSuchBucket":
			return true
		}
	}
	return false
}

// launcherVersionAtLeast compares "vMAJOR.MINOR.PATCH" strings. An empty or
// unparseable version is treated as older than any minimum.
func launcherVersionAtLeast(v, min string) bool {
	a, ok := parseLauncherVersion(v)
	if !ok {
		return false
	}
	b, ok := parseLauncherVersion(min)
	if !ok {
		return false
	}
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

func parseLauncherVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
