package cmd

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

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

// fakeRegionalLib is one regional (or primary) bucket for the regional
// checks. It records every call and, like S3, refuses a request whose
// ExpectedBucketOwner is not the bucket's owner.
type fakeRegionalLib struct {
	calls    int
	owner    string // bucket owner; "" = the expected application account
	missing  bool
	pointers map[string]string // slug -> commit
	policy   string
	noPolicy bool
	owners   []string
	gets     []string
}

const regionalTestOwner = "111122223333"

type fakeS3Err struct{ code string }

func (e fakeS3Err) Error() string                 { return e.code }
func (e fakeS3Err) ErrorCode() string             { return e.code }
func (e fakeS3Err) ErrorMessage() string          { return e.code }
func (e fakeS3Err) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func (f *fakeRegionalLib) gate(owner *string) error {
	f.calls++
	f.owners = append(f.owners, awssdk.ToString(owner))
	if f.missing {
		return fakeS3Err{"NoSuchBucket"}
	}
	if f.owner != "" && awssdk.ToString(owner) != f.owner {
		return fakeS3Err{"AccessDenied"}
	}
	return nil
}
func (f *fakeRegionalLib) HeadBucket(_ context.Context, in *s3.HeadBucketInput, _ ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	if err := f.gate(in.ExpectedBucketOwner); err != nil {
		if f.missing {
			return nil, fakeS3Err{"NotFound"}
		}
		return nil, err
	}
	return &s3.HeadBucketOutput{}, nil
}
func (f *fakeRegionalLib) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if err := f.gate(in.ExpectedBucketOwner); err != nil {
		return nil, err
	}
	var objs []s3types.Object
	for slug := range f.pointers {
		objs = append(objs,
			s3types.Object{Key: awssdk.String("models/" + slug + "/current")},
			s3types.Object{Key: awssdk.String("models/" + slug + "/abc/current")}, // a model file, not a pointer
			s3types.Object{Key: awssdk.String("models/" + slug + "/abc/weights.bin")})
	}
	return &s3.ListObjectsV2Output{Contents: objs}, nil
}
func (f *fakeRegionalLib) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if err := f.gate(in.ExpectedBucketOwner); err != nil {
		return nil, err
	}
	key := awssdk.ToString(in.Key)
	f.gets = append(f.gets, key)
	slug := strings.TrimSuffix(strings.TrimPrefix(key, "models/"), "/current")
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(f.pointers[slug] + "\n"))}, nil
}
func (f *fakeRegionalLib) GetBucketPolicy(_ context.Context, in *s3.GetBucketPolicyInput, _ ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error) {
	if err := f.gate(in.ExpectedBucketOwner); err != nil {
		return nil, err
	}
	if f.noPolicy {
		return nil, fakeS3Err{"NoSuchBucketPolicy"}
	}
	return &s3.GetBucketPolicyOutput{Policy: awssdk.String(f.policy)}, nil
}

func regionalEnvFor(primary *fakeRegionalLib, regional map[string]*fakeRegionalLib, links map[string]appcfg.LaunchAccountConfig) modelLibraryRegionalEnv {
	var regions []string
	for r := range regional {
		regions = append(regions, r)
	}
	sort.Strings(regions)
	e := modelLibraryRegionalEnv{
		Regions:       regions,
		BucketFor:     func(r string) string { return "km-models-" + regionalTestOwner + "-" + r },
		Owner:         regionalTestOwner,
		PrimaryBucket: "km-models-primary",
		Factory: func(_ context.Context, r string) (ModelLibraryRegionalS3API, error) {
			return regional[r], nil
		},
		Links:  links,
		Prefix: "km",
	}
	if primary != nil {
		e.Primary = primary
	}
	return e
}

func TestModelLibraryRegionalChecks_DormantSkips(t *testing.T) {
	ctx := context.Background()
	primary := &fakeRegionalLib{}
	e := regionalEnvFor(primary, nil, nil)
	for _, r := range []CheckResult{
		checkModelLibraryRegionalBuckets(ctx, e),
		checkModelLibraryRegionalCurrency(ctx, e),
		checkModelLibraryRegionalGrants(ctx, e),
	} {
		if r.Status != CheckSkipped {
			t.Errorf("%s: status %v, want SKIPPED", r.Name, r.Status)
		}
	}
	if primary.calls != 0 {
		t.Errorf("dormant made %d AWS calls, want 0", primary.calls)
	}
}

func TestModelLibraryRegionalBuckets(t *testing.T) {
	ctx := context.Background()
	good := &fakeRegionalLib{}
	e := regionalEnvFor(nil, map[string]*fakeRegionalLib{"us-west-2": good}, nil)
	if r := checkModelLibraryRegionalBuckets(ctx, e); r.Status != CheckOK {
		t.Fatalf("present bucket: %+v", r)
	}
	if len(good.owners) == 0 || good.owners[0] != regionalTestOwner {
		t.Errorf("HeadBucket ExpectedBucketOwner = %v, want %s", good.owners, regionalTestOwner)
	}

	e = regionalEnvFor(nil, map[string]*fakeRegionalLib{"us-west-2": {missing: true}, "ca-central-1": good}, nil)
	r := checkModelLibraryRegionalBuckets(ctx, e)
	if r.Status != CheckWarn || !strings.Contains(r.Remediation, "km models region add us-west-2") || strings.Contains(r.Message, "ca-central-1") {
		t.Errorf("missing bucket: %+v", r)
	}

	// A squatter's bucket: S3 answers 403 for the wrong owner.
	e = regionalEnvFor(nil, map[string]*fakeRegionalLib{"us-west-2": {owner: "999999999999"}}, nil)
	r = checkModelLibraryRegionalBuckets(ctx, e)
	if r.Status != CheckWarn || !strings.Contains(r.Message, "km-models-"+regionalTestOwner+"-us-west-2") || !strings.Contains(r.Message, "not owned") {
		t.Errorf("foreign bucket: %+v", r)
	}
}

func TestModelLibraryRegionalCurrency(t *testing.T) {
	ctx := context.Background()
	primary := &fakeRegionalLib{pointers: map[string]string{"qwen": "c1", "llama": "c2"}}

	same := &fakeRegionalLib{pointers: map[string]string{"qwen": "c1", "llama": "c2"}}
	e := regionalEnvFor(primary, map[string]*fakeRegionalLib{"us-west-2": same}, nil)
	if r := checkModelLibraryRegionalCurrency(ctx, e); r.Status != CheckOK {
		t.Fatalf("in sync: %+v", r)
	}
	for _, k := range same.gets {
		if !strings.HasSuffix(k, "/current") {
			t.Errorf("read a non-pointer object %q", k)
		}
	}
	if same.owners[0] != regionalTestOwner {
		t.Errorf("regional ExpectedBucketOwner = %v", same.owners)
	}

	stale := &fakeRegionalLib{pointers: map[string]string{"qwen": "old"}}
	e = regionalEnvFor(primary, map[string]*fakeRegionalLib{"us-west-2": stale, "ca-central-1": same}, nil)
	r := checkModelLibraryRegionalCurrency(ctx, e)
	if r.Status != CheckWarn || !strings.Contains(r.Remediation, "km models sync --region us-west-2") ||
		!strings.Contains(r.Message, "lacks llama") || !strings.Contains(r.Message, "differs from the primary for qwen") ||
		strings.Contains(r.Remediation, "ca-central-1") {
		t.Errorf("stale region: %+v", r)
	}

	// A missing bucket is the buckets check's finding, not a currency one.
	e = regionalEnvFor(primary, map[string]*fakeRegionalLib{"us-west-2": {missing: true}}, nil)
	if r := checkModelLibraryRegionalCurrency(ctx, e); r.Status != CheckOK {
		t.Errorf("missing bucket should not double-report: %+v", r)
	}
	e = regionalEnvFor(primary, map[string]*fakeRegionalLib{"us-west-2": {owner: "999999999999"}}, nil)
	if r := checkModelLibraryRegionalCurrency(ctx, e); r.Status != CheckWarn || !strings.Contains(r.Message, "not owned") {
		t.Errorf("foreign bucket: %+v", r)
	}
}

func TestModelLibraryRegionalGrants(t *testing.T) {
	ctx := context.Background()
	pol := func(action string, links ...string) string {
		var st []string
		for _, n := range links {
			st = append(st, `{"Sid":"`+modelLibraryGrantSid("km", n)+`","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:role/x"},"Action":`+action+`,"Resource":"*"}`)
		}
		return `{"Version":"2012-10-17","Statement":[` + strings.Join(st, ",") + `]}`
	}
	read := `["s3:GetObject","s3:ListBucket"]`
	links := map[string]appcfg.LaunchAccountConfig{
		"west":  {Region: "us-west-2", GPULauncherModuleVersion: "v1.3.0"},
		"old":   {Region: "us-west-2", GPULauncherModuleVersion: "v1.2.0"},
		"other": {Region: "eu-west-1", GPULauncherModuleVersion: "v1.3.0"}, // no bucket in its region: not this check's concern
	}

	b := &fakeRegionalLib{policy: pol(read, "west", "old")}
	e := regionalEnvFor(nil, map[string]*fakeRegionalLib{"us-west-2": b}, links)
	r := checkModelLibraryRegionalGrants(ctx, e)
	if r.Status != CheckWarn || !strings.Contains(r.Remediation, "km account add old ... --force") ||
		strings.Contains(r.Message, "link west") || strings.Contains(r.Message, "other") {
		t.Errorf("v1.2.0 link: %+v", r)
	}
	if b.owners[0] != regionalTestOwner {
		t.Errorf("GetBucketPolicy ExpectedBucketOwner = %v", b.owners)
	}

	b.policy = pol(read, "old")
	r = checkModelLibraryRegionalGrants(ctx, e)
	if r.Status != CheckWarn || !strings.Contains(r.Remediation, "km account register west") {
		t.Errorf("missing grant: %+v", r)
	}

	links["old"] = appcfg.LaunchAccountConfig{Region: "us-west-2", GPULauncherModuleVersion: "v1.3.0"}
	b.policy = pol(read, "west", "old")
	if r = checkModelLibraryRegionalGrants(ctx, e); r.Status != CheckOK {
		t.Errorf("all granted: %+v", r)
	}

	b.policy = pol(`["s3:GetObject","s3:PutObject"]`, "west", "old")
	if r = checkModelLibraryRegionalGrants(ctx, e); r.Status != CheckWarn || !strings.Contains(r.Message, "beyond") {
		t.Errorf("widened: %+v", r)
	}

	b.noPolicy = true
	if r = checkModelLibraryRegionalGrants(ctx, e); r.Status != CheckWarn || !strings.Contains(r.Message, "no read grant") {
		t.Errorf("no policy at all: %+v", r)
	}

	e = regionalEnvFor(nil, map[string]*fakeRegionalLib{"us-west-2": {owner: "999999999999"}}, links)
	if r = checkModelLibraryRegionalGrants(ctx, e); r.Status != CheckWarn || !strings.Contains(r.Message, "not owned") {
		t.Errorf("foreign bucket: %+v", r)
	}
}
