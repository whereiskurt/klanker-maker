package compiler

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func swapPtr(n int) *int { return &n }

func TestEffectiveRootVolumeSizeGB(t *testing.T) {
	for _, tc := range []struct {
		name string
		root int
		swap *int
		ami  string
		want int
	}{
		{"default swap grows an unset stock root", 0, nil, "", 12},
		{"ubuntu slug", 0, nil, "ubuntu-24.04", 12},
		{"explicit swap grows it further", 0, swapPtr(16), "amazon-linux-2023", 24},
		{"swap disabled keeps the AMI default", 0, swapPtr(0), "", 0},
		{"explicit root is used as written", 30, swapPtr(16), "", 30},
		{"raw AMI size is unknown", 0, nil, "ami-0123456789abcdef0", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := baseProfile()
			p.Spec.Runtime.RootVolumeSize = tc.root
			p.Spec.Runtime.SwapSize = tc.swap
			p.Spec.Runtime.AMI = tc.ami
			if got := effectiveRootVolumeSizeGB(p); got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestUserdataSwapRendering(t *testing.T) {
	render := func(swap *int, hibernation bool) string {
		p := baseProfile()
		p.Spec.Runtime.SwapSize = swap
		p.Spec.Runtime.Hibernation = hibernation
		out, err := generateUserData(p, "test-sb", nil, "my-bucket", false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := render(nil, false); !strings.Contains(out, "\nkm_setup_swap 4 false ||") {
		t.Error("omitted swapSize must render the 4 GB default")
	}
	if out := render(swapPtr(16), true); !strings.Contains(out, "\nkm_setup_swap 16 true ||") {
		t.Error("explicit swapSize and hibernation must reach the script")
	}
	// Still called for 0: a baked AMI may carry the source box's swapfile.
	if out := render(swapPtr(0), false); !strings.Contains(out, "\nkm_setup_swap 0 false ||") {
		t.Error("swapSize: 0 must still run the cleanup")
	}
}

// TestUserdataSwapBehaviour runs the rendered block with fake disk tools.
func TestUserdataSwapBehaviour(t *testing.T) {
	p := baseProfile()
	out, err := generateUserData(p, "test-sb", nil, "my-bucket", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(out, "km_setup_swap() {")
	end := strings.Index(out, "km_setup_swap 4 false")
	if start < 0 || end < start {
		t.Fatal("swap function not found in userdata")
	}
	fn := out[start:end]

	const oldFstab = "UUID=1 / xfs defaults 0 0\n"
	for _, tc := range []struct {
		name        string
		want        string
		hibernation string
		availMB     string
		extra       string // overrides for the fakes
		wantOut     string
		wantSwap    bool
	}{
		{"fits", "4", "false", "10000", "", "Swap enabled: 4096 MB", true},
		{"shrinks to whole GB", "4", "false", "6500", "", "reduced from 4096 MB to 2048 MB", true},
		{"skips a nearly full root", "4", "false", "4500", "", "WARNING: no swap", false},
		{"skips when free space is under the reserve", "4", "false", "1000", "", "WARNING: no swap", false},
		{"hibernation holds back RAM", "4", "true", "13500", "", "reduced from 4096 MB to 1024 MB", true},
		{"zero removes an inherited swapfile", "0", "false", "10000", "", "", false},
		{"falls back to dd", "4", "false", "10000", "fallocate() { return 1; }", "Swap enabled: 4096 MB", true},
		{"failure is reported, not fatal", "4", "false", "10000", "mkswap() { return 1; }", "WARNING: setup failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			swapfile, fstab := filepath.Join(dir, "swapfile"), filepath.Join(dir, "fstab")
			// As on a baked AMI: a stale swapfile and its fstab line already exist.
			if err := os.WriteFile(swapfile, []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fstab, []byte(oldFstab+swapfile+" none swap sw,nofail 0 0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			script := `set -euo pipefail
df() { printf 'Filesystem 1M-blocks Used Available Use%% Mounted\n/dev/root 1 1 ` + tc.availMB + ` 1%% /\n'; }
awk() { if [ "${2:-}" = /proc/meminfo ]; then echo 8000; else command awk "$@"; fi; }
fallocate() { : > "$3"; }
dd() { for a in "$@"; do case "$a" in of=*) : > "${a#of=}";; esac; done; }
mkswap() { :; }
swapon() { :; }
swapoff() { return 1; }
` + tc.extra + "\n" + fn + `
km_setup_swap ` + tc.want + " " + tc.hibernation + ` || echo "WARNING: setup failed"
echo survived
`
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "KM_SWAPFILE="+swapfile, "KM_FSTAB="+fstab)
			b, err := cmd.CombinedOutput()
			got := string(b)
			if err != nil {
				t.Fatalf("script failed: %v\n%s", err, got)
			}
			if !strings.Contains(got, tc.wantOut) || !strings.Contains(got, "survived") {
				t.Errorf("output missing %q:\n%s", tc.wantOut, got)
			}
			st, statErr := os.Stat(swapfile)
			if (statErr == nil) != tc.wantSwap {
				t.Errorf("swapfile present = %v, want %v", statErr == nil, tc.wantSwap)
			}
			if statErr == nil && (st.Size() != 0 || st.Mode().Perm() != 0o600) {
				t.Errorf("swapfile must be recreated with mode 0600; size %d mode %v", st.Size(), st.Mode())
			}
			wantFstab := oldFstab
			if tc.wantSwap {
				wantFstab += swapfile + " none swap sw,nofail 0 0\n"
			}
			if f, _ := os.ReadFile(fstab); string(f) != wantFstab {
				t.Errorf("fstab = %q, want %q", f, wantFstab)
			}
		})
	}
}
