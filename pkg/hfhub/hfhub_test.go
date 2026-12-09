package hfhub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

const fp8Repo = "orcarouter/Qwen3.8-27B-Uncensored-FP8"

func server(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/models/") && r.URL.Query().Get("blobs") == "true" {
			w.Write(body)
			return
		}
		http.Error(w, "Access denied: gated repo", http.StatusForbidden)
	}))
}

func TestResolve_PinsCommitAndSplitsLFS(t *testing.T) {
	body, err := os.ReadFile("testdata/revision_orcarouter_fp8.json")
	if err != nil {
		t.Fatal(err)
	}
	s := server(t, body)
	defer s.Close()
	snap, err := (&Client{BaseURL: s.URL}).Resolve(context.Background(), fp8Repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Commit != "a0029c62a38f371668d7a67b750929c02e1ae335" || !snap.Gated {
		t.Fatalf("commit/gated: %+v", snap)
	}
	shards, cfg := 0, false
	for _, f := range snap.Files {
		if strings.HasSuffix(f.Path, ".gguf") {
			t.Fatalf("gguf leaked: %s", f.Path)
		}
		if strings.HasSuffix(f.Path, ".safetensors") {
			shards++
			if !f.LFS || len(f.SHA256) != 64 || f.Size == 0 {
				t.Fatalf("bad shard %+v", f)
			}
		}
		if f.Path == "config.json" {
			cfg = true
			if f.LFS || len(f.GitSHA1) != 40 {
				t.Fatalf("bad config %+v", f)
			}
		}
	}
	if shards != 7 || !cfg {
		t.Fatalf("shards=%d cfg=%v", shards, cfg)
	}
}

func TestInclude(t *testing.T) {
	for p, want := range map[string]bool{
		"model-00001-of-00002.safetensors": true, "config.json": true, "chat_template.jinja": true,
		"merges.txt": true, "tokenizer.model": true, "tokenizer_config.json": true,
		"model.gguf": false, "pytorch_model.bin": false, "x.pth": false,
		"original/consolidated.safetensors": false, "original/params.json": false,
		"README.md": false, "LICENSE": false, ".gitattributes": false,
	} {
		if got := Include(p); got != want {
			t.Errorf("Include(%q)=%v want %v", p, got, want)
		}
	}
}

func TestResolve_NoSafetensorsIsError(t *testing.T) {
	s := server(t, []byte(`{"sha":"abc","gated":false,"siblings":[{"rfilename":"config.json","size":2,"blobId":"x"},{"rfilename":"m.gguf","size":9}]}`))
	defer s.Close()
	if _, err := (&Client{BaseURL: s.URL}).Resolve(context.Background(), "a/b", "main"); err == nil || !strings.Contains(err.Error(), "safetensors") {
		t.Fatalf("err=%v", err)
	}
}

func TestGitBlobSHA1(t *testing.T) {
	if got := GitBlobSHA1([]byte("hello\n")); got != "ce013625030ba8dba906f756967f9e9ca394464a" {
		t.Fatal(got)
	}
}

func TestFetchSmallFile_GatedWithoutTokenNamesFix(t *testing.T) {
	s := server(t, nil)
	defer s.Close()
	_, err := (&Client{BaseURL: s.URL}).FetchFile(context.Background(), "meta/gated", "abc", "config.json")
	if err == nil {
		t.Fatal("want error")
	}
	for _, w := range []string{"meta/gated", "https://huggingface.co/meta/gated", "set HF_TOKEN or pass --sops-file"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("missing %q in %v", w, err)
		}
	}
}

func TestFetchFile_SendsTokenAndReturnsBody(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/a/b/resolve/abc/config.json" {
			http.Error(w, "no", 403)
			return
		}
		w.Write([]byte("hello\n"))
	}))
	defer s.Close()
	b, err := (&Client{BaseURL: s.URL, Token: "tok"}).FetchFile(context.Background(), "a/b", "abc", "config.json")
	if err != nil || string(b) != "hello\n" {
		t.Fatal(b, err)
	}
}

func TestResolve_RejectsHostileAndIncompleteSiblings(t *testing.T) {
	cases := map[string]string{
		"traversal": `{"rfilename":"../../x.safetensors","size":1,"blobId":"a"}`,
		"abs":       `{"rfilename":"/etc/passwd.json","size":1,"blobId":"a"}`,
		"nested":    `{"rfilename":"a/../../b.json","size":1,"blobId":"a"}`,
		"backslash": `{"rfilename":"C:\\x.json","size":1,"blobId":"a"}`,
		"empty":     `{"rfilename":"","size":1,"blobId":"a"}`,
		"noblob":    `{"rfilename":"config.json","size":1}`,
		"nosha":     `{"rfilename":"w.safetensors","size":1,"blobId":"a","lfs":{"size":1}}`,
	}
	for name, sib := range cases {
		s := server(t, []byte(`{"sha":"abc","siblings":[{"rfilename":"ok.safetensors","size":1,"blobId":"a","lfs":{"sha256":"`+strings.Repeat("a", 64)+`","size":1}},`+sib+`]}`))
		_, err := (&Client{BaseURL: s.URL}).Resolve(context.Background(), "a/b", "main")
		s.Close()
		if err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestResolve_GatedMetadataGivesGuidance(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "gated", 401) }))
	defer s.Close()
	_, err := (&Client{BaseURL: s.URL}).Resolve(context.Background(), "m/g", "main")
	if err == nil || !strings.Contains(err.Error(), "set HF_TOKEN or pass --sops-file") || !strings.Contains(err.Error(), "https://huggingface.co/m/g") {
		t.Fatal(err)
	}
}

func TestFetchFile_EscapesSegmentsAndRejectsTraversal(t *testing.T) {
	var got string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.URL.EscapedPath(); w.Write([]byte("x")) }))
	defer s.Close()
	c := &Client{BaseURL: s.URL}
	if _, err := c.FetchFile(context.Background(), "a/b", "abc", "sub dir/a#b.json"); err != nil {
		t.Fatal(err)
	}
	if got != "/a/b/resolve/abc/sub%20dir/a%23b.json" {
		t.Fatal(got)
	}
	if _, err := c.FetchFile(context.Background(), "a/b", "abc", "../x.json"); err == nil {
		t.Fatal("want traversal error")
	}
}
