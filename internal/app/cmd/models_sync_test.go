package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/modellib"
)

// ---- multi-region fake ----------------------------------------------------

// s3World is a set of buckets, each in one region. A worldClient is a client
// for one region and, like S3, refuses (301) a request for a bucket in another
// region, so a test fails if a regional store is built with the wrong client.
type s3World struct {
	buckets    map[string]*modelsFakeS3
	region     map[string]string            // bucket -> region
	meta       map[string]map[string]string // bucket/key -> user metadata
	failCopy   map[string]bool              // bucket -> CopyObject fails
	failDelete map[string]bool              // bucket -> DeleteObject fails
	clients    []string                     // region of every client handed out
	owner      map[string]string            // bucket -> owning account; HeadBucket enforces ExpectedBucketOwner against it
	headOwners []string                     // ExpectedBucketOwner of every HeadBucket
}

func newS3World() *s3World {
	return &s3World{buckets: map[string]*modelsFakeS3{}, region: map[string]string{}, meta: map[string]map[string]string{},
		failCopy: map[string]bool{}, failDelete: map[string]bool{}, owner: map[string]string{}}
}

func (w *s3World) add(bucket, region string, f *modelsFakeS3) *modelsFakeS3 {
	if f == nil {
		f = newModelsFakeS3()
	}
	w.buckets[bucket], w.region[bucket] = f, region
	return f
}

type worldClient struct {
	w      *s3World
	region string
}

func (c *worldClient) bucket(b *string) (*modelsFakeS3, error) {
	name := awssdk.ToString(b)
	f, ok := c.w.buckets[name]
	if !ok {
		return nil, &s3types.NoSuchBucket{}
	}
	if r := c.w.region[name]; r != c.region {
		return nil, fmt.Errorf("301 PermanentRedirect: bucket %s is in %s, client is in %s", name, r, c.region)
	}
	return f, nil
}

func (c *worldClient) HeadBucket(_ context.Context, in *s3.HeadBucketInput, _ ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	c.w.headOwners = append(c.w.headOwners, awssdk.ToString(in.ExpectedBucketOwner))
	if _, ok := c.w.buckets[awssdk.ToString(in.Bucket)]; !ok {
		return nil, &s3types.NotFound{}
	}
	if o, ok := c.w.owner[awssdk.ToString(in.Bucket)]; ok && o != awssdk.ToString(in.ExpectedBucketOwner) {
		// What S3 answers when ExpectedBucketOwner does not own the bucket.
		return nil, &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}
	}
	if _, err := c.bucket(in.Bucket); err != nil {
		return nil, err
	}
	return &s3.HeadBucketOutput{}, nil
}
func (c *worldClient) HeadObject(ctx context.Context, in *s3.HeadObjectInput, o ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f, err := c.bucket(in.Bucket)
	if err != nil {
		return nil, err
	}
	out, err := f.HeadObject(ctx, in, o...)
	if err == nil {
		out.Metadata = c.w.meta[awssdk.ToString(in.Bucket)+"/"+awssdk.ToString(in.Key)]
	}
	return out, err
}

// CopyObject resolves the source in its own bucket (as S3 does server-side)
// and records the replaced metadata on the destination.
func (c *worldClient) CopyObject(_ context.Context, in *s3.CopyObjectInput, _ ...func(*s3.Options)) (*s3.CopyObjectOutput, error) {
	dst, err := c.bucket(in.Bucket)
	if err != nil {
		return nil, err
	}
	b := awssdk.ToString(in.Bucket)
	if c.w.failCopy[b] {
		return nil, errors.New("AccessDenied: copy refused")
	}
	parts := strings.SplitN(awssdk.ToString(in.CopySource), "/", 2)
	srcKey, _ := url.PathUnescape(parts[1])
	src, ok := c.w.buckets[parts[0]]
	if !ok {
		return nil, &s3types.NoSuchBucket{}
	}
	o, ok := src.objs[srcKey]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	if in.CopySourceIfMatch != nil && *in.CopySourceIfMatch != o.etag {
		return nil, errors.New("PreconditionFailed")
	}
	k := awssdk.ToString(in.Key)
	dst.events = append(dst.events, "copy:"+k)
	cp := *o
	dst.objs[k] = &cp
	if in.MetadataDirective == s3types.MetadataDirectiveReplace {
		c.w.meta[b+"/"+k] = in.Metadata
	}
	return &s3.CopyObjectOutput{}, nil
}
func (c *worldClient) PutObject(ctx context.Context, in *s3.PutObjectInput, o ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f, err := c.bucket(in.Bucket)
	if err != nil {
		return nil, err
	}
	return f.PutObject(ctx, in, o...)
}
func (c *worldClient) GetObject(ctx context.Context, in *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f, err := c.bucket(in.Bucket)
	if err != nil {
		return nil, err
	}
	return f.GetObject(ctx, in, o...)
}
func (c *worldClient) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, o ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f, err := c.bucket(in.Bucket)
	if err != nil {
		return nil, err
	}
	return f.ListObjectsV2(ctx, in, o...)
}
func (c *worldClient) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, o ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f, err := c.bucket(in.Bucket)
	if err != nil {
		return nil, err
	}
	if c.w.failDelete[awssdk.ToString(in.Bucket)] {
		return nil, errors.New("AccessDenied: delete refused")
	}
	return f.DeleteObject(ctx, in, o...)
}
func (c *worldClient) CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	return nil, errors.New("multipart not expected in tests")
}
func (c *worldClient) UploadPartCopy(context.Context, *s3.UploadPartCopyInput, ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error) {
	return nil, errors.New("multipart not expected in tests")
}
func (c *worldClient) CompleteMultipartUpload(context.Context, *s3.CompleteMultipartUploadInput, ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	return nil, errors.New("multipart not expected in tests")
}
func (c *worldClient) AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	return &s3.AbortMultipartUploadOutput{}, nil
}

const (
	testPrimaryBucket = "km-models-111122223333-use1"
	testUse2Bucket    = "km-models-111122223333-use2"
	testUsw2Bucket    = "km-models-111122223333-usw2"
)

// newRegionalHarness is the models harness with model_library.replica_regions
// set and the S3 seam routed through an s3World: "" returns the harness's
// primary fake (us-east-1); a region returns a client for that region.
// Regional buckets are created for the regions in present only.
func newRegionalHarness(t *testing.T, regions []string, present ...string) (*modelsHarness, *s3World) {
	t.Helper()
	h := newModelsHarness(t, testRepo())
	h.cfg.ModelLibrary.ReplicaRegions = regions
	w := newS3World()
	w.add(testPrimaryBucket, "us-east-1", h.s3)
	for _, r := range present {
		w.add(h.cfg.GetModelLibraryRegionalBucket(r), r, nil)
	}
	NewModelLibraryS3Func = func(_ context.Context, _ *config.Config, region string) (modellib.S3API, error) {
		w.clients = append(w.clients, region)
		if region == "" {
			return h.s3, nil
		}
		return &worldClient{w: w, region: region}, nil
	}
	return h, w
}

// seedRevision stores one complete revision (one file + manifest) in f.
func seedRevision(f *modelsFakeS3, slug, commit string, current bool) {
	body := []byte("weights-" + commit)
	f.put(kmaws.ModelLibraryModelsPrefix+slug+"/"+commit+"/a.safetensors", body)
	m := modellib.Manifest{Repo: "org/model", Commit: commit, Files: []modellib.ManifestFile{{Path: "a.safetensors", Size: int64(len(body))}}}
	b, _ := json.Marshal(m)
	f.put(kmaws.ModelLibraryModelsPrefix+slug+"/"+commit+"/"+kmaws.ModelLibraryManifestFile, b)
	if current {
		f.put(kmaws.ModelLibraryModelsPrefix+slug+"/current", []byte(commit))
	}
}

func hasKey(f *modelsFakeS3, key string) bool { _, ok := f.objs[key]; return ok }

// ---- sync -----------------------------------------------------------------

func TestModelsSync_CopiesCurrentToEachRegion(t *testing.T) {
	h, w := newRegionalHarness(t, []string{"us-west-2", "us-east-2"}, "us-east-2", "us-west-2")
	seedRevision(h.s3, "org--model", "aaaa", true)
	seedRevision(h.s3, "org--model", "bbbb", false)

	out, err := h.run(t, "", "sync")
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	p := kmaws.ModelLibraryModelsPrefix + "org--model/"
	for _, b := range []string{testUse2Bucket, testUsw2Bucket} {
		f := w.buckets[b]
		if !hasKey(f, p+"aaaa/a.safetensors") || !hasKey(f, p+"aaaa/"+kmaws.ModelLibraryManifestFile) {
			t.Errorf("%s: current revision not copied", b)
		}
		if hasKey(f, p+"bbbb/a.safetensors") {
			t.Errorf("%s: non-current revision copied", b)
		}
		if c := f.objs[p+"current"]; c == nil || string(c.data) != "aaaa" {
			t.Errorf("%s: current not set", b)
		}
		if got := w.meta[b+"/"+p+"aaaa/a.safetensors"][modellib.SourceETagKey]; got == "" {
			t.Errorf("%s: copy carries no %s", b, modellib.SourceETagKey)
		}
	}
	for _, want := range []string{"us-east-2", "us-west-2", "a.safetensors", "copied 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// Regions are processed in sorted order.
	if strings.Index(out, "us-east-2") > strings.Index(out, "us-west-2") {
		t.Errorf("regions out of order:\n%s", out)
	}

	// A re-run copies nothing (resumable by source ETag).
	out, err = h.run(t, "", "sync", "--region", "us-east-2")
	if err != nil || !strings.Contains(out, "skipped 1") || strings.Contains(out, "us-west-2") {
		t.Errorf("re-run: %v\n%s", err, out)
	}
}

func TestModelsSync_MissingRegionalBucketNamesRegionAdd(t *testing.T) {
	h, w := newRegionalHarness(t, []string{"us-east-2", "us-west-2"}, "us-east-2")
	seedRevision(h.s3, "org--model", "aaaa", true)

	out, err := h.run(t, "", "sync")
	if err != nil {
		t.Fatalf("a missing regional bucket must not fail the sync: %v\n%s", err, out)
	}
	if !strings.Contains(out, "km models region add us-west-2") {
		t.Errorf("missing bucket not reported with its fix:\n%s", out)
	}
	if !hasKey(w.buckets[testUse2Bucket], kmaws.ModelLibraryModelsPrefix+"org--model/aaaa/a.safetensors") {
		t.Error("the present region was not synced")
	}
}

// Every regional HeadBucket names the application account as the expected
// owner, and a same-named bucket owned by another account is refused, named,
// and never written to.
func TestModelsSync_RegionalBucketOwnedElsewhereIsRefused(t *testing.T) {
	h, w := newRegionalHarness(t, []string{"us-east-2"}, "us-east-2")
	seedRevision(h.s3, "org--model", "aaaa", true)
	w.owner[testUse2Bucket] = "999988887777"

	out, err := h.run(t, "", "sync")
	if err == nil {
		t.Fatalf("sync used a bucket owned by another account:\n%s", out)
	}
	if !strings.Contains(err.Error(), testUse2Bucket) || !strings.Contains(err.Error(), "not owned by the application account 111122223333") {
		t.Errorf("error does not name the bucket and owner: %v", err)
	}
	if len(w.buckets[testUse2Bucket].objs) != 0 {
		t.Error("objects written to a bucket owned by another account")
	}
	for _, o := range w.headOwners {
		if o != "111122223333" {
			t.Errorf("HeadBucket ExpectedBucketOwner = %q, want 111122223333", o)
		}
	}
	if len(w.headOwners) == 0 {
		t.Error("no HeadBucket made")
	}
}

func TestModelsSync_PruneRemovesExtrasOnlyWithFlag(t *testing.T) {
	h, w := newRegionalHarness(t, []string{"us-east-2"}, "us-east-2")
	seedRevision(h.s3, "org--model", "aaaa", true)
	reg := w.buckets[testUse2Bucket]
	seedRevision(reg, "org--model", "cccc", false)
	seedRevision(reg, "gone--model", "dddd", true)
	p := kmaws.ModelLibraryModelsPrefix

	out, err := h.run(t, "", "sync")
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	if !hasKey(reg, p+"org--model/cccc/a.safetensors") || !hasKey(reg, p+"gone--model/dddd/a.safetensors") {
		t.Fatal("extras removed without --prune")
	}
	for _, want := range []string{"org--model@cccc", "gone--model@dddd", "--prune"} {
		if !strings.Contains(out, want) {
			t.Errorf("extras not listed (%q):\n%s", want, out)
		}
	}

	out, err = h.run(t, "", "sync", "--prune")
	if err != nil {
		t.Fatalf("sync --prune: %v\n%s", err, out)
	}
	if hasKey(reg, p+"org--model/cccc/a.safetensors") || hasKey(reg, p+"gone--model/dddd/a.safetensors") {
		t.Errorf("extras left after --prune:\n%s", out)
	}
	if !hasKey(reg, p+"org--model/aaaa/a.safetensors") {
		t.Error("--prune removed the synced revision")
	}
}

func TestModelsSync_DormantNoRegionsNoCalls(t *testing.T) {
	h, w := newRegionalHarness(t, nil)
	out, err := h.run(t, "", "sync")
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	if !strings.Contains(out, "no library regions configured") {
		t.Errorf("output:\n%s", out)
	}
	if len(w.clients) != 0 || len(h.s3.events) != 0 {
		t.Errorf("dormant sync made S3 calls: clients=%v events=%v", w.clients, h.s3.events)
	}
}

func TestModelsSync_UnknownRegionRefused(t *testing.T) {
	h, _ := newRegionalHarness(t, []string{"us-east-2"}, "us-east-2")
	if out, err := h.run(t, "", "sync", "--region", "eu-west-1"); err == nil || !strings.Contains(err.Error(), "us-east-2") {
		t.Errorf("want an error naming the configured regions, got %v\n%s", err, out)
	}
}

// ---- add / rm -------------------------------------------------------------

func TestModelsAdd_RegionalFailureWarnsExitZero(t *testing.T) {
	h, w := newRegionalHarness(t, []string{"us-east-2", "us-west-2"}, "us-east-2", "us-west-2")
	w.failCopy[testUse2Bucket] = true

	out, err := h.run(t, "", "add", "org/model", "--yes")
	if err != nil {
		t.Fatalf("a regional failure must not fail add: %v\n%s", err, out)
	}
	if !strings.Contains(out, "[warn] us-east-2:") || !strings.Contains(out, "run km models sync --region us-east-2") {
		t.Errorf("no regional warning:\n%s", out)
	}
	r := testRepo()
	if !hasKey(w.buckets[testUsw2Bucket], modelKey(r, "model-00001-of-00002.safetensors")) {
		t.Errorf("the healthy region was not synced:\n%s", out)
	}
	if c := w.buckets[testUsw2Bucket].objs[kmaws.ModelLibraryModelsPrefix+kmaws.ModelSlug(r.repo)+"/current"]; c == nil || string(c.data) != r.commit {
		t.Error("healthy region's current not set")
	}
}

func TestModelsRm_RegionalBeforePrimary(t *testing.T) {
	h, w := newRegionalHarness(t, []string{"us-east-2", "us-west-2"}, "us-east-2", "us-west-2")
	seedRevision(h.s3, "org--model", "aaaa", true)
	seedRevision(w.buckets[testUse2Bucket], "org--model", "aaaa", true)
	seedRevision(w.buckets[testUsw2Bucket], "org--model", "aaaa", true)
	w.failDelete[testUsw2Bucket] = true

	out, err := h.run(t, "", "rm", "org--model", "--yes")
	if err == nil || !strings.Contains(err.Error(), "us-west-2") {
		t.Fatalf("want an error naming us-west-2, got %v\n%s", err, out)
	}
	if !hasKey(h.s3, kmaws.ModelLibraryModelsPrefix+"org--model/aaaa/a.safetensors") || h.s3.firstIndex("delete:") >= 0 {
		t.Error("the primary was touched although a regional remove failed")
	}

	// With every region healthy, rm clears the regions and then the primary.
	w.failDelete[testUsw2Bucket] = false
	if out, err := h.run(t, "", "rm", "org--model", "--yes"); err != nil {
		t.Fatalf("rm: %v\n%s", err, out)
	}
	for _, f := range []*modelsFakeS3{h.s3, w.buckets[testUse2Bucket], w.buckets[testUsw2Bucket]} {
		if hasKey(f, kmaws.ModelLibraryModelsPrefix+"org--model/aaaa/a.safetensors") {
			t.Error("revision left behind")
		}
	}
}

// An added revision that does not become current is still copied to every
// region, and each region keeps serving what the primary serves.
func TestModelsAdd_ReplicatesAddedCommitNotCurrent(t *testing.T) {
	h, w := newRegionalHarness(t, []string{"us-east-2"}, "us-east-2")
	r := testRepo()
	old := "ffffffffffffffffffffffffffffffffffffffff"
	seedRevision(h.s3, "org--model", old, true)
	reg := w.buckets[testUse2Bucket]
	seedRevision(reg, "org--model", old, true)

	out, err := h.run(t, "", "add", "org/model", "--yes")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if !hasKey(reg, modelKey(r, "model-00001-of-00002.safetensors")) || !hasKey(reg, modelKey(r, kmaws.ModelLibraryManifestFile)) {
		t.Errorf("the added commit did not reach the region:\n%s", out)
	}
	cur := kmaws.ModelLibraryModelsPrefix + "org--model/current"
	if got := string(h.s3.objs[cur].data); got != old {
		t.Fatalf("primary current moved to %s", got)
	}
	if got := string(reg.objs[cur].data); got != old {
		t.Errorf("region current = %s, want unchanged %s", got, old)
	}
}

func TestModelsUse_MovesRegionalCurrent(t *testing.T) {
	h, w := newRegionalHarness(t, []string{"us-east-2"}, "us-east-2")
	seedRevision(h.s3, "org--model", "aaaa", true)
	seedRevision(h.s3, "org--model", "bbbb", false)
	reg := w.buckets[testUse2Bucket]
	seedRevision(reg, "org--model", "aaaa", true)

	out, err := h.run(t, "", "use", "org--model", "bbbb")
	if err != nil {
		t.Fatalf("use: %v\n%s", err, out)
	}
	p := kmaws.ModelLibraryModelsPrefix + "org--model/"
	if !hasKey(reg, p+"bbbb/a.safetensors") || !hasKey(reg, p+"bbbb/"+kmaws.ModelLibraryManifestFile) {
		t.Errorf("the region did not get bbbb:\n%s", out)
	}
	if got := string(reg.objs[p+"current"].data); got != "bbbb" {
		t.Errorf("region current = %s, want bbbb", got)
	}

	// A failing region warns; the primary's result is the exit status.
	w.failCopy[testUse2Bucket] = true
	seedRevision(h.s3, "org--model", "cccc", false)
	out, err = h.run(t, "", "use", "org--model", "cccc")
	if err != nil || !strings.Contains(out, "[warn] us-east-2:") || !strings.Contains(out, "run km models sync --region us-east-2") {
		t.Errorf("want a warning and exit 0, got %v\n%s", err, out)
	}
	if got := string(h.s3.objs[p+"current"].data); got != "cccc" {
		t.Errorf("primary current = %s", got)
	}
}
