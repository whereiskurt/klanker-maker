package config_test

import (
	"reflect"
	"testing"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
)

func regionsCfg(links map[string]string, replicas []string) *config.Config {
	cfg := &config.Config{ApplicationAccountID: "111122223333", PrimaryRegion: "us-east-1", ResourcePrefix: "km"}
	if links != nil {
		cfg.LaunchAccounts = map[string]config.LaunchAccountConfig{}
		for n, r := range links {
			cfg.LaunchAccounts[n] = config.LaunchAccountConfig{Region: r}
		}
	}
	cfg.ModelLibrary.ReplicaRegions = replicas
	return cfg
}

func TestModelLibraryRegions_UnionOfLinksAndReplicas(t *testing.T) {
	cfg := regionsCfg(map[string]string{"a": "us-east-2", "b": "us-east-1"}, []string{"us-west-2", "us-east-2", "use2"})
	want := []string{"us-east-2", "us-west-2"}
	if got := cfg.ModelLibraryRegions(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestModelLibraryRegions_DormantIsNil(t *testing.T) {
	if got := regionsCfg(nil, nil).ModelLibraryRegions(); got != nil {
		t.Errorf("got %v, want nil", got)
	}
	noAcct := regionsCfg(map[string]string{"a": "us-east-2"}, nil)
	noAcct.ApplicationAccountID = ""
	if got := noAcct.ModelLibraryRegions(); got != nil {
		t.Errorf("no account: got %v, want nil", got)
	}
}

func TestGetModelLibraryBucketForRegion_LinkRegionSelectsRegional(t *testing.T) {
	cfg := regionsCfg(map[string]string{"a": "us-east-2"}, nil)
	cases := map[string]string{
		"us-east-2": "km-models-111122223333-use2",
		"us-east-1": "km-models-111122223333-use1",
		"us-west-2": "km-models-111122223333-use1",
	}
	for r, want := range cases {
		if got := cfg.GetModelLibraryBucketForRegion(r); got != want {
			t.Errorf("region %q: got %q, want %q", r, got, want)
		}
	}
}

func TestGetModelLibraryRegionalBucket(t *testing.T) {
	cfg := regionsCfg(nil, nil)
	if got := cfg.GetModelLibraryRegionalBucket("us-west-2"); got != "km-models-111122223333-usw2" {
		t.Errorf("got %q", got)
	}
	for _, r := range []string{"", "us-east-1"} {
		if got := cfg.GetModelLibraryRegionalBucket(r); got != "" {
			t.Errorf("region %q: got %q, want empty", r, got)
		}
	}
}
