// Package hfhub resolves Hugging Face repositories to pinned, checksummed file lists.
package hfhub

import (
	"context"
	"crypto/sha1" //nolint:gosec // git blob ids are SHA-1 by definition
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// File is one mirrored file of a snapshot.
type File struct {
	Path    string
	Size    int64
	LFS     bool
	SHA256  string // LFS only
	GitSHA1 string // non-LFS: git blob oid
}

// Snapshot is a repo pinned to one commit, after the mirror filter.
type Snapshot struct {
	Repo, Commit string
	Gated        bool
	Files        []File
}

// Client talks to the Hugging Face Hub.
type Client struct {
	BaseURL string // default https://huggingface.co
	Token   string
	HTTP    *http.Client
}

var includeGlobs = []string{"*.safetensors", "*.json", "*.jinja", "*.txt", "*.model", "tokenizer*"}
var excludeGlobs = []string{"*.gguf", "*.bin", "*.pth"}

// Include reports whether a repo path belongs in the mirror.
func Include(p string) bool {
	if strings.HasPrefix(p, "original/") {
		return false
	}
	base := path.Base(p)
	for _, g := range excludeGlobs {
		if ok, _ := path.Match(g, base); ok {
			return false
		}
	}
	for _, g := range includeGlobs {
		if ok, _ := path.Match(g, base); ok {
			return true
		}
	}
	return false
}

// GitBlobSHA1 returns the git blob object id of content.
func GitBlobSHA1(content []byte) string {
	h := sha1.New() //nolint:gosec
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

func (c *Client) base() string {
	if c.BaseURL == "" {
		return "https://huggingface.co"
	}
	return strings.TrimRight(c.BaseURL, "/")
}

func (c *Client) do(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	return hc.Do(req)
}

type revisionResp struct {
	SHA      string          `json:"sha"`
	Gated    json.RawMessage `json:"gated"`
	Siblings []struct {
		Rfilename string `json:"rfilename"`
		Size      int64  `json:"size"`
		BlobID    string `json:"blobId"`
		LFS       *struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"lfs"`
	} `json:"siblings"`
}

// Resolve pins repo@revision to a commit and returns the filtered file list.
func (c *Client) Resolve(ctx context.Context, repo, revision string) (Snapshot, error) {
	if revision == "" {
		revision = "main"
	}
	u := fmt.Sprintf("%s/api/models/%s/revision/%s?blobs=true", c.base(), repo, url.PathEscape(revision))
	resp, err := c.do(ctx, u)
	if err != nil {
		return Snapshot{}, fmt.Errorf("hfhub: resolve %s: %w", repo, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return Snapshot{}, gatedErr(repo, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return Snapshot{}, fmt.Errorf("hfhub: resolve %s@%s: HTTP %d: %s", repo, revision, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var r revisionResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return Snapshot{}, fmt.Errorf("hfhub: decode %s: %w", repo, err)
	}
	if r.SHA == "" {
		return Snapshot{}, fmt.Errorf("hfhub: %s@%s: response has no commit sha", repo, revision)
	}
	snap := Snapshot{Repo: repo, Commit: r.SHA}
	if g := strings.TrimSpace(string(r.Gated)); g != "" && g != "false" && g != "null" {
		snap.Gated = true
		if b, err := strconv.ParseBool(g); err == nil {
			snap.Gated = b
		}
	}
	hasST := false
	for _, s := range r.Siblings {
		if err := validPath(s.Rfilename); err != nil {
			return Snapshot{}, fmt.Errorf("hfhub: %s@%s: hostile or malformed file name %q: %w", repo, revision, s.Rfilename, err)
		}
		if !Include(s.Rfilename) {
			continue
		}
		f := File{Path: s.Rfilename, Size: s.Size}
		if s.LFS != nil {
			f.LFS, f.SHA256 = true, s.LFS.SHA256
			if f.SHA256 == "" {
				return Snapshot{}, fmt.Errorf("hfhub: %s@%s: LFS file %q has no sha256", repo, revision, f.Path)
			}
			if s.LFS.Size > 0 {
				f.Size = s.LFS.Size
			}
		} else {
			f.GitSHA1 = s.BlobID
			if f.GitSHA1 == "" {
				return Snapshot{}, fmt.Errorf("hfhub: %s@%s: file %q has no blobId", repo, revision, f.Path)
			}
		}
		if strings.HasSuffix(f.Path, ".safetensors") {
			hasST = true
		}
		snap.Files = append(snap.Files, f)
	}
	if !hasST {
		return Snapshot{}, fmt.Errorf("hfhub: %s@%s has no .safetensors files after filtering; refusing to mirror", repo, revision)
	}
	return snap, nil
}

// FetchFile downloads one file at a pinned commit (intended for small files).
func (c *Client) FetchFile(ctx context.Context, repo, commit, p string) ([]byte, error) {
	if err := validPath(p); err != nil {
		return nil, fmt.Errorf("hfhub: fetch %s: bad path %q: %w", repo, p, err)
	}
	segs := strings.Split(p, "/")
	for i, sg := range segs {
		segs[i] = url.PathEscape(sg)
	}
	u := fmt.Sprintf("%s/%s/resolve/%s/%s", c.base(), repo, url.PathEscape(commit), strings.Join(segs, "/"))
	resp, err := c.do(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("hfhub: fetch %s/%s: %w", repo, p, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return io.ReadAll(resp.Body)
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, gatedErr(repo, resp.StatusCode)
	default:
		return nil, fmt.Errorf("hfhub: fetch %s/%s: HTTP %d", repo, p, resp.StatusCode)
	}
}

func gatedErr(repo string, code int) error {
	return fmt.Errorf("hfhub: %s is gated or private (HTTP %d); accept its terms at https://huggingface.co/%s, then set HF_TOKEN or pass --sops-file", repo, code, repo)
}

// validPath rejects names that could escape a local directory or S3 prefix.
func validPath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") || path.Clean(p) != p {
		return fmt.Errorf("not a clean relative path")
	}
	for _, sg := range strings.Split(p, "/") {
		if sg == ".." || sg == "." || sg == "" {
			return fmt.Errorf("illegal path segment")
		}
	}
	return nil
}
