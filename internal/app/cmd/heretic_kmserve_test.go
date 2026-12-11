package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// These tests run the km-serve script embedded in profiles/base/gpu/heretic.yaml
// under real bash, with aws/systemctl/curl/id/hf stubbed on PATH and every
// absolute path the script owns rewritten into a temp dir.

const hereticProfilePath = "../../../profiles/base/gpu/heretic.yaml"

func hereticInitCommands(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(hereticProfilePath)
	if err != nil {
		t.Fatalf("read profile: %v", err)
	}
	var p struct {
		Spec struct {
			Execution struct {
				InitCommands []string `yaml:"initCommands"`
			} `yaml:"execution"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &p); err != nil {
		t.Fatalf("parse profile: %v", err)
	}
	if len(p.Spec.Execution.InitCommands) < 8 {
		t.Fatalf("expected >= 8 initCommands, got %d", len(p.Spec.Execution.InitCommands))
	}
	return p.Spec.Execution.InitCommands
}

// heredocBody returns the body of the <<'tag' heredoc in s.
func heredocBody(t *testing.T, s, tag string) string {
	t.Helper()
	open := "<<'" + tag + "'\n"
	i := strings.Index(s, open)
	if i < 0 {
		t.Fatalf("heredoc %s not found", tag)
	}
	body := s[i+len(open):]
	j := strings.Index(body, "\n"+tag+"\n")
	if j < 0 {
		t.Fatalf("heredoc %s has no column-0 terminator", tag)
	}
	return body[:j+1]
}

type kmServeEnv struct {
	t        *testing.T
	root     string
	script   string
	hfRoot   string
	envFile  string
	identity string
	s3       string // fake S3 root: <s3>/<bucket>/<key>
	log      string // every stub appends its argv here
}

func newKmServeEnv(t *testing.T, bucket string) *kmServeEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("bash script test")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not on PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	root := t.TempDir()
	e := &kmServeEnv{
		t:        t,
		root:     root,
		hfRoot:   filepath.Join(root, "data", "hf"),
		envFile:  filepath.Join(root, "etc", "km", "vllm.env"),
		identity: filepath.Join(root, "etc", "profile.d", "km-identity.sh"),
		s3:       filepath.Join(root, "s3"),
		log:      filepath.Join(root, "calls.log"),
	}
	for _, d := range []string{
		filepath.Join(e.hfRoot, "models"), filepath.Join(e.hfRoot, "km-templates"),
		filepath.Dir(e.identity), filepath.Join(root, "bin"), filepath.Join(root, "hfcli"), e.s3,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ident := "export KM_SANDBOX_ID=\"sb-test\"\n"
	if bucket != "" {
		ident += "export KM_MODEL_LIBRARY_BUCKET=\"" + bucket + "\"\n"
	}
	e.write(e.identity, ident, 0o644)

	body := heredocBody(t, hereticInitCommands(t)[3], "KM_SERVE")
	hfCLI := filepath.Join(root, "hfcli", "hf")
	for old, repl := range map[string]string{
		"ENV_FILE=/etc/km/vllm.env":              "ENV_FILE=" + e.envFile,
		"HF_ROOT=/data/hf\n":                     "HF_ROOT=" + e.hfRoot + "\n",
		"HF_CLI=/data/heretic/hfcli/bin/hf":      "HF_CLI=" + hfCLI,
		"IDENTITY=/etc/profile.d/km-identity.sh": "IDENTITY=" + e.identity,
	} {
		if strings.Count(body, old) != 1 {
			t.Fatalf("km-serve: expected exactly one %q to rewrite, found %d", old, strings.Count(body, old))
		}
		body = strings.Replace(body, old, repl, 1)
	}
	e.script = filepath.Join(root, "km-serve")
	e.write(e.script, body, 0o755)

	stub := func(name, code string) {
		e.write(filepath.Join(root, "bin", name), "#!/usr/bin/env bash\necho \""+name+" $*\" >> \""+e.log+"\"\n"+code, 0o755)
	}
	stub("id", "echo 0\n")
	stub("curl", "exit 0\n")
	stub("journalctl", "exit 0\n")
	stub("sleep", "exit 0\n")
	stub("systemctl", "case \"$1\" in is-failed) exit 1;; esac\nexit 0\n")
	// A fake S3: s3://B/K is the file <s3>/B/K.
	// A fake S3: s3://B/K is the file <s3>/B/K. A file <root>/aws-deny makes
	// every call fail with AccessDenied. Error text follows the real CLI: a
	// HEAD on a missing key or a missing bucket is a bare (404); a list on a
	// missing bucket is NoSuchBucket; a list of an empty prefix exits 1 silently.
	stub("aws", `S3ROOT='`+e.s3+`'
if [ -f '`+filepath.Join(root, "aws-deny")+`' ]; then
  echo "An error occurred (AccessDenied) when calling the GetObject operation: Access Denied" >&2
  exit 1
fi
args=()
for a in "$@"; do case "$a" in --*) ;; *) args+=("$a");; esac; done
loc() { local u=${1#s3://}; echo "$S3ROOT/$u"; }
bucket() { local u=${1#s3://}; echo "$S3ROOT/${u%%/*}"; }
case "${args[0]} ${args[1]}" in
  "s3 cp")
    f=$(loc "${args[2]}")
    if [ ! -f "$f" ]; then
      if [ -d "$(bucket "${args[2]}")" ]; then
        echo "fatal error: An error occurred (404) when calling the HeadObject operation: Key \"${args[2]}\" does not exist" >&2
      else
        echo "fatal error: An error occurred (404) when calling the HeadObject operation: Not Found" >&2
      fi
      exit 1
    fi
    if [ "${args[3]}" = - ]; then cat "$f"; else cp "$f" "${args[3]}"; fi ;;
  "s3 ls")
    if [ ! -d "$(bucket "${args[2]}")" ]; then
      echo "An error occurred (NoSuchBucket) when calling the ListObjectsV2 operation: The specified bucket does not exist" >&2
      exit 254
    fi
    d=$(loc "${args[2]}")
    n=0
    for x in "$d"*/; do [ -d "$x" ] && { printf '                           PRE %s/\n' "$(basename "$x")"; n=1; }; done
    for x in "$d"*; do [ -f "$x" ] && { printf '2026-12-09 00:00:00 1 %s\n' "$(basename "$x")"; n=1; }; done
    [ "$n" = 1 ] || exit 1 ;;
  *) echo "aws stub: unsupported $*" >&2; exit 2 ;;
esac
`)
	// The HF CLI stub writes a tiny complete model into --local-dir.
	e.write(hfCLI, `#!/usr/bin/env bash
echo "hf $*" >> '`+e.log+`'
while [ $# -gt 0 ]; do case "$1" in --local-dir) d=$2; shift 2;; *) shift;; esac; done
echo '{"architectures":["LlamaForCausalLM"]}' > "$d/config.json"
echo weights > "$d/model.safetensors"
`, 0o755)
	return e
}

func (e *kmServeEnv) write(path, content string, mode os.FileMode) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		e.t.Fatal(err)
	}
}

func (e *kmServeEnv) run(args ...string) (stdout, stderr string, err error) {
	e.t.Helper()
	cmd := exec.Command("bash", append([]string{e.script}, args...)...)
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "KM_MODEL_LIBRARY_BUCKET=") || strings.HasPrefix(kv, "PATH=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "PATH="+filepath.Join(e.root, "bin")+":"+os.Getenv("PATH"))
	var o, er strings.Builder
	cmd.Stdout, cmd.Stderr = &o, &er
	err = cmd.Run()
	return o.String(), er.String(), err
}

func (e *kmServeEnv) calls() string {
	b, _ := os.ReadFile(e.log)
	return string(b)
}

type libFile struct {
	path, content string
	sha           string // override the manifest hash (empty = the real one)
}

// putLibraryModel stores files under models/<slug>/<commit>/ with a manifest,
// and points current at commit.
func (e *kmServeEnv) putLibraryModel(bucket, slug, commit, repo string, files []libFile) {
	e.t.Helper()
	base := filepath.Join(e.s3, bucket, "models", slug)
	type mf struct {
		Path   string `json:"path"`
		Size   int    `json:"size"`
		SHA256 string `json:"sha256"`
		Verify string `json:"verify"`
	}
	var list []mf
	for _, f := range files {
		e.write(filepath.Join(base, commit, f.path), f.content, 0o644)
		sum := sha256.Sum256([]byte(f.content))
		h := hex.EncodeToString(sum[:])
		if f.sha != "" {
			h = f.sha
		}
		list = append(list, mf{Path: f.path, Size: len(f.content), SHA256: h, Verify: "serve"})
	}
	man, _ := json.Marshal(map[string]any{"repo": repo, "commit": commit, "mirroredAt": "2026-12-09T00:00:00Z", "files": list})
	e.write(filepath.Join(base, commit, "km-manifest.json"), string(man), 0o644)
	e.write(filepath.Join(base, "current"), commit+"\n", 0o644)
}

func libModelFiles() []libFile {
	return []libFile{
		{path: "config.json", content: `{"architectures":["LlamaForCausalLM"]}`},
		{path: "model.safetensors", content: "library weights"},
		{path: "chat_template.jinja", content: "{{ messages }}"},
	}
}

func TestKmServe_LibraryHitSyncsAndVerifies(t *testing.T) {
	e := newKmServeEnv(t, "libbkt")
	e.putLibraryModel("libbkt", "owner--name", "c0ffee12", "owner/name", libModelFiles())
	dir := filepath.Join(e.hfRoot, "models", "owner--name")
	// config.json already present and correct: must not be downloaded again.
	e.write(filepath.Join(dir, "config.json"), `{"architectures":["LlamaForCausalLM"]}`, 0o644)

	out, errOut, err := e.run("owner/name")
	if err != nil {
		t.Fatalf("km-serve owner/name: %v\nstdout:%s\nstderr:%s", err, out, errOut)
	}
	for _, f := range libModelFiles() {
		got, rerr := os.ReadFile(filepath.Join(dir, f.path))
		if rerr != nil || string(got) != f.content {
			t.Errorf("%s: got %q (%v), want %q", f.path, got, rerr, f.content)
		}
	}
	calls := e.calls()
	if strings.Contains(calls, "hf ") {
		t.Errorf("library hit must not call the HF CLI:\n%s", calls)
	}
	if strings.Contains(calls, "c0ffee12/config.json") {
		t.Errorf("config.json was present and verified; it must not be re-downloaded:\n%s", calls)
	}
	if !strings.Contains(calls, "c0ffee12/model.safetensors") {
		t.Errorf("model.safetensors should have been downloaded:\n%s", calls)
	}
	if strings.Contains(errOut, "not in the model library") {
		t.Errorf("library hit printed the miss hint:\n%s", errOut)
	}
	env, _ := os.ReadFile(e.envFile)
	if !strings.Contains(string(env), "KM_SERVE_SOURCE=owner/name\n") {
		t.Errorf("vllm.env:\n%s", env)
	}
	if !strings.Contains(calls, "systemctl start vllm.service") {
		t.Errorf("vLLM was not started:\n%s", calls)
	}

	// The vllm.service ExecStartPre path: `fetch` with no login environment
	// still finds the bucket (from km-identity.sh) and re-verifies.
	if err := os.WriteFile(filepath.Join(dir, "model.safetensors"), []byte("tampered weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, errOut, err := e.run("fetch"); err != nil {
		t.Fatalf("km-serve fetch: %v\n%s\n%s", err, out, errOut)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "model.safetensors")); string(got) != "library weights" {
		t.Errorf("fetch did not restore the tampered file from the library: %q", got)
	}

	// A bare slug serves from the library too.
	if out, errOut, err := e.run("owner--name"); err != nil {
		t.Fatalf("km-serve owner--name: %v\n%s\n%s", err, out, errOut)
	}
}

func TestKmServe_ManifestMismatchIsFatal(t *testing.T) {
	e := newKmServeEnv(t, "libbkt")
	files := libModelFiles()
	files[1].sha = strings.Repeat("ab", 32) // the stored bytes do not hash to this
	e.putLibraryModel("libbkt", "owner--name", "c0ffee12", "owner/name", files)

	out, errOut, err := e.run("owner/name")
	if err == nil {
		t.Fatalf("expected failure on a manifest mismatch\nstdout:%s\nstderr:%s", out, errOut)
	}
	if !strings.Contains(errOut, "model.safetensors") {
		t.Errorf("error must name the file:\n%s", errOut)
	}
	calls := e.calls()
	if strings.Contains(calls, "systemctl") {
		t.Errorf("vLLM must not be touched after a failed verification:\n%s", calls)
	}
	if strings.Contains(calls, "hf ") {
		t.Errorf("a mismatch must not fall back to Hugging Face:\n%s", calls)
	}
	if _, serr := os.Stat(e.envFile); serr == nil {
		t.Errorf("vllm.env must not be written after a failed verification")
	}
	if _, serr := os.Stat(filepath.Join(e.hfRoot, "models", "owner--name", "model.safetensors")); serr == nil {
		t.Errorf("the file that failed verification must not be left in place")
	}
}

func TestKmServe_LibraryMissFallsBackToHF(t *testing.T) {
	const hint = "not in the model library; add it with: km models add owner/name"

	t.Run("owner/name miss falls back with one hint line", func(t *testing.T) {
		e := newKmServeEnv(t, "libbkt")
		e.putLibraryModel("libbkt", "someone--else", "c0ffee12", "someone/else", libModelFiles())
		out, errOut, err := e.run("owner/name")
		if err != nil {
			t.Fatalf("km-serve: %v\n%s\n%s", err, out, errOut)
		}
		if n := strings.Count(out+errOut, hint); n != 1 {
			t.Errorf("hint printed %d times, want 1:\nstdout:%s\nstderr:%s", n, out, errOut)
		}
		if !strings.Contains(errOut, "a model added with --name is served by that name: km-serve <name>") {
			t.Errorf("miss hint should mention --name models:\n%s", errOut)
		}
		if !strings.Contains(e.calls(), "hf download owner/name") {
			t.Errorf("HF CLI not invoked:\n%s", e.calls())
		}
	})

	t.Run("bare slug miss is an error", func(t *testing.T) {
		e := newKmServeEnv(t, "libbkt")
		e.putLibraryModel("libbkt", "someone--else", "c0ffee12", "someone/else", libModelFiles())
		out, errOut, err := e.run("nosuch--model")
		if err == nil {
			t.Fatalf("expected an error\n%s\n%s", out, errOut)
		}
		if !strings.Contains(errOut, "nosuch--model") || !strings.Contains(errOut, "model library") {
			t.Errorf("error should name the slug and the library:\n%s", errOut)
		}
		if c := e.calls(); strings.Contains(c, "hf ") || strings.Contains(c, "systemctl") {
			t.Errorf("bare slug miss must not download or start vLLM:\n%s", c)
		}
	})

	t.Run("no bucket behaves as before", func(t *testing.T) {
		e := newKmServeEnv(t, "")
		out, errOut, err := e.run("owner/name")
		if err != nil {
			t.Fatalf("km-serve: %v\n%s\n%s", err, out, errOut)
		}
		if strings.Contains(out+errOut, "model library") {
			t.Errorf("no library configured: nothing about it may be printed:\n%s\n%s", out, errOut)
		}
		c := e.calls()
		if strings.Contains(c, "aws ") {
			t.Errorf("no library configured: aws must not be called:\n%s", c)
		}
		if !strings.Contains(c, "hf download owner/name") {
			t.Errorf("HF CLI not invoked:\n%s", c)
		}
	})
}

func TestKmServe_LibraryListing(t *testing.T) {
	e := newKmServeEnv(t, "libbkt")
	e.putLibraryModel("libbkt", "owner--name", "c0ffee12", "owner/name", libModelFiles())
	e.putLibraryModel("libbkt", "other--model", "deadbeef", "other/model", libModelFiles())
	out, errOut, err := e.run("--library")
	if err != nil {
		t.Fatalf("km-serve --library: %v\n%s\n%s", err, out, errOut)
	}
	for _, want := range []string{"owner--name", "c0ffee12", "other--model", "deadbeef"} {
		if !strings.Contains(out, want) {
			t.Errorf("listing missing %q:\n%s", want, out)
		}
	}
	for _, ln := range strings.Split(out, "\n") {
		if strings.Contains(ln, "owner--name") && !strings.Contains(ln, "c0ffee12") {
			t.Errorf("slug and its current commit should share a line: %q", ln)
		}
	}

	e3 := newKmServeEnv(t, "libbkt")
	if err := os.MkdirAll(filepath.Join(e3.s3, "libbkt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, errOut, err := e3.run("--library"); err != nil || !strings.Contains(out, "The model library is empty") {
		t.Errorf("empty library (err=%v):\n%s\n%s", err, out, errOut)
	}

	e2 := newKmServeEnv(t, "")
	if _, errOut, err := e2.run("--library"); err == nil || !strings.Contains(errOut, "KM_MODEL_LIBRARY_BUCKET") {
		t.Errorf("--library without a bucket should fail naming KM_MODEL_LIBRARY_BUCKET (err=%v):\n%s", err, errOut)
	}
}

// The default vllm.env in initCommands step 8 is written statically (there
// is no config.json before the first download); it must equal what
// build_env generates for that model.
func TestKmServe_StaticDefaultMatchesBuildEnv(t *testing.T) {
	e := newKmServeEnv(t, "")
	static := heredocBody(t, hereticInitCommands(t)[7], "KM_VLLM_ENV")
	var src string
	for _, ln := range strings.Split(static, "\n") {
		if strings.HasPrefix(ln, "KM_SERVE_SOURCE=") {
			src = strings.TrimPrefix(ln, "KM_SERVE_SOURCE=")
		}
	}
	if src == "" {
		t.Fatal("step 8 has no KM_SERVE_SOURCE")
	}
	dir := filepath.Join(e.hfRoot, "models", strings.ReplaceAll(src, "/", "--"))
	e.write(filepath.Join(dir, "config.json"), `{"architectures":["Qwen3_5ForConditionalGeneration"],"quantization_config":{"quant_method":"fp8"}}`, 0o644)
	e.write(filepath.Join(dir, "model.safetensors"), "w", 0o644)
	e.write(filepath.Join(dir, "chat_template.jinja"), "{{ messages }}", 0o644)

	if out, errOut, err := e.run(src); err != nil {
		t.Fatalf("km-serve %s: %v\n%s\n%s", src, err, out, errOut)
	}
	got, err := os.ReadFile(e.envFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != static {
		t.Errorf("static default drifted from build_env.\nstep 8:\n%s\nbuild_env:\n%s", static, got)
	}
}

func TestKmServe_LibraryReadErrorFailsClosed(t *testing.T) {
	for _, arg := range []string{"owner/name", "owner--name"} {
		t.Run(arg, func(t *testing.T) {
			e := newKmServeEnv(t, "libbkt")
			e.putLibraryModel("libbkt", "owner--name", "c0ffee12", "owner/name", libModelFiles())
			e.write(filepath.Join(e.root, "aws-deny"), "", 0o644)
			out, errOut, err := e.run(arg)
			if err == nil {
				t.Fatalf("a library read error must fail\n%s\n%s", out, errOut)
			}
			if !strings.Contains(errOut, "AccessDenied") || !strings.Contains(errOut, "--hf") {
				t.Errorf("error should name the S3 error and the --hf bypass:\n%s", errOut)
			}
			if strings.Contains(errOut, "not in the model library") {
				t.Errorf("a read error is not a miss:\n%s", errOut)
			}
			if c := e.calls(); strings.Contains(c, "hf ") || strings.Contains(c, "systemctl") {
				t.Errorf("must not fall back to HF or touch vLLM:\n%s", c)
			}
		})
	}
}

func TestKmServe_HFFlagBypassesLibrary(t *testing.T) {
	e := newKmServeEnv(t, "libbkt")
	e.putLibraryModel("libbkt", "owner--name", "c0ffee12", "owner/name", libModelFiles())
	e.write(filepath.Join(e.root, "aws-deny"), "", 0o644) // the library is unreadable
	out, errOut, err := e.run("owner/name", "--hf")
	if err != nil {
		t.Fatalf("km-serve owner/name --hf: %v\n%s\n%s", err, out, errOut)
	}
	c := e.calls()
	if strings.Contains(c, "aws ") {
		t.Errorf("--hf must not touch the library:\n%s", c)
	}
	if !strings.Contains(c, "hf download owner/name") {
		t.Errorf("HF CLI not invoked:\n%s", c)
	}
	if strings.Contains(out+errOut, "model library") {
		t.Errorf("--hf printed library text:\n%s\n%s", out, errOut)
	}
	env, _ := os.ReadFile(e.envFile)
	if !strings.Contains(string(env), "KM_SERVE_HF=1\n") {
		t.Errorf("--hf must be remembered for vllm.service's fetch:\n%s", env)
	}
	// vllm.service's ExecStartPre keeps bypassing the library.
	if out, errOut, err := e.run("fetch"); err != nil {
		t.Fatalf("km-serve fetch after --hf: %v\n%s\n%s", err, out, errOut)
	}
	if strings.Contains(e.calls(), "aws ") {
		t.Errorf("fetch after --hf touched the library:\n%s", e.calls())
	}
	if _, errOut, err := e.run("owner--name", "--hf"); err == nil || !strings.Contains(errOut, "--hf needs an owner/name") {
		t.Errorf("--hf with a bare slug should fail (err=%v):\n%s", err, errOut)
	}
}

func TestKmServe_NoSuchBucketIsAnError(t *testing.T) {
	e := newKmServeEnv(t, "wrong-bucket") // no such bucket in the fake S3
	out, errOut, err := e.run("owner/name")
	if err == nil {
		t.Fatalf("a missing bucket must fail\n%s\n%s", out, errOut)
	}
	if !strings.Contains(errOut, "NoSuchBucket") {
		t.Errorf("error should name NoSuchBucket:\n%s", errOut)
	}
	if strings.Contains(errOut, "not in the model library") {
		t.Errorf("a missing bucket is not a miss:\n%s", errOut)
	}
	if c := e.calls(); strings.Contains(c, "hf ") || strings.Contains(c, "systemctl") {
		t.Errorf("must not fall back to HF or touch vLLM:\n%s", c)
	}
}

func TestKmServe_LibraryRemovesFilesNotInManifest(t *testing.T) {
	e := newKmServeEnv(t, "libbkt")
	e.putLibraryModel("libbkt", "owner--name", "c0ffee12", "owner/name", libModelFiles()[:2]) // no chat template
	dir := filepath.Join(e.hfRoot, "models", "owner--name")
	e.write(filepath.Join(dir, "chat_template.jinja"), "stale", 0o644)
	e.write(filepath.Join(dir, "model-00002-of-00002.safetensors"), "stale shard", 0o644)
	e.write(filepath.Join(dir, ".cache", "huggingface", "x.lock"), "", 0o644)
	if out, errOut, err := e.run("owner/name"); err != nil {
		t.Fatalf("km-serve: %v\n%s\n%s", err, out, errOut)
	}
	for _, gone := range []string{"chat_template.jinja", "model-00002-of-00002.safetensors"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s is not in the manifest and should have been removed", gone)
		}
	}
	for _, kept := range []string{"config.json", "model.safetensors", "km-manifest.json", ".cache/huggingface/x.lock"} {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Errorf("%s should be kept: %v", kept, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.hfRoot, "km-templates", "owner--name.jinja")); err == nil {
		t.Errorf("the stale template must not be served")
	}
}

func TestKmServe_BadBareSlugRejectedBeforeS3(t *testing.T) {
	for _, arg := range []string{".", "..", "a b", "x;y"} {
		e := newKmServeEnv(t, "libbkt")
		if _, errOut, err := e.run(arg); err == nil {
			t.Errorf("%q should be rejected", arg)
		} else if strings.Contains(e.calls(), "aws ") {
			t.Errorf("%q reached S3:\n%s\n%s", arg, e.calls(), errOut)
		}
	}
}
