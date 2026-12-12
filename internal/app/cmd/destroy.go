package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	dynamodbpkg "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	iampkg "github.com/aws/aws-sdk-go-v2/service/iam"
	kmspkg "github.com/aws/aws-sdk-go-v2/service/kms"
	lambdapkg "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"github.com/whereiskurt/klanker-maker/internal/app/config"
	awspkg "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
	"github.com/whereiskurt/klanker-maker/pkg/lifecycle"
	"github.com/whereiskurt/klanker-maker/pkg/localnumber"
	profilepkg "github.com/whereiskurt/klanker-maker/pkg/profile"
	"github.com/whereiskurt/klanker-maker/pkg/terragrunt"
)

// sandboxIDPattern matches valid sandbox IDs: {prefix}-{8hex}
var sandboxIDPattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,11}-[a-f0-9]{8}$`)

// S3Deleter is a minimal interface for S3 DeleteObject, used by deleteSopsBundleNonFatal.
// Satisfied by *s3.Client (the real client) and by fake structs in tests.
type S3Deleter interface {
	DeleteObject(ctx context.Context, params *s3.DeleteObjectInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

// deleteSopsBundleNonFatal deletes the SOPS-encrypted bundle from S3:
//
//	s3://{artifactBucket}/sandboxes/{sandboxID}/secrets.enc.yaml
//
// This is intentionally non-fatal — S3 lifecycle (89-02, 7-day rule) is the
// belt-and-suspenders. Logs a Warn on error, Info on success. Returns nothing.
// Phase 89 SOPS-16-DESTROY-CLEANUP.
func deleteSopsBundleNonFatal(ctx context.Context, s3c S3Deleter, artifactBucket, sandboxID string) {
	if artifactBucket == "" || sandboxID == "" {
		return
	}
	secretsKey := fmt.Sprintf("sandboxes/%s/secrets.enc.yaml", sandboxID)
	if _, err := s3c.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(artifactBucket),
		Key:    aws.String(secretsKey),
	}); err != nil {
		log.Warn().Err(err).Str("sandbox_id", sandboxID).Str("key", secretsKey).
			Msg("delete sops bundle (non-fatal — S3 lifecycle will GC after 7 days)")
	} else {
		log.Info().Str("sandbox_id", sandboxID).Str("key", secretsKey).Msg("sops bundle deleted from S3")
	}
}

// NewDestroyCmd creates the "km destroy" subcommand.
// Usage: km destroy <sandbox-id> [--aws-profile <name>] [--yes] [--remote] [--verbose]
//
// Command flow:
//  1. Validate sandbox ID format (must match sb-[a-f0-9]{8})
//  2. Load and validate AWS credentials
//  3. Discover sandbox via tag-based lookup (fail if not found)
//  4. Check substrate — if EC2 spot, explicitly terminate instance before destroy
//  5. Run terragrunt destroy (streams output in real time)
//  6. On success: clean up local sandbox directory
func NewDestroyCmd(cfg *config.Config) *cobra.Command {
	return NewDestroyCmdWithPublisher(cfg, nil)
}

// NewDestroyCmdWithPublisher builds the destroy command with an optional injected
// RemoteCommandPublisher. Pass nil to use the real AWS-backed publisher.
// Used in tests to inject a mock publisher for --remote path testing.
func NewDestroyCmdWithPublisher(cfg *config.Config, pub RemoteCommandPublisher) *cobra.Command {
	var awsProfile string
	var yes bool
	var verbose bool
	var remote bool

	cmd := &cobra.Command{
		Use:     "destroy <sandbox-id | #number>",
		Aliases: []string{"kill"},
		Short:   "Destroy a provisioned sandbox",
		Long:    helpText("destroy"),
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			sandboxID, err := ResolveSandboxID(ctx, cfg, args[0])
			if err != nil {
				return err
			}
			if !yes {
				fmt.Printf("Destroy sandbox %s? This cannot be undone. [y/N] ", sandboxID)
				var answer string
				fmt.Scanln(&answer)
				if answer != "y" && answer != "Y" && answer != "yes" {
					fmt.Println("Aborted.")
					return nil
				}
			}
			// Docker substrates always destroy locally — remote Lambda can't reach local containers.
			// SLCK-12 fix (Plan 63.1-02 Option A): run Slack teardown locally BEFORE dispatching
			// the remote destroy event, because the Lambda handler has no Slack code. The operator
			// workstation already holds the signing key and IAM perms, matching the local-path trust
			// model. Failures are non-fatal — Slack issues never block destroy.
			if remote {
				remoteAWSCfg, remoteAWSErr := awspkg.LoadAWSConfig(ctx, "klanker-terraform")
				if remoteAWSErr == nil {
					dynClient := dynamodbpkg.NewFromConfig(remoteAWSCfg)
					if meta, metaErr := awspkg.ReadSandboxMetadataDynamo(ctx, dynClient, cfg.GetSandboxTableName(), sandboxID); metaErr == nil {
						if inFlightErr := refuseDestroyDuringCreate(sandboxID, meta, time.Now()); inFlightErr != nil {
							return inFlightErr
						}
						if meta.Substrate == "docker" {
							remote = false
							fmt.Printf("  [info] Docker substrate — destroying locally\n")
						} else {
							// Still remote: run Slack teardown locally before dispatch.
							runSlackTeardown(ctx, remoteAWSCfg, meta, cfg.GetSsmPrefix())
						}
					}
				}
			}
			if remote {
				publisher := pub
				if publisher == nil {
					publisher = newRealRemotePublisher(cfg)
				}
				return publisher.PublishSandboxCommand(ctx, sandboxID, "destroy")
			}
			if awsProfile == "" {
				awsProfile = "klanker-terraform"
			}
			return runDestroy(cfg, sandboxID, awsProfile, yes, verbose)
		},
	}

	cmd.Flags().StringVar(&awsProfile, "aws-profile", "klanker-terraform",
		"AWS CLI profile to use")
	cmd.Flags().BoolVar(&yes, "yes", false,
		"Skip confirmation prompt")
	cmd.Flags().BoolVar(&verbose, "verbose", false,
		"Show full terragrunt/terraform output")
	cmd.Flags().BoolVar(&remote, "remote", true,
		"Trigger destroy via Lambda (EventBridge) instead of local terragrunt (default: true, forced off for docker substrate)")

	return cmd
}

func runDestroy(cfg *config.Config, sandboxID, awsProfile string, force bool, verbose bool) error {
	ctx := context.Background()

	// Suppress structured JSON log output when not verbose.
	if !verbose {
		origLogger := log.Logger
		log.Logger = zerolog.New(io.Discard)
		defer func() { log.Logger = origLogger }()
	}

	// Step 1: Validate sandbox ID format
	if !sandboxIDPattern.MatchString(sandboxID) {
		return fmt.Errorf("invalid sandbox ID %q: must match format {prefix}-[a-f0-9]{8}", sandboxID)
	}

	// Step 2: Load AWS config and validate credentials
	awsCfg, err := awspkg.LoadAWSConfig(ctx, awsProfile)
	if err != nil {
		return fmt.Errorf("failed to load AWS config (profile=%s): %w", awsProfile, err)
	}
	if err := awspkg.ValidateCredentials(ctx, awsCfg); err != nil {
		return fmt.Errorf("AWS credential validation failed — check that profile %q is configured: %w", awsProfile, err)
	}

	// Step 2b: Check lock guard — block destroy if sandbox is locked.
	// Uses cfg.StateBucket; fail-open if bucket not configured or metadata missing.
	if err := CheckSandboxLock(ctx, cfg, sandboxID); err != nil {
		return err
	}

	// Step 2b2: Best-effort eBPF cleanup — no-op on non-Linux or proxy-mode sandboxes.
	// On Linux: removes pinned BPF programs and maps from bpffs if IsPinned is true.
	// For remote destroy (operator laptop): this is a no-op; bpffs is cleaned up
	// automatically when the EC2 instance is terminated (bpffs is an in-memory filesystem).
	cleanupEBPF(sandboxID, log.Logger)

	// Step 2c: Check metadata for docker substrate — route before tag-based lookup.
	// Docker sandboxes have no AWS-tagged EC2/ECS resources, so tag lookup would fail.
	// Primary: DynamoDB; fallback: S3 on ResourceNotFoundException.
	//
	// The read result is hoisted to earlyMeta (function scope) rather than staying
	// scoped to this block — Phase 126 needs it again below to resolve the sandbox's
	// launch-account link before the account-scoped tag lookup runs (Pattern 5 /
	// Pitfall 3: FindSandboxByID can only ever see the home account, so a
	// linked-account sandbox must be recognized from this row, not from tags).
	var earlyMeta *awspkg.SandboxMetadata
	{
		dynamoClientEarly := dynamodbpkg.NewFromConfig(awsCfg)
		meta, metaErr := awspkg.ReadSandboxMetadataDynamo(ctx, dynamoClientEarly, cfg.GetSandboxTableName(), sandboxID)
		if metaErr != nil {
			var rnf *dynamodbtypes.ResourceNotFoundException
			if errors.As(metaErr, &rnf) {
				stateBucket := cfg.StateBucket
				if stateBucket == "" {
					stateBucket = os.Getenv("KM_STATE_BUCKET")
				}
				if stateBucket != "" {
					s3ClientEarly := s3.NewFromConfig(awsCfg)
					if m, s3Err := awspkg.ReadSandboxMetadata(ctx, s3ClientEarly, stateBucket, sandboxID); s3Err == nil {
						meta = m
						metaErr = nil
					}
				}
			}
		}
		if metaErr == nil && meta != nil {
			if inFlightErr := refuseDestroyDuringCreate(sandboxID, meta, time.Now()); inFlightErr != nil {
				return inFlightErr
			}
			earlyMeta = meta
			if meta.Substrate == "docker" {
				return runDestroyDocker(ctx, cfg, awsCfg, sandboxID, verbose)
			}
		}
		// If metadata not found (metaErr != nil) or substrate is not docker, proceed
		// with the normal Terragrunt path — a metadata-read failure leaves earlyMeta
		// nil, which is exactly today's (Phase 125) home-account behavior: it must
		// never block a destroy (Test 5 in 126-08's plan).
	}

	// Step 2d (Phase 126, REQ-126-TEARDOWN): resolve the sandbox's launch-account
	// link, if any, from the row just read. Dormant (nil, nil, zero AWS calls beyond
	// what destroyLaunchContext itself performs) for a home-account sandbox or a
	// sandbox whose row could not be read at all.
	var launchTarget *LaunchTarget
	if earlyMeta != nil && earlyMeta.LaunchAccount != "" {
		ssmClientForLaunch := ssm.NewFromConfig(awsCfg)
		lt, ltErr := destroyLaunchContext(ctx, cfg, earlyMeta, &productionSSMParamStore{client: ssmClientForLaunch})
		if ltErr != nil {
			return fmt.Errorf("resolve launch account for sandbox %s: %w", sandboxID, ltErr)
		}
		launchTarget = lt
	}

	// Step 3: Discover sandbox via tag-based lookup. The home-account tagging API
	// cannot see a resource living in a linked account (Pattern 5) — a not-found
	// result here is EXPECTED, not fatal, exactly when launchTarget is set.
	tagClient := resourcegroupstaggingapi.NewFromConfig(awsCfg)
	location, findErr := awspkg.FindSandboxByID(ctx, tagClient, sandboxID)
	location, err = destroyDiscoveryOutcome(sandboxID, location, findErr, launchTarget)
	if err != nil {
		return err
	}

	fmt.Print(destroyStartMessage(sandboxID, location, launchTarget))

	// Step 4: Locate sandbox directory by scanning region directories
	repoRoot := findRepoRoot()
	sandboxDir, regionLabel := findSandboxDir(repoRoot, sandboxID)

	if sandboxDir == "" {
		// Not found locally — determine region from the link record for a linked
		// sandbox (the home-account tag inspection found nothing to determine it
		// from), or from AWS resource tags otherwise, and recreate the directory.
		regionLabel = resolveDestroyRegionLabel(location, launchTarget)
		log.Debug().Str("regionLabel", regionLabel).Msg("sandbox directory not found locally — recreating from template")
		var createErr error
		sandboxDir, createErr = terragrunt.CreateSandboxDir(repoRoot, regionLabel, sandboxID)
		if createErr != nil {
			return fmt.Errorf("failed to recreate sandbox directory for destroy: %w", createErr)
		}
		// Write minimal service.hcl with all fields needed by terragrunt.hcl for destroy.
		// substrate_module and module_inputs are required by the sandbox terragrunt.hcl
		// template. The three launch-account locals (Phase 126) are emitted only when
		// launchTarget is set — a home sandbox's synthesized file stays byte-identical
		// to Phase 125's.
		minimalHCL := synthesizeDestroyServiceHCL(sandboxID, regionLabel, launchTarget)
		if populateErr := terragrunt.PopulateSandboxDir(sandboxDir, minimalHCL, ""); populateErr != nil {
			_ = terragrunt.CleanupSandboxDir(sandboxDir)
			return fmt.Errorf("failed to populate sandbox directory for destroy: %w", populateErr)
		}
	}
	_ = regionLabel // used above for directory creation

	// Export config-derived env vars so terragrunt's site.hcl resolves the
	// backend bucket against the operator's resource_prefix (tf-{prefix}-state-{region})
	// instead of the default "km" prefix. Without this, non-default installs hit
	// 403 HeadBucket on terragrunt apply/destroy. Same pattern as runInit / slack.go.
	ExportTerragruntEnvVars(cfg)

	// Step 5: For EC2 substrate, explicitly terminate spot instance before destroy.
	// Critical: aws_spot_instance_request destroy cancels the spot REQUEST but leaves
	// the actual EC2 instance running. Explicit termination is required (Pitfall 1).
	runner := terragrunt.NewRunner(awsProfile, repoRoot)
	runner.Verbose = verbose
	outputs, outputErr := runner.Output(ctx, sandboxDir)
	if outputErr == nil {
		// Try to get spot instance ID — if present, this is an EC2 spot sandbox
		instanceID, spotErr := awspkg.GetSpotInstanceID(outputs)
		if spotErr == nil && instanceID != "" {
			log.Debug().Str("instanceID", instanceID).Msg("terminating EC2 spot instance before destroy")
			fmt.Printf("Terminating EC2 spot instance %s...\n", instanceID)
			ec2Client := ec2.NewFromConfig(awsCfg)
			if err := awspkg.TerminateSpotInstance(ctx, ec2Client, instanceID); err != nil {
				// Log warning but don't fail — the destroy may still succeed
				log.Warn().Err(err).Str("instanceID", instanceID).
					Msg("failed to terminate spot instance; proceeding with destroy anyway")
			}
		}
		// If spot_instance_id not found: ECS or on-demand EC2 — skip termination
	} else {
		log.Debug().Err(outputErr).Msg("could not get terragrunt output before destroy — skipping spot termination")
	}

	// Step 6: Cancel EventBridge schedules (TTL, budget) so they don't fire after resources are gone.
	// Idempotent — DeleteTTLSchedule ignores ResourceNotFoundException.
	// Done before terragrunt destroy so schedules are cancelled even if destroy partially fails.
	schedulerClient := scheduler.NewFromConfig(awsCfg)
	if err := awspkg.DeleteTTLSchedule(ctx, schedulerClient, sandboxID, cfg.GetResourcePrefix()); err != nil {
		log.Warn().Err(err).Str("sandbox_id", sandboxID).Msg("failed to delete TTL schedule (non-fatal)")
	}
	// Clean up budget schedule ({prefix}-budget-{sandbox-id}).
	budgetScheduleName := cfg.GetResourcePrefix() + "-budget-" + sandboxID
	if _, err := schedulerClient.DeleteSchedule(ctx, &scheduler.DeleteScheduleInput{
		Name: aws.String(budgetScheduleName),
	}); err != nil {
		if !strings.Contains(err.Error(), "ResourceNotFoundException") && !strings.Contains(err.Error(), "not found") {
			log.Warn().Err(err).Str("schedule", budgetScheduleName).Msg("failed to delete budget schedule (non-fatal)")
		}
	}

	// Step 7: Attempt to load sandbox profile from S3 for artifact upload.
	// Profile is stored during km create at artifacts/{sandbox-id}/.km-profile.yaml.
	// If unavailable (missing or S3 unreachable), artifact upload is skipped with a warning.
	artifactBucket := cfg.ArtifactsBucket
	if artifactBucket == "" {
		artifactBucket = os.Getenv("KM_ARTIFACTS_BUCKET")
	}
	s3Client := s3.NewFromConfig(awsCfg)
	var sandboxProfile *profilepkg.SandboxProfile
	profileBytes, profileLoadErr := downloadProfileFromS3(ctx, s3Client, artifactBucket, sandboxID)
	if profileLoadErr != nil {
		log.Warn().Err(profileLoadErr).Msg("could not load sandbox profile from S3; skipping artifact upload in destroy path")
	} else {
		sandboxProfile, _ = profilepkg.Parse(profileBytes)
	}

	// Step 7b: Destroy the budget-enforcer BEFORE the main sandbox.
	// The budget-enforcer Lambda depends on sandbox resources (IAM role, instance ID),
	// so it must be destroyed first to avoid dangling references.
	// Non-fatal: proceed with main sandbox destroy even if enforcer destroy fails.
	budgetEnforcerDir := filepath.Join(sandboxDir, "budget-enforcer")
	if _, statErr := os.Stat(budgetEnforcerDir); statErr == nil {
		fmt.Printf("Destroying budget enforcer for sandbox %s...\n", sandboxID)
		if beErr := runner.Destroy(ctx, budgetEnforcerDir); beErr != nil {
			log.Warn().Err(beErr).Str("sandbox_id", sandboxID).
				Msg("budget-enforcer destroy failed (non-fatal — proceeding with main sandbox destroy)")
		} else {
			log.Info().Str("sandbox_id", sandboxID).Msg("budget enforcer destroyed")
		}
	}

	// Step 7c: Destroy github-token resources BEFORE the main sandbox.
	// Non-fatal: proceed with main sandbox destroy even if github-token cleanup fails.
	// Cleanup is idempotent — ParameterNotFound is swallowed.
	githubTokenDir := filepath.Join(sandboxDir, "github-token")
	ssmClient := ssm.NewFromConfig(awsCfg)
	if _, statErr := os.Stat(githubTokenDir); statErr == nil {
		fmt.Printf("Destroying GitHub token resources for sandbox %s...\n", sandboxID)
		if ghErr := runner.Destroy(ctx, githubTokenDir); ghErr != nil {
			log.Warn().Err(ghErr).Str("sandbox_id", sandboxID).
				Msg("github-token terragrunt destroy failed — falling back to SDK cleanup")
			cleanupGitHubTokenResources(ctx, awsCfg, sandboxID, cfg.GetResourcePrefix())
		} else {
			log.Info().Str("sandbox_id", sandboxID).Msg("github-token refresher Lambda destroyed")
		}
	} else {
		// No local Terragrunt dir — clean up via SDK (remote destroy, TTL handler, etc).
		fmt.Printf("Cleaning up GitHub token resources for sandbox %s (SDK fallback)...\n", sandboxID)
		cleanupGitHubTokenResources(ctx, awsCfg, sandboxID, cfg.GetResourcePrefix())
	}
	// Always attempt SSM cleanup (parameter may exist even if github-token dir is gone).
	// SSM path format: /sandbox/%s/github-token (scoped under /{prefix} by SandboxParameterPath).
	githubTokenParam := awspkg.SandboxParameterPath(cfg.GetResourcePrefix(), sandboxID, "github-token")
	if _, delErr := ssmClient.DeleteParameter(ctx, &ssm.DeleteParameterInput{
		Name: aws.String(githubTokenParam),
	}); delErr != nil {
		// Swallow ParameterNotFound — idempotent for retries.
		var notFound *ssmtypes.ParameterNotFound
		if !errors.As(delErr, &notFound) {
			log.Warn().Err(delErr).Str("sandbox_id", sandboxID).
				Msg("failed to delete GitHub token SSM parameter (non-fatal)")
		}
	} else {
		log.Info().Str("sandbox_id", sandboxID).Str("param", githubTokenParam).
			Msg("GitHub token SSM parameter deleted")
	}
	fmt.Printf("GitHub token resources cleaned up for %s\n", sandboxID)

	// Step 7d: Save the sandbox's process-exec trace over SSM WHILE THE
	// INSTANCE IS STILL RUNNING, before terraform destroy removes its
	// networking. See saveExecTraceBeforeDestroy for why km-execlog.service's
	// own ExecStopPost cannot be relied on here. Best-effort — never blocks
	// or fails destroy.
	saveExecTraceBeforeDestroy(ctx, ec2.NewFromConfig(awsCfg), ssmClient, sandboxID)

	// Step 8: Run terragrunt destroy (streams output in real time)
	// If destroy fails, check if it was a state lock error and offer to retry.
	destroyFunc := func(dCtx context.Context, sid string) error {
		// Capture stderr to detect lock errors while still streaming to terminal.
		var stderrBuf strings.Builder
		err := runner.DestroyWithStderr(dCtx, sandboxDir, &stderrBuf)
		if err != nil && strings.Contains(stderrBuf.String(), "Error acquiring the state lock") {
			shouldClear := force
			if !shouldClear {
				fmt.Printf("\nState lock detected. This is usually a stale lock from a failed Lambda or previous operation.\n")
				fmt.Printf("Clear lock and retry destroy? [y/N] ")
				var answer string
				fmt.Scanln(&answer)
				shouldClear = answer == "y" || answer == "Y" || answer == "yes"
			}
			if shouldClear {
				fmt.Printf("Retrying destroy with -lock=false...\n")
				return runner.DestroyForceUnlock(dCtx, sandboxDir)
			}
		}
		return err
	}
	uploadFunc := func(uCtx context.Context, sid string) error {
		if sandboxProfile == nil || sandboxProfile.Spec.Artifacts == nil || len(sandboxProfile.Spec.Artifacts.Paths) == 0 {
			return nil
		}
		_, _, err := awspkg.UploadArtifacts(uCtx, s3Client, artifactBucket, sid,
			sandboxProfile.Spec.Artifacts.Paths, sandboxProfile.Spec.Artifacts.MaxSizeMB)
		return err
	}
	// Step 8 (continued): build SES client for notification callback.
	emailDomain := cfg.GetEmailDomain()
	sesClient := sesv2.NewFromConfig(awsCfg)

	callbacks := lifecycle.TeardownCallbacks{
		Destroy:         destroyFunc,
		UploadArtifacts: uploadFunc,
		OnNotify: func(nCtx context.Context, sid string, event string) error {
			operatorEmail := cfg.OperatorEmail
			if operatorEmail == "" {
				operatorEmail = os.Getenv("KM_OPERATOR_EMAIL")
			}
			if operatorEmail == "" {
				return nil
			}
			return awspkg.SendLifecycleNotification(nCtx, sesClient, operatorEmail, sid, event, emailDomain)
		},
	}
	if err := lifecycle.ExecuteTeardown(ctx, "destroy", sandboxID, callbacks); err != nil {
		return fmt.Errorf("terragrunt destroy failed for sandbox %s: %w", sandboxID, err)
	}

	// Step 8a: Finalize MLflow run record (OBSV-09).
	// Non-fatal: destroy has already succeeded.
	if mlflowErr := awspkg.FinalizeMLflowRun(ctx, s3Client, artifactBucket, sandboxID, "klanker-maker",
		awspkg.MLflowMetrics{
			ExitStatus: 0,
		}); mlflowErr != nil {
		log.Warn().Err(mlflowErr).Str("sandbox_id", sandboxID).
			Msg("failed to finalize MLflow run record (non-fatal)")
	} else {
		log.Info().Str("sandbox_id", sandboxID).Msg("MLflow run finalized")
	}

	// Step 9: Clean up local sandbox directory
	if err := terragrunt.CleanupSandboxDir(sandboxDir); err != nil {
		log.Warn().Err(err).Str("sandboxDir", sandboxDir).Msg("failed to clean up local sandbox directory")
	}

	// Step 10: Clean up SES email identity (idempotent — swallows NotFoundException).
	if err := awspkg.CleanupSandboxEmail(ctx, sesClient, sandboxID, emailDomain); err != nil {
		log.Warn().Err(err).Msg("failed to cleanup sandbox email (non-fatal)")
	}

	// Step 11: Clean up sandbox identity (SSM signing key + DynamoDB identity row).
	// Non-fatal: idempotent — swallows ParameterNotFound for SSM and DeleteItem is a no-op for missing rows.
	{
		identitySSMClient := ssm.NewFromConfig(awsCfg)
		identityDynClient := dynamodbpkg.NewFromConfig(awsCfg)
		identityTableName := cfg.IdentityTableName
		if identityTableName == "" {
			identityTableName = cfg.GetResourcePrefix() + "-identities"
		}
		if identErr := awspkg.CleanupSandboxIdentity(ctx, identitySSMClient, identityDynClient, identityTableName, cfg.GetResourcePrefix(), sandboxID); identErr != nil {
			log.Warn().Err(identErr).Str("sandbox_id", sandboxID).
				Msg("failed to cleanup sandbox identity (non-fatal)")
		} else {
			log.Info().Str("sandbox_id", sandboxID).Msg("sandbox identity cleaned up")
		}
	}

	// Step 12: Delete sandbox metadata from DynamoDB (with S3 fallback) so km list no longer shows it.
	{
		dynamoClientDel := dynamodbpkg.NewFromConfig(awsCfg)
		tableName := cfg.GetSandboxTableName()
		// Read existing metadata to check for alias AND for Slack teardown — non-fatal if read fails.
		if existingMeta, readErr := awspkg.ReadSandboxMetadataDynamo(ctx, dynamoClientDel, tableName, sandboxID); readErr == nil {
			if existingMeta.Alias != "" {
				fmt.Printf("Alias freed: %s\n", existingMeta.Alias)
			}
			// Phase 97-03: drain GitHub inbound queue BEFORE other teardown steps.
			// Non-fatal: each step is best-effort; destroy has already succeeded.
			if existingMeta.GithubInboundQueueURL != "" {
				sqsRegionForGH := existingMeta.Region
				if sqsRegionForGH == "" {
					sqsRegionForGH = awsCfg.Region
				}
				sqsClientForGH, sqsGHErr := awspkg.NewSQSClient(ctx, sqsRegionForGH)
				if sqsGHErr != nil {
					log.Warn().Err(sqsGHErr).Str("sandbox_id", sandboxID).
						Msg("github drain: failed to init SQS client (non-fatal)")
				} else {
					ssmClientForGH := ssm.NewFromConfig(awsCfg)
					drainGitHubInbound(ctx, githubDestroyInboundDeps{
						SandboxID:      sandboxID,
						ResourcePrefix: cfg.GetResourcePrefix(),
						QueueURL:       existingMeta.GithubInboundQueueURL,
						SQS:            sqsClientForGH,
						DeleteSSMParameter: func(dctx context.Context, name string) error {
							_, derr := ssmClientForGH.DeleteParameter(dctx, &ssm.DeleteParameterInput{
								Name: aws.String(name),
							})
							if derr != nil {
								var notFound *ssmtypes.ParameterNotFound
								if errors.As(derr, &notFound) {
									return nil
								}
							}
							return derr
						},
					})
				}
			}

			// Phase 127: drain webhook inbound queue BEFORE other teardown steps.
			// Non-fatal: each step is best-effort; destroy has already succeeded.
			if existingMeta.WebhookInboundQueueURL != "" {
				sqsRegionForWebhook := existingMeta.Region
				if sqsRegionForWebhook == "" {
					sqsRegionForWebhook = awsCfg.Region
				}
				sqsClientForWebhook, sqsWebhookErr := awspkg.NewSQSClient(ctx, sqsRegionForWebhook)
				if sqsWebhookErr != nil {
					log.Warn().Err(sqsWebhookErr).Str("sandbox_id", sandboxID).
						Msg("webhook drain: failed to init SQS client (non-fatal)")
				} else {
					ssmClientForWebhook := ssm.NewFromConfig(awsCfg)
					drainWebhookInbound(ctx, webhookDestroyInboundDeps{
						SandboxID:      sandboxID,
						ResourcePrefix: cfg.GetResourcePrefix(),
						QueueURL:       existingMeta.WebhookInboundQueueURL,
						SQS:            sqsClientForWebhook,
						DeleteSSMParameter: func(dctx context.Context, name string) error {
							_, derr := ssmClientForWebhook.DeleteParameter(dctx, &ssm.DeleteParameterInput{
								Name: aws.String(name),
							})
							if derr != nil {
								var notFound *ssmtypes.ParameterNotFound
								if errors.As(derr, &notFound) {
									return nil
								}
							}
							return derr
						},
					})
				}
			}

			// Phase 67-07: drain Slack-inbound queue and thread rows BEFORE the
			// Phase 63 final-post + archive so the final "destroyed" message lands
			// while the channel still exists.
			// Non-fatal: each step is best-effort; destroy has already succeeded.
			if existingMeta.SlackInboundQueueURL != "" {
				sqsRegionForDrain := existingMeta.Region
				if sqsRegionForDrain == "" {
					sqsRegionForDrain = awsCfg.Region
				}
				sqsClientForDrain, sqsClientErr := awspkg.NewSQSClient(ctx, sqsRegionForDrain)
				if sqsClientErr != nil {
					log.Warn().Err(sqsClientErr).Str("sandbox_id", sandboxID).
						Msg("drain: failed to init SQS client (non-fatal)")
				} else {
					ssmClientForDrain := ssm.NewFromConfig(awsCfg)
					drainDeps := destroyInboundDeps{
						SandboxID:             sandboxID,
						ResourcePrefix:        cfg.GetResourcePrefix(),
						QueueURL:              existingMeta.SlackInboundQueueURL,
						ChannelID:             existingMeta.SlackChannelID,
						SQS:                   sqsClientForDrain,
						DDB:                   dynamoClientDel,
						SlackThreadsTableName: cfg.GetSlackThreadsTableName(),
						StopPoller:            makeStopPoller(ssmClientForDrain),
						WaitForAgentRunIdle:   makeWaitForAgentRunIdle(ssmClientForDrain),
						DeleteSSMParameter: func(dctx context.Context, name string) error {
							_, err := ssmClientForDrain.DeleteParameter(dctx, &ssm.DeleteParameterInput{
								Name: aws.String(name),
							})
							if err != nil {
								var notFound *ssmtypes.ParameterNotFound
								if errors.As(err, &notFound) {
									return nil
								}
							}
							return err
						},
					}
					drainSlackInbound(ctx, drainDeps)
				}
			}
			// Phase 63 — per-sandbox Slack archive flow (local destroy path).
			// runSlackTeardown is the shared helper; the remote path calls it before dispatch.
			// Non-fatal: destroy has already succeeded; Slack failures are WARN-logged.
			runSlackTeardown(ctx, awsCfg, existingMeta, cfg.GetSsmPrefix())
		} else {
			// S3 fallback for alias read.
			stateBucketForAlias := cfg.StateBucket
			if stateBucketForAlias == "" {
				stateBucketForAlias = os.Getenv("KM_STATE_BUCKET")
			}
			if stateBucketForAlias != "" {
				if existingMeta, s3ReadErr := awspkg.ReadSandboxMetadata(ctx, s3Client, stateBucketForAlias, sandboxID); s3ReadErr == nil {
					if existingMeta.Alias != "" {
						fmt.Printf("Alias freed: %s\n", existingMeta.Alias)
					}
				}
			}
		}
		// Delete from DynamoDB first, then S3 (both non-fatal).
		if delErr := awspkg.DeleteSandboxMetadataDynamo(ctx, dynamoClientDel, tableName, sandboxID); delErr != nil {
			var rnf *dynamodbtypes.ResourceNotFoundException
			if !errors.As(delErr, &rnf) {
				log.Warn().Err(delErr).Str("sandbox_id", sandboxID).
					Msg("failed to delete sandbox metadata from DynamoDB (non-fatal)")
			}
		} else {
			log.Info().Str("sandbox_id", sandboxID).Msg("sandbox metadata deleted from DynamoDB")
		}
		// Also delete from S3 (idempotent — metadata may exist in both during migration).
		stateBucketForDel := cfg.StateBucket
		if stateBucketForDel == "" {
			stateBucketForDel = os.Getenv("KM_STATE_BUCKET")
		}
		if stateBucketForDel != "" {
			if delErr := awspkg.DeleteSandboxMetadata(ctx, s3Client, stateBucketForDel, sandboxID); delErr != nil {
				log.Debug().Err(delErr).Str("sandbox_id", sandboxID).
					Msg("S3 metadata delete (non-fatal, may not exist)")
			}
		}
	}

	// Step 12.1: Delete SOPS-encrypted bundle from S3 (Phase 89 SOPS-16).
	// Non-fatal — S3 lifecycle rule (89-02, 7-day expiry on sandboxes/ prefix) is
	// belt-and-suspenders. Always attempt regardless of whether SopsFile was set in
	// the profile (the key simply won't exist and S3 DeleteObject is idempotent).
	if artifactBucket != "" {
		deleteSopsBundleNonFatal(ctx, s3Client, artifactBucket, sandboxID)
	}

	// Step 13: Export CloudWatch logs to S3 then delete the log group.
	// Export is fire-and-forget (async in AWS) and non-fatal — deletion proceeds regardless.
	cwClient := cloudwatchlogs.NewFromConfig(awsCfg)
	if artifactBucket != "" {
		if exportErr := awspkg.ExportSandboxLogs(ctx, cwClient, sandboxID, artifactBucket, cfg.GetResourcePrefix()); exportErr != nil {
			log.Warn().Err(exportErr).Str("sandbox_id", sandboxID).
				Msg("failed to export sandbox logs to S3 (non-fatal)")
		} else {
			log.Info().Str("sandbox_id", sandboxID).Str("bucket", artifactBucket).
				Msg("sandbox logs export task initiated")
		}
	}
	if cwErr := awspkg.DeleteSandboxLogGroup(ctx, cwClient, sandboxID, cfg.GetResourcePrefix()); cwErr != nil {
		log.Warn().Err(cwErr).Str("sandbox_id", sandboxID).
			Msg("failed to delete sandbox log group (non-fatal)")
	} else {
		log.Info().Str("sandbox_id", sandboxID).Msg("sandbox log group deleted")
	}

	if lnState, lnErr := localnumber.Load(); lnErr == nil {
		localnumber.Remove(lnState, sandboxID)
		_ = localnumber.Save(lnState)
	}

	// Phase 73: clean up VS Code Remote-SSH operator state after successful AWS teardown.
	cleanupVSCodeState(sandboxID)

	fmt.Printf("Sandbox %s destroyed successfully.\n", sandboxID)

	return nil
}

// runDestroyDocker handles the full docker destroy workflow.
// It tears down a local Docker Compose sandbox without any Terragrunt involvement.
// Steps: check lock, docker compose down -v, delete IAM roles, delete S3 metadata,
// delete SSM GitHub token parameter, remove local directory.
// Each step is independent and logs warnings instead of failing hard (idempotent cleanup).
func runDestroyDocker(ctx context.Context, cfg *config.Config, awsCfg aws.Config, sandboxID string, verbose bool) error {
	// Verify this Docker sandbox is running on the local host.
	// Docker containers are local — you can see other operators' Docker sandboxes in km list
	// (shared DynamoDB) but can only destroy ones running on your machine.
	homeDir, _ := os.UserHomeDir()
	composeFile := filepath.Join(homeDir, ".km", "sandboxes", sandboxID, "docker-compose.yml")
	if _, err := os.Stat(composeFile); os.IsNotExist(err) {
		return fmt.Errorf("docker sandbox %s is not running on this host (no %s found).\n"+
			"  This sandbox may be running on another machine. Use km list to check.", sandboxID, composeFile)
	}

	fmt.Printf("Destroying docker sandbox %s...\n", sandboxID)

	region := awsCfg.Region
	if region == "" {
		region = "us-east-1"
	}

	// Step DD1: Run docker compose down -v (stops and removes containers, networks, volumes).
	composeErr := runDockerCompose(ctx, sandboxID, "down", "-v")
	if composeErr != nil {
		// Warn but continue — containers may already be gone.
		log.Warn().Err(composeErr).Str("sandbox_id", sandboxID).Msg("docker compose down failed (non-fatal)")
		fmt.Printf("  Warning: docker compose down: %v\n", composeErr)
	} else {
		fmt.Printf("  ✓ docker compose down -v completed\n")
	}

	// Step DD2: Delete IAM roles via SDK.
	iamClient := iampkg.NewFromConfig(awsCfg)
	sandboxRoleName := fmt.Sprintf("km-docker-%s-%s", sandboxID, region)
	sidecarRoleName := fmt.Sprintf("km-sidecar-%s-%s", sandboxID, region)

	for _, roleName := range []string{sandboxRoleName, sidecarRoleName} {
		// List and delete inline policies first (required before role deletion).
		listOut, listErr := iamClient.ListRolePolicies(ctx, &iampkg.ListRolePoliciesInput{
			RoleName: aws.String(roleName),
		})
		if listErr == nil {
			for _, policyName := range listOut.PolicyNames {
				_, delPolicyErr := iamClient.DeleteRolePolicy(ctx, &iampkg.DeleteRolePolicyInput{
					RoleName:   aws.String(roleName),
					PolicyName: aws.String(policyName),
				})
				if delPolicyErr != nil {
					log.Warn().Err(delPolicyErr).Str("role", roleName).Str("policy", policyName).
						Msg("failed to delete inline policy from role (non-fatal)")
				}
			}
		}
		// Delete the role (ignore NoSuchEntity).
		_, delRoleErr := iamClient.DeleteRole(ctx, &iampkg.DeleteRoleInput{
			RoleName: aws.String(roleName),
		})
		if delRoleErr != nil {
			// Swallow NoSuchEntityException — idempotent cleanup.
			errMsg := delRoleErr.Error()
			if strings.Contains(errMsg, "NoSuchEntity") || strings.Contains(errMsg, "not found") {
				log.Debug().Str("role", roleName).Msg("IAM role already deleted")
			} else {
				log.Warn().Err(delRoleErr).Str("role", roleName).Msg("failed to delete IAM role (non-fatal)")
			}
		} else {
			fmt.Printf("  ✓ IAM role deleted: %s\n", roleName)
		}
	}

	// Step DD3: Delete SSM GitHub token parameter.
	ssmClient := ssm.NewFromConfig(awsCfg)
	githubTokenParam := awspkg.SandboxParameterPath(cfg.GetResourcePrefix(), sandboxID, "github-token")
	if _, delErr := ssmClient.DeleteParameter(ctx, &ssm.DeleteParameterInput{
		Name: aws.String(githubTokenParam),
	}); delErr != nil {
		var notFound *ssmtypes.ParameterNotFound
		if !errors.As(delErr, &notFound) && !strings.Contains(delErr.Error(), "ParameterNotFound") {
			log.Warn().Err(delErr).Str("sandbox_id", sandboxID).
				Msg("failed to delete GitHub token SSM parameter (non-fatal)")
		}
	} else {
		log.Info().Str("param", githubTokenParam).Msg("GitHub token SSM parameter deleted")
	}

	// Step DD3b: Clean up github-token resources (KMS key, Lambda, EventBridge schedule,
	// IAM roles, CloudWatch log group). These are created by the github-token Terraform
	// module but the Docker destroy path doesn't run Terragrunt, so SDK cleanup is needed.
	cleanupGitHubTokenResources(ctx, awsCfg, sandboxID, cfg.GetResourcePrefix())

	// Step DD3c: Cancel EventBridge schedules (TTL, budget) so they don't fire after resources are gone.
	schedulerClient := scheduler.NewFromConfig(awsCfg)
	if err := awspkg.DeleteTTLSchedule(ctx, schedulerClient, sandboxID, cfg.GetResourcePrefix()); err != nil {
		log.Warn().Err(err).Str("sandbox_id", sandboxID).Msg("failed to delete TTL schedule (non-fatal)")
	}
	budgetScheduleName := cfg.GetResourcePrefix() + "-budget-" + sandboxID
	if _, err := schedulerClient.DeleteSchedule(ctx, &scheduler.DeleteScheduleInput{
		Name: aws.String(budgetScheduleName),
	}); err != nil {
		if !strings.Contains(err.Error(), "ResourceNotFoundException") && !strings.Contains(err.Error(), "not found") {
			log.Warn().Err(err).Str("schedule", budgetScheduleName).Msg("failed to delete budget schedule (non-fatal)")
		}
	}

	// Step DD3d: Clean up budget-enforcer resources (Lambda, IAM roles, log group).
	cleanupBudgetEnforcerResources(ctx, awsCfg, sandboxID, cfg.GetResourcePrefix())

	// Step DD3e: Clean up SES email identity.
	emailDomain := cfg.GetEmailDomain()
	sesClient := sesv2.NewFromConfig(awsCfg)
	if err := awspkg.CleanupSandboxEmail(ctx, sesClient, sandboxID, emailDomain); err != nil {
		log.Warn().Err(err).Msg("failed to cleanup sandbox email (non-fatal)")
	}

	// Step DD3f: Clean up sandbox identity (SSM signing key + DynamoDB identity row).
	{
		identitySSMClient := ssm.NewFromConfig(awsCfg)
		identityDynClient := dynamodbpkg.NewFromConfig(awsCfg)
		identityTableName := cfg.IdentityTableName
		if identityTableName == "" {
			identityTableName = cfg.GetResourcePrefix() + "-identities"
		}
		if identErr := awspkg.CleanupSandboxIdentity(ctx, identitySSMClient, identityDynClient, identityTableName, cfg.GetResourcePrefix(), sandboxID); identErr != nil {
			log.Warn().Err(identErr).Str("sandbox_id", sandboxID).
				Msg("failed to cleanup sandbox identity (non-fatal)")
		}
	}

	// Step DD4: Delete sandbox metadata from DynamoDB (and S3 fallback).
	{
		dynamoClientDD := dynamodbpkg.NewFromConfig(awsCfg)
		tableName := cfg.GetSandboxTableName()
		if delErr := awspkg.DeleteSandboxMetadataDynamo(ctx, dynamoClientDD, tableName, sandboxID); delErr != nil {
			var rnf *dynamodbtypes.ResourceNotFoundException
			if !errors.As(delErr, &rnf) {
				log.Warn().Err(delErr).Str("sandbox_id", sandboxID).
					Msg("failed to delete sandbox metadata from DynamoDB (non-fatal)")
			}
		} else {
			fmt.Printf("  ✓ DynamoDB metadata deleted\n")
		}
		// Also clean up any S3 metadata (idempotent).
		stateBucket := cfg.StateBucket
		if stateBucket == "" {
			stateBucket = os.Getenv("KM_STATE_BUCKET")
		}
		if stateBucket != "" {
			s3Client := s3.NewFromConfig(awsCfg)
			if delErr := awspkg.DeleteSandboxMetadata(ctx, s3Client, stateBucket, sandboxID); delErr != nil {
				log.Warn().Err(delErr).Str("sandbox_id", sandboxID).
					Msg("failed to delete sandbox metadata from S3 (non-fatal)")
			}
		}
	}

	// Step DD5: Remove local sandbox directory.
	homeDir, _ = os.UserHomeDir()
	sandboxLocalDir := filepath.Join(homeDir, ".km", "sandboxes", sandboxID)
	if err := os.RemoveAll(sandboxLocalDir); err != nil {
		log.Warn().Err(err).Str("dir", sandboxLocalDir).Msg("failed to remove local sandbox directory (non-fatal)")
	} else {
		fmt.Printf("  ✓ Local directory removed: %s\n", sandboxLocalDir)
	}

	if lnState, lnErr := localnumber.Load(); lnErr == nil {
		localnumber.Remove(lnState, sandboxID)
		_ = localnumber.Save(lnState)
	}

	// Phase 73: clean up VS Code Remote-SSH operator state after successful Docker teardown.
	cleanupVSCodeState(sandboxID)

	fmt.Printf("Sandbox %s destroyed successfully.\n", sandboxID)
	return nil
}

// cleanupVSCodeState removes the operator-side VS Code Remote-SSH state for a sandbox.
// Idempotent — missing files and missing ssh-config entries are non-errors (works for
// sandboxes created before Phase 73). Runs AFTER successful AWS teardown so that
// failed destroys can be retried with the keypair still on disk.
func cleanupVSCodeState(sandboxID string) {
	homeDir, herr := os.UserHomeDir()
	if herr != nil {
		log.Warn().Err(herr).Str("sandbox_id", sandboxID).
			Msg("could not locate home dir for vscode cleanup (non-fatal)")
		return
	}

	// Remove the Host km-<id> block from ~/.ssh/config.
	sshConfigPath := filepath.Join(homeDir, ".ssh", "config")
	alias := "km-" + sandboxID
	if rmErr := RemoveHost(sshConfigPath, alias); rmErr != nil {
		log.Warn().Err(rmErr).Str("sandbox_id", sandboxID).
			Msg("failed to remove ssh-config entry for vscode (non-fatal)")
	}

	// Delete ~/.km/keys/<sandbox-id> and ~/.km/keys/<sandbox-id>.pub.
	keysDir := filepath.Join(homeDir, ".km", "keys")
	for _, name := range []string{sandboxID, sandboxID + ".pub"} {
		keyFile := filepath.Join(keysDir, name)
		if err := os.Remove(keyFile); err != nil && !os.IsNotExist(err) {
			log.Warn().Err(err).Str("file", keyFile).
				Msg("failed to remove vscode key file (non-fatal)")
		}
	}
}

// execTraceEC2API is the narrow EC2 interface saveExecTraceBeforeDestroy needs
// to find a still-running instance to talk to over SSM. Implemented by
// *ec2.Client; defined here (rather than reused from elsewhere) so a fake can
// satisfy it in tests without any real AWS calls.
type execTraceEC2API interface {
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
}

// findRunningInstanceID looks up a single running EC2 instance tagged with
// this sandbox id. Returns ("", nil) — not an error — when none is running:
// that is the ordinary case for a sandbox that was already stopped, never
// provisioned as EC2 (Docker/ECS), or an orphaned row from a cold-create that
// never finished.
func findRunningInstanceID(ctx context.Context, client execTraceEC2API, sandboxID string) (string, error) {
	out, err := client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:km:sandbox-id"), Values: []string{sandboxID}},
			{Name: aws.String("instance-state-name"), Values: []string{"running"}},
		},
	})
	if err != nil {
		return "", err
	}
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			if id := aws.ToString(inst.InstanceId); id != "" {
				return id, nil
			}
		}
	}
	return "", nil
}

// saveExecTraceBeforeDestroy asks the sandbox's EC2 instance to upload its own
// process-exec trace to S3 (`km-netpolicy execs save`) over SSM WHILE IT IS
// STILL RUNNING, before terraform destroy tears down its networking.
//
// km-execlog.service's own `ExecStopPost=-/opt/km/bin/km-netpolicy execs save`
// already does this on a graceful `km stop` — verified live: two S3 objects,
// the shutdown-written one larger (it caught the shutdown's own execs). It
// does NOT work for `km destroy`: `TerminateInstances` gives a shorter grace
// window than `StopInstances`, and/or terraform destroy removes the
// instance's networking (security group, ENI, route) alongside it, so the
// shutdown-time upload has nowhere to send to — verified live: a box with a
// 1,672,598-byte local trace and confirmed-correct unit ordering still
// uploaded nothing to S3 after `km destroy`. This function sidesteps the
// shutdown window entirely by running the save while the instance is still
// fully alive and networked, before any teardown begins.
//
// Best-effort by construction and MUST NEVER block or fail destroy: a missing
// running instance (already stopped, never provisioned as EC2, or an
// orphaned/cold-create-failed row) is the ordinary case, logged at Debug —
// not a warning. An SSM send/wait failure is logged at Warn AND printed
// directly to stderr: runDestroy discards the global logger entirely unless
// `--verbose` is passed (see the `log.Logger = zerolog.New(io.Discard)` above
// in this file), so a Warn-level log line alone is invisible on the default,
// non-verbose path — exactly the path that hid this failure until it was
// found by a live measurement instead of a log. The whole operation is
// bounded by an internal timeout so a hung AWS call cannot delay teardown.
func saveExecTraceBeforeDestroy(ctx context.Context, ec2Client execTraceEC2API, ssmClient awspkg.SSMCommandRunner, sandboxID string) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	instanceID, err := findRunningInstanceID(cctx, ec2Client, sandboxID)
	if err != nil {
		log.Debug().Err(err).Str("sandbox_id", sandboxID).
			Msg("exec-trace save: could not look up running instance (non-fatal)")
		return
	}
	if instanceID == "" {
		log.Debug().Str("sandbox_id", sandboxID).
			Msg("exec-trace save: no running instance found — nothing to save")
		return
	}

	if err := awspkg.SaveExecTraceOverSSM(cctx, ssmClient, instanceID); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: exec trace save failed for %s (instance %s), proceeding with destroy: %v\n",
			sandboxID, instanceID, err)
		log.Warn().Err(err).Str("sandbox_id", sandboxID).Str("instance_id", instanceID).
			Msg("exec-trace save over SSM failed (non-fatal); proceeding with destroy")
		return
	}
	log.Info().Str("sandbox_id", sandboxID).Str("instance_id", instanceID).
		Msg("exec trace saved over SSM before destroy")
}

// cleanupGitHubTokenResources removes all resources created by the github-token
// Terraform module using SDK calls. This is the fallback for when Terragrunt
// destroy isn't available (Docker sandboxes, remote destroy, TTL handler).
// Each step is idempotent and non-fatal.
func cleanupGitHubTokenResources(ctx context.Context, awsCfg aws.Config, sandboxID string, prefix string) {
	iamClient := iampkg.NewFromConfig(awsCfg)
	kmsClient := kmspkg.NewFromConfig(awsCfg)
	lambdaClient := lambdapkg.NewFromConfig(awsCfg)
	cwClient := cloudwatchlogs.NewFromConfig(awsCfg)
	schedClient := scheduler.NewFromConfig(awsCfg)

	// 1. Delete EventBridge schedule.
	scheduleName := prefix + "-github-token-" + sandboxID
	if _, err := schedClient.DeleteSchedule(ctx, &scheduler.DeleteScheduleInput{
		Name: aws.String(scheduleName),
	}); err != nil {
		if !strings.Contains(err.Error(), "ResourceNotFoundException") && !strings.Contains(err.Error(), "not found") {
			log.Warn().Err(err).Str("schedule", scheduleName).Msg("failed to delete github-token schedule (non-fatal)")
		}
	} else {
		fmt.Printf("  ✓ EventBridge schedule deleted: %s\n", scheduleName)
	}

	// 2. Delete Lambda function.
	lambdaName := prefix + "-github-token-refresher-" + sandboxID
	if _, err := lambdaClient.DeleteFunction(ctx, &lambdapkg.DeleteFunctionInput{
		FunctionName: aws.String(lambdaName),
	}); err != nil {
		if !strings.Contains(err.Error(), "ResourceNotFoundException") && !strings.Contains(err.Error(), "not found") {
			log.Warn().Err(err).Str("function", lambdaName).Msg("failed to delete github-token Lambda (non-fatal)")
		}
	} else {
		fmt.Printf("  ✓ Lambda deleted: %s\n", lambdaName)
	}

	// 3. Delete CloudWatch log group.
	logGroupName := "/aws/lambda/" + prefix + "-github-token-refresher-" + sandboxID
	if _, err := cwClient.DeleteLogGroup(ctx, &cloudwatchlogs.DeleteLogGroupInput{
		LogGroupName: aws.String(logGroupName),
	}); err != nil {
		if !strings.Contains(err.Error(), "ResourceNotFoundException") && !strings.Contains(err.Error(), "not found") {
			log.Warn().Err(err).Str("log_group", logGroupName).Msg("failed to delete github-token log group (non-fatal)")
		}
	}

	// 4. Delete IAM roles (refresher + scheduler).
	for _, roleName := range []string{
		prefix + "-github-token-refresher-" + sandboxID,
		prefix + "-github-token-scheduler-" + sandboxID,
	} {
		// Delete inline policies.
		listOut, _ := iamClient.ListRolePolicies(ctx, &iampkg.ListRolePoliciesInput{
			RoleName: aws.String(roleName),
		})
		if listOut != nil {
			for _, policyName := range listOut.PolicyNames {
				iamClient.DeleteRolePolicy(ctx, &iampkg.DeleteRolePolicyInput{
					RoleName:   aws.String(roleName),
					PolicyName: aws.String(policyName),
				})
			}
		}
		if _, err := iamClient.DeleteRole(ctx, &iampkg.DeleteRoleInput{
			RoleName: aws.String(roleName),
		}); err != nil {
			if !strings.Contains(err.Error(), "NoSuchEntity") && !strings.Contains(err.Error(), "not found") {
				log.Warn().Err(err).Str("role", roleName).Msg("failed to delete github-token IAM role (non-fatal)")
			}
		} else {
			fmt.Printf("  ✓ IAM role deleted: %s\n", roleName)
		}
	}

	// 5. Schedule KMS key deletion and remove alias.
	kmsAlias := "alias/" + prefix + "-github-token-" + sandboxID
	descOut, err := kmsClient.DescribeKey(ctx, &kmspkg.DescribeKeyInput{
		KeyId: aws.String(kmsAlias),
	})
	if err == nil && descOut.KeyMetadata != nil {
		keyID := aws.ToString(descOut.KeyMetadata.KeyId)
		if _, schedErr := kmsClient.ScheduleKeyDeletion(ctx, &kmspkg.ScheduleKeyDeletionInput{
			KeyId:               aws.String(keyID),
			PendingWindowInDays: aws.Int32(7),
		}); schedErr != nil {
			if !strings.Contains(schedErr.Error(), "pending deletion") {
				log.Warn().Err(schedErr).Str("key", kmsAlias).Msg("failed to schedule KMS key deletion (non-fatal)")
			}
		} else {
			fmt.Printf("  ✓ KMS key scheduled for deletion: %s\n", kmsAlias)
		}
		kmsClient.DeleteAlias(ctx, &kmspkg.DeleteAliasInput{
			AliasName: aws.String(kmsAlias),
		})
	}
}

// cleanupBudgetEnforcerResources removes budget-enforcer resources for a sandbox
// via SDK calls: Lambda function, IAM roles, CloudWatch log group.
// The EventBridge schedule is handled separately (caller deletes it directly).
// All errors are non-fatal (logged as warnings) — idempotent cleanup.
func cleanupBudgetEnforcerResources(ctx context.Context, awsCfg aws.Config, sandboxID string, prefix string) {
	// Delete budget-enforcer Lambda.
	lambdaClient := lambdapkg.NewFromConfig(awsCfg)
	fnName := prefix + "-budget-enforcer-" + sandboxID
	if _, err := lambdaClient.DeleteFunction(ctx, &lambdapkg.DeleteFunctionInput{
		FunctionName: aws.String(fnName),
	}); err != nil {
		if !strings.Contains(err.Error(), "ResourceNotFoundException") && !strings.Contains(err.Error(), "not found") {
			log.Warn().Err(err).Str("function", fnName).Msg("failed to delete budget-enforcer Lambda (non-fatal)")
		}
	} else {
		fmt.Printf("  ✓ Budget-enforcer Lambda deleted: %s\n", fnName)
	}

	// Delete budget-enforcer IAM roles.
	iamClient := iampkg.NewFromConfig(awsCfg)
	for _, roleName := range []string{
		prefix + "-budget-enforcer-" + sandboxID,
		prefix + "-budget-scheduler-" + sandboxID,
	} {
		listOut, _ := iamClient.ListRolePolicies(ctx, &iampkg.ListRolePoliciesInput{
			RoleName: aws.String(roleName),
		})
		if listOut != nil {
			for _, policyName := range listOut.PolicyNames {
				iamClient.DeleteRolePolicy(ctx, &iampkg.DeleteRolePolicyInput{
					RoleName:   aws.String(roleName),
					PolicyName: aws.String(policyName),
				})
			}
		}
		if _, err := iamClient.DeleteRole(ctx, &iampkg.DeleteRoleInput{
			RoleName: aws.String(roleName),
		}); err != nil {
			if !strings.Contains(err.Error(), "NoSuchEntity") && !strings.Contains(err.Error(), "not found") {
				log.Warn().Err(err).Str("role", roleName).Msg("failed to delete budget-enforcer IAM role (non-fatal)")
			}
		}
	}

	// Delete budget-enforcer CloudWatch log group.
	cwClient := cloudwatchlogs.NewFromConfig(awsCfg)
	logGroup := "/aws/lambda/" + prefix + "-budget-enforcer-" + sandboxID
	if _, err := cwClient.DeleteLogGroup(ctx, &cloudwatchlogs.DeleteLogGroupInput{
		LogGroupName: aws.String(logGroup),
	}); err != nil {
		if !strings.Contains(err.Error(), "ResourceNotFoundException") && !strings.Contains(err.Error(), "not found") {
			log.Warn().Err(err).Str("log_group", logGroup).Msg("failed to delete budget-enforcer log group (non-fatal)")
		}
	}
}

// downloadProfileFromS3 retrieves the sandbox profile YAML stored at
// artifacts/{sandboxID}/.km-profile.yaml in the given S3 bucket.
func downloadProfileFromS3(ctx context.Context, client *s3.Client, bucket, sandboxID string) ([]byte, error) {
	key := "artifacts/" + sandboxID + "/.km-profile.yaml"
	resp, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("get profile from S3 s3://%s/%s: %w", bucket, key, err)
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// findSandboxDir scans region directories for the sandbox ID.
// Returns (sandboxDir, regionLabel) or ("", "") if not found.
func findSandboxDir(repoRoot, sandboxID string) (string, string) {
	liveDir := filepath.Join(repoRoot, "infra", "live")
	entries, err := os.ReadDir(liveDir)
	if err != nil {
		return "", ""
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		candidate := filepath.Join(liveDir, entry.Name(), "sandboxes", sandboxID)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, entry.Name()
		}
	}
	return "", ""
}

// determineRegionFromTags extracts the region label from sandbox discovery results.
func determineRegionFromTags(location *awspkg.SandboxLocation) string {
	if location == nil || len(location.ResourceARNs) == 0 {
		return ""
	}
	// Parse region from first ARN: arn:aws:<service>:<region>:<account>:...
	arn := location.ResourceARNs[0]
	parts := splitARN(arn)
	if len(parts) >= 4 {
		return compiler.RegionLabel(parts[3])
	}
	return ""
}

func splitARN(arn string) []string {
	// Simple ARN split: arn:partition:service:region:account:resource
	result := []string{}
	current := ""
	for _, c := range arn {
		if c == ':' {
			result = append(result, current)
			current = ""
		} else {
			current += string(c)
		}
	}
	result = append(result, current)
	return result
}
