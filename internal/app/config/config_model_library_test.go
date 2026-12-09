package config_test

import (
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
