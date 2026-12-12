package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	awspkg "github.com/whereiskurt/klanker-maker/pkg/aws"
)

var guardNow = time.Date(2026, 12, 11, 23, 15, 13, 0, time.UTC)

var guardLinks = map[string]launchAccountLink{
	"mgmt-use1": {Region: "us-east-1"},
	"mgmt-use2": {Region: "us-east-2"},
}

func metaReader(meta *awspkg.SandboxMetadata, err error) teardownMetaReader {
	return func(context.Context) (*awspkg.SandboxMetadata, error) { return meta, err }
}

// stateReader serves state bodies by key and records every key asked for.
func stateReader(states map[string]string, asked *[]string) teardownStateReader {
	return func(_ context.Context, key string) ([]byte, bool, error) {
		*asked = append(*asked, key)
		body, ok := states[key]
		return []byte(body), ok, nil
	}
}

func resolveGuard(t *testing.T, readMeta teardownMetaReader, readState teardownStateReader) (string, error) {
	t.Helper()
	return resolveTeardownLaunchAccount(context.Background(), readMeta, readState, guardLinks,
		"tf-km", "use1", "sb-1f8b90a9", guardNow)
}

func TestTeardownGuard_LinkedRowResolvesLink(t *testing.T) {
	var asked []string
	got, err := resolveGuard(t, metaReader(&awspkg.SandboxMetadata{LaunchAccount: "mgmt-use2", CreatedAt: guardNow.Add(-time.Hour)}, nil), stateReader(nil, &asked))
	if err != nil || got != "mgmt-use2" {
		t.Fatalf("got (%q, %v), want (mgmt-use2, nil)", got, err)
	}
	if len(asked) != 0 {
		t.Fatalf("a row naming its link needs no state probe, asked %v", asked)
	}
}

func TestTeardownGuard_HomeRowIsHome(t *testing.T) {
	var asked []string
	got, err := resolveGuard(t, metaReader(&awspkg.SandboxMetadata{CreatedAt: guardNow.Add(-time.Hour)}, nil), stateReader(nil, &asked))
	if err != nil || got != "" {
		t.Fatalf("got (%q, %v), want home", got, err)
	}
}

// The live failure: a destroy sent ~1 minute into a remote create read the
// state before the apply had written it and reported success.
func TestTeardownGuard_RefusesWhileCreateInFlight(t *testing.T) {
	var asked []string
	_, err := resolveGuard(t, metaReader(&awspkg.SandboxMetadata{Status: "starting", LaunchAccount: "mgmt-use2", CreatedAt: guardNow.Add(-time.Minute)}, nil), stateReader(nil, &asked))
	if err == nil || !strings.Contains(err.Error(), "still being created") {
		t.Fatalf("want a create-in-flight refusal, got %v", err)
	}
}

func TestTeardownGuard_StaleStartingRowIsDestroyable(t *testing.T) {
	var asked []string
	got, err := resolveGuard(t, metaReader(&awspkg.SandboxMetadata{Status: "starting", LaunchAccount: "mgmt-use2", CreatedAt: guardNow.Add(-time.Hour)}, nil), stateReader(nil, &asked))
	if err != nil || got != "mgmt-use2" {
		t.Fatalf("a create that died long ago must stay destroyable, got (%q, %v)", got, err)
	}
}

// A read error other than "no row" must not become a home-account destroy:
// for a linked box that reports success while the instance keeps billing.
func TestTeardownGuard_ReadErrorFailsClosed(t *testing.T) {
	var asked []string
	_, err := resolveGuard(t, metaReader(nil, errors.New(`parse created_at ""`)), stateReader(nil, &asked))
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("want a fail-closed refusal, got %v", err)
	}
}

func TestTeardownGuard_NoRowNoLinkedStateIsHome(t *testing.T) {
	var asked []string
	notFound := awspkg.ErrSandboxNotFound
	got, err := resolveGuard(t, metaReader(nil, notFound), stateReader(map[string]string{
		// A destroyed linked box leaves an empty state behind; that is not a live box.
		"tf-km/use2/sandboxes/sb-1f8b90a9/terraform.tfstate": `{"version":4,"resources":[]}`,
	}, &asked))
	if err != nil || got != "" {
		t.Fatalf("got (%q, %v), want home", got, err)
	}
	// Only link labels other than the home label are probed (use1 is home).
	if len(asked) != 1 || asked[0] != "tf-km/use2/sandboxes/sb-1f8b90a9/terraform.tfstate" {
		t.Fatalf("probed %v, want only the use2 key", asked)
	}
}

func TestTeardownGuard_NoRowButLinkedStateRefuses(t *testing.T) {
	var asked []string
	_, err := resolveGuard(t, metaReader(nil, awspkg.ErrSandboxNotFound), stateReader(map[string]string{
		"tf-km/use2/sandboxes/sb-1f8b90a9/terraform.tfstate": `{"version":4,"resources":[{"type":"aws_instance"}]}`,
	}, &asked))
	if err == nil || !strings.Contains(err.Error(), "use2") || !strings.Contains(err.Error(), "mgmt-use2") {
		t.Fatalf("want a refusal naming the label and link, got %v", err)
	}
}

func TestTeardownGuard_NoDynamoClientIsHome(t *testing.T) {
	got, err := resolveTeardownLaunchAccount(context.Background(), nil, nil, guardLinks, "tf-km", "use1", "sb-x", guardNow)
	if err != nil || got != "" {
		t.Fatalf("got (%q, %v), want home", got, err)
	}
}
