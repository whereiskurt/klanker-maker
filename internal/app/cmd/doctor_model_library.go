package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	appcfg "github.com/whereiskurt/klanker-maker/internal/app/config"
)

// ModelLibraryS3API is the read-only S3 surface the model-library doctor
// checks use. *s3.Client satisfies it.
type ModelLibraryS3API interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	GetBucketVersioning(ctx context.Context, params *s3.GetBucketVersioningInput, optFns ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error)
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetBucketPolicy(ctx context.Context, params *s3.GetBucketPolicyInput, optFns ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error)
}

const modelLibraryIncomingStaleAfter = 24 * time.Hour

// checkModelLibraryBucket verifies the library bucket exists and has
// versioning Enabled. SKIPs with zero AWS calls when no library is configured.
func checkModelLibraryBucket(ctx context.Context, api ModelLibraryS3API, bucket string) CheckResult {
	name := "Model Library Bucket"
	if bucket == "" {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "model library not configured"}
	}
	if api == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "model library S3 client not available"}
	}
	if _, err := api.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awssdk.String(bucket)}); err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("model library bucket %s not reachable: %v", bucket, err),
			Remediation: "Run `km init --dry-run=false` to provision the model library bucket"}
	}
	v, err := api.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: awssdk.String(bucket)})
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not read versioning for %s: %v", bucket, err)}
	}
	if v.Status != s3types.BucketVersioningStatusEnabled {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("model library bucket %s versioning is %q, expected Enabled", bucket, string(v.Status)),
			Remediation: "Enable versioning on the model library bucket (km init --dry-run=false)"}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("model library bucket %s exists, versioning Enabled", bucket)}
}

// checkModelLibraryIncoming WARNs on incoming/ objects older than 24h: a
// failed `km models add` left them behind.
func checkModelLibraryIncoming(ctx context.Context, api ModelLibraryS3API, bucket string, now time.Time) CheckResult {
	name := "Model Library Incoming"
	if bucket == "" {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "model library not configured"}
	}
	if api == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "model library S3 client not available"}
	}
	slugs := map[string]bool{}
	var token *string
	for {
		out, err := api.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: awssdk.String(bucket), Prefix: awssdk.String("incoming/"), ContinuationToken: token})
		if err != nil {
			return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list incoming/ in %s: %v", bucket, err)}
		}
		for _, o := range out.Contents {
			if o.LastModified == nil || now.Sub(*o.LastModified) <= modelLibraryIncomingStaleAfter {
				continue
			}
			rest := strings.TrimPrefix(awssdk.ToString(o.Key), "incoming/")
			slugs[strings.SplitN(rest, "/", 2)[0]] = true
		}
		if !awssdk.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			break
		}
		token = out.NextContinuationToken
	}
	if len(slugs) > 0 {
		list := make([]string, 0, len(slugs))
		for s := range slugs {
			list = append(list, s)
		}
		sort.Strings(list)
		return CheckResult{Name: name, Status: CheckWarn,
			Message:     fmt.Sprintf("stale incoming objects (>24h) from a failed km models add: %s", strings.Join(list, ", ")),
			Remediation: "Re-run `km models add <repo>` for that repo to resume (the repo is not in the key; match the slug)"}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: "no stale incoming objects"}
}

// checkModelLibraryLinkGrants verifies every registered link has its library
// read grant, that no grant was widened beyond s3:GetObject/s3:ListBucket, and
// that the link records gpu-launcher-account >= v1.2.0 (the box-role half of
// the grant).
func checkModelLibraryLinkGrants(ctx context.Context, links map[string]appcfg.LaunchAccountConfig, api ModelLibraryS3API, bucket, prefix string) CheckResult {
	name := "Model Library Link Grants"
	if bucket == "" {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "model library not configured"}
	}
	if len(links) == 0 {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "no launch_accounts configured"}
	}
	if api == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "model library S3 client not available"}
	}
	doc := &artifactsPolicyDocument{}
	out, err := api.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: awssdk.String(bucket)})
	switch {
	case err != nil && !isS3NoSuchBucketPolicy(err):
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not read model library bucket policy for %s: %v", bucket, err)}
	case err == nil && out.Policy != nil && *out.Policy != "":
		if jerr := json.Unmarshal([]byte(*out.Policy), doc); jerr != nil {
			return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("parsing model library bucket policy: %v", jerr)}
		}
	}
	bySid := make(map[string]artifactsPolicyStatement, len(doc.Statement))
	for _, s := range doc.Statement {
		bySid[s.Sid] = s
	}
	var okLinks, missing, widened, oldModule []string
	for _, n := range sortedLaunchAccountLinkNames(links) {
		// The bucket-policy half alone is not enough: a link enrolled before
		// gpu-launcher-account v1.2.0 has no read grant on its box role, so
		// km create withholds the library from boxes launched through it.
		if !launcherVersionAtLeast(links[n].GPULauncherModuleVersion, modelLibraryMinLauncherVersion) {
			oldModule = append(oldModule, n)
		}
		stmt, present := bySid[modelLibraryGrantSid(prefix, n)]
		switch {
		case !present:
			missing = append(missing, n)
		case !launchAccountGrantIsReadOnly(stmt):
			widened = append(widened, n)
		default:
			okLinks = append(okLinks, n)
		}
	}
	if len(missing) > 0 || len(widened) > 0 || len(oldModule) > 0 {
		var parts, fixes []string
		if len(oldModule) > 0 {
			parts = append(parts, fmt.Sprintf("link(s) %s on gpu-launcher-account older than %s (or unrecorded): their boxes cannot read the model library and km create will not offer it",
				strings.Join(oldModule, ", "), modelLibraryMinLauncherVersion))
			for _, n := range oldModule {
				fixes = append(fixes, fmt.Sprintf("km account add %s ... --force then km account register %s", n, n))
			}
		}
		if len(missing) > 0 {
			parts = append(parts, fmt.Sprintf("missing model library grant for %s", strings.Join(missing, ", ")))
			for _, n := range missing {
				fixes = append(fixes, fmt.Sprintf("km account register %s --from-fragment ~/.km/account-links/%s.link.yaml", n, n))
			}
		}
		if len(widened) > 0 {
			parts = append(parts, fmt.Sprintf("model library grant for %s contains an action beyond s3:GetObject/s3:ListBucket", strings.Join(widened, ", ")))
			fixes = append(fixes, "manually narrow the widened statement on the model library bucket policy")
		}
		return CheckResult{Name: name, Status: CheckWarn, Message: strings.Join(parts, "; "), Remediation: strings.Join(fixes, "; ")}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("%d model library link grant(s) present and read-only", len(okLinks))}
}
