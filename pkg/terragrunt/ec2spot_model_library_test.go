package terragrunt

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// modelLibraryPolicyStatement is one statement of the rendered policy.
type modelLibraryPolicyStatement struct {
	Effect   string
	Action   []string
	Resource []string
}

// renderModelLibraryPolicy parses the ec2spot module, finds the
// ec2spot_model_library policy's jsonencode(...) argument, evaluates it with
// var.model_library_bucket = bucket, and returns its statements with Action
// and Resource normalised to lists. A substring check would pass a PutObject
// on bucket/*; this pins the exact Action/Resource pairing.
func renderModelLibraryPolicy(t *testing.T, bucket string) []modelLibraryPolicyStatement {
	t.Helper()
	const path = "../../infra/modules/ec2spot/v1.11.0/main.tf"
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, diags := hclsyntax.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("parse %s: %s", path, diags.Error())
	}
	var policy hcl.Expression
	for _, blk := range f.Body.(*hclsyntax.Body).Blocks {
		if blk.Type == "resource" && len(blk.Labels) == 2 && blk.Labels[0] == "aws_iam_role_policy" && blk.Labels[1] == "ec2spot_model_library" {
			if a, ok := blk.Body.Attributes["policy"]; ok {
				policy = a.Expr
			}
		}
	}
	if policy == nil {
		t.Fatal("aws_iam_role_policy.ec2spot_model_library (policy attribute) missing")
	}
	call, ok := policy.(*hclsyntax.FunctionCallExpr)
	if !ok || call.Name != "jsonencode" || len(call.Args) != 1 {
		t.Fatalf("policy is not jsonencode(<object>): %T", policy)
	}
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{
		"var": cty.ObjectVal(map[string]cty.Value{"model_library_bucket": cty.StringVal(bucket)}),
	}}
	val, diags := call.Args[0].Value(ctx)
	if diags.HasErrors() {
		t.Fatalf("evaluate policy: %s", diags.Error())
	}
	raw, err := ctyjson.Marshal(val, val.Type())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Statement []map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode policy %s: %v", raw, err)
	}
	strList := func(m json.RawMessage) []string {
		var one string
		if json.Unmarshal(m, &one) == nil {
			return []string{one}
		}
		var many []string
		if err := json.Unmarshal(m, &many); err != nil {
			t.Fatalf("not a string or list: %s", m)
		}
		return many
	}
	var out []modelLibraryPolicyStatement
	for _, s := range doc.Statement {
		var eff string
		_ = json.Unmarshal(s["Effect"], &eff)
		out = append(out, modelLibraryPolicyStatement{Effect: eff, Action: strList(s["Action"]), Resource: strList(s["Resource"])})
	}
	return out
}

func TestEC2SpotV1110_ModelLibraryGrant(t *testing.T) {
	const bucket = "km-models-111122223333-use1"
	arn := "arn:aws:s3:::" + bucket
	stmts := renderModelLibraryPolicy(t, bucket)
	if len(stmts) == 0 {
		t.Fatal("no statements")
	}

	// action → the set of resources it is granted on, across every statement.
	grants := map[string]map[string]bool{}
	for _, s := range stmts {
		if s.Effect != "Allow" {
			t.Errorf("unexpected Effect %q", s.Effect)
		}
		for _, a := range s.Action {
			if strings.Contains(a, "*") {
				t.Errorf("wildcard action %q", a)
			}
			if a == "s3:DeleteObject" || a == "s3:DeleteObjectVersion" {
				t.Errorf("model library policy must not grant %s", a)
			}
			if grants[a] == nil {
				grants[a] = map[string]bool{}
			}
			for _, r := range s.Resource {
				grants[a][r] = true
			}
		}
	}
	only := func(action, resource string) {
		t.Helper()
		rs := grants[action]
		if len(rs) != 1 || !rs[resource] {
			t.Errorf("%s resources = %v, want exactly [%s]", action, keys(rs), resource)
		}
	}
	only("s3:PutObject", arn+"/incoming/*")
	only("s3:GetObject", arn+"/*")
	only("s3:ListBucket", arn)
	for a := range grants {
		switch a {
		case "s3:PutObject", "s3:GetObject", "s3:ListBucket", "s3:AbortMultipartUpload":
		default:
			t.Errorf("unexpected action %q in model library policy", a)
		}
	}
	if rs := grants["s3:AbortMultipartUpload"]; len(rs) > 0 && (len(rs) != 1 || !rs[arn+"/incoming/*"]) {
		t.Errorf("s3:AbortMultipartUpload resources = %v, want only incoming/*", keys(rs))
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
