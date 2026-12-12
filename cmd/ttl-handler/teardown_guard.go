package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/rs/zerolog/log"

	awspkg "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
)

// teardownMetaReader reads the sandbox's row; teardownStateReader reads one
// state object from the state bucket and reports whether it exists. Both are
// injected so resolveTeardownLaunchAccount is testable without AWS.
type teardownMetaReader func(ctx context.Context) (*awspkg.SandboxMetadata, error)
type teardownStateReader func(ctx context.Context, key string) ([]byte, bool, error)

// resolveTeardownLaunchAccount decides which account a teardown reaches into,
// and refuses the cases where a destroy would report success while the
// instance keeps running. The ttl-handler destroys with -lock=false and reads
// the account from the row, so each of these was a silent "destroyed" for a
// live box (found live 2026-12-11 through the mgmt-use2 capacity link):
//
//   - the row is "starting": a create is still applying, its state is not
//     written yet, and the destroy finds nothing to destroy;
//   - the row cannot be read: falling back to a home-account destroy finds an
//     empty home state for a linked box;
//   - there is no row, but a capacity link's region holds live state for this
//     sandbox: the row was lost (for instance by an earlier false success).
//
// A missing row with no linked state stays a home destroy, so a home sandbox
// whose row is gone can still be torn down. A link in the home region shares
// the home label and cannot be told apart by state key.
func resolveTeardownLaunchAccount(
	ctx context.Context,
	readMeta teardownMetaReader,
	readState teardownStateReader,
	links map[string]launchAccountLink,
	statePrefix, homeLabel, sandboxID string,
	now time.Time,
) (string, error) {
	if readMeta == nil {
		return "", nil
	}
	meta, err := readMeta(ctx)
	switch {
	case err == nil && meta != nil:
		if inFlight, wait := awspkg.CreateInFlight(meta, now); inFlight {
			return "", fmt.Errorf("sandbox %s is still being created (row status %q since %s); refusing to destroy until the create finishes or %s passes, because a destroy now would find no state and report success while the instance keeps running",
				sandboxID, meta.Status, meta.CreatedAt.UTC().Format(time.RFC3339), wait.Round(time.Second))
		}
		return meta.LaunchAccount, nil
	case err == nil || errors.Is(err, awspkg.ErrSandboxNotFound):
		if refuseErr := refuseOrphanedLinkedState(ctx, readState, links, statePrefix, homeLabel, sandboxID); refuseErr != nil {
			return "", refuseErr
		}
		log.Warn().Err(err).Str("sandbox_id", sandboxID).
			Msg("no sandbox metadata row and no capacity-link state — proceeding as home-account destroy")
		return "", nil
	default:
		return "", fmt.Errorf("read sandbox metadata for %s: %w; refusing a home-account destroy, which for a capacity-link sandbox would report success while its instance keeps running", sandboxID, err)
	}
}

// refuseOrphanedLinkedState probes the state key under each capacity link's
// region label (other than the home label) and refuses when one holds
// resources. An empty state, which a finished destroy leaves behind, is fine.
func refuseOrphanedLinkedState(ctx context.Context, readState teardownStateReader, links map[string]launchAccountLink, statePrefix, homeLabel, sandboxID string) error {
	if readState == nil {
		return nil
	}
	byLabel := map[string][]string{}
	for name, link := range links {
		label := compiler.RegionLabel(link.Region)
		if label == "" || label == homeLabel {
			continue
		}
		byLabel[label] = append(byLabel[label], name)
	}
	labels := make([]string, 0, len(byLabel))
	for label := range byLabel {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	for _, label := range labels {
		key := fmt.Sprintf("%s/%s/sandboxes/%s/terraform.tfstate", statePrefix, label, sandboxID)
		body, found, err := readState(ctx, key)
		if err != nil {
			return fmt.Errorf("probe capacity-link state %s for %s: %w; refusing a home-account destroy", key, sandboxID, err)
		}
		if !found {
			continue
		}
		var state struct {
			Resources []json.RawMessage `json:"resources"`
		}
		if jsonErr := json.Unmarshal(body, &state); jsonErr == nil && len(state.Resources) == 0 {
			continue
		}
		names := byLabel[label]
		sort.Strings(names)
		return fmt.Errorf("sandbox %s has no metadata row, but %s holds live state for it under region label %s (capacity link %s); refusing a home-account destroy that would report success while the instance keeps running — restore the row with launch_account set, or run km destroy %s --remote=false",
			sandboxID, key, label, strings.Join(names, ", "), sandboxID)
	}
	return nil
}

// s3StateReader reads state objects from the handler's state bucket.
func s3StateReader(client S3GetAPI, bucket string) teardownStateReader {
	if client == nil || bucket == "" {
		return nil
	}
	return func(ctx context.Context, key string) ([]byte, bool, error) {
		out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: awssdk.String(bucket), Key: awssdk.String(key)})
		if err != nil {
			var nsk *s3types.NoSuchKey
			if errors.As(err, &nsk) {
				return nil, false, nil
			}
			return nil, false, err
		}
		defer out.Body.Close()
		body, err := io.ReadAll(out.Body)
		return body, true, err
	}
}
