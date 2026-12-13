package cmd_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whereiskurt/klanker-maker/internal/app/cmd"
	"github.com/whereiskurt/klanker-maker/internal/app/config"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
)

func TestModelLibraryModule_BucketHardening(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "infra", "modules", "model-library", "v1.0.0", "main.tf"))
	if err != nil {
		t.Fatalf("read main.tf: %v", err)
	}
	src := string(b)
	for _, want := range []string{
		"prevent_destroy = true",
		`status = "Enabled"`,
		"BucketOwnerEnforced",
		"block_public_acls       = true",
		"block_public_policy     = true",
		"ignore_public_acls      = true",
		"restrict_public_buckets = true",
		"noncurrent_days = 30",
		`id     = "expire-stale-incoming"`,
		`prefix = "incoming/"`,
		`sse_algorithm = "AES256"`,
		"count",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("main.tf missing %q", want)
		}
	}
}

// The stale-incoming rule expires CURRENT versions under incoming/ only.
func TestModelLibraryModule_IncomingExpiresAfterSevenDays(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "infra", "modules", "model-library", "v1.0.0", "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, `id     = "expire-stale-incoming"`)
	if i < 0 {
		t.Fatal("expire-stale-incoming rule missing")
	}
	rule := src[i:]
	if j := strings.Index(rule, "\n  rule {"); j >= 0 {
		rule = rule[:j]
	}
	for _, want := range []string{`prefix = "incoming/"`, "expiration {", "days = 7"} {
		if !strings.Contains(rule, want) {
			t.Errorf("expire-stale-incoming rule missing %q:\n%s", want, rule)
		}
	}
	if strings.Contains(rule, "noncurrent") {
		t.Error("expire-stale-incoming must expire current versions, not noncurrent")
	}
}

func TestRegionalModules_ModelLibraryIsPrimaryOnlyAndKept(t *testing.T) {
	mods := cmd.RegionalModules(t.TempDir())
	idx := map[string]int{}
	for i, m := range mods {
		idx[m.Name] = i
	}
	i, ok := idx["model-library"]
	if !ok {
		t.Fatal("model-library not in regionalModules()")
	}
	if !mods[i].PrimaryRegionOnly || !mods[i].KeepOnUninit {
		t.Errorf("model-library primaryRegionOnly=%v keepOnUninit=%v, want both true", mods[i].PrimaryRegionOnly, mods[i].KeepOnUninit)
	}
	if i > idx["create-handler"] {
		t.Errorf("model-library (%d) must precede create-handler (%d)", i, idx["create-handler"])
	}
	found := false
	for _, e := range mods[i].EnvReqs {
		found = found || e == "KM_MODEL_LIBRARY_BUCKET"
	}
	if !found {
		t.Error("model-library must require KM_MODEL_LIBRARY_BUCKET so an empty name never creates a bucket")
	}
}

func TestUninit_SkipsKeptModules(t *testing.T) {
	runner := &mockUninitRunner{}
	lister := &mockUninitLister{records: []kmaws.SandboxRecord{}}
	cfg := &config.Config{StateBucket: "my-bucket", ApplicationAccountID: "123456789012", PrimaryRegion: "us-east-1"}

	var runErr error
	out := captureStdout(t, func() {
		runErr = cmd.RunUninitWithDeps(cfg, runner, lister, nil, "us-east-1", cmd.UninitOpts{})
	})
	if runErr != nil {
		t.Fatalf("uninit: %v", runErr)
	}
	for _, c := range append(runner.calls, runner.reconfigureCalls...) {
		if strings.HasSuffix(c, "model-library") {
			t.Errorf("uninit touched model-library: %s", c)
		}
	}
	for _, want := range []string{cfg.GetModelLibraryBucket(), "aws s3 rb"} {
		if !strings.Contains(out, want) {
			t.Errorf("uninit output missing %q:\n%s", want, out)
		}
	}
}

func TestInit_PrimaryOnlyModuleSkippedInOtherRegion(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "km-models-123456789012-use1")
	t.Setenv("KM_REGION", "us-east-1")
	t.Setenv("KM_ARTIFACTS_BUCKET", "b")

	for _, tc := range []struct {
		region string
		want   bool
	}{{"us-east-1", true}, {"us-west-2", false}} {
		repoRoot := t.TempDir()
		label := map[string]string{"us-east-1": "use1", "us-west-2": "usw2"}[tc.region]
		if err := os.MkdirAll(filepath.Join(repoRoot, "infra", "live", label, "model-library"), 0o755); err != nil {
			t.Fatal(err)
		}
		mock := &mockRunner{}
		captureStdout(t, func() {
			if err := cmd.RunInitWithRunner(mock, repoRoot, tc.region); err != nil {
				t.Fatalf("init %s: %v", tc.region, err)
			}
		})
		got := false
		for _, a := range mock.applied {
			got = got || strings.HasSuffix(a, "model-library")
		}
		if got != tc.want {
			t.Errorf("region %s: model-library applied=%v, want %v (applied=%v)", tc.region, got, tc.want, mock.applied)
		}
	}
}

// The create-handler's HeadBucket grant must cover every library bucket of this
// install (primary and replicas, one per region label) and nothing more: actions
// exactly s3:ListBucket (HeadBucket) and s3:GetBucketPolicy (the linked-launch
// grant check), resource exactly the prefix/account pattern whose only
// wildcard is the trailing region label.
func TestCreateHandlerModule_ModelLibraryHeadCoversReplicas(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "infra", "modules", "create-handler", "v1.0.0", "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, `resource "aws_iam_role_policy" "model_library_head" {`)
	if i < 0 {
		t.Fatal("model_library_head policy missing")
	}
	block := src[i:]
	if j := strings.Index(block, "\n}\n"); j >= 0 {
		block = block[:j]
	}
	if !strings.Contains(block, `count = var.model_library_bucket != "" ? 1 : 0`) {
		t.Error("model_library_head must stay count-gated on var.model_library_bucket")
	}
	if strings.Count(block, "Action") != 1 || !strings.Contains(block, `Action   = ["s3:ListBucket", "s3:GetBucketPolicy"]`) {
		t.Errorf("actions must be exactly s3:ListBucket and s3:GetBucketPolicy:\n%s", block)
	}
	const want = `Resource = "arn:aws:s3:::${var.resource_prefix}-models-${data.aws_caller_identity.current.account_id}-*"`
	if strings.Count(block, "Resource") != 1 || !strings.Contains(block, want) {
		t.Errorf("resource must be exactly %s:\n%s", want, block)
	}
	if strings.Count(block, "*") != 1 {
		t.Errorf("the trailing region-label wildcard must be the only '*':\n%s", block)
	}
	if !strings.HasPrefix(strings.TrimSpace(src), `data "aws_caller_identity" "current"`) {
		t.Error("main.tf must declare data.aws_caller_identity.current")
	}
}
