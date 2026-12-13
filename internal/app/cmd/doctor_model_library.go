package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	appcfg "github.com/whereiskurt/klanker-maker/internal/app/config"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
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

// ModelLibraryRegionalS3API is what the regional model-library checks read
// with: the bucket, its policy and the `current` pointers. *s3.Client
// satisfies it. It has no write method, so a check cannot write by accident.
type ModelLibraryRegionalS3API interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	GetBucketPolicy(ctx context.Context, params *s3.GetBucketPolicyInput, optFns ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error)
}

// ModelLibraryRegionalS3Factory returns an S3 client configured for region. A
// regional bucket answers a client in another region with a 301, so each
// regional check builds one per region rather than reusing the primary's.
type ModelLibraryRegionalS3Factory func(ctx context.Context, region string) (ModelLibraryRegionalS3API, error)

// modelLibraryRegionalEnv is what the three regional checks share. Regions
// empty means the install has no regional library: every check SKIPs with
// zero AWS calls.
type modelLibraryRegionalEnv struct {
	Regions       []string
	BucketFor     func(region string) string
	Owner         string // application account; sent as ExpectedBucketOwner on every call
	PrimaryBucket string
	Primary       ModelLibraryRegionalS3API // client for the primary bucket; nil skips currency
	Factory       ModelLibraryRegionalS3Factory
	Links         map[string]appcfg.LaunchAccountConfig
	Prefix        string
}

func (e modelLibraryRegionalEnv) skip(name string) (CheckResult, bool) {
	if len(e.Regions) == 0 {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "no regional model library configured"}, true
	}
	if e.Factory == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "model library S3 client not available"}, true
	}
	return CheckResult{}, false
}

func isS3BucketMissing(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotFound", "NoSuchBucket", "404":
			return true
		}
	}
	return false
}

// foreignBucketMessage is the WARN text for a regional bucket that exists but
// is not the application account's: its name is predictable, so a squatter
// could have created it first, and it must never read as healthy.
func foreignBucketMessage(bucket, owner string) string {
	return fmt.Sprintf("regional model library bucket %s is not owned by the application account %s (or access is denied); do not use it", bucket, owner)
}

// checkModelLibraryRegionalBuckets WARNs for each model-library region whose
// bucket does not exist (or is owned by another account).
func checkModelLibraryRegionalBuckets(ctx context.Context, e modelLibraryRegionalEnv) CheckResult {
	name := "Model Library Regional Buckets"
	if r, skip := e.skip(name); skip {
		return r
	}
	var parts, fixes []string
	for _, region := range e.Regions {
		bucket := e.BucketFor(region)
		api, err := e.Factory(ctx, region)
		if err != nil {
			parts = append(parts, fmt.Sprintf("%s: S3 client unavailable: %v", region, err))
			continue
		}
		_, err = api.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awssdk.String(bucket), ExpectedBucketOwner: optString(e.Owner)})
		switch {
		case err == nil:
		case isS3BucketMissing(err):
			parts = append(parts, fmt.Sprintf("%s: no regional model library bucket (%s)", region, bucket))
			fixes = append(fixes, fmt.Sprintf("km models region add %s", region))
		case isS3AccessDenied(err):
			parts = append(parts, foreignBucketMessage(bucket, e.Owner))
		default:
			parts = append(parts, fmt.Sprintf("%s: could not reach %s: %v", region, bucket, err))
		}
	}
	if len(parts) > 0 {
		return CheckResult{Name: name, Status: CheckWarn, Message: strings.Join(parts, "; "), Remediation: strings.Join(fixes, "; ")}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("%d regional model library bucket(s) present", len(e.Regions))}
}

// readModelPointers returns slug -> current commit for a library bucket. It
// lists the models/ keys and reads only the small `current` objects, never a
// manifest or weight file.
func readModelPointers(ctx context.Context, api ModelLibraryRegionalS3API, bucket, owner string) (map[string]string, error) {
	suffix := "/" + kmaws.ModelLibraryCurrentFile
	out := map[string]string{}
	var tok *string
	for {
		page, err := api.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: awssdk.String(bucket), Prefix: awssdk.String(kmaws.ModelLibraryModelsPrefix),
			ContinuationToken: tok, ExpectedBucketOwner: optString(owner),
		})
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			key := awssdk.ToString(o.Key)
			rest := strings.TrimPrefix(key, kmaws.ModelLibraryModelsPrefix)
			slug := strings.TrimSuffix(rest, suffix)
			// Only models/<slug>/current: a nested key is a model file that
			// happens to end in the same name.
			if !strings.HasSuffix(rest, suffix) || strings.Contains(slug, "/") {
				continue
			}
			g, err := api.GetObject(ctx, &s3.GetObjectInput{Bucket: awssdk.String(bucket), Key: awssdk.String(key), ExpectedBucketOwner: optString(owner)})
			if err != nil {
				return nil, err
			}
			b, rerr := io.ReadAll(g.Body)
			g.Body.Close()
			if rerr != nil {
				return nil, rerr
			}
			out[slug] = strings.TrimSpace(string(b))
		}
		if !awssdk.ToBool(page.IsTruncated) || page.NextContinuationToken == nil {
			return out, nil
		}
		tok = page.NextContinuationToken
	}
}

// checkModelLibraryRegionalCurrency WARNs for each region whose `current`
// pointers differ from the primary's or lack a model the primary has. A region
// with no bucket is skipped here; the buckets check reports it.
func checkModelLibraryRegionalCurrency(ctx context.Context, e modelLibraryRegionalEnv) CheckResult {
	name := "Model Library Regional Currency"
	if r, skip := e.skip(name); skip {
		return r
	}
	if e.Primary == nil || e.PrimaryBucket == "" {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "model library not configured"}
	}
	primary, err := readModelPointers(ctx, e.Primary, e.PrimaryBucket, e.Owner)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not read model pointers from %s: %v", e.PrimaryBucket, err)}
	}
	var parts, fixes []string
	for _, region := range e.Regions {
		bucket := e.BucketFor(region)
		api, err := e.Factory(ctx, region)
		if err != nil {
			parts = append(parts, fmt.Sprintf("%s: S3 client unavailable: %v", region, err))
			continue
		}
		got, err := readModelPointers(ctx, api, bucket, e.Owner)
		switch {
		case err == nil:
		case isS3BucketMissing(err):
			continue
		case isS3AccessDenied(err):
			parts = append(parts, foreignBucketMessage(bucket, e.Owner))
			continue
		default:
			parts = append(parts, fmt.Sprintf("%s: could not read pointers from %s: %v", region, bucket, err))
			continue
		}
		var lacking, stale []string
		for slug, want := range primary {
			have, ok := got[slug]
			switch {
			case !ok:
				lacking = append(lacking, slug)
			case have != want:
				stale = append(stale, slug)
			}
		}
		sort.Strings(lacking)
		sort.Strings(stale)
		if len(lacking) == 0 && len(stale) == 0 {
			continue
		}
		msg := region + ":"
		if len(lacking) > 0 {
			msg += " lacks " + strings.Join(lacking, ", ")
		}
		if len(stale) > 0 {
			msg += " differs from the primary for " + strings.Join(stale, ", ")
		}
		parts = append(parts, msg)
		fixes = append(fixes, fmt.Sprintf("km models sync --region %s", region))
	}
	if len(parts) > 0 {
		return CheckResult{Name: name, Status: CheckWarn, Message: strings.Join(parts, "; "), Remediation: strings.Join(fixes, "; ")}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("%d regional model library bucket(s) match the primary's current pointers", len(e.Regions))}
}

// checkModelLibraryRegionalGrants WARNs for each link in a region that has a
// regional bucket when the link cannot read it: a launcher module older than
// modelLibraryRegionalGrantMinLauncher has no box-role half, and a v1.3.0 link
// without its bucket-policy statement was never registered against the bucket.
func checkModelLibraryRegionalGrants(ctx context.Context, e modelLibraryRegionalEnv) CheckResult {
	name := "Model Library Regional Grants"
	if r, skip := e.skip(name); skip {
		return r
	}
	var parts, fixes []string
	checked := 0
	for _, region := range e.Regions {
		var inRegion []string
		for _, n := range sortedLaunchAccountLinkNames(e.Links) {
			if e.Links[n].Region == region {
				inRegion = append(inRegion, n)
			}
		}
		if len(inRegion) == 0 {
			continue
		}
		bucket := e.BucketFor(region)
		api, err := e.Factory(ctx, region)
		if err != nil {
			parts = append(parts, fmt.Sprintf("%s: S3 client unavailable: %v", region, err))
			continue
		}
		out, err := api.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: awssdk.String(bucket), ExpectedBucketOwner: optString(e.Owner)})
		doc := &artifactsPolicyDocument{}
		switch {
		case err != nil && isS3BucketMissing(err):
			continue // no bucket: the buckets check reports it
		case err != nil && isS3AccessDenied(err):
			parts = append(parts, foreignBucketMessage(bucket, e.Owner))
			continue
		case err != nil && !isS3NoSuchBucketPolicy(err):
			parts = append(parts, fmt.Sprintf("%s: could not read the bucket policy of %s: %v", region, bucket, err))
			continue
		case err == nil && out.Policy != nil && *out.Policy != "":
			if jerr := json.Unmarshal([]byte(*out.Policy), doc); jerr != nil {
				parts = append(parts, fmt.Sprintf("%s: parsing the bucket policy of %s: %v", region, bucket, jerr))
				continue
			}
		}
		bySid := make(map[string]artifactsPolicyStatement, len(doc.Statement))
		for _, s := range doc.Statement {
			bySid[s.Sid] = s
		}
		for _, n := range inRegion {
			checked++
			if !launcherVersionAtLeast(e.Links[n].GPULauncherModuleVersion, modelLibraryRegionalGrantMinLauncher) {
				parts = append(parts, fmt.Sprintf("link %s: gpu-launcher-account older than %s (or unrecorded); its boxes cannot read %s and keep reading the primary bucket",
					n, modelLibraryRegionalGrantMinLauncher, bucket))
				fixes = append(fixes, fmt.Sprintf("km account add %s ... --force then km account register %s", n, n))
				continue
			}
			stmt, present := bySid[modelLibraryGrantSid(e.Prefix, n)]
			switch {
			case !present:
				parts = append(parts, fmt.Sprintf("link %s: no read grant on %s", n, bucket))
				fixes = append(fixes, fmt.Sprintf("km account register %s --from-fragment ~/.km/account-links/%s.link.yaml", n, n))
			case !launchAccountGrantIsReadOnly(stmt):
				parts = append(parts, fmt.Sprintf("link %s: grant on %s contains an action beyond s3:GetObject/s3:ListBucket", n, bucket))
				fixes = append(fixes, "manually narrow the widened statement on the regional model library bucket policy")
			}
		}
	}
	if len(parts) > 0 {
		return CheckResult{Name: name, Status: CheckWarn, Message: strings.Join(parts, "; "), Remediation: strings.Join(fixes, "; ")}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("%d regional link grant(s) present and read-only", checked)}
}
