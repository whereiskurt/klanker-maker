package cmd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"gopkg.in/yaml.v3"

	cmd "github.com/whereiskurt/klanker-maker/internal/app/cmd"
	"github.com/whereiskurt/klanker-maker/internal/app/config"
)

const (
	regLibPrimary  = "km-models-111122223333-use1"
	regLibRegional = "km-models-111122223333-use2"
	regLibSid      = "km-account-link-east2-models-read"
	regLibBoxRole  = "arn:aws:iam::222233334444:role/km-gpu-box-east2"
)

// bucketPolicyStore is an in-memory, bucket-aware policy store that records
// which region's client wrote which bucket.
type bucketPolicyStore struct {
	region   string
	policies map[string]string // bucket -> policy JSON
	missing  map[string]bool   // buckets that do not exist
	puts     *[]string         // "region:bucket"
	owner    string            // owning account; "" = not enforced
	owners   *[]string         // ExpectedBucketOwner of every call
}

// checkOwner records the request's ExpectedBucketOwner and, like S3, refuses
// (403) when it does not name the bucket's owner.
func (b bucketPolicyStore) checkOwner(expected *string) error {
	*b.owners = append(*b.owners, aws.ToString(expected))
	if b.owner != "" && aws.ToString(expected) != b.owner {
		return &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	return nil
}

func (b bucketPolicyStore) GetBucketPolicy(_ context.Context, in *s3.GetBucketPolicyInput, _ ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error) {
	if err := b.checkOwner(in.ExpectedBucketOwner); err != nil {
		return nil, err
	}
	bucket := aws.ToString(in.Bucket)
	if b.missing[bucket] {
		return nil, &smithy.GenericAPIError{Code: "NoSuchBucket"}
	}
	p, ok := b.policies[bucket]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchBucketPolicy"}
	}
	return &s3.GetBucketPolicyOutput{Policy: aws.String(p)}, nil
}

func (b bucketPolicyStore) PutBucketPolicy(_ context.Context, in *s3.PutBucketPolicyInput, _ ...func(*s3.Options)) (*s3.PutBucketPolicyOutput, error) {
	if err := b.checkOwner(in.ExpectedBucketOwner); err != nil {
		return nil, err
	}
	bucket := aws.ToString(in.Bucket)
	b.policies[bucket] = aws.ToString(in.Policy)
	*b.puts = append(*b.puts, b.region+":"+bucket)
	return &s3.PutBucketPolicyOutput{}, nil
}

func (b bucketPolicyStore) DeleteBucketPolicy(_ context.Context, in *s3.DeleteBucketPolicyInput, _ ...func(*s3.Options)) (*s3.DeleteBucketPolicyOutput, error) {
	if err := b.checkOwner(in.ExpectedBucketOwner); err != nil {
		return nil, err
	}
	delete(b.policies, aws.ToString(in.Bucket))
	return &s3.DeleteBucketPolicyOutput{}, nil
}

// installRegionalPolicyStore points NewArtifactsPolicyS3Client at one shared
// store whose clients remember their region; returns the store's puts.
func installRegionalPolicyStore(t *testing.T, policies map[string]string, missing map[string]bool) *[]string {
	puts, _ := installOwnedRegionalPolicyStore(t, policies, missing, "")
	return puts
}

// installOwnedRegionalPolicyStore is installRegionalPolicyStore with the
// us-east-2 (regional) clients enforcing regionalOwner; it also returns the
// ExpectedBucketOwner every regional call sent.
func installOwnedRegionalPolicyStore(t *testing.T, policies map[string]string, missing map[string]bool, regionalOwner string) (*[]string, *[]string) {
	t.Helper()
	var puts, regionalOwners, homeOwners []string
	orig := cmd.NewArtifactsPolicyS3Client
	t.Cleanup(func() { cmd.NewArtifactsPolicyS3Client = orig })
	cmd.NewArtifactsPolicyS3Client = func(c aws.Config) cmd.ArtifactsPolicyS3API {
		if c.Region == "us-east-2" {
			return bucketPolicyStore{region: c.Region, policies: policies, missing: missing, puts: &puts, owner: regionalOwner, owners: &regionalOwners}
		}
		return bucketPolicyStore{region: c.Region, policies: policies, missing: missing, puts: &puts, owners: &homeOwners}
	}
	return &puts, &regionalOwners
}

func regionalLibraryCfg() *config.Config {
	return &config.Config{ResourcePrefix: "km", ArtifactsBucket: "km-artifacts-111122223333", ApplicationAccountID: "111122223333", PrimaryRegion: "us-east-1"}
}

// writeEast2Fragment writes a link fragment for "east2" in us-east-2 on version.
func writeEast2Fragment(t *testing.T, home, version string) {
	t.Helper()
	frag := cmd.AccountLinkFragment{
		Name: "east2", AccountID: "222233334444",
		LauncherRoleARN: "arn:aws:iam::222233334444:role/km-gpu-launcher-east2", BoxRoleARN: regLibBoxRole,
		ExternalID: "external-id", Region: "us-east-2",
		SubnetIDs: []string{"subnet-1"}, AvailabilityZones: []string{"us-east-2a"},
		InstanceTypes:            []string{"g6e.12xlarge"},
		StateBucket:              cmd.LinkStateBucketName("km", "222233334444", "use2"),
		LockTable:                cmd.LinkLockTableName("km", "use2"),
		StateKey:                 cmd.LinkStateKey("east2"),
		GPULauncherModuleVersion: version,
	}
	dir := filepath.Join(home, ".km", "account-links")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := yaml.Marshal(frag)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "east2.link.yaml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func registerEast2(t *testing.T, version string, headErrs map[string]error) (*[]string, map[string]string, *[]string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AWS_REGION", "us-east-1")
	writeEast2Fragment(t, home, version)
	installAccountRegisterSeams(t, &mockArtifactsPolicyS3{}, &mockAccountSSM{}, registerHomeCaller)
	policies := map[string]string{}
	puts := installRegionalPolicyStore(t, policies, nil)
	heads := cmd.SetModelLibraryHeadForTest(t, headErrs)
	repoRoot := t.TempDir()
	writeKMConfigYAML(t, repoRoot)
	var out bytes.Buffer
	if err := cmd.RunAccountRegister(regionalLibraryCfg(), baseRegisterOpts("east2"), repoRoot, &out); err != nil {
		t.Fatalf("RunAccountRegister: %v", err)
	}
	return puts, policies, heads, out.String()
}

func TestAccountRegister_WritesRegionalGrantWhenBucketExists(t *testing.T) {
	puts, policies, heads, _ := registerEast2(t, "v1.3.0", nil)
	if strings.Join(*heads, ",") != "us-east-2:"+regLibRegional+"@111122223333" {
		t.Errorf("HeadBucket calls = %v, want one in us-east-2 for %s", *heads, regLibRegional)
	}
	var regionalPut bool
	for _, p := range *puts {
		if strings.HasSuffix(p, ":"+regLibRegional) {
			regionalPut = true
			if p != "us-east-2:"+regLibRegional {
				t.Errorf("regional grant written through a %s client", p)
			}
		}
	}
	if !regionalPut {
		t.Fatalf("no grant written on %s; puts %v", regLibRegional, *puts)
	}
	var doc struct {
		Statement []struct {
			Sid       string
			Principal struct{ AWS string }
			Action    []string
			Resource  []string
		}
	}
	if err := json.Unmarshal([]byte(policies[regLibRegional]), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Statement) != 1 {
		t.Fatalf("regional policy = %s", policies[regLibRegional])
	}
	st := doc.Statement[0]
	if st.Sid != regLibSid || st.Principal.AWS != regLibBoxRole ||
		strings.Join(st.Action, ",") != "s3:GetObject,s3:ListBucket" ||
		strings.Join(st.Resource, ",") != "arn:aws:s3:::"+regLibRegional+",arn:aws:s3:::"+regLibRegional+"/*" {
		t.Errorf("regional grant = %+v", st)
	}
	// The primary still gets its own grant.
	if !strings.Contains(policies[regLibPrimary], regLibSid) {
		t.Errorf("primary library grant missing: %s", policies[regLibPrimary])
	}
}

func TestAccountRegister_SkipsRegionalGrantWhenMissing(t *testing.T) {
	puts, policies, heads, out := registerEast2(t, "v1.3.0", map[string]error{"us-east-2": &s3types.NotFound{}})
	if len(*heads) != 1 {
		t.Errorf("HeadBucket calls = %v", *heads)
	}
	if _, ok := policies[regLibRegional]; ok {
		t.Errorf("grant written on a missing bucket; puts %v", *puts)
	}
	if !strings.Contains(out, "km models region add us-east-2") {
		t.Errorf("output does not name the fix:\n%s", out)
	}
}

// A v1.2.0 link's box role cannot read the regional bucket: no check, no grant,
// and the output names the upgrade.
func TestAccountRegister_SkipsRegionalGrantForV120Link(t *testing.T) {
	_, policies, heads, out := registerEast2(t, "v1.2.0", nil)
	if len(*heads) != 0 {
		t.Errorf("HeadBucket called for a v1.2.0 link: %v", *heads)
	}
	if _, ok := policies[regLibRegional]; ok {
		t.Error("regional grant written for a v1.2.0 link")
	}
	if !strings.Contains(out, "km account add east2 --force") {
		t.Errorf("output does not name the upgrade:\n%s", out)
	}
}

func rmEast2(t *testing.T, policies map[string]string, missing map[string]bool) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_REGION", "us-east-1")
	installAccountRmSeams(t, &mockArtifactsPolicyS3{}, &mockAccountSSM{}, &mockAccountRmRunner{FailIfCalled: t},
		&mockPurgeBucketS3{FailIfCalled: t}, &mockPurgeLockTableDynamoDB{FailIfCalled: t})
	installRegionalPolicyStore(t, policies, missing)
	repoRoot := t.TempDir()
	writeKMConfigYAML(t, repoRoot)
	cfg := regionalLibraryCfg()
	cfg.LaunchAccounts = map[string]config.LaunchAccountConfig{"east2": {
		AccountID: "222233334444", Region: "us-east-2", BoxRoleARN: regLibBoxRole,
		ExternalIDSSM: "/km/launch-accounts/east2/external-id", GPULauncherModuleVersion: "v1.3.0",
	}}
	if err := cmd.RunAccountRm(cfg, baseRmOpts("east2"), repoRoot, strings.NewReader(""), &discardWriter{}); err != nil {
		t.Fatalf("RunAccountRm: %v", err)
	}
}

func TestAccountRm_RemovesRegionalGrant(t *testing.T) {
	keep := `{"Sid":"keep-me","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::222233334444:role/other"},"Action":["s3:GetObject"],"Resource":"arn:aws:s3:::x/*"}`
	mine := `{"Sid":"` + regLibSid + `","Effect":"Allow","Principal":{"AWS":"` + regLibBoxRole + `"},"Action":["s3:GetObject","s3:ListBucket"],"Resource":["arn:aws:s3:::b","arn:aws:s3:::b/*"]}`
	policies := map[string]string{regLibRegional: `{"Version":"2012-10-17","Statement":[` + keep + `,` + mine + `]}`}
	rmEast2(t, policies, nil)
	if p := policies[regLibRegional]; strings.Contains(p, regLibSid) || !strings.Contains(p, "keep-me") {
		t.Errorf("regional grant not removed cleanly: %s", p)
	}
}

// A regional bucket that was never created (or is already gone) does not stop rm.
func TestAccountRm_ToleratesMissingRegionalBucket(t *testing.T) {
	rmEast2(t, map[string]string{}, map[string]bool{regLibRegional: true})
}

// Every regional call made by register and rm (HeadBucket, Get/Put/Delete
// bucket policy) names the application account as the bucket's owner.
func TestAccountRegisterAndRm_RegionalCallsNameApplicationAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AWS_REGION", "us-east-1")
	writeEast2Fragment(t, home, "v1.3.0")
	installAccountRegisterSeams(t, &mockArtifactsPolicyS3{}, &mockAccountSSM{}, registerHomeCaller)
	policies := map[string]string{}
	_, owners := installOwnedRegionalPolicyStore(t, policies, nil, "111122223333")
	heads := cmd.SetModelLibraryHeadForTest(t, nil)
	repoRoot := t.TempDir()
	writeKMConfigYAML(t, repoRoot)
	if err := cmd.RunAccountRegister(regionalLibraryCfg(), baseRegisterOpts("east2"), repoRoot, &bytes.Buffer{}); err != nil {
		t.Fatalf("RunAccountRegister: %v", err)
	}
	if strings.Join(*heads, ",") != "us-east-2:"+regLibRegional+"@111122223333" {
		t.Errorf("HeadBucket = %v, want ExpectedBucketOwner 111122223333", *heads)
	}
	if !strings.Contains(policies[regLibRegional], regLibSid) {
		t.Fatalf("grant not written: %s", policies[regLibRegional])
	}
	n := len(*owners)
	if n < 2 {
		t.Fatalf("regional policy calls = %v, want a get and a put", *owners)
	}

	// rm, against the same store.
	rmEast2WithStore(t, policies, "111122223333")
	if strings.Contains(policies[regLibRegional], regLibSid) {
		t.Errorf("grant not removed: %s", policies[regLibRegional])
	}
	for _, o := range *owners {
		if o != "111122223333" {
			t.Errorf("regional ExpectedBucketOwner = %q, want 111122223333 (calls %v)", o, *owners)
		}
	}
}

// A same-named regional bucket owned by another account gets no grant on
// register. rm does not touch it either, but only warns: the earlier removal
// steps have already run by then, so aborting would leave the link half
// removed.
func TestAccountRegisterAndRm_RegionalBucketOwnedElsewhere(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AWS_REGION", "us-east-1")
	writeEast2Fragment(t, home, "v1.3.0")
	installAccountRegisterSeams(t, &mockArtifactsPolicyS3{}, &mockAccountSSM{}, registerHomeCaller)
	policies := map[string]string{}
	installOwnedRegionalPolicyStore(t, policies, nil, "999988887777")
	cmd.SetModelLibraryHeadForTest(t, map[string]error{"us-east-2": &smithy.GenericAPIError{Code: "Forbidden"}})
	repoRoot := t.TempDir()
	writeKMConfigYAML(t, repoRoot)
	var out bytes.Buffer
	if err := cmd.RunAccountRegister(regionalLibraryCfg(), baseRegisterOpts("east2"), repoRoot, &out); err != nil {
		t.Fatalf("RunAccountRegister: %v", err)
	}
	if _, ok := policies[regLibRegional]; ok {
		t.Error("grant written on a bucket owned by another account")
	}
	if !strings.Contains(out.String(), "not owned by the application account 111122223333") {
		t.Errorf("output does not name the ownership failure:\n%s", out.String())
	}

	rmOut, ssmc, err := rmEast2Run(t, map[string]string{regLibRegional: `{"Version":"2012-10-17","Statement":[]}`}, "999988887777")
	if err != nil {
		t.Fatalf("rm must finish despite the regional bucket, got %v", err)
	}
	if !strings.Contains(rmOut, "[warn]") || !strings.Contains(rmOut, regLibRegional) || !strings.Contains(rmOut, "not owned by the application account") {
		t.Errorf("rm output does not warn about %s:\n%s", regLibRegional, rmOut)
	}
	if strings.Join(ssmc.DeleteCalls, ",") != "/km/launch-accounts/east2/external-id" {
		t.Errorf("rm stopped before deleting the external id parameter: %v", ssmc.DeleteCalls)
	}
	if !strings.Contains(rmOut, `Removed launch account link "east2"`) {
		t.Errorf("rm did not remove the km-config.yaml entry:\n%s", rmOut)
	}
}

func rmEast2WithStore(t *testing.T, policies map[string]string, regionalOwner string) {
	t.Helper()
	if _, _, err := rmEast2Run(t, policies, regionalOwner); err != nil {
		t.Fatalf("RunAccountRm: %v", err)
	}
}

// rmEast2Run runs rm for east2 against policies, keeping the policy-client
// seam already installed when regionalOwner is "" and installing an
// owner-enforcing one otherwise. It returns rm's output and the SSM mock, so
// a caller can see how far rm got.
func rmEast2Run(t *testing.T, policies map[string]string, regionalOwner string) (string, *mockAccountSSM, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	origPol := cmd.NewArtifactsPolicyS3Client
	ssmc := &mockAccountSSM{}
	installAccountRmSeams(t, &mockArtifactsPolicyS3{}, ssmc, &mockAccountRmRunner{FailIfCalled: t},
		&mockPurgeBucketS3{FailIfCalled: t}, &mockPurgeLockTableDynamoDB{FailIfCalled: t})
	cmd.NewArtifactsPolicyS3Client = origPol // keep the caller's regional store
	if regionalOwner != "" {
		installOwnedRegionalPolicyStore(t, policies, nil, regionalOwner)
	}
	repoRoot := t.TempDir()
	writeKMConfigYAML(t, repoRoot)
	cfg := regionalLibraryCfg()
	cfg.LaunchAccounts = map[string]config.LaunchAccountConfig{"east2": {
		AccountID: "222233334444", Region: "us-east-2", BoxRoleARN: regLibBoxRole,
		ExternalIDSSM: "/km/launch-accounts/east2/external-id", GPULauncherModuleVersion: "v1.3.0",
	}}
	var out bytes.Buffer
	err := cmd.RunAccountRm(cfg, baseRmOpts("east2"), repoRoot, strings.NewReader(""), &out)
	return out.String(), ssmc, err
}
