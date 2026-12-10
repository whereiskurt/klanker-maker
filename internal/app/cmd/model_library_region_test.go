package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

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
