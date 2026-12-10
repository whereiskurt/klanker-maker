package config_test

import (
	"strings"
	"testing"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
)

func TestGetModelLibraryBucket(t *testing.T) {
	cfg := &config.Config{}
	if got := cfg.GetModelLibraryBucket(); got != "" {
		t.Errorf("empty account: got %q, want empty", got)
	}
	cfg = &config.Config{ApplicationAccountID: "052251888500", PrimaryRegion: "us-east-1", ResourcePrefix: "km"}
	if got := cfg.GetModelLibraryBucket(); got != "km-models-052251888500-use1" {
		t.Errorf("got %q", got)
	}
}

func TestGetModelLibraryBucketForRegion(t *testing.T) {
	base := config.Config{ApplicationAccountID: "052251888500", PrimaryRegion: "us-east-1", ResourcePrefix: "km"}
	primary := "km-models-052251888500-use1"

	// No replica_regions: byte-identical to GetModelLibraryBucket for every region.
	cfg := base
	for _, r := range []string{"", "us-east-1", "us-east-2", "ca-central-1"} {
		if got := cfg.GetModelLibraryBucketForRegion(r); got != primary || got != cfg.GetModelLibraryBucket() {
			t.Errorf("no replicas, region %q: got %q, want %q", r, got, primary)
		}
	}

	cfg = base
	cfg.ModelLibrary.ReplicaRegions = []string{"us-east-2", "us-east-1"}
	cases := map[string]string{
		"us-east-2":    "km-models-052251888500-use2",
		"us-east-1":    primary, // primary listed as a replica is still the primary
		"us-west-2":    primary, // not a replica
		"":             primary,
		"ca-central-1": primary,
	}
	for r, want := range cases {
		if got := cfg.GetModelLibraryBucketForRegion(r); got != want {
			t.Errorf("region %q: got %q, want %q", r, got, want)
		}
	}

	empty := config.Config{ModelLibrary: config.ModelLibraryConfig{ReplicaRegions: []string{"us-east-2"}}}
	if got := empty.GetModelLibraryBucketForRegion("us-east-2"); got != "" {
		t.Errorf("no account: got %q, want empty", got)
	}
}

// TestModelLibraryReplicaRegionsLoaded is the merge-list guard: a real
// km-config.yaml round-trip through config.Load() must carry
// model_library.replica_regions (project_config_key_merge_list footgun).
func TestModelLibraryReplicaRegionsLoaded(t *testing.T) {
	t.Run("populated", func(t *testing.T) {
		dir := t.TempDir()
		writeKMConfigLimits(t, dir, `
domain: example.com
region: us-east-1
resource_prefix: km
accounts:
  application: "052251888500"
model_library:
  replica_regions:
    - us-east-2
`)
		chdirLimits(t, dir)
		// A derived KM_MODEL_LIBRARY_BUCKET in the environment must not disturb the block.
		t.Setenv("KM_MODEL_LIBRARY_BUCKET", "km-models-052251888500-use1")
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.ModelLibrary.ReplicaRegions; len(got) != 1 || got[0] != "us-east-2" {
			t.Fatalf("replica_regions = %v, want [us-east-2]", got)
		}
		if got := cfg.GetModelLibraryBucketForRegion("us-east-2"); got != "km-models-052251888500-use2" {
			t.Errorf("bucket for us-east-2 = %q", got)
		}
	})
	t.Run("absent", func(t *testing.T) {
		dir := t.TempDir()
		writeKMConfigLimits(t, dir, `
domain: example.com
region: us-east-1
accounts:
  application: "052251888500"
`)
		chdirLimits(t, dir)
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(cfg.ModelLibrary.ReplicaRegions) != 0 {
			t.Fatalf("replica_regions = %v, want empty", cfg.ModelLibrary.ReplicaRegions)
		}
		if got := cfg.GetModelLibraryBucketForRegion("us-east-2"); got != cfg.GetModelLibraryBucket() {
			t.Errorf("absent block must resolve to primary, got %q", got)
		}
	})
}

// A replica_regions entry that is not an AWS region name is reported (once per
// entry) and never selects a replica.
func TestModelLibraryReplicaRegionWarnings(t *testing.T) {
	cfg := config.Config{ApplicationAccountID: "052251888500", PrimaryRegion: "us-east-1", ResourcePrefix: "km"}
	if w := cfg.ModelLibraryReplicaRegionWarnings(); len(w) != 0 {
		t.Errorf("no replicas: got %v", w)
	}
	cfg.ModelLibrary.ReplicaRegions = []string{"us-east-2", "use2", "US-EAST-2", " us-west-2", "us-gov-west-1", "ap-southeast-1"}
	w := cfg.ModelLibraryReplicaRegionWarnings()
	if len(w) != 3 {
		t.Fatalf("want 3 warnings (use2, US-EAST-2, \" us-west-2\"), got %d: %v", len(w), w)
	}
	for i, bad := range []string{`"use2"`, `"US-EAST-2"`, `" us-west-2"`} {
		if !strings.Contains(w[i], bad) || !strings.Contains(w[i], "replica_regions") {
			t.Errorf("warning %d = %q, want it to name %s", i, w[i], bad)
		}
	}
	primary := cfg.GetModelLibraryBucket()
	if got := cfg.GetModelLibraryBucketForRegion("us-west-2"); got != primary {
		t.Errorf("malformed \" us-west-2\" must not select a replica, got %q", got)
	}
	if got := cfg.GetModelLibraryBucketForRegion("us-east-2"); got != "km-models-052251888500-use2" {
		t.Errorf("valid entry: got %q", got)
	}
}
