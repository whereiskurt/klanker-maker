package cmd

import (
	"strings"
	"testing"
	"time"

	awspkg "github.com/whereiskurt/klanker-maker/pkg/aws"
)

func TestRefuseDestroyDuringCreate(t *testing.T) {
	now := time.Now()
	if err := refuseDestroyDuringCreate("sb-1", &awspkg.SandboxMetadata{Status: "starting", CreatedAt: now.Add(-time.Minute)}, now); err == nil || !strings.Contains(err.Error(), "still being created") {
		t.Fatalf("want a refusal for a create in flight, got %v", err)
	}
	if err := refuseDestroyDuringCreate("sb-1", &awspkg.SandboxMetadata{CreatedAt: now.Add(-time.Minute)}, now); err != nil {
		t.Fatalf("a created sandbox must be destroyable, got %v", err)
	}
	if err := refuseDestroyDuringCreate("sb-1", nil, now); err != nil {
		t.Fatalf("no row must not block, got %v", err)
	}
}
