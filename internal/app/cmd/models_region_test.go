package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
)

// fakeModelsRegionRunner records which terragrunt verbs ran against which unit.
type fakeModelsRegionRunner struct {
	planned, applied []string
}

func (f *fakeModelsRegionRunner) Plan(_ context.Context, dir string) error {
	f.planned = append(f.planned, dir)
	return nil
}

func (f *fakeModelsRegionRunner) Apply(_ context.Context, dir string) error {
	f.applied = append(f.applied, dir)
	return nil
}

// fakeRegionPolicyS3 is an in-memory bucket policy store for one region.
type fakeRegionPolicyS3 struct {
	region   string
	policies map[string]string // bucket -> policy JSON
	owners   []string          // ExpectedBucketOwner of every call
}

func (f *fakeRegionPolicyS3) GetBucketPolicy(_ context.Context, in *s3.GetBucketPolicyInput, _ ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error) {
	f.owners = append(f.owners, awssdk.ToString(in.ExpectedBucketOwner))
	p, ok := f.policies[awssdk.ToString(in.Bucket)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchBucketPolicy"}
	}
	return &s3.GetBucketPolicyOutput{Policy: awssdk.String(p)}, nil
}

func (f *fakeRegionPolicyS3) PutBucketPolicy(_ context.Context, in *s3.PutBucketPolicyInput, _ ...func(*s3.Options)) (*s3.PutBucketPolicyOutput, error) {
	f.owners = append(f.owners, awssdk.ToString(in.ExpectedBucketOwner))
	f.policies[awssdk.ToString(in.Bucket)] = awssdk.ToString(in.Policy)
	return &s3.PutBucketPolicyOutput{}, nil
}

func (f *fakeRegionPolicyS3) DeleteBucketPolicy(_ context.Context, in *s3.DeleteBucketPolicyInput, _ ...func(*s3.Options)) (*s3.DeleteBucketPolicyOutput, error) {
	delete(f.policies, awssdk.ToString(in.Bucket))
	return &s3.DeleteBucketPolicyOutput{}, nil
}

// installModelsRegionFakes points the runner and policy-client seams at fakes,
// and HOME at a temp dir so the unit is written there. It returns the runner
// and the region each policy client was built for.
func installModelsRegionFakes(t *testing.T) (*fakeModelsRegionRunner, *fakeRegionPolicyS3, *[]string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	runner := &fakeModelsRegionRunner{}
	origRunner, origS3 := NewModelsRegionRunnerFunc, NewModelsRegionPolicyS3Func
	t.Cleanup(func() { NewModelsRegionRunnerFunc, NewModelsRegionPolicyS3Func = origRunner, origS3 })
	NewModelsRegionRunnerFunc = func(string, string) ModelsRegionRunner { return runner }
	pol := &fakeRegionPolicyS3{policies: map[string]string{}}
	var regions []string
	NewModelsRegionPolicyS3Func = func(_ context.Context, region string) (ArtifactsPolicyS3API, error) {
		regions = append(regions, region)
		pol.region = region
		return pol, nil
	}
	return runner, pol, &regions
}

func modelsRegionTestConfig() *config.Config {
	return &config.Config{
		ResourcePrefix:       "km",
		PrimaryRegion:        "us-east-1",
		ApplicationAccountID: "111122223333",
	}
}

func TestGenerateModelLibraryRegionHCL_ProviderRegionAndHomeBackend(t *testing.T) {
	hclText := GenerateModelLibraryRegionHCL(ModelLibraryRegionHCLParams{
		RepoRoot:     "/repo",
		ModuleSource: "/repo/infra/modules/model-library/v1.0.0",
		Region:       "us-east-2",
		RegionLabel:  "use2",
		BucketName:   "km-models-111122223333-use2",
		StateBucket:  "tf-km-state-use1",
		StateRegion:  "us-east-1",
		LockTable:    "tf-km-locks-use1",
		StateKey:     "tf-km/use2/model-library/terraform.tfstate",
		Tags:         map[string]string{"km:component": "km-model-library", "km:managed": "true"},
	})

	if _, diags := hclsyntax.ParseConfig([]byte(hclText), "terragrunt.hcl", hcl.Pos{Line: 1, Column: 1}); diags.HasErrors() {
		t.Fatalf("generated HCL does not parse: %s\n%s", diags.Error(), hclText)
	}
	if formatted := string(hclwrite.Format([]byte(hclText))); formatted != hclText {
		t.Errorf("generated HCL is not hcl-formatted; terragrunt hcl format --check would fail:\n%s", hclText)
	}
	for _, want := range []string{
		`region = "us-east-2"`, // provider
		`bucket         = "tf-km-state-use1"`,
		`region         = "us-east-1"`, // backend: the HOME region
		`dynamodb_table = "tf-km-locks-use1"`,
		`source = "/repo/infra/modules/model-library/v1.0.0"`,
		`bucket_name = "km-models-111122223333-use2"`,
		`version = "6.46.0"`,
		`version = "4.3.0"`,
		`required_version = ">= 1.7.0"`,
		`"km:component" = "km-model-library"`,
	} {
		if !strings.Contains(hclText, want) {
			t.Errorf("generated HCL missing %q\n%s", want, hclText)
		}
	}
	if !strings.Contains(hclText, "/use2/model-library/") {
		t.Errorf("state key does not name the target region's label:\n%s", hclText)
	}
	if strings.Contains(hclText, `include "`) || strings.Contains(hclText, "find_in_parent_folders") {
		t.Errorf("unit must be self-contained (it lives outside the repo):\n%s", hclText)
	}
}

func TestRunModelsRegionAdd_RefusesPrimaryRegion(t *testing.T) {
	runner, _, _ := installModelsRegionFakes(t)
	err := RunModelsRegionAdd(modelsRegionTestConfig(), "us-east-1", false, t.TempDir(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "primary") {
		t.Fatalf("want a primary-region refusal, got %v", err)
	}
	if len(runner.planned)+len(runner.applied) != 0 {
		t.Fatalf("terragrunt ran for a refused region: %+v", runner)
	}
}

func TestRunModelsRegionAdd_RefusesMalformedRegion(t *testing.T) {
	for _, region := range []string{"use2", "US-EAST-2", "us-east", "", "us-east-2; rm"} {
		runner, _, _ := installModelsRegionFakes(t)
		err := RunModelsRegionAdd(modelsRegionTestConfig(), region, false, t.TempDir(), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "not an AWS region name") {
			t.Errorf("%q: want a malformed-region refusal, got %v", region, err)
		}
		if len(runner.planned)+len(runner.applied) != 0 {
			t.Errorf("%q: terragrunt ran for a refused region", region)
		}
	}
}

func TestRunModelsRegionAdd_GrantsOnlyV13LinksInRegion(t *testing.T) {
	runner, pol, regions := installModelsRegionFakes(t)
	cfg := modelsRegionTestConfig()
	cfg.LaunchAccounts = map[string]config.LaunchAccountConfig{
		"use2-new": {Region: "us-east-2", BoxRoleARN: "arn:aws:iam::222233334444:role/km-gpu-box-use2-new", GPULauncherModuleVersion: "v1.3.0"},
		"use2-old": {Region: "us-east-2", BoxRoleARN: "arn:aws:iam::222233334444:role/km-gpu-box-use2-old", GPULauncherModuleVersion: "v1.2.0"},
		"use1-new": {Region: "us-east-1", BoxRoleARN: "arn:aws:iam::222233334444:role/km-gpu-box-use1-new", GPULauncherModuleVersion: "v1.3.0"},
	}
	out := &bytes.Buffer{}
	repo := t.TempDir()
	if err := RunModelsRegionAdd(cfg, "us-east-2", false, repo, out); err != nil {
		t.Fatalf("RunModelsRegionAdd: %v\n%s", err, out)
	}

	home, _ := os.UserHomeDir()
	unit := filepath.Join(home, ".km", "model-library", "use2")
	if len(runner.applied) != 1 || runner.applied[0] != unit {
		t.Fatalf("want one apply of %s, got %v", unit, runner.applied)
	}
	if _, err := os.Stat(filepath.Join(unit, "terragrunt.hcl")); err != nil {
		t.Fatalf("unit not written: %v", err)
	}

	for _, r := range *regions {
		if r != "us-east-2" {
			t.Errorf("bucket policy client built for %q; the new bucket lives in us-east-2", r)
		}
	}
	raw, ok := pol.policies["km-models-111122223333-use2"]
	if !ok {
		t.Fatalf("no policy written on the regional bucket; policies=%v", pol.policies)
	}
	var doc artifactsPolicyDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("policy: %v", err)
	}
	var sids []string
	for _, s := range doc.Statement {
		sids = append(sids, s.Sid)
	}
	if len(sids) != 1 || sids[0] != modelLibraryGrantSid("km", "use2-new") {
		t.Fatalf("want exactly the use2-new grant, got sids %v", sids)
	}
	if !strings.Contains(out.String(), "km models sync --region us-east-2") {
		t.Errorf("missing next step:\n%s", out)
	}
	// Every policy call names the application account as the bucket's owner.
	if len(pol.owners) == 0 {
		t.Fatal("no bucket-policy call recorded")
	}
	for _, o := range pol.owners {
		if o != "111122223333" {
			t.Errorf("ExpectedBucketOwner = %q, want 111122223333", o)
		}
	}
}

func TestRunModelsRegionAdd_DryRunAppliesNothing(t *testing.T) {
	runner, pol, regions := installModelsRegionFakes(t)
	cfg := modelsRegionTestConfig()
	cfg.LaunchAccounts = map[string]config.LaunchAccountConfig{
		"use2-new": {Region: "us-east-2", BoxRoleARN: "arn:aws:iam::222233334444:role/km-gpu-box-use2-new", GPULauncherModuleVersion: "v1.3.0"},
	}
	out := &bytes.Buffer{}
	if err := RunModelsRegionAdd(cfg, "us-east-2", true, t.TempDir(), out); err != nil {
		t.Fatalf("RunModelsRegionAdd: %v\n%s", err, out)
	}
	if len(runner.planned) != 1 {
		t.Fatalf("dry run should plan once, planned %v", runner.planned)
	}
	if len(runner.applied) != 0 {
		t.Fatalf("dry run applied: %v", runner.applied)
	}
	if len(*regions) != 0 || len(pol.policies) != 0 {
		t.Fatalf("dry run touched bucket policies: regions=%v policies=%v", *regions, pol.policies)
	}
	if !strings.Contains(out.String(), "--dry-run=false") {
		t.Errorf("dry run should say how to apply:\n%s", out)
	}
}
