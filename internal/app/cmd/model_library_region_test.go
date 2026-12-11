package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
	"github.com/whereiskurt/klanker-maker/pkg/profile"
)

const (
	mlPrimary = "km-models-123456789012-use1"
	mlReplica = "km-models-123456789012-use2"
)

func mlConfig(replicas ...string) *config.Config {
	return &config.Config{
		ApplicationAccountID: "123456789012",
		PrimaryRegion:        "us-east-1",
		ResourcePrefix:       "km",
		ModelLibrary:         config.ModelLibraryConfig{ReplicaRegions: replicas},
	}
}

// With no replica_regions the choice is byte-identical to the pre-replica
// behaviour: the primary bucket, the create's own HeadBucket client, no output.
func TestModelLibraryBucketForLaunch_NoReplicasIsPrimary(t *testing.T) {
	cfg := mlConfig()
	linked := &LaunchTarget{LinkName: "gpu", Region: "us-east-2", GPULauncherModuleVersion: "v1.2.0"}
	for _, tc := range []struct {
		region string
		target *LaunchTarget
	}{{"", nil}, {"us-east-1", nil}, {"us-east-2", nil}, {"us-east-2", linked}} {
		var out bytes.Buffer
		b, r := modelLibraryBucketForLaunch(cfg, tc.region, tc.target, &out)
		if b != cfg.GetModelLibraryBucket() || b != mlPrimary || r != "" {
			t.Errorf("region %q linked=%v: got (%q,%q), want (%q,\"\")", tc.region, tc.target != nil, b, r, mlPrimary)
		}
		if out.Len() != 0 {
			t.Errorf("region %q: unexpected output %q", tc.region, out.String())
		}
	}
}

// A home launch in a replica region exports the replica, HeadBucket'd in the
// replica's region.
func TestModelLibraryBucketForLaunch_HomeReplica(t *testing.T) {
	var out bytes.Buffer
	b, r := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-east-2", nil, &out)
	if b != mlReplica || r != "us-east-2" {
		t.Fatalf("got (%q,%q), want (%q,us-east-2)", b, r, mlReplica)
	}
	if out.Len() != 0 {
		t.Errorf("unexpected output %q", out.String())
	}
	// A non-replica region still gets the primary.
	if b, r := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-west-2", nil, nil); b != mlPrimary || r != "" {
		t.Errorf("us-west-2: got (%q,%q)", b, r)
	}
}

// A linked launch in a replica region keeps the primary bucket (the only one
// its grants name) and says why, once.
func TestModelLibraryBucketForLaunch_LinkedKeepsPrimary(t *testing.T) {
	var out bytes.Buffer
	target := &LaunchTarget{LinkName: "gpu", Region: "us-east-2", GPULauncherModuleVersion: "v1.2.0"}
	b, r := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-east-2", target, &out)
	if b != mlPrimary || r != "" {
		t.Fatalf("got (%q,%q), want (%q,\"\")", b, r, mlPrimary)
	}
	msg := out.String()
	if strings.Count(msg, "\n") != 1 || !strings.Contains(msg, "[info]") || !strings.Contains(msg, mlReplica) ||
		!strings.Contains(msg, "replica grants") {
		t.Errorf("info line = %q", msg)
	}
}

// The HeadBucket client for a replica is built in the replica's region; the
// primary keeps the create's own config.
func TestModelLibraryHeaderIn_Region(t *testing.T) {
	orig := newModelLibraryHeader
	t.Cleanup(func() { newModelLibraryHeader = orig })
	var seen []string
	newModelLibraryHeader = func(c awssdk.Config) modelLibraryBucketHeader {
		seen = append(seen, c.Region)
		return &fakeLibHead{}
	}
	base := awssdk.Config{Region: "us-east-1"}
	modelLibraryHeaderIn(base, "")
	modelLibraryHeaderIn(base, "us-east-2")
	if strings.Join(seen, ",") != "us-east-1,us-east-2" || base.Region != "us-east-1" {
		t.Errorf("regions seen %v, base %q", seen, base.Region)
	}
}

// A home box exported a replica gets the ec2spot grant (service.hcl module
// input) and the identity export for THAT bucket: both are rendered from the
// one KM_MODEL_LIBRARY_BUCKET value applyModelLibraryExport sets.
func TestModelLibraryReplica_ModuleInputEqualsExport(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "pkg", "compiler", "testdata", "ec2-basic.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := profile.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")

	bucket, _ := modelLibraryBucketForLaunch(mlConfig("us-east-2"), "us-east-2", nil, nil)
	export := applyModelLibraryExport(context.Background(), bucket, &fakeLibHead{}, nil, nil)
	if export != mlReplica || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlReplica {
		t.Fatalf("export %q env %q, want %q", export, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlReplica)
	}
	net := &compiler.NetworkConfig{
		VPCID: "vpc-1", PublicSubnets: []string{"subnet-a"}, AvailabilityZones: []string{"us-east-2a"},
		VSCodeSSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5 km-test-key",
	}
	a, err := compiler.Compile(p, "sb-mlrep01", false, net, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.ServiceHCL, `model_library_bucket = "`+export+`"`) {
		t.Errorf("service.hcl module input does not name the exported bucket %s:\n%s", export, a.ServiceHCL)
	}
	if !strings.Contains(a.UserData, `export KM_MODEL_LIBRARY_BUCKET="`+export+`"`) {
		t.Error("userdata identity export does not name the exported bucket")
	}
}

// regionHeads installs a HeadBucket seam whose answer depends on the client's
// region: us-east-1 is the primary's, us-east-2 the replica's.
func regionHeads(t *testing.T, primaryErr, replicaErr error) map[string]*fakeLibHead {
	t.Helper()
	orig := newModelLibraryHeader
	t.Cleanup(func() { newModelLibraryHeader = orig })
	heads := map[string]*fakeLibHead{"us-east-1": {err: primaryErr}, "us-east-2": {err: replicaErr}}
	newModelLibraryHeader = func(c awssdk.Config) modelLibraryBucketHeader {
		h, ok := heads[c.Region]
		if !ok {
			t.Fatalf("unexpected HeadBucket region %q", c.Region)
		}
		return h
	}
	return heads
}

func TestApplyModelLibraryExportForLaunch_ReplicaPresent(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	heads := regionHeads(t, nil, nil)
	var warn bytes.Buffer
	got := applyModelLibraryExportForLaunch(context.Background(), mlConfig("us-east-2"), "us-east-2", nil, awssdk.Config{Region: "us-east-1"}, &warn)
	if got != mlReplica || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlReplica {
		t.Fatalf("got %q env %q, want %q", got, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlReplica)
	}
	if heads["us-east-1"].calls != 0 || warn.Len() != 0 {
		t.Errorf("primary must not be checked and nothing printed; primary calls %d, out %q", heads["us-east-1"].calls, warn.String())
	}
}

// A missing replica falls back to the primary (same gate), with one warning.
func TestApplyModelLibraryExportForLaunch_ReplicaMissingFallsBackToPrimary(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	regionHeads(t, nil, &s3types.NotFound{})
	var warn bytes.Buffer
	got := applyModelLibraryExportForLaunch(context.Background(), mlConfig("us-east-2"), "us-east-2", nil, awssdk.Config{Region: "us-east-1"}, &warn)
	if got != mlPrimary || os.Getenv("KM_MODEL_LIBRARY_BUCKET") != mlPrimary {
		t.Fatalf("got %q env %q, want primary %q", got, os.Getenv("KM_MODEL_LIBRARY_BUCKET"), mlPrimary)
	}
	msg := warn.String()
	if strings.Count(msg, "\n") != 1 || !strings.Contains(msg, mlReplica) || !strings.Contains(msg, "falling back") {
		t.Errorf("warning = %q", msg)
	}
}

// An unreachable replica (any HeadBucket error) also falls back.
func TestApplyModelLibraryExportForLaunch_ReplicaErrorFallsBackToPrimary(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "")
	regionHeads(t, nil, errors.New("access denied"))
	if got := applyModelLibraryExportForLaunch(context.Background(), mlConfig("us-east-2"), "us-east-2", nil, awssdk.Config{Region: "us-east-1"}, nil); got != mlPrimary {
		t.Fatalf("got %q, want primary", got)
	}
}

// Replica and primary both missing: nothing exported, an inherited value unset.
func TestApplyModelLibraryExportForLaunch_BothMissingWithholds(t *testing.T) {
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "inherited")
	regionHeads(t, &s3types.NotFound{}, &s3types.NotFound{})
	var warn bytes.Buffer
	got := applyModelLibraryExportForLaunch(context.Background(), mlConfig("us-east-2"), "us-east-2", nil, awssdk.Config{Region: "us-east-1"}, &warn)
	if got != "" {
		t.Fatalf("got %q, want nothing exported", got)
	}
	if _, set := os.LookupEnv("KM_MODEL_LIBRARY_BUCKET"); set {
		t.Errorf("KM_MODEL_LIBRARY_BUCKET must be unset, got %q", os.Getenv("KM_MODEL_LIBRARY_BUCKET"))
	}
	if !strings.Contains(warn.String(), mlReplica) || !strings.Contains(warn.String(), mlPrimary+" does not exist") {
		t.Errorf("warnings = %q", warn.String())
	}
}

// A malformed replica_regions entry is warned about at create time.
func TestModelLibraryBucketForLaunch_WarnsOnMalformedReplicaRegion(t *testing.T) {
	var out bytes.Buffer
	b, r := modelLibraryBucketForLaunch(mlConfig("use2"), "us-east-2", nil, &out)
	if b != mlPrimary || r != "" {
		t.Fatalf("got (%q,%q), want primary", b, r)
	}
	if !strings.Contains(out.String(), `"use2"`) || !strings.Contains(out.String(), "[warn]") {
		t.Errorf("output = %q", out.String())
	}
}
