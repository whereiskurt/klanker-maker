package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/profile"
)

// installAMIResolverFake points NewAMIResolverEC2Func at m for one test and
// records the region of every config a client was built from.
func installAMIResolverFake(t *testing.T, m *mockEC2AMI) *[]string {
	t.Helper()
	var regions []string
	orig := NewAMIResolverEC2Func
	NewAMIResolverEC2Func = func(cfg awssdk.Config) kmaws.EC2AMIAPI {
		regions = append(regions, cfg.Region)
		return m
	}
	t.Cleanup(func() { NewAMIResolverEC2Func = orig })
	return &regions
}

func amiProfile(ami string) *profile.SandboxProfile {
	return &profile.SandboxProfile{Spec: profile.Spec{Runtime: profile.RuntimeSpec{AMI: ami}}}
}

func dlamiImages() *ec2.DescribeImagesOutput {
	return &ec2.DescribeImagesOutput{Images: []ec2types.Image{
		{ImageId: awssdk.String("ami-0000000000000aaaa"), CreationDate: awssdk.String("2026-11-01T00:00:00.000Z")},
		{ImageId: awssdk.String("ami-0000000000000bbbb"), CreationDate: awssdk.String("2026-12-04T00:00:00.000Z")},
	}}
}

func TestResolveProfileAMI_RawIDUntouched(t *testing.T) {
	m := &mockEC2AMI{}
	regions := installAMIResolverFake(t, m)
	p := amiProfile("ami-0123456789abcdef0")
	var out bytes.Buffer

	if err := resolveProfileAMI(context.Background(), awssdk.Config{Region: "us-east-2"}, p, &out); err != nil {
		t.Fatalf("resolveProfileAMI: %v", err)
	}
	if p.Spec.Runtime.AMI != "ami-0123456789abcdef0" {
		t.Errorf("AMI changed to %q", p.Spec.Runtime.AMI)
	}
	if len(m.callOrder) != 0 || len(*regions) != 0 {
		t.Errorf("expected zero client calls for a raw id, got calls=%v clients=%v", m.callOrder, *regions)
	}
	if out.Len() != 0 {
		t.Errorf("expected no output, got %q", out.String())
	}
}

func TestResolveProfileAMI_SlugReplaced(t *testing.T) {
	m := &mockEC2AMI{describeImagesOut: dlamiImages()}
	regions := installAMIResolverFake(t, m)
	p := amiProfile("dlami-ubuntu-24.04")
	var out bytes.Buffer

	if err := resolveProfileAMI(context.Background(), awssdk.Config{Region: "us-east-2"}, p, &out); err != nil {
		t.Fatalf("resolveProfileAMI: %v", err)
	}
	if p.Spec.Runtime.AMI != "ami-0000000000000bbbb" {
		t.Errorf("AMI = %q, want the newest image", p.Spec.Runtime.AMI)
	}
	if want := "  AMI: dlami-ubuntu-24.04 → ami-0000000000000bbbb (us-east-2)\n"; out.String() != want {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
	if len(*regions) != 1 || (*regions)[0] != "us-east-2" {
		t.Errorf("client regions = %v, want [us-east-2]", *regions)
	}
}

func TestResolveProfileAMI_NoImageFailsCreate(t *testing.T) {
	m := &mockEC2AMI{describeImagesOut: &ec2.DescribeImagesOutput{}}
	installAMIResolverFake(t, m)
	p := amiProfile("dlami-ubuntu-24.04")

	err := resolveProfileAMI(context.Background(), awssdk.Config{Region: "ca-central-1"}, p, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "dlami-ubuntu-24.04") {
		t.Fatalf("expected an error naming the slug, got %v", err)
	}
	if p.Spec.Runtime.AMI != "dlami-ubuntu-24.04" {
		t.Errorf("AMI must stay unresolved on failure, got %q", p.Spec.Runtime.AMI)
	}
}

// TestPrepareLaunchAMI_DormantMakesNoCall: a profile with no resolvable slug and
// no extra volume must not build a client at all (dormant ⇒ no new AWS call).
func TestPrepareLaunchAMI_DormantMakesNoCall(t *testing.T) {
	m := &mockEC2AMI{}
	regions := installAMIResolverFake(t, m)
	for _, ami := range []string{"", "ubuntu-24.04", "ami-0123456789abcdef0"} {
		devices, err := prepareLaunchAMI(context.Background(), awssdk.Config{Region: "us-east-1"}, nil, "us-east-1", amiProfile(ami), &bytes.Buffer{})
		if err != nil || devices != nil {
			t.Errorf("ami=%q: got devices=%v err=%v, want nil, nil", ami, devices, err)
		}
	}
	if len(*regions) != 0 {
		t.Errorf("expected no client built, got %v", *regions)
	}
}

// TestPrepareLaunchAMI_ResolvesInLaunchRegionThenReadsBDM: a home launch whose
// profile region differs from the operator's default region resolves the slug,
// and reads the image's block device mappings, in the launch region; the DLAMI
// id is per region, so the operator's default region would name the wrong image.
func TestPrepareLaunchAMI_ResolvesInLaunchRegionThenReadsBDM(t *testing.T) {
	// Newest image first: the fake answers both calls with this one output, and
	// the BDM lookup reads Images[0] of its by-id answer.
	out := dlamiImages()
	out.Images[0], out.Images[1] = out.Images[1], out.Images[0]
	out.Images[0].BlockDeviceMappings = []ec2types.BlockDeviceMapping{
		{DeviceName: awssdk.String("/dev/sda1")},
		{DeviceName: awssdk.String("/dev/sdf")},
	}
	m := &mockEC2AMI{describeImagesOut: out}
	regions := installAMIResolverFake(t, m)
	p := amiProfile("dlami-ubuntu-24.04")
	p.Spec.Runtime.AdditionalVolume = &profile.AdditionalVolumeSpec{Size: 300, MountPoint: "/data"}

	devices, err := prepareLaunchAMI(context.Background(), awssdk.Config{Region: "us-east-1"}, nil, "us-west-2", p, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("prepareLaunchAMI: %v", err)
	}
	if p.Spec.Runtime.AMI != "ami-0000000000000bbbb" {
		t.Errorf("AMI = %q, want resolved id", p.Spec.Runtime.AMI)
	}
	if len(devices) != 2 || devices[1] != "/dev/sdf" {
		t.Errorf("devices = %v, want the resolved image's BDM", devices)
	}
	for _, r := range *regions {
		if r != "us-west-2" {
			t.Errorf("client built for region %q, want the launch region us-west-2 (all: %v)", r, *regions)
		}
	}
	if got := strings.Join(m.callOrder, ","); got != "DescribeImages,DescribeImages" {
		t.Errorf("calls = %s, want resolve then BDM lookup", got)
	}
}
