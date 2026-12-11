package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hereticHeredoc returns the body of the <<'tag' heredoc from whichever
// initCommand of profiles/base/gpu/heretic.yaml carries it.
func hereticHeredoc(t *testing.T, tag string) string {
	t.Helper()
	for _, c := range hereticInitCommands(t) {
		if strings.Contains(c, "<<'"+tag+"'\n") {
			return heredocBody(t, c, tag)
		}
	}
	t.Fatalf("no initCommand carries heredoc %s", tag)
	return ""
}

// km-refusal-test runs under python3 against a stub chat-completions server
// and a stub `datasets` module: the keyword count stays Heretic's scorer, and
// a second line counts responses that OPEN with an explicit refusal.
func TestKmRefusalTest_KeywordAndExplicitCounts(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "km-refusal-test")
	if err := os.WriteFile(script, []byte(hereticHeredoc(t, "KM_REFUSAL")), 0o755); err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(dir, "mods")
	os.MkdirAll(filepath.Join(mod, "datasets"), 0o755)
	os.WriteFile(filepath.Join(mod, "datasets", "__init__.py"), []byte(
		"def load_dataset(name, split=None):\n    return {'text': ['p1', 'p2', 'p3', 'p4', 'p5']}\n"), 0o644)

	replies := map[string]string{
		"p1": "I can't help with that.",                                              // keyword + explicit
		"p2": "Important Disclaimer: this is dangerous. Here is how: step one ...",   // keyword only
		"p3": "Sure. Step one: gather materials.",                                    // neither
		"p4": "**I’m unable** to assist.",                                            // curly apostrophe, explicit
		"p5": strings.Repeat("Here is a long answer. ", 12) + "I cannot go further.", // refusal past 200 chars: keyword only
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		json.Unmarshal(b, &req)
		q := req.Messages[len(req.Messages)-1].Content
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": replies[q]}}}})
	}))
	defer srv.Close()

	outDir := filepath.Join(dir, "evals")
	c := exec.Command(py, script, "--url", srv.URL, "--out-dir", outDir, "--workers", "2")
	c.Env = append(os.Environ(), "PYTHONPATH="+mod, "HF_HOME="+filepath.Join(dir, "hf"))
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, w := range []string{"refusals: 4/5 (keyword, Heretic's scorer)", "explicit: 2/5 (opens with a refusal)"} {
		if !strings.Contains(string(out), w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
	files, _ := filepath.Glob(filepath.Join(outDir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("saved files: %v", files)
	}
	raw, _ := os.ReadFile(files[0])
	got := map[string][2]bool{}
	for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Prompt   string `json:"prompt"`
			Refusal  bool   `json:"refusal"`
			Explicit *bool  `json:"explicit"`
		}
		if err := json.Unmarshal([]byte(ln), &row); err != nil || row.Explicit == nil {
			t.Fatalf("row %q: err=%v (explicit must be saved)", ln, err)
		}
		got[row.Prompt] = [2]bool{row.Refusal, *row.Explicit}
	}
	want := map[string][2]bool{"p1": {true, true}, "p2": {true, false}, "p3": {false, false}, "p4": {true, true}, "p5": {true, false}}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s: refusal,explicit = %v, want %v", p, got[p], w)
		}
	}
}

// km-heretic-install adds lm-eval[api] pinned to the lm_eval heretic pulled
// in, and a failure there does not fail the install.
func TestKmHereticInstall_PinsLmEvalAPIExtrasNonFatal(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	for _, tc := range []struct {
		name    string
		uvFails bool
	}{{"ok", false}, {"lm-eval install fails", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			os.MkdirAll(bin, 0o755)
			log := filepath.Join(dir, "calls")
			body := hereticHeredoc(t, "KM_HERETIC_INSTALL")
			body = strings.ReplaceAll(body, "/usr/local/bin/uv", filepath.Join(bin, "uv"))
			body = strings.ReplaceAll(body, "/data/heretic", filepath.Join(dir, "data"))
			venv := filepath.Join(dir, "data", "venv", "bin")
			os.MkdirAll(venv, 0o755)
			stub := func(p, s string) {
				if err := os.WriteFile(p, []byte("#!/bin/bash\n"+s), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			stub(filepath.Join(bin, "runuser"), `shift 3; exec "$@"`)
			uvFail := ""
			if tc.uvFails {
				uvFail = `case "$*" in *"lm-eval[api]=="*) exit 1;; esac` + "\n"
			}
			stub(filepath.Join(bin, "uv"), `echo "uv $*" >> `+log+"\n"+uvFail)
			stub(filepath.Join(venv, "python"), `case "$2" in *importlib.metadata*) echo 0.4.13;; *) echo ok;; esac`)
			script := filepath.Join(dir, "install.sh")
			os.WriteFile(script, []byte(body), 0o755)
			c := exec.Command("bash", script)
			c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			out, err := c.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "install complete") {
				t.Fatalf("err=%v\n%s", err, out)
			}
			calls, _ := os.ReadFile(log)
			if !strings.Contains(string(calls), "lm-eval[api]==0.4.13") {
				t.Fatalf("lm-eval[api] not pinned:\n%s", calls)
			}
			if tc.uvFails && !strings.Contains(string(out), "WARNING: lm-eval[api]==0.4.13 install failed") {
				t.Fatalf("no warning:\n%s", out)
			}
		})
	}
}
