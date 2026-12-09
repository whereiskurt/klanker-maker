package cmd

import (
	"os"
	"testing"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
)

func TestExportTerragruntEnvVars_SetsModelLibraryBucket(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	os.Unsetenv("KM_MODEL_LIBRARY_BUCKET")

	cfg := &config.Config{ApplicationAccountID: "052251888500", PrimaryRegion: "us-east-1"}
	ExportTerragruntEnvVars(cfg)
	if got := os.Getenv("KM_MODEL_LIBRARY_BUCKET"); got != "km-models-052251888500-use1" {
		t.Errorf("KM_MODEL_LIBRARY_BUCKET = %q", got)
	}
}
