package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/hfhub"
	"github.com/whereiskurt/klanker-maker/pkg/modellib"
)

// mirrorPollInterval is the gap between progress polls (var so tests shrink it).
var mirrorPollInterval = 10 * time.Second

// shq single-quotes s for bash.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// skipSetFrom returns the LFS files NOT in missing: already verified in
// incoming/, so the box need not mirror them again.
func skipSetFrom(snap hfhub.Snapshot, missing []string) map[string]bool {
	miss := make(map[string]bool, len(missing))
	for _, m := range missing {
		miss[m] = true
	}
	skip := map[string]bool{}
	for _, f := range snap.Files {
		if f.LFS && !miss[f.Path] {
			skip[f.Path] = true
		}
	}
	return skip
}

// renderMirrorScript renders the bash that mirrors each LFS file (not in
// skip) from Hugging Face, by commit, to s3://bucket/incoming/slug/commit/.
// One file is on disk at a time. Files <= SinglePartLimit are uploaded with a
// single-part PUT carrying a full-object SHA-256; larger ones go multipart.
func renderMirrorScript(bucket, slug string, snap hfhub.Snapshot, skip map[string]bool) string {
	var todo []hfhub.File
	for _, f := range snap.Files {
		if f.LFS && !skip[f.Path] {
			todo = append(todo, f)
		}
	}
	var b strings.Builder
	b.WriteString("#!/bin/bash\nset -u\n")
	fmt.Fprintf(&b, "BUCKET=%s\nSLUG=%s\nREPO=%s\nCOMMIT=%s\n", shq(bucket), shq(slug), shq(snap.Repo), shq(snap.Commit))
	fmt.Fprintf(&b, "TOTAL=%d\n", len(todo))
	b.WriteString(`PROGRESS="${KM_MIRROR_PROGRESS:-/tmp/km-mirror-$SLUG.progress}"
TMP="${KM_MIRROR_TMP:-/data/heretic/mirror-tmp/$SLUG}"
HF=/data/heretic/hfcli/bin/hf
[ -x "$HF" ] || HF=hf
KMENV=/opt/km/bin/km-env
[ -x "$KMENV" ] || KMENV=km-env
PREFIX=()
if "$KMENV" list 2>/dev/null | grep -qw HF_TOKEN; then
  PREFIX=("$KMENV" exec --only HF_TOKEN --)
fi
mkdir -p "$TMP" || { echo "cannot create $TMP" >&2; exit 1; }
: > "$PROGRESS"
fail() { echo "mirror failed: $1: $2" >&2; exit 1; }
mirror_one() { # n path size sha256
  local n="$1" path="$2" size="$3" want="$4" file got key
  echo "$n/$TOTAL $path" > "$PROGRESS"
  file="$TMP/$path"
  key="incoming/$SLUG/$COMMIT/$path"
  "${PREFIX[@]}" "$HF" download "$REPO" "$path" --revision "$COMMIT" --local-dir "$TMP" || fail "$path" "download"
  [ -f "$file" ] || fail "$path" "downloaded file missing"
  got=$(sha256sum "$file" | awk '{print $1}')
  [ "$got" = "$want" ] || { rm -f "$file"; fail "$path" "sha256 mismatch (got $got want $want)"; }
  if [ "$size" -le ` + strconv.FormatInt(modellib.SinglePartLimit, 10) + ` ]; then
    aws s3api put-object --bucket "$BUCKET" --key "$key" --body "$file" --checksum-algorithm SHA256 >/dev/null || { rm -f "$file"; fail "$path" "upload"; }
  else
    aws s3 cp "$file" "s3://$BUCKET/$key" --checksum-algorithm SHA256 || { rm -f "$file"; fail "$path" "upload"; }
  fi
  rm -f "$file"
}
`)
	for i, f := range todo {
		fmt.Fprintf(&b, "mirror_one %d %s %d %s\n", i+1, shq(f.Path), f.Size, shq(f.SHA256))
	}
	b.WriteString("echo \"$TOTAL/$TOTAL done\" > \"$PROGRESS\"\nrmdir \"$TMP\" 2>/dev/null\nexit 0\n")
	return b.String()
}

// runMirrorOnBox ships script to the box over SSM (base64, run with bash since
// RunShellScript is dash), detaches it with setsid, and polls a .rc sentinel.
// New progress lines are written to progress.
func runMirrorOnBox(ctx context.Context, ssm SSMSendAPI, instanceID, script string, progress io.Writer) error {
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(script)))[:12]
	sh := "/tmp/km-mirror-" + id + ".sh"
	rc := "/tmp/km-mirror-" + id + ".rc"
	log := "/tmp/km-mirror-" + id + ".log"
	enc := base64.StdEncoding.EncodeToString([]byte(script))
	launch := fmt.Sprintf(`echo %s | base64 -d > %s && rm -f %s && setsid bash -c 'bash %s > %s 2>&1; echo $? > %s' </dev/null >/dev/null 2>&1 & echo started`,
		enc, sh, rc, sh, log, rc)
	if _, err := sendSSMAndWait(ctx, ssm, instanceID, "bash -c "+shq(launch)); err != nil {
		return fmt.Errorf("start mirror on box: %w", err)
	}
	last := ""
	errs := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(mirrorPollInterval):
		}
		poll := fmt.Sprintf(`bash -c %s`, shq(fmt.Sprintf(
			`p=$(ls /tmp/km-mirror-*.progress 2>/dev/null | head -1); [ -n "$p" ] && echo "PROG:$(tail -n1 "$p")"; if [ -f %s ]; then echo "RC:$(cat %s)"; tail -n 20 %s | sed 's/^/LOG:/'; fi; true`, rc, rc, log)))
		out, err := sendSSMAndWait(ctx, ssm, instanceID, poll)
		if err != nil {
			if errs++; errs >= 6 {
				return fmt.Errorf("poll mirror on box: %w", err)
			}
			continue
		}
		errs = 0
		var code string
		var logLines []string
		for _, ln := range strings.Split(out, "\n") {
			switch {
			case strings.HasPrefix(ln, "PROG:"):
				if p := strings.TrimPrefix(ln, "PROG:"); p != last && p != "" {
					last = p
					fmt.Fprintln(progress, p)
				}
			case strings.HasPrefix(ln, "RC:"):
				code = strings.TrimSpace(strings.TrimPrefix(ln, "RC:"))
			case strings.HasPrefix(ln, "LOG:"):
				logLines = append(logLines, strings.TrimPrefix(ln, "LOG:"))
			}
		}
		if code == "" {
			continue
		}
		if code != "0" {
			return fmt.Errorf("mirror on box exited %s: %s", code, strings.Join(logLines, "; "))
		}
		return nil
	}
}

// pickMirrorBox chooses the sandbox that runs the mirror: --on wins (matched by
// id or alias, rejected if it is a linked-account box); else the one running
// home-account sandbox; else an error listing candidates.
func pickMirrorBox(records []kmaws.SandboxRecord, onFlag string) (kmaws.SandboxRecord, error) {
	if onFlag != "" {
		for _, r := range records {
			if r.SandboxID == onFlag || (r.Alias != "" && r.Alias == onFlag) {
				if r.LaunchAccount != "" {
					return r, fmt.Errorf("sandbox %s is in linked account %q and cannot write the model library; pick a home-account sandbox", onFlag, r.LaunchAccount)
				}
				return r, nil
			}
		}
		return kmaws.SandboxRecord{}, fmt.Errorf("sandbox %q not found", onFlag)
	}
	var cands []kmaws.SandboxRecord
	var linked []string
	for _, r := range records {
		if r.Status != "running" {
			continue
		}
		if r.LaunchAccount != "" {
			linked = append(linked, r.SandboxID)
			continue
		}
		cands = append(cands, r)
	}
	switch len(cands) {
	case 1:
		return cands[0], nil
	case 0:
		msg := "no running home-account sandbox to mirror on; start one or pass --on"
		if len(linked) > 0 {
			sort.Strings(linked)
			msg += " (linked-account boxes cannot write the library: " + strings.Join(linked, ", ") + ")"
		}
		return kmaws.SandboxRecord{}, fmt.Errorf("%s", msg)
	}
	names := make([]string, 0, len(cands))
	for _, r := range cands {
		n := r.SandboxID
		if r.Alias != "" {
			n += " (" + r.Alias + ")"
		}
		names = append(names, n)
	}
	sort.Strings(names)
	return kmaws.SandboxRecord{}, fmt.Errorf("multiple running sandboxes; pass --on: %s", strings.Join(names, ", "))
}
