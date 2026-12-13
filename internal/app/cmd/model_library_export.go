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

	"github.com/whereiskurt/klanker-maker/internal/app/config"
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

// modelLibraryBucketForLaunch picks the library bucket a create offers to the
// box, by LAUNCH region (the link's region for a linked launch, else the
// profile's): the regional copy when that region is a library region
// (cfg.GetModelLibraryBucketForRegion), else the primary. The result then goes
// through HeadBucket (applyModelLibraryExportForLaunch), so a regional bucket
// that does not exist yet is withheld, not exported.
//
// A linked launch takes the regional bucket only when the link records
// gpu-launcher-account >= modelLibraryRegionalGrantMinLauncher (v1.3.0): an
// older box role names only the primary bucket in its policy and its
// permissions boundary, so a regional bucket would be unreadable. Such a box
// reads the primary cross-region, and info says why and how to upgrade, once.
// A link below the library minimum itself is left to the primary's own gate,
// which withholds the library and says so.
//
// bucketRegion is "" for the primary bucket (HeadBucket with the create's own
// client, as before) and the launch region for a regional bucket: S3 answers a
// HeadBucket sent to the wrong region with a 301, which would withhold an
// existing bucket.
func modelLibraryBucketForLaunch(cfg *config.Config, region string, target *LaunchTarget, info io.Writer) (bucket, bucketRegion string) {
	if info != nil {
		for _, w := range cfg.ModelLibraryReplicaRegionWarnings() {
			fmt.Fprintf(info, "  [warn] %s\n", w)
		}
	}
	primary := cfg.GetModelLibraryBucket()
	chosen := cfg.GetModelLibraryBucketForRegion(region)
	if chosen == primary {
		return chosen, ""
	}
	if target != nil && !launcherVersionAtLeast(target.GPULauncherModuleVersion, modelLibraryRegionalGrantMinLauncher) {
		if info != nil && launcherVersionAtLeast(target.GPULauncherModuleVersion, modelLibraryMinLauncherVersion) {
			fmt.Fprintf(info, "  [info] model library: launch account %q records gpu-launcher-account %s, older than %s, so its box role "+
				"can read only the primary bucket; reading %s cross-region instead of %s (upgrade: km account add %s --force, then km account register %s)\n",
				target.LinkName, target.GPULauncherModuleVersion, modelLibraryRegionalGrantMinLauncher, primary, chosen, target.LinkName, target.LinkName)
		}
		return primary, ""
	}
	return chosen, region
}

// applyModelLibraryExportForLaunch is the create-time entry point: it picks the
// bucket for the launch region (modelLibraryBucketForLaunch) and exports it via
// applyModelLibraryExport. A regional bucket is exported only when the box can
// read it (regionalModelLibraryUsable); otherwise one warning names the
// regional bucket, the condition that failed and its fix, then the PRIMARY
// bucket goes through the same HeadBucket + link gate. Only when the primary
// also fails is the library withheld.
func applyModelLibraryExportForLaunch(ctx context.Context, cfg *config.Config, region string, target *LaunchTarget, awsCfg awssdk.Config, warn io.Writer) string {
	bucket, bucketRegion := modelLibraryBucketForLaunch(cfg, region, target, warn)
	if bucketRegion == "" {
		return applyModelLibraryExport(ctx, bucket, modelLibraryHeaderIn(awsCfg, ""), target, warn)
	}
	if reason := regionalModelLibraryUsable(ctx, cfg, bucket, bucketRegion, target, awsCfg); reason == "" {
		os.Setenv("KM_MODEL_LIBRARY_BUCKET", bucket) //nolint:errcheck
		return bucket
	} else if warn != nil {
		fmt.Fprintf(warn, "  [warn] model library: regional bucket %s (%s) %s; falling back to the primary bucket %s\n",
			bucket, bucketRegion, reason, cfg.GetModelLibraryBucket())
	}
	return applyModelLibraryExport(ctx, cfg.GetModelLibraryBucket(), modelLibraryHeaderIn(awsCfg, ""), target, warn)
}

// regionalModelLibraryUsable reports why a box may NOT be offered the regional
// bucket, or "" when it may. Every call is made with a client in the bucket's
// own region. A box must never be told about a bucket it cannot read:
// km-serve fails closed on a library read error, so an unreadable export takes
// vLLM down.
//
//   - The bucket must exist (HeadBucket). Fix: km models region add <region>.
//   - For a linked launch, the bucket policy must carry this link's grant
//     (Sid modelLibraryGrantSid): the box role is in another account, so its
//     own identity grant (gpu-launcher-account v1.3.0) is not enough. Fix:
//     km account register <link>. A policy that cannot be read counts as no
//     grant: the check proves access, it does not assume it.
//
// Every call carries ExpectedBucketOwner (the application account): the name is
// predictable, and a bucket someone else created under it must never be
// offered (modelLibraryBucketOwner). An owner mismatch is a 403, so it fails
// closed to the primary like any other failure.
//
// A home launch needs only the first: the ec2spot grant and the service.hcl
// input are both rendered from KM_MODEL_LIBRARY_BUCKET, i.e. this bucket.
func regionalModelLibraryUsable(ctx context.Context, cfg *config.Config, bucket, region string, target *LaunchTarget, awsCfg awssdk.Config) string {
	head := modelLibraryHeaderIn(awsCfg, region)
	if head == nil {
		return "could not be checked"
	}
	owner := modelLibraryBucketOwner(cfg)
	if _, err := head.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awssdk.String(bucket), ExpectedBucketOwner: optString(owner)}); err != nil {
		if isS3BucketNotFound(err) {
			return fmt.Sprintf("does not exist (create it: km models region add %s)", region)
		}
		if isS3AccessDenied(err) {
			return fmt.Sprintf("is not owned by the application account %s, or access is denied (%v)", owner, err)
		}
		return fmt.Sprintf("is not reachable (%v)", err)
	}
	if target == nil {
		return ""
	}
	regional := awsCfg.Copy()
	regional.Region = region
	doc, err := getOwnedPolicyDocument(ctx, NewArtifactsPolicyS3Client(regional), bucket, owner)
	if err != nil {
		return fmt.Sprintf("policy could not be read to confirm launch account %q's grant (%v)", target.LinkName, err)
	}
	sid := modelLibraryGrantSid(cfg.GetResourcePrefix(), target.LinkName)
	for _, st := range doc.Statement {
		if st.Sid == sid {
			return ""
		}
	}
	return fmt.Sprintf("grants launch account %q no read access (km account register %s writes the grant)", target.LinkName, target.LinkName)
}

// modelLibraryHeaderIn builds the HeadBucket client for a bucket in region
// ("" = the create's own region).
func modelLibraryHeaderIn(awsCfg awssdk.Config, region string) modelLibraryBucketHeader {
	if region != "" {
		awsCfg = awsCfg.Copy()
		awsCfg.Region = region
	}
	return newModelLibraryHeader(awsCfg)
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
