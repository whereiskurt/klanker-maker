package compiler_test

import (
	"strings"
	"testing"

	"github.com/whereiskurt/klanker-maker/pkg/compiler"
)

func TestServiceHCL_ModelLibraryBucketInputOnlyWhenSet(t *testing.T) {
	p := loadTestProfile(t, "ec2-basic.yaml")

	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	a, err := compiler.Compile(p, "sb-ml0001", false, testNetwork(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a.ServiceHCL, "model_library_bucket") {
		t.Errorf("model_library_bucket must not be emitted when env unset:\n%s", a.ServiceHCL)
	}

	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "km-models-123")
	a, err = compiler.Compile(p, "sb-ml0002", false, testNetwork(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.ServiceHCL, `model_library_bucket = "km-models-123"`) {
		t.Errorf("model_library_bucket missing when env set:\n%s", a.ServiceHCL)
	}
}

func TestUserdata_IdentityExportsModelLibraryOnlyWhenSet(t *testing.T) {
	p := loadTestProfile(t, "ec2-basic.yaml")

	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	a, err := compiler.Compile(p, "sb-ml0003", false, testNetwork(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a.UserData, "KM_MODEL_LIBRARY_BUCKET") {
		t.Error("userdata must not mention KM_MODEL_LIBRARY_BUCKET when unset")
	}

	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "km-models-123")
	a, err = compiler.Compile(p, "sb-ml0004", false, testNetwork(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.UserData, `export KM_MODEL_LIBRARY_BUCKET="km-models-123"`) {
		t.Error("userdata missing KM_MODEL_LIBRARY_BUCKET export when set")
	}
}
