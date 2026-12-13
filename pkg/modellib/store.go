package modellib

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/hfhub"
)

// S3API is the subset of the S3 client the store uses.
type S3API interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	CopyObject(ctx context.Context, in *s3.CopyObjectInput, opts ...func(*s3.Options)) (*s3.CopyObjectOutput, error)
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	CreateMultipartUpload(ctx context.Context, in *s3.CreateMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	UploadPartCopy(ctx context.Context, in *s3.UploadPartCopyInput, opts ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error)
	CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

// CopyPartSize is the byte range of each UploadPartCopy part (512 MiB; S3
// allows 5 MiB-5 GiB per part and at most 10,000 parts).
const CopyPartSize int64 = 512 * 1024 * 1024

// Store is the model library in one bucket.
type Store struct {
	S3     S3API
	Bucket string
	// OnPromoted, when set, is called by Promote after each staged file is
	// copied to models/: n of total, the file's path and size.
	OnPromoted func(n, total int, path string, size int64)
}

// Entry is one model in the library.
type Entry struct {
	Slug    string
	Current string   // commit sha, "" if none
	Commits []string // sorted
}

func (s *Store) IncomingKey(slug, commit, path string) string {
	return kmaws.ModelLibraryIncomingPrefix + slug + "/" + commit + "/" + path
}

func (s *Store) ModelKey(slug, commit, path string) string {
	return kmaws.ModelLibraryModelsPrefix + slug + "/" + commit + "/" + path
}

func (s *Store) currentKey(slug string) string {
	return kmaws.ModelLibraryModelsPrefix + slug + "/" + kmaws.ModelLibraryCurrentFile
}

func (s *Store) manifestKey(slug, commit string) string {
	return s.ModelKey(slug, commit, kmaws.ModelLibraryManifestFile)
}

// copySource is "bucket/key" with each key segment URL-encoded, as S3 requires.
func copySource(bucket, key string) string {
	segs := strings.Split(key, "/")
	for i, g := range segs {
		segs[i] = url.PathEscape(g)
	}
	return bucket + "/" + strings.Join(segs, "/")
}

// requireETag binds a copy to the verified bytes. An empty ETag would make
// CopySourceIfMatch unset, i.e. an unconditional copy of whatever is staged at
// copy time, so it is an error, never a fallback.
func requireETag(path, e string) (*string, error) {
	if e == "" {
		return nil, fmt.Errorf("%s: staged object has no ETag; refusing an unconditional copy", path)
	}
	return aws.String(e), nil
}

func isNotFound(err error) bool {
	var nf *types.NotFound
	var nk *types.NoSuchKey
	if errors.As(err, &nf) || errors.As(err, &nk) {
		return true
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NotFound", "NoSuchKey", "404":
			return true
		}
	}
	return false
}

// VerifyIncoming checks every LFS file of snap staged under
// incoming/<slug>/<commit>/. Absent objects are returned in missing (not an
// error). Files up to SinglePartLimit are compared by S3's stored full-object
// SHA-256 (a composite "xxxx-N" value never matches); larger ones by size only.
// Non-LFS files are written final by the laptop (PutSmallFile) and skipped.
func (s *Store) VerifyIncoming(ctx context.Context, slug string, snap hfhub.Snapshot) (missing []string, err error) {
	missing, _, err = s.verify(ctx, slug, snap)
	return missing, err
}

// RepairIncoming is VerifyIncoming for the add flow: a staged object whose
// checksum or size does not match is DELETED and reported as missing (and in
// removed), so the next mirror re-uploads it instead of wedging every retry.
// Promote's own verification stays fatal on a mismatch.
func (s *Store) RepairIncoming(ctx context.Context, slug string, snap hfhub.Snapshot) (missing, removed []string, err error) {
	missing, mismatched, _, err := s.check(ctx, slug, snap)
	if err != nil {
		return missing, nil, err
	}
	for _, mm := range mismatched {
		if _, derr := s.S3.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(s.Bucket), Key: aws.String(s.IncomingKey(slug, snap.Commit, mm.path)),
		}); derr != nil {
			return missing, removed, fmt.Errorf("delete bad staged %s (%s): %w", mm.path, mm.reason, derr)
		}
		removed = append(removed, mm.path+": "+mm.reason)
		missing = append(missing, mm.path)
	}
	return missing, removed, nil
}

// mismatch is one staged object whose bytes do not match the snapshot.
type mismatch struct{ path, reason string }

// verify is VerifyIncoming that also returns each verified object's ETag, so
// the copy can be bound to exactly the bytes that were verified. Any mismatch
// is fatal.
func (s *Store) verify(ctx context.Context, slug string, snap hfhub.Snapshot) (missing []string, etags map[string]string, err error) {
	missing, mismatched, etags, err := s.check(ctx, slug, snap)
	if err != nil {
		return missing, nil, err
	}
	if len(mismatched) > 0 {
		return missing, nil, fmt.Errorf("%s: %s", mismatched[0].path, mismatched[0].reason)
	}
	return missing, etags, nil
}

// check heads every LFS file of snap under incoming/ and sorts them into
// missing, mismatched, and verified (with ETag). err is for real failures only.
func (s *Store) check(ctx context.Context, slug string, snap hfhub.Snapshot) (missing []string, mismatched []mismatch, etags map[string]string, err error) {
	etags = map[string]string{}
	for _, f := range snap.Files {
		if !f.LFS {
			continue
		}
		key := s.IncomingKey(slug, snap.Commit, f.Path)
		out, herr := s.S3.HeadObject(ctx, &s3.HeadObjectInput{
			Bucket: aws.String(s.Bucket), Key: aws.String(key), ChecksumMode: types.ChecksumModeEnabled,
		})
		if herr != nil {
			if isNotFound(herr) {
				missing = append(missing, f.Path)
				continue
			}
			return missing, mismatched, nil, fmt.Errorf("head %s: %w", key, herr)
		}
		if f.Size <= SinglePartLimit {
			want, derr := hex.DecodeString(f.SHA256)
			if derr != nil {
				return missing, mismatched, nil, fmt.Errorf("%s: bad sha256: %w", f.Path, derr)
			}
			got := aws.ToString(out.ChecksumSHA256)
			if got != base64.StdEncoding.EncodeToString(want) {
				mismatched = append(mismatched, mismatch{f.Path, fmt.Sprintf("checksum mismatch (S3 has %q, expected sha256 %s)", got, f.SHA256)})
				continue
			}
		} else if got := aws.ToInt64(out.ContentLength); got != f.Size {
			mismatched = append(mismatched, mismatch{f.Path, fmt.Sprintf("size mismatch (S3 has %d, expected %d)", got, f.Size)})
			continue
		}
		etags[f.Path] = aws.ToString(out.ETag)
	}
	return missing, mismatched, etags, nil
}

// PutSmallFile writes a small non-LFS file (hashed by the laptop) straight to
// its final models/<slug>/<commit>/<path> key, never the box-writable incoming/
// prefix, so the box cannot swap it before promotion.
func (s *Store) PutSmallFile(ctx context.Context, slug, commit, path string, body []byte) error {
	_, err := s.S3.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.Bucket), Key: aws.String(s.ModelKey(slug, commit, path)),
		Body: bytes.NewReader(body), ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
	})
	if err != nil {
		return fmt.Errorf("put %s: %w", path, err)
	}
	return nil
}

func (s *Store) putText(ctx context.Context, key string, b []byte) error {
	_, err := s.S3.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.Bucket), Key: aws.String(key), Body: bytes.NewReader(b),
	})
	return err
}

func (s *Store) getText(ctx context.Context, key string) ([]byte, error) {
	out, err := s.S3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

// Promote copies every manifest file from incoming/ to models/, writes the
// manifest, sets `current` (when setCurrent, or when the model has none), and
// only then deletes the incoming/ objects. Any failure leaves incoming/ intact.
//
// Caller obligation (trust model): m must come from BuildManifest over an
// hfhub.Snapshot the caller itself resolved from Hugging Face, with
// smallSHA256 computed by the caller from small-file bytes it downloaded from
// Hugging Face and checked against File.GitSHA1. Never build m from sizes,
// hashes, or file lists a sandbox reported: Promote verifies incoming/ against
// m, so a box-supplied manifest would let the box vouch for its own bytes.
func (s *Store) Promote(ctx context.Context, slug string, m Manifest, setCurrent bool) (wroteCurrent bool, err error) {
	snap := hfhub.Snapshot{Repo: m.Repo, Commit: m.Commit}
	for _, f := range m.Files {
		if f.Verify != VerifyLaptop { // laptop files are already final in models/
			snap.Files = append(snap.Files, hfhub.File{Path: f.Path, Size: f.Size, LFS: true, SHA256: f.SHA256})
		}
	}
	missing, etags, err := s.verify(ctx, slug, snap)
	if err != nil {
		return false, fmt.Errorf("verify before promote: %w", err)
	}
	if len(missing) > 0 {
		return false, fmt.Errorf("verify before promote: not uploaded: %s", strings.Join(missing, ", "))
	}
	for i, f := range snap.Files {
		src, dst := s.IncomingKey(slug, m.Commit, f.Path), s.ModelKey(slug, m.Commit, f.Path)
		etag, err := requireETag(f.Path, etags[f.Path])
		if err != nil {
			return false, fmt.Errorf("verify before promote: %w", err)
		}
		if f.Size > SinglePartLimit {
			err = s.multipartCopy(ctx, s, s.Bucket, src, dst, f.Size, etag, nil)
		} else {
			_, err = s.S3.CopyObject(ctx, &s3.CopyObjectInput{
				Bucket: aws.String(s.Bucket), Key: aws.String(dst),
				CopySource: aws.String(copySource(s.Bucket, src)), CopySourceIfMatch: etag,
			})
		}
		if err != nil {
			return false, fmt.Errorf("copy %s: %w", f.Path, err)
		}
		if s.OnPromoted != nil {
			s.OnPromoted(i+1, len(snap.Files), f.Path, f.Size)
		}
	}
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return false, err
	}
	if err := s.putText(ctx, s.manifestKey(slug, m.Commit), mb); err != nil {
		return false, fmt.Errorf("put manifest: %w", err)
	}
	if !setCurrent {
		cur, cerr := s.Current(ctx, slug)
		if cerr != nil {
			return false, cerr
		}
		setCurrent = cur == ""
	}
	if setCurrent {
		if err := s.putText(ctx, s.currentKey(slug), []byte(m.Commit)); err != nil {
			return false, fmt.Errorf("put current: %w", err)
		}
		wroteCurrent = true
	}
	for _, f := range snap.Files {
		if _, err := s.S3.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(s.Bucket), Key: aws.String(s.IncomingKey(slug, m.Commit, f.Path)),
		}); err != nil {
			return wroteCurrent, fmt.Errorf("delete incoming %s: %w", f.Path, err)
		}
	}
	return wroteCurrent, nil
}

// Current returns the model's current commit, or "" when none is set.
func (s *Store) Current(ctx context.Context, slug string) (string, error) {
	b, err := s.getText(ctx, s.currentKey(slug))
	if err != nil {
		if isNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// SetCurrent points current at commit; the commit must have a manifest.
func (s *Store) SetCurrent(ctx context.Context, slug, commit string) error {
	if _, err := s.S3.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.Bucket), Key: aws.String(s.manifestKey(slug, commit)),
	}); err != nil {
		if isNotFound(err) {
			return fmt.Errorf("model %s has no revision %s", slug, commit)
		}
		return err
	}
	return s.putText(ctx, s.currentKey(slug), []byte(commit))
}

// Revisions returns the commits of slug that carry a manifest, sorted.
func (s *Store) Revisions(ctx context.Context, slug string) ([]string, error) {
	keys, err := s.listKeys(ctx, kmaws.ModelLibraryModelsPrefix+slug+"/")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, k := range keys {
		parts := strings.SplitN(strings.TrimPrefix(k, kmaws.ModelLibraryModelsPrefix+slug+"/"), "/", 2)
		if len(parts) == 2 && parts[1] == kmaws.ModelLibraryManifestFile {
			out = append(out, parts[0])
		}
	}
	sort.Strings(out)
	return out, nil
}

// Manifest reads a revision's manifest.
func (s *Store) Manifest(ctx context.Context, slug, commit string) (Manifest, error) {
	var m Manifest
	b, err := s.getText(ctx, s.manifestKey(slug, commit))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

func (s *Store) listKeys(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	var tok *string
	for {
		out, err := s.S3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: aws.String(s.Bucket), Prefix: aws.String(prefix), ContinuationToken: tok,
		})
		if err != nil {
			return nil, err
		}
		for _, o := range out.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			return keys, nil
		}
		tok = out.NextContinuationToken
	}
}

// List returns every model in the library with its revisions and current.
func (s *Store) List(ctx context.Context) ([]Entry, error) {
	keys, err := s.listKeys(ctx, kmaws.ModelLibraryModelsPrefix)
	if err != nil {
		return nil, err
	}
	by := map[string]*Entry{}
	for _, k := range keys {
		rest := strings.TrimPrefix(k, kmaws.ModelLibraryModelsPrefix)
		parts := strings.SplitN(rest, "/", 3)
		if len(parts) < 2 {
			continue
		}
		e := by[parts[0]]
		if e == nil {
			e = &Entry{Slug: parts[0]}
			by[parts[0]] = e
		}
		if len(parts) == 3 && parts[2] == kmaws.ModelLibraryManifestFile {
			e.Commits = append(e.Commits, parts[1])
		}
	}
	var out []Entry
	for _, e := range by {
		sort.Strings(e.Commits)
		if e.Current, err = s.Current(ctx, e.Slug); err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out, nil
}

// Remove deletes one revision, or the whole model when commit is "". Removing
// the current revision also clears `current`.
func (s *Store) Remove(ctx context.Context, slug, commit string) error {
	prefix := kmaws.ModelLibraryModelsPrefix + slug + "/"
	if commit != "" {
		prefix += commit + "/"
		cur, err := s.Current(ctx, slug)
		if err != nil {
			return err
		}
		if cur == commit {
			if _, err := s.S3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(s.currentKey(slug))}); err != nil {
				return err
			}
		}
	}
	keys, err := s.listKeys(ctx, prefix)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := s.S3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(k)}); err != nil {
			return fmt.Errorf("delete %s: %w", k, err)
		}
	}
	return nil
}

// CopyPartConcurrency bounds the UploadPartCopy calls in flight for one file.
// Sequential parts took ~3 minutes per 9.8 GB shard live; S3 server-side copy
// scales with parallel parts.
const CopyPartConcurrency = 8

// multipartCopy copies a >5 GB object with UploadPartCopy over CopyPartSize
// byte ranges, up to CopyPartConcurrency parts at a time. Every part carries
// CopySourceIfMatch, so the whole object is bound to the verified bytes; the
// completed parts are handed to CompleteMultipartUpload in part-number order.
// dst may be a different Store (another bucket, possibly another region); meta,
// when non-nil, is stored as user metadata on the new object. Any failure cancels the remaining parts and aborts the upload.
func (s *Store) multipartCopy(ctx context.Context, dst *Store, srcBucket, srcKey, dstKey string, size int64, etag *string, meta map[string]string) error {
	cu, err := dst.S3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(dst.Bucket), Key: aws.String(dstKey), Metadata: meta,
	})
	if err != nil {
		return err
	}
	abort := func() {
		actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer acancel()
		_, _ = dst.S3.AbortMultipartUpload(actx, &s3.AbortMultipartUploadInput{
			Bucket: aws.String(dst.Bucket), Key: aws.String(dstKey), UploadId: cu.UploadId,
		})
	}
	nparts := int((size + CopyPartSize - 1) / CopyPartSize)
	parts := make([]types.CompletedPart, nparts)
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	fail := func(e error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		mu.Unlock()
		cancel()
	}
	jobs := make(chan int)
	workers := CopyPartConcurrency
	if workers > nparts {
		workers = nparts
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if pctx.Err() != nil {
					continue
				}
				n := int32(i + 1)
				off := int64(i) * CopyPartSize
				end := off + CopyPartSize - 1
				if end > size-1 {
					end = size - 1
				}
				out, err := dst.S3.UploadPartCopy(pctx, &s3.UploadPartCopyInput{
					Bucket: aws.String(dst.Bucket), Key: aws.String(dstKey), UploadId: cu.UploadId,
					PartNumber: aws.Int32(n), CopySource: aws.String(copySource(srcBucket, srcKey)), CopySourceIfMatch: etag,
					CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", off, end)),
				})
				if err != nil {
					fail(fmt.Errorf("part %d: %w", n, err))
					continue
				}
				if out.CopyPartResult == nil {
					fail(fmt.Errorf("part %d: empty copy result", n))
					continue
				}
				parts[i] = types.CompletedPart{PartNumber: aws.Int32(n), ETag: out.CopyPartResult.ETag}
			}
		}()
	}
	for i := 0; i < nparts; i++ {
		if pctx.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if firstErr == nil && ctx.Err() != nil {
		firstErr = ctx.Err()
	}
	if firstErr != nil {
		abort()
		return firstErr
	}
	if _, err := dst.S3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(dst.Bucket), Key: aws.String(dstKey), UploadId: cu.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		abort()
		return err
	}
	return nil
}
