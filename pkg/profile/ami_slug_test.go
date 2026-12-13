package profile_test

import (
	"strings"
	"testing"

	"github.com/whereiskurt/klanker-maker/pkg/profile"
)

// TestSchema_AcceptsDLAMISlug pins dlami-ubuntu-24.04 in the runtime.ami enum,
// through ValidateSchema rather than the struct, so a profile file carrying it
// is accepted by km validate.
func TestSchema_AcceptsDLAMISlug(t *testing.T) {
	base := minimalProfileWithEmailYAML("")
	const anchor = "    region: us-east-1\n"
	if !strings.Contains(base, anchor) {
		t.Fatal("fixture changed: runtime.region anchor not found")
	}
	y := strings.Replace(base, anchor, anchor+"    ami: dlami-ubuntu-24.04\n", 1)

	if errs := profile.ValidateSchema([]byte(y)); len(errs) != 0 {
		t.Errorf("expected dlami-ubuntu-24.04 to pass the schema, got: %v", errs)
	}

	bad := strings.Replace(base, anchor, anchor+"    ami: dlami-ubuntu-22.04\n", 1)
	errs := profile.ValidateSchema([]byte(bad))
	if len(errs) == 0 {
		t.Fatal("expected an unknown dlami slug to fail the schema")
	}
	found := false
	for _, e := range errs {
		if strings.Contains(e.Path, "ami") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a schema error at spec.runtime.ami, got: %v", errs)
	}
}

// TestDesktopValidateUbuntuGuard_DLAMISlug: the DLAMI slug is an Ubuntu image,
// so desktop + dlami-ubuntu-24.04 must not draw the "not an Ubuntu slug" error.
func TestDesktopValidateUbuntuGuard_DLAMISlug(t *testing.T) {
	p := makeDesktopProfile("kiosk", []string{"firefox"}, "", "dlami-ubuntu-24.04")
	for _, e := range desktopErrs(p) {
		if strings.Contains(e.Message, "not an Ubuntu slug") {
			t.Errorf("unexpected Ubuntu-guard error for dlami-ubuntu-24.04: %v", e)
		}
	}
}
