package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
	"github.com/whereiskurt/klanker-maker/pkg/profile"
)

const (
	mlPrimary = "km-models-123456789012-use1"
	mlReplica = "km-models-123456789012-use2"
)

func mlConfig(replicas ...string) *config.Config {
	return &config.Config{
		ApplicationAccountID: "123456789012",
		PrimaryRegion:        "us-east-1",
		ResourcePrefix:       "km",
		ModelLibrary:         config.ModelLibraryConfig{ReplicaRegions: replicas},
	}
}

// With no replica_regions the choice is byte-identical to the pre-replica
// behaviour: the primary bucket, the create's own HeadBucket client, no output.
func TestModelLibraryBucketForLaunch_NoReplicasIsPrimary(t *testing.T) {
	cfg := mlConfig()
	linked := &LaunchTarget{LinkName: "gpu", Region: "us-east-2", GPULauncherModuleVersion: "v1.2.0"}
	for _, tc := range []struct {
		region string
		target *LaunchTarget
	}{{"", nil}, {"us-east-1", nil}, {"us-east-2", nil}, {"us-east-2", linked}} {
		var out bytes.Buffer
		b, r := modelLibraryBucketForLaunch(cfg, tc.region, tc.target, &out)
		if b != cfg.GetModelLibraryBucket() || b != mlPrimary || r != "" {
			t.Errorf("region %q linked=%v: got (%q,%q), want (%q,\"\")", tc.region, tc.target != nil, b, r, mlPrimary)
		}
		if out.Len() != 0 {
			t.Errorf("region %q: unexpected output %q", tc.region, out.String())
		}
	}
}

// A home launch in a replica region exports the replica, HeadBucket'd in the
// replica's region.
func TestModelLibraryBucketForLaunch_HomeReplica(t *testing.T) {
	var out bytes.Buffer
	b, r := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-east-2", nil, &out)
	if b != mlReplica || r != "us-east-2" {
		t.Fatalf("got (%q,%q), want (%q,us-east-2)", b, r, mlReplica)
	}
	if out.Len() != 0 {
		t.Errorf("unexpected output %q", out.String())
	}
	// A non-replica region still gets the primary.
	if b, r := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-west-2", nil, nil); b != mlPrimary || r != "" {
		t.Errorf("us-west-2: got (%q,%q)", b, r)
	}
}

// A v1.2.0 link's box role names only the primary bucket, so its launch keeps
// the primary even in a library region, and info names v1.3.0 and the fix once.
func TestModelLibraryBucketForLaunch_V120LinkKeepsPrimary(t *testing.T) {
	var out bytes.Buffer
	target := &LaunchTarget{LinkName: "gpu", Region: "us-east-2", GPULauncherModuleVersion: "v1.2.0"}
	b, r := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-east-2", target, &out)
	if b != mlPrimary || r != "" {
		t.Fatalf("got (%q,%q), want (%q,\"\")", b, r, mlPrimary)
	}
	msg := out.String()
	if strings.Count(msg, "\n") != 1 || !strings.Contains(msg, "[info]") || !strings.Contains(msg, mlReplica) ||
		!strings.Contains(msg, "v1.3.0") || !strings.Contains(msg, "km account add gpu --force") {
		t.Errorf("info line = %q", msg)
	}
	// Below the library minimum the primary's own gate speaks; no info here.
	out.Reset()
	old := &LaunchTarget{LinkName: "gpu", Region: "us-east-2", GPULauncherModuleVersion: "v1.1.0"}
	if b, _ := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-east-2", old, &out); b != mlPrimary || out.Len() != 0 {
		t.Errorf("v1.1.0 link: got %q, output %q", b, out.String())
	}
}

// A v1.3.0 link in a library region (its own region is one) is offered the
// regional bucket, checked in that region.
func TestModelLibraryBucketForLaunch_V130LinkUsesRegional(t *testing.T) {
	var out bytes.Buffer
	b, r := modelLibraryBucketForLaunch(linkedMLConfig(), "us-east-2", v130Target(), &out)
	if b != mlReplica || r != "us-east-2" {
		t.Fatalf("got (%q,%q), want (%q,us-east-2)", b, r, mlReplica)
	}
	if out.Len() != 0 {
		t.Errorf("unexpected output %q", out.String())
	}
	// A v1.3.0 link in the primary region reads the primary.
	if b, r := modelLibraryBucketForLaunch(linkedMLConfig(), "us-east-1", v130Target(), nil); b != mlPrimary || r != "" {
		t.Errorf("primary region: got (%q,%q)", b, r)
	}
}

// The HeadBucket client for a replica is built in the replica's region; the
// primary keeps the create's own config.
func TestModelLibraryHeaderIn_Region(t *testing.T) {
	orig := newModelLibraryHeader
	t.Cleanup(func() { newModelLibraryHeader = orig })
	var seen []string
	newModelLibraryHeader = func(c awssdk.Config) modelLibraryBucketHeader {
		seen = append(seen, c.Region)
		return &fakeLibHead{}
	}
	base := awssdk.Config{Region: "us-east-1"}
	modelLibraryHeaderIn(base, "")
	modelLibraryHeaderIn(base, "us-east-2")
	if strings.Join(seen, ",") != "us-east-1,us-east-2" || base.Region != "us-east-1" {
		t.Errorf("regions seen %v, base %q", seen, base.Region)
	}
}

// A home box exported a replica gets the ec2spot grant (service.hcl module
// input) and the identity export for THAT bucket: both are rendered from the
// one KM_MODEL_LIBRARY_BUCKET value applyModelLibraryExport sets.
func TestModelLibraryReplica_ModuleInputEqualsExport(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "pkg", "compiler", "testdata", "ec2-basic.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := profile.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")

	bucket, _ := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-east-2", nil, nil)
	export := applyModelLibraryExport(context.Background(), bucket, &fakeLibHead{}, nil, nil)
	if export != mlReplica || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlReplica {
		t.Fatalf("export %q env %q, want %q", export, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlReplica)
	}
	net := &compiler.NetworkConfig{
		VPCID: "vpc-1", PublicSubnets: []string{"subnet-a"}, AvailabilityZones: []string{"us-east-2a"},
		VSCodeSSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5 km-test-key",
	}
	a, err := compiler.Compile(p, "sb-mlrep01", false, net, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.ServiceHCL, `model_library_bucket = "`+export+`"`) {
		t.Errorf("service.hcl module input does not name the exported bucket %s:\n%s", export, a.ServiceHCL)
	}
	if !strings.Contains(a.UserData, `export KM_MODEL_LIBRARY_BUCKET="`+export+`"`) {
		t.Error("userdata identity export does not name the exported bucket")
	}
}

// regionHeads installs a HeadBucket seam whose answer depends on the client's
// region: us-east-1 is the primary's, us-east-2 the replica's.
func regionHeads(t *testing.T, primaryErr, replicaErr error) map[string]*fakeLibHead {
	t.Helper()
	orig := newModelLibraryHeader
	t.Cleanup(func() { newModelLibraryHeader = orig })
	heads := map[string]*fakeLibHead{"us-east-1": {err: primaryErr}, "us-east-2": {err: replicaErr}}
	newModelLibraryHeader = func(c awssdk.Config) modelLibraryBucketHeader {
		h, ok := heads[c.Region]
		if !ok {
			t.Fatalf("unexpected HeadBucket region %q", c.Region)
		}
		return h
	}
	return heads
}

func TestApplyModelLibraryExportForLaunch_ReplicaPresent(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	heads := regionHeads(t, nil, nil)
	var warn bytes.Buffer
	got := applyModelLibraryExportForLaunch(context.Background(), mlConfig("us-east-2"), "us-east-2", nil, awssdk.Config{Region: "us-east-1"}, &warn)
	if got != mlReplica || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlReplica {
		t.Fatalf("got %q env %q, want %q", got, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlReplica)
	}
	if heads["us-east-1"].calls != 0 || warn.Len() != 0 {
		t.Errorf("primary must not be checked and nothing printed; primary calls %d, out %q", heads["us-east-1"].calls, warn.String())
	}
}

// A missing replica falls back to the primary (same gate), with one warning.
func TestApplyModelLibraryExportForLaunch_ReplicaMissingFallsBackToPrimary(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	regionHeads(t, nil, &s3types.NotFound{})
	var warn bytes.Buffer
	got := applyModelLibraryExportForLaunch(context.Background(), mlConfig("us-east-2"), "us-east-2", nil, awssdk.Config{Region: "us-east-1"}, &warn)
	if got != mlPrimary || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlPrimary {
		t.Fatalf("got %q env %q, want primary %q", got, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlPrimary)
	}
	msg := warn.String()
	if strings.Count(msg, "\n") != 1 || !strings.Contains(msg, mlReplica) || !strings.Contains(msg, "falling back") {
		t.Errorf("warning = %q", msg)
	}
}

// An unreachable replica (any HeadBucket error) also falls back.
func TestApplyModelLibraryExportForLaunch_ReplicaErrorFallsBackToPrimary(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	regionHeads(t, nil, errors.New("access denied"))
	if got := applyModelLibraryExportForLaunch(context.Background(), mlConfig("us-east-2"), "us-east-2", nil, awssdk.Config{Region: "us-east-1"}, nil); got != mlPrimary {
		t.Fatalf("got %q, want primary", got)
	}
}

// Replica and primary both missing: nothing exported, an inherited value unset.
func TestApplyModelLibraryExportForLaunch_BothMissingWithholds(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "inherited")
	regionHeads(t, &s3types.NotFound{}, &s3types.NotFound{})
	var warn bytes.Buffer
	got := applyModelLibraryExportForLaunch(context.Background(), mlConfig("us-east-2"), "us-east-2", nil, awssdk.Config{Region: "us-east-1"}, &warn)
	if got != "" {
		t.Fatalf("got %q, want nothing exported", got)
	}
	if _, set := os.LookupEnv("KM_MODEL_LIBRARY_BUCKET"); set {
		t.Errorf("KM_MODEL_LIBRARY_BUCKET must be unset, got %q", os.Getenv("KM_MODEL_LIBRARY_BUCKET"))
	}
	if !strings.Contains(warn.String(), mlReplica) || !strings.Contains(warn.String(), mlPrimary+" does not exist") {
		t.Errorf("warnings = %q", warn.String())
	}
}

// A malformed replica_regions entry is warned about at create time.
func TestModelLibraryBucketForLaunch_WarnsOnMalformedReplicaRegion(t *testing.T) {
	var out bytes.Buffer
	b, r := modelLibraryBucketForLaunch(mlConfig("use2"), "us-east-2", nil, &out)
	if b != mlPrimary || r != "" {
		t.Fatalf("got (%q,%q), want primary", b, r)
	}
	if !strings.Contains(out.String(), `"use2"`) || !strings.Contains(out.String(), "[warn]") {
		t.Errorf("output = %q", out.String())
	}
}

// ======================== linked launches: regional bucket gate ========================

// linkedMLConfig is an install with one v1.3.0 link in us-east-2, which makes
// us-east-2 a library region with no replica_regions entry.
func linkedMLConfig() *config.Config {
	cfg := mlConfig()
	cfg.LaunchAccounts = map[string]config.LaunchAccountConfig{
		"east2": {Region: "us-east-2", BoxRoleARN: "arn:aws:iam::222233334444:role/km-gpu-box-east2", GPULauncherModuleVersion: "v1.3.0"},
	}
	return cfg
}

func v130Target() *LaunchTarget {
	return &LaunchTarget{LinkName: "east2", Region: "us-east-2", GPULauncherModuleVersion: "v1.3.0"}
}

// regionPolicies installs a bucket-policy seam keyed by the client's region
// and returns the regions clients were built for. policies maps bucket ->
// policy JSON (absent = no policy); getErr, when set, fails every read.
func regionPolicies(t *testing.T, policies map[string]string, getErr error) *[]string {
	t.Helper()
	orig := NewArtifactsPolicyS3Client
	t.Cleanup(func() { NewArtifactsPolicyS3Client = orig })
	var regions []string
	NewArtifactsPolicyS3Client = func(c awssdk.Config) ArtifactsPolicyS3API {
		regions = append(regions, c.Region)
		if getErr != nil {
			return errPolicyS3{getErr}
		}
		return &fakeRegionPolicyS3{region: c.Region, policies: policies}
	}
	return &regions
}

type errPolicyS3 struct{ err error }

func (e errPolicyS3) GetBucketPolicy(context.Context, *s3.GetBucketPolicyInput, ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error) {
	return nil, e.err
}
func (e errPolicyS3) PutBucketPolicy(context.Context, *s3.PutBucketPolicyInput, ...func(*s3.Options)) (*s3.PutBucketPolicyOutput, error) {
	return nil, e.err
}
func (e errPolicyS3) DeleteBucketPolicy(context.Context, *s3.DeleteBucketPolicyInput, ...func(*s3.Options)) (*s3.DeleteBucketPolicyOutput, error) {
	return nil, e.err
}

// grantPolicy is a regional bucket policy carrying sid.
func grantPolicy(sid string) string {
	return `{"Version":"2012-10-17","Statement":[{"Sid":"` + sid + `","Effect":"Allow",` +
		`"Principal":{"AWS":"arn:aws:iam::222233334444:role/km-gpu-box-east2"},"Action":["s3:GetObject","s3:ListBucket"],` +
		`"Resource":["arn:aws:s3:::` + mlReplica + `","arn:aws:s3:::` + mlReplica + `/*"]}]}`
}

// All three conditions hold: the regional bucket is exported, and every call
// went to a client in the bucket's region.
func TestApplyModelLibraryExportForLaunch_V130LinkWithGrantUsesRegional(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	heads := regionHeads(t, nil, nil)
	regions := regionPolicies(t, map[string]string{mlReplica: grantPolicy("km-account-link-east2-models-read")}, nil)
	var warn bytes.Buffer
	got := applyModelLibraryExportForLaunch(context.Background(), linkedMLConfig(), "us-east-2", v130Target(), awssdk.Config{Region: "us-east-1"}, &warn)
	if got != mlReplica || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlReplica {
		t.Fatalf("got %q env %q, want %q", got, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlReplica)
	}
	if heads["us-east-2"].calls != 1 || heads["us-east-1"].calls != 0 {
		t.Errorf("HeadBucket calls: regional %d primary %d", heads["us-east-2"].calls, heads["us-east-1"].calls)
	}
	if strings.Join(*regions, ",") != "us-east-2" {
		t.Errorf("policy clients built in %v, want [us-east-2]", *regions)
	}
	if warn.Len() != 0 {
		t.Errorf("unexpected output %q", warn.String())
	}
}

// Each failed condition falls back to the primary, naming the failure and its
// fix in one warning, and never exports the regional bucket.
func TestApplyModelLibraryExportForLaunch_V130LinkFallsBackToPrimary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		headErr   error
		policies  map[string]string
		policyErr error
		want      []string
	}{
		{name: "bucket missing", headErr: &s3types.NotFound{}, want: []string{"does not exist", "km models region add us-east-2"}},
		{name: "bucket unreachable", headErr: errors.New("access denied"), want: []string{"not reachable"}},
		{name: "no grant (no policy)", policies: map[string]string{}, want: []string{`"east2"`, "km account register east2"}},
		{name: "another link's grant only", policies: map[string]string{mlReplica: grantPolicy("km-account-link-other-models-read")}, want: []string{"km account register east2"}},
		{name: "policy unreadable", policyErr: errors.New("AccessDenied"), want: []string{"policy could not be read", "AccessDenied"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
			regionHeads(t, nil, tc.headErr)
			regions := regionPolicies(t, tc.policies, tc.policyErr)
			var warn bytes.Buffer
			got := applyModelLibraryExportForLaunch(context.Background(), linkedMLConfig(), "us-east-2", v130Target(), awssdk.Config{Region: "us-east-1"}, &warn)
			if got != mlPrimary || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlPrimary {
				t.Fatalf("got %q env %q, want primary %q", got, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlPrimary)
			}
			msg := warn.String()
			if strings.Count(msg, "\n") != 1 || !strings.Contains(msg, mlReplica) || !strings.Contains(msg, "falling back") {
				t.Errorf("warning = %q", msg)
			}
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("warning %q lacks %q", msg, w)
				}
			}
			for _, r := range *regions {
				if r != "us-east-2" {
					t.Errorf("policy client built in %s, want us-east-2", r)
				}
			}
			if tc.headErr != nil && len(*regions) != 0 {
				t.Error("policy read attempted although HeadBucket failed")
			}
		})
	}
}

// A v1.2.0 link never touches the regional bucket: no regional HeadBucket, no
// policy read.
func TestApplyModelLibraryExportForLaunch_V120LinkNeverChecksRegional(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	heads := regionHeads(t, nil, nil)
	regions := regionPolicies(t, map[string]string{}, nil)
	target := &LaunchTarget{LinkName: "east2", Region: "us-east-2", GPULauncherModuleVersion: "v1.2.0"}
	got := applyModelLibraryExportForLaunch(context.Background(), linkedMLConfig(), "us-east-2", target, awssdk.Config{Region: "us-east-1"}, nil)
	if got != mlPrimary {
		t.Fatalf("got %q, want primary", got)
	}
	if heads["us-east-2"].calls != 0 || len(*regions) != 0 {
		t.Errorf("regional bucket checked: head %d, policy clients %v", heads["us-east-2"].calls, *regions)
	}
}

// ======================== bucket ownership (ExpectedBucketOwner) ========================

// ownedHead is a HeadBucket fake for a bucket owned by owner: like S3, it
// answers 403 when the request's ExpectedBucketOwner names another account.
type ownedHead struct {
	owner string
	seen  *[]string
}

func (h ownedHead) HeadBucket(_ context.Context, in *s3.HeadBucketInput, _ ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	*h.seen = append(*h.seen, awssdk.ToString(in.ExpectedBucketOwner))
	if awssdk.ToString(in.ExpectedBucketOwner) != h.owner {
		return nil, &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}
	}
	return &s3.HeadBucketOutput{}, nil
}

// ownedPolicy is fakeRegionPolicyS3 for a bucket owned by owner.
type ownedPolicy struct {
	*fakeRegionPolicyS3
	owner string
}

func (p ownedPolicy) GetBucketPolicy(ctx context.Context, in *s3.GetBucketPolicyInput, o ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error) {
	if awssdk.ToString(in.ExpectedBucketOwner) != p.owner {
		p.owners = append(p.owners, awssdk.ToString(in.ExpectedBucketOwner))
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	return p.fakeRegionPolicyS3.GetBucketPolicy(ctx, in, o...)
}

// installOwnedRegional makes the us-east-2 regional bucket owned by headOwner
// (HeadBucket) and policyOwner (GetBucketPolicy), carrying the east2 grant;
// the primary in us-east-1 always exists. Returns the ExpectedBucketOwner
// values each call sent.
func installOwnedRegional(t *testing.T, headOwner, policyOwner string) (heads *[]string, pol *fakeRegionPolicyS3) {
	t.Helper()
	origHead, origPol := newModelLibraryHeader, NewArtifactsPolicyS3Client
	t.Cleanup(func() { newModelLibraryHeader, NewArtifactsPolicyS3Client = origHead, origPol })
	var seen []string
	newModelLibraryHeader = func(c awssdk.Config) modelLibraryBucketHeader {
		if c.Region == "us-east-2" {
			return ownedHead{owner: headOwner, seen: &seen}
		}
		return &fakeLibHead{}
	}
	pol = &fakeRegionPolicyS3{policies: map[string]string{mlReplica: grantPolicy("km-account-link-east2-models-read")}}
	NewArtifactsPolicyS3Client = func(awssdk.Config) ArtifactsPolicyS3API {
		return ownedPolicy{fakeRegionPolicyS3: pol, owner: policyOwner}
	}
	return &seen, pol
}

// The regional HeadBucket and GetBucketPolicy both name the application
// account as the bucket's expected owner.
func TestApplyModelLibraryExportForLaunch_RegionalCallsNameApplicationAccount(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	const app = "123456789012" // mlConfig's application account
	heads, pol := installOwnedRegional(t, app, app)
	got := applyModelLibraryExportForLaunch(context.Background(), linkedMLConfig(), "us-east-2", v130Target(), awssdk.Config{Region: "us-east-1"}, nil)
	if got != mlReplica {
		t.Fatalf("got %q, want regional %q", got, mlReplica)
	}
	if strings.Join(*heads, ",") != app || strings.Join(pol.owners, ",") != app {
		t.Errorf("ExpectedBucketOwner: HeadBucket %v, GetBucketPolicy %v; want %s on each", *heads, pol.owners, app)
	}
}

// A regional bucket owned by another account — even one with a policy carrying
// the link's (guessable) Sid — is never exported: the create fails closed to
// the primary and says why.
func TestModelLibraryBucketForLaunch_OwnerMismatchFallsBackToPrimary(t *testing.T) {
	const app, squatter = "123456789012", "999988887777"
	for _, tc := range []struct{ name, headOwner, policyOwner string }{
		{"HeadBucket refuses", squatter, squatter},
		{"GetBucketPolicy refuses", app, squatter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
			installOwnedRegional(t, tc.headOwner, tc.policyOwner)
			var warn bytes.Buffer
			got := applyModelLibraryExportForLaunch(context.Background(), linkedMLConfig(), "us-east-2", v130Target(), awssdk.Config{Region: "us-east-1"}, &warn)
			if got != mlPrimary || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlPrimary {
				t.Fatalf("got %q env %q, want primary %q", got, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlPrimary)
			}
			msg := warn.String()
			if !strings.Contains(msg, mlReplica) || !strings.Contains(msg, "falling back") {
				t.Errorf("warning = %q", msg)
			}
			if tc.headOwner == squatter && !strings.Contains(msg, "not owned by the application account "+app) {
				t.Errorf("warning does not name the ownership failure: %q", msg)
			}
		})
	}
}
