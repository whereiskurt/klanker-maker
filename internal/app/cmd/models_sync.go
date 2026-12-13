package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/whereiskurt/klanker-maker/internal/app/config"
	"github.com/whereiskurt/klanker-maker/pkg/modellib"
)

// The model library keeps a copy of the primary bucket in every region a GPU
// box can launch in (config.ModelLibraryRegions: link regions ∪
// model_library.replica_regions), so a box reads its weights in-region. The
// primary is the source of truth: `km models add` writes it and then copies the
// model out, `km models sync` repairs or completes the copies, and `km models
// rm` clears the regions before the primary.

// regionalStores maps each library region to a store on that region's bucket,
// built with a client for that region. A region whose bucket does not exist is
// returned in missing rather than failing the call: the bucket is created by
// `km models region add`, and the other regions can still be used meanwhile.
func regionalStores(ctx context.Context, cfg *config.Config) (stores map[string]*modellib.Store, missing []string, err error) {
	return regionalStoresFor(ctx, cfg, cfg.ModelLibraryRegions())
}

// regionalStoresFor is regionalStores for a subset of the library regions, so
// `sync --region R` touches only R.
func regionalStoresFor(ctx context.Context, cfg *config.Config, regions []string) (map[string]*modellib.Store, []string, error) {
	stores := map[string]*modellib.Store{}
	var missing []string
	for _, r := range regions {
		bucket := cfg.GetModelLibraryRegionalBucket(r)
		cl, err := NewModelLibraryS3Func(ctx, cfg, r)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", r, err)
		}
		head, ok := cl.(modelLibraryBucketHeader)
		if !ok {
			return nil, nil, fmt.Errorf("%s: the S3 client cannot check bucket %s", r, bucket)
		}
		// ExpectedBucketOwner: the regional name is predictable, so a bucket
		// another account created under it must be neither written to nor
		// read from (modelLibraryBucketOwner). S3 answers such a bucket 403.
		owner := modelLibraryBucketOwner(cfg)
		if _, err := head.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awssdk.String(bucket), ExpectedBucketOwner: optString(owner)}); err != nil {
			if isS3BucketNotFound(err) {
				missing = append(missing, r)
				continue
			}
			if isS3AccessDenied(err) {
				return nil, nil, fmt.Errorf("%s: model library bucket %s is not owned by the application account %s, or access is denied; "+
					"refusing to use it: %w", r, bucket, owner, err)
			}
			return nil, nil, fmt.Errorf("%s: model library bucket %s is not reachable: %w", r, bucket, err)
		}
		stores[r] = &modellib.Store{S3: cl, Bucket: bucket}
	}
	return stores, missing, nil
}

// reportMissingRegion is the one line for a library region with no bucket.
func reportMissingRegion(out io.Writer, cfg *config.Config, region, indent string) {
	fmt.Fprintf(out, "%s%s: model library bucket %s does not exist; run km models region add %s\n",
		indent, region, cfg.GetModelLibraryRegionalBucket(region), region)
}

// regionSyncTotals is what syncRegion did in one region.
type regionSyncTotals struct {
	models, copied, skipped int
	bytes                   int64
}

// syncRegion copies the primary's current revision of each model (or of slug
// alone, when set) into dst and points dst's current at it. Replicate skips a
// file already copied from the same source bytes, so a re-run resumes.
func syncRegion(ctx context.Context, out io.Writer, region string, primary, dst *modellib.Store, slug string) (regionSyncTotals, error) {
	var tot regionSyncTotals
	type want struct{ slug, commit string }
	var wants []want
	if slug != "" {
		cur, err := primary.Current(ctx, slug)
		if err != nil {
			return tot, fmt.Errorf("read current of %s: %w", slug, err)
		}
		if cur == "" {
			return tot, fmt.Errorf("%s has no current revision in the primary library", slug)
		}
		wants = append(wants, want{slug, cur})
	} else {
		entries, err := primary.List(ctx)
		if err != nil {
			return tot, fmt.Errorf("list the primary library: %w", err)
		}
		for _, e := range entries {
			if e.Current == "" {
				fmt.Fprintf(out, "  [%s] %s: no current revision in the primary library; skipped\n", region, e.Slug)
				continue
			}
			wants = append(wants, want{e.Slug, e.Current})
		}
	}
	for _, w := range wants {
		res, err := replicateToRegion(ctx, out, region, primary, dst, w.slug, w.commit, true)
		tot.copied += res.Copied
		tot.skipped += res.Skipped
		tot.bytes += res.Bytes
		if err != nil {
			return tot, err
		}
		tot.models++
	}
	return tot, nil
}

// replicateToRegion copies one revision into dst with per-file progress and a
// one-line result, moving dst's current to it when setCurrent.
func replicateToRegion(ctx context.Context, out io.Writer, region string, primary, dst *modellib.Store, slug, commit string, setCurrent bool) (modellib.ReplicateResult, error) {
	res, err := modellib.Replicate(ctx, primary, dst, slug, commit, setCurrent, func(n, total int, path string, skipped bool) {
		verb := "copied"
		if skipped {
			verb = "already there"
		}
		fmt.Fprintf(out, "  [%s] %s %d/%d %s (%s)\n", region, slug, n, total, path, verb)
	})
	if err != nil {
		return res, fmt.Errorf("%s@%s: %w", slug, short(commit), err)
	}
	tail := "current unchanged"
	if setCurrent {
		tail = "current -> " + short(commit)
	}
	fmt.Fprintf(out, "  [%s] %s@%s: copied %d, skipped %d (%s); %s\n",
		region, slug, short(commit), res.Copied, res.Skipped, gb(res.Bytes), tail)
	return res, nil
}

// syncCommitToRegions copies slug@commit to every library region after
// `km models add` stored it or `km models use` selected it, so the regions
// serve what the primary serves. Each region's current moves to commit only
// when the primary's current now names it: an added revision that is not
// current is copied but not served, exactly as in the primary. The primary is
// what the command promised; a region that fails is a warning naming the
// command that finishes the job, never the command's exit status.
func syncCommitToRegions(ctx context.Context, out io.Writer, cfg *config.Config, primary *modellib.Store, slug, commit string) {
	regions := cfg.ModelLibraryRegions()
	if len(regions) == 0 {
		return
	}
	cur, err := primary.Current(ctx, slug)
	if err != nil {
		fmt.Fprintf(out, "  [warn] model library regions: read current of %s: %v — run km models sync\n", slug, err)
		return
	}
	stores, missing, err := regionalStores(ctx, cfg)
	if err != nil {
		fmt.Fprintf(out, "  [warn] model library regions: %v — run km models sync\n", err)
		return
	}
	fmt.Fprintf(out, "Copying %s@%s to %d library regions...\n", slug, short(commit), len(regions))
	for _, r := range regions {
		dst := stores[r]
		if dst == nil {
			continue
		}
		if _, err := replicateToRegion(ctx, out, r, primary, dst, slug, commit, cur == commit); err != nil {
			fmt.Fprintf(out, "  [warn] %s: %v — run km models sync --region %s\n", r, err, r)
		}
	}
	for _, r := range missing {
		reportMissingRegion(out, cfg, r, "  [warn] ")
	}
}

// removeFromRegions deletes slug (or one revision) from every library region.
// It runs before the primary is touched and stops at the first failure, so a
// failed run leaves the primary, the source of every copy, intact for a retry.
func removeFromRegions(ctx context.Context, out io.Writer, cfg *config.Config, slug, revision, what string) error {
	regions := cfg.ModelLibraryRegions()
	if len(regions) == 0 {
		return nil
	}
	stores, missing, err := regionalStores(ctx, cfg)
	if err != nil {
		return fmt.Errorf("check the library regions before deleting %s (the primary library is untouched): %w", what, err)
	}
	for _, r := range regions {
		dst := stores[r]
		if dst == nil {
			continue
		}
		if err := dst.Remove(ctx, slug, revision); err != nil {
			return fmt.Errorf("remove %s from region %s (s3://%s): %w; the primary library is untouched, re-run km models rm", what, r, dst.Bucket, err)
		}
		fmt.Fprintf(out, "Deleted %s from %s.\n", what, r)
	}
	for _, r := range missing {
		fmt.Fprintf(out, "%s: no model library bucket (nothing to delete)\n", r)
	}
	return nil
}

func newModelsSyncCmd(cfg *config.Config) *cobra.Command {
	var region string
	var prune bool
	c := &cobra.Command{
		Use:   "sync [name]",
		Short: "Copy the library's current revisions to every library region",
		Long: `Copy the primary library's current revision of every model (or of one
model) into the model library bucket of each library region (launch-link
regions and model_library.replica_regions), and point each region's current
at it. Files already copied from the same source bytes are skipped, so a
re-run resumes.

Revisions a region holds that the primary does not are listed; --prune
deletes them.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := modelsSignalContext(ctxOf(cmd))
			defer stop()
			go func() { <-ctx.Done(); stop() }()
			slug := ""
			if len(args) == 1 {
				s, err := modelSlugArg(args[0])
				if err != nil {
					return err
				}
				slug = s
			}
			err := runModelsSync(ctx, cmd.OutOrStdout(), cfg, slug, region, prune)
			if err != nil && ctx.Err() != nil {
				return fmt.Errorf("interrupted; re-run km models sync to resume (files already copied are skipped): %w", err)
			}
			return err
		},
	}
	c.Flags().StringVar(&region, "region", "", "sync only this library region")
	c.Flags().BoolVar(&prune, "prune", false, "delete revisions a region holds that the primary library does not")
	return c
}

func runModelsSync(ctx context.Context, out io.Writer, cfg *config.Config, slug, region string, prune bool) error {
	regions := cfg.ModelLibraryRegions()
	if len(regions) == 0 {
		fmt.Fprintln(out, "no library regions configured (model_library.replica_regions and launch links add them); nothing to sync")
		return nil
	}
	if region != "" {
		if !slices.Contains(regions, region) {
			return fmt.Errorf("%s is not a model library region (configured: %s)", region, strings.Join(regions, ", "))
		}
		regions = []string{region}
	}
	primary, err := modelsStore(ctx, cfg)
	if err != nil {
		return err
	}
	stores, missing, err := regionalStoresFor(ctx, cfg, regions)
	if err != nil {
		return err
	}
	for _, r := range missing {
		reportMissingRegion(out, cfg, r, "")
	}
	var failed []string
	for _, r := range regions {
		dst := stores[r]
		if dst == nil {
			continue
		}
		fmt.Fprintf(out, "%s (s3://%s):\n", r, dst.Bucket)
		tot, err := syncRegion(ctx, out, r, primary, dst, slug)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			fmt.Fprintf(out, "%s: FAILED: %v\n", r, err)
			failed = append(failed, r)
			continue
		}
		fmt.Fprintf(out, "%s: %d models in sync; copied %d files (%s), skipped %d\n", r, tot.models, tot.copied, gb(tot.bytes), tot.skipped)
		if err := reportRegionExtras(ctx, out, r, primary, dst, slug, prune); err != nil {
			fmt.Fprintf(out, "%s: FAILED: %v\n", r, err)
			failed = append(failed, r)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("sync failed in %s; re-run km models sync to resume", strings.Join(failed, ", "))
	}
	return nil
}

// reportRegionExtras lists (or, with prune, deletes) the revisions dst holds
// that the primary does not: leftovers of a primary rm that could not reach
// the region, or of a model removed by hand.
func reportRegionExtras(ctx context.Context, out io.Writer, region string, primary, dst *modellib.Store, slug string, prune bool) error {
	extras, err := modellib.Extras(ctx, primary, dst)
	if err != nil {
		return fmt.Errorf("compare with the primary library: %w", err)
	}
	listed := 0
	for _, e := range extras {
		if slug != "" && e.Slug != slug {
			continue
		}
		for _, c := range e.Commits {
			if !prune {
				fmt.Fprintf(out, "  [%s] not in the primary library: %s@%s\n", region, e.Slug, short(c))
				listed++
				continue
			}
			if err := dst.Remove(ctx, e.Slug, c); err != nil {
				return fmt.Errorf("prune %s@%s: %w", e.Slug, short(c), err)
			}
			fmt.Fprintf(out, "  [%s] pruned %s@%s\n", region, e.Slug, short(c))
		}
	}
	if listed > 0 {
		fmt.Fprintf(out, "  [%s] delete them with: km models sync --region %s --prune\n", region, region)
	}
	return nil
}
