package profile_test

import (
	"strings"
	"testing"

	"github.com/whereiskurt/klanker-maker/pkg/profile"
)

func TestSwapSize_ValidationThroughYAML(t *testing.T) {
	for _, tc := range []struct {
		name, runtime string
		wantErr       bool
	}{
		{"omitted", "", false},
		{"zero disables", "    swapSize: 0", false},
		{"override", "    swapSize: 16", false},
		{"negative", "    swapSize: -1", true},
		{"not an integer", "    swapSize: 4GB", true},
		{"fits root", "    swapSize: 16\n    rootVolumeSize: 30", false},
		{"does not fit root", "    swapSize: 30\n    rootVolumeSize: 30", true},
		// t3.medium has 4 GiB RAM, dumped to the same volume.
		{"does not fit beside hibernation image", "    swapSize: 12\n    rootVolumeSize: 15\n    hibernation: true", true},
		{"default on a small root is left to the boot script", "    rootVolumeSize: 4", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, e := range profile.Validate([]byte(volumePolicyProfile(tc.runtime))) {
				if !e.IsWarning && strings.Contains(e.Error(), "swapSize") {
					got = append(got, e.Error())
				}
			}
			if (len(got) > 0) != tc.wantErr {
				t.Errorf("swapSize errors = %v, wantErr %v", got, tc.wantErr)
			}
		})
	}
}

func TestSwapSize_ParseKeepsZeroDistinctFromOmitted(t *testing.T) {
	for yaml, want := range map[string]int{"": profile.DefaultSwapSizeGB, "    swapSize: 0": 0, "    swapSize: 16": 16} {
		p, err := profile.Parse([]byte(volumePolicyProfile(yaml)))
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Spec.Runtime.SwapSizeGB(); got != want {
			t.Errorf("%q: SwapSizeGB() = %d, want %d", yaml, got, want)
		}
	}
}
