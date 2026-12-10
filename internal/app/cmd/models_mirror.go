package cmd

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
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
	b.WriteString(`HF="${KM_HF_BIN:-/data/heretic/hfcli/bin/hf}"
if [ ! -x "$HF" ]; then
  echo "this box has no Hugging Face CLI (/data/heretic/hfcli); use a gpu-heretic box" >&2
  exit 3
fi
KMENV=/opt/km/bin/km-env
[ -x "$KMENV" ] || KMENV=km-env
PREFIX=()
if "$KMENV" list 2>/dev/null | grep -qw HF_TOKEN; then
  PREFIX=("$KMENV" exec --only HF_TOKEN --)
fi
# WORK is a root-owned private dir (never sandbox-writable): verified copies live here.
WORK="${KM_MIRROR_WORK:-$(mktemp -d /tmp/km-mirror.XXXXXXXX)}"
mkdir -p "$WORK" && chmod 700 "$WORK" || { echo "cannot create $WORK" >&2; exit 1; }
PROGRESS="${KM_MIRROR_PROGRESS:-$WORK/progress}"
# DL is sandbox-owned and created by the sandbox user itself: root never
# mkdir/chown/rm/cp's anything under it, and reads files only through runuser.
DL="${KM_MIRROR_TMP:-/data/heretic/mirror-tmp/$SLUG}"
runuser -u sandbox -- mkdir -p "$DL" || { echo "cannot prepare $DL" >&2; exit 1; }
: > "$PROGRESS"
fail() { echo "mirror failed: $1: $2" >&2; exit 1; }
mirror_one() { # n path size sha256
  local n="$1" path="$2" size="$3" want="$4" got blob key have
  echo "$n/$TOTAL $path" > "$PROGRESS"
  case "$path" in -*) fail "$path" "path starts with '-'";; esac
  blob="$WORK/blob"
  key="incoming/$SLUG/$COMMIT/$path"
  runuser -u sandbox -- env HF_HOME="$DL/.hf-home" "${PREFIX[@]}" "$HF" download --revision "$COMMIT" --local-dir "$DL" "$REPO" "$path" || fail "$path" "download"
  # Read through the sandbox's own privileges into a fresh file in root's private dir,
  # bounded to size+1 bytes (a FIFO or /dev/zero swap cannot hang or fill the disk).
  rm -f "$blob"
  ( set -C; runuser -u sandbox -- cat -- "$DL/$path" | head -c $((size+1)) > "$blob" ) 2>/dev/null
  have=$(wc -c < "$blob" 2>/dev/null | tr -d ' ')
  runuser -u sandbox -- rm -f -- "$DL/$path"
  [ "$have" = "$size" ] || { rm -f "$blob"; fail "$path" "size mismatch (read ${have:-0} bytes, want $size)"; }
  got=$(sha256sum "$blob" | awk '{print $1}')
  [ "$got" = "$want" ] || { rm -f "$blob"; fail "$path" "sha256 mismatch (got $got want $want)"; }
  if [ "$size" -le ` + strconv.FormatInt(modellib.SinglePartLimit, 10) + ` ]; then
    aws s3api put-object --bucket "$BUCKET" --key "$key" --body "$blob" --checksum-algorithm SHA256 >/dev/null || { rm -f "$blob"; fail "$path" "upload"; }
  else
    # No progress meter: it floods the job log the operator's poll tails.
    aws s3 cp "$blob" "s3://$BUCKET/$key" --checksum-algorithm SHA256 --no-progress --only-show-errors || { rm -f "$blob"; fail "$path" "upload"; }
  fi
  rm -f "$blob"
}
`)
	for i, f := range todo {
		fmt.Fprintf(&b, "mirror_one %d %s %d %s\n", i+1, shq(f.Path), f.Size, shq(f.SHA256))
	}
	b.WriteString("echo \"$TOTAL/$TOTAL done\" > \"$PROGRESS\"\nrunuser -u sandbox -- rm -rf -- \"$DL\"\nexit 0\n")
	return b.String()
}

// runMirrorOnBox ships script to the box over SSM (base64, run with bash since
// RunShellScript is dash), detaches it with setsid, and polls a .rc sentinel.
// New progress lines are written to progress.
// When ctx is cancelled (Ctrl-C) it kills the job's process group over SSM,
// on a fresh bounded context, and returns a *mirrorInterruptedError.
func runMirrorOnBox(ctx context.Context, ssm SSMSendAPI, instanceID, script string, progress io.Writer) (retErr error) {
	enc := base64.StdEncoding.EncodeToString([]byte(script))
	// One root-owned 0700 dir per run: nothing predictable under /tmp.
	launch := fmt.Sprintf(`D=$(mktemp -d /tmp/km-mirror.XXXXXXXX) || exit 1; echo %s | base64 -d > "$D/run.sh" && echo "DIR:$D" && (KM_MIRROR_PROGRESS="$D/progress" KM_MIRROR_WORK="$D/work" setsid bash -c 'trap "rm -rf -- \"\$4\" \"\$1\"" EXIT; bash "$1" > "$2" 2>&1; echo $? > "$3"' _ "$D/run.sh" "$D/log" "$D/rc" "$D/work" </dev/null >/dev/null 2>&1 & echo $! > "$D/pid")`, enc)
	// The launch runs to completion even if ctx is cancelled mid-call: once
	// SendCommand is out the job may be running, and only a parsed run dir
	// arms the kill below. A Ctrl-C here is honoured right after the parse.
	lctx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	out, err := sendSSMAndWait(lctx, ssm, instanceID, "bash -c "+shq(launch))
	lcancel()
	if err != nil {
		return fmt.Errorf("start mirror on box: %w", err)
	}
	dir := ""
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "DIR:") {
			dir = strings.TrimSpace(strings.TrimPrefix(ln, "DIR:"))
		}
	}
	if !mirrorDirRE.MatchString(dir) {
		return fmt.Errorf("start mirror on box: unexpected run dir %q", dir)
	}
	finished := false
	defer func() {
		// The job removes its own work files via its EXIT trap. The operator
		// never rm -rf's the dir under a live job: on abandonment it kills the
		// job's process group and only removes the dir once the job is gone;
		// after a normal finish (rc written) nothing is running.
		// Never ctx: on Ctrl-C it is already cancelled and the kill would not be sent.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		cmd := fmt.Sprintf(`D=%s; p=$(cat "$D/pid" 2>/dev/null); [ -n "$p" ] && kill -TERM -- "-$p" 2>/dev/null; for i in $(seq 1 30); do [ -n "$p" ] && kill -0 "$p" 2>/dev/null || break; sleep 1; done; if [ -n "$p" ] && kill -0 "$p" 2>/dev/null; then echo still running; else rm -rf -- "$D"; fi`, dir)
		if finished {
			cmd = "rm -rf -- " + dir
		}
		kout, kerr := sendSSMAndWait(cctx, ssm, instanceID, "bash -c "+shq(cmd))
		if !finished && ctx.Err() != nil {
			retErr = &mirrorInterruptedError{
				instanceID: instanceID, dir: dir,
				stopped: kerr == nil && !strings.Contains(kout, "still running"),
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return err // the deferred kill stops the job and sets the interrupted error
	}
	last := ""
	errs := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(mirrorPollInterval):
		}
		poll := "bash -c " + shq(fmt.Sprintf(
			`D=%s; [ -f "$D/progress" ] && echo "PROG:$(tail -n1 "$D/progress")"; if [ -f "$D/rc" ]; then echo "RC:$(cat "$D/rc")"; tail -n 20 "$D/log" | sed 's/^/LOG:/'; fi; true`, dir))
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
		finished = true
		if code != "0" {
			return fmt.Errorf("mirror on box exited %s: %s", code, strings.Join(logLines, "; "))
		}
		return nil
	}
}

// mirrorInterruptedError is runMirrorOnBox's result when its context was
// cancelled: stopped reports whether the box job was confirmed gone.
type mirrorInterruptedError struct {
	instanceID, dir string
	stopped         bool
}

func (e *mirrorInterruptedError) Error() string {
	if e.stopped {
		return "interrupted; the box job was stopped; re-run km models add to resume"
	}
	return fmt.Sprintf("interrupted; could not confirm the box job stopped (%s on %s; kill its process group or wait for it); re-run km models add to resume", e.dir, e.instanceID)
}

var mirrorDirRE = regexp.MustCompile(`^/tmp/km-mirror\.[A-Za-z0-9]{8}$`)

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
