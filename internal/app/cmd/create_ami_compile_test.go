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
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
	"github.com/whereiskurt/klanker-maker/pkg/profile"
)

// slugCompileProfile is the compiler's ec2-basic test profile with the DLAMI
// slug in place of its AMI, so it is a full, compilable EC2 profile that only
// compiles once the slug has been resolved.
func slugCompileProfile(t *testing.T) *profile.SandboxProfile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "pkg", "compiler", "testdata", "ec2-basic.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := profile.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	p.Spec.Runtime.AMI = "dlami-ubuntu-24.04"
	return p
}

func slugCompileNetwork() *compiler.NetworkConfig {
	return &compiler.NetworkConfig{
		VPCID: "vpc-1", PublicSubnets: []string{"subnet-a"}, AvailabilityZones: []string{"us-east-2a"},
		VSCodeSSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5 km-test-key",
	}
}

// TestResolveAMIAndCompile_CompileSeesResolvedID drives the local create path's
// first compile with a slug profile. The compile must see the launch region's raw
// image id: the compiler refuses an unresolved slug, so a compile that ran before
// resolution fails every GPU create (they all inherit the slug from
// base/gpu/serve.yaml).
func TestResolveAMIAndCompile_CompileSeesResolvedID(t *testing.T) {
	m := &mockEC2AMI{describeImagesOut: dlamiImages()}
	regions := installAMIResolverFake(t, m)
	p := slugCompileProfile(t)
	var out bytes.Buffer

	artifacts, _, err := resolveAMIAndCompile(context.Background(), awssdk.Config{Region: "us-east-1"}, nil, "us-east-2", "ec2", p, "sb-amislug1", true, slugCompileNetwork(), &out)
	if err != nil {
		t.Fatalf("resolveAMIAndCompile: %v", err)
	}
	if artifacts == nil {
		t.Fatal("expected compiled artifacts")
	}
	if !strings.Contains(artifacts.ServiceHCL, "ami-0000000000000bbbb") {
		t.Errorf("service.hcl does not carry the resolved image id:\n%s", artifacts.ServiceHCL)
	}
	if strings.Contains(artifacts.ServiceHCL, "dlami-ubuntu-24.04") {
		t.Error("service.hcl still names the slug")
	}
	// Resolved once, in the launch region: one client, one DescribeImages.
	if len(*regions) != 1 || (*regions)[0] != "us-east-2" {
		t.Errorf("client regions = %v, want [us-east-2]", *regions)
	}
	if strings.Join(m.callOrder, ",") != "DescribeImages" {
		t.Errorf("calls = %v, want one DescribeImages", m.callOrder)
	}
}

// TestResolveAMIAndCompile_DockerSkipsResolution: the docker substrate ignores
// the AMI, so the slug is neither resolved nor rejected and no client is built.
func TestResolveAMIAndCompile_DockerSkipsResolution(t *testing.T) {
	m := &mockEC2AMI{}
	regions := installAMIResolverFake(t, m)
	p := slugCompileProfile(t)
	p.Spec.Runtime.Substrate = "docker"

	if _, devices, err := resolveAMIAndCompile(context.Background(), awssdk.Config{Region: "us-east-1"}, nil, "us-east-2", "docker", p, "sb-amislug2", true, slugCompileNetwork(), &bytes.Buffer{}); err != nil || devices != nil {
		t.Fatalf("docker compile: devices=%v err=%v", devices, err)
	}
	if len(*regions) != 0 || p.Spec.Runtime.AMI != "dlami-ubuntu-24.04" {
		t.Errorf("docker must not resolve the AMI: clients=%v ami=%q", *regions, p.Spec.Runtime.AMI)
	}
}

// TestResolveAMIAndCompile_AssumeFailureAbortsCreate: for a linked launch the
// image is looked up through the launcher role; a failed assume aborts the create
// (fail closed, like the capacity gate) and nothing is compiled.
func TestResolveAMIAndCompile_AssumeFailureAbortsCreate(t *testing.T) {
	m := &mockEC2AMI{describeImagesOut: dlamiImages()}
	regions := installAMIResolverFake(t, m)
	orig := kmaws.AssumeRoleConfig
	kmaws.AssumeRoleConfig = func(context.Context, awssdk.Config, string, string, string) (awssdk.Config, error) {
		return awssdk.Config{}, errors.New("AccessDenied: not authorized to perform sts:AssumeRole")
	}
	t.Cleanup(func() { kmaws.AssumeRoleConfig = orig })

	target := &LaunchTarget{LinkName: "gpu", LauncherRoleARN: "arn:aws:iam::222233334444:role/km-gpu-launcher", ExternalID: "x", Region: "us-east-2"}
	artifacts, _, err := resolveAMIAndCompile(context.Background(), awssdk.Config{Region: "us-east-1"}, target, "us-east-2", "ec2", slugCompileProfile(t), "sb-amislug3", true, slugCompileNetwork(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "assume launcher role") {
		t.Fatalf("expected the assume failure to abort the create, got %v", err)
	}
	if artifacts != nil || len(*regions) != 0 {
		t.Errorf("nothing may be compiled or looked up after a failed assume: artifacts=%v clients=%v", artifacts != nil, *regions)
	}
}

// TestRunCreate_NoCompileBeforeAMIResolution pins the ordering in runCreate: the
// first compiler.Compile there must come after the AMI is resolved, and the AMI
// is resolved once. A compile moved ahead of resolution regresses every slug
// profile to "reached the compiler unresolved".
func TestRunCreate_NoCompileBeforeAMIResolution(t *testing.T) {
	src, err := os.ReadFile("create.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	start := strings.Index(s, "\nfunc runCreate(")
	end := strings.Index(s, "\nfunc runCreateRemote(")
	if start == -1 || end == -1 {
		t.Fatal("create.go: could not locate runCreate/runCreateRemote boundaries")
	}
	fn := s[start:end]

	resolveIdx := strings.Index(fn, "resolveAMIAndCompile(")
	if resolveIdx == -1 {
		t.Fatal("runCreate does not call resolveAMIAndCompile(")
	}
	if compileIdx := strings.Index(fn, "compiler.Compile("); compileIdx != -1 && compileIdx < resolveIdx {
		t.Errorf("runCreate calls compiler.Compile( at offset %d, before the AMI is resolved at offset %d", compileIdx, resolveIdx)
	}
	if n := strings.Count(fn, "prepareLaunchAMI(") + strings.Count(fn, "resolveAMIAndCompile("); n != 1 {
		t.Errorf("runCreate resolves the launch AMI %d times, want once", n)
	}
}
