package cmd_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	cmd "github.com/whereiskurt/klanker-maker/internal/app/cmd"
	"github.com/whereiskurt/klanker-maker/internal/app/config"
)

// gpu-launcher-account v1.0.0 named every resource per ACCOUNT, so a target
// account could hold one link — and, its launcher policy being pinned to the
// link's region, one region. A second `km account add` into the same account
// (live, 2026-12-08: a us-east-2 link into the management account that already
// held a us-east-1 one) failed with EntityAlreadyExists on the launcher role and
// BucketAlreadyOwnedByYou on the results bucket, after building its network.
// v1.1.0 suffixes the names with the link name; links enrolled under v1.0.0 keep
// an empty suffix so re-applying or removing them never renames a live role.

var nameSuffixLineRE = regexp.MustCompile(`(?m)^\s*name_suffix\s*=\s*"([^"]*)"`)

func renderedUnit(t *testing.T, home, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".km", "account-links", name, "terragrunt.hcl"))
	if err != nil {
		t.Fatalf("reading rendered unit: %v", err)
	}
	return string(data)
}

func renderedSuffix(t *testing.T, hcl string) string {
	t.Helper()
	m := nameSuffixLineRE.FindStringSubmatch(hcl)
	if m == nil {
		t.Fatalf("rendered unit has no name_suffix input:\n%s", hcl)
	}
	return m[1]
}

func TestAccountAdd_NewLinkSuffixesNamesWithLinkName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	installAccountSeams(t, &mockAccountRunner{}, &mockLinkStateS3{}, &mockLinkLockDynamoDB{}, testCaller)

	opts := baseAccountAddOpts("mgmt-use2")
	opts.Region = "us-east-2"
	if err := cmd.RunAccountAdd(&config.Config{}, opts, t.TempDir(), &discardWriter{}); err != nil {
		t.Fatalf("RunAccountAdd: %v", err)
	}
	hcl := renderedUnit(t, home, "mgmt-use2")
	if got := renderedSuffix(t, hcl); got != "-mgmt-use2" {
		t.Errorf("name_suffix = %q, want %q", got, "-mgmt-use2")
	}
	if !strings.Contains(hcl, filepath.Join("gpu-launcher-account", "v1.1.0")) {
		t.Errorf("new link must render against gpu-launcher-account v1.1.0:\n%s", hcl)
	}
}

// A link enrolled under v1.0.0 has a launcher literally named {prefix}-gpu-launcher.
// Re-applying it must keep those names, or terraform replaces a live role and
// bucket that the home install's config still points at.
func TestAccountAdd_ForceOnV100LinkKeepsUnsuffixedNames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	installAccountSeams(t, &mockAccountRunner{}, &mockLinkStateS3{}, &mockLinkLockDynamoDB{}, testCaller)

	opts := baseAccountAddOpts("mgmt-gpu")
	opts.Force = true
	if err := cmd.RunAccountAdd(enrolledCfg("mgmt-gpu"), opts, t.TempDir(), &discardWriter{}); err != nil {
		t.Fatalf("RunAccountAdd --force: %v", err)
	}
	if got := renderedSuffix(t, renderedUnit(t, home, "mgmt-gpu")); got != "" {
		t.Errorf("v1.0.0 link re-applied with name_suffix %q; want \"\" (no rename)", got)
	}
}

func TestAccountAdd_ForceOnV110LinkKeepsItsSuffix(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	installAccountSeams(t, &mockAccountRunner{}, &mockLinkStateS3{}, &mockLinkLockDynamoDB{}, testCaller)

	cfg := &config.Config{LaunchAccounts: map[string]config.LaunchAccountConfig{
		"mgmt-use2": {
			AccountID:       "222222222222",
			LauncherRoleARN: "arn:aws:iam::222222222222:role/km-gpu-launcher-mgmt-use2",
			BoxRoleARN:      "arn:aws:iam::222222222222:role/km-gpu-box-mgmt-use2",
		},
	}}
	opts := baseAccountAddOpts("mgmt-use2")
	opts.Force = true
	if err := cmd.RunAccountAdd(cfg, opts, t.TempDir(), &discardWriter{}); err != nil {
		t.Fatalf("RunAccountAdd --force: %v", err)
	}
	if got := renderedSuffix(t, renderedUnit(t, home, "mgmt-use2")); got != "-mgmt-use2" {
		t.Errorf("name_suffix = %q, want %q", got, "-mgmt-use2")
	}
}

// The link name now lands in IAM role and S3 bucket names. Reject what either
// would refuse BEFORE touching AWS — the alternative is a failed apply in the
// target account after the state backend and network already exist.
func TestAccountAdd_RejectsLinkNamesThatCannotBeResourceNames(t *testing.T) {
	for _, name := range []string{
		"Mgmt-GPU",                  // S3 bucket names are lowercase
		"mgmt_gpu",                  // underscore not allowed in a bucket name
		"-mgmt",                     // must start with a letter or digit
		"a234567890123456789012345", // 25 chars: over the 24 that keep the bucket within 63
		"",
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			runner := &mockAccountRunner{}
			installAccountSeams(t, runner, &mockLinkStateS3{FailIfCalled: t}, &mockLinkLockDynamoDB{FailIfCalled: t}, testCaller)
			opts := baseAccountAddOpts(name)
			opts.DryRun = false
			err := cmd.RunAccountAdd(&config.Config{}, opts, t.TempDir(), &discardWriter{})
			if err == nil || !strings.Contains(err.Error(), "link name") {
				t.Fatalf("want a link-name error, got %v", err)
			}
			if runner.PlanCalled || len(runner.Applied) > 0 {
				t.Error("an invalid name must not reach terraform")
			}
		})
	}
	// The longest legal name renders.
	home := t.TempDir()
	t.Setenv("HOME", home)
	installAccountSeams(t, &mockAccountRunner{}, &mockLinkStateS3{}, &mockLinkLockDynamoDB{}, testCaller)
	if err := cmd.RunAccountAdd(&config.Config{}, baseAccountAddOpts("a23456789012345678901234"), t.TempDir(), &discardWriter{}); err != nil {
		t.Errorf("24-char name rejected: %v", err)
	}
}

// A --dry-run initialises the unit with -backend=false, and terragrunt reused
// that cache on the real run, which then failed "Backend initialization
// required" (hit live, 2026-12-08). The real run must start from a clean cache.
func TestAccountAdd_RealRunClearsDryRunCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cache := filepath.Join(home, ".km", "account-links", "mgmt-use2", ".terragrunt-cache", "stale")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &mockAccountRunner{}
	installAccountSeams(t, runner, &mockLinkStateS3{}, &mockLinkLockDynamoDB{}, testCaller)
	opts := baseAccountAddOpts("mgmt-use2")
	opts.DryRun = false
	if err := cmd.RunAccountAdd(&config.Config{}, opts, t.TempDir(), &discardWriter{}); err != nil {
		t.Fatalf("RunAccountAdd: %v", err)
	}
	if !runner.PlanCalled {
		t.Fatal("expected a plan")
	}
	if _, err := os.Stat(filepath.Dir(cache)); !os.IsNotExist(err) {
		t.Errorf(".terragrunt-cache survived the real run (stat err = %v)", err)
	}
}

// `km account rm` regenerates a missing unit from the link record; it must
// render the same suffix the link was enrolled with, or terragrunt destroy
// plans against names that do not exist.
func TestAccountRm_RegeneratedUnitUsesTheLinksSuffix(t *testing.T) {
	for _, tc := range []struct{ launcher, want string }{
		{"arn:aws:iam::555566667777:role/km-gpu-launcher", ""},
		{"arn:aws:iam::555566667777:role/km-gpu-launcher-mgmt-gpu", "-mgmt-gpu"},
	} {
		t.Run(tc.launcher, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			installAccountRmSeams(t, &mockArtifactsPolicyS3{}, &mockAccountSSM{}, &mockAccountRmRunner{},
				&mockPurgeBucketS3{FailIfCalled: t}, &mockPurgeLockTableDynamoDB{FailIfCalled: t})
			repoRoot := t.TempDir()
			writeKMConfigYAML(t, repoRoot)
			cfg := linkedCfg("mgmt-gpu")
			link := cfg.LaunchAccounts["mgmt-gpu"]
			link.LauncherRoleARN = tc.launcher
			cfg.LaunchAccounts["mgmt-gpu"] = link

			opts := baseRmOpts("mgmt-gpu")
			opts.TargetAWSProfile = "target-admin"
			if err := cmd.RunAccountRm(cfg, opts, repoRoot, strings.NewReader(""), &discardWriter{}); err != nil {
				t.Fatalf("RunAccountRm: %v", err)
			}
			if got := renderedSuffix(t, renderedUnit(t, home, "mgmt-gpu")); got != tc.want {
				t.Errorf("regenerated name_suffix = %q, want %q", got, tc.want)
			}
		})
	}
}

// Every account-global name in v1.1.0 must carry the suffix — a name added
// later without it reintroduces the one-link-per-account collision — and with
// the suffix removed, v1.1.0's names must be exactly v1.0.0's, which is what
// lets a v1.0.0 link move onto v1.1.0 without terraform replacing anything.
func TestGPULauncherModuleV110_NamesCarrySuffixAndMatchV100WhenEmpty(t *testing.T) {
	root := filepath.Join("..", "..", "..", "infra", "modules", "gpu-launcher-account")
	nameLine := regexp.MustCompile(`(?m)^\s*(name|Name|creation_token|results_bucket_name)\s*=\s*"(\$\{var\.resource_prefix\}[^"]*)"`)

	collect := func(version string) []string {
		var out []string
		for _, f := range []string{"main.tf", "network.tf"} {
			data, err := os.ReadFile(filepath.Join(root, version, f))
			if err != nil {
				t.Fatalf("reading %s/%s: %v", version, f, err)
			}
			for _, m := range nameLine.FindAllStringSubmatch(string(data), -1) {
				out = append(out, m[1]+"="+m[2])
			}
		}
		sort.Strings(out)
		return out
	}

	v110 := collect("v1.1.0")
	if len(v110) < 15 {
		t.Fatalf("found only %d named resources in v1.1.0 — the scan is broken", len(v110))
	}
	var stripped []string
	for _, n := range v110 {
		if !strings.Contains(n, "${var.name_suffix}") {
			t.Errorf("v1.1.0 name lacks ${var.name_suffix}: %s", n)
		}
		stripped = append(stripped, strings.ReplaceAll(n, "${var.name_suffix}", ""))
	}
	sort.Strings(stripped)
	v100 := collect("v1.0.0")
	if strings.Join(stripped, "\n") != strings.Join(v100, "\n") {
		t.Errorf("v1.1.0 names with an empty suffix differ from v1.0.0:\nv1.1.0 (stripped):\n%s\nv1.0.0:\n%s",
			strings.Join(stripped, "\n"), strings.Join(v100, "\n"))
	}
}
