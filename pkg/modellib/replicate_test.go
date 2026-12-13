package modellib

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// repObj is one stored object in the two-bucket fake.
type repObj struct {
	etag string
	data []byte
	size int64
	meta map[string]string
}

// repWorld is a set of buckets plus an ordered log of every write, shared by
// the clients of both stores.
type repWorld struct {
	mu      sync.Mutex
	buckets map[string]map[string]*repObj
	writes  []string // "bucket/key", in completion order
	// recorded request details
	directives []types.MetadataDirective
	copyMeta   []map[string]string
	mpMeta     []map[string]string
	failCopyAt int // fail the Nth CopyObject (1-based); 0 = never
	copyCalls  int
}

func newRepWorld() *repWorld { return &repWorld{buckets: map[string]map[string]*repObj{}} }

func (w *repWorld) put(bucket, key string, data []byte, etag string) {
	if w.buckets[bucket] == nil {
		w.buckets[bucket] = map[string]*repObj{}
	}
	w.buckets[bucket][key] = &repObj{etag: etag, data: data, size: int64(len(data))}
}

// repS3 is the S3API view of the world.
type repS3 struct{ w *repWorld }

func (f repS3) get(b, k string) *repObj { return f.w.buckets[b][k] }

func (f repS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	o := f.get(aws.ToString(in.Bucket), aws.ToString(in.Key))
	if o == nil {
		return nil, &types.NotFound{}
	}
	return &s3.HeadObjectOutput{ETag: aws.String(o.etag), ContentLength: aws.Int64(o.size), Metadata: o.meta}, nil
}

func (f repS3) CopyObject(_ context.Context, in *s3.CopyObjectInput, _ ...func(*s3.Options)) (*s3.CopyObjectOutput, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	f.w.copyCalls++
	if f.w.failCopyAt != 0 && f.w.copyCalls == f.w.failCopyAt {
		return nil, errors.New("boom")
	}
	sb, sk, _ := strings.Cut(aws.ToString(in.CopySource), "/")
	sk, _ = url.PathUnescape(sk)
	so := f.get(sb, sk)
	if so == nil {
		return nil, &types.NoSuchKey{}
	}
	if m := aws.ToString(in.CopySourceIfMatch); m != "" && m != so.etag {
		return nil, errors.New("PreconditionFailed")
	}
	f.w.directives = append(f.w.directives, in.MetadataDirective)
	f.w.copyMeta = append(f.w.copyMeta, in.Metadata)
	b, k := aws.ToString(in.Bucket), aws.ToString(in.Key)
	f.w.put(b, k, so.data, "copy-"+so.etag)
	f.w.buckets[b][k].meta = in.Metadata
	f.w.writes = append(f.w.writes, b+"/"+k)
	return &s3.CopyObjectOutput{}, nil
}

func (f repS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	body, _ := io.ReadAll(in.Body)
	b, k := aws.ToString(in.Bucket), aws.ToString(in.Key)
	f.w.put(b, k, body, "put-"+k)
	f.w.writes = append(f.w.writes, b+"/"+k)
	return &s3.PutObjectOutput{}, nil
}

func (f repS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	o := f.get(aws.ToString(in.Bucket), aws.ToString(in.Key))
	if o == nil {
		return nil, &types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(o.data))}, nil
}

func (f repS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	var keys []string
	for k := range f.w.buckets[aws.ToString(in.Bucket)] {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := &s3.ListObjectsV2Output{}
	for _, k := range keys {
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
	}
	return out, nil
}

func (f repS3) DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	return &s3.DeleteObjectOutput{}, nil
}

func (f repS3) CreateMultipartUpload(_ context.Context, in *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	f.w.mpMeta = append(f.w.mpMeta, in.Metadata)
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String("u1")}, nil
}

func (f repS3) UploadPartCopy(context.Context, *s3.UploadPartCopyInput, ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error) {
	time.Sleep(time.Millisecond)
	return &s3.UploadPartCopyOutput{CopyPartResult: &types.CopyPartResult{ETag: aws.String("p")}}, nil
}

func (f repS3) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	b, k := aws.ToString(in.Bucket), aws.ToString(in.Key)
	f.w.put(b, k, nil, "mp")
	f.w.buckets[b][k].size = 3 * CopyPartSize
	f.w.buckets[b][k].meta = f.w.mpMeta[len(f.w.mpMeta)-1]
	f.w.writes = append(f.w.writes, b+"/"+k)
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (f repS3) AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	return &s3.AbortMultipartUploadOutput{}, nil
}

const repCommit = "c1"

// repSetup stores a revision with the given files in bucket "src" and returns
// stores for "src" and "dst".
func repSetup(t *testing.T, files map[string][]byte) (*repWorld, *Store, *Store) {
	t.Helper()
	w := newRepWorld()
	src := &Store{S3: repS3{w}, Bucket: "src"}
	dst := &Store{S3: repS3{w}, Bucket: "dst"}
	var m Manifest
	m.Commit = repCommit
	var paths []string
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		w.put("src", src.ModelKey("m", repCommit, p), files[p], "e-"+p)
		m.Files = append(m.Files, ManifestFile{Path: p, Size: int64(len(files[p])), Verify: VerifyS3})
	}
	mb, _ := json.Marshal(m)
	w.put("src", src.manifestKey("m", repCommit), mb, "em")
	w.writes = nil
	return w, src, dst
}

func TestReplicate_CopiesFilesThenManifestThenCurrent(t *testing.T) {
	w, src, dst := repSetup(t, map[string][]byte{"a.bin": []byte("aa"), "b.bin": []byte("bbb")})
	var seen []string
	res, err := Replicate(context.Background(), src, dst, "m", repCommit, true, func(n, total int, p string, sk bool) {
		seen = append(seen, p)
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied != 2 || res.Skipped != 0 || res.Bytes != 5 {
		t.Fatalf("result = %+v", res)
	}
	want := []string{
		"dst/" + dst.ModelKey("m", repCommit, "a.bin"),
		"dst/" + dst.ModelKey("m", repCommit, "b.bin"),
		"dst/" + dst.manifestKey("m", repCommit),
		"dst/" + dst.currentKey("m"),
	}
	if strings.Join(w.writes, "\n") != strings.Join(want, "\n") {
		t.Fatalf("write order:\n%v\nwant\n%v", w.writes, want)
	}
	for _, d := range w.directives {
		if d != types.MetadataDirectiveReplace {
			t.Fatalf("directive = %q, want REPLACE", d)
		}
	}
	if w.copyMeta[0][SourceETagKey] != "e-a.bin" {
		t.Fatalf("metadata = %v", w.copyMeta[0])
	}
	if len(seen) != 2 {
		t.Fatalf("onFile saw %v", seen)
	}
	if cur, _ := dst.Current(context.Background(), "m"); cur != repCommit {
		t.Fatalf("current = %q", cur)
	}
}

func TestReplicate_NoCurrentWhenNotRequested(t *testing.T) {
	w, src, dst := repSetup(t, map[string][]byte{"a.bin": []byte("aa")})
	if _, err := Replicate(context.Background(), src, dst, "m", repCommit, false, nil); err != nil {
		t.Fatal(err)
	}
	if w.buckets["dst"][dst.currentKey("m")] != nil {
		t.Fatal("current written though setCurrent=false")
	}
}

func TestReplicate_SkipsSameSizeSameSourceETag(t *testing.T) {
	w, src, dst := repSetup(t, map[string][]byte{"a.bin": []byte("aa")})
	ctx := context.Background()
	if _, err := Replicate(ctx, src, dst, "m", repCommit, true, nil); err != nil {
		t.Fatal(err)
	}
	w.copyCalls = 0
	var skipped bool
	res, err := Replicate(ctx, src, dst, "m", repCommit, true, func(_, _ int, _ string, sk bool) { skipped = sk })
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied != 0 || res.Skipped != 1 || w.copyCalls != 0 || !skipped {
		t.Fatalf("res=%+v copyCalls=%d skipped=%v", res, w.copyCalls, skipped)
	}
}

func TestReplicate_RecopiesWhenSourceETagChanged(t *testing.T) {
	w, src, dst := repSetup(t, map[string][]byte{"a.bin": []byte("aa")})
	ctx := context.Background()
	if _, err := Replicate(ctx, src, dst, "m", repCommit, true, nil); err != nil {
		t.Fatal(err)
	}
	// Same size, different bytes: only the source ETag tells.
	w.buckets["src"][src.ModelKey("m", repCommit, "a.bin")].etag = "e-new"
	res, err := Replicate(ctx, src, dst, "m", repCommit, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied != 1 || res.Skipped != 0 {
		t.Fatalf("res = %+v", res)
	}
	if got := w.buckets["dst"][dst.ModelKey("m", repCommit, "a.bin")].meta[SourceETagKey]; got != "e-new" {
		t.Fatalf("km-source-etag = %q", got)
	}
}

func TestReplicate_FailureMidwayWritesNoPointer(t *testing.T) {
	w, src, dst := repSetup(t, map[string][]byte{"a.bin": []byte("aa"), "b.bin": []byte("bbb"), "c.bin": []byte("c")})
	ctx := context.Background()
	w.failCopyAt = 2
	if _, err := Replicate(ctx, src, dst, "m", repCommit, true, nil); err == nil {
		t.Fatal("expected error")
	}
	if w.buckets["dst"][dst.manifestKey("m", repCommit)] != nil || w.buckets["dst"][dst.currentKey("m")] != nil {
		t.Fatal("manifest or current written after a failed copy")
	}
	w.failCopyAt = 0
	w.copyCalls = 0
	res, err := Replicate(ctx, src, dst, "m", repCommit, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied != 2 || res.Skipped != 1 || w.copyCalls != 2 {
		t.Fatalf("rerun res=%+v copyCalls=%d", res, w.copyCalls)
	}
	if cur, _ := dst.Current(ctx, "m"); cur != repCommit {
		t.Fatalf("current = %q", cur)
	}
}

func TestReplicate_LargeFileUsesMultipartWithMetadata(t *testing.T) {
	w, src, dst := repSetup(t, map[string][]byte{"small.bin": []byte("s")})
	// Replace the manifest with one that declares a >CopyPartSize file.
	big := src.ModelKey("m", repCommit, "big.bin")
	w.put("src", big, nil, "e-big")
	w.buckets["src"][big].size = 3 * CopyPartSize
	m := Manifest{Commit: repCommit, Files: []ManifestFile{{Path: "big.bin", Size: 3 * CopyPartSize, Verify: VerifyServe}}}
	mb, _ := json.Marshal(m)
	w.put("src", src.manifestKey("m", repCommit), mb, "em")
	res, err := Replicate(context.Background(), src, dst, "m", repCommit, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied != 1 || res.Bytes != 3*CopyPartSize {
		t.Fatalf("res = %+v", res)
	}
	if len(w.mpMeta) != 1 || w.mpMeta[0][SourceETagKey] != "e-big" {
		t.Fatalf("multipart metadata = %v", w.mpMeta)
	}
	if len(w.copyMeta) != 0 {
		t.Fatal("large file went through CopyObject")
	}
}

func TestReplicate_MissingSourceManifestErrors(t *testing.T) {
	_, src, dst := repSetup(t, map[string][]byte{"a.bin": []byte("a")})
	if _, err := Replicate(context.Background(), src, dst, "m", "nope", true, nil); err == nil {
		t.Fatal("expected error")
	}
}

func TestExtras_ReportsRegionalOnly(t *testing.T) {
	w := newRepWorld()
	p := &Store{S3: repS3{w}, Bucket: "src"}
	r := &Store{S3: repS3{w}, Bucket: "dst"}
	mk := func(s *Store, slug, commit string) {
		w.put(s.Bucket, s.manifestKey(slug, commit), []byte("{}"), "e")
	}
	mk(p, "shared", "c1")
	mk(r, "shared", "c1")
	mk(r, "shared", "c2") // extra revision of a shared model
	mk(r, "only-here", "c9")
	w.put("dst", r.currentKey("only-here"), []byte("c9"), "e")
	mk(p, "primary-only", "c1")
	got, err := Extras(context.Background(), p, r)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Slug != "only-here" || got[0].Current != "c9" ||
		got[1].Slug != "shared" || len(got[1].Commits) != 1 || got[1].Commits[0] != "c2" {
		t.Fatalf("extras = %+v", got)
	}
}
