package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type fakeLibHead struct {
	err   error
	calls int
}

func (f *fakeLibHead) HeadBucket(_ context.Context, _ *s3.HeadBucketInput, _ ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	f.calls++
	return &s3.HeadBucketOutput{}, f.err
}

func TestModelLibraryExport_Decision(t *testing.T) {
	ctx := context.Background()
	const b = "km-models-123-use1"
	cases := []struct {
		name     string
		bucket   string
		headErr  error
		target   *LaunchTarget
		want     string
		reason   string
		maxCalls int
	}{
		{name: "unconfigured", bucket: "", want: "", maxCalls: 0},
		{name: "home, bucket exists", bucket: b, want: b, maxCalls: 1},
		{name: "home, bucket missing", bucket: b, headErr: &s3types.NotFound{}, want: "", reason: "does not exist yet", maxCalls: 1},
		{name: "home, head error", bucket: b, headErr: errors.New("boom"), want: "", reason: "not reachable", maxCalls: 1},
		{name: "linked, v1.2.0", bucket: b, target: &LaunchTarget{LinkName: "east", GPULauncherModuleVersion: "v1.2.0"}, want: b, maxCalls: 1},
		{name: "linked, v1.10.0", bucket: b, target: &LaunchTarget{LinkName: "east", GPULauncherModuleVersion: "v1.10.0"}, want: b, maxCalls: 1},
		{name: "linked, v1.1.0", bucket: b, target: &LaunchTarget{LinkName: "east", GPULauncherModuleVersion: "v1.1.0"}, want: "", reason: "km account add east", maxCalls: 0},
		{name: "linked, unrecorded", bucket: b, target: &LaunchTarget{LinkName: "east"}, want: "", reason: "unrecorded", maxCalls: 0},
		{name: "linked v1.2.0, bucket missing", bucket: b, headErr: &s3types.NotFound{}, target: &LaunchTarget{LinkName: "east", GPULauncherModuleVersion: "v1.2.0"}, want: "", reason: "does not exist", maxCalls: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := &fakeLibHead{err: c.headErr}
			got, reason := modelLibraryExportFor(ctx, c.bucket, h, c.target)
			if got != c.want {
				t.Errorf("export = %q, want %q", got, c.want)
			}
			if c.reason != "" && !strings.Contains(reason, c.reason) {
				t.Errorf("reason %q lacks %q", reason, c.reason)
			}
			if c.reason == "" && reason != "" {
				t.Errorf("unexpected reason %q", reason)
			}
			if h.calls > c.maxCalls {
				t.Errorf("HeadBucket calls = %d, want <= %d", h.calls, c.maxCalls)
			}
		})
	}
}

// applyModelLibraryExport must UNSET an inherited variable (the create-handler
// Lambda carries it in its environment) when the box cannot read the library.
func TestApplyModelLibraryExport_UnsetsInheritedEnv(t *testing.T) {
	ctx := context.Background()
	t.Setenv("KM_MODEL_LIBRARY_BUCKET", "inherited-from-lambda-env")

	var warn bytes.Buffer
	applyModelLibraryExport(ctx, "km-models-123-use1", &fakeLibHead{err: &s3types.NotFound{}}, nil, &warn)
	if v, ok := os.LookupEnv("KM_MODEL_LIBRARY_BUCKET"); ok {
		t.Errorf("KM_MODEL_LIBRARY_BUCKET still set (%q) for a missing bucket", v)
	}
	if !strings.Contains(warn.String(), "[warn]") {
		t.Errorf("expected a warning, got %q", warn.String())
	}

	applyModelLibraryExport(ctx, "km-models-123-use1", &fakeLibHead{}, &LaunchTarget{LinkName: "x", GPULauncherModuleVersion: "v1.2.0"}, nil)
	if v := os.Getenv("KM_MODEL_LIBRARY_BUCKET"); v != "km-models-123-use1" {
		t.Errorf("KM_MODEL_LIBRARY_BUCKET = %q, want the bucket", v)
	}

	applyModelLibraryExport(ctx, "km-models-123-use1", &fakeLibHead{}, &LaunchTarget{LinkName: "x", GPULauncherModuleVersion: "v1.1.0"}, nil)
	if _, ok := os.LookupEnv("KM_MODEL_LIBRARY_BUCKET"); ok {
		t.Error("KM_MODEL_LIBRARY_BUCKET set for a link below v1.2.0")
	}
}

func TestLauncherVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		v    string
		want bool
	}{{"v1.2.0", true}, {"v1.2.1", true}, {"v2.0.0", true}, {"v1.10.0", true}, {"v1.1.9", false}, {"v0.9.0", false}, {"", false}, {"garbage", false}, {"v1.2", false}} {
		if got := launcherVersionAtLeast(c.v, "v1.2.0"); got != c.want {
			t.Errorf("launcherVersionAtLeast(%q) = %v, want %v", c.v, got, c.want)
		}
	}
}

// The account add path records exactly the version that gates the export.
func TestGPULauncherModuleVersionMeetsLibraryMinimum(t *testing.T) {
	if !launcherVersionAtLeast(gpuLauncherModuleVersion, modelLibraryMinLauncherVersion) {
		t.Fatalf("gpuLauncherModuleVersion %s is below the model library minimum %s", gpuLauncherModuleVersion, modelLibraryMinLauncherVersion)
	}
}
