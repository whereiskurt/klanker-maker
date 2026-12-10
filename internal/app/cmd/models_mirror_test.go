package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/hfhub"
)

const mCommit = "abc123def4567890abc123def4567890abc123de"

func snapOf(files ...hfhub.File) hfhub.Snapshot {
	return hfhub.Snapshot{Repo: "org/model", Commit: mCommit, Files: files}
}

func TestMirrorScript_DownloadsByCommitNotBranch(t *testing.T) {
	s := renderMirrorScript("bkt", "org--model", snapOf(hfhub.File{Path: "a.safetensors", Size: 3, LFS: true, SHA256: "x"}), nil)
	if !strings.Contains(s, `--revision "$COMMIT"`) || !strings.Contains(s, "COMMIT='"+mCommit+"'") {
		t.Fatalf("not by commit:\n%s", s)
	}
	if strings.Contains(s, "--revision main") {
		t.Fatal("branch revision")
	}
}

func TestMirrorScript_SkipsVerifiedFiles(t *testing.T) {
	snap := snapOf(
		hfhub.File{Path: "keep.safetensors", Size: 1, LFS: true, SHA256: "a"},
		hfhub.File{Path: "done.safetensors", Size: 1, LFS: true, SHA256: "b"},
		hfhub.File{Path: "config.json", Size: 1},
	)
	s := renderMirrorScript("bkt", "s", snap, map[string]bool{"done.safetensors": true})
	if !strings.Contains(s, "keep.safetensors") || strings.Contains(s, "done.safetensors") || strings.Contains(s, "config.json") {
		t.Fatalf("wrong file set:\n%s", s)
	}
	if !strings.Contains(s, "TOTAL=1") {
		t.Fatal("total")
	}
}

func TestSkipSet_FromVerifyIncoming(t *testing.T) {
	snap := snapOf(
		hfhub.File{Path: "a", Size: 1, LFS: true}, hfhub.File{Path: "b", Size: 1, LFS: true}, hfhub.File{Path: "c.json", Size: 1})
	skip := skipSetFrom(snap, []string{"b"})
	if !skip["a"] || skip["b"] || skip["c.json"] || len(skip) != 1 {
		t.Fatalf("skip=%v", skip)
	}
	s := renderMirrorScript("bkt", "s", snap, skip)
	if strings.Contains(s, "mirror_one 1 'a'") || !strings.Contains(s, "'b'") {
		t.Fatalf("script:\n%s", s)
	}
}

func TestMirrorScript_UsesSHA256Checksum(t *testing.T) {
	s := renderMirrorScript("bkt", "s", snapOf(hfhub.File{Path: "a", Size: 1, LFS: true, SHA256: "x"}), nil)
	if !strings.Contains(s, "--checksum-algorithm SHA256") || !strings.Contains(s, "sha256sum") {
		t.Fatal(s)
	}
}

func TestMirrorScript_SinglePartUnder5GiB(t *testing.T) {
	const gib = int64(1) << 30
	s := renderMirrorScript("bkt", "s", snapOf(
		hfhub.File{Path: "small.bin", Size: 4 * gib, LFS: true, SHA256: "x"},
		hfhub.File{Path: "big.bin", Size: 6 * gib, LFS: true, SHA256: "y"}), nil)
	// branch is decided per file from the size argument against the 5 GiB limit
	if !strings.Contains(s, "s3api put-object") || !strings.Contains(s, "aws s3 cp") || !strings.Contains(s, "-le 5368709120") {
		t.Fatal(s)
	}
	// the multipart cp must not write its progress meter into the job log
	if !strings.Contains(s, `aws s3 cp "$blob" "s3://$BUCKET/$key" --checksum-algorithm SHA256 --no-progress --only-show-errors`) {
		t.Fatalf("s3 cp is not quiet:\n%s", s)
	}
	for _, ln := range strings.Split(s, "\n") {
		if strings.Contains(ln, "aws s3 cp") || strings.Contains(ln, "aws s3 sync") {
			if !strings.Contains(ln, "--no-progress") || !strings.Contains(ln, "--only-show-errors") {
				t.Fatalf("noisy s3 transfer: %s", ln)
			}
		}
	}
	if !strings.Contains(s, "mirror_one 1 'small.bin' 4294967296") || !strings.Contains(s, "mirror_one 2 'big.bin' 6442450944") {
		t.Fatal(s)
	}
}

const hfOK = `[ "$1" = download ] && [ "$2" = --revision ] && [ "$4" = --local-dir ] || { echo "hf: options must precede positionals: $*" >&2; exit 9; }
mkdir -p "$(dirname "$5/$7")"; echo payload > "$5/$7"`

func TestMirrorScript_RunsUnderBash(t *testing.T) {
	runMirrorStubbed(t, hfOK, false, 8)
}

// a symlink to something the sandbox cannot read: the sandbox-privileged cat fails
func TestMirrorScript_RefusesSymlinkDownload(t *testing.T) {
	runMirrorStubbed(t, `mkdir -p "$5/sub"; ln -s /nonexistent/root-only "$5/$7"`, true, 8)
}

func TestMirrorScript_SizeMismatchFails(t *testing.T) {
	runMirrorStubbed(t, `mkdir -p "$(dirname "$5/$7")"; head -c 64 /dev/zero > "$5/$7"`, true, 8)
}

func TestMirrorScript_RejectsDashPath(t *testing.T) {
	script := renderMirrorScript("bkt", "s", snapOf(hfhub.File{Path: "-evil", Size: 1, LFS: true, SHA256: "x"}), nil)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "hf"), []byte("#!/bin/bash\necho CALLED >> "+filepath.Join(dir, "c")+"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "runuser"), []byte("#!/bin/bash\nshift 3; exec \"$@\"\n"), 0o755)
	c := exec.Command("bash", "-c", script)
	c.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "KM_HF_BIN="+filepath.Join(dir, "hf"), "KM_MIRROR_WORK="+filepath.Join(dir, "w"), "KM_MIRROR_TMP="+filepath.Join(dir, "dl"))
	out, err := c.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "-evil") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	if _, e := os.Stat(filepath.Join(dir, "c")); e == nil {
		t.Fatal("hf was called")
	}
}

func TestMirrorScript_NoHFCLI(t *testing.T) {
	script := renderMirrorScript("bkt", "s", snapOf(hfhub.File{Path: "a", Size: 1, LFS: true, SHA256: "x"}), nil)
	c := exec.Command("bash", "-c", script)
	c.Env = append(os.Environ(), "KM_HF_BIN=/nonexistent/hf")
	out, err := c.CombinedOutput()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 3 || !strings.Contains(string(out), "use a gpu-heretic box") {
		t.Fatalf("err=%v out=%s", err, out)
	}
}

func runMirrorStubbed(t *testing.T, hfBody string, wantSymlinkRefusal bool, size int64) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	calls := filepath.Join(dir, "calls.log")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// hf download REPO PATH --revision C --local-dir DIR
	// hf download REPO -- PATH --revision C --local-dir DIR
	stub("hf", `echo "hf $* home=$HF_HOME" >> `+calls+`
`+hfBody)
	stub("runuser", `echo "runuser $*" >> `+calls+`
shift 3; exec "$@"`)
	stub("sha256sum", `echo "deadbeef  $1"`)
	stub("aws", `echo "aws $*" >> `+calls)
	stub("km-env", `[ "$1" = list ] && echo HF_TOKEN && exit 0
echo "km-env $*" >> `+calls+`
shift 3; exec "$@"`)
	progress := filepath.Join(dir, "p")
	tmp := filepath.Join(dir, "tmp")
	snap := snapOf(hfhub.File{Path: "sub/w.safetensors", Size: size, LFS: true, SHA256: "deadbeef"})
	script := renderMirrorScript("bkt", "org--model", snap, nil)
	run := func(s string) (string, error) {
		c := exec.Command("bash", "-c", s)
		c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "KM_HF_BIN="+filepath.Join(bin, "hf"), "KM_MIRROR_WORK="+filepath.Join(dir, "work"), "KM_MIRROR_TMP="+tmp, "KM_MIRROR_PROGRESS="+progress)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if wantSymlinkRefusal {
		out, err := run(script)
		b, _ := os.ReadFile(calls)
		if err == nil || !strings.Contains(out, "sub/w.safetensors") && !strings.Contains(out, "w.safetensors") || strings.Contains(string(b), "aws ") {
			t.Fatalf("want refusal, nothing uploaded; err=%v out=%s calls=%s", err, out, b)
		}
		return
	}
	if out, err := run(script); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	b, _ := os.ReadFile(calls)
	log := string(b)
	for _, w := range []string{"runuser -u sandbox", "--revision " + mCommit + " --local-dir " + tmp + " org/model sub/w.safetensors", "home=" + tmp + "/.hf-home", "km-env exec --only HF_TOKEN", "--bucket bkt", "--key incoming/org--model/" + mCommit + "/sub/w.safetensors", "--checksum-algorithm SHA256"} {
		if !strings.Contains(log, w) {
			t.Errorf("missing %q in\n%s", w, log)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "work", "blob")); err == nil {
		t.Error("root copy not deleted")
	}
	if _, err := os.Stat(tmp); err == nil {
		t.Error("download dir not removed")
	}
	if p, _ := os.ReadFile(progress); !strings.Contains(string(p), "1/1") {
		t.Errorf("progress=%q", p)
	}
	bad := renderMirrorScript("bkt", "org--model", snapOf(hfhub.File{Path: "w.safetensors", Size: 8, LFS: true, SHA256: "other"}), nil)
	out, err := run(bad)
	if err == nil || !strings.Contains(out, "w.safetensors") {
		t.Fatalf("want failure naming file, err=%v out=%s", err, out)
	}
}

func TestPickMirrorBox(t *testing.T) {
	home1 := kmaws.SandboxRecord{SandboxID: "sb-1", Alias: "one", Status: "running"}
	home2 := kmaws.SandboxRecord{SandboxID: "sb-2", Status: "running"}
	linked := kmaws.SandboxRecord{SandboxID: "sb-3", Status: "running", LaunchAccount: "gpu"}
	stopped := kmaws.SandboxRecord{SandboxID: "sb-4", Status: "stopped"}
	cases := []struct {
		name string
		recs []kmaws.SandboxRecord
		on   string
		want string
		err  string
	}{
		{"on id", []kmaws.SandboxRecord{home1, home2}, "sb-2", "sb-2", ""},
		{"on alias", []kmaws.SandboxRecord{home1, home2}, "one", "sb-1", ""},
		{"single", []kmaws.SandboxRecord{home1, linked, stopped}, "", "sb-1", ""},
		{"none", []kmaws.SandboxRecord{stopped}, "", "", "no running"},
		{"two", []kmaws.SandboxRecord{home1, home2}, "", "", "sb-1 (one), sb-2"},
		{"linked only", []kmaws.SandboxRecord{linked}, "", "", "sb-3"},
		{"on linked", []kmaws.SandboxRecord{linked}, "sb-3", "", "linked account"},
		{"on missing", []kmaws.SandboxRecord{home1}, "zz", "", "not found"},
	}
	for _, c := range cases {
		got, err := pickMirrorBox(c.recs, c.on)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: err=%v", c.name, err)
			}
			continue
		}
		if err != nil || got.SandboxID != c.want {
			t.Errorf("%s: %v %v", c.name, got.SandboxID, err)
		}
	}
}

type mirrorFakeSSM struct {
	cmds   []string
	out    []string // stdout for successive commands
	n      int
	onGet  func()
	onSend func() // called on the first SendCommand (the launch)
}

func (f *mirrorFakeSSM) SendCommand(_ context.Context, in *ssm.SendCommandInput, _ ...func(*ssm.Options)) (*ssm.SendCommandOutput, error) {
	f.cmds = append(f.cmds, in.Parameters["commands"][0])
	if f.onSend != nil && len(f.cmds) == 1 {
		f.onSend()
	}
	return &ssm.SendCommandOutput{Command: &ssmtypes.Command{CommandId: awssdk.String("c")}}, nil
}
func (f *mirrorFakeSSM) GetCommandInvocation(_ context.Context, _ *ssm.GetCommandInvocationInput, _ ...func(*ssm.Options)) (*ssm.GetCommandInvocationOutput, error) {
	o := f.out[f.n]
	f.n++
	if f.onGet != nil && f.n == 1 {
		f.onGet()
	}
	return &ssm.GetCommandInvocationOutput{Status: ssmtypes.CommandInvocationStatusSuccess, StandardOutputContent: awssdk.String(o)}, nil
}

func TestRunMirrorOnBox(t *testing.T) {
	old := mirrorPollInterval
	mirrorPollInterval = 0
	defer func() { mirrorPollInterval = old }()
	f := &mirrorFakeSSM{out: []string{"DIR:/tmp/km-mirror.AbCd1234\n", "PROG:1/2 a\n", "PROG:2/2 b\nRC:0\n", ""}}
	var w bytes.Buffer
	if err := runMirrorOnBox(context.Background(), f, "i-1", "echo hi", &w); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.String(), "1/2 a") || !strings.Contains(w.String(), "2/2 b") {
		t.Fatalf("progress=%q", w.String())
	}
	if !strings.Contains(f.cmds[0], "mktemp -d /tmp/km-mirror.") || !strings.Contains(f.cmds[0], "setsid") || strings.Contains(f.cmds[1], "ls ") || !strings.Contains(f.cmds[1], "/tmp/km-mirror.AbCd1234") {
		t.Fatal(f.cmds[0])
	}
	if last := f.cmds[len(f.cmds)-1]; !strings.Contains(last, "rm -rf -- /tmp/km-mirror.AbCd1234") {
		t.Fatalf("no cleanup: %s", last)
	}
	f = &mirrorFakeSSM{out: []string{"DIR:/tmp/km-mirror.AbCd1234\n", "RC:1\nLOG:mirror failed: w.bin: upload\n", ""}}
	err := runMirrorOnBox(context.Background(), f, "i-1", "echo hi", &w)
	if err == nil || !strings.Contains(err.Error(), "w.bin") {
		t.Fatalf("err=%v", err)
	}
	f = &mirrorFakeSSM{out: []string{"DIR:/tmp/km-mirror.AbCd1234\n", "RC:3\nLOG:this box has no Hugging Face CLI (/data/heretic/hfcli); use a gpu-heretic box\n", ""}}
	err = runMirrorOnBox(context.Background(), f, "i-1", "echo hi", &w)
	if err == nil || !strings.Contains(err.Error(), "use a gpu-heretic box") {
		t.Fatalf("err=%v", err)
	}
}

func TestRunMirror_CancelKillsJobAndDoesNotRemoveDir(t *testing.T) {
	old := mirrorPollInterval
	mirrorPollInterval = time.Hour
	defer func() { mirrorPollInterval = old }()
	ctx, cancel := context.WithCancel(context.Background())
	f := &mirrorFakeSSM{out: []string{"DIR:/tmp/km-mirror.AbCd1234\n", ""}, onGet: cancel}
	err := runMirrorOnBox(ctx, f, "i-1", "echo hi", io.Discard)
	var mi *mirrorInterruptedError
	if !errors.As(err, &mi) || !mi.stopped || !strings.Contains(err.Error(), "the box job was stopped; re-run km models add to resume") {
		t.Fatalf("want stopped interrupt error, got %v", err)
	}
	last := f.cmds[len(f.cmds)-1]
	if !strings.Contains(last, "kill -TERM") || !strings.Contains(last, "/pid") {
		t.Fatalf("no kill: %s", last)
	}
	// the dir is removed only after the job is confirmed gone, never unconditionally
	if !strings.Contains(last, "kill -0") || strings.HasPrefix(last, "bash -c 'rm -rf") {
		t.Fatalf("unconditional rm: %s", last)
	}
	if !strings.Contains(f.cmds[0], `trap "rm -rf`) {
		t.Fatalf("job has no self-cleanup trap: %s", f.cmds[0])
	}
}

// The kill reports the job survived: say so rather than claiming it stopped.
func TestRunMirror_CancelReportsJobStillRunning(t *testing.T) {
	old := mirrorPollInterval
	mirrorPollInterval = time.Hour
	defer func() { mirrorPollInterval = old }()
	ctx, cancel := context.WithCancel(context.Background())
	f := &mirrorFakeSSM{out: []string{"DIR:/tmp/km-mirror.AbCd1234\n", "still running\n"}, onGet: cancel}
	err := runMirrorOnBox(ctx, f, "i-1", "echo hi", io.Discard)
	var mi *mirrorInterruptedError
	if !errors.As(err, &mi) || mi.stopped || !strings.Contains(err.Error(), "/tmp/km-mirror.AbCd1234") || !strings.Contains(err.Error(), "re-run km models add") {
		t.Fatalf("err=%v", err)
	}
}

// SIGINT cancels the add flow's context (instead of killing km outright).
func TestModelsSignalContext_SIGINTCancels(t *testing.T) {
	ctx, stop := modelsSignalContext(context.Background())
	defer stop()
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Signal(os.Interrupt); err != nil {
		t.Skipf("cannot signal self: %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGINT did not cancel the context")
	}
}

// Ctrl-C while the launch is in flight: the job may already be running, so the
// launch still completes, its run dir arms the kill, and the kill is sent.
func TestRunMirror_CancelDuringLaunchStillKillsJob(t *testing.T) {
	old := mirrorPollInterval
	mirrorPollInterval = time.Hour
	defer func() { mirrorPollInterval = old }()
	ctx, cancel := context.WithCancel(context.Background())
	f := &mirrorFakeSSM{out: []string{"DIR:/tmp/km-mirror.AbCd1234\n", ""}, onSend: cancel}
	err := runMirrorOnBox(ctx, f, "i-1", "echo hi", io.Discard)
	var mi *mirrorInterruptedError
	if !errors.As(err, &mi) || !mi.stopped {
		t.Fatalf("want stopped interrupt error, got %v", err)
	}
	if len(f.cmds) != 2 || !strings.Contains(f.cmds[1], "kill -TERM") || !strings.Contains(f.cmds[1], "/tmp/km-mirror.AbCd1234") {
		t.Fatalf("no kill for the launched job: %v", f.cmds)
	}
}
