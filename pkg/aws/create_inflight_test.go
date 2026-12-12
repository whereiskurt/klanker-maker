package aws

import (
	"testing"
	"time"
)

func TestCreateInFlight(t *testing.T) {
	now := time.Date(2026, 12, 11, 23, 15, 13, 0, time.UTC)
	cases := []struct {
		name string
		meta *SandboxMetadata
		want bool
	}{
		{"nil row", nil, false},
		{"starting, 1m old", &SandboxMetadata{Status: "starting", CreatedAt: now.Add(-time.Minute)}, true},
		{"starting, just under the window", &SandboxMetadata{Status: "starting", CreatedAt: now.Add(-CreateInFlightWindow + time.Second)}, true},
		{"starting, past the window (crashed create)", &SandboxMetadata{Status: "starting", CreatedAt: now.Add(-CreateInFlightWindow - time.Second)}, false},
		{"starting, no created_at", &SandboxMetadata{Status: "starting"}, false},
		{"created (final row has no status)", &SandboxMetadata{CreatedAt: now.Add(-time.Minute)}, false},
		{"failed", &SandboxMetadata{Status: "failed", CreatedAt: now.Add(-time.Minute)}, false},
		{"running", &SandboxMetadata{Status: "running", CreatedAt: now.Add(-time.Minute)}, false},
	}
	for _, c := range cases {
		got, wait := CreateInFlight(c.meta, now)
		if got != c.want {
			t.Errorf("%s: CreateInFlight = %v, want %v", c.name, got, c.want)
		}
		if got && wait <= 0 {
			t.Errorf("%s: in flight but wait = %v", c.name, wait)
		}
	}
}
