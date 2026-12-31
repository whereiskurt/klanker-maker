package compiler

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/whereiskurt/klanker-maker/pkg/profile"
)

// minimalEC2StorageProfile returns a minimal EC2 profile for storage validation tests.
func minimalEC2StorageProfile() *profile.SandboxProfile {
	return &profile.SandboxProfile{
		Metadata: profile.Metadata{Name: "storage-test-profile"},
		Spec: profile.Spec{
			Runtime: profile.RuntimeSpec{
				Substrate:    "ec2",
				Spot:         false,
				InstanceType: "t3.medium",
				Region:       "us-east-1",
			},
		},
	}
}

// minimalEC2StorageNetwork returns a minimal NetworkConfig for EC2 storage validation tests.
func minimalEC2StorageNetwork() *NetworkConfig {
	return &NetworkConfig{
		VPCID:             "vpc-test",
		PublicSubnets:     []string{"subnet-a"},
		AvailabilityZones: []string{"us-east-1a"},
		RegionLabel:       "use1",
	}
}

// minimalIAMPolicy returns a minimal IAMSessionPolicy for tests.
func minimalIAMPolicy() *IAMSessionPolicy {
	return &IAMSessionPolicy{
		MaxSessionDuration: 3600,
		AllowedRegions:     []string{"us-east-1"},
	}
}

// TestHibernationSpotConflict verifies that hibernation=true + spot=true returns a clear error.
func TestHibernationSpotConflict(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.Hibernation = true
	p.Spec.Runtime.Spot = true

	_, err := generateEC2ServiceHCL(p, "test-sb", true, nil, nil, "", minimalEC2StorageNetwork(), nil, nil)
	if err == nil {
		t.Fatal("expected error for hibernation=true + spot=true, got nil")
	}
	if !strings.Contains(err.Error(), "hibernation") {
		t.Errorf("expected error to mention 'hibernation', got: %v", err)
	}
	if !strings.Contains(err.Error(), "on-demand") {
		t.Errorf("expected error to mention 'on-demand', got: %v", err)
	}
}

// TestHibernationECSConflict verifies that hibernation=true on ECS substrate returns a clear error.
func TestHibernationECSConflict(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.Substrate = "ecs"
	p.Spec.Runtime.Hibernation = true

	_, err := generateEC2ServiceHCL(p, "test-sb", false, nil, nil, "", minimalEC2StorageNetwork(), nil, nil)
	if err == nil {
		t.Fatal("expected error for hibernation=true on ECS substrate, got nil")
	}
	if !strings.Contains(err.Error(), "hibernation") {
		t.Errorf("expected error to mention 'hibernation', got: %v", err)
	}
}

// TestAdditionalVolumeECSConflict verifies that additionalVolume on ECS substrate returns a clear error.
func TestAdditionalVolumeECSConflict(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.Substrate = "ecs"
	p.Spec.Runtime.AdditionalVolume = &profile.AdditionalVolumeSpec{
		Size:       100,
		MountPoint: "/data",
	}

	_, err := generateEC2ServiceHCL(p, "test-sb", false, nil, nil, "", minimalEC2StorageNetwork(), nil, nil)
	if err == nil {
		t.Fatal("expected error for additionalVolume on ECS substrate, got nil")
	}
	if !strings.Contains(err.Error(), "additionalVolume") {
		t.Errorf("expected error to mention 'additionalVolume', got: %v", err)
	}
}

// TestHibernationOnDemandValid verifies that hibernation=true + spot=false passes validation.
func TestHibernationOnDemandValid(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.Hibernation = true
	p.Spec.Runtime.Spot = false

	_, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Errorf("expected no error for hibernation=true + spot=false (on-demand), got: %v", err)
	}
}

// TestAdditionalVolumeEC2Valid verifies that additionalVolume on EC2 substrate passes validation.
func TestAdditionalVolumeEC2Valid(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.AdditionalVolume = &profile.AdditionalVolumeSpec{
		Size:       100,
		MountPoint: "/data",
		Encrypted:  true,
	}

	_, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Errorf("expected no error for additionalVolume on EC2 substrate, got: %v", err)
	}
}

// ============================================================
// Phase 33 Plan 02: HCL template output tests (TDD RED)
// ============================================================

// TestRootVolumeSizeInHCL verifies that rootVolumeSize=50 generates HCL with root_volume_size_gb = 50.
func TestRootVolumeSizeInHCL(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.RootVolumeSize = 50

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "root_volume_size_gb    = 50"
	if !strings.Contains(hcl, want) {
		t.Errorf("HCL output missing %q\ngot:\n%s", want, hcl)
	}
}

// TestRootVolumeSizeZeroInHCL verifies that rootVolumeSize=0 without swap generates HCL with root_volume_size_gb = 0.
func TestRootVolumeSizeZeroInHCL(t *testing.T) {
	p := minimalEC2StorageProfile()
	// RootVolumeSize defaults to 0; default swap would grow it (see swap_test.go).
	p.Spec.Runtime.SwapSize = swapPtr(0)

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "root_volume_size_gb    = 0"
	if !strings.Contains(hcl, want) {
		t.Errorf("HCL output missing %q\ngot:\n%s", want, hcl)
	}
}

// TestHibernationEnabledInHCL verifies that hibernation=true generates HCL with hibernation_enabled = true.
func TestHibernationEnabledInHCL(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.Hibernation = true

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "hibernation_enabled    = true"
	if !strings.Contains(hcl, want) {
		t.Errorf("HCL output missing %q\ngot:\n%s", want, hcl)
	}
}

// TestAMISlugExplicitInHCL verifies that ami="ubuntu-24.04" generates HCL with ami_slug = "ubuntu-24.04".
func TestAMISlugExplicitInHCL(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.AMI = "ubuntu-24.04"

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `ami_slug               = "ubuntu-24.04"`
	if !strings.Contains(hcl, want) {
		t.Errorf("HCL output missing %q\ngot:\n%s", want, hcl)
	}
}

// TestAMISlugDefaultInHCL verifies that empty ami field generates HCL with ami_slug = "amazon-linux-2023".
func TestAMISlugDefaultInHCL(t *testing.T) {
	p := minimalEC2StorageProfile()
	// AMI field is empty — should default to amazon-linux-2023

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `ami_slug               = "amazon-linux-2023"`
	if !strings.Contains(hcl, want) {
		t.Errorf("HCL output missing %q\ngot:\n%s", want, hcl)
	}
}

// ============================================================
// Phase 33 Plan 03: Additional EBS volume HCL tests (TDD)
// ============================================================

// TestAdditionalVolumeInHCL verifies that additionalVolume={size:100, mountPoint:"/data", encrypted:true}
// generates HCL containing additional_volume_size_gb = 100 and additional_volume_encrypted = true.
func TestAdditionalVolumeInHCL(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.AdditionalVolume = &profile.AdditionalVolumeSpec{
		Size:       100,
		MountPoint: "/data",
		Encrypted:  true,
	}

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantSize := "additional_volume_size_gb    = 100"
	if !strings.Contains(hcl, wantSize) {
		t.Errorf("HCL output missing %q\ngot:\n%s", wantSize, hcl)
	}
	wantEncrypted := "additional_volume_encrypted  = true"
	if !strings.Contains(hcl, wantEncrypted) {
		t.Errorf("HCL output missing %q\ngot:\n%s", wantEncrypted, hcl)
	}
}

// TestAdditionalVolumeAbsentInHCL verifies that no additionalVolume generates
// HCL containing additional_volume_size_gb = 0.
func TestAdditionalVolumeAbsentInHCL(t *testing.T) {
	p := minimalEC2StorageProfile()
	// AdditionalVolume is nil — no additional volume

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "additional_volume_size_gb    = 0"
	if !strings.Contains(hcl, want) {
		t.Errorf("HCL output missing %q\ngot:\n%s", want, hcl)
	}
}

// ============================================================
// Phase 33.1 Plan 01: isRawAMIID helper + Wave 0 HCL scaffold
// ============================================================

// TestIsRawAMIID verifies the isRawAMIID() helper function.
func TestIsRawAMIID(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{"8-char valid", "ami-0abc1234", true},
		{"17-char canonical", "ami-0abcdef1234567890", true},
		{"slug ubuntu-24.04", "ubuntu-24.04", false},
		{"slug amazon-linux-2023", "amazon-linux-2023", false},
		{"empty string", "", false},
		{"uppercase hex", "ami-GGGGGGGG", false},
		{"too short 7 hex", "ami-123", false},
		{"uppercase prefix", "AMI-0abc12345", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isRawAMIID(tc.input)
			if got != tc.want {
				t.Errorf("isRawAMIID(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

// TestAMIRawIDInHCL verifies that a raw AMI ID emits ami_id and ami_slug = "" in HCL.
// Wave 0: red until Plan 02 wires HCL template to emit ami_id.
func TestAMIRawIDInHCL(t *testing.T) {
	// Wave 0: red until Plan 02 wires HCL template to emit ami_id.
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.AMI = "ami-0abcdef1234567890"

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantAMIID := `ami_id                 = "ami-0abcdef1234567890"`
	if !strings.Contains(hcl, wantAMIID) {
		t.Errorf("HCL output missing %q\ngot:\n%s", wantAMIID, hcl)
	}
	wantSlugEmpty := `ami_slug               = ""`
	if !strings.Contains(hcl, wantSlugEmpty) {
		t.Errorf("HCL output missing %q\ngot:\n%s", wantSlugEmpty, hcl)
	}
}

// TestAMISlugInHCLEmitsEmptyAMIID verifies that a slug path emits ami_id = "" alongside ami_slug.
// Wave 0: red until Plan 02 wires HCL template to emit ami_id.
func TestAMISlugInHCLEmitsEmptyAMIID(t *testing.T) {
	// Wave 0: red until Plan 02 wires HCL template to emit ami_id.
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.AMI = "ubuntu-24.04"

	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantSlug := `ami_slug               = "ubuntu-24.04"`
	if !strings.Contains(hcl, wantSlug) {
		t.Errorf("HCL output missing %q\ngot:\n%s", wantSlug, hcl)
	}
	wantAMIIDEmpty := `ami_id                 = ""`
	if !strings.Contains(hcl, wantAMIIDEmpty) {
		t.Errorf("HCL output missing %q\ngot:\n%s", wantAMIIDEmpty, hcl)
	}
}

// ============================================================
// Phase 33.1 Plan 02: Hibernation + raw AMI warning test
// ============================================================

// ============================================================
// Phase 56.1 Plan 01 RED tests: pickAdditionalVolumeDevice + HCL device name
// ============================================================

// TestPickAdditionalVolumeDevice verifies the not-yet-existing pickAdditionalVolumeDevice helper.
func TestPickAdditionalVolumeDevice(t *testing.T) {
	cases := []struct {
		name       string
		amiDevices []string
		want       string
	}{
		{
			name:       "nil input defaults to /dev/sdf",
			amiDevices: nil,
			want:       "/dev/sdf",
		},
		{
			name:       "empty slice defaults to /dev/sdf",
			amiDevices: []string{},
			want:       "/dev/sdf",
		},
		{
			name:       "only root device, sdf free",
			amiDevices: []string{"/dev/sda1"},
			want:       "/dev/sdf",
		},
		{
			name:       "sdf occupied, pick sdg",
			amiDevices: []string{"/dev/sda1", "/dev/sdf"},
			want:       "/dev/sdg",
		},
		{
			name:       "sdf and sdg occupied, pick sdh",
			amiDevices: []string{"/dev/sda1", "/dev/sdf", "/dev/sdg"},
			want:       "/dev/sdh",
		},
		{
			name: "all candidates occupied, fallback to /dev/sdf",
			amiDevices: []string{
				"/dev/sdf", "/dev/sdg", "/dev/sdh", "/dev/sdi",
				"/dev/sdj", "/dev/sdk", "/dev/sdl", "/dev/sdm",
				"/dev/sdn", "/dev/sdo", "/dev/sdp",
			},
			want: "/dev/sdf",
		},
		{
			name:       "xvdf alias treated as occupying sdf, pick sdg",
			amiDevices: []string{"/dev/sda1", "/dev/xvdf"},
			want:       "/dev/sdg",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := pickAdditionalVolumeDevice(tc.amiDevices, nil)
			if got != tc.want {
				t.Errorf("pickAdditionalVolumeDevice(%v) = %q, want %q", tc.amiDevices, got, tc.want)
			}
		})
	}
}

// TestAdditionalVolumeDeviceNameInHCL verifies that generateEC2ServiceHCL emits the
// additional_volume_device_name line and that Compile threads amiBDMDeviceNames through.
func TestAdditionalVolumeDeviceNameInHCL(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.AdditionalVolume = &profile.AdditionalVolumeSpec{
		Size:       100,
		MountPoint: "/data",
	}

	t.Run("nil BDM list defaults to /dev/sdf", func(t *testing.T) {
		hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := `additional_volume_device_name = "/dev/sdf"`
		if !strings.Contains(hcl, want) {
			t.Errorf("HCL missing %q\ngot:\n%s", want, hcl)
		}
	})

	t.Run("sdf occupied in AMI BDMs, picks sdg", func(t *testing.T) {
		hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), []string{"/dev/sda1", "/dev/sdf"}, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := `additional_volume_device_name = "/dev/sdg"`
		if !strings.Contains(hcl, want) {
			t.Errorf("HCL missing %q\ngot:\n%s", want, hcl)
		}
	})
}

// ============================================================
// Phase 87 Wave 0: RED-state stub for extended device-picker (SNAP-04)
// Wave 2 plan-04 will implement this.
// ============================================================

// TestPickAdditionalVolumeDevice_WithClaimedMap verifies the extended signature
// pickAdditionalVolumeDevice(amiDevices []string, claimed map[string]bool) string
// that accounts for explicit device pins across multiple snapshot entries.
// Phase 87 Wave 2 plan-04 — SNAP-04 aliasing-risk case.
func TestPickAdditionalVolumeDevice_WithClaimedMap(t *testing.T) {
	cases := []struct {
		name       string
		amiDevices []string
		claimed    map[string]bool
		want       string
	}{
		{"nil_claimed_back_compat_empty_ami", nil, nil, "/dev/sdf"},
		{"nil_claimed_ami_sdf_blocked", []string{"/dev/sdf"}, nil, "/dev/sdg"},
		{"nil_claimed_ami_xvdf_blocks_sdf", []string{"/dev/xvdf"}, nil, "/dev/sdg"},
		{"empty_claimed", nil, map[string]bool{}, "/dev/sdf"},
		{"claimed_skips_sdh", nil, map[string]bool{"/dev/sdh": true}, "/dev/sdf"},
		{"claimed_plus_ami", []string{"/dev/sdf"}, map[string]bool{"/dev/sdg": true}, "/dev/sdh"},
		// CRITICAL aliasing-risk SNAP-04 case:
		// AMI BDM has /dev/sdf, additionalVolume auto-picked /dev/sdg (in claimed),
		// entry-0 pinned /dev/sdh (in claimed), entry-1 auto-pick → must be /dev/sdi.
		{"cross_entry_dedup",
			[]string{"/dev/sdf"},                                // AMI BDM
			map[string]bool{"/dev/sdg": true, "/dev/sdh": true}, // additionalVolume + entry-0 pin
			"/dev/sdi"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := pickAdditionalVolumeDevice(tc.amiDevices, tc.claimed)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestHibernationRawAMIWarning verifies that hibernation=true + raw AMI ID emits a log warning
// (not an error) and the HCL still contains the raw ami_id passthrough.
func TestHibernationRawAMIWarning(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.Hibernation = true
	p.Spec.Runtime.AMI = "ami-0abcdef1234567890"

	// Capture log output
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	// useSpot = false (hibernation requires on-demand)
	hcl, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("expected success (warning only), got error: %v", err)
	}
	if !strings.Contains(hcl, `ami_id                 = "ami-0abcdef1234567890"`) {
		t.Errorf("HCL output missing ami_id passthrough")
	}
	logged := buf.String()
	if !strings.Contains(logged, "hibernation") || !strings.Contains(logged, "encrypted") {
		t.Errorf("expected hibernation+encryption warning in log, got %q", logged)
	}
}

// TestRawDLAMIAMIPassthrough verifies that the Phase 122 DLAMI raw AMI ID
// (ami-0a9d213b92dabc044) is passed through as ami_id in HCL output and that
// ami_slug is empty (not substituted with a slug). This ensures the GPU profile
// matrix uses the exact DLAMI AMI ID without any slug lookup.
//
// Should be GREEN immediately — isRawAMIID already exists in service_hcl.go and
// the raw AMI passthrough path is already wired. This test documents the specific
// DLAMI AMI from 122-CONTEXT.md so regressions are caught.
func TestRawDLAMIAMIPassthrough(t *testing.T) {
	const dlamiID = "ami-0a9d213b92dabc044"

	p := minimalEC2StorageProfile()
	p.Spec.Runtime.AMI = dlamiID

	hcl, err := generateEC2ServiceHCL(p, "test-gpu-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error for DLAMI raw AMI: %v", err)
	}

	wantAMIID := `ami_id                 = "` + dlamiID + `"`
	if !strings.Contains(hcl, wantAMIID) {
		t.Errorf("HCL output missing DLAMI ami_id passthrough %q\ngot:\n%s", wantAMIID, hcl)
	}

	wantSlugEmpty := `ami_slug               = ""`
	if !strings.Contains(hcl, wantSlugEmpty) {
		t.Errorf("HCL output missing empty ami_slug %q when raw AMI is set\ngot:\n%s", wantSlugEmpty, hcl)
	}
}

// TestCompile_UnresolvedResolvableSlugErrors pins the backstop for a slug that
// km create resolves to a raw id in the launch region. The ec2spot module has no
// lookup for it, so emitting it as ami_slug would fail at apply time with an
// error naming terraform; compiling it unresolved must fail here instead.
func TestCompile_UnresolvedResolvableSlugErrors(t *testing.T) {
	p := minimalEC2StorageProfile()
	p.Spec.Runtime.AMI = "dlami-ubuntu-24.04"

	_, err := generateEC2ServiceHCL(p, "test-sb", false, nil, minimalIAMPolicy(), "", minimalEC2StorageNetwork(), nil, nil)
	if err == nil {
		t.Fatal("expected an error for an unresolved dlami-ubuntu-24.04 slug")
	}
	if !strings.Contains(err.Error(), "resolved at km create") {
		t.Errorf("error %q should say the slug is resolved at km create", err)
	}
}
