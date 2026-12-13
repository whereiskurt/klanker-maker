package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/spf13/cobra"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/hfhub"
	"github.com/whereiskurt/klanker-maker/pkg/modellib"
)

// modelsHF is the Hugging Face surface km models uses (hfhub.Client).
type modelsHF interface {
	Resolve(ctx context.Context, repo, revision string) (hfhub.Snapshot, error)
	FetchFile(ctx context.Context, repo, commit, path string) ([]byte, error)
}

// Seams. TestMain replaces each with an erroring stub so no test reaches AWS,
// Hugging Face, or sops by accident; tests that need them install fakes.
var (
	// NewModelLibraryS3Func returns the S3 client for a model library bucket
	// in region ("" = the home region, where the primary bucket lives). The
	// region matters: S3 answers a request sent to the wrong region with a
	// 301, and a cross-region CopyObject is sent to the DESTINATION bucket's
	// region, so a regional store needs a client for its own region.
	NewModelLibraryS3Func = func(ctx context.Context, cfg *config.Config, region string) (modellib.S3API, error) {
		awsCfg, err := kmaws.LoadAWSConfig(ctx, "klanker-terraform")
		if err != nil {
			return nil, fmt.Errorf("load AWS config: %w", err)
		}
		if region != "" {
			awsCfg.Region = region
		}
		return s3.NewFromConfig(awsCfg), nil
	}
	// NewHFClientFunc returns a Hugging Face client carrying token ("" = anonymous).
	NewHFClientFunc = func(token string) modelsHF { return &hfhub.Client{Token: token} }
	// NewMirrorSSMFunc returns the SSM client used to run the mirror on a box.
	NewMirrorSSMFunc = func(ctx context.Context, cfg *config.Config) (SSMSendAPI, error) {
		awsCfg, err := kmaws.LoadAWSConfig(ctx, "klanker-terraform")
		if err != nil {
			return nil, fmt.Errorf("load AWS config: %w", err)
		}
		return ssm.NewFromConfig(awsCfg), nil
	}
	// ListModelBoxesFunc lists sandboxes with live status and returns the
	// running instance id per home-account sandbox id.
	ListModelBoxesFunc = listModelBoxes
	// modelsSOPSDecryptFunc extracts HF_TOKEN from a SOPS file.
	modelsSOPSDecryptFunc = func(ctx context.Context, path string) (string, error) {
		out, err := exec.CommandContext(ctx, "sops", "-d", "--extract", `["HF_TOKEN"]`, path).Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) && len(ee.Stderr) > 0 {
				return "", fmt.Errorf("sops -d %s: %v: %s", path, err, strings.TrimSpace(string(ee.Stderr)))
			}
			return "", fmt.Errorf("sops -d %s: %w", path, err)
		}
		return strings.TrimSpace(string(out)), nil
	}
)

// defaultHFSopsFile is used for HF_TOKEN when --sops-file is not given and the
// file exists relative to the working directory.
const defaultHFSopsFile = "profiles/secrets/llama-hf.enc.yaml"

// modelNameRE is what a library name (slug or --name) may look like: one S3
// path segment, no traversal.
var modelNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// NewModelsCmd is `km models`: the S3 library of Hugging Face models.
func NewModelsCmd(cfg *config.Config) *cobra.Command {
	c := &cobra.Command{
		Use:   "models",
		Short: "Manage the S3 model library of Hugging Face models",
		Long: `Mirror Hugging Face models into the install's S3 model library, so sandboxes
serve them with km-serve instead of downloading from Hugging Face.

A running home-account sandbox downloads the large files into incoming/; this
command verifies each against Hugging Face's sha256 and promotes it into
models/. Small files go laptop to S3 directly.`,
	}
	c.AddCommand(newModelsAddCmd(cfg), newModelsListCmd(cfg), newModelsShowCmd(cfg), newModelsUseCmd(cfg), newModelsRmCmd(cfg), newModelsSyncCmd(cfg), newModelsRegionCmd(cfg))
	return c
}

func modelsStore(ctx context.Context, cfg *config.Config) (*modellib.Store, error) {
	bucket := cfg.GetModelLibraryBucket()
	if bucket == "" {
		return nil, fmt.Errorf("the model library is not configured (no application account in km-config.yaml); run km configure, then km init --dry-run=false")
	}
	cl, err := NewModelLibraryS3Func(ctx, cfg, "")
	if err != nil {
		return nil, err
	}
	return &modellib.Store{S3: cl, Bucket: bucket}, nil
}

// modelSlugArg maps a user-supplied name ("owner/name" or a slug) to a slug.
func modelSlugArg(name string) (string, error) {
	if strings.Contains(name, "/") {
		name = kmaws.ModelSlug(name)
	}
	if !modelNameRE.MatchString(name) {
		return "", fmt.Errorf("invalid model name %q", name)
	}
	return name, nil
}

func ctxOf(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func gb(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/1e9) }

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}

// ---- add ------------------------------------------------------------------

type modelsAddOpts struct {
	revision, on, name, sopsFile string
	setCurrent, yes              bool
}

func newModelsAddCmd(cfg *config.Config) *cobra.Command {
	var o modelsAddOpts
	c := &cobra.Command{
		Use:   "add <hf-repo>",
		Short: "Mirror a Hugging Face repo at a pinned commit into the library",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := modelsSignalContext(ctxOf(cmd))
			defer stop()
			// After the first Ctrl-C, stop capturing signals so a second one
			// kills km at once instead of waiting out the box-job cleanup.
			go func() { <-ctx.Done(); stop() }()
			cmd.SetContext(ctx)
			return interruptedAddErr(ctx, runModelsAdd(cmd, cfg, args[0], o))
		},
	}
	f := c.Flags()
	f.StringVar(&o.revision, "revision", "", "commit sha or branch (default: main, pinned to its commit)")
	f.StringVar(&o.on, "on", "", "sandbox id or alias that runs the mirror (default: the single running home-account sandbox)")
	f.StringVar(&o.name, "name", "", "library name (default: owner--name)")
	f.BoolVar(&o.setCurrent, "set-current", false, "point current at this commit even if the model already has one")
	f.StringVar(&o.sopsFile, "sops-file", "", "SOPS file holding HF_TOKEN (default "+defaultHFSopsFile+" when present)")
	f.BoolVar(&o.yes, "yes", false, "skip the confirmation prompt")
	return c
}

// modelsSignalContext cancels on SIGINT/SIGTERM, so a Ctrl-C during
// `km models add` runs the mirror's cancel path (which kills the box job)
// instead of killing km and leaving the detached job running.
func modelsSignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

// interruptedAddErr rewrites the error of an add that ctx cancelled, so the
// operator sees "interrupted ... re-run" rather than "context canceled".
func interruptedAddErr(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	var mi *mirrorInterruptedError
	if errors.As(err, &mi) {
		return err
	}
	return fmt.Errorf("interrupted; re-run km models add to resume; anything already staged or promoted is kept: %w", err)
}

// hfToken returns HF_TOKEN from the environment, else from the SOPS file
// (explicit, or the default when it exists). "" with no error = no token.
func hfToken(ctx context.Context, sopsFile string) (string, error) {
	if t := strings.TrimSpace(os.Getenv("HF_TOKEN")); t != "" {
		return t, nil
	}
	if sopsFile == "" {
		if _, err := os.Stat(defaultHFSopsFile); err != nil {
			return "", nil
		}
		sopsFile = defaultHFSopsFile
	}
	return modelsSOPSDecryptFunc(ctx, sopsFile)
}

// reportRemovedStaged names staged objects RepairIncoming deleted.
func reportRemovedStaged(out io.Writer, removed []string) {
	for _, r := range removed {
		fmt.Fprintf(out, "Deleted a bad staged object (will re-mirror): %s\n", r)
	}
}

// addAgainstStored checks the revisions already stored under slug. A revision
// of a different repo means --name collides: refuse. A stored revision of this
// commit means nothing to mirror: apply --set-current (or set current when the
// model has none, as Promote would) and report done=true.
func addAgainstStored(ctx context.Context, out io.Writer, store *modellib.Store, slug string, snap hfhub.Snapshot, setCurrent bool) (bool, error) {
	revs, err := store.Revisions(ctx, slug)
	if err != nil {
		return false, fmt.Errorf("list stored revisions of %s: %w", slug, err)
	}
	stored := false
	for _, c := range revs {
		m, err := store.Manifest(ctx, slug, c)
		if err != nil {
			return false, fmt.Errorf("read manifest %s/%s: %w", slug, c, err)
		}
		if !strings.EqualFold(m.Repo, snap.Repo) {
			return false, fmt.Errorf("library name %q already holds %s (commit %s); refusing to store %s under it — pick a different --name",
				slug, m.Repo, c, snap.Repo)
		}
		if c == snap.Commit {
			stored = true
		}
	}
	if !stored {
		return false, nil
	}
	fmt.Fprintf(out, "%s@%s is already stored at s3://%s/%s%s/%s/ (nothing to mirror).\n",
		snap.Repo, snap.Commit, store.Bucket, kmaws.ModelLibraryModelsPrefix, slug, snap.Commit)
	cur, err := store.Current(ctx, slug)
	if err != nil {
		return true, err
	}
	switch {
	case cur == snap.Commit:
		fmt.Fprintf(out, "current is %s\n", cur)
	case setCurrent || cur == "":
		if err := store.SetCurrent(ctx, slug, snap.Commit); err != nil {
			return true, err
		}
		fmt.Fprintf(out, "current -> %s\n", snap.Commit)
	default:
		fmt.Fprintf(out, "current stays at %s. Switch with: km models use %s %s\n", cur, slug, snap.Commit)
	}
	fmt.Fprintf(out, "Serve it on a box: km-serve %s\n", slug)
	return true, nil
}

func runModelsAdd(cmd *cobra.Command, cfg *config.Config, repo string, o modelsAddOpts) error {
	ctx := ctxOf(cmd)
	out := cmd.OutOrStdout()

	slug := kmaws.ModelSlug(repo)
	if o.name != "" {
		slug = o.name
	}
	if !strings.Contains(repo, "/") || !modelNameRE.MatchString(slug) {
		return fmt.Errorf("invalid repo %q or name %q (want owner/name)", repo, slug)
	}
	if cfg.GetModelLibraryBucket() == "" {
		_, err := modelsStore(ctx, cfg)
		return err
	}

	// 1. Resolve with whatever token the environment already has.
	token := strings.TrimSpace(os.Getenv("HF_TOKEN"))
	snap, err := NewHFClientFunc(token).Resolve(ctx, repo, o.revision)
	if err != nil && token == "" && strings.Contains(err.Error(), "gated or private") {
		// Gated metadata: fetch the token now and retry once.
		if token, _ = hfToken(ctx, o.sopsFile); token != "" {
			snap, err = NewHFClientFunc(token).Resolve(ctx, repo, o.revision)
		}
	}
	if err != nil {
		return err
	}

	store, err := modelsStore(ctx, cfg)
	if err != nil {
		return err
	}
	// What the library already holds under this name: refuse a --name that
	// another repo owns, and skip all mirroring for a commit already stored.
	if done, err := addAgainstStored(ctx, out, store, slug, snap, o.setCurrent); err != nil || done {
		if err == nil {
			// Already stored: a re-run of add still completes the regional
			// copies an earlier add could not finish.
			syncCommitToRegions(ctx, out, cfg, store, slug, snap.Commit)
		}
		return err
	}

	var total int64
	var nSmall int
	for _, f := range snap.Files {
		total += f.Size
		if !f.LFS {
			nSmall++
		}
	}
	gated := "no"
	if snap.Gated {
		gated = "yes"
	}
	fmt.Fprintf(out, "Model:   %s\nCommit:  %s\nFiles:   %d files (%d large via a sandbox, %d small via this machine), %s\nGated:   %s\nLibrary: s3://%s/%s%s/%s/\n",
		snap.Repo, snap.Commit, len(snap.Files), len(snap.Files)-nSmall, nSmall, gb(total), gated,
		cfg.GetModelLibraryBucket(), kmaws.ModelLibraryModelsPrefix, slug, snap.Commit)

	// 2. Confirm.
	if !o.yes {
		ok, err := amiConfirmPrompt(cmd.InOrStdin(), out, "Mirror this model into the library? [y/N] ")
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(out, "Aborted.")
			return nil
		}
	}

	// 3. Token: needed only for gated repos, and before ANY box or S3 work.
	if token == "" && snap.Gated {
		t, terr := hfToken(ctx, o.sopsFile)
		if terr != nil {
			return fmt.Errorf("%s is gated and no Hugging Face token is available: %w (set HF_TOKEN or pass --sops-file)", repo, terr)
		}
		token = t
	}
	if snap.Gated && token == "" {
		return fmt.Errorf("%s is gated and no Hugging Face token is available: set HF_TOKEN or pass --sops-file (accept its terms at https://huggingface.co/%s first)", repo, repo)
	}
	hf := NewHFClientFunc(token)

	// 4. Small files: laptop fetches from HF, checks git blob id, hashes, writes final.
	smallSHA := map[string]string{}
	for _, f := range snap.Files {
		if f.LFS {
			continue
		}
		b, err := hf.FetchFile(ctx, snap.Repo, snap.Commit, f.Path)
		if err != nil {
			return err
		}
		if got := hfhub.GitBlobSHA1(b); got != f.GitSHA1 {
			return fmt.Errorf("%s: downloaded bytes do not match Hugging Face's blob id (got %s, want %s); refusing to store", f.Path, got, f.GitSHA1)
		}
		sum := sha256.Sum256(b)
		smallSHA[f.Path] = hex.EncodeToString(sum[:])
		if err := store.PutSmallFile(ctx, slug, snap.Commit, f.Path, b); err != nil {
			return err
		}
	}
	if nSmall > 0 {
		fmt.Fprintf(out, "Stored %d small files.\n", nSmall)
	}

	// 5. Resume: what is already staged and verified in incoming/? A staged
	// object that fails verification is deleted and re-mirrored (otherwise one
	// bad upload wedges every retry); Promote below re-verifies and stays fatal.
	missing, removed, err := store.RepairIncoming(ctx, slug, snap)
	if err != nil {
		return fmt.Errorf("check staged files: %w", err)
	}
	reportRemovedStaged(out, removed)

	// 6. Mirror the missing large files on a box.
	if len(missing) > 0 {
		records, instances, err := ListModelBoxesFunc(ctx, cfg)
		if err != nil {
			return fmt.Errorf("list sandboxes: %w", err)
		}
		rec, err := pickMirrorBox(records, o.on)
		if err != nil {
			return err
		}
		inst := instances[rec.SandboxID]
		if inst == "" {
			return fmt.Errorf("sandbox %s has no running instance; km resume it or pick another with --on", rec.SandboxID)
		}
		ssmc, err := NewMirrorSSMFunc(ctx, cfg)
		if err != nil {
			return err
		}
		if done := len(snap.Files) - nSmall - len(missing); done > 0 {
			fmt.Fprintf(out, "%d large files already staged; resuming.\n", done)
		}
		fmt.Fprintf(out, "Mirroring %d large files on %s (%s)...\n", len(missing), rec.SandboxID, inst)
		script := renderMirrorScript(store.Bucket, slug, snap, skipSetFrom(snap, missing))
		if err := runMirrorOnBox(ctx, ssmc, inst, script, out); err != nil {
			return err
		}
		if missing, removed, err = store.RepairIncoming(ctx, slug, snap); err != nil {
			return fmt.Errorf("verify staged files: %w", err)
		}
		reportRemovedStaged(out, removed)
		if len(missing) > 0 {
			return fmt.Errorf("the mirror finished but %d files are not staged: %s; re-run km models add to resume", len(missing), strings.Join(missing, ", "))
		}
	}

	// 7. Promote. The manifest comes only from snap (this process's HF
	// resolve) and smallSHA (this process's hashes), never from the box.
	m := modellib.BuildManifest(snap, smallSHA, time.Now())
	fmt.Fprintf(out, "Promoting %d large files into the library...\n", len(snap.Files)-nSmall)
	store.OnPromoted = func(n, total int, path string, size int64) {
		fmt.Fprintf(out, "promoted %d/%d %s (%s)\n", n, total, path, gb(size))
	}
	wrote, err := store.Promote(ctx, slug, m, o.setCurrent)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Stored %s at s3://%s/%s%s/%s/\n", snap.Repo, store.Bucket, kmaws.ModelLibraryModelsPrefix, slug, snap.Commit)
	if wrote {
		fmt.Fprintf(out, "current -> %s\n", snap.Commit)
	} else {
		cur, _ := store.Current(ctx, slug)
		fmt.Fprintf(out, "current stays at %s. Switch with: km models use %s %s\n", cur, slug, snap.Commit)
	}
	fmt.Fprintf(out, "Serve it on a box: km-serve %s\n", slug)
	// 8. Copy to the library regions. The exit status is the primary's.
	syncCommitToRegions(ctx, out, cfg, store, slug, snap.Commit)
	return nil
}

// listModelBoxes lists sandboxes and reconciles live status from EC2: the
// sandboxes table carries no reliable status, so a box counts as running only
// when a running instance carries its km:sandbox-id tag. Linked-account boxes
// are not described (their instances are not in this account); they cannot
// mirror anyway.
func listModelBoxes(ctx context.Context, cfg *config.Config) ([]kmaws.SandboxRecord, map[string]string, error) {
	awsCfg, err := kmaws.LoadAWSConfig(ctx, "klanker-terraform")
	if err != nil {
		return nil, nil, fmt.Errorf("load AWS config: %w", err)
	}
	records, err := newRealLister(awsCfg, cfg.StateBucket, cfg.GetSandboxTableName()).ListSandboxes(ctx, false)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	for _, r := range records {
		if r.LaunchAccount == "" {
			ids = append(ids, r.SandboxID)
		}
	}
	instances := map[string]string{}
	if len(ids) == 0 {
		return records, instances, nil
	}
	byID, err := describeSandboxInstances(ctx, ec2.NewFromConfig(awsCfg), ids)
	if err != nil {
		return nil, nil, fmt.Errorf("describe instances: %w", err)
	}
	for i := range records {
		r := &records[i]
		if r.LaunchAccount != "" {
			continue
		}
		r.Status = "absent"
		for _, inst := range byID[r.SandboxID] {
			if inst.State == nil || inst.InstanceId == nil {
				continue
			}
			if inst.State.Name == ec2types.InstanceStateNameRunning {
				r.Status = "running"
				instances[r.SandboxID] = *inst.InstanceId
				break
			}
			r.Status = string(inst.State.Name)
		}
	}
	return records, instances, nil
}

// ---- list -----------------------------------------------------------------

// modelListRow is one row of `km models list --json`.
type modelListRow struct {
	Name       string    `json:"name"`
	Repo       string    `json:"repo"`
	Current    string    `json:"current"`
	Commits    []string  `json:"commits"`
	SizeBytes  int64     `json:"sizeBytes"`
	MirroredAt time.Time `json:"mirroredAt"`
}

func newModelsListCmd(cfg *config.Config) *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "list",
		Short: "List library models with their current and stored commits",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := ctxOf(cmd)
			store, err := modelsStore(ctx, cfg)
			if err != nil {
				return err
			}
			entries, err := store.List(ctx)
			if err != nil {
				return fmt.Errorf("list library: %w", err)
			}
			rows := []modelListRow{}
			for _, e := range entries {
				row := modelListRow{Name: e.Slug, Current: e.Current, Commits: e.Commits}
				if row.Commits == nil {
					row.Commits = []string{}
				}
				pick := e.Current
				if pick == "" && len(e.Commits) > 0 {
					pick = e.Commits[len(e.Commits)-1]
				}
				if pick != "" {
					if m, merr := store.Manifest(ctx, e.Slug, pick); merr == nil {
						row.Repo, row.MirroredAt = m.Repo, m.MirroredAt
						for _, f := range m.Files {
							row.SizeBytes += f.Size
						}
					}
				}
				rows = append(rows, row)
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(rows)
			}
			if len(rows) == 0 {
				fmt.Fprintln(out, "The model library is empty. Add one with: km models add <owner/name>")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tREPO\tCURRENT\tOTHER COMMITS\tSIZE\tMIRRORED")
			for _, r := range rows {
				var others []string
				for _, c := range r.Commits {
					if c != r.Current {
						others = append(others, short(c))
					}
				}
				cur, other, when := short(r.Current), strings.Join(others, ","), ""
				if cur == "" {
					cur = "-"
				}
				if other == "" {
					other = "-"
				}
				if !r.MirroredAt.IsZero() {
					when = r.MirroredAt.Format("2006-01-02")
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, r.Repo, cur, other, gb(r.SizeBytes), when)
			}
			return tw.Flush()
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return c
}

// ---- show / use / rm ------------------------------------------------------

func newModelsShowCmd(cfg *config.Config) *cobra.Command {
	var revision string
	c := &cobra.Command{
		Use:   "show <name>",
		Short: "Print a stored revision's manifest (default: current)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := ctxOf(cmd)
			slug, err := modelSlugArg(args[0])
			if err != nil {
				return err
			}
			store, err := modelsStore(ctx, cfg)
			if err != nil {
				return err
			}
			if revision == "" {
				if revision, err = store.Current(ctx, slug); err != nil {
					return err
				}
				if revision == "" {
					return fmt.Errorf("model %s has no current revision; pass --revision (see km models list)", slug)
				}
			}
			m, err := store.Manifest(ctx, slug, revision)
			if err != nil {
				return fmt.Errorf("read manifest %s@%s: %w", slug, revision, err)
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			if err := enc.Encode(m); err != nil {
				return err
			}
			// Files over 5 GiB carry no S3 full-object checksum: promotion
			// checked their size only. Say so (stderr, so stdout stays JSON).
			for _, f := range m.Files {
				if f.Verify == modellib.VerifyServe {
					fmt.Fprintf(cmd.ErrOrStderr(), "note: %s (%s) is size-checked at promotion and hashed by km-serve at serve time\n", f.Path, gb(f.Size))
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&revision, "revision", "", "commit to show (default: current)")
	return c
}

func newModelsUseCmd(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "use <name> <commit>",
		Short: "Point a model's current at a stored commit",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := ctxOf(cmd)
			slug, err := modelSlugArg(args[0])
			if err != nil {
				return err
			}
			store, err := modelsStore(ctx, cfg)
			if err != nil {
				return err
			}
			if err := store.SetCurrent(ctx, slug, args[1]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: current -> %s\n", slug, args[1])
			// Regions serve what the primary serves; a failure is a warning.
			syncCommitToRegions(ctx, cmd.OutOrStdout(), cfg, store, slug, args[1])
			return nil
		},
	}
}

func newModelsRmCmd(cfg *config.Config) *cobra.Command {
	var revision string
	var yes bool
	c := &cobra.Command{
		Use:   "rm <name>",
		Short: "Delete a model (or one --revision) from the library",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := ctxOf(cmd)
			out := cmd.OutOrStdout()
			slug, err := modelSlugArg(args[0])
			if err != nil {
				return err
			}
			store, err := modelsStore(ctx, cfg)
			if err != nil {
				return err
			}
			what := "every revision of " + slug
			if revision != "" {
				what = slug + "@" + revision
			}
			if !yes {
				ok, err := amiConfirmPrompt(cmd.InOrStdin(), out, "Delete "+what+" from the model library? [y/N] ")
				if err != nil {
					return err
				}
				if !ok {
					fmt.Fprintln(out, "Aborted.")
					return nil
				}
			}
			// Regions first: the primary is the source a retry copies from.
			if err := removeFromRegions(ctx, out, cfg, slug, revision, what); err != nil {
				return err
			}
			if err := store.Remove(ctx, slug, revision); err != nil {
				return fmt.Errorf("remove %s: %w", what, err)
			}
			fmt.Fprintf(out, "Deleted %s (object versions remain until noncurrent expiry).\n", what)
			return nil
		},
	}
	c.Flags().StringVar(&revision, "revision", "", "delete only this commit")
	c.Flags().BoolVar(&yes, "yes", false, "skip the confirmation prompt")
	return c
}
