package cmd

import (
	"strings"
	"testing"
)

func TestShouldDeployBudgetEnforcer(t *testing.T) {
	linked := &LaunchTarget{LinkName: "mgmt-use2"}
	for _, tc := range []struct {
		name   string
		hcl    string
		target *LaunchTarget
		want   bool
	}{
		{"home launch with enforcer HCL", "hcl", nil, true},
		{"home launch without enforcer HCL", "", nil, false},
		{"linked launch is skipped", "hcl", linked, false},
		{"linked launch without HCL", "", linked, false},
	} {
		if got := shouldDeployBudgetEnforcer(tc.hcl, tc.target); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	if note := budgetEnforcerLinkedNote("mgmt-use2"); !strings.Contains(note, "mgmt-use2") || !strings.Contains(note, "cross-account-capacity-borrowing.md") {
		t.Errorf("note should name the link and the doc: %q", note)
	}
}
