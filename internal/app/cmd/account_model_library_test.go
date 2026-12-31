package cmd_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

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

// ======================== gpu-launcher-account v1.3.0 ========================

const (
	v130Primary  = "arn:aws:s3:::km-models-111122223333-use1"
	v130Regional = "arn:aws:s3:::km-models-111122223333-use2"
)

// gpuLauncherMain parses one version's main.tf.
func gpuLauncherMain(t *testing.T, version string) *hclsyntax.Body {
	t.Helper()
	path := filepath.Join("..", "..", "..", "infra", "modules", "gpu-launcher-account", version, "main.tf")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, diags := hclsyntax.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("parse %s: %s", path, diags.Error())
	}
	return f.Body.(*hclsyntax.Body)
}

// libraryStatements evaluates a version's box_library_statements local with
// the given library vars, resolving the other locals it references, and
// returns the statements with Resource normalised to a list. A one-item list
// and a bare string are the same IAM policy (and the AWS provider compares
// policies by equivalence), so the comparison is semantic, not textual.
func libraryStatements(t *testing.T, version, primary, regional string) []map[string]any {
	t.Helper()
	locals := map[string]hcl.Expression{}
	for _, blk := range gpuLauncherMain(t, version).Blocks {
		if blk.Type == "locals" {
			for name, attr := range blk.Body.Attributes {
				locals[name] = attr.Expr
			}
		}
	}
	vars := map[string]cty.Value{"model_library_bucket_arn": cty.StringVal(primary)}
	if version != "v1.2.0" {
		vars["model_library_regional_bucket_arn"] = cty.StringVal(regional)
	}
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{"var": cty.ObjectVal(vars)}}
	localVals := map[string]cty.Value{}
	if expr, ok := locals["library_bucket_arns"]; ok {
		v, diags := expr.Value(ctx)
		if diags.HasErrors() {
			t.Fatalf("%s: evaluate library_bucket_arns: %s", version, diags.Error())
		}
		localVals["library_bucket_arns"] = v
		ctx.Variables["local"] = cty.ObjectVal(localVals)
	}
	expr, ok := locals["box_library_statements"]
	if !ok {
		t.Fatalf("%s: local box_library_statements missing", version)
	}
	val, diags := expr.Value(ctx)
	if diags.HasErrors() {
		t.Fatalf("%s: evaluate box_library_statements: %s", version, diags.Error())
	}
	raw, err := ctyjson.Marshal(val, val.Type())
	if err != nil {
		t.Fatal(err)
	}
	var stmts []map[string]any
	if err := json.Unmarshal(raw, &stmts); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	for _, st := range stmts {
		if s, ok := st["Resource"].(string); ok {
			st["Resource"] = []any{s}
		}
	}
	return stmts
}

// resourcesFor returns the Resource list of the statement granting action.
func resourcesFor(t *testing.T, stmts []map[string]any, action string) []string {
	t.Helper()
	for _, st := range stmts {
		acts, _ := st["Action"].([]any)
		if len(acts) == 1 && acts[0] == action {
			var out []string
			for _, r := range st["Resource"].([]any) {
				out = append(out, r.(string))
			}
			return out
		}
	}
	t.Fatalf("no statement granting exactly %s in %v", action, stmts)
	return nil
}

// Both library ARNs reach GetObject (objects) and ListBucket (buckets), and the
// one local still feeds the box policy AND its permissions boundary.
func TestGPULauncherV130_LibraryStatementsCoverBothBuckets(t *testing.T) {
	stmts := libraryStatements(t, "v1.3.0", v130Primary, v130Regional)
	if len(stmts) != 2 {
		t.Fatalf("want 2 library statements, got %d: %v", len(stmts), stmts)
	}
	if got := strings.Join(resourcesFor(t, stmts, "s3:GetObject"), ","); got != v130Primary+"/*,"+v130Regional+"/*" {
		t.Errorf("GetObject resources = %s", got)
	}
	if got := strings.Join(resourcesFor(t, stmts, "s3:ListBucket"), ","); got != v130Primary+","+v130Regional {
		t.Errorf("ListBucket resources = %s", got)
	}

	for _, blk := range gpuLauncherMain(t, "v1.3.0").Blocks {
		if blk.Type != "resource" || len(blk.Labels) != 2 {
			continue
		}
		key := blk.Labels[0] + "." + blk.Labels[1]
		if key != "aws_iam_role_policy.box" && key != "aws_iam_policy.box_boundary" {
			continue
		}
		attr, ok := blk.Body.Attributes["policy"]
		if !ok {
			t.Fatalf("%s has no policy", key)
		}
		var feeds bool
		for _, tr := range attr.Expr.Variables() {
			if len(tr) == 2 && tr.RootName() == "local" {
				if a, ok := tr[1].(hcl.TraverseAttr); ok && a.Name == "box_library_statements" {
					feeds = true
				}
			}
		}
		if !feeds {
			t.Errorf("%s does not include local.box_library_statements", key)
		}
	}

	vars, err := os.ReadFile(filepath.Join("..", "..", "..", "infra", "modules", "gpu-launcher-account", "v1.3.0", "variables.tf"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?s)variable "model_library_regional_bucket_arn" \{.*?default\s*=\s*""`).Match(vars) {
		t.Error(`variable model_library_regional_bucket_arn missing or default is not ""`)
	}
}

// With no regional bucket, v1.3.0 renders exactly v1.2.0's library statements,
// and with no library at all, none — so a v1.2.0 link re-applied without a
// regional bucket changes nothing in its policy.
func TestGPULauncherV130_EmptyRegionalIsV120Shape(t *testing.T) {
	for _, primary := range []string{v130Primary, ""} {
		v130 := libraryStatements(t, "v1.3.0", primary, "")
		v120 := libraryStatements(t, "v1.2.0", primary, "")
		a, _ := json.Marshal(v130)
		b, _ := json.Marshal(v120)
		if string(a) != string(b) {
			t.Errorf("primary %q: v1.3.0 with empty regional\n  %s\nwant v1.2.0\n  %s", primary, a, b)
		}
	}
}

// Every resource and data address, and every resource name, of v1.2.0 is
// unchanged in v1.3.0, so `km account add --force` updates a link in place.
func TestGPULauncherV130_NoResourceRenamed(t *testing.T) {
	root := filepath.Join("..", "..", "..", "infra", "modules", "gpu-launcher-account")
	addr := regexp.MustCompile(`(?m)^(resource|data|module)\s+"([^"]+)"(?:\s+"([^"]+)")?`)
	nameLine := regexp.MustCompile(`(?m)^\s*(name|Name|creation_token|results_bucket_name|bucket)\s*=\s*"([^"]*)"`)
	collect := func(version string) (addrs, names []string) {
		files, err := filepath.Glob(filepath.Join(root, version, "*.tf"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: no .tf files (%v)", version, err)
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range addr.FindAllStringSubmatch(string(data), -1) {
				addrs = append(addrs, m[1]+"."+m[2]+"."+m[3])
			}
			for _, m := range nameLine.FindAllStringSubmatch(string(data), -1) {
				names = append(names, filepath.Base(f)+":"+m[1]+"="+m[2])
			}
		}
		sort.Strings(addrs)
		sort.Strings(names)
		return addrs, names
	}
	a130, n130 := collect("v1.3.0")
	a120, n120 := collect("v1.2.0")
	if len(a120) < 15 {
		t.Fatalf("found only %d addresses in v1.2.0", len(a120))
	}
	if strings.Join(a130, "\n") != strings.Join(a120, "\n") {
		t.Errorf("resource addresses differ:\nv1.3.0 %v\nv1.2.0 %v", a130, a120)
	}
	if strings.Join(n130, "\n") != strings.Join(n120, "\n") {
		t.Errorf("resource names differ:\nv1.3.0 %v\nv1.2.0 %v", n130, n120)
	}
}

func TestGenerateAccountLinkHCL_PassesRegionalModelLibraryARN(t *testing.T) {
	with := cmd.GenerateAccountLinkHCL(cmd.AccountLinkHCLParams{ModelLibraryRegionalBucketARN: v130Regional})
	if !strings.Contains(with, `model_library_regional_bucket_arn = "`+v130Regional+`"`) {
		t.Errorf("unit does not carry the regional library ARN:\n%s", with)
	}
	without := cmd.GenerateAccountLinkHCL(cmd.AccountLinkHCLParams{})
	if !strings.Contains(without, `model_library_regional_bucket_arn = ""`) {
		t.Error("unit with no regional library must render an empty model_library_regional_bucket_arn")
	}
}
