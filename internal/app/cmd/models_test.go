package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/hfhub"
	"github.com/whereiskurt/klanker-maker/pkg/modellib"
)

// ---- fakes ----------------------------------------------------------------

type mlObj struct {
	data  []byte
	etag  string
	cksum string
}

// modelsFakeS3 is an in-memory bucket that records every mutating/verify call
// in order, so tests can assert sequencing.
type modelsFakeS3 struct {
	objs   map[string]*mlObj
	events []string
	n      int
}

func newModelsFakeS3() *modelsFakeS3 { return &modelsFakeS3{objs: map[string]*mlObj{}} }

func (f *modelsFakeS3) put(key string, b []byte) {
	f.n++
	h := sha256.Sum256(b)
	f.objs[key] = &mlObj{data: b, etag: fmt.Sprintf("e%d", f.n), cksum: base64.StdEncoding.EncodeToString(h[:])}
}

func (f *modelsFakeS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	k := awssdk.ToString(in.Key)
	f.events = append(f.events, "head:"+k)
	o, ok := f.objs[k]
	if !ok {
		return nil, &s3types.NotFound{}
	}
	return &s3.HeadObjectOutput{ETag: awssdk.String(o.etag), ContentLength: awssdk.Int64(int64(len(o.data))), ChecksumSHA256: awssdk.String(o.cksum)}, nil
}
func (f *modelsFakeS3) CopyObject(_ context.Context, in *s3.CopyObjectInput, _ ...func(*s3.Options)) (*s3.CopyObjectOutput, error) {
	k := awssdk.ToString(in.Key)
	f.events = append(f.events, "copy:"+k)
	src, _ := url.PathUnescape(strings.SplitN(awssdk.ToString(in.CopySource), "/", 2)[1])
	o, ok := f.objs[src]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	if in.CopySourceIfMatch != nil && *in.CopySourceIfMatch != o.etag {
		return nil, errors.New("PreconditionFailed")
	}
	c := *o
	f.objs[k] = &c
	return &s3.CopyObjectOutput{}, nil
}
func (f *modelsFakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	k := awssdk.ToString(in.Key)
	f.events = append(f.events, "put:"+k)
	b, _ := io.ReadAll(in.Body)
	f.put(k, b)
	return &s3.PutObjectOutput{}, nil
}
func (f *modelsFakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	o, ok := f.objs[awssdk.ToString(in.Key)]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(o.data))}, nil
}
func (f *modelsFakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var keys []string
	for k := range f.objs {
		if strings.HasPrefix(k, awssdk.ToString(in.Prefix)) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := &s3.ListObjectsV2Output{}
	for _, k := range keys {
		out.Contents = append(out.Contents, s3types.Object{Key: awssdk.String(k)})
	}
	return out, nil
}
func (f *modelsFakeS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	k := awssdk.ToString(in.Key)
	f.events = append(f.events, "delete:"+k)
	delete(f.objs, k)
	return &s3.DeleteObjectOutput{}, nil
}
func (f *modelsFakeS3) CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	return nil, errors.New("multipart not expected in tests")
}
func (f *modelsFakeS3) UploadPartCopy(context.Context, *s3.UploadPartCopyInput, ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error) {
	return nil, errors.New("multipart not expected in tests")
}
func (f *modelsFakeS3) CompleteMultipartUpload(context.Context, *s3.CompleteMultipartUploadInput, ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	return nil, errors.New("multipart not expected in tests")
}
func (f *modelsFakeS3) AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	return &s3.AbortMultipartUploadOutput{}, nil
}

func (f *modelsFakeS3) firstIndex(prefix string) int {
	for i, e := range f.events {
		if strings.HasPrefix(e, prefix) {
			return i
		}
	}
	return -1
}

// fakeHFRepo is one Hugging Face repo: file contents keyed by path; LFS paths
// are the *.safetensors ones.
type fakeHFRepo struct {
	repo, commit string
	gated        bool
	files        map[string][]byte
}

func (r fakeHFRepo) snapshot() hfhub.Snapshot {
	s := hfhub.Snapshot{Repo: r.repo, Commit: r.commit, Gated: r.gated}
	var paths []string
	for p := range r.files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		b := r.files[p]
		f := hfhub.File{Path: p, Size: int64(len(b))}
		if strings.HasSuffix(p, ".safetensors") {
			h := sha256.Sum256(b)
			f.LFS, f.SHA256 = true, hex.EncodeToString(h[:])
		} else {
			f.GitSHA1 = hfhub.GitBlobSHA1(b)
		}
		s.Files = append(s.Files, f)
	}
	return s
}

type fakeHF struct {
	r       fakeHFRepo
	token   string
	fetched []string
	tamper  string // path whose fetched bytes differ from HF's blob id
}

func (h *fakeHF) Resolve(_ context.Context, repo, _ string) (hfhub.Snapshot, error) {
	if repo != h.r.repo {
		return hfhub.Snapshot{}, fmt.Errorf("unknown repo %s", repo)
	}
	return h.r.snapshot(), nil
}
func (h *fakeHF) FetchFile(_ context.Context, _, commit, p string) ([]byte, error) {
	if h.r.gated && h.token == "" {
		return nil, errors.New("gated: no token")
	}
	h.fetched = append(h.fetched, p)
	if p == h.tamper {
		return []byte("tampered"), nil
	}
	return h.r.files[p], nil
}

// boxFakeSSM plays the mirror box: on the launch command it decodes the run
// script and stages each `mirror_one` file into incoming/ in the fake bucket.
type boxFakeSSM struct {
	s3       *modelsFakeS3
	repo     fakeHFRepo
	cmds     []string
	mirrored []string
	pending  []string
	// cancelOnPoll, when set, is called on the first progress poll (the
	// operator's Ctrl-C mid-mirror); the job never reports an rc.
	cancelOnPoll context.CancelFunc
}

var launchB64RE = regexp.MustCompile(`echo ([A-Za-z0-9+/=]+) \| base64 -d`)
var mirrorOneRE = regexp.MustCompile(`(?m)^mirror_one \d+ '([^']+)'`)
var mirrorSlugRE = regexp.MustCompile(`(?m)^SLUG='([^']+)'`)

func (b *boxFakeSSM) SendCommand(_ context.Context, in *ssm.SendCommandInput, _ ...func(*ssm.Options)) (*ssm.SendCommandOutput, error) {
	c := in.Parameters["commands"][0]
	b.cmds = append(b.cmds, c)
	b.s3.events = append(b.s3.events, "ssm")
	out := ""
	switch {
	case launchB64RE.MatchString(c):
		raw, _ := base64.StdEncoding.DecodeString(launchB64RE.FindStringSubmatch(c)[1])
		slug := mirrorSlugRE.FindStringSubmatch(string(raw))[1]
		for _, m := range mirrorOneRE.FindAllStringSubmatch(string(raw), -1) {
			b.mirrored = append(b.mirrored, m[1])
			b.s3.put(kmaws.ModelLibraryIncomingPrefix+slug+"/"+b.repo.commit+"/"+m[1], b.repo.files[m[1]])
		}
		out = "DIR:/tmp/km-mirror.AbCd1234\n"
	case strings.Contains(c, "PROG:") && b.cancelOnPoll != nil:
		b.cancelOnPoll()
		out = "PROG:1/2 model-00001-of-00002.safetensors\n"
	case strings.Contains(c, "PROG:"):
		out = "PROG:done\nRC:0\n"
	}
	b.pending = append(b.pending, out)
	return &ssm.SendCommandOutput{Command: &ssmtypes.Command{CommandId: awssdk.String("c")}}, nil
}
func (b *boxFakeSSM) GetCommandInvocation(context.Context, *ssm.GetCommandInvocationInput, ...func(*ssm.Options)) (*ssm.GetCommandInvocationOutput, error) {
	o := b.pending[0]
	b.pending = b.pending[1:]
	return &ssm.GetCommandInvocationOutput{Status: ssmtypes.CommandInvocationStatusSuccess, StandardOutputContent: awssdk.String(o)}, nil
}

// testNoHF is TestMain's Hugging Face stub: every call fails.
type testNoHF struct{}

func (testNoHF) Resolve(context.Context, string, string) (hfhub.Snapshot, error) {
	return hfhub.Snapshot{}, errors.New("test: Hugging Face not faked")
}
func (testNoHF) FetchFile(context.Context, string, string, string) ([]byte, error) {
	return nil, errors.New("test: Hugging Face not faked")
}

// ---- harness --------------------------------------------------------------

const testModelCommit = "0123456789abcdef0123456789abcdef01234567"

func testRepo() fakeHFRepo {
	return fakeHFRepo{repo: "org/model", commit: testModelCommit, files: map[string][]byte{
		"config.json":                      []byte(`{"a":1}`),
		"tokenizer.json":                   []byte(`{"t":2}`),
		"model-00001-of-00002.safetensors": []byte("weights-one"),
		"model-00002-of-00002.safetensors": []byte("weights-two"),
	}}
}

type modelsHarness struct {
	s3   *modelsFakeS3
	hf   *fakeHF
	box  *boxFakeSSM
	ssmN int // number of NewMirrorSSMFunc calls
	cfg  *config.Config
	sops string // token the fake sops returns ("" = error)
}

func newModelsHarness(t *testing.T, r fakeHFRepo) *modelsHarness {
	t.Helper()
	h := &modelsHarness{s3: newModelsFakeS3(), cfg: &config.Config{ApplicationAccountID: "111122223333", PrimaryRegion: "us-east-1"}}
	h.hf = &fakeHF{r: r}
	h.box = &boxFakeSSM{s3: h.s3, repo: r}
	s3f, hff, ssmf, boxf, sopsf, poll := NewModelLibraryS3Func, NewHFClientFunc, NewMirrorSSMFunc, ListModelBoxesFunc, modelsSOPSDecryptFunc, mirrorPollInterval
	t.Cleanup(func() {
		NewModelLibraryS3Func, NewHFClientFunc, NewMirrorSSMFunc, ListModelBoxesFunc, modelsSOPSDecryptFunc, mirrorPollInterval = s3f, hff, ssmf, boxf, sopsf, poll
	})
	mirrorPollInterval = 0
	t.Setenv("HF_TOKEN", "")
	NewModelLibraryS3Func = func(context.Context, *config.Config, string) (modellib.S3API, error) { return h.s3, nil }
	NewHFClientFunc = func(tok string) modelsHF { h.hf.token = tok; return h.hf }
	NewMirrorSSMFunc = func(context.Context, *config.Config) (SSMSendAPI, error) { h.ssmN++; return h.box, nil }
	ListModelBoxesFunc = func(context.Context, *config.Config) ([]kmaws.SandboxRecord, map[string]string, error) {
		return []kmaws.SandboxRecord{{SandboxID: "sb-1", Status: "running", Alias: "heretic"}}, map[string]string{"sb-1": "i-0abc"}, nil
	}
	modelsSOPSDecryptFunc = func(context.Context, string) (string, error) {
		if h.sops == "" {
			return "", errors.New("sops: no such file")
		}
		return h.sops, nil
	}
	return h
}

func (h *modelsHarness) run(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	return h.runCtx(t, context.Background(), stdin, args...)
}

func (h *modelsHarness) runCtx(t *testing.T, ctx context.Context, stdin string, args ...string) (string, error) {
	t.Helper()
	c := NewModelsCmd(h.cfg)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetIn(strings.NewReader(stdin))
	c.SetArgs(args)
	err := c.ExecuteContext(ctx)
	return out.String(), err
}

func incomingKey(r fakeHFRepo, p string) string {
	return kmaws.ModelLibraryIncomingPrefix + kmaws.ModelSlug(r.repo) + "/" + r.commit + "/" + p
}
func modelKey(r fakeHFRepo, p string) string {
	return kmaws.ModelLibraryModelsPrefix + kmaws.ModelSlug(r.repo) + "/" + r.commit + "/" + p
}

// ---- add ------------------------------------------------------------------

func TestModelsAdd_EndToEndWithFakes(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	out, err := h.run(t, "", "add", "org/model", "--yes")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	for _, want := range []string{"org/model", testModelCommit, "4 files", "Gated:   no", "km-serve org--model"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// Small files came from HF via the laptop, never the box.
	sort.Strings(h.hf.fetched)
	if strings.Join(h.hf.fetched, ",") != "config.json,tokenizer.json" {
		t.Errorf("laptop fetched %v", h.hf.fetched)
	}
	sort.Strings(h.box.mirrored)
	if strings.Join(h.box.mirrored, ",") != "model-00001-of-00002.safetensors,model-00002-of-00002.safetensors" {
		t.Errorf("box mirrored %v", h.box.mirrored)
	}
	ev := h.s3
	smallPut := ev.firstIndex("put:" + modelKey(r, "config.json"))
	firstSSM := ev.firstIndex("ssm")
	firstCopy := ev.firstIndex("copy:")
	if smallPut < 0 || firstSSM < 0 || smallPut > firstSSM {
		t.Errorf("small files must be written before the mirror: put=%d ssm=%d", smallPut, firstSSM)
	}
	// A verify (head of an incoming object) happens after the mirror and before the first copy.
	verifyAfterMirror := -1
	for i := firstSSM; i < len(ev.events); i++ {
		if strings.HasPrefix(ev.events[i], "head:"+kmaws.ModelLibraryIncomingPrefix) {
			verifyAfterMirror = i
			break
		}
	}
	if firstCopy < 0 || verifyAfterMirror < 0 || verifyAfterMirror > firstCopy {
		t.Errorf("verify must precede promote: verify=%d copy=%d\n%v", verifyAfterMirror, firstCopy, ev.events)
	}
	cur := ev.objs[kmaws.ModelLibraryModelsPrefix+"org--model/current"]
	if cur == nil || string(cur.data) != testModelCommit {
		t.Fatalf("current not written on first add")
	}
	// Manifest: built from HF's view; small files carry laptop sha256.
	var m modellib.Manifest
	if err := json.Unmarshal(ev.objs[modelKey(r, kmaws.ModelLibraryManifestFile)].data, &m); err != nil {
		t.Fatal(err)
	}
	for _, f := range m.Files {
		if f.Path == "config.json" && (f.Verify != modellib.VerifyLaptop || f.SHA256 != hexSum(r.files["config.json"])) {
			t.Errorf("config.json manifest entry %+v", f)
		}
	}
	if _, ok := ev.objs[incomingKey(r, "model-00001-of-00002.safetensors")]; ok {
		t.Error("incoming not cleaned after promote")
	}
}

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestModelsAdd_ResumesFromIncoming(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	// One shard already staged and correct from an interrupted run.
	h.s3.put(incomingKey(r, "model-00001-of-00002.safetensors"), r.files["model-00001-of-00002.safetensors"])
	if out, err := h.run(t, "", "add", "org/model", "--yes"); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if strings.Join(h.box.mirrored, ",") != "model-00002-of-00002.safetensors" {
		t.Errorf("box should mirror only the missing shard, got %v", h.box.mirrored)
	}
	if h.s3.objs[modelKey(r, "model-00001-of-00002.safetensors")] == nil {
		t.Error("pre-staged shard not promoted")
	}
}

func TestModelsAdd_AllStagedSkipsBox(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	for _, p := range []string{"model-00001-of-00002.safetensors", "model-00002-of-00002.safetensors"} {
		h.s3.put(incomingKey(r, p), r.files[p])
	}
	if out, err := h.run(t, "", "add", "org/model", "--yes"); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if h.ssmN != 0 || len(h.box.cmds) != 0 {
		t.Errorf("no box work expected when everything is staged: %d cmds", len(h.box.cmds))
	}
}

func TestModelsAdd_SecondCommitLeavesCurrent(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	old := "ffffffffffffffffffffffffffffffffffffffff"
	h.s3.put(kmaws.ModelLibraryModelsPrefix+"org--model/current", []byte(old))
	out, err := h.run(t, "", "add", "org/model", "--yes")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if got := string(h.s3.objs[kmaws.ModelLibraryModelsPrefix+"org--model/current"].data); got != old {
		t.Errorf("current moved to %s", got)
	}
	if !strings.Contains(out, "km models use org--model "+testModelCommit) {
		t.Errorf("output should say how to switch:\n%s", out)
	}
}

func TestModelsAdd_SetCurrentMovesCurrent(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	h.s3.put(kmaws.ModelLibraryModelsPrefix+"org--model/current", []byte("ffffffffffffffffffffffffffffffffffffffff"))
	if out, err := h.run(t, "", "add", "org/model", "--yes", "--set-current"); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if got := string(h.s3.objs[kmaws.ModelLibraryModelsPrefix+"org--model/current"].data); got != testModelCommit {
		t.Errorf("current = %s", got)
	}
}

func TestModelsAdd_GatedWithoutTokenStopsBeforeBox(t *testing.T) {
	r := testRepo()
	r.gated = true
	h := newModelsHarness(t, r)
	out, err := h.run(t, "", "add", "org/model", "--yes")
	if err == nil || !strings.Contains(err.Error(), "HF_TOKEN") {
		t.Fatalf("want gated/token error, got %v\n%s", err, out)
	}
	if h.ssmN != 0 || len(h.box.cmds) != 0 {
		t.Errorf("box touched for a gated repo without a token")
	}
	if len(h.s3.events) != 0 {
		t.Errorf("library touched: %v", h.s3.events)
	}
}

func TestModelsAdd_GatedUsesSopsToken(t *testing.T) {
	r := testRepo()
	r.gated = true
	h := newModelsHarness(t, r)
	h.sops = "hf_sops"
	if out, err := h.run(t, "", "add", "org/model", "--yes", "--sops-file", "x.enc.yaml"); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if h.hf.token != "hf_sops" {
		t.Errorf("token %q", h.hf.token)
	}
}

func TestModelsAdd_SmallFileHashMismatchIsFatal(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	h.hf.tamper = "tokenizer.json"
	_, err := h.run(t, "", "add", "org/model", "--yes")
	if err == nil || !strings.Contains(err.Error(), "tokenizer.json") {
		t.Fatalf("want mismatch naming the file, got %v", err)
	}
	if len(h.box.cmds) != 0 {
		t.Error("box touched after a small-file mismatch")
	}
}

func TestModelsAdd_DeclinedConfirmDoesNothing(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	out, err := h.run(t, "n\n", "add", "org/model")
	if err != nil {
		t.Fatalf("decline should not error: %v", err)
	}
	if len(h.s3.events) != 0 || len(h.box.cmds) != 0 {
		t.Errorf("work done after decline: %v\n%s", h.s3.events, out)
	}
}

func TestModelsAdd_NoLibraryConfigured(t *testing.T) {
	h := newModelsHarness(t, testRepo())
	h.cfg = &config.Config{}
	_, err := h.run(t, "", "add", "org/model", "--yes")
	if err == nil || !strings.Contains(err.Error(), "km init") {
		t.Fatalf("want km init hint, got %v", err)
	}
}

func TestModelsAdd_NameOverridesSlug(t *testing.T) {
	h := newModelsHarness(t, testRepo())
	out, err := h.run(t, "", "add", "org/model", "--yes", "--name", "short")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if h.s3.objs[kmaws.ModelLibraryModelsPrefix+"short/current"] == nil {
		t.Fatal("no current under --name")
	}
	if !strings.Contains(out, "km-serve short") {
		t.Errorf("output:\n%s", out)
	}
	if _, err := h.run(t, "", "add", "org/model", "--yes", "--name", "../x"); err == nil {
		t.Error("bad --name accepted")
	}
}

// ---- use / list / show / rm ----------------------------------------------

func seedModel(f *modelsFakeS3, slug, commit string, current bool) {
	m := modellib.Manifest{Repo: "org/model", Commit: commit, Files: []modellib.ManifestFile{{Path: "a.safetensors", Size: 2_000_000_000}}}
	b, _ := json.Marshal(m)
	f.put(kmaws.ModelLibraryModelsPrefix+slug+"/"+commit+"/"+kmaws.ModelLibraryManifestFile, b)
	if current {
		f.put(kmaws.ModelLibraryModelsPrefix+slug+"/current", []byte(commit))
	}
}

func TestModelsUse_SwitchesCurrent(t *testing.T) {
	h := newModelsHarness(t, testRepo())
	seedModel(h.s3, "org--model", "aaaa", true)
	seedModel(h.s3, "org--model", "bbbb", false)
	if out, err := h.run(t, "", "use", "org/model", "bbbb"); err != nil {
		t.Fatalf("use: %v\n%s", err, out)
	}
	if got := string(h.s3.objs[kmaws.ModelLibraryModelsPrefix+"org--model/current"].data); got != "bbbb" {
		t.Errorf("current = %s", got)
	}
	if _, err := h.run(t, "", "use", "org--model", "cccc"); err == nil {
		t.Error("use of an unstored commit should fail")
	}
}

func TestModelsList_JSON(t *testing.T) {
	h := newModelsHarness(t, testRepo())
	seedModel(h.s3, "org--model", "aaaa", true)
	seedModel(h.s3, "org--model", "bbbb", false)
	out, err := h.run(t, "", "list", "--json")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var got []modelListRow
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not json: %v\n%s", err, out)
	}
	if len(got) != 1 || got[0].Name != "org--model" || got[0].Repo != "org/model" || got[0].Current != "aaaa" ||
		strings.Join(got[0].Commits, ",") != "aaaa,bbbb" || got[0].SizeBytes != 2_000_000_000 {
		t.Errorf("rows %+v", got)
	}
	txt, err := h.run(t, "", "list")
	if err != nil || !strings.Contains(txt, "org--model") || !strings.Contains(txt, "2.0 GB") {
		t.Errorf("table: %v\n%s", err, txt)
	}
}

func TestModelsShow_PrintsManifest(t *testing.T) {
	h := newModelsHarness(t, testRepo())
	seedModel(h.s3, "org--model", "aaaa", true)
	out, err := h.run(t, "", "show", "org--model")
	if err != nil || !strings.Contains(out, `"commit": "aaaa"`) || !strings.Contains(out, "a.safetensors") {
		t.Fatalf("show: %v\n%s", err, out)
	}
}

func TestModelsRm_RequiresConfirmation(t *testing.T) {
	h := newModelsHarness(t, testRepo())
	seedModel(h.s3, "org--model", "aaaa", true)
	if _, err := h.run(t, "n\n", "rm", "org--model"); err != nil {
		t.Fatalf("decline: %v", err)
	}
	if h.s3.firstIndex("delete:") >= 0 {
		t.Fatal("deleted without confirmation")
	}
	if _, err := h.run(t, "", "rm", "org--model", "--yes"); err != nil {
		t.Fatalf("rm --yes: %v", err)
	}
	for k := range h.s3.objs {
		if strings.HasPrefix(k, kmaws.ModelLibraryModelsPrefix+"org--model/") {
			t.Errorf("left %s", k)
		}
	}
}

// ---- re-add / --name collision / bad staged object ---------------------

// Re-adding a commit already promoted does no HF fetch and no box work; it
// says so and applies --set-current.
func TestModelsAdd_AlreadyStoredSkipsMirror(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	if out, err := h.run(t, "", "add", "org/model", "--yes"); err != nil {
		t.Fatalf("first add: %v\n%s", err, out)
	}
	// Another commit becomes current; then re-add the first one.
	other := "ffffffffffffffffffffffffffffffffffffffff"
	seedModel(h.s3, "org--model", other, true)
	h.hf.fetched, h.box.mirrored, h.ssmN = nil, nil, 0
	nEvents := len(h.s3.events)

	out, err := h.run(t, "", "add", "org/model", "--yes")
	if err != nil {
		t.Fatalf("re-add: %v\n%s", err, out)
	}
	if !strings.Contains(out, "already stored") || !strings.Contains(out, "current stays at "+other) {
		t.Errorf("output:\n%s", out)
	}
	if len(h.hf.fetched) != 0 || h.ssmN != 0 || len(h.box.mirrored) != 0 {
		t.Errorf("re-add did work: fetched=%v ssm=%d mirrored=%v", h.hf.fetched, h.ssmN, h.box.mirrored)
	}
	for _, e := range h.s3.events[nEvents:] {
		if strings.HasPrefix(e, "put:") || strings.HasPrefix(e, "copy:") || strings.HasPrefix(e, "delete:") {
			t.Errorf("re-add wrote to S3: %s", e)
		}
	}

	out, err = h.run(t, "", "add", "org/model", "--yes", "--set-current")
	if err != nil {
		t.Fatalf("re-add --set-current: %v\n%s", err, out)
	}
	if got := string(h.s3.objs[kmaws.ModelLibraryModelsPrefix+"org--model/current"].data); got != testModelCommit {
		t.Errorf("current = %s, want %s", got, testModelCommit)
	}
	if h.ssmN != 0 {
		t.Error("--set-current re-add did box work")
	}
}

// --name that another repo already owns is refused, naming both repos, before
// any file is written.
func TestModelsAdd_NameCollisionRefused(t *testing.T) {
	h := newModelsHarness(t, testRepo())
	m := modellib.Manifest{Repo: "someone/else", Commit: "aaaa"}
	b, _ := json.Marshal(m)
	h.s3.put(kmaws.ModelLibraryModelsPrefix+"short/aaaa/"+kmaws.ModelLibraryManifestFile, b)
	nEvents := len(h.s3.events)

	out, err := h.run(t, "", "add", "org/model", "--yes", "--name", "short")
	if err == nil || !strings.Contains(err.Error(), "someone/else") || !strings.Contains(err.Error(), "org/model") {
		t.Fatalf("want refusal naming both repos, got %v\n%s", err, out)
	}
	if h.ssmN != 0 || len(h.hf.fetched) != 0 {
		t.Error("refused add still did work")
	}
	for _, e := range h.s3.events[nEvents:] {
		if strings.HasPrefix(e, "put:") {
			t.Errorf("refused add wrote %s", e)
		}
	}
}

// A staged object with a wrong checksum is deleted, re-mirrored by the box,
// and the add then promotes (instead of failing verification forever).
func TestModelsAdd_BadStagedObjectIsDeletedAndRemirrored(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	bad := "model-00001-of-00002.safetensors"
	h.s3.put(incomingKey(r, bad), []byte("corrupt-bytes"))
	h.s3.put(incomingKey(r, "model-00002-of-00002.safetensors"), r.files["model-00002-of-00002.safetensors"])

	out, err := h.run(t, "", "add", "org/model", "--yes")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Deleted a bad staged object") || !strings.Contains(out, bad) {
		t.Errorf("output should report the deleted object:\n%s", out)
	}
	if h.s3.firstIndex("delete:"+incomingKey(r, bad)) < 0 {
		t.Error("bad staged object was not deleted")
	}
	if strings.Join(h.box.mirrored, ",") != bad {
		t.Errorf("box should re-mirror only the bad shard, got %v", h.box.mirrored)
	}
	got := h.s3.objs[modelKey(r, bad)]
	if got == nil || string(got.data) != string(r.files[bad]) {
		t.Fatal("re-mirrored shard not promoted with the right bytes")
	}
}

// show marks files whose verification is deferred to km-serve, on stderr.
func TestModelsShow_MarksServeVerifiedFiles(t *testing.T) {
	h := newModelsHarness(t, testRepo())
	m := modellib.Manifest{Repo: "org/model", Commit: "aaaa", Files: []modellib.ManifestFile{
		{Path: "big.safetensors", Size: 6 << 30, Verify: modellib.VerifyServe},
		{Path: "small.safetensors", Size: 1 << 20, Verify: modellib.VerifyS3},
	}}
	b, _ := json.Marshal(m)
	h.s3.put(kmaws.ModelLibraryModelsPrefix+"org--model/aaaa/"+kmaws.ModelLibraryManifestFile, b)
	h.s3.put(kmaws.ModelLibraryModelsPrefix+"org--model/current", []byte("aaaa"))

	c := NewModelsCmd(h.cfg)
	var stdout, stderr bytes.Buffer
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SetArgs([]string{"show", "org--model"})
	if err := c.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	var back modellib.Manifest
	if err := json.Unmarshal(stdout.Bytes(), &back); err != nil {
		t.Fatalf("stdout is not pure JSON: %v\n%s", err, stdout.String())
	}
	if !strings.Contains(stderr.String(), "big.safetensors") || !strings.Contains(stderr.String(), "hashed by km-serve at serve time") {
		t.Errorf("stderr: %q", stderr.String())
	}
	if strings.Contains(stderr.String(), "small.safetensors") {
		t.Errorf("S3-verified file marked: %q", stderr.String())
	}
}

// Ctrl-C mid-mirror: the add flow's context is cancelled, the mirror's cancel
// path sends the process-group kill over SSM (on a context that is not the
// cancelled one), and km exits with an error that says to re-run.
func TestModelsAdd_InterruptMidMirrorStopsBoxJob(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.box.cancelOnPoll = cancel
	out, err := h.runCtx(t, ctx, "", "add", "org/model", "--yes")
	if err == nil || !strings.Contains(err.Error(), "the box job was stopped; re-run km models add to resume") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	kill := ""
	for _, c := range h.box.cmds {
		if strings.Contains(c, "kill -TERM") {
			kill = c
		}
	}
	if kill == "" || !strings.Contains(kill, "/tmp/km-mirror.AbCd1234") {
		t.Fatalf("no process-group kill sent: %v", h.box.cmds)
	}
	if strings.Contains(out, "Stored org/model") || h.s3.firstIndex("copy:") >= 0 {
		t.Fatalf("promoted after an interrupt:\n%s", out)
	}
}

func TestModelsAdd_PrintsPromotionProgress(t *testing.T) {
	r := testRepo()
	h := newModelsHarness(t, r)
	out, err := h.run(t, "", "add", "org/model", "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, w := range []string{"promoted 1/2 model-00001-of-00002.safetensors (0.0 GB)", "promoted 2/2 model-00002-of-00002.safetensors (0.0 GB)"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
}

func TestInterruptedAddErr(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if got := interruptedAddErr(ctx, errors.New("x")); got.Error() != "x" {
		t.Fatalf("live ctx rewrote: %v", got)
	}
	cancel()
	if got := interruptedAddErr(ctx, context.Canceled); !strings.Contains(got.Error(), "interrupted; re-run km models add") {
		t.Fatalf("got %v", got)
	}
	mi := &mirrorInterruptedError{stopped: true}
	if got := interruptedAddErr(ctx, mi); got != error(mi) {
		t.Fatalf("mirror error rewrapped: %v", got)
	}
}
