package aws

import (
	"context"
	"errors"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func TestIsResolvableAMISlug(t *testing.T) {
	cases := map[string]bool{
		"dlami-ubuntu-24.04":    true,
		"dlami-ubuntu-22.04":    false,
		"ubuntu-24.04":          false,
		"amazon-linux-2023":     false,
		"":                      false,
		"ami-0123456789abcdef0": false,
	}
	for in, want := range cases {
		if got := IsResolvableAMISlug(in); got != want {
			t.Errorf("IsResolvableAMISlug(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestResolveAMISlug_PicksNewest(t *testing.T) {
	m := &mockEC2AMI{describeOut: &ec2.DescribeImagesOutput{Images: []types.Image{
		{ImageId: awssdk.String("ami-00000000000000001"), CreationDate: awssdk.String("2026-10-01T00:00:00.000Z")},
		{ImageId: awssdk.String("ami-00000000000000003"), CreationDate: awssdk.String("2026-12-04T00:00:00.000Z")},
		{ImageId: awssdk.String("ami-00000000000000002"), CreationDate: awssdk.String("2026-11-15T00:00:00.000Z")},
	}}}
	got, err := ResolveAMISlug(context.Background(), m, "dlami-ubuntu-24.04")
	if err != nil {
		t.Fatalf("ResolveAMISlug: %v", err)
	}
	if got != "ami-00000000000000003" {
		t.Errorf("got %q, want the newest image ami-00000000000000003", got)
	}

	in := m.describeInput
	if in == nil {
		t.Fatal("DescribeImages was not called")
	}
	if len(in.Owners) != 1 || in.Owners[0] != "amazon" {
		t.Errorf("Owners = %v, want [amazon]", in.Owners)
	}
	filters := map[string][]string{}
	for _, f := range in.Filters {
		filters[awssdk.ToString(f.Name)] = f.Values
	}
	if v := filters["name"]; len(v) != 1 || v[0] != "Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)*" {
		t.Errorf("name filter = %v", v)
	}
	if v := filters["state"]; len(v) != 1 || v[0] != "available" {
		t.Errorf("state filter = %v", v)
	}
}

func TestResolveAMISlug_NoImageIsError(t *testing.T) {
	m := &mockEC2AMI{describeOut: &ec2.DescribeImagesOutput{}}
	_, err := ResolveAMISlug(context.Background(), m, "dlami-ubuntu-24.04")
	if err == nil {
		t.Fatal("expected an error for an empty result")
	}
	if !strings.Contains(err.Error(), "dlami-ubuntu-24.04") || !strings.Contains(err.Error(), "no image matched in this region") {
		t.Errorf("error %q should name the slug and say no image matched in this region", err)
	}
}

func TestResolveAMISlug_ClientErrorIsWrapped(t *testing.T) {
	boom := errors.New("boom")
	m := &mockEC2AMI{describeErr: boom}
	_, err := ResolveAMISlug(context.Background(), m, "dlami-ubuntu-24.04")
	if !errors.Is(err, boom) {
		t.Fatalf("error %v should wrap the client error", err)
	}
}

func TestResolveAMISlug_UnknownSlugIsError(t *testing.T) {
	m := &mockEC2AMI{}
	if _, err := ResolveAMISlug(context.Background(), m, "ubuntu-24.04"); err == nil {
		t.Fatal("expected an error for a slug that is not resolvable")
	}
	if m.describeCalls != 0 {
		t.Errorf("DescribeImages called %d times for a non-resolvable slug", m.describeCalls)
	}
}
