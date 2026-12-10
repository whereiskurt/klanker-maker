package cmd_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	cmd "github.com/whereiskurt/klanker-maker/internal/app/cmd"
	"github.com/whereiskurt/klanker-maker/internal/app/config"
)

// The library grant must reach BOTH the box role's own policy and its
// permissions boundary — the boundary is the whole containment in an
// SCP-exempt account, so a grant missing from it is silently inert — and it
// must be exactly GetObject on the objects + ListBucket on the bucket.
func TestGPULauncherV120_LibraryReadInPolicyAndBoundary(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "infra", "modules", "gpu-launcher-account", "v1.2.0")
	raw, err := os.ReadFile(filepath.Join(dir, "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	main := string(raw)

	// Both the inline policy and the boundary must concat the library statements.
	policy := regexp.MustCompile(`(?s)resource "aws_iam_role_policy" "box".*?\n}\n`).FindString(main)
	boundary := regexp.MustCompile(`(?s)resource "aws_iam_policy" "box_boundary".*?\n}\n`).FindString(main)
	if policy == "" || boundary == "" {
		t.Fatalf("could not locate box policy (%d bytes) / boundary (%d bytes) resources", len(policy), len(boundary))
	}
	for name, body := range map[string]string{"box policy": policy, "box_boundary": boundary} {
		if !strings.Contains(body, "local.box_library_statements") {
			t.Errorf("%s does not include local.box_library_statements", name)
		}
	}

	// The local: conditional on the var, and nothing wider than the two reads.
	loc := regexp.MustCompile(`(?s)box_library_statements = (.*?)\] : \[\]`).FindStringSubmatch(main)
	if loc == nil {
		t.Fatal("box_library_statements local not found / not conditional with an empty-list else")
	}
	if !strings.Contains(main, `box_library_statements = var.model_library_bucket_arn != "" ?`) {
		t.Error("library statements must be gated on var.model_library_bucket_arn != \"\"")
	}
	body := loc[1]
	var actions []string
	for _, m := range regexp.MustCompile(`Action\s*=\s*\[([^\]]*)\]`).FindAllStringSubmatch(body, -1) {
		for _, a := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
			actions = append(actions, a[1])
		}
	}
	sort.Strings(actions)
	if strings.Join(actions, ",") != "s3:GetObject,s3:ListBucket" {
		t.Errorf("library statements actions = %v, want exactly s3:GetObject and s3:ListBucket", actions)
	}
	for _, m := range regexp.MustCompile(`Resource\s*=\s*([^\n]+)`).FindAllStringSubmatch(body, -1) {
		if m[1] != `"${var.model_library_bucket_arn}/*"` && m[1] != `var.model_library_bucket_arn` {
			t.Errorf("library statement resource %q is wider than the library", m[1])
		}
	}
	if strings.Contains(body, "*\"") && strings.Count(body, "/*\"") != 1 {
		t.Errorf("unexpected wildcard in library statements: %s", body)
	}

	vars, _ := os.ReadFile(filepath.Join(dir, "variables.tf"))
	if !regexp.MustCompile(`(?s)variable "model_library_bucket_arn" \{.*?default\s*=\s*""`).Match(vars) {
		t.Error(`variable model_library_bucket_arn missing or default is not ""`)
	}
}

func TestGPULauncherModuleV120_NamesCarrySuffixAndMatchV100WhenEmpty(t *testing.T) {
	root := filepath.Join("..", "..", "..", "infra", "modules", "gpu-launcher-account")
	nameLine := regexp.MustCompile(`(?m)^\s*(name|Name|creation_token|results_bucket_name)\s*=\s*"(\$\{var\.resource_prefix\}[^"]*)"`)
	collect := func(version string) []string {
		var out []string
		for _, f := range []string{"main.tf", "network.tf"} {
			data, err := os.ReadFile(filepath.Join(root, version, f))
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range nameLine.FindAllStringSubmatch(string(data), -1) {
				out = append(out, m[1]+"="+m[2])
			}
		}
		sort.Strings(out)
		return out
	}
	v120 := collect("v1.2.0")
	if len(v120) < 15 {
		t.Fatalf("found only %d named resources in v1.2.0", len(v120))
	}
	var stripped []string
	for _, n := range v120 {
		if !strings.Contains(n, "${var.name_suffix}") {
			t.Errorf("v1.2.0 name lacks ${var.name_suffix}: %s", n)
		}
		stripped = append(stripped, strings.ReplaceAll(n, "${var.name_suffix}", ""))
	}
	sort.Strings(stripped)
	if strings.Join(stripped, "\n") != strings.Join(collect("v1.0.0"), "\n") {
		t.Error("v1.2.0 names with an empty suffix differ from v1.0.0")
	}
}

func TestGenerateAccountLinkHCL_PassesModelLibraryARN(t *testing.T) {
	with := cmd.GenerateAccountLinkHCL(cmd.AccountLinkHCLParams{ModelLibraryBucketARN: "arn:aws:s3:::km-models-123-use1"})
	if !strings.Contains(with, `model_library_bucket_arn         = "arn:aws:s3:::km-models-123-use1"`) {
		t.Errorf("unit does not carry the library ARN:\n%s", with)
	}
	without := cmd.GenerateAccountLinkHCL(cmd.AccountLinkHCLParams{})
	if !strings.Contains(without, `model_library_bucket_arn         = ""`) {
		t.Error("unit with no library must render an empty model_library_bucket_arn")
	}
}

func libraryCfg() *config.Config {
	return &config.Config{ResourcePrefix: "km", ArtifactsBucket: "km-artifacts-123", ApplicationAccountID: "123456789012", PrimaryRegion: "us-east-1"}
}

func TestAccountRegister_AddsLibraryReadGrant(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	frag := writeLinkFragment(t, home, "mgmt-gpu")
	s3c := &mockArtifactsPolicyS3{}
	installAccountRegisterSeams(t, s3c, &mockAccountSSM{}, registerHomeCaller)
	repoRoot := t.TempDir()
	writeKMConfigYAML(t, repoRoot)

	cfg := libraryCfg()
	lib := cfg.GetModelLibraryBucket()
	if lib == "" {
		t.Fatal("test config has no library bucket")
	}
	if err := cmd.RunAccountRegister(cfg, baseRegisterOpts("mgmt-gpu"), repoRoot, &discardWriter{}); err != nil {
		t.Fatalf("RunAccountRegister: %v", err)
	}
	// Mock is bucket-agnostic: the last put is the library's. It must hold the
	// library Sid, with exactly the two read actions on bucket + bucket/*.
	var doc struct {
		Statement []struct {
			Sid       string
			Effect    string
			Principal struct{ AWS string }
			Action    []string
			Resource  []string
		}
	}
	last := s3c.PutCalls[len(s3c.PutCalls)-1]
	if err := json.Unmarshal([]byte(last), &doc); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, st := range doc.Statement {
		if st.Sid != "km-account-link-mgmt-gpu-models-read" {
			continue
		}
		found = true
		if st.Principal.AWS != frag.BoxRoleARN || st.Effect != "Allow" {
			t.Errorf("bad principal/effect: %+v", st)
		}
		if strings.Join(st.Action, ",") != "s3:GetObject,s3:ListBucket" {
			t.Errorf("actions = %v", st.Action)
		}
		if strings.Join(st.Resource, ",") != "arn:aws:s3:::"+lib+",arn:aws:s3:::"+lib+"/*" {
			t.Errorf("resources = %v", st.Resource)
		}
	}
	if !found {
		t.Errorf("no models-read statement in %s", last)
	}
	if len(s3c.PutCalls) != 2 {
		t.Errorf("want 2 puts (artifacts + library), got %d", len(s3c.PutCalls))
	}
}

func TestAccountRm_RemovesLibraryGrant(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	existing := `{"Version":"2012-10-17","Statement":[` +
		`{"Sid":"keep-me","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111111111111:role/other"},"Action":["s3:GetObject"],"Resource":"arn:aws:s3:::x/*"},` +
		`{"Sid":"km-account-link-mgmt-gpu-models-read","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::555566667777:role/km-gpu-box"},"Action":["s3:GetObject","s3:ListBucket"],"Resource":["arn:aws:s3:::b","arn:aws:s3:::b/*"]}]}`
	s3c := &mockArtifactsPolicyS3{ExistingPolicy: existing}
	installAccountRmSeams(t, s3c, &mockAccountSSM{}, &mockAccountRmRunner{FailIfCalled: t},
		&mockPurgeBucketS3{FailIfCalled: t}, &mockPurgeLockTableDynamoDB{FailIfCalled: t})
	repoRoot := t.TempDir()
	writeKMConfigYAML(t, repoRoot)

	cfg := linkedCfg("mgmt-gpu")
	cfg.ApplicationAccountID = "123456789012"
	cfg.PrimaryRegion = "us-east-1"
	if err := cmd.RunAccountRm(cfg, baseRmOpts("mgmt-gpu"), repoRoot, strings.NewReader(""), &discardWriter{}); err != nil {
		t.Fatalf("RunAccountRm: %v", err)
	}
	if strings.Contains(s3c.ExistingPolicy, "models-read") || !strings.Contains(s3c.ExistingPolicy, "keep-me") {
		t.Errorf("library grant not removed cleanly: %s", s3c.ExistingPolicy)
	}
}
