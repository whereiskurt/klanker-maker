package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	appcfg "github.com/whereiskurt/klanker-maker/internal/app/config"
)

type fakeModelLibS3 struct {
	calls      int
	headErr    error
	versioning s3types.BucketVersioningStatus
	objects    []s3types.Object
	policy     string
}

func (f *fakeModelLibS3) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	f.calls++
	return &s3.HeadBucketOutput{}, f.headErr
}
func (f *fakeModelLibS3) GetBucketVersioning(context.Context, *s3.GetBucketVersioningInput, ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error) {
	f.calls++
	return &s3.GetBucketVersioningOutput{Status: f.versioning}, nil
}
func (f *fakeModelLibS3) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.calls++
	return &s3.ListObjectsV2Output{Contents: f.objects}, nil
}
func (f *fakeModelLibS3) GetBucketPolicy(context.Context, *s3.GetBucketPolicyInput, ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error) {
	f.calls++
	return &s3.GetBucketPolicyOutput{Policy: awssdk.String(f.policy)}, nil
}

func TestModelLibraryBucket_Results(t *testing.T) {
	ctx := context.Background()
	f := &fakeModelLibS3{}
	if r := checkModelLibraryBucket(ctx, f, ""); r.Status != CheckSkipped || f.calls != 0 {
		t.Errorf("unconfigured: %v calls=%d", r.Status, f.calls)
	}
	f.versioning = s3types.BucketVersioningStatusEnabled
	if r := checkModelLibraryBucket(ctx, f, "b"); r.Status != CheckOK {
		t.Errorf("enabled: %v", r)
	}
	f.versioning = s3types.BucketVersioningStatusSuspended
	if r := checkModelLibraryBucket(ctx, f, "b"); r.Status != CheckWarn {
		t.Errorf("suspended: %v", r)
	}
	f.headErr = errors.New("404")
	if r := checkModelLibraryBucket(ctx, f, "b"); r.Status != CheckWarn {
		t.Errorf("missing: %v", r)
	}
}

func TestModelLibraryIncoming_Results(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	obj := func(age time.Duration) []s3types.Object {
		return []s3types.Object{{Key: awssdk.String("incoming/org--m/abc/f.bin"), LastModified: awssdk.Time(now.Add(-age))}}
	}
	f := &fakeModelLibS3{}
	if r := checkModelLibraryIncoming(ctx, f, "", now); r.Status != CheckSkipped || f.calls != 0 {
		t.Errorf("unconfigured: %v calls=%d", r.Status, f.calls)
	}
	f.objects = obj(25 * time.Hour)
	r := checkModelLibraryIncoming(ctx, f, "b", now)
	if r.Status != CheckWarn || !strings.Contains(r.Message, "org--m") || !strings.Contains(r.Remediation, "km models add") {
		t.Errorf("25h: %+v", r)
	}
	f.objects = obj(time.Hour)
	if r := checkModelLibraryIncoming(ctx, f, "b", now); r.Status != CheckOK {
		t.Errorf("1h: %+v", r)
	}
}

func TestModelLibraryLinkGrants_Results(t *testing.T) {
	ctx := context.Background()
	links := map[string]appcfg.LaunchAccountConfig{"east": {GPULauncherModuleVersion: "v1.2.0"}}
	sid := modelLibraryGrantSid("km", "east")
	pol := func(action string) string {
		return `{"Version":"2012-10-17","Statement":[{"Sid":"` + sid + `","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:role/x"},"Action":` + action + `,"Resource":"*"}]}`
	}

	f := &fakeModelLibS3{}
	if r := checkModelLibraryLinkGrants(ctx, nil, f, "b", "km"); r.Status != CheckSkipped || f.calls != 0 {
		t.Errorf("no links: %v calls=%d", r.Status, f.calls)
	}
	if r := checkModelLibraryLinkGrants(ctx, links, f, "", "km"); r.Status != CheckSkipped || f.calls != 0 {
		t.Errorf("unconfigured: %v calls=%d", r.Status, f.calls)
	}
	f.policy = pol(`["s3:GetObject","s3:ListBucket"]`)
	if r := checkModelLibraryLinkGrants(ctx, links, f, "b", "km"); r.Status != CheckOK {
		t.Errorf("ok: %+v", r)
	}
	f.policy = pol(`["s3:GetObject","s3:PutObject"]`)
	if r := checkModelLibraryLinkGrants(ctx, links, f, "b", "km"); r.Status != CheckWarn {
		t.Errorf("put: %+v", r)
	}
	f.policy = `{"Version":"2012-10-17","Statement":[]}`
	r := checkModelLibraryLinkGrants(ctx, links, f, "b", "km")
	if r.Status != CheckWarn || !strings.Contains(r.Remediation, "km account register east --from-fragment ~/.km/account-links/east.link.yaml") {
		t.Errorf("missing grant: %+v", r)
	}
}

// A link whose bucket-policy grant is present and read-only is still WARN when
// it records gpu-launcher-account < v1.2.0 (or nothing): its box role cannot
// read the library.
func TestModelLibraryLinkGrants_OldLauncherModuleWarns(t *testing.T) {
	ctx := context.Background()
	pol := func(names ...string) string {
		var stmts []string
		for _, n := range names {
			stmts = append(stmts, `{"Sid":"`+modelLibraryGrantSid("km", n)+`","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:role/x"},"Action":["s3:GetObject","s3:ListBucket"],"Resource":"*"}`)
		}
		return `{"Version":"2012-10-17","Statement":[` + strings.Join(stmts, ",") + `]}`
	}
	for _, ver := range []string{"", "v1.1.0"} {
		links := map[string]appcfg.LaunchAccountConfig{
			"new": {GPULauncherModuleVersion: "v1.2.0"},
			"old": {GPULauncherModuleVersion: ver},
		}
		f := &fakeModelLibS3{policy: pol("new", "old")}
		r := checkModelLibraryLinkGrants(ctx, links, f, "b", "km")
		if r.Status != CheckWarn {
			t.Fatalf("version %q: status %v, want WARN: %+v", ver, r.Status, r)
		}
		if !strings.Contains(r.Message, "old") || strings.Contains(r.Message, "new,") {
			t.Errorf("version %q: message should name only the old link: %q", ver, r.Message)
		}
		if !strings.Contains(r.Remediation, "km account add old ... --force then km account register old") {
			t.Errorf("version %q: remediation %q", ver, r.Remediation)
		}
	}
}
