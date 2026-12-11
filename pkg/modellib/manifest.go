// Package modellib is the S3 model library: layout, verification of staged
// objects, promotion into models/, and the per-model "current" pointer.
package modellib

import (
	"time"

	"github.com/whereiskurt/klanker-maker/pkg/hfhub"
)

// SinglePartLimit is the largest object S3 stores with a full-object SHA-256
// (single PutObject / part limit). Larger objects are multipart and only carry
// a composite checksum, so they are verified by size here and hashed on the box.
const SinglePartLimit int64 = 5 * 1024 * 1024 * 1024

// Verify modes recorded per file in the manifest.
const (
	VerifyS3     = "s3"     // full-object SHA-256 checked by S3 at promotion
	VerifyServe  = "serve"  // size checked at promotion; box hashes at serve time
	VerifyLaptop = "laptop" // small non-LFS file hashed by the laptop that wrote it
)

// Manifest describes one archived model revision (km-manifest.json).
type Manifest struct {
	Repo       string         `json:"repo"`
	Commit     string         `json:"commit"`
	MirroredAt time.Time      `json:"mirroredAt"`
	Files      []ManifestFile `json:"files"`
}

// ManifestFile is one file of a revision.
type ManifestFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"` // hex
	Verify string `json:"verify"` // s3 | serve | laptop
}

// BuildManifest builds the manifest for a snapshot. LFS files take their
// sha256 from Hugging Face; non-LFS files (which HF identifies only by git
// sha1) take theirs from smallSHA256, keyed by path, supplied by the laptop
// that downloaded them. A non-LFS file absent from the map gets an empty hash.
func BuildManifest(snap hfhub.Snapshot, smallSHA256 map[string]string, now time.Time) Manifest {
	m := Manifest{Repo: snap.Repo, Commit: snap.Commit, MirroredAt: now.UTC()}
	for _, f := range snap.Files {
		mf := ManifestFile{Path: f.Path, Size: f.Size}
		switch {
		case !f.LFS:
			mf.SHA256, mf.Verify = smallSHA256[f.Path], VerifyLaptop
		case f.Size <= SinglePartLimit:
			mf.SHA256, mf.Verify = f.SHA256, VerifyS3
		default:
			mf.SHA256, mf.Verify = f.SHA256, VerifyServe
		}
		m.Files = append(m.Files, mf)
	}
	return m
}
