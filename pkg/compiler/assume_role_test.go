package compiler_test

import (
	"strings"
	"testing"

	"github.com/whereiskurt/klanker-maker/pkg/compiler"
)

func TestServiceHCL_AssumeRoleArnsOnlyWhenListed(t *testing.T) {
	p := loadTestProfile(t, "ec2-basic.yaml")
	a, err := compiler.Compile(p, "sb-ar0001", false, testNetwork(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a.ServiceHCL, "assume_role_arns") {
		t.Errorf("assume_role_arns must not be emitted when the profile lists none:\n%s", a.ServiceHCL)
	}
	p.Spec.IAM.AssumeRoleArns = []string{"arn:aws:iam::427284555693:role/dc35-operator-box"}
	a, err = compiler.Compile(p, "sb-ar0002", false, testNetwork(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.ServiceHCL, `assume_role_arns = ["arn:aws:iam::427284555693:role/dc35-operator-box"]`) {
		t.Errorf("assume_role_arns missing when listed:\n%s", a.ServiceHCL)
	}
}
