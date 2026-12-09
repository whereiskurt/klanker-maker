package terragrunt

import (
	"os"
	"strings"
	"testing"
)

func TestEC2SpotV1110_ModelLibraryGrant(t *testing.T) {
	b, err := os.ReadFile("../../infra/modules/ec2spot/v1.11.0/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(src, "s3:DeleteObject") {
		// the only DeleteObject allowed is the pre-existing clone-workspace one
		if strings.Count(src, "s3:DeleteObject") != 1 || !strings.Contains(src, "clone-workspace.tar.gz") {
			t.Error("unexpected s3:DeleteObject")
		}
	}
	i := strings.Index(src, `resource "aws_iam_role_policy" "ec2spot_model_library"`)
	if i < 0 {
		t.Fatal("ec2spot_model_library policy missing")
	}
	blk := src[i:]
	if j := strings.Index(blk[10:], "\nresource "); j >= 0 {
		blk = blk[:j+10]
	}
	for _, want := range []string{
		`var.model_library_bucket != ""`,
		`"s3:GetObject"`, `"s3:ListBucket"`, `"s3:PutObject"`,
		`${var.model_library_bucket}/incoming/*`,
	} {
		if !strings.Contains(blk, want) {
			t.Errorf("model library policy missing %q", want)
		}
	}
	if strings.Contains(blk, "DeleteObject") {
		t.Error("model library policy must not grant DeleteObject")
	}
}
