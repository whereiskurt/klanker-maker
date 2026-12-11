package config_test

import (
	"testing"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
)

// TestLaunchAccounts_GPULauncherModuleVersionRoundTrips loads a real
// km-config.yaml and checks the per-link gpu_launcher_module_version survives
// the v2→v merge path (an untagged or dropped field would read back empty and
// silently disable the model library for every linked launch).
func TestLaunchAccounts_GPULauncherModuleVersionRoundTrips(t *testing.T) {
	dir := t.TempDir()
	writeKMConfigLaunchAccounts(t, dir, `
domain: example.com
region: us-east-1
launch_accounts:
  new-link:
    account_id: "111122223333"
    launcher_role_arn: "arn:aws:iam::111122223333:role/km-launcher"
    region: us-west-2
    subnet_ids: ["subnet-aaa"]
    availability_zones: ["us-west-2a"]
    gpu_launcher_module_version: v1.2.0
  old-link:
    account_id: "444455556666"
    launcher_role_arn: "arn:aws:iam::444455556666:role/km-launcher"
    region: us-east-2
    subnet_ids: ["subnet-ccc"]
    availability_zones: ["us-east-2a"]
`)
	chdirLaunchAccounts(t, dir)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if got := cfg.LaunchAccounts["new-link"].GPULauncherModuleVersion; got != "v1.2.0" {
		t.Errorf("new-link gpu_launcher_module_version = %q, want v1.2.0", got)
	}
	if got := cfg.LaunchAccounts["old-link"].GPULauncherModuleVersion; got != "" {
		t.Errorf("old-link gpu_launcher_module_version = %q, want empty", got)
	}
}
