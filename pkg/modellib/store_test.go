package modellib

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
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

	"github.com/whereiskurt/klanker-maker/pkg/hfhub"
)

type obj struct {
	etag  string
	data  []byte
	size  int64
	cksum string
}

type fakeS3 struct {
	objs      map[string]*obj
	copies    int
	failCopy  int // fail the Nth copy (1-based), 0 = never
	deletes   []string
	overwrite bool
	copied    []string // keys copied via plain CopyObject
	ranges    []string
	completes int
	aborts    int
	failPart  int // fail the Nth UploadPartCopy, 0 = never

	mu        sync.Mutex
	partDelay func(n int32) time.Duration // per-part latency (concurrency tests)
	ifMatch   []string                    // CopySourceIfMatch of every UploadPartCopy
	completed []int32                     // part numbers handed to Complete, in order
	inFlight  int
	maxFlight int
}

func (f *fakeS3) CreateMultipartUpload(_ context.Context, in *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String("u1")}, nil
}
func (f *fakeS3) UploadPartCopy(_ context.Context, in *s3.UploadPartCopyInput, _ ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error) {
	f.mu.Lock()
	f.ranges = append(f.ranges, aws.ToString(in.CopySourceRange))
	f.ifMatch = append(f.ifMatch, aws.ToString(in.CopySourceIfMatch))
	fail := f.failPart != 0 && len(f.ranges) == f.failPart
	f.inFlight++
	if f.inFlight > f.maxFlight {
		f.maxFlight = f.inFlight
	}
	delay := f.partDelay
	f.mu.Unlock()
	if delay != nil {
		time.Sleep(delay(aws.ToInt32(in.PartNumber)))
	}
	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()
	if fail {
		return nil, errors.New("part boom")
	}
	return &s3.UploadPartCopyOutput{CopyPartResult: &types.CopyPartResult{ETag: aws.String(fmt.Sprintf("p%d", aws.ToInt32(in.PartNumber)))}}, nil
}
func (f *fakeS3) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	f.completes++
	for _, p := range in.MultipartUpload.Parts {
		if aws.ToString(p.ETag) != fmt.Sprintf("p%d", aws.ToInt32(p.PartNumber)) {
			return nil, fmt.Errorf("part %d carries etag %s", aws.ToInt32(p.PartNumber), aws.ToString(p.ETag))
		}
		f.completed = append(f.completed, aws.ToInt32(p.PartNumber))
	}
	f.objs[aws.ToString(in.Key)] = &obj{}
	return &s3.CompleteMultipartUploadOutput{}, nil
}
func (f *fakeS3) AbortMultipartUpload(_ context.Context, _ *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	f.aborts++
	return &s3.AbortMultipartUploadOutput{}, nil
}

func newFake() *fakeS3 { return &fakeS3{objs: map[string]*obj{}} }

func (f *fakeS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	o, ok := f.objs[aws.ToString(in.Key)]
	if !ok {
		return nil, &types.NotFound{}
	}
	return &s3.HeadObjectOutput{ETag: aws.String(o.etag), ContentLength: aws.Int64(o.size), ChecksumSHA256: aws.String(o.cksum)}, nil
}
func (f *fakeS3) CopyObject(_ context.Context, in *s3.CopyObjectInput, _ ...func(*s3.Options)) (*s3.CopyObjectOutput, error) {
	f.copies++
	f.copied = append(f.copied, aws.ToString(in.Key))
	if f.failCopy != 0 && f.copies == f.failCopy {
		return nil, errors.New("boom")
	}
	src, _ := url.PathUnescape(strings.TrimPrefix(aws.ToString(in.CopySource), "b/"))
	o, ok := f.objs[src]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	if f.overwrite {
		o.etag = "changed"
	}
	if in.CopySourceIfMatch != nil && *in.CopySourceIfMatch != o.etag {
		return nil, errors.New("PreconditionFailed")
	}
	c := *o
	f.objs[aws.ToString(in.Key)] = &c
	return &s3.CopyObjectOutput{}, nil
}
func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	h := sha256.Sum256(b)
	f.objs[aws.ToString(in.Key)] = &obj{etag: "e" + aws.ToString(in.Key), data: b, size: int64(len(b)), cksum: base64.StdEncoding.EncodeToString(h[:])}
	return &s3.PutObjectOutput{}, nil
}
func (f *fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	o, ok := f.objs[aws.ToString(in.Key)]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(o.data))}, nil
}
func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var keys []string
	for k := range f.objs {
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
func (f *fakeS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.deletes = append(f.deletes, aws.ToString(in.Key))
	delete(f.objs, aws.ToString(in.Key))
	return &s3.DeleteObjectOutput{}, nil
}

const slug = "o--m"

func hexOf(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func stage(f *fakeS3, commit, path string, data []byte) {
	h := sha256.Sum256(data)
	f.objs["incoming/"+slug+"/"+commit+"/"+path] = &obj{etag: "e-" + path, data: data, size: int64(len(data)), cksum: base64.StdEncoding.EncodeToString(h[:])}
}

func snap(commit string, datas ...[]byte) hfhub.Snapshot {
	s := hfhub.Snapshot{Repo: "o/m", Commit: commit}
	for i, d := range datas {
		s.Files = append(s.Files, hfhub.File{Path: string(rune('a'+i)) + ".bin", Size: int64(len(d)), LFS: true, SHA256: hexOf(d)})
	}
	return s
}

func newStore(f *fakeS3) *Store { return &Store{S3: f, Bucket: "b"} }

func TestVerifyIncoming_MismatchNamesFile(t *testing.T) {
	f := newFake()
	s := snap("c1", []byte("one"), []byte("two"))
	stage(f, "c1", "a.bin", []byte("one"))
	stage(f, "c1", "b.bin", []byte("TWO"))
	_, err := newStore(f).VerifyIncoming(context.Background(), slug, s)
	if err == nil || !strings.Contains(err.Error(), "b.bin") {
		t.Fatalf("want mismatch naming b.bin, got %v", err)
	}
}

func TestVerifyIncoming_LargeFileChecksSizeAndDefersHash(t *testing.T) {
	f := newFake()
	big := int64(6) << 30
	s := hfhub.Snapshot{Repo: "o/m", Commit: "c1", Files: []hfhub.File{{Path: "big.bin", Size: big, LFS: true, SHA256: hexOf([]byte("x"))}}}
	f.objs["incoming/"+slug+"/c1/big.bin"] = &obj{size: big, cksum: "abcd-7"}
	st := newStore(f)
	if miss, err := st.VerifyIncoming(context.Background(), slug, s); err != nil || len(miss) != 0 {
		t.Fatalf("want pass, got %v %v", miss, err)
	}
	if m := BuildManifest(s, nil, time.Now()); m.Files[0].Verify != VerifyServe {
		t.Fatalf("verify=%s", m.Files[0].Verify)
	}
	f.objs["incoming/"+slug+"/c1/big.bin"].size = big - 1
	if _, err := st.VerifyIncoming(context.Background(), slug, s); err == nil {
		t.Fatal("want size mismatch")
	}
}

func TestVerifyIncoming_ReportsMissing(t *testing.T) {
	f := newFake()
	s := snap("c1", []byte("one"), []byte("two"))
	stage(f, "c1", "a.bin", []byte("one"))
	miss, err := newStore(f).VerifyIncoming(context.Background(), slug, s)
	if err != nil || len(miss) != 1 || miss[0] != "b.bin" {
		t.Fatalf("got %v %v", miss, err)
	}
}

func promoteSetup(f *fakeS3, commit string, datas ...[]byte) Manifest {
	s := snap(commit, datas...)
	for i, d := range datas {
		stage(f, commit, string(rune('a'+i))+".bin", d)
	}
	return BuildManifest(s, nil, time.Now())
}

func TestPromote_FirstAddSetsCurrent(t *testing.T) {
	f := newFake()
	m := promoteSetup(f, "c1", []byte("one"))
	st := newStore(f)
	wrote, err := st.Promote(context.Background(), slug, m, false)
	if err != nil || !wrote {
		t.Fatalf("%v %v", wrote, err)
	}
	if cur, _ := st.Current(context.Background(), slug); cur != "c1" {
		t.Fatalf("current=%q", cur)
	}
	if _, ok := f.objs["models/"+slug+"/c1/a.bin"]; !ok {
		t.Fatal("not copied")
	}
	if _, ok := f.objs["incoming/"+slug+"/c1/a.bin"]; ok {
		t.Fatal("incoming not deleted")
	}
	if got, err := st.Manifest(context.Background(), slug, "c1"); err != nil || got.Commit != "c1" {
		t.Fatalf("manifest %v %v", got, err)
	}
}

func TestPromote_ReAddKeepsCurrent(t *testing.T) {
	f := newFake()
	st := newStore(f)
	st.Promote(context.Background(), slug, promoteSetup(f, "c1", []byte("one")), false)
	wrote, err := st.Promote(context.Background(), slug, promoteSetup(f, "c2", []byte("two")), false)
	if err != nil || wrote {
		t.Fatalf("%v %v", wrote, err)
	}
	if cur, _ := st.Current(context.Background(), slug); cur != "c1" {
		t.Fatalf("current=%q", cur)
	}
}

func TestPromote_SetCurrentOverrides(t *testing.T) {
	f := newFake()
	st := newStore(f)
	st.Promote(context.Background(), slug, promoteSetup(f, "c1", []byte("one")), false)
	wrote, err := st.Promote(context.Background(), slug, promoteSetup(f, "c2", []byte("two")), true)
	if err != nil || !wrote {
		t.Fatalf("%v %v", wrote, err)
	}
	if cur, _ := st.Current(context.Background(), slug); cur != "c2" {
		t.Fatalf("current=%q", cur)
	}
}

func TestPromote_DeletesIncomingOnlyAfterCopy(t *testing.T) {
	f := newFake()
	m := promoteSetup(f, "c1", []byte("1"), []byte("2"), []byte("3"))
	f.failCopy = 3
	st := newStore(f)
	if _, err := st.Promote(context.Background(), slug, m, false); err == nil {
		t.Fatal("want error")
	}
	if len(f.deletes) != 0 {
		t.Fatalf("deleted %v", f.deletes)
	}
	if cur, _ := st.Current(context.Background(), slug); cur != "" {
		t.Fatalf("current=%q", cur)
	}
}

func TestSetCurrent_RefusesUnknownCommit(t *testing.T) {
	f := newFake()
	st := newStore(f)
	if err := st.SetCurrent(context.Background(), slug, "nope"); err == nil {
		t.Fatal("want error")
	}
	st.Promote(context.Background(), slug, promoteSetup(f, "c1", []byte("one")), false)
	st.Promote(context.Background(), slug, promoteSetup(f, "c2", []byte("two")), false)
	if err := st.SetCurrent(context.Background(), slug, "c2"); err != nil {
		t.Fatal(err)
	}
}

func TestListRemove(t *testing.T) {
	f := newFake()
	st := newStore(f)
	st.Promote(context.Background(), slug, promoteSetup(f, "c1", []byte("one")), false)
	es, err := st.List(context.Background())
	if err != nil || len(es) != 1 || es[0].Current != "c1" || len(es[0].Commits) != 1 {
		t.Fatalf("%v %v", es, err)
	}
	if err := st.Remove(context.Background(), slug, ""); err != nil {
		t.Fatal(err)
	}
	if es, _ := st.List(context.Background()); len(es) != 0 {
		t.Fatalf("%v", es)
	}
}

func TestBuildManifest_SmallFileSHA(t *testing.T) {
	s := hfhub.Snapshot{Repo: "o/m", Commit: "c", Files: []hfhub.File{{Path: "config.json", Size: 3}}}
	m := BuildManifest(s, map[string]string{"config.json": "abc"}, time.Now())
	if m.Files[0].SHA256 != "abc" || m.Files[0].Verify != VerifyLaptop {
		t.Fatalf("%+v", m.Files[0])
	}
}

func bigManifest() Manifest {
	return Manifest{Repo: "o/m", Commit: "c1", Files: []ManifestFile{{Path: "big.bin", Size: 6 << 30, Verify: VerifyServe}}}
}

func TestPromote_LargeFileUsesMultipartCopy(t *testing.T) {
	f := newFake()
	f.objs["incoming/"+slug+"/c1/big.bin"] = &obj{etag: "e-big", size: 6 << 30}
	if _, err := newStore(f).Promote(context.Background(), slug, bigManifest(), false); err != nil {
		t.Fatal(err)
	}
	if len(f.copied) != 0 || f.completes != 1 || f.aborts != 0 {
		t.Fatalf("copied=%v completes=%d aborts=%d", f.copied, f.completes, f.aborts)
	}
	if len(f.ranges) != 12 {
		t.Fatalf("parts=%d", len(f.ranges))
	}
	sort.Slice(f.ranges, func(i, j int) bool {
		var a, b int64
		fmt.Sscanf(f.ranges[i], "bytes=%d-", &a)
		fmt.Sscanf(f.ranges[j], "bytes=%d-", &b)
		return a < b
	})
	var next int64
	for _, r := range f.ranges {
		var a, b int64
		if _, err := fmt.Sscanf(r, "bytes=%d-%d", &a, &b); err != nil || a != next || b-a+1 != CopyPartSize {
			t.Fatalf("range %s next=%d", r, next)
		}
		next = b + 1
	}
	if next != 6<<30 {
		t.Fatalf("covered %d", next)
	}
}

func TestPromote_MultipartCopyFailureAborts(t *testing.T) {
	f := newFake()
	f.objs["incoming/"+slug+"/c1/big.bin"] = &obj{etag: "e-big", size: 6 << 30}
	f.failPart = 3
	st := newStore(f)
	_, err := st.Promote(context.Background(), slug, bigManifest(), false)
	if err == nil || !strings.Contains(err.Error(), "big.bin") {
		t.Fatalf("err=%v", err)
	}
	if f.aborts != 1 || f.completes != 0 || len(f.deletes) != 0 {
		t.Fatalf("aborts=%d completes=%d deletes=%v", f.aborts, f.completes, f.deletes)
	}
	if _, ok := f.objs["models/"+slug+"/c1/km-manifest.json"]; ok {
		t.Fatal("manifest written after a failed part")
	}
	if cur, _ := st.Current(context.Background(), slug); cur != "" {
		t.Fatalf("current=%q", cur)
	}
}

func TestPromote_OverwriteBetweenVerifyAndCopyFails(t *testing.T) {
	f := newFake()
	m := promoteSetup(f, "c1", []byte("one"))
	f.overwrite = true
	st := newStore(f)
	_, err := st.Promote(context.Background(), slug, m, false)
	if err == nil || !strings.Contains(err.Error(), "a.bin") {
		t.Fatalf("err=%v", err)
	}
	if len(f.deletes) != 0 {
		t.Fatalf("deletes=%v", f.deletes)
	}
	if _, ok := f.objs["models/"+slug+"/c1/km-manifest.json"]; ok {
		t.Fatal("manifest written")
	}
	if cur, _ := st.Current(context.Background(), slug); cur != "" {
		t.Fatalf("current=%q", cur)
	}
}

func TestPromote_RefusesUnverifiedAndMissing(t *testing.T) {
	f := newFake()
	m := promoteSetup(f, "c1", []byte("one"))
	stage(f, "c1", "a.bin", []byte("TAMPERED"))
	st := newStore(f)
	if _, err := st.Promote(context.Background(), slug, m, false); err == nil {
		t.Fatal("want mismatch")
	}
	delete(f.objs, "incoming/"+slug+"/c1/a.bin")
	if _, err := st.Promote(context.Background(), slug, m, false); err == nil {
		t.Fatal("want missing")
	}
}

func TestVerifyIncoming_CompositeChecksumUnder5GiBFails(t *testing.T) {
	f := newFake()
	s := snap("c1", []byte("one"))
	stage(f, "c1", "a.bin", []byte("one"))
	f.objs["incoming/"+slug+"/c1/a.bin"].cksum = "xxxx-3"
	if _, err := newStore(f).VerifyIncoming(context.Background(), slug, s); err == nil {
		t.Fatal("want failure")
	}
}

func TestPutSmallFile_WritesFinalKeyAndPromoteSkipsIt(t *testing.T) {
	f := newFake()
	st := newStore(f)
	if err := st.PutSmallFile(context.Background(), slug, "c1", "config.json", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.objs["models/"+slug+"/c1/config.json"]; !ok {
		t.Fatal("not at final key")
	}
	m := Manifest{Repo: "o/m", Commit: "c1", Files: []ManifestFile{{Path: "config.json", Size: 2, SHA256: hexOf([]byte("{}")), Verify: VerifyLaptop}}}
	if _, err := st.Promote(context.Background(), slug, m, false); err != nil {
		t.Fatal(err)
	}
	if f.copies != 0 {
		t.Fatal("small file copied")
	}
}

// A staged object with a wrong checksum is deleted and reported missing by
// RepairIncoming (so the add flow re-mirrors it), while VerifyIncoming and
// Promote stay fatal on it.
func TestRepairIncoming_DeletesMismatchAndReportsMissing(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	s := snap("c1", []byte("one"), []byte("two"))
	stage(f, "c1", "a.bin", []byte("one"))
	stage(f, "c1", "b.bin", []byte("TWO")) // wrong bytes
	st := newStore(f)

	if _, err := st.VerifyIncoming(ctx, slug, s); err == nil {
		t.Fatal("VerifyIncoming must stay fatal on a mismatch")
	}
	missing, removed, err := st.RepairIncoming(ctx, slug, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing[0] != "b.bin" {
		t.Fatalf("missing=%v", missing)
	}
	if len(removed) != 1 || !strings.Contains(removed[0], "b.bin: checksum mismatch") {
		t.Fatalf("removed=%v", removed)
	}
	if _, ok := f.objs["incoming/"+slug+"/c1/b.bin"]; ok {
		t.Fatal("bad staged object not deleted")
	}
	if _, ok := f.objs["incoming/"+slug+"/c1/a.bin"]; !ok {
		t.Fatal("good staged object deleted")
	}
}

func TestRepairIncoming_LargeSizeMismatchDeleted(t *testing.T) {
	f := newFake()
	big := int64(6) << 30
	s := hfhub.Snapshot{Repo: "o/m", Commit: "c1", Files: []hfhub.File{{Path: "big.bin", Size: big, LFS: true, SHA256: hexOf([]byte("x"))}}}
	f.objs["incoming/"+slug+"/c1/big.bin"] = &obj{etag: "e", size: big - 1}
	missing, removed, err := newStore(f).RepairIncoming(context.Background(), slug, s)
	if err != nil || len(missing) != 1 || len(removed) != 1 || !strings.Contains(removed[0], "size mismatch") {
		t.Fatalf("missing=%v removed=%v err=%v", missing, removed, err)
	}
}

func TestPromote_MismatchStaysFatal(t *testing.T) {
	f := newFake()
	m := promoteSetup(f, "c1", []byte("one"))
	f.objs["incoming/"+slug+"/c1/a.bin"].cksum = "AAAA"
	if _, err := newStore(f).Promote(context.Background(), slug, m, false); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err=%v", err)
	}
	if f.copies != 0 || len(f.deletes) != 0 {
		t.Fatalf("copies=%d deletes=%v", f.copies, f.deletes)
	}
}

// An empty ETag must never become an unconditional copy.
func TestPromote_EmptyETagRefuses(t *testing.T) {
	for _, big := range []bool{false, true} {
		f := newFake()
		var m Manifest
		if big {
			f.objs["incoming/"+slug+"/c1/big.bin"] = &obj{size: 6 << 30}
			m = bigManifest()
		} else {
			m = promoteSetup(f, "c1", []byte("one"))
			f.objs["incoming/"+slug+"/c1/a.bin"].etag = ""
		}
		_, err := newStore(f).Promote(context.Background(), slug, m, false)
		if err == nil || !strings.Contains(err.Error(), "no ETag") {
			t.Fatalf("big=%v err=%v", big, err)
		}
		if f.copies != 0 || len(f.ranges) != 0 || f.completes != 0 {
			t.Fatalf("big=%v copied anyway: copies=%d parts=%d", big, f.copies, len(f.ranges))
		}
	}
}

func TestRevisions_ListsManifestCommits(t *testing.T) {
	f := newFake()
	f.objs["models/"+slug+"/c2/km-manifest.json"] = &obj{}
	f.objs["models/"+slug+"/c1/km-manifest.json"] = &obj{}
	f.objs["models/"+slug+"/c3/a.bin"] = &obj{} // no manifest: failed promote
	f.objs["models/"+slug+"/current"] = &obj{}
	f.objs["models/"+slug+"x/c9/km-manifest.json"] = &obj{} // sibling slug
	got, err := newStore(f).Revisions(context.Background(), slug)
	if err != nil || strings.Join(got, ",") != "c1,c2" {
		t.Fatalf("got %v err %v", got, err)
	}
}

// Parts run concurrently (bounded), finish out of order, and Complete still
// receives them sorted by part number, each bound to the verified ETag.
func TestPromote_MultipartPartsConcurrentCompleteSorted(t *testing.T) {
	f := newFake()
	f.objs["incoming/"+slug+"/c1/big.bin"] = &obj{etag: "e-big", size: 6 << 30}
	// later parts finish first
	f.partDelay = func(n int32) time.Duration { return time.Duration(13-n) * 3 * time.Millisecond }
	if _, err := newStore(f).Promote(context.Background(), slug, bigManifest(), false); err != nil {
		t.Fatal(err)
	}
	if f.maxFlight < 2 || f.maxFlight > CopyPartConcurrency {
		t.Fatalf("max in flight = %d, want 2..%d", f.maxFlight, CopyPartConcurrency)
	}
	if len(f.completed) != 12 {
		t.Fatalf("completed=%v", f.completed)
	}
	for i, n := range f.completed {
		if n != int32(i+1) {
			t.Fatalf("Complete got parts out of order: %v", f.completed)
		}
	}
	for _, e := range f.ifMatch {
		if e != "e-big" {
			t.Fatalf("part copied without the verified ETag: %v", f.ifMatch)
		}
	}
}

func TestPromote_ConcurrentPartFailureLeavesNoSideEffects(t *testing.T) {
	f := newFake()
	m := promoteSetup(f, "c1", []byte("one"))
	f.objs["incoming/"+slug+"/c1/big.bin"] = &obj{etag: "e-big", size: 6 << 30}
	m.Files = append(m.Files, ManifestFile{Path: "big.bin", Size: 6 << 30, Verify: VerifyServe})
	f.failPart = 5
	f.partDelay = func(int32) time.Duration { return time.Millisecond }
	st := newStore(f)
	if _, err := st.Promote(context.Background(), slug, m, true); err == nil || !strings.Contains(err.Error(), "big.bin") {
		t.Fatalf("err=%v", err)
	}
	if f.aborts != 1 || f.completes != 0 || len(f.deletes) != 0 {
		t.Fatalf("aborts=%d completes=%d deletes=%v", f.aborts, f.completes, f.deletes)
	}
	if _, ok := f.objs["models/"+slug+"/c1/km-manifest.json"]; ok {
		t.Fatal("manifest written")
	}
	if cur, _ := st.Current(context.Background(), slug); cur != "" {
		t.Fatalf("current=%q", cur)
	}
}

func TestPromote_ReportsEachPromotedFile(t *testing.T) {
	f := newFake()
	m := promoteSetup(f, "c1", []byte("one"), []byte("two"))
	st := newStore(f)
	var got []string
	st.OnPromoted = func(n, total int, path string, size int64) {
		got = append(got, fmt.Sprintf("%d/%d %s %d", n, total, path, size))
	}
	if _, err := st.Promote(context.Background(), slug, m, false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "1/2 a.bin 3,2/2 b.bin 3" {
		t.Fatalf("progress=%v", got)
	}
}
