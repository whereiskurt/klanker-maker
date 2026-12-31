package modellib

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// SourceETagKey is the user-metadata key a replicated object carries: the
// ETag its source had when it was copied. A copy's own ETag differs from its
// source's (multipart copies especially), so this is what lets a re-run tell
// "already copied from these exact bytes" from "source was overwritten since".
const SourceETagKey = "km-source-etag"

// ReplicateResult counts what one Replicate call did.
type ReplicateResult struct {
	Copied, Skipped int
	Bytes           int64 // bytes of the files actually copied
}

// Replicate copies one revision's files from src to dst, then writes the
// manifest and, when setCurrent, the current pointer. dst.S3 must be a client
// for dst's region; S3 copies server-side, including across regions.
//
// It is resumable: a file already at dst with the manifest's size and a
// km-source-etag equal to the source's current ETag is skipped. The manifest
// and pointer are written only after every file they name is in place, so an
// interrupted run leaves no revision that looks complete but is not.
func Replicate(ctx context.Context, src, dst *Store, slug, commit string, setCurrent bool, onFile func(n, total int, path string, skipped bool)) (ReplicateResult, error) {
	var res ReplicateResult
	m, err := src.Manifest(ctx, slug, commit)
	if err != nil {
		return res, fmt.Errorf("read source manifest %s@%s: %w", slug, commit, err)
	}
	for i, f := range m.Files {
		srcKey, dstKey := src.ModelKey(slug, commit, f.Path), dst.ModelKey(slug, commit, f.Path)
		sh, err := src.S3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(src.Bucket), Key: aws.String(srcKey)})
		if err != nil {
			return res, fmt.Errorf("head source %s: %w", f.Path, err)
		}
		if got := aws.ToInt64(sh.ContentLength); got != f.Size {
			return res, fmt.Errorf("%s: source has %d bytes, manifest says %d", f.Path, got, f.Size)
		}
		// requireETag keeps the copy bound to the bytes just inspected; an
		// empty ETag would turn CopySourceIfMatch off.
		etag, err := requireETag(f.Path, aws.ToString(sh.ETag))
		if err != nil {
			return res, err
		}
		dh, err := dst.S3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(dst.Bucket), Key: aws.String(dstKey)})
		switch {
		case err == nil:
			if aws.ToInt64(dh.ContentLength) == f.Size && dh.Metadata[SourceETagKey] == *etag {
				res.Skipped++
				if onFile != nil {
					onFile(i+1, len(m.Files), f.Path, true)
				}
				continue
			}
		case !isNotFound(err):
			return res, fmt.Errorf("head destination %s: %w", f.Path, err)
		}
		meta := map[string]string{SourceETagKey: *etag}
		if f.Size > CopyPartSize {
			err = src.multipartCopy(ctx, dst, src.Bucket, srcKey, dstKey, f.Size, etag, meta)
		} else {
			_, err = dst.S3.CopyObject(ctx, &s3.CopyObjectInput{
				Bucket: aws.String(dst.Bucket), Key: aws.String(dstKey),
				CopySource: aws.String(copySource(src.Bucket, srcKey)), CopySourceIfMatch: etag,
				MetadataDirective: types.MetadataDirectiveReplace, Metadata: meta,
			})
		}
		if err != nil {
			return res, fmt.Errorf("copy %s: %w", f.Path, err)
		}
		res.Copied++
		res.Bytes += f.Size
		if onFile != nil {
			onFile(i+1, len(m.Files), f.Path, false)
		}
	}
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return res, err
	}
	if err := dst.putText(ctx, dst.manifestKey(slug, commit), mb); err != nil {
		return res, fmt.Errorf("put manifest: %w", err)
	}
	if setCurrent {
		if err := dst.putText(ctx, dst.currentKey(slug), []byte(commit)); err != nil {
			return res, fmt.Errorf("put current: %w", err)
		}
	}
	return res, nil
}

// Extras lists what regional holds that primary does not: whole models absent
// from primary, and revisions of shared models absent from primary. Entry.Current
// is regional's pointer; Commits holds only the extra revisions.
func Extras(ctx context.Context, primary, regional *Store) ([]Entry, error) {
	pe, err := primary.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list primary: %w", err)
	}
	re, err := regional.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list regional: %w", err)
	}
	have := map[string]map[string]bool{}
	for _, e := range pe {
		c := map[string]bool{}
		for _, k := range e.Commits {
			c[k] = true
		}
		have[e.Slug] = c
	}
	var out []Entry
	for _, e := range re {
		var extra []string
		for _, k := range e.Commits {
			if !have[e.Slug][k] {
				extra = append(extra, k)
			}
		}
		if len(extra) > 0 {
			out = append(out, Entry{Slug: e.Slug, Current: e.Current, Commits: extra})
		}
	}
	return out, nil
}
