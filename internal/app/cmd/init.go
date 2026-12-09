package cmd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	goyaml "github.com/goccy/go-yaml"
	"io"
	"io/fs"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	route53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ses"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	smithy "github.com/aws/smithy-go"
	"github.com/spf13/cobra"
	"github.com/whereiskurt/klanker-maker/internal/app/config"
	awspkg "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
	"github.com/whereiskurt/klanker-maker/pkg/profile"
	slackbridge "github.com/whereiskurt/klanker-maker/pkg/slack/bridge"
	"github.com/whereiskurt/klanker-maker/pkg/terragrunt"
	"github.com/whereiskurt/klanker-maker/pkg/terragrunt/planreport"
	"github.com/whereiskurt/klanker-maker/pkg/version"
	"github.com/whereiskurt/klanker-maker/pkg/wizoutpost"
	"gopkg.in/yaml.v3"
)

// InitRunner is the interface for applying Terragrunt modules.
// It is implemented by *terragrunt.Runner and by test mocks.
type InitRunner interface {
	Apply(ctx context.Context, dir string) error
	Output(ctx context.Context, dir string) (map[string]interface{}, error)
	Reconfigure(ctx context.Context, dir string) error
	// Phase 84.2 additions (consumed by RunInitPlanWithRunner):
	PlanWithOutput(ctx context.Context, dir, planFile string, stdoutBuf *bytes.Buffer) error
	ShowPlanJSON(ctx context.Context, dir, planFile string) ([]byte, error)
}

// tfDesiredVersion is the canonical terraform binary version bundled with the
// TTL handler and toolchain by `km init --lambdas` / `km init --sidecars`.
//
// Phase 84.4.1: promoted from a local var in downloadTerraform to a package-level
// constant so that terraformIsCurrent() can compare against it without calling
// the downloaded binary (cross-arch exec problem on macOS → linux/arm64 binary).
//
// Closes TERRAFORM-VERSION-CACHE-INVALIDATION.
const tfDesiredVersion = "1.9.8"

// Compile-time assertion: *terragrunt.Runner must satisfy InitRunner.
// If Plan 03 methods are missing this fails at build, not at runtime.
var _ InitRunner = (*terragrunt.Runner)(nil)

// SESPreflightFunc is a function that validates the shared SES rule set exists
// before the regional ses module applies. It is called by RunInitWithRunner
// immediately before the ses module apply step.
//
// The default implementation calls SES ListReceiptRuleSets via the production
// AWS config. Tests replace this variable with a mock to avoid real AWS calls.
//
// Signature: func(ctx context.Context) error
// Returns nil when the preflight passes (rule set exists).
// Returns an actionable error when the shared rule set is missing.
type SESPreflightFunc func(ctx context.Context) error

// InitSESPreflight is the package-level SES preflight function used by RunInitWithRunner.
// Tests replace this variable to exercise the "missing rule set" branch.
var InitSESPreflight SESPreflightFunc = defaultSESPreflight

// PublishOperatorIdentityHook, when non-nil, is invoked by RunInitWithRunner
// IMMEDIATELY AFTER the dynamodb-identities module applies successfully — NOT at the
// end of init. runInit sets it (to ensureOperatorIdentity bound to cfg+awsCfg) so the
// operator public-key row is published as soon as the {prefix}-identities table exists,
// decoupled from full-fleet apply success. Before this, the publish ran only at the end
// of init (Step 5); a wedge on ANY later module (e.g. a dynamodb-slack-threads GSI
// backfill exceeding its timeout) aborted init first and stranded the publish, leaving
// the operator with a private key in SSM but no public-key row → km slack test returned
// unknown_sender (incident 2026-06-14). Nil → skipped (the test/default zero value).
var PublishOperatorIdentityHook func(ctx context.Context) error

// InitNATDisableGuardHook, when non-nil, is invoked by RunInitWithRunner
// IMMEDIATELY BEFORE the network module's Apply — a pre-apply gate scoped to that
// module only, mirroring the InitSESPreflight pattern. runInit binds it (closed
// over cfg + awsCfg + repoRoot + region, via checkNATDisableGuardBeforeApply in
// init_nat_guard.go) so a NAT-disabling apply that would strand a running private
// sandbox's egress is refused before terraform ever runs (T-125-17). Nil (the
// test/default zero value) skips the check entirely.
var InitNATDisableGuardHook func(ctx context.Context) error

// PublishWebhookBridgeURLHook, when non-nil, is invoked by RunInitWithRunner and
// RunInitScopedWithRunner IMMEDIATELY AFTER the lambda-webhook-bridge module
// applies successfully, with the module's function_url output. runInit /
// runInitScoped bind it (closed over cfg + awsCfg) to write the URL to SSM
// {prefix}config/webhooks/bridge-url — mirroring {prefix}config/github/bridge-url
// (checkGitHubBridgeURL). Unlike GitHub/Slack/H1, the generic webhook bridge has
// no `km webhooks init` CLI verb by design (config-only feature), so `km init`
// itself is the ONLY path that can ever record this value; without this hook an
// operator would have no way to learn the URL to paste into a source's
// integration (e.g. Wiz), and a later `km doctor` check
// (`{prefix}config/webhooks/bridge-url`) would WARN forever. Nil (the test/
// default zero value) skips the publish entirely.
var PublishWebhookBridgeURLHook func(ctx context.Context, functionURL string) error

// RunInitPlanFunc is the package-level entry point for km init --plan, exported as a
// var so cmd_test can override it with a mock to verify routing without needing real
// AWS credentials / a real terragrunt binary. The default implementation is runInitPlan.
//
// Phase 84.2 test seam — mirrors ApplyTerragruntFunc (bootstrap.go) and InitSESPreflight
// (init.go). The var is initialized after runInitPlan is defined (init.go near
// RunInitWithRunner), so the zero-value is nil until then; Go initializes package vars
// in declaration order, so both runInitPlan and RunInitPlanFunc must be in the same
// file (this file) to guarantee ordering.
var RunInitPlanFunc = runInitPlan

// BuildLambdaZipsFunc is the testable seam for buildLambdaZips. Tests override
// this var to capture or mock the Lambda zip build step without invoking the real
// cross-compiler. The default points to the real buildLambdaZips implementation.
// Exported so cmd_test (external test package) can override it, mirroring the
// RunInitPlanFunc pattern above.
var BuildLambdaZipsFunc = buildLambdaZips

// scopedCheapAllowlist is the Tier-1 set of modules that km init --only / sugar
// aliases may target without a plan-gate preflight. These are the bridge Lambdas
// and the email handler — all have bounded, non-destructive apply semantics.
var scopedCheapAllowlist = []string{
	"lambda-github-bridge", "lambda-slack-bridge", "lambda-h1-bridge", "email-handler",
	// Phase 127: generic webhook ingress bridge — same bounded, non-destructive
	// apply semantics as the other bridge Lambdas.
	"lambda-webhook-bridge",
	// Wiz Outpost connector: IAM roles + CloudFormation-equivalent resources only;
	// bounded, non-destructive apply semantics.
	"wiz-outpost-connector",
}

// scopedGatedAllowlist is the Tier-2 set of modules that km init --only may target
// but which require a plan-gate preflight before apply (ses owns the consolidated
// S3 bucket policy and its replaces can be destructive).
var scopedGatedAllowlist = []string{"ses"}

// isScopedGated reports whether name is a Tier-2 (plan-gated) module.
func isScopedGated(name string) bool {
	for _, m := range scopedGatedAllowlist {
		if m == name {
			return true
		}
	}
	return false
}

// ResolveScopedModule maps --only / sugar alias flags to a single canonical module
// name and validates it against the combined scoped allowlist.
//
// Rules:
//   - At most one of {onlyVal != "", github, slack, h1, email, webhooks, wiz} may be
//     set; >1 → error.
//   - None set → ("", nil): no scoped request; caller falls through to normal init.
//   - Sugar alias bools map to: github→lambda-github-bridge, slack→lambda-slack-bridge,
//     h1→lambda-h1-bridge, email→email-handler, webhooks→lambda-webhook-bridge, wiz→wiz-outpost-connector.
//   - onlyVal is used verbatim as the candidate module name.
//   - Candidate must be in scopedCheapAllowlist ∪ scopedGatedAllowlist; otherwise error
//     listing the allowed set.
//
// Exported so cmd_test (external test package) can call it directly in unit tests.
func ResolveScopedModule(onlyVal string, github, slack, h1, email, webhooks, wiz bool) (string, error) {
	// Count how many entry points are set.
	setCount := 0
	if onlyVal != "" {
		setCount++
	}
	if github {
		setCount++
	}
	if slack {
		setCount++
	}
	if h1 {
		setCount++
	}
	if email {
		setCount++
	}
	if webhooks {
		setCount++
	}
	if wiz {
		setCount++
	}
	if setCount > 1 {
		return "", fmt.Errorf("at most one of --only/--github/--slack/--h1/--email/--webhooks/--wiz may be set")
	}
	if setCount == 0 {
		return "", nil
	}

	// Resolve alias bools to canonical module name.
	candidate := onlyVal
	switch {
	case github:
		candidate = "lambda-github-bridge"
	case slack:
		candidate = "lambda-slack-bridge"
	case h1:
		candidate = "lambda-h1-bridge"
	case email:
		candidate = "email-handler"
	case webhooks:
		candidate = "lambda-webhook-bridge"
	case wiz:
		candidate = "wiz-outpost-connector"
	}

	// Validate candidate against the combined allowlist.
	allowed := append(append([]string{}, scopedCheapAllowlist...), scopedGatedAllowlist...)
	for _, m := range allowed {
		if m == candidate {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("unknown --only module %q; allowed: %s (gated, via --only only: %s)",
		candidate,
		strings.Join(scopedCheapAllowlist, ", "),
		strings.Join(scopedGatedAllowlist, ", "))
}

// scopedGateFunc is the Tier-2 (ses) pre-apply destroy-class gate.
// It runs planModule for the single target module, evaluates with
// planreport.Evaluate, and — for the ses module — also replicates the
// InitSESPreflight + runner.Reconfigure step from RunInitWithRunner:1845-1870.
//
// The gate runs BEFORE the dryRun/apply branch so that --only ses --dry-run
// (the default) still surfaces trips without applying.
var scopedGateFunc = func(ctx context.Context, runner InitRunner, m regionalModule, acceptDestroys bool) error {
	report, err := planModule(ctx, runner, m, false)
	if err != nil {
		return fmt.Errorf("planning %s: %w", m.name, err)
	}
	result := planreport.Evaluate([]planreport.Report{report}, acceptDestroys)
	invoker := fmt.Sprintf("km init --only %s", m.name)
	if result.Blocked {
		printTripBlock(invoker, result.Trips)
		return fmt.Errorf("destroy-class gate tripped (re-run with --i-accept-destroys to override)")
	}
	if len(result.Trips) > 0 {
		printTripBlock(invoker, result.Trips)
		fmt.Println("  (override active via --i-accept-destroys)")
	}
	// ses special handling — replicate RunInitWithRunner ses branch (init.go:1845-1870):
	// InitSESPreflight ensures the shared rule set exists; Reconfigure is required
	// because the ses module source moved v1→v2 (omitting it silently wedges the backend).
	if m.name == "ses" {
		if InitSESPreflight != nil {
			if err := InitSESPreflight(ctx); err != nil {
				return err
			}
		}
		rcfgCtx, cancel := context.WithTimeout(ctx, reconfigureTimeout)
		rcfgErr := runner.Reconfigure(rcfgCtx, m.dir)
		cancel()
		if rcfgErr != nil {
			return fmt.Errorf("reconfiguring %s backend: %w", m.name, rcfgErr)
		}
	}
	return nil
}

// runInitScopedFunc is the package-level dispatch entry point for scoped km init.
// Plan 02 initialised this to a stub; Plan 03 rebinds it to the real runInitScoped
// implementation below.
var runInitScopedFunc = runInitScoped

// RunInitScopedWithRunner is the testable core of the scoped single-module apply
// path. It filters regionalModules() to the one named module, checks envReqs,
// and (when dryRun=false) calls runner.Apply with the per-module timeout.
//
// Tier-2 (gated) modules delegate to scopedGateFunc before applying; Plan 04
// replaces that var with the real plan+destroy-class-gate path.
//
// Exported so cmd_test (external test package) can call it directly with a
// mockRunner, mirroring the RunInitWithRunner / RunInitPlanWithRunner pattern.
func RunInitScopedWithRunner(runner InitRunner, repoRoot, region, module string, dryRun, acceptDestroys bool) error {
	ctx := context.Background()
	regionLabel := compiler.RegionLabel(region)
	regionDir := filepath.Join(repoRoot, "infra", "live", regionLabel)

	if err := ensureRegionHCL(regionDir, regionLabel, region); err != nil {
		return err
	}

	// Find the target module in the ordered list.
	modules := regionalModules(regionDir)
	var target *regionalModule
	for i := range modules {
		if modules[i].name == module {
			target = &modules[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("module %q not found in regional module list", module)
	}

	// Directory existence check: report clearly when the module dir is missing.
	if _, err := os.Stat(target.dir); os.IsNotExist(err) {
		return fmt.Errorf("module %q not found: directory %s does not exist (run km init --dry-run=false first to provision it)", module, target.dir)
	}

	// Tier check: Tier-2 (gated) modules delegate to scopedGateFunc before applying.
	// Plan 04 replaces scopedGateFunc with the real plan+destroy-class-gate path.
	if isScopedGated(module) {
		if err := scopedGateFunc(ctx, runner, *target, acceptDestroys); err != nil {
			return err
		}
	}

	// envReqs check: each required env var must be set (ExportTerragruntEnvVars
	// sets them from cfg before RunInitScopedWithRunner is called).
	for _, envVar := range target.envReqs {
		if os.Getenv(envVar) == "" {
			return fmt.Errorf("module %s requires %s (not set — run ExportTerragruntEnvVars or set env var)", module, envVar)
		}
	}

	// Tier label for user-facing output.
	tierLabel := "tier-1"
	if isScopedGated(module) {
		tierLabel = "tier-2 (gated)"
	}

	if dryRun {
		fmt.Printf("Would apply: %s [%s] (run with --dry-run=false to apply)\n", module, tierLabel)
		return nil
	}

	// Banner + apply.
	printBanner(fmt.Sprintf("km init --only %s", module), fmt.Sprintf("%s (%s) [%s]", region, regionLabel, tierLabel))

	fmt.Printf("  Applying %s...", module)
	timeout := ModuleTimeoutFunc(module)
	applyCtx, applyCancel := context.WithTimeout(ctx, timeout)
	err := runner.Apply(applyCtx, target.dir)
	applyCancel()
	if err != nil {
		fmt.Println()
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("module %s wedged after %s: %w", module, timeout, err)
		}
		return fmt.Errorf("applying %s: %w", module, err)
	}
	fmt.Println(" done")

	// email-handler post-apply: capture Lambda ARN for operator visibility.
	// (Same as RunInitWithRunner:email-handler branch — ARN is informational here
	// since ses does not apply in the same scoped run.)
	if module == "email-handler" {
		outputMap, outErr := runner.Output(ctx, target.dir)
		if outErr == nil {
			if arnVal, ok := outputMap["lambda_function_arn"]; ok {
				arn := fmt.Sprintf("%v", extractValue(arnVal))
				os.Setenv("KM_EMAIL_HANDLER_ARN", arn) //nolint:errcheck
				fmt.Printf("  Email handler ARN: %s\n", arn)
			}
		}
	}

	// lambda-webhook-bridge post-apply: publish the Function URL to SSM
	// {prefix}config/webhooks/bridge-url (see RunInitWithRunner's identical
	// block for why `km init` — scoped or full — is the only writer of this
	// value; the feature has no dedicated CLI verb by design).
	if module == "lambda-webhook-bridge" && PublishWebhookBridgeURLHook != nil {
		outputMap, outErr := runner.Output(ctx, target.dir)
		if outErr == nil {
			if urlVal, ok := outputMap["function_url"]; ok {
				functionURL := fmt.Sprintf("%v", extractValue(urlVal))
				fmt.Printf("  Webhook bridge URL: %s\n", functionURL)
				if pubErr := PublishWebhookBridgeURLHook(ctx, functionURL); pubErr != nil {
					fmt.Printf("  Warning: could not publish webhook bridge URL to SSM: %v\n", pubErr)
				}
			}
		}
	}

	if module == wizOutpostModule {
		printWizOutputsAfterApply(ctx, runner, target.dir, os.Stdout)
	}

	fmt.Println()
	fmt.Printf("Scoped init complete for %s.\n", module)
	if module == wizOutpostModule {
		// A CloudFormation stack, not a bridge Lambda: the env+IAM/code-zip
		// notes below do not apply.
		fmt.Printf("Next: paste the three values into the Wiz UI connector form, then run km doctor.\n")
		return nil
	}
	fmt.Printf("Note: this refreshed env+IAM only. For a stale code zip: make build-lambdas && km init --lambdas\n")
	fmt.Printf("Note: for new resources/tables/queues: km init --dry-run=false\n")
	return nil
}

// runInitScoped is the production wrapper for the scoped single-module apply path.
// It loads AWS config, exports Terragrunt env vars, runs the SSM side effects that
// the bridge Lambdas depend on, and delegates to RunInitScopedWithRunner.
//
// SSM side-effect ordering mirrors runInit (init.go:857-885):
//  1. ExportTerragruntEnvVars(cfg)         — MUST run first (sets KM_* vars for envReqs + terragrunt)
//  2. EnsureSlackBotUserIDFromSSM(...)     — unconditional, non-fatal (no-op when not slack)
//  3. PublishGitHubCommandsToSSM(...)      — gated on module == lambda-github-bridge + cfg.Github.Commands
//  4. PublishH1CommandsToSSM(...)          — gated on module == lambda-h1-bridge + cfg.H1.Programs
func runInitScoped(cfg *config.Config, awsProfile, region string, verbose bool, module string, dryRun, acceptDestroys bool) error {
	ctx := context.Background()

	if err := requireWizBlock(cfg, module); err != nil {
		return err
	}

	awsCfg, err := awspkg.LoadAWSConfig(ctx, awsProfile)
	if err != nil {
		return fmt.Errorf("failed to load AWS config (profile=%s): %w", awsProfile, err)
	}
	if err := awspkg.ValidateCredentials(ctx, awsCfg); err != nil {
		return fmt.Errorf("AWS credential validation failed: %w", err)
	}

	// 1. Export KM_* env vars so terragrunt get_env() calls see fresh values.
	ExportTerragruntEnvVars(cfg)
	exportPlatformKMSKeyARN(ctx, awsCfg, cfg)
	if err := prepareSlackDefaultRoute(cfg); err != nil {
		return fmt.Errorf("km init: %w", err)
	}
	// Re-stage the route profile with the list just exported, as full km init
	// does, so a cold-created box's row list equals the bridge's gate list.
	if err := prestageSlackDefaultRouteForModule(ctx, cfg, module, &s3ProfileUploaderClient{inner: s3.NewFromConfig(awsCfg)}); err != nil {
		return err
	}
	// 2026-10-22: channel routes — only a bridge apply reads the table.
	if module == "lambda-slack-bridge" {
		if err := prepareSlackChannelRoutesWithAWS(ctx, cfg, awsCfg, &s3ProfileUploaderClient{inner: s3.NewFromConfig(awsCfg)}); err != nil {
			return fmt.Errorf("km init: %w", err)
		}
	}

	// 2. Ensure Slack bot-user-id is cached in env (needed when applying lambda-slack-bridge
	//    so KM_SLACK_BOT_USER_ID lands in the Lambda env block). Non-fatal.
	EnsureSlackBotUserIDFromSSM(ctx, cfg, awsCfg)

	// 3. Publish GitHub commands to SSM so the bridge reads the latest config at cold start.
	if module == "lambda-github-bridge" && len(cfg.Github.Commands) > 0 {
		ssmClient := ssm.NewFromConfig(awsCfg)
		if pubErr := PublishGitHubCommandsToSSM(ctx, ssmClient, cfg, os.Stderr); pubErr != nil {
			return fmt.Errorf("km init --github: github commands: %w", pubErr)
		}
	}

	// 4. Publish H1 commands to SSM so the bridge reads the latest config at cold start.
	if module == "lambda-h1-bridge" && len(cfg.H1.Programs) > 0 {
		ssmClient := ssm.NewFromConfig(awsCfg)
		if pubErr := PublishH1CommandsToSSM(ctx, ssmClient, cfg, os.Stderr); pubErr != nil {
			return fmt.Errorf("km init --h1: h1 commands: %w", pubErr)
		}
	}

	// Phase 127: bind the webhook bridge URL publisher for the scoped `--webhooks`
	// fast path too — closed over cfg + awsCfg so RunInitScopedWithRunner can
	// invoke it after a scoped lambda-webhook-bridge apply. Cleared on return.
	PublishWebhookBridgeURLHook = func(hookCtx context.Context, functionURL string) error {
		return publishWebhookBridgeURLToSSM(hookCtx, ssm.NewFromConfig(awsCfg), cfg, functionURL)
	}
	defer func() { PublishWebhookBridgeURLHook = nil }()

	repoRoot := findRepoRoot()
	runner := terragrunt.NewRunner(awsProfile, repoRoot)
	runner.Verbose = verbose

	return RunInitScopedWithRunner(runner, repoRoot, region, module, dryRun, acceptDestroys)
}

// publishWebhookBridgeURLToSSM writes the km-webhook-bridge Function URL to SSM
// {prefix}config/webhooks/bridge-url, mirroring {prefix}config/github/bridge-url
// (checkGitHubBridgeURL in doctor.go). Overwrite is unconditional (true): a
// Lambda replacement mints a new Function URL, and unlike the GitHub/Slack/H1
// bridges — where a human re-runs `km github init --bridge-url` /
// `km slack init` after redeploy — nothing else will ever refresh this value.
func publishWebhookBridgeURLToSSM(ctx context.Context, ssmClient SSMWriteAPI, cfg *config.Config, functionURL string) error {
	paramName := cfg.GetSsmPrefix() + "config/webhooks/bridge-url"
	return putSSMParam(ctx, ssmClient, paramName, functionURL, ssmtypes.ParameterTypeString, "", true)
}

// defaultSESPreflight is the real implementation: loads AWS config and checks
// whether the shared SES receipt rule set exists.
func defaultSESPreflight(ctx context.Context) error {
	// Load AWS config using the application profile (same as runInit).
	awsCfg, err := awspkg.LoadAWSConfig(ctx, "klanker-application")
	if err != nil {
		// If we cannot load AWS config, skip the preflight rather than blocking init.
		// The apply will surface a more specific error if the rule set is truly absent.
		return nil
	}
	// Use the ses classic v1 client for ListReceiptRuleSets.
	lister := &realSESLister{
		sesClient: ses.NewFromConfig(awsCfg),
		// sesv2Client not needed for the rule-set check alone.
		sesv2Client: sesv2.NewFromConfig(awsCfg),
	}
	// Phase 84.1 Task 1 (C2): pass nil for the FoundationStateReader.
	// Preflight only checks rule-set existence in AWS — no state reader needed.
	// The nil branch preserves the pre-84.1 read-only AWS-reality behaviour.
	registerRS, _, err := detectSharedSESState(ctx, lister, nil, "sandbox-email-shared", "")
	if err != nil {
		// Treat detection error as a skip (network issue, permission issue, etc.)
		// rather than aborting init. The Terraform apply will surface the real error.
		return nil
	}
	if registerRS {
		// registerRS=true means the shared rule set does NOT exist.
		return fmt.Errorf("Foundation SES rule set 'sandbox-email-shared' not found. Run 'km bootstrap --shared-ses' first on a fresh account.")
	}
	return nil
}

// NetworkOutputs holds the Terraform outputs from the shared network module.
type NetworkOutputs struct {
	VPCID             string   `json:"vpc_id"`
	PublicSubnets     []string `json:"public_subnets"`
	AvailabilityZones []string `json:"availability_zones"`
	SandboxMgmtSGID   string   `json:"sandbox_mgmt_sg_id"`
	// PrivateSubnets and NATGatewayIDs are new in network module v1.1.0 (Phase
	// 125). Absent on a pre-125 outputs.json — see the non-fatal extraction in
	// LoadNetworkOutputs below.
	PrivateSubnets []string `json:"private_subnets"`
	NATGatewayIDs  []string `json:"nat_gateway_ids"`
}

// regionalModule describes a single regional infrastructure module.
type regionalModule struct {
	name            string
	dir             string
	envReqs         []string // environment variables required to apply this module
	upstreamOutputs []string // upstream module names whose outputs.json must exist before planning
	// primaryRegionOnly marks a module that exists once per install (in
	// cfg.PrimaryRegion) rather than once per region; init skips it when run
	// for any other region.
	primaryRegionOnly bool
	// keepOnUninit marks a module holding data that must outlive the install's
	// infrastructure; uninit never destroys it.
	keepOnUninit bool
}

// skipForRegion reports whether a primaryRegionOnly module must be skipped for
// region. The primary region is KM_REGION (exported from cfg.PrimaryRegion);
// when it is unset nothing is skipped.
func (m regionalModule) skipForRegion(region string) bool {
	primary := os.Getenv("KM_REGION")
	return m.primaryRegionOnly && primary != "" && region != primary
}

// RegionalModule is the exported view of a regional infrastructure module.
// Used by tests to inspect module order without importing internal fields.
type RegionalModule struct {
	Name    string
	Dir     string
	EnvReqs []string // environment variables required to apply this module; nil = no requirements

	PrimaryRegionOnly bool // applied only in the install's primary region
	KeepOnUninit      bool // never destroyed by km uninit
}

// RegionalModules returns the ordered list of regional infrastructure modules
// as exported RegionalModule values. Exported for testing only.
func RegionalModules(regionDir string) []RegionalModule {
	internal := regionalModules(regionDir)
	out := make([]RegionalModule, len(internal))
	for i, m := range internal {
		out[i] = RegionalModule{Name: m.name, Dir: m.dir, EnvReqs: m.envReqs, PrimaryRegionOnly: m.primaryRegionOnly, KeepOnUninit: m.keepOnUninit}
	}
	return out
}

// defaultModuleTimeout returns the apply timeout for a regional module.
// Modules with known long propagation (DNS, DKIM, IAM) get longer bounds.
//
// Phase 84.1-02 (GAP-5): closes the unbounded-Apply hang documented in
// 84-10-UAT.md by giving every regional module a sensible upper bound. The
// defaults are well above any normal-case apply duration — they exist to
// catch the wedged-terraform scenario, not to police normal latency.
func defaultModuleTimeout(name string) time.Duration {
	switch name {
	case "network", "ses-shared-rule-set":
		return 10 * time.Minute
	case "dynamodb-slack-threads", "dynamodb-github-threads", "dynamodb-h1-threads":
		// GSI add/backfill risk: these modules each gained a *-index GSI in a later
		// version (e.g. dynamodb-slack-threads/v1.1.0 added session-index). Adding a
		// GSI to an ALREADY-POPULATED table is an online backfill that can exceed the
		// 3-minute default — the wrapper then SIGINTs terragrunt (context canceled) and
		// the apply wedges, even though AWS keeps building the GSI server-side. That
		// wedge stranded the operator-identity publish (Step 5) → km slack test returned
		// unknown_sender (incident 2026-06-14). Give them network-grade headroom.
		// NOTE: when adding a GSI to any other populated dynamodb-* module, add it here.
		return 10 * time.Minute
	case "ses", "ttl-handler", "create-handler", "email-handler", "lambda-slack-bridge", "lambda-github-bridge", "lambda-h1-bridge", "lambda-webhook-bridge":
		return 5 * time.Minute
	default:
		return 3 * time.Minute
	}
}

// ModuleTimeoutFunc is the package-level per-module timeout lookup used by
// RunInitWithRunner. Exported as a var so tests can override it with a short
// duration to exercise the timeout wrapper without waiting real minutes.
var ModuleTimeoutFunc = defaultModuleTimeout

// reconfigureTimeout bounds the per-module Reconfigure call in RunInitWithRunner.
// Reconfigure is normally seconds; a 2-minute bound is plenty to absorb backend
// re-bootstrap on a fresh terragrunt cache while still surfacing a hang quickly.
var reconfigureTimeout = 2 * time.Minute

// regionalModules returns the ordered slice of regional infrastructure modules
// for the given region directory. Modules are returned in dependency order.
func regionalModules(regionDir string) []regionalModule {
	return []regionalModule{
		{
			name:    "network",
			dir:     filepath.Join(regionDir, "network"),
			envReqs: nil,
		},
		{
			// efs depends on network: its terragrunt.hcl reads network/outputs.json.
			// Must come after network so outputs.json is present before EFS apply.
			// Phase 84.3: upstreamOutputs probe skips efs in --plan mode when
			// network/outputs.json is absent (fresh install, network not yet applied).
			name:            "efs",
			dir:             filepath.Join(regionDir, "efs"),
			envReqs:         nil,
			upstreamOutputs: []string{"network"},
		},
		{
			name:    "dynamodb-budget",
			dir:     filepath.Join(regionDir, "dynamodb-budget"),
			envReqs: nil,
		},
		{
			name:    "dynamodb-identities",
			dir:     filepath.Join(regionDir, "dynamodb-identities"),
			envReqs: nil,
		},
		{
			name:    "dynamodb-sandboxes",
			dir:     filepath.Join(regionDir, "dynamodb-sandboxes"),
			envReqs: nil,
		},
		{
			// Phase 124: {prefix}-capacity DynamoDB table (hash: instanceType, range: az,
			// TTL enabled). Records AZ capacity observations from the spot/on-demand sweep
			// loop so known-bad (instanceType, az) pairs are skipped on the next attempt.
			// Plain table — no upstream deps. Ordered adjacent to dynamodb-sandboxes.
			name:    "dynamodb-capacity",
			dir:     filepath.Join(regionDir, "dynamodb-capacity"),
			envReqs: nil,
		},
		{
			name:    "dynamodb-schedules",
			dir:     filepath.Join(regionDir, "dynamodb-schedules"),
			envReqs: nil,
		},
		{
			name:    "ssm-session-doc",
			dir:     filepath.Join(regionDir, "ssm-session-doc"),
			envReqs: nil,
		},
		{
			name:    "s3-replication",
			dir:     filepath.Join(regionDir, "s3-replication"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			// S3 model library (Hugging Face archive): one versioned bucket per
			// install, primary region only, never destroyed by km uninit. Listed
			// before create-handler per the plan; create-handler does not read its
			// outputs. An empty KM_MODEL_LIBRARY_BUCKET (no application account)
			// skips the module rather than creating a badly-named bucket.
			name:              "model-library",
			dir:               filepath.Join(regionDir, "model-library"),
			envReqs:           []string{"KM_MODEL_LIBRARY_BUCKET"},
			primaryRegionOnly: true,
			keepOnUninit:      true,
		},
		{
			// create-handler must apply before ttl-handler and email-handler
			// so its ARN is available via KM_CREATE_HANDLER_ARN.
			name:    "create-handler",
			dir:     filepath.Join(regionDir, "create-handler"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			name:    "ttl-handler",
			dir:     filepath.Join(regionDir, "ttl-handler"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			name:    "email-handler",
			dir:     filepath.Join(regionDir, "email-handler"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			// Phase 63: DynamoDB nonce table for Slack bridge replay protection.
			// Must apply before lambda-slack-bridge (dependency in terragrunt.hcl).
			name:    "dynamodb-slack-nonces",
			dir:     filepath.Join(regionDir, "dynamodb-slack-nonces"),
			envReqs: nil,
		},
		{
			// Phase 67: DynamoDB threads table mapping (channel_id, thread_ts) →
			// claude_session_id for Slack inbound. Bridge handler reads/writes it.
			name:    "dynamodb-slack-threads",
			dir:     filepath.Join(regionDir, "dynamodb-slack-threads"),
			envReqs: nil,
		},
		{
			// Phase 104: DynamoDB channels table mapping alias → channel_id for
			// O(1) Slack channel resolution on alias reuse. No TTL — mapping persists
			// across destroy/recreate; stale rows self-heal via channel_not_found path.
			name:    "dynamodb-slack-channels",
			dir:     filepath.Join(regionDir, "dynamodb-slack-channels"),
			envReqs: nil,
		},
		{
			// 2026-10-24: Slack channel history mirror. The bridge writes and reads
			// it at runtime, so it MUST apply before lambda-slack-bridge (list
			// order is apply order on a fresh install).
			name:    "dynamodb-slack-history",
			dir:     filepath.Join(regionDir, "dynamodb-slack-history"),
			envReqs: nil,
		},
		{
			// Phase 68: DynamoDB stream-messages table mapping (channel_id, slack_ts)
			// → transcript byte offset for per-turn Slack streaming. Hook script
			// writes rows; future Phase B reaction-fork reads them.
			name:    "dynamodb-slack-stream-messages",
			dir:     filepath.Join(regionDir, "dynamodb-slack-stream-messages"),
			envReqs: nil,
		},
		{
			// Phase 98-00: DynamoDB github-threads table mapping (repo, number) →
			// {sandbox_id, agent_session_id} for GitHub PR thread continuity and
			// @-mention bypass (GH-X-CONTINUITY + GH-X-THREADBYPASS). Must apply
			// before lambda-github-bridge (bridge writes to it at runtime).
			name:    "dynamodb-github-threads",
			dir:     filepath.Join(regionDir, "dynamodb-github-threads"),
			envReqs: nil,
		},
		{
			// Phase 103 (H1-DEPLOY-WIRING): DynamoDB h1-threads table mapping
			// (report_id, target) → {sandbox_id, agent_session_id, agent_type} for
			// HackerOne report thread continuity + multi-target fanout. The bridge
			// writes to it at runtime, so it MUST apply BEFORE lambda-h1-bridge.
			// Mirrors dynamodb-github-threads.
			//
			// 2026-10-18: it must ALSO apply before lambda-slack-bridge, whose
			// `session` action records H1 agent sessions here (dependency
			// "h1_threads" in its terragrunt.hcl). km init applies each unit on its
			// own, in this order — terragrunt does NOT apply a unit's dependencies
			// for it, and the bridge's dependency blocks allow mock outputs on
			// apply, so an out-of-order fresh install would wire the bridge to the
			// mock table name. Hence it sits here, beside the github threads table
			// and ahead of every bridge.
			name:    "dynamodb-h1-threads",
			dir:     filepath.Join(regionDir, "dynamodb-h1-threads"),
			envReqs: nil,
		},
		{
			// Phase 99.1 (GH-DLQ-SHARED / GH-DLQ-DEPLOY): two shared per-install FIFO
			// DLQs (km-{github,slack}-inbound-dlq.fifo) created once at km init,
			// idempotent via TF state. Per-sandbox inbound FIFO queues attach a
			// redrivePolicy targeting these so a poison message that exhausts
			// maxReceiveCount is moved off the source queue instead of head-of-line
			// blocking its message group forever (Phase 99 UAT FIFO poison wedge).
			// Plain regional infra — no dependency block, applies before the lambdas
			// and before "ses" (ses applies last; it owns the consolidated bucket
			// policy). km uninit destroys it on the reverse-order traversal.
			name:    "sqs-inbound-dlq",
			dir:     filepath.Join(regionDir, "sqs-inbound-dlq"),
			envReqs: nil,
		},
		{
			// Phase 121: {prefix}-action-quota DynamoDB table with Streams enabled
			// (NEW_AND_OLD_IMAGES). PK={sandbox}#{action}, SK=window (lifetime|hour#N|day#N).
			// Streams drive the km-quota-alerter Lambda (plan 09 event-source mapping).
			// Plain table — no upstream deps.
			//
			// 2026-10-18: it must apply BEFORE every bridge. The slack, h1 and
			// webhook bridge units read it as a dependency (quota table name/ARN),
			// and km init applies each unit on its own, in this order — terragrunt
			// does NOT apply a unit's dependencies for it, and those dependency
			// blocks allow mock outputs on apply, so an out-of-order fresh install
			// would wire the bridges to the mock table name until the next km init.
			// Mirrors the dynamodb-h1-threads placement above.
			name:    "dynamodb-action-quota",
			dir:     filepath.Join(regionDir, "dynamodb-action-quota"),
			envReqs: nil,
		},
		{
			// Phase 63: Slack-notify bridge Lambda with Function URL (auth=NONE;
			// Ed25519 + nonce provide application-layer auth). Depends on
			// dynamodb-identities, dynamodb-sandboxes, and dynamodb-slack-nonces,
			// and (2026-10-18, km-slack session) on dynamodb-github-threads and
			// dynamodb-h1-threads, both ordered above.
			name:    "lambda-slack-bridge",
			dir:     filepath.Join(regionDir, "lambda-slack-bridge"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			// Phase 97 (gap GH-BRIDGE-DEPLOY): GitHub App bridge Lambda with Function URL
			// (auth=NONE; X-Hub-Signature-256 HMAC + nonce replay provide application-layer auth).
			// Depends on dynamodb-sandboxes (alias-index GSI) and dynamodb-slack-nonces (shared
			// nonce table). artifacts bucket needed for cold-create EventBridge dispatch.
			name:    "lambda-github-bridge",
			dir:     filepath.Join(regionDir, "lambda-github-bridge"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			// Phase 103 (H1-DEPLOY-WIRING): HackerOne comment-trigger bridge Lambda with
			// Function URL (auth=NONE; X-H1-Signature HMAC + nonce replay provide
			// application-layer auth). Depends on dynamodb-sandboxes (alias-index GSI),
			// dynamodb-slack-nonces (shared nonce table, "h1-delivery:" key namespace),
			// and dynamodb-h1-threads (continuity table, declared earlier so it
			// applies first). artifacts bucket needed for cold-create EventBridge
			// dispatch. Ordered AFTER lambda-github-bridge + all shared deps, BEFORE ses.
			name:    "lambda-h1-bridge",
			dir:     filepath.Join(regionDir, "lambda-h1-bridge"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			// Phase 127: generic webhook ingress bridge Lambda with Function URL
			// (auth=NONE; per-source bearer/HMAC auth + nonce replay provide
			// application-layer auth). Depends on dynamodb-sandboxes (alias-index
			// GSI) and dynamodb-slack-nonces (shared nonce table, "webhook-delivery:"
			// key namespace) — no dedicated threads table (a webhook source is
			// one-way; see pkg/webhook/bridge/interfaces.go). artifacts bucket
			// needed for cold-create EventBridge dispatch. Ordered AFTER
			// lambda-h1-bridge + all shared deps, BEFORE ses.
			name:    "lambda-webhook-bridge",
			dir:     filepath.Join(regionDir, "lambda-webhook-bridge"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			// Phase 116: {prefix}-checks DynamoDB table (hash key name, PAY_PER_REQUEST,
			// SSE). Tracks SDK-managed per-check Lambda metadata (arn, schedule, trigger,
			// sourceHash, etc.). Plain table — no dependency on other modules.
			// Ordered BEFORE ses (ses applies last per the module-order invariant).
			name:    "dynamodb-checks",
			dir:     filepath.Join(regionDir, "dynamodb-checks"),
			envReqs: nil,
		},
		{
			// Phase 121 (plan 09): km-quota-alerter Lambda triggered by DynamoDB Streams
			// on the {prefix}-action-quota table. Ordered AFTER dynamodb-action-quota
			// (depends on its stream ARN) and BEFORE ses. Requires KM_ARTIFACTS_BUCKET
			// so the Lambda zip path is resolvable (mirrors other Lambda modules).
			// All four registration points: TF module + live unit + regionalModules() +
			// lambdaBuilds() (memory project_new_lambda_needs_live_unit_and_init_list).
			name:    "lambda-quota-alerter",
			dir:     filepath.Join(regionDir, "lambda-quota-alerter"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			// Phase 116: shared {prefix}-check-runner Lambda execution role with
			// baseline inline policies (CW Logs, S3 read/write, EventBridge PutEvents,
			// SSM, DynamoDB read). Requires KM_ARTIFACTS_BUCKET for S3 IAM policy
			// resources. No EC2/SQS perms (those live in ttl-handler).
			// Ordered AFTER dynamodb-checks (role policy references table name),
			// BEFORE ses.
			name:    "check-runner-role",
			dir:     filepath.Join(regionDir, "check-runner-role"),
			envReqs: []string{"KM_ARTIFACTS_BUCKET"},
		},
		{
			// Wiz Outpost connector roles (CloudFormation stack). No dependencies;
			// placed immediately before ses so ses stays last. Skipped (envReqs)
			// when km-config.yaml has no wiz.outpost.
			name:    "wiz-outpost-connector",
			dir:     filepath.Join(regionDir, "wiz-outpost-connector"),
			envReqs: []string{"KM_WIZ_OUTPOST_JSON"},
		},
		{
			// SES must apply LAST because it owns the consolidated S3 bucket policy.
			// The email-handler must apply before SES so its ARN is available for
			// the operator-inbound receipt rule.
			name:    "ses",
			dir:     filepath.Join(regionDir, "ses"),
			envReqs: []string{"KM_ROUTE53_ZONE_ID"},
		},
	}
}

// ============================================================
// preStageGitHubProfiles — km init GitHub profile pre-staging
// ============================================================

// GitHubRepoConfig is the config-layer representation of one github.repos entry
// as consumed by preStageGitHubProfiles. It mirrors config.GithubRepoEntry but
// adds SOPSFile so the pre-stage step can upload the encrypted secrets bundle
// alongside the profile YAML.
//
// SOPSFile is the local path to a SOPS-encrypted secrets bundle (.enc.yaml).
// When non-empty, PreStageGitHubProfiles also uploads the bundle so the
// create-handler can inject it into the cold box at boot (Phase 89 mechanism).
type GitHubRepoConfig struct {
	Match    string
	Alias    string
	Profile  string
	SOPSFile string // optional; path to SOPS-encrypted secrets bundle on disk
}

// S3ProfileUploader is the narrow S3 interface used by PreStageGitHubProfiles.
// *s3.Client satisfies this interface.
type S3ProfileUploader interface {
	PutObject(ctx context.Context, bucket, key string, body []byte) error
}

// s3ProfileUploaderClient wraps *s3.Client to satisfy S3ProfileUploader.
type s3ProfileUploaderClient struct {
	inner *s3.Client
}

func (c *s3ProfileUploaderClient) PutObject(ctx context.Context, bucket, key string, body []byte) error {
	_, err := c.inner.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(body),
	})
	return err
}

// PreStageGitHubProfiles uploads one profile YAML (and optional SOPS bundle)
// per unique profile slug to S3 so the create-handler can fetch it during a
// cold-create triggered by the GitHub bridge.
//
// For each UNIQUE profile slug across repos (deduped by slug):
//   - uploads {artifactBucket}/github-profiles/{slug}/.km-profile.yaml
//   - if the repo entry has a SOPSFile set: also uploads
//     {artifactBucket}/github-profiles/{slug}/.km-secrets-bundle.enc.yaml
//
// Profile YAML is read from disk at profiles/{slug}.yaml relative to the
// process working directory (km always runs from the repo root). Missing files
// are uploaded as empty bytes rather than returning an error — the operator is
// warned so they can stage the file manually.
//
// This function is called from runInit after the env-export block, gated on
// cfg.Github.Repos being non-empty so it is dormant for installs without github.repos.
func PreStageGitHubProfiles(ctx context.Context, repos []GitHubRepoConfig, artifactBucket string, uploader S3ProfileUploader) error {
	if len(repos) == 0 {
		return nil
	}

	// Dedup: track which slugs have already been uploaded.
	uploaded := make(map[string]bool)

	for _, repo := range repos {
		slug := githubProfileSlug(repo.Profile)
		if uploaded[slug] {
			// Already staged — skip (dedup by slug).
			continue
		}
		uploaded[slug] = true

		// Read profile YAML from disk: profiles/{slug}.yaml
		profileKey := "github-profiles/" + slug + "/.km-profile.yaml"
		profileData := readFileOrEmpty("profiles/" + slug + ".yaml")
		if err := uploader.PutObject(ctx, artifactBucket, profileKey, profileData); err != nil {
			return fmt.Errorf("km init: pre-stage github profile %s: %w", slug, err)
		}

		// If the repo entry has a SOPS bundle configured, upload it too.
		if repo.SOPSFile != "" {
			bundleKey := "github-profiles/" + slug + "/.km-secrets-bundle.enc.yaml"
			bundleData := readFileOrEmpty(repo.SOPSFile)
			if err := uploader.PutObject(ctx, artifactBucket, bundleKey, bundleData); err != nil {
				return fmt.Errorf("km init: pre-stage github sops bundle %s: %w", slug, err)
			}
		}
	}
	return nil
}

// H1ProgramConfig is the config-layer representation of one h1.programs target as
// consumed by PreStageH1Profiles. It mirrors the {alias, profile} shape of
// config.H1Target plus an optional SOPSFile so the pre-stage step can upload the
// encrypted secrets bundle alongside the profile YAML (Phase 89 mechanism). Mirrors
// GitHubRepoConfig.
type H1ProgramConfig struct {
	Alias    string
	Profile  string
	SOPSFile string // optional; path to SOPS-encrypted secrets bundle on disk
}

// PreStageH1Profiles uploads one profile YAML (and optional SOPS bundle) per unique
// profile slug to S3 so the create-handler can fetch it during a cold-create
// triggered by the HackerOne bridge. HackerOne analog of PreStageGitHubProfiles.
//
// For each UNIQUE profile slug across targets (deduped by slug):
//   - uploads {artifactBucket}/h1-profiles/{slug}/.km-profile.yaml
//   - if the target has a SOPSFile set: also uploads
//     {artifactBucket}/h1-profiles/{slug}/.km-secrets-bundle.enc.yaml
//
// Profile YAML is read from disk at profiles/{slug}.yaml relative to the process
// working directory (km runs from the repo root). Missing files upload as empty
// placeholders (warned, non-fatal) so the S3 key exists. Dormant when targets empty.
//
// Exported (test-seam) and gated by the caller on cfg.H1.Programs being non-empty,
// mirroring the GitHub pre-stage contract.
func PreStageH1Profiles(ctx context.Context, targets []H1ProgramConfig, artifactBucket string, uploader S3ProfileUploader) error {
	if len(targets) == 0 {
		return nil
	}

	uploaded := make(map[string]bool)
	for _, tgt := range targets {
		slug := githubProfileSlug(tgt.Profile)
		if uploaded[slug] {
			continue // dedup by slug
		}
		uploaded[slug] = true

		profileKey := "h1-profiles/" + slug + "/.km-profile.yaml"
		profileData := readFileOrEmpty("profiles/" + slug + ".yaml")
		if err := uploader.PutObject(ctx, artifactBucket, profileKey, profileData); err != nil {
			return fmt.Errorf("km init: pre-stage h1 profile %s: %w", slug, err)
		}

		if tgt.SOPSFile != "" {
			bundleKey := "h1-profiles/" + slug + "/.km-secrets-bundle.enc.yaml"
			bundleData := readFileOrEmpty(tgt.SOPSFile)
			if err := uploader.PutObject(ctx, artifactBucket, bundleKey, bundleData); err != nil {
				return fmt.Errorf("km init: pre-stage h1 sops bundle %s: %w", slug, err)
			}
		}
	}
	return nil
}

// PreStageWebhookProfiles uploads one profile YAML per unique profile slug to S3
// so the create-handler can fetch it during a cold-create triggered by the
// generic webhook bridge (Phase 127). Webhook analog of PreStageGitHubProfiles /
// PreStageH1Profiles.
//
// The profile universe is every rule.Profile across every source's rules,
// deduped by slug. A rule whose OnAbsent is "skip" never cold-creates (the
// bridge only warm-enqueues or no-ops for it), so staging a profile for it
// would be pure S3 churn with nothing ever reading the key — those rules are
// excluded. A rule with an empty Profile has nothing to stage either (it either
// always resolves to a live alias, or "skip" applies) and is silently skipped.
//
// For each unique, staged slug:
//   - uploads {artifactBucket}/webhook-profiles/{slug}/.km-profile.yaml
//
// Profile YAML is read from disk at profiles/{slug}.yaml relative to the
// process working directory (km always runs from the repo root). Missing files
// are uploaded as empty bytes rather than returning an error — the operator is
// warned so they can stage the file manually (readFileOrEmpty).
//
// Called from runInit after the env-export block, gated on cfg.Webhooks.Sources
// being non-empty so it is dormant for installs without a webhooks: block.
func PreStageWebhookProfiles(ctx context.Context, sources []config.WebhookSource, artifactBucket string, uploader S3ProfileUploader) error {
	if len(sources) == 0 {
		return nil
	}

	uploaded := make(map[string]bool)
	for _, src := range sources {
		for _, rule := range src.Rules {
			if strings.EqualFold(rule.OnAbsent, "skip") {
				continue // never cold-creates; nothing would ever read the staged profile
			}
			if rule.Profile == "" {
				continue // nothing to stage — resolves to an existing alias, or on_absent handles it
			}
			slug := githubProfileSlug(rule.Profile)
			if uploaded[slug] {
				continue // dedup by slug
			}
			uploaded[slug] = true

			profileKey := "webhook-profiles/" + slug + "/.km-profile.yaml"
			profileData := readFileOrEmpty("profiles/" + slug + ".yaml")
			if err := uploader.PutObject(ctx, artifactBucket, profileKey, profileData); err != nil {
				return fmt.Errorf("km init: pre-stage webhook profile %s: %w", slug, err)
			}
		}
	}
	return nil
}

// ErrWebhookSecretNotFound is the sentinel a SSMSecretClient.GetParameterValue
// implementation MUST return (wrapped, so errors.Is still matches) when — and
// only when — the parameter genuinely does not exist. Every other read failure
// (throttling, permissions, network) must be returned as-is so
// mintWebhookSecretIfAbsent can tell "safe to mint" apart from "read broke" —
// see the mintWebhookSecretIfAbsent doc comment for why that distinction is
// load-bearing.
var ErrWebhookSecretNotFound = errors.New("webhook: ssm parameter not found")

// SSMSecretClient is the narrow SSM interface used by mintWebhookSecretIfAbsent
// to check for and write a SecureString parameter without pulling the raw AWS
// SDK request/response shapes into test files.
type SSMSecretClient interface {
	// GetParameterValue returns the decrypted parameter value. On failure it
	// returns ErrWebhookSecretNotFound (wrapped) when the parameter does not
	// exist, or the underlying error unchanged for any other failure.
	GetParameterValue(ctx context.Context, name string) (string, error)
	// PutSecureString writes a SecureString parameter. Callers only invoke this
	// when the parameter is confirmed absent, so this is always a fresh create,
	// never an overwrite.
	PutSecureString(ctx context.Context, name, value string) error
}

// ssmSecretClientAdapter wraps *ssm.Client to satisfy SSMSecretClient using the
// real AWS SDK.
type ssmSecretClientAdapter struct {
	inner *ssm.Client
}

func (a *ssmSecretClientAdapter) GetParameterValue(ctx context.Context, name string) (string, error) {
	out, err := a.inner.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(name),
		WithDecryption: aws.Bool(true),
	})
	if err != nil {
		// ParameterNotFound is expected on first init — not an error (mirrors the
		// comment at the KM_GITHUB_COMMANDS SSM read above). Translate the typed
		// SDK error into our sentinel so callers can distinguish it from a genuine
		// read failure (throttling, auth, network) without depending on the raw
		// ssmtypes shape.
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return "", fmt.Errorf("%w: %s", ErrWebhookSecretNotFound, name)
		}
		return "", err
	}
	if out.Parameter == nil || out.Parameter.Value == nil {
		return "", fmt.Errorf("ssm parameter %s: empty value", name)
	}
	return *out.Parameter.Value, nil
}

func (a *ssmSecretClientAdapter) PutSecureString(ctx context.Context, name, value string) error {
	_, err := a.inner.PutParameter(ctx, &ssm.PutParameterInput{
		Name:      aws.String(name),
		Value:     aws.String(value),
		Type:      ssmtypes.ParameterTypeSecureString,
		Overwrite: aws.Bool(false), // never overwrite — mintWebhookSecretIfAbsent already gated on absence
	})
	return err
}

// mintWebhookSecretIfAbsent writes a fresh 32-byte random token to the SSM
// SecureString at path when — and only when — the parameter does not yet exist.
//
// Idempotent by design: an existing parameter is NEVER overwritten, so
// re-running `km init` cannot rotate a token out from under a live webhook
// integration (e.g. Wiz). Deliberate rotation is an explicit
// `aws ssm put-parameter --overwrite` plus a re-paste into the third party's UI.
//
// The absence check is deliberately narrow: only ErrWebhookSecretNotFound means
// "safe to mint". Any OTHER read error (throttling, a permissions blip, a
// network fault) is returned to the caller instead of falling through to a
// mint — a transient GetParameter failure must never be treated as "the
// parameter doesn't exist" and silently overwrite a live token out from under
// a configured integration.
//
// Returns minted=true and the token ONLY on first creation, so the caller can
// print it once for the operator to paste into the integration's Authorization
// header.
func mintWebhookSecretIfAbsent(ctx context.Context, ssm SSMSecretClient, path string) (bool, string, error) {
	_, err := ssm.GetParameterValue(ctx, path)
	if err == nil {
		return false, "", nil // parameter exists — never overwrite
	}
	if !errors.Is(err, ErrWebhookSecretNotFound) {
		return false, "", fmt.Errorf("mint webhook secret: check %s: %w", path, err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return false, "", fmt.Errorf("mint webhook secret: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	if err := ssm.PutSecureString(ctx, path, token); err != nil {
		return false, "", fmt.Errorf("mint webhook secret: write %s: %w", path, err)
	}
	return true, token, nil
}

// h1ProgramConfigsFromCfg flattens cfg.H1.Programs[].Targets into the flat
// []H1ProgramConfig list PreStageH1Profiles consumes, applying the H1Config.DefaultProfile
// fallback for targets that omit a profile (mirrors the bridge's resolve fallback).
func h1ProgramConfigsFromCfg(cfg *config.Config) []H1ProgramConfig {
	if cfg == nil {
		return nil
	}
	var out []H1ProgramConfig
	for _, prog := range cfg.H1.Programs {
		for _, tgt := range prog.Targets {
			prof := tgt.Profile
			if prof == "" {
				prof = cfg.H1.DefaultProfile
			}
			if prof == "" {
				continue // nothing to stage when neither target nor install default names a profile
			}
			out = append(out, H1ProgramConfig{Alias: tgt.Alias, Profile: prof})
		}
	}
	return out
}

// githubProfileSlug normalises a profile name/path into a directory-safe slug.
// Mirrors the profileSlug function in pkg/github/bridge/aws_adapters.go.
func githubProfileSlug(profile string) string {
	base := filepath.Base(profile)
	for _, ext := range []string{".yaml", ".yml"} {
		if strings.HasSuffix(strings.ToLower(base), ext) {
			base = base[:len(base)-len(ext)]
			break
		}
	}
	return strings.ToLower(base)
}

// SlackDefaultRouteProfileSlug is the S3 prefix key for the default-route
// profile: s3://{artifacts}/slack-profiles/{slug}/.km-profile.yaml. Same
// normalisation as the GitHub bridge (base name, extension stripped, lowercase)
// so pkg/slack/bridge.EventBridgeAdapter and this uploader agree by construction.
func SlackDefaultRouteProfileSlug(profile string) string { return githubProfileSlug(profile) }

// ValidateSlackDefaultRouteProfile runs route.Validate() and then resolves the
// profile (extends included) to prove it has Slack inbound enabled — a
// cold-created box without an inbound queue can never answer.
//
// It returns the profile's own notification.slack.inbound.allowEmails,
// normalised (nil when the profile has none). When present it gates the
// route's cold-create and the alias's box (KM_SLACK_DEFAULT_ROUTE_PROFILE_ALLOW),
// so the mention that cold-creates the box is gated by the same list the box
// enforces once it exists; slack.default_route.allow_emails stays the install
// list for everything else. Neither list ⇒ error: the route is deny-by-default.
func ValidateSlackDefaultRouteProfile(route *config.SlackDefaultRoute, searchPaths []string) ([]string, error) {
	if route == nil {
		return nil, nil
	}
	if err := route.Validate(); err != nil {
		return nil, err
	}
	profileAllow, err := routeProfileInboundAllow("slack.default_route.profile", route, searchPaths)
	if err != nil {
		return nil, err
	}
	if len(profileAllow) == 0 && len(route.NormalizedEmails()) == 0 {
		return nil, errSlackDefaultRouteNoAllowlist(route.Profile)
	}
	return profileAllow, nil
}

// routeProfileInboundAllow resolves a route's profile (extends included),
// proves it has Slack inbound enabled, and returns its own
// notification.slack.inbound.allowEmails normalised (nil when none). label
// names the config key in errors ("slack.default_route.profile" or
// "slack.routes[i].profile"). Shared by the default route and channel routes.
func routeProfileInboundAllow(label string, route *config.SlackDefaultRoute, searchPaths []string) ([]string, error) {
	p, err := resolveSlackDefaultRouteProfile(route, searchPaths)
	if err != nil {
		return nil, fmt.Errorf("%s %q: %w", label, route.Profile, err)
	}
	n := p.Spec.Notification
	slackOn := n != nil && n.Slack != nil && n.Slack.Enabled != nil && *n.Slack.Enabled
	inboundOn := slackOn && n.Slack.Inbound != nil && n.Slack.Inbound.Enabled != nil && *n.Slack.Inbound.Enabled
	if !slackOn || !inboundOn {
		return nil, fmt.Errorf("%s %q must set notification.slack.enabled and notification.slack.inbound.enabled: a routed sandbox replies through its inbound poller and has no other way to answer", label, route.Profile)
	}
	var profileAllow []string
	for _, e := range n.Slack.Inbound.AllowEmails {
		if strings.TrimSpace(e) == "" {
			continue
		}
		norm, _, verr := slackbridge.ValidateEmailEntry(e)
		if verr != nil {
			return nil, fmt.Errorf("%s %q: notification.slack.inbound.allowEmails: %w", label, route.Profile, verr)
		}
		profileAllow = append(profileAllow, norm)
	}
	return profileAllow, nil
}

func errSlackDefaultRouteNoAllowlist(profilePath string) error {
	return fmt.Errorf("slack.default_route has no allowlist: set notification.slack.inbound.allowEmails in the route profile %q, or slack.default_route.allow_emails in km-config.yaml — the route is deny-by-default and stays OFF until one of them lists at least one email", profilePath)
}

// slackDefaultRouteLists is what the bridge's KM_SLACK_DEFAULT_ROUTE_* carry.
// Two lists with two jobs: Install (slack.default_route.allow_emails) gates DM
// targets and routed turns to non-route sandboxes; ProfileList (the route
// profile's allowEmails) gates a cold-create and the alias's own box, falling
// back to Install when empty. Either may be empty, not both.
type slackDefaultRouteLists struct {
	Alias       string
	Profile     string   // as configured (the bridge stages and creates by it)
	Install     []string // km-config.yaml slack.default_route.allow_emails, normalised
	ProfileList []string // the route profile's notification.slack.inbound.allowEmails, normalised
	ProfilePath string   // the resolved route profile file; set when ProfileList is non-empty
}

// Source names where the list(s) came from, for [info] and km doctor lines:
// "profile <path>", "km-config.yaml", or both joined by " and from ".
func (r slackDefaultRouteLists) Source() string {
	var parts []string
	if len(r.ProfileList) > 0 {
		parts = append(parts, "profile "+r.ProfilePath)
	}
	if len(r.Install) > 0 {
		parts = append(parts, "km-config.yaml")
	}
	return strings.Join(parts, " and from ")
}

// slackDefaultRouteTwoListsLine is the one sentence km init and km doctor print
// when both lists exist, so the two always describe the split the same way.
func slackDefaultRouteTwoListsLine(install, profileList int) string {
	return fmt.Sprintf("install list %d entries (DM targets and non-route sandboxes); route profile list %d entries (cold-create and the route box)", install, profileList)
}

// effectiveSlackDefaultRoute resolves the alias, profile and both lists. No
// route ⇒ zero value, nil error. A route that fails validation, or with
// neither list ⇒ error (deny-by-default).
//
// Every path that exports the route env goes through here, so they all
// compute the same value and env-wins can never pin a stale list.
func effectiveSlackDefaultRoute(cfg *config.Config) (slackDefaultRouteLists, error) {
	r := cfg.Slack.DefaultRoute
	if r == nil {
		return slackDefaultRouteLists{}, nil
	}
	profileAllow, err := ValidateSlackDefaultRouteProfile(r, cfg.ProfileSearchPaths)
	if err != nil {
		return slackDefaultRouteLists{}, err
	}
	out := slackDefaultRouteLists{Alias: r.Alias, Profile: r.Profile, Install: r.NormalizedEmails()}
	if len(profileAllow) > 0 {
		out.ProfileList = profileAllow
		resolved, lerr := locateSlackDefaultRouteProfile(r, cfg.ProfileSearchPaths)
		if lerr != nil {
			resolved = r.Profile + " (built-in)"
		}
		out.ProfilePath = resolved
	}
	if len(out.Install) == 0 && len(out.ProfileList) == 0 {
		return slackDefaultRouteLists{}, errSlackDefaultRouteNoAllowlist(r.Profile)
	}
	return out, nil
}

// prepareSlackDefaultRoute is the FAIL-CLOSED form, for every command that is
// about to apply or plan lambda-slack-bridge (km init full/scoped/--plan,
// km slack init): a route that is configured but invalid, or has no
// allowlist, stops the command instead of deploying the bridge with the route
// off. ExportTerragruntEnvVars runs the same resolution best-effort. No route
// ⇒ no-op.
func prepareSlackDefaultRoute(cfg *config.Config) error {
	if cfg.Slack.DefaultRoute == nil {
		return nil
	}
	lists, err := effectiveSlackDefaultRoute(cfg)
	if err != nil {
		return err
	}
	if len(lists.ProfileList) > 0 && len(lists.Install) > 0 {
		fmt.Fprintf(os.Stderr, "[info] slack.default_route allowlist: from profile %s (%d entries) and from km-config.yaml (%d entries)\n",
			lists.ProfilePath, len(lists.ProfileList), len(lists.Install))
		fmt.Fprintf(os.Stderr, "[info] slack.default_route: %s\n", slackDefaultRouteTwoListsLine(len(lists.Install), len(lists.ProfileList)))
	} else {
		fmt.Fprintf(os.Stderr, "[info] slack.default_route allowlist: from %s (%d entries)\n",
			lists.Source(), len(lists.ProfileList)+len(lists.Install))
	}
	setSlackDefaultRouteEnv(lists)
	return nil
}

// prestageSlackDefaultRoute uploads the route profile for cold-create. Every
// path that applies lambda-slack-bridge with a new list (full km init, scoped
// km init --slack, km slack init) runs it, so a cold-created box's row list
// always equals the list the bridge gates the cold-create on. No route, or no
// artifacts bucket ⇒ no-op.
func prestageSlackDefaultRoute(ctx context.Context, cfg *config.Config, up S3ProfileUploader) error {
	if cfg.Slack.DefaultRoute == nil || cfg.ArtifactsBucket == "" {
		return nil
	}
	return PreStageSlackDefaultRouteProfile(ctx, cfg.Slack.DefaultRoute, cfg.ArtifactsBucket, cfg.ProfileSearchPaths, up)
}

// prestageSlackDefaultRouteForModule is the scoped-init form: only a scoped
// apply of lambda-slack-bridge re-stages (no other module reads the route).
func prestageSlackDefaultRouteForModule(ctx context.Context, cfg *config.Config, module string, up S3ProfileUploader) error {
	if module != "lambda-slack-bridge" {
		return nil
	}
	return prestageSlackDefaultRoute(ctx, cfg, up)
}

// locateSlackDefaultRouteProfile finds the file a route's profile names: the
// path itself when it is a file, else <slug>.yaml / <slug>.yml in each of
// [dir(profile)] + searchPaths, the order profile.Resolve searches. Validation
// and pre-stage both go through it so they can never disagree about which file
// the route means.
func locateSlackDefaultRouteProfile(route *config.SlackDefaultRoute, searchPaths []string) (string, error) {
	if fi, err := os.Stat(route.Profile); err == nil && !fi.IsDir() {
		return route.Profile, nil
	}
	slug := SlackDefaultRouteProfileSlug(route.Profile)
	dirs := append([]string{filepath.Dir(route.Profile)}, searchPaths...)
	for _, dir := range dirs {
		for _, ext := range profile.ProfileExtensions {
			p := filepath.Join(dir, slug+ext)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("slack.default_route.profile %q: no file at that path and no %s.yaml or %s.yml in %v", route.Profile, slug, slug, dirs)
}

// resolveSlackDefaultRouteProfile resolves the located file (extends included),
// or the built-in of the same slug when no file exists.
func resolveSlackDefaultRouteProfile(route *config.SlackDefaultRoute, searchPaths []string) (*profile.SandboxProfile, error) {
	slug := SlackDefaultRouteProfileSlug(route.Profile)
	path, err := locateSlackDefaultRouteProfile(route, searchPaths)
	if err != nil {
		if profile.IsBuiltin(slug) {
			return profile.Resolve(slug, searchPaths)
		}
		return nil, err
	}
	paths := append([]string{filepath.Dir(path), filepath.Dir(route.Profile)}, searchPaths...)
	return profile.Resolve(profile.LeafName(path), paths)
}

// PreStageSlackDefaultRouteProfile uploads the route's profile YAML to
// s3://{bucket}/slack-profiles/{slug}/.km-profile.yaml so a cold-create
// published by the Slack bridge can be provisioned. Mirrors PreStageGitHubProfiles.
//
// A profile that uses extends: is uploaded FLATTENED (resolved, extends cleared):
// the create-handler Lambda has no profiles/base/** fragments, so the raw child
// would fail there with `profile "base/..." not found` (see selectRemoteProfileYAML).
// There is no safe fallback to raw bytes in that case, so a resolve or marshal
// failure is an error. A monolithic profile is uploaded verbatim.
func PreStageSlackDefaultRouteProfile(ctx context.Context, route *config.SlackDefaultRoute, bucket string, searchPaths []string, up S3ProfileUploader) error {
	if route == nil {
		return nil
	}
	// Same lookup as ValidateSlackDefaultRouteProfile, and never an empty
	// placeholder: an empty object would make every cold-create fail later.
	path, lerr := locateSlackDefaultRouteProfile(route, searchPaths)
	var body []byte
	switch {
	case lerr == nil:
		var err error
		if body, err = os.ReadFile(path); err != nil {
			return fmt.Errorf("km init: read slack default-route profile %q for pre-stage: %w", path, err)
		}
	case profile.IsBuiltin(SlackDefaultRouteProfileSlug(route.Profile)):
		// A built-in has no file; upload its resolved form.
		resolved, err := resolveSlackDefaultRouteProfile(route, searchPaths)
		if err != nil {
			return fmt.Errorf("km init: resolve slack default-route profile %q for pre-stage: %w", route.Profile, err)
		}
		if body, err = goyaml.Marshal(resolved); err != nil {
			return fmt.Errorf("km init: marshal slack default-route profile %q: %w", route.Profile, err)
		}
	default:
		return fmt.Errorf("km init: pre-stage: %w", lerr)
	}
	if parsed, err := profile.Parse(body); err == nil && parsed.Extends.IsSet() {
		resolved, err := resolveSlackDefaultRouteProfile(route, searchPaths)
		if err != nil {
			return fmt.Errorf("km init: resolve slack default-route profile %q for pre-stage: %w", route.Profile, err)
		}
		body, err = goyaml.Marshal(resolved)
		if err != nil {
			return fmt.Errorf("km init: marshal flattened slack default-route profile %q: %w", route.Profile, err)
		}
	}
	key := "slack-profiles/" + SlackDefaultRouteProfileSlug(route.Profile) + "/.km-profile.yaml"
	if err := up.PutObject(ctx, bucket, key, body); err != nil {
		return fmt.Errorf("km init: pre-stage slack default-route profile: %w", err)
	}
	return nil
}

// exportSlackDefaultRouteEnv is the BEST-EFFORT form run by
// ExportTerragruntEnvVars (shared by every terragrunt-driving command): on
// success it exports the effective route; on any error it prints one WARN and
// exports none of the four, so the bridge would come up with the route OFF —
// never with a partial or stale route. Commands that apply the bridge also run
// prepareSlackDefaultRoute, which turns that error into a failure.
func exportSlackDefaultRouteEnv(cfg *config.Config) {
	if cfg.Slack.DefaultRoute == nil {
		return
	}
	lists, err := effectiveSlackDefaultRoute(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "WARN: slack.default_route not exported (the bridge would run with the route OFF): %v\n", err)
		return
	}
	setSlackDefaultRouteEnv(lists)
}

// setSlackDefaultRouteEnv exports the four KM_SLACK_DEFAULT_ROUTE_* vars
// consumed by infra/live/use1/lambda-slack-bridge/terragrunt.hcl: ALLOW is the
// install list, PROFILE_ALLOW the route profile's list (either may be empty).
// All four or none: callers pass a fully-resolved route. env-wins drift WARN
// mirrors KM_SLACK_ALLOW.
func setSlackDefaultRouteEnv(r slackDefaultRouteLists) {
	for k, want := range map[string]string{
		"KM_SLACK_DEFAULT_ROUTE_ALIAS":         r.Alias,
		"KM_SLACK_DEFAULT_ROUTE_PROFILE":       r.Profile,
		"KM_SLACK_DEFAULT_ROUTE_ALLOW":         strings.Join(r.Install, ","),
		"KM_SLACK_DEFAULT_ROUTE_PROFILE_ALLOW": strings.Join(r.ProfileList, ","),
	} {
		if envVal := os.Getenv(k); envVal != "" && envVal != want {
			fmt.Fprintf(os.Stderr, "WARN: %s=%s (env) overrides km-config.yaml slack.default_route value %s\n", k, envVal, want)
		} else if envVal == "" {
			os.Setenv(k, want) //nolint:errcheck
		}
	}
}

// readFileOrEmpty reads a file and returns its bytes. When the file is missing
// or unreadable, returns nil (zero bytes) — the upload proceeds with empty content
// so the S3 key exists and operators can replace it manually.
func readFileOrEmpty(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		// Missing files are non-fatal — warn via stderr so the operator can see the gap.
		fmt.Fprintf(os.Stderr, "[warn] km init: pre-stage: could not read %s: %v (uploading empty placeholder)\n", path, err)
		return nil
	}
	return data
}

func NewInitCmd(cfg *config.Config) *cobra.Command {
	var awsProfile string
	var region string
	var verbose bool
	var sidecarsOnly bool
	var lambdasOnly bool
	var dryRun bool
	var plan bool
	var acceptDestroys bool
	var onlyModule string
	var githubFlag, slackFlag, h1Flag, emailFlag, webhooksFlag, wizFlag bool

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize all regional infrastructure (network, DynamoDB, SES, S3 replication, TTL handler)",
		Long:  helpText("init"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if awsProfile == "" {
				awsProfile = "klanker-application"
			}
			// Phase 105: resolve scoped module flags before any other dispatch.
			scopedModule, scopedErr := ResolveScopedModule(onlyModule, githubFlag, slackFlag, h1Flag, emailFlag, webhooksFlag, wizFlag)
			if scopedErr != nil {
				return scopedErr
			}
			if scopedModule != "" && (plan || sidecarsOnly || lambdasOnly) {
				return fmt.Errorf("--only/--github/--slack/--h1/--email/--webhooks/--wiz cannot be combined with --plan, --sidecars, or --lambdas")
			}
			// Phase 84.2: --plan always wins over --dry-run / sidecars / lambdas (Decision 1).
			if plan && (sidecarsOnly || lambdasOnly) {
				return fmt.Errorf("--plan cannot be combined with --sidecars or --lambdas")
			}
			if plan {
				return RunInitPlanFunc(cfg, awsProfile, region, verbose, acceptDestroys)
			}
			// Phase 105: scoped single-module apply path (runInitScopedFunc stub in Plan 02;
			// replaced by real implementation in Plan 03).
			if scopedModule != "" {
				return runInitScopedFunc(cfg, awsProfile, region, verbose, scopedModule, dryRun, acceptDestroys)
			}
			if sidecarsOnly || lambdasOnly {
				return runInitPartial(cfg, awsProfile, region, verbose, sidecarsOnly, lambdasOnly)
			}
			if dryRun {
				return runInitDryRun(cfg, region)
			}
			return runInit(cfg, awsProfile, region, verbose)
		},
	}

	cmd.Flags().StringVar(&awsProfile, "aws-profile", "klanker-application",
		"AWS CLI profile to use for provisioning")
	cmd.Flags().StringVar(&region, "region", "us-east-1",
		"AWS region to initialize (e.g. us-east-1, ca-central-1)")
	cmd.Flags().BoolVar(&verbose, "verbose", false,
		"Show full terragrunt/terraform output")
	cmd.Flags().BoolVar(&sidecarsOnly, "sidecars", false,
		"Only rebuild and upload sidecars + km binary + toolchain (skip Terraform)")
	cmd.Flags().BoolVar(&lambdasOnly, "lambdas", false,
		"Only rebuild and deploy Lambda functions (skip Terraform)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", true,
		"Show what would be initialized without making changes (use --dry-run=false to execute)")
	cmd.Flags().BoolVar(&plan, "plan", false,
		"Run terragrunt plan per module with destroy-class safety gate; never applies (independent of --dry-run)")
	cmd.Flags().BoolVar(&acceptDestroys, "i-accept-destroys", false,
		"Clear --plan exit code from 1 to 0 when only failures are protected destroys (per-invocation; never persisted; does NOT auto-apply)")
	if err := cmd.Flags().MarkHidden("i-accept-destroys"); err != nil {
		// Hidden registration shouldn't fail — flag is being registered immediately above.
		// Surface as panic at startup so the bug is loud (matches MarkHidden usage in create.go).
		panic(fmt.Sprintf("MarkHidden i-accept-destroys: %v", err))
	}
	// Phase 105: scoped single-module flags.
	cmd.Flags().StringVar(&onlyModule, "only", "",
		fmt.Sprintf("Apply a single curated terragrunt module (env+IAM only). Allowed: %s; gated (via --only only): %s",
			strings.Join(scopedCheapAllowlist, ", "), strings.Join(scopedGatedAllowlist, ", ")))
	cmd.Flags().BoolVar(&githubFlag, "github", false,
		"Scoped apply of lambda-github-bridge (sugar for --only lambda-github-bridge)")
	cmd.Flags().BoolVar(&slackFlag, "slack", false,
		"Scoped apply of lambda-slack-bridge (sugar for --only lambda-slack-bridge)")
	cmd.Flags().BoolVar(&h1Flag, "h1", false,
		"Scoped apply of lambda-h1-bridge (sugar for --only lambda-h1-bridge)")
	cmd.Flags().BoolVar(&emailFlag, "email", false,
		"Scoped apply of email-handler (sugar for --only email-handler)")
	cmd.Flags().BoolVar(&webhooksFlag, "webhooks", false,
		"Scoped apply of lambda-webhook-bridge (sugar for --only lambda-webhook-bridge)")
	cmd.Flags().BoolVar(&wizFlag, "wiz", false,
		"Scoped apply of wiz-outpost-connector (sugar for --only wiz-outpost-connector)")

	return cmd
}

// runInitDryRun prints what km init would do without making any changes.
func runInitDryRun(cfg *config.Config, region string) error {
	repoRoot := findRepoRoot()
	// Region LABEL, not the raw region: every path that actually applies —
	// RunInitWithRunner, RunInitPlanWithRunner, RunInitScopedWithRunner — builds
	// regionDir from compiler.RegionLabel(region). Using `region` here made
	// --dry-run print infra/live/us-east-1/... for directories that live at
	// infra/live/use1/..., contradicting the banner on the very next line.
	regionDir := filepath.Join(repoRoot, "infra", "live", compiler.RegionLabel(region))

	printBanner("km init --dry-run", fmt.Sprintf("%s (%s)", region, compiler.RegionLabel(region)))

	fmt.Println()
	fmt.Println("The following steps would be performed:")
	fmt.Println()

	// DNS
	if cfg.Domain != "" {
		fmt.Printf("  1. DNS: ensure hosted zone and NS delegation for %s\n", cfg.GetEmailDomain())
	} else {
		fmt.Printf("  1. DNS: [skip] no domain configured\n")
	}

	// Builds
	fmt.Printf("  2. Build Lambda zips\n")
	if cfg.ArtifactsBucket != "" {
		fmt.Printf("  3. Build and upload sidecars to s3://%s\n", cfg.ArtifactsBucket)
		if cfg.ShouldBuildContainerImages() {
			fmt.Printf("  4. Build and push km-sandbox container image to ECR\n")
			fmt.Printf("  5. Build and push sidecar container images to ECR\n")
		} else {
			fmt.Printf("  4. [skip] km-sandbox ECR image — container_substrates_enabled=false\n")
			fmt.Printf("  5. [skip] sidecar ECR images — container_substrates_enabled=false\n")
		}
		fmt.Printf("  6. Upload create-handler toolchain to s3://%s\n", cfg.ArtifactsBucket)
		fmt.Printf("  7. Force create-handler Lambda cold start\n")
		fmt.Printf("  8. Ensure proxy CA certificate in s3://%s\n", cfg.ArtifactsBucket)
	} else {
		fmt.Printf("  3. [skip] artifacts_bucket not configured — sidecar/toolchain uploads skipped\n")
	}

	// SSM + identity
	if cfg.SafePhrase != "" {
		fmt.Printf("  9. Write safe phrase to SSM %sconfig/remote-create/safe-phrase\n", cfg.GetSsmPrefix())
	}
	fmt.Printf(" 10. Ensure operator email identity (Ed25519 signing key at %s)\n", awspkg.SigningKeyPath(cfg.GetResourcePrefix(), "operator"))

	// Terraform modules
	// Build a map of env vars that runInit would set from config before applying.
	configEnv := map[string]bool{
		"KM_ARTIFACTS_BUCKET":      cfg.ArtifactsBucket != "",
		"KM_ROUTE53_ZONE_ID":       cfg.Route53ZoneID != "",
		"KM_DOMAIN":                cfg.Domain != "",
		"KM_REGION":                cfg.PrimaryRegion != "",
		"KM_OPERATOR_EMAIL":        cfg.OperatorEmail != "",
		"KM_SCHEDULER_ROLE_ARN":    cfg.SchedulerRoleARN != "",
		"KM_ACCOUNTS_ORGANIZATION": cfg.OrganizationAccountID != "",
		"KM_ACCOUNTS_DNS_PARENT":   cfg.DNSParentAccountID != "",
		"KM_ACCOUNTS_APPLICATION":  cfg.ApplicationAccountID != "",
		"KM_WIZ_OUTPOST_JSON":      cfg.Wiz.Outpost != nil,
		"KM_MODEL_LIBRARY_BUCKET":  cfg.GetModelLibraryBucket() != "",
	}

	fmt.Printf(" 11. Apply regional infrastructure modules (in order):\n")
	modules := regionalModules(regionDir)
	for i, m := range modules {
		skip := ""
		for _, env := range m.envReqs {
			if os.Getenv(env) == "" && !configEnv[env] {
				skip = fmt.Sprintf(" [skip: %s not set]", env)
				break
			}
		}
		if skip == "" && m.skipForRegion(region) {
			skip = " [skip: primary-region-only]"
		}
		relDir := m.dir
		if rel, err := filepath.Rel(repoRoot, m.dir); err == nil {
			relDir = rel
		}
		fmt.Printf("     %2d. %-25s %s%s\n", i+1, m.name, relDir, skip)
	}

	fmt.Println()
	fmt.Println("Run 'km init --dry-run=false' to execute.")
	return nil
}

// ensureOperatorIdentity provisions the operator's Ed25519 signing key and publishes
// the matching public-key row to the {prefix}-identities table. Both steps are
// idempotent: EnsureSandboxIdentity returns the existing SSM key without regenerating
// (a private key from an earlier-failing init carries forward), and PublishIdentity is
// a PutItem. Safe to call multiple times per init. Returns a wrapped error on key-gen or
// publish failure so callers can choose warn-and-continue (km init) or surface-as-check
// (km doctor --republish-operator-identity, which reuses this exact function).
//
// Decoupled from full-fleet apply success (incident 2026-06-14): invoked right after the
// dynamodb-identities module applies (via PublishOperatorIdentityHook) AND as an
// end-of-init backstop, so a later-module wedge can no longer strand the publish.
func ensureOperatorIdentity(ctx context.Context, cfg *config.Config, awsCfg aws.Config) error {
	ssmClient := ssm.NewFromConfig(awsCfg)
	kmsKeyAlias := os.Getenv("KM_PLATFORM_KMS_KEY_ARN")
	if kmsKeyAlias == "" {
		kmsKeyAlias = cfg.GetPlatformKMSAlias()
	}
	const operatorID = "operator"
	pubKey, err := awspkg.EnsureSandboxIdentity(ctx, ssmClient, cfg.GetResourcePrefix(), operatorID, kmsKeyAlias)
	if err != nil {
		return fmt.Errorf("operator identity key generation: %w", err)
	}
	dynamoClient := dynamodb.NewFromConfig(awsCfg)
	operatorEmail := fmt.Sprintf("operator@%s", cfg.GetEmailDomain())
	if err := awspkg.PublishIdentity(ctx, dynamoClient, cfg.GetIdentityTableName(), operatorID, operatorEmail,
		pubKey, nil, "required", "required", "off", "operator", []string{"*"}); err != nil {
		return fmt.Errorf("operator identity publish: %w", err)
	}
	return nil
}

func runInit(cfg *config.Config, awsProfile, region string, verbose bool) error {
	ctx := context.Background()

	// Validate AWS credentials
	awsCfg, err := awspkg.LoadAWSConfig(ctx, awsProfile)
	if err != nil {
		return fmt.Errorf("failed to load AWS config (profile=%s): %w", awsProfile, err)
	}
	if err := awspkg.ValidateCredentials(ctx, awsCfg); err != nil {
		return fmt.Errorf("AWS credential validation failed: %w", err)
	}

	// Phase 103: hard-fail on a missing h1 event @file BEFORE exporting/deploying
	// (parity with PublishH1CommandsToSSM's command @file hard error). Resolved in
	// place so the export below marshals inlined event prompts into KM_H1_PROGRAMS.
	if len(cfg.H1.Programs) > 0 {
		configDir := "."
		if cfg.ConfigFilePath != "" {
			configDir = filepath.Dir(cfg.ConfigFilePath)
		}
		resolvedH1, rerr := ResolveH1EventPrompts(cfg.H1.Programs, configDir)
		if rerr != nil {
			return fmt.Errorf("km init: h1 event prompt: %w", rerr)
		}
		cfg.H1.Programs = resolvedH1
	}

	// Phase 127 follow-up: hard-fail on a missing webhook rule @file BEFORE
	// exporting/deploying (parity with the h1 event / github command @file hard
	// errors above). Resolved in place so the export below marshals inlined
	// rule prompts into KM_WEBHOOK_SOURCES.
	if len(cfg.Webhooks.Sources) > 0 {
		configDir := "."
		if cfg.ConfigFilePath != "" {
			configDir = filepath.Dir(cfg.ConfigFilePath)
		}
		resolvedWebhooks, rerr := ResolveWebhookPrompts(cfg.Webhooks.Sources, configDir)
		if rerr != nil {
			return fmt.Errorf("km init: webhook rule prompt: %w", rerr)
		}
		cfg.Webhooks.Sources = resolvedWebhooks
	}

	// Export config values as env vars for Terragrunt's site.hcl get_env() calls
	// and for the envReqs checks in regionalModules.
	ExportTerragruntEnvVars(cfg)
	// Resolve the platform CMK ARN so bridge/handler Lambdas encrypt env vars under it
	// (grant-independent decrypt; survives role recreation).
	exportPlatformKMSKeyARN(ctx, awsCfg, cfg)

	// Phase 91.1: auto-populate KM_SLACK_BOT_USER_ID from SSM at
	// {prefix}slack/bot-user-id (written by km slack init / rotate-token).
	// Non-fatal — first-install will silently skip when the param doesn't exist.
	EnsureSlackBotUserIDFromSSM(ctx, cfg, awsCfg)

	// Phase 99: publish github.commands to SSM {prefix}/config/github/commands.
	// @file prompts are resolved relative to the km-config.yaml directory and
	// inlined into the JSON before writing (the bridge Lambda has no filesystem).
	// Dormant when len(cfg.Github.Commands) == 0 (byte-identical to pre-99).
	if len(cfg.Github.Commands) > 0 {
		ssmClientForCommands := ssm.NewFromConfig(awsCfg)
		if pubErr := PublishGitHubCommandsToSSM(ctx, ssmClientForCommands, cfg, os.Stderr); pubErr != nil {
			return fmt.Errorf("km init: github commands: %w", pubErr)
		}
	}

	// Phase 103: publish the merged install-wide HackerOne CommandSet to SSM
	// {prefix}/config/h1/commands (base64-encoded envelope). The km-h1-bridge reads
	// it at cold start (SSMCommandsFetcher). PublishH1CommandsToSSM self-gates: when
	// no program declares any command it returns nil without calling SSM (dormant —
	// byte-identical to pre-H1). @file prompts are inlined relative to km-config.yaml.
	if len(cfg.H1.Programs) > 0 {
		ssmClientForH1Commands := ssm.NewFromConfig(awsCfg)
		if pubErr := PublishH1CommandsToSSM(ctx, ssmClientForH1Commands, cfg, os.Stderr); pubErr != nil {
			return fmt.Errorf("km init: h1 commands: %w", pubErr)
		}
	}

	// Phase 84.3: hard-fail early when the artifacts bucket doesn't exist —
	// prevents confusing mid-flight failures in s3-replication, create-handler, etc.
	if cfg.ArtifactsBucket != "" {
		if err := ensureArtifactsBucketExists(ctx, cfg, os.Stderr, nil); err != nil {
			return err
		}
	}

	// Phase 127: mint a bearer token per configured webhook source, ONCE.
	// mintWebhookSecretIfAbsent never overwrites an existing SSM parameter, so a
	// re-run of `km init` cannot rotate a token out from under a live third-party
	// integration (Wiz et al.). The token is printed only on first creation —
	// this is the only place it is ever shown in plaintext.
	if len(cfg.Webhooks.Sources) > 0 {
		secretClient := &ssmSecretClientAdapter{inner: ssm.NewFromConfig(awsCfg)}
		for _, src := range cfg.Webhooks.Sources {
			if src.Auth.SecretPath == "" {
				continue // no secret path configured for this source — nothing to mint
			}
			minted, token, mintErr := mintWebhookSecretIfAbsent(ctx, secretClient, src.Auth.SecretPath)
			if mintErr != nil {
				fmt.Printf("  ⚠ webhook source %q: %v\n", src.Name, mintErr)
				continue
			}
			if minted {
				fmt.Println()
				fmt.Printf("  Minted webhook token for source %q.\n", src.Name)
				fmt.Printf("  Paste this into the %s integration's Authorization header — it is shown ONCE:\n\n", src.Name)
				fmt.Printf("      Bearer %s\n\n", token)
				fmt.Printf("  Stored at SSM %s\n", src.Auth.SecretPath)
			}
		}
	}

	// Phase 127: pre-stage a profile YAML per unique cold-create profile slug
	// across all webhooks.sources[].rules[] so an on_absent:cold-create dispatch
	// can actually provision a box (the bridge's EventBridgeAdapter only ever
	// points the create-handler at s3://{artifacts}/webhook-profiles/{slug}/...;
	// nothing else uploads it). Dormant when no sources are configured.
	if len(cfg.Webhooks.Sources) > 0 && cfg.ArtifactsBucket != "" {
		uploader := &s3ProfileUploaderClient{inner: s3.NewFromConfig(awsCfg)}
		if err := PreStageWebhookProfiles(ctx, cfg.Webhooks.Sources, cfg.ArtifactsBucket, uploader); err != nil {
			return fmt.Errorf("km init: webhook profiles: %w", err)
		}
	}

	// 2026-10-16 / 2026-10-22: Slack default route + channel routes. Validate
	// (deny-by-default, profiles carry Slack inbound), pre-stage for cold-create,
	// write the channel table and export its hash. With neither block the call
	// still runs: it empties a table left by an earlier config and exports "".
	if err := prepareSlackDefaultRoute(cfg); err != nil {
		return fmt.Errorf("km init: %w", err)
	}
	if err := prestageSlackDefaultRoute(ctx, cfg, &s3ProfileUploaderClient{inner: s3.NewFromConfig(awsCfg)}); err != nil {
		return err
	}
	if err := prepareSlackChannelRoutesWithAWS(ctx, cfg, awsCfg, &s3ProfileUploaderClient{inner: s3.NewFromConfig(awsCfg)}); err != nil {
		return fmt.Errorf("km init: %w", err)
	}

	repoRoot := findRepoRoot()

	printBanner("km init", fmt.Sprintf("%s (%s)", region, compiler.RegionLabel(region)))

	// Always ensure the email subdomain hosted zone AND NS delegation exist.
	// Even if the zone ID is known, delegation in the DNS parent account may be missing.
	// Skip if domain is blank OR if dns_parent account is blank (delegation would have nowhere to go).
	if cfg.Domain != "" && cfg.DNSParentAccountID == "" {
		fmt.Printf("  [warn] DNS delegation skipped — accounts.dns_parent not set in km-config.yaml\n")
	}
	if cfg.Domain != "" && cfg.DNSParentAccountID != "" {
		fmt.Println()
		fmt.Printf("Ensuring DNS zone and NS delegation for %s...\n", cfg.GetEmailDomain())
		zoneID, err := ensureSandboxHostedZone(ctx, cfg)
		if err != nil {
			fmt.Printf("  [warn] DNS zone setup failed: %v\n", err)
			fmt.Printf("  SES will be skipped. Set KM_ROUTE53_ZONE_ID manually to enable.\n")
		} else {
			fmt.Printf("  DNS zone ready: %s\n", zoneID)
			if os.Getenv("KM_ROUTE53_ZONE_ID") == "" {
				os.Setenv("KM_ROUTE53_ZONE_ID", zoneID)
				// Persist to km-config.yaml so future runs don't repeat this
				if persistErr := persistRoute53ZoneID(zoneID); persistErr != nil {
					fmt.Printf("  [warn] Could not save route53_zone_id to km-config.yaml: %v\n", persistErr)
				}
			}
		}
	}

	// Step 1: Build Lambda zips
	fmt.Println()
	fmt.Printf("Building Lambdas [%s]...\n", version.String())
	if err := buildLambdaZips(repoRoot); err != nil {
		fmt.Printf("  [warn] Lambda build failed: %v\n", err)
	}

	// Step 2: Build and upload sidecars
	fmt.Println()
	fmt.Printf("Building and uploading sidecars [%s]...\n", version.String())
	if cfg.ArtifactsBucket != "" {
		if err := buildAndUploadSidecars(repoRoot, cfg.ArtifactsBucket); err != nil {
			fmt.Printf("  [warn] Sidecar build/upload failed: %v\n", err)
		}
	} else {
		fmt.Printf("  [skip] artifacts_bucket not configured\n")
	}

	// Step 2a: Build and push km-sandbox container image to ECR.
	// Skip when container_substrates_enabled=false — container images are only
	// pulled by the docker and ecs substrates. EC2 sandboxes get raw binaries
	// from S3 (Step 2 above), so EC2-only deployments can save ~2–10 min/init
	// by disabling this in km-config.yaml.
	if cfg.ShouldBuildContainerImages() {
		fmt.Println()
		fmt.Printf("Building and pushing km-sandbox image [%s]...\n", version.String())
		if err := buildAndPushSandboxImage(repoRoot, cfg); err != nil {
			fmt.Printf("  [warn] Sandbox image build/push failed: %v\n", err)
		} else {
			fmt.Printf("  km-sandbox image pushed to ECR\n")
		}

		// Step 2a.1: Build and push sidecar container images to ECR
		fmt.Println()
		fmt.Printf("Building and pushing sidecar images [%s]...\n", version.String())
		if err := buildAndPushSidecarImages(repoRoot, cfg); err != nil {
			fmt.Printf("  [warn] Sidecar image build/push failed: %v\n", err)
		} else {
			fmt.Printf("  All sidecar images pushed to ECR\n")
		}
	} else {
		fmt.Println()
		fmt.Println("Skipping ECR image builds — container_substrates_enabled=false (EC2-only deployment)")
	}

	// Step 2b: Upload create-handler toolchain (km + terraform + terragrunt + infra/) to S3
	fmt.Println()
	fmt.Println("Uploading create-handler toolchain...")
	if cfg.ArtifactsBucket != "" {
		if err := uploadCreateHandlerToolchain(repoRoot, cfg.ArtifactsBucket); err != nil {
			fmt.Printf("  [warn] Toolchain upload failed: %v\n", err)
		}
	} else {
		fmt.Printf("  [skip] artifacts_bucket not configured\n")
	}

	// Step 2c: Force Lambda cold start so it downloads the fresh toolchain.
	// The create-handler caches toolchain via sync.Once per container.
	if cfg.ArtifactsBucket != "" {
		fmt.Println()
		fmt.Println("Forcing create-handler Lambda cold start...")
		if err := forceLambdaColdStart(ctx, awsCfg, cfg.GetResourcePrefix()); err != nil {
			fmt.Printf("  [warn] Lambda cold start trigger failed: %v\n", err)
		} else {
			fmt.Printf("  ✓ Lambda environment updated (next invocation downloads fresh toolchain)\n")
		}
	}

	// Step 3: Ensure proxy CA cert+key in S3
	fmt.Println()
	fmt.Println("Ensuring proxy CA certificate...")
	if cfg.ArtifactsBucket != "" {
		if err := ensureProxyCACert(repoRoot, cfg.ArtifactsBucket); err != nil {
			fmt.Printf("  [warn] Proxy CA setup failed: %v\n", err)
			fmt.Printf("  MITM budget enforcement will use goproxy's default CA.\n")
		}
	} else {
		fmt.Printf("  [skip] artifacts_bucket not configured\n")
	}

	// Auto-generate safe phrase if missing (avoids silently disabling KM-AUTH
	// email-to-create authorization). Persist to km-config.yaml BEFORE writing
	// to SSM so a YAML failure doesn't leave SSM holding a phrase no operator
	// command will ever read.
	if cfg.SafePhrase == "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			fmt.Printf("  ⚠ Failed to generate safe phrase: %v\n", err)
		} else {
			generated := hex.EncodeToString(buf)
			if err := persistKMConfigFields(map[string]string{"safe_phrase": generated}); err != nil {
				fmt.Printf("  ⚠ Failed to persist generated safe phrase to km-config.yaml: %v\n", err)
			} else {
				cfg.SafePhrase = generated
				fmt.Printf("  Safe phrase generated and written to km-config.yaml\n")
			}
		}
	}

	// Write safe phrase to SSM (idempotent — overwrites to stay in sync with config).
	if cfg.SafePhrase != "" {
		ssmClient := ssm.NewFromConfig(awsCfg)
		safePhraseKey := cfg.GetSsmPrefix() + "config/remote-create/safe-phrase"
		_, putErr := ssmClient.PutParameter(ctx, &ssm.PutParameterInput{
			Name:      aws.String(safePhraseKey),
			Value:     aws.String(cfg.SafePhrase),
			Type:      ssmtypes.ParameterTypeSecureString,
			Overwrite: aws.Bool(true),
		})
		if putErr != nil {
			fmt.Printf("  ⚠ Failed to write safe phrase to SSM: %v\n", putErr)
		} else {
			fmt.Printf("  Safe phrase written to SSM: %s\n", safePhraseKey)
		}
	}

	// Step 4: Apply regional infrastructure
	fmt.Println()
	fmt.Println("Applying infrastructure...")
	runner := terragrunt.NewRunner(awsProfile, repoRoot)
	runner.Verbose = verbose

	// Publish the operator identity the instant the dynamodb-identities module applies,
	// not at the end of init — RunInitWithRunner invokes this hook in its module loop
	// (see PublishOperatorIdentityHook). This decouples the publish from every LATER
	// module's success; a wedge (e.g. a dynamodb-slack-threads GSI backfill exceeding its
	// timeout) can no longer abort init before the publish and leave the operator with a
	// private key in SSM but no public-key row → unknown_sender (incident 2026-06-14).
	// The end-of-init block below remains as an idempotent backstop. Cleared on return so
	// a subsequent in-process init re-binds it to its own cfg/awsCfg.
	PublishOperatorIdentityHook = func(hookCtx context.Context) error {
		return ensureOperatorIdentity(hookCtx, cfg, awsCfg)
	}
	defer func() { PublishOperatorIdentityHook = nil }()

	// Phase 125: bind the NAT-disable refuse guard, closed over cfg + awsCfg +
	// repoRoot + region so RunInitWithRunner's module loop can invoke it
	// immediately before the network module applies. Cleared on return so a
	// subsequent in-process init re-binds it to its own cfg/awsCfg.
	InitNATDisableGuardHook = func(hookCtx context.Context) error {
		return checkNATDisableGuardBeforeApply(hookCtx, cfg, awsCfg, repoRoot, region)
	}
	defer func() { InitNATDisableGuardHook = nil }()

	// Phase 127: bind the webhook bridge URL publisher, closed over cfg + awsCfg,
	// so RunInitWithRunner's module loop can invoke it the instant
	// lambda-webhook-bridge applies. Cleared on return so a subsequent
	// in-process init re-binds it to its own cfg/awsCfg.
	PublishWebhookBridgeURLHook = func(hookCtx context.Context, functionURL string) error {
		return publishWebhookBridgeURLToSSM(hookCtx, ssm.NewFromConfig(awsCfg), cfg, functionURL)
	}
	defer func() { PublishWebhookBridgeURLHook = nil }()

	if err := RunInitWithRunner(runner, repoRoot, region); err != nil {
		return err
	}

	// Step 5 (idempotent backstop): re-ensure the operator identity at end of init.
	// On a clean run RunInitWithRunner already published it (the hook above) right after
	// dynamodb-identities applied, so this is a confirming no-op; it repeats the
	// idempotent ensure+publish to cover a transient in-loop publish failure. The
	// {prefix}-identities table must exist by now (dynamodb-identities applied above);
	// EnsureSandboxIdentity returns the existing SSM key without regenerating, and
	// PublishIdentity is a PutItem — safe to run twice in one init.
	{
		fmt.Println()
		fmt.Println("Ensuring operator email identity...")
		if idErr := ensureOperatorIdentity(ctx, cfg, awsCfg); idErr != nil {
			fmt.Printf("  ⚠ Operator identity: %v\n", idErr)
		} else {
			fmt.Printf("  ✓ Operator identity: Ed25519 key at /%s/sandbox/operator/signing-key\n", cfg.GetResourcePrefix())
		}
	}

	// Display email-to-create details if operator email and safe phrase are configured.
	if cfg.OperatorEmail != "" || cfg.SafePhrase != "" {
		fmt.Println()
		fmt.Println("Email-to-create:")
		fmt.Printf("  Send to:     operator@%s\n", cfg.GetEmailDomain())
		if cfg.OperatorEmail != "" {
			fmt.Printf("  Operator:    %s\n", cfg.OperatorEmail)
		}
		if cfg.SafePhrase != "" {
			fmt.Printf("  KM-AUTH:     %s\n", cfg.SafePhrase)
		}
		fmt.Printf("  SSM key:     %sconfig/remote-create/safe-phrase\n", cfg.GetSsmPrefix())
	}

	return nil
}

// runInitPartial runs a subset of init steps for fast iteration.
// --sidecars: rebuild km + sidecars, upload to S3, upload toolchain, force Lambda cold start.
// --lambdas: rebuild and deploy Lambda zips.
// Both can be combined.
func runInitPartial(cfg *config.Config, awsProfile, region string, verbose, sidecars, lambdas bool) error {
	ctx := context.Background()

	awsCfg, err := awspkg.LoadAWSConfig(ctx, awsProfile)
	if err != nil {
		return fmt.Errorf("failed to load AWS config (profile=%s): %w", awsProfile, err)
	}
	if err := awspkg.ValidateCredentials(ctx, awsCfg); err != nil {
		return fmt.Errorf("AWS credential validation failed: %w", err)
	}

	if cfg.ArtifactsBucket != "" && os.Getenv("KM_ARTIFACTS_BUCKET") == "" {
		os.Setenv("KM_ARTIFACTS_BUCKET", cfg.ArtifactsBucket)
	}

	repoRoot := findRepoRoot()

	if lambdas {
		printBanner("km init --lambdas", region)
		fmt.Println()
		fmt.Printf("Building Lambdas [%s]...\n", version.String())
		if err := buildLambdaZips(repoRoot); err != nil {
			return fmt.Errorf("lambda build failed: %w", err)
		}

		// Force cold start so new code takes effect.
		fmt.Println()
		fmt.Println("Forcing create-handler Lambda cold start...")
		if err := forceLambdaColdStart(ctx, awsCfg, cfg.GetResourcePrefix()); err != nil {
			fmt.Printf("  [warn] Lambda cold start trigger failed: %v\n", err)
		} else {
			fmt.Printf("  ✓ Lambda environment updated\n")
		}
	}

	if sidecars {
		printBanner("km init --sidecars", region)

		if cfg.ArtifactsBucket == "" {
			return fmt.Errorf("artifacts_bucket not configured in km-config.yaml")
		}

		fmt.Println()
		fmt.Printf("Building and uploading sidecars [%s]...\n", version.String())
		if err := buildAndUploadSidecars(repoRoot, cfg.ArtifactsBucket); err != nil {
			return fmt.Errorf("sidecar build/upload failed: %w", err)
		}

		fmt.Println()
		fmt.Println("Uploading create-handler toolchain...")
		if err := uploadCreateHandlerToolchain(repoRoot, cfg.ArtifactsBucket); err != nil {
			return fmt.Errorf("toolchain upload failed: %w", err)
		}

		// Force cold start so Lambda picks up new km binary.
		fmt.Println()
		fmt.Println("Forcing create-handler Lambda cold start...")
		if err := forceLambdaColdStart(ctx, awsCfg, cfg.GetResourcePrefix()); err != nil {
			fmt.Printf("  [warn] Lambda cold start trigger failed: %v\n", err)
		} else {
			fmt.Printf("  ✓ Lambda environment updated\n")
		}
	}

	fmt.Println()
	fmt.Println("Done.")
	return nil
}

// ExportTerragruntEnvVars exports the full set of env vars that Terragrunt's site.hcl
// (and the per-module terragrunt.hcl files) consume via get_env(). Exported so the
// cmd_test package can verify the correct vars are set without triggering a full
// runInit (which requires real AWS credentials).
//
// Every km command that invokes terragrunt must call this exactly once before the
// first terragrunt invocation. The current canonical set is:
//
//	KM_ARTIFACTS_BUCKET, KM_ACCOUNTS_ORGANIZATION, KM_ACCOUNTS_DNS_PARENT,
//	KM_ACCOUNTS_APPLICATION, KM_DOMAIN, KM_REGION, KM_REGION_LABEL,
//	KM_OPERATOR_EMAIL, KM_SCHEDULER_ROLE_ARN, KM_RESOURCE_PREFIX,
//	KM_EMAIL_SUBDOMAIN, KM_ROUTE53_ZONE_ID
//
// Phase 84.1 (plan 01) added KM_ROUTE53_ZONE_ID + KM_REGION_LABEL to close GAP-1 /
// GAP-7 from Phase 84 UAT (`km bootstrap --shared-ses` previously failed to apply
// the foundation MX/DKIM/verification records because KM_ROUTE53_ZONE_ID was unset).
// Renamed in plan 84.1-01 Task 2 from its prior, narrower-scoped name — single
// canonical helper across all 8 production callers, NO shim (H5, plan-checker rev 1).
// exportPlatformKMSKeyARN resolves the platform KMS alias (cfg.GetPlatformKMSAlias,
// created by km bootstrap) to its underlying key ARN and exports it as
// KM_PLATFORM_KMS_KEY_ARN, which terragrunt feeds into the bridge/handler Lambda
// `kms_key_arn` input (get_env("KM_PLATFORM_KMS_KEY_ARN","")).
//
// Why this matters: with kms_key_arn set, a Lambda encrypts its env vars under the
// customer-managed platform CMK (whose default key policy delegates to IAM root), so
// the execution role's identity-based kms:Decrypt authorizes env decryption DIRECTLY —
// no KMS grant. Without it, Lambda falls back to the aws/lambda managed key, whose
// decrypt rides on a role-pinned grant that a role-recreating km init orphans → the
// function 502s with no logs (the incident this fixes).
//
// Fail-soft: respects an operator-set value; if the alias can't be resolved (e.g. a
// fresh install before km bootstrap), logs an info line and leaves the var unset
// (managed-key fallback — no worse than before).
func exportPlatformKMSKeyARN(ctx context.Context, awsCfg aws.Config, cfg *config.Config) {
	if os.Getenv("KM_PLATFORM_KMS_KEY_ARN") != "" {
		return // operator override or already resolved this run
	}
	alias := cfg.GetPlatformKMSAlias()
	if alias == "" {
		return
	}
	arn, err := awspkg.ResolveKeyARN(ctx, kms.NewFromConfig(awsCfg), alias)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  [info] platform KMS key %s not resolved (%v); Lambda env vars stay on the aws/lambda managed key\n", alias, err)
		return
	}
	os.Setenv("KM_PLATFORM_KMS_KEY_ARN", arn) //nolint:errcheck
}

func ExportTerragruntEnvVars(cfg *config.Config) {
	// Phase 84.3: warnAndSetEnv emits a drift WARN to stderr when an env var is
	// already set to a different value than the yaml-configured value, then sets
	// the env var only when it is currently unset. env-wins semantics preserved.
	// yamlKey is the dotted yaml path used in the WARN message (e.g. "region").
	//
	// Phase 84.3 gap closure 1: use cfg.YAMLDefaults[yamlKey] for the drift
	// comparison instead of cfgVal. After viper AutomaticEnv(), cfgVal already
	// equals envVal for env-bound keys (e.g. KM_REGION bakes into cfg.PrimaryRegion),
	// so the comparison cfgVal != envVal is always false and no WARN fires. The
	// YAMLDefaults snapshot captures the raw yaml value before env baking.
	warnAndSetEnv := func(envKey, yamlKey, cfgVal string) {
		envVal := os.Getenv(envKey)
		if envVal == "" {
			// env not set — no drift possible; set from cfgVal if available.
			if cfgVal != "" {
				os.Setenv(envKey, cfgVal) //nolint:errcheck
			}
			return
		}
		// Use yaml snapshot for drift comparison; fall back to cfgVal if no snapshot.
		// After viper AutomaticEnv(), cfgVal == envVal for env-bound keys, so the
		// snapshot is required to detect real yaml↔env divergence (Phase 84.3 gap 1).
		yamlVal := cfgVal
		if cfg.YAMLDefaults != nil {
			if snap, ok := cfg.YAMLDefaults[yamlKey]; ok {
				yamlVal = snap
			}
		}
		if yamlVal != "" && envVal != yamlVal {
			fmt.Fprintf(os.Stderr, "WARN: %s=%s (env) overrides km-config.yaml %s=%s\n", envKey, envVal, yamlKey, yamlVal)
		}
		// env wins — do not override with cfg value
	}

	// Phase 84.1: KM_ROUTE53_ZONE_ID — required by infra/live/use1/ses-shared-rule-set/
	// terragrunt.hcl get_env("KM_ROUTE53_ZONE_ID", "") for DKIM / MX / verification
	// records. Was previously set only inside runInit via ensureSandboxHostedZone,
	// which never fires from km bootstrap. Closes GAP-1 (Phase 84 UAT).
	warnAndSetEnv("KM_ROUTE53_ZONE_ID", "route53_zone_id", cfg.Route53ZoneID)

	// Phase 84.1: KM_REGION_LABEL — short region form (e.g. "use1") consumed by
	// site.hcl and various terragrunt.hcl files. Derived via compiler.RegionLabel.
	regionLabel := ""
	if cfg.PrimaryRegion != "" {
		regionLabel = compiler.RegionLabel(cfg.PrimaryRegion)
	}
	warnAndSetEnv("KM_REGION_LABEL", "region_label", regionLabel)

	warnAndSetEnv("KM_ARTIFACTS_BUCKET", "artifacts_bucket", cfg.ArtifactsBucket)

	// Model library bucket: derived, not configured, so no yaml drift key.
	if b := cfg.GetModelLibraryBucket(); b != "" && os.Getenv("KM_MODEL_LIBRARY_BUCKET") == "" {
		os.Setenv("KM_MODEL_LIBRARY_BUCKET", b) //nolint:errcheck
	}

	// KM_ACCOUNTS_* — yaml-authoritative for reads (Phase 84.3 Plan 02); exports
	// still happen so terragrunt subprocesses see the correct values.
	warnAndSetEnv("KM_ACCOUNTS_ORGANIZATION", "accounts.organization", cfg.OrganizationAccountID)
	warnAndSetEnv("KM_ACCOUNTS_DNS_PARENT", "accounts.dns_parent", cfg.DNSParentAccountID)
	warnAndSetEnv("KM_ACCOUNTS_APPLICATION", "accounts.application", cfg.ApplicationAccountID)

	warnAndSetEnv("KM_DOMAIN", "domain", cfg.Domain)
	warnAndSetEnv("KM_REGION", "region", cfg.PrimaryRegion)
	warnAndSetEnv("KM_OPERATOR_EMAIL", "operator_email", cfg.OperatorEmail)
	warnAndSetEnv("KM_SCHEDULER_ROLE_ARN", "scheduler_role_arn", cfg.SchedulerRoleARN)

	// Phase 66: multi-instance prefix and email subdomain.
	// Always export these so site.hcl get_env("KM_RESOURCE_PREFIX", "km") picks up the value.
	// An empty string is a valid export (site.hcl fallback "km" kicks in).
	// No cfgVal guard — warnAndSetEnv only warns when cfgVal != ""; prefix can be "".
	//
	// Phase 84.3 gap closure 1: use YAMLDefaults for drift comparison so the WARN
	// fires even when env baking makes cfg.ResourcePrefix == envVal.
	prefix := cfg.GetResourcePrefix()
	yamlPrefix := prefix
	if cfg.YAMLDefaults != nil {
		if snap, ok := cfg.YAMLDefaults["resource_prefix"]; ok && snap != "" {
			yamlPrefix = snap
		}
	}
	if envVal := os.Getenv("KM_RESOURCE_PREFIX"); envVal != "" && yamlPrefix != "" && envVal != yamlPrefix {
		fmt.Fprintf(os.Stderr, "WARN: KM_RESOURCE_PREFIX=%s (env) overrides km-config.yaml resource_prefix=%s\n", envVal, yamlPrefix)
	}
	if os.Getenv("KM_RESOURCE_PREFIX") == "" {
		os.Setenv("KM_RESOURCE_PREFIX", prefix) //nolint:errcheck
	}

	// Phase 84.3 gap closure 1: use YAMLDefaults for drift comparison for email_subdomain.
	yamlSubdomain := cfg.EmailSubdomain
	if cfg.YAMLDefaults != nil {
		if snap, ok := cfg.YAMLDefaults["email_subdomain"]; ok && snap != "" {
			yamlSubdomain = snap
		}
	}
	if envVal := os.Getenv("KM_EMAIL_SUBDOMAIN"); envVal != "" && yamlSubdomain != "" && envVal != yamlSubdomain {
		fmt.Fprintf(os.Stderr, "WARN: KM_EMAIL_SUBDOMAIN=%s (env) overrides km-config.yaml email_subdomain=%s\n", envVal, yamlSubdomain)
	}
	if os.Getenv("KM_EMAIL_SUBDOMAIN") == "" {
		os.Setenv("KM_EMAIL_SUBDOMAIN", cfg.EmailSubdomain) //nolint:errcheck
	}

	// Phase 91.1: KM_SLACK_MENTION_ONLY — install-level polite-bot default
	// consumed by infra/live/use1/lambda-slack-bridge/terragrunt.hcl
	// get_env("KM_SLACK_MENTION_ONLY", "false"). Only export when the operator
	// has explicitly set slack.mention_only in km-config.yaml — absent
	// (cfg.Slack.MentionOnly == nil) leaves any existing env var untouched and
	// lets the terragrunt fallback ("false") apply. env-wins semantics preserved.
	if cfg.Slack.MentionOnly != nil {
		yamlSlackMentionOnly := strconv.FormatBool(*cfg.Slack.MentionOnly)
		if envVal := os.Getenv("KM_SLACK_MENTION_ONLY"); envVal != "" && envVal != yamlSlackMentionOnly {
			fmt.Fprintf(os.Stderr, "WARN: KM_SLACK_MENTION_ONLY=%s (env) overrides km-config.yaml slack.mention_only=%s\n", envVal, yamlSlackMentionOnly)
		} else if envVal == "" {
			os.Setenv("KM_SLACK_MENTION_ONLY", yamlSlackMentionOnly) //nolint:errcheck
		}
	}

	// Phase 91.4: KM_SLACK_REACT_ALWAYS — install-level first-only-react default
	// consumed by infra/live/use1/lambda-slack-bridge/terragrunt.hcl
	// get_env("KM_SLACK_REACT_ALWAYS", "true"). Only export when the operator
	// has explicitly set slack.react_always in km-config.yaml — absent leaves
	// any existing env var untouched and lets the terragrunt fallback ("true")
	// apply. env-wins semantics preserved.
	if cfg.Slack.ReactAlways != nil {
		yamlSlackReactAlways := strconv.FormatBool(*cfg.Slack.ReactAlways)
		if envVal := os.Getenv("KM_SLACK_REACT_ALWAYS"); envVal != "" && envVal != yamlSlackReactAlways {
			fmt.Fprintf(os.Stderr, "WARN: KM_SLACK_REACT_ALWAYS=%s (env) overrides km-config.yaml slack.react_always=%s\n", envVal, yamlSlackReactAlways)
		} else if envVal == "" {
			os.Setenv("KM_SLACK_REACT_ALWAYS", yamlSlackReactAlways) //nolint:errcheck
		}
	}

	// 2026-10-17: KM_SLACK_REACT_QUIET_SECONDS — install-level reaction quiet
	// period consumed by infra/live/use1/lambda-slack-bridge/terragrunt.hcl
	// get_env("KM_SLACK_REACT_QUIET_SECONDS", "180"). Only export when the
	// operator set slack.react_quiet_seconds (0 included: it means "off");
	// absent leaves the env untouched and the terragrunt default applies.
	// env-wins semantics preserved.
	if cfg.Slack.ReactQuietSeconds != nil {
		yamlSlackReactQuiet := strconv.Itoa(*cfg.Slack.ReactQuietSeconds)
		if envVal := os.Getenv("KM_SLACK_REACT_QUIET_SECONDS"); envVal != "" && envVal != yamlSlackReactQuiet {
			fmt.Fprintf(os.Stderr, "WARN: KM_SLACK_REACT_QUIET_SECONDS=%s (env) overrides km-config.yaml slack.react_quiet_seconds=%s\n", envVal, yamlSlackReactQuiet)
		} else if envVal == "" {
			os.Setenv("KM_SLACK_REACT_QUIET_SECONDS", yamlSlackReactQuiet) //nolint:errcheck
		}
	}

	// 2026-10-24: slack.history_rate → KM_SLACK_HISTORY_PAGE_SIZE /
	// KM_SLACK_HISTORY_INTERVAL_SECONDS, consumed by the lambda-slack-bridge live
	// unit's get_env defaults ("200"/"2"). Only exported when the operator set the
	// block; env-wins semantics preserved with the usual drift WARN.
	if cfg.Slack.HistoryRate != nil {
		pageSize, interval := cfg.Slack.HistoryRate.Effective()
		for _, kv := range []struct {
			env string
			val string
			key string
		}{
			{"KM_SLACK_HISTORY_PAGE_SIZE", strconv.Itoa(pageSize), "slack.history_rate.page_size"},
			{"KM_SLACK_HISTORY_INTERVAL_SECONDS", strconv.Itoa(interval), "slack.history_rate.interval_seconds"},
		} {
			if envVal := os.Getenv(kv.env); envVal != "" && envVal != kv.val {
				fmt.Fprintf(os.Stderr, "WARN: %s=%s (env) overrides km-config.yaml %s=%s\n", kv.env, envVal, kv.key, kv.val)
			} else if envVal == "" {
				os.Setenv(kv.env, kv.val) //nolint:errcheck
			}
		}
	}

	// Phase 95: KM_SLACK_PEER_BRIDGES — comma-joined list of sibling bridge /events URLs.
	// Consumed by infra/live/use1/lambda-slack-bridge/terragrunt.hcl
	// get_env("KM_SLACK_PEER_BRIDGES", ""). Only export when the operator has explicitly
	// set slack.peer_bridges in km-config.yaml. Empty list => omit => terragrunt default ""
	// applies => federation off. env-wins semantics: when the env var is already set to a
	// DIFFERENT value, emit a drift WARN and do NOT overwrite it. strings.Join used instead
	// of strconv.FormatBool since the value is a []string, not a *bool.
	if len(cfg.Slack.PeerBridges) > 0 {
		yamlPeerBridges := strings.Join(cfg.Slack.PeerBridges, ",")
		if envVal := os.Getenv("KM_SLACK_PEER_BRIDGES"); envVal != "" && envVal != yamlPeerBridges {
			fmt.Fprintf(os.Stderr, "WARN: KM_SLACK_PEER_BRIDGES=%s (env) overrides km-config.yaml slack.peer_bridges=%s\n", envVal, yamlPeerBridges)
		} else if envVal == "" {
			os.Setenv("KM_SLACK_PEER_BRIDGES", yamlPeerBridges) //nolint:errcheck
		}
	}

	// Phase 96: KM_SLACK_DEFAULT_ROUTER — front-door orphan-channel router toggle.
	// Consumed by infra/live/use1/lambda-slack-bridge/terragrunt.hcl
	// get_env("KM_SLACK_DEFAULT_ROUTER", "false"). Only export when the operator has
	// explicitly set slack.default_router in km-config.yaml (nil => omit => terragrunt
	// default "false" applies => router dormant, Phase 95 byte-identical). env-wins:
	// when the env var is already set to a DIFFERENT value, emit a drift WARN and do
	// NOT overwrite it. Mirrors the MentionOnly / ReactAlways *bool pattern exactly.
	if cfg.Slack.DefaultRouter != nil {
		yamlSlackDefaultRouter := strconv.FormatBool(*cfg.Slack.DefaultRouter)
		if envVal := os.Getenv("KM_SLACK_DEFAULT_ROUTER"); envVal != "" && envVal != yamlSlackDefaultRouter {
			fmt.Fprintf(os.Stderr, "WARN: KM_SLACK_DEFAULT_ROUTER=%s (env) overrides km-config.yaml slack.default_router=%s\n", envVal, yamlSlackDefaultRouter)
		} else if envVal == "" {
			os.Setenv("KM_SLACK_DEFAULT_ROUTER", yamlSlackDefaultRouter) //nolint:errcheck
		}
	}

	// Phase 118: KM_SLACK_ALLOW — comma-joined install-level Slack trigger allowlist
	// (Uxxxx). Consumed by infra/live/use1/lambda-slack-bridge/terragrunt.hcl
	// get_env("KM_SLACK_ALLOW", ""). Only export when the operator has explicitly set
	// slack.allow in km-config.yaml. Empty list => omit => terragrunt default ""
	// applies => allowlist dormant (everyone may trigger, byte-identical to pre-118).
	// env-wins semantics: when the env var is already set to a DIFFERENT value, emit a
	// drift WARN and do NOT overwrite it. strings.Join used (value is a []string, not a
	// *bool). Mirrors the KM_SLACK_PEER_BRIDGES block (Phase 95) verbatim — only the
	// env-var name and config source differ. The bridge reads this into EventsHandler.Allow.
	if len(cfg.Slack.Allow) > 0 {
		yamlSlackAllow := strings.Join(cfg.Slack.Allow, ",")
		if envVal := os.Getenv("KM_SLACK_ALLOW"); envVal != "" && envVal != yamlSlackAllow {
			fmt.Fprintf(os.Stderr, "WARN: KM_SLACK_ALLOW=%s (env) overrides km-config.yaml slack.allow=%s\n", envVal, yamlSlackAllow)
		} else if envVal == "" {
			os.Setenv("KM_SLACK_ALLOW", yamlSlackAllow) //nolint:errcheck
		}
	}

	// 2026-10-16: Slack default route (@-mention from any channel or DM).
	// Best-effort: the effective allowlist (route profile's allowEmails, else
	// km-config.yaml) is exported, or a WARN and nothing. Commands that apply
	// the bridge additionally fail closed via prepareSlackDefaultRoute.
	exportSlackDefaultRouteEnv(cfg)

	// Phase 97: KM_GITHUB_REPOS — JSON-encoded repository-to-sandbox mapping.
	// Consumed by the GitHub bridge Lambda to resolve which sandbox to dispatch
	// a PR comment to. Gate: only export when at least one repo entry is configured
	// (len > 0) — absent github: block leaves KM_GITHUB_REPOS unset (dormant
	// byte-identity, no new env on existing Lambdas). env-wins: when the env var
	// is already set to a DIFFERENT value, emit a drift WARN and do NOT overwrite.
	// Value is JSON-marshalled so the Lambda can parse the structured map without
	// bespoke split/decode logic. Struct kept inline; no new config helper needed.
	if len(cfg.Github.Repos) > 0 {
		type githubExportPayload struct {
			Repos          []config.GithubRepoEntry `json:"repos"`
			DefaultProfile string                   `json:"default_profile,omitempty"`
		}
		payload := githubExportPayload{
			Repos:          cfg.Github.Repos,
			DefaultProfile: cfg.Github.DefaultProfile,
		}
		jsonBytes, err := json.Marshal(payload)
		if err == nil {
			yamlGithubRepos := string(jsonBytes)
			if envVal := os.Getenv("KM_GITHUB_REPOS"); envVal != "" && envVal != yamlGithubRepos {
				fmt.Fprintf(os.Stderr, "WARN: KM_GITHUB_REPOS=%s (env) overrides km-config.yaml github.repos=%s\n", envVal, yamlGithubRepos)
			} else if envVal == "" {
				os.Setenv("KM_GITHUB_REPOS", yamlGithubRepos) //nolint:errcheck
			}
		}
	}

	// Phase 100: KM_GITHUB_PEER_BRIDGES — comma-joined list of sibling github-bridge
	// Function URLs. Consumed by infra/live/use1/lambda-github-bridge/terragrunt.hcl
	// get_env("KM_GITHUB_PEER_BRIDGES", ""). Only export when the operator has
	// explicitly set github.peer_bridges in km-config.yaml. Empty list => omit =>
	// terragrunt default "" applies => federation off (byte-identical Lambda env to
	// Phase 97/98). env-wins semantics: when the env var is already set to a
	// DIFFERENT value, emit a drift WARN and do NOT overwrite it. strings.Join used
	// (value is a []string, not a *bool). Mirrors the KM_SLACK_PEER_BRIDGES block
	// (Phase 95) verbatim — only the env-var name and config source differ.
	if len(cfg.Github.PeerBridges) > 0 {
		yamlGithubPeerBridges := strings.Join(cfg.Github.PeerBridges, ",")
		if envVal := os.Getenv("KM_GITHUB_PEER_BRIDGES"); envVal != "" && envVal != yamlGithubPeerBridges {
			fmt.Fprintf(os.Stderr, "WARN: KM_GITHUB_PEER_BRIDGES=%s (env) overrides km-config.yaml github.peer_bridges=%s\n", envVal, yamlGithubPeerBridges)
		} else if envVal == "" {
			os.Setenv("KM_GITHUB_PEER_BRIDGES", yamlGithubPeerBridges) //nolint:errcheck
		}
	}

	// Phase 101: KM_GITHUB_DEFAULT_ROUTER — front-door orphan-repo router toggle.
	// Consumed by infra/live/use1/lambda-github-bridge/terragrunt.hcl
	// get_env("KM_GITHUB_DEFAULT_ROUTER", "false"). Only export when the operator has
	// explicitly set github.default_router in km-config.yaml (nil => omit => terragrunt
	// default "false" applies => router dormant, Phase 100 byte-identical). env-wins:
	// when the env var is already set to a DIFFERENT value, emit a drift WARN and do
	// NOT overwrite it. Mirrors the KM_SLACK_DEFAULT_ROUTER block (Phase 96) exactly —
	// only the env-var name and config source differ. *bool tri-state: nil skip, non-nil
	// use strconv.FormatBool. Plan 03 reads this env var in km-github-bridge main.go.
	if cfg.Github.DefaultRouter != nil {
		yamlGithubDefaultRouter := strconv.FormatBool(*cfg.Github.DefaultRouter)
		if envVal := os.Getenv("KM_GITHUB_DEFAULT_ROUTER"); envVal != "" && envVal != yamlGithubDefaultRouter {
			fmt.Fprintf(os.Stderr, "WARN: KM_GITHUB_DEFAULT_ROUTER=%s (env) overrides km-config.yaml github.default_router=%s\n", envVal, yamlGithubDefaultRouter)
		} else if envVal == "" {
			os.Setenv("KM_GITHUB_DEFAULT_ROUTER", yamlGithubDefaultRouter) //nolint:errcheck
		}
	}

	// Phase 115: KM_GITHUB_EVENTS — JSON-encoded github.events event->prompt rules.
	// Exported only when github.events: is configured (len > 0); absent block leaves
	// KM_GITHUB_EVENTS unset (event routing dormant, byte-identical to Phase 114).
	// env-wins: when the env var is already set to a DIFFERENT value, emit a drift
	// WARN and do NOT overwrite. Mirrors the KM_GITHUB_REPOS export block exactly.
	// Value is JSON-marshalled so the Lambda can parse the structured rules slice
	// without bespoke split/decode logic. Struct kept inline; no new config helper.
	// env-block change => needs a full `km init --github` or `km init --dry-run=false`,
	// NOT --sidecars.
	if len(cfg.Github.Events) > 0 {
		type githubEventsPayload struct {
			Events []config.GithubEventRule `json:"events"`
		}
		payload := githubEventsPayload{Events: cfg.Github.Events}
		jsonBytes, err := json.Marshal(payload)
		if err == nil {
			yamlGithubEvents := string(jsonBytes)
			if envVal := os.Getenv("KM_GITHUB_EVENTS"); envVal != "" && envVal != yamlGithubEvents {
				fmt.Fprintf(os.Stderr, "WARN: KM_GITHUB_EVENTS=%s (env) overrides km-config.yaml github.events=%s\n", envVal, yamlGithubEvents)
			} else if envVal == "" {
				os.Setenv("KM_GITHUB_EVENTS", yamlGithubEvents) //nolint:errcheck
			}
		}
	}

	// Phase 126 (REQ-126-TEARDOWN): KM_LAUNCH_ACCOUNTS — JSON-encoded
	// launch_accounts link map, keyed by link name. Consumed by
	// infra/live/use1/ttl-handler/terragrunt.hcl's get_env("KM_LAUNCH_ACCOUNTS")
	// and parsed by the ttl-handler Lambda's parseLaunchAccountsEnv into
	// map[string]launchAccountLink — the expiry Lambda's launcher-role-ARN list
	// (the sts:AssumeRole grant in infra/modules/ttl-handler/v1.0.0/main.tf) is
	// DERIVED from this same payload via Terraform's jsondecode(), not a second
	// env var. Exported only when at least one link is configured (len > 0);
	// absent block leaves KM_LAUNCH_ACCOUNTS unset (cross-account teardown
	// dormant, byte-identical to Phase 125). env-wins: mirrors the
	// KM_GITHUB_EVENTS export block exactly, including its drift WARN.
	//
	// config.LaunchAccountConfig has no `json` tags (only mapstructure/yaml —
	// json.Marshal would emit Go field names like "LauncherRoleARN" verbatim),
	// so this uses a small inline payload type with the snake_case tags the
	// Lambda-side launchAccountLink struct expects, rather than marshaling
	// LaunchAccountConfig directly or adding json tags to internal/app/config
	// (out of this plan's files_modified).
	//
	// env-block change => needs a full `km init --dry-run=false` (NOT --sidecars,
	// which does not update the Lambda environment block).
	if len(cfg.LaunchAccounts) > 0 {
		type launchAccountPayloadEntry struct {
			LauncherRoleARN string `json:"launcher_role_arn"`
			ExternalIDSSM   string `json:"external_id_ssm"`
			Region          string `json:"region"`
			// BoxRoleARN is consumed by the ses module, which emits the
			// artifacts-bucket read grant for each link declaratively so a
			// terragrunt apply converges on that grant instead of erasing the
			// one `km account register` wrote imperatively (REQ-126-REGISTER).
			// Additive: the ttl-handler and create-handler modules jsondecode
			// the same payload and simply ignore the extra key.
			BoxRoleARN string `json:"box_role_arn"`
		}
		payload := make(map[string]launchAccountPayloadEntry, len(cfg.LaunchAccounts))
		for name, link := range cfg.GetLaunchAccounts() {
			payload[name] = launchAccountPayloadEntry{
				LauncherRoleARN: link.LauncherRoleARN,
				ExternalIDSSM:   link.ExternalIDSSM,
				Region:          link.Region,
				BoxRoleARN:      link.BoxRoleARN,
			}
		}
		jsonBytes, err := json.Marshal(payload)
		if err == nil {
			yamlLaunchAccounts := string(jsonBytes)
			if envVal := os.Getenv("KM_LAUNCH_ACCOUNTS"); envVal != "" && envVal != yamlLaunchAccounts {
				fmt.Fprintf(os.Stderr, "WARN: KM_LAUNCH_ACCOUNTS=%s (env) overrides km-config.yaml launch_accounts=%s\n", envVal, yamlLaunchAccounts)
			} else if envVal == "" {
				os.Setenv("KM_LAUNCH_ACCOUNTS", yamlLaunchAccounts) //nolint:errcheck
			}
		}
	}

	// Phase 103: KM_H1_PROGRAMS — JSON-encoded HackerOne program-to-target routing.
	// Consumed by infra/live/use1/lambda-h1-bridge/terragrunt.hcl get_env("KM_H1_PROGRAMS")
	// and parsed by km-h1-bridge main.go into []bridge.ProgramEntry. Gate: only export
	// when at least one program is configured (len > 0) — absent h1: block leaves
	// KM_H1_PROGRAMS unset (dormant byte-identity; the bridge silent-drops every event).
	// The payload mirrors the GitHub githubExportPayload shape: a {programs, default_profile,
	// bot_handle} envelope (the bridge's programsConfig struct). env-wins: when the env var
	// is already set to a DIFFERENT value, emit a drift WARN and do NOT overwrite.
	// env-block change ⇒ needs a full `km init --dry-run=false`, NOT --sidecars.
	if len(cfg.H1.Programs) > 0 {
		// Inline @file event prompts before marshaling — the bridge Lambda has no
		// filesystem (mirrors command-prompt inlining into SSM). Best-effort here so
		// the void exporter never crashes a non-init caller; runInit additionally
		// hard-fails on a missing @file before deploy (parity with commands).
		exportPrograms := cfg.H1.Programs
		configDir := "."
		if cfg.ConfigFilePath != "" {
			configDir = filepath.Dir(cfg.ConfigFilePath)
		}
		if resolved, rerr := ResolveH1EventPrompts(cfg.H1.Programs, configDir); rerr != nil {
			fmt.Fprintf(os.Stderr, "WARN: h1 event @file prompt unresolved; exporting literal: %v\n", rerr)
		} else {
			exportPrograms = resolved
		}
		type h1ExportPayload struct {
			Programs       []config.H1ProgramEntry `json:"programs"`
			DefaultProfile string                  `json:"default_profile,omitempty"`
			BotHandle      string                  `json:"bot_handle,omitempty"`
		}
		payload := h1ExportPayload{
			Programs:       exportPrograms,
			DefaultProfile: cfg.H1.DefaultProfile,
			BotHandle:      cfg.H1.BotHandle,
		}
		jsonBytes, err := json.Marshal(payload)
		if err == nil {
			yamlH1Programs := string(jsonBytes)
			if envVal := os.Getenv("KM_H1_PROGRAMS"); envVal != "" && envVal != yamlH1Programs {
				fmt.Fprintf(os.Stderr, "WARN: KM_H1_PROGRAMS=%s (env) overrides km-config.yaml h1.programs=%s\n", envVal, yamlH1Programs)
			} else if envVal == "" {
				os.Setenv("KM_H1_PROGRAMS", yamlH1Programs) //nolint:errcheck
			}
		}
	}

	// Phase 103: KM_H1_DEFAULT_PROFILE / KM_H1_BOT_HANDLE — install-wide scalar
	// fallbacks ALSO read directly by the bridge terragrunt.hcl get_env() calls
	// (h1_default_profile / h1_bot_handle) so a bridge with KM_H1_PROGRAMS absent
	// still has the handle/profile context. The KM_H1_PROGRAMS envelope carries the
	// same two scalars (main.go prefers the envelope values when present), so these
	// are belt-and-suspenders for the terragrunt-default path. Export only when set
	// (empty ⇒ terragrunt defaults "h1-triage" / "" apply). Same env-wins WARN.
	if cfg.H1.DefaultProfile != "" {
		if envVal := os.Getenv("KM_H1_DEFAULT_PROFILE"); envVal != "" && envVal != cfg.H1.DefaultProfile {
			fmt.Fprintf(os.Stderr, "WARN: KM_H1_DEFAULT_PROFILE=%s (env) overrides km-config.yaml h1.default_profile=%s\n", envVal, cfg.H1.DefaultProfile)
		} else if envVal == "" {
			os.Setenv("KM_H1_DEFAULT_PROFILE", cfg.H1.DefaultProfile) //nolint:errcheck
		}
	}
	if cfg.H1.BotHandle != "" {
		if envVal := os.Getenv("KM_H1_BOT_HANDLE"); envVal != "" && envVal != cfg.H1.BotHandle {
			fmt.Fprintf(os.Stderr, "WARN: KM_H1_BOT_HANDLE=%s (env) overrides km-config.yaml h1.bot_handle=%s\n", envVal, cfg.H1.BotHandle)
		} else if envVal == "" {
			os.Setenv("KM_H1_BOT_HANDLE", cfg.H1.BotHandle) //nolint:errcheck
		}
	}

	// 2026-09-18: KM_H1_DEBUG_CAPTURE — raw-delivery capture toggle for the H1
	// bridge. Consumed by infra/live/use1/lambda-h1-bridge/terragrunt.hcl
	// get_env("KM_H1_DEBUG_CAPTURE", "false"). Only exported when true so an absent
	// or false key leaves the env var unset (terragrunt default "false" ⇒ the bridge's
	// Capture stays nil ⇒ byte-identical to before). env-wins drift WARN as elsewhere.
	if cfg.H1.DebugCapture {
		if envVal := os.Getenv("KM_H1_DEBUG_CAPTURE"); envVal != "" && envVal != "true" {
			fmt.Fprintf(os.Stderr, "WARN: KM_H1_DEBUG_CAPTURE=%s (env) overrides km-config.yaml h1.debug_capture=true\n", envVal)
		} else if envVal == "" {
			os.Setenv("KM_H1_DEBUG_CAPTURE", "true") //nolint:errcheck
		}
	}

	// Phase 127: KM_WEBHOOK_SOURCES — JSON-encoded webhook source routing.
	// Consumed by infra/live/use1/lambda-webhook-bridge/terragrunt.hcl
	// get_env("KM_WEBHOOK_SOURCES") and parsed by cmd/km-webhook-bridge.
	// Gate on len>0: an absent webhooks: block leaves the var unset (dormant).
	// rate_limit travels INSIDE this one JSON envelope — there is deliberately no
	// separate KM_WEBHOOK_RATE_LIMIT env var (parseSourcesEnv is the only reader
	// and only ever looks at this key).
	// env-block change => needs a full `km init --dry-run=false`, NOT --sidecars.
	if len(cfg.Webhooks.Sources) > 0 {
		// Inline @file rule prompts before marshaling — the bridge Lambda has no
		// filesystem (mirrors command-prompt and H1 event-prompt inlining).
		// Best-effort here so the void exporter never crashes a non-init caller;
		// runInit additionally hard-fails on a missing @file before deploy
		// (parity with commands / h1 events).
		exportSources := cfg.Webhooks.Sources
		webhookConfigDir := "."
		if cfg.ConfigFilePath != "" {
			webhookConfigDir = filepath.Dir(cfg.ConfigFilePath)
		}
		if resolved, rerr := ResolveWebhookPrompts(cfg.Webhooks.Sources, webhookConfigDir); rerr != nil {
			fmt.Fprintf(os.Stderr, "WARN: webhook rule @file prompt unresolved; exporting literal: %v\n", rerr)
		} else {
			exportSources = resolved
		}
		type webhookExportPayload struct {
			Sources   []config.WebhookSource   `json:"sources"`
			RateLimit *config.WebhookRateLimit `json:"rate_limit,omitempty"`
		}
		payload := webhookExportPayload{
			Sources:   exportSources,
			RateLimit: cfg.Webhooks.RateLimit,
		}
		if jsonBytes, err := json.Marshal(payload); err == nil {
			yamlWebhooks := string(jsonBytes)
			if envVal := os.Getenv("KM_WEBHOOK_SOURCES"); envVal != "" && envVal != yamlWebhooks {
				fmt.Fprintf(os.Stderr,
					"WARN: KM_WEBHOOK_SOURCES=%s (env) overrides km-config.yaml webhooks=%s\n",
					envVal, yamlWebhooks)
			} else if envVal == "" {
				os.Setenv("KM_WEBHOOK_SOURCES", yamlWebhooks) //nolint:errcheck
			}
		}
	}

	// KM_WIZ_OUTPOST_JSON — {"parameters":{...}} CloudFormation parameters for the
	// Wiz Outpost connector stack, consumed by
	// infra/live/use1/wiz-outpost-connector/terragrunt.hcl. Absent wiz.outpost
	// leaves it unset (dormant). env-wins with a drift WARN, like KM_WEBHOOK_SOURCES.
	if cfg.Wiz.Outpost != nil {
		if yamlWiz, err := wizoutpost.ExportJSON(*cfg.Wiz.Outpost); err == nil {
			if envVal := os.Getenv("KM_WIZ_OUTPOST_JSON"); envVal != "" && envVal != yamlWiz {
				fmt.Fprintf(os.Stderr,
					"WARN: KM_WIZ_OUTPOST_JSON=%s (env) overrides km-config.yaml wiz.outpost=%s\n",
					envVal, yamlWiz)
			} else if envVal == "" {
				os.Setenv("KM_WIZ_OUTPOST_JSON", yamlWiz) //nolint:errcheck
			}
		}
	}

	// Phase 125: KM_NAT_GATEWAY_ENABLED — install-level toggle for whether the
	// per-AZ NAT gateway infrastructure exists. Consumed by
	// infra/live/use1/network/terragrunt.hcl
	// tobool(get_env("KM_NAT_GATEWAY_ENABLED", "false")). Only export when the
	// operator has explicitly set network.nat_gateway in km-config.yaml (nil =>
	// omit => terragrunt default "false" applies => NAT dormant, Phase 124
	// byte-identical). env-wins: when the env var is already set to a DIFFERENT
	// value, emit a drift WARN and do NOT overwrite it. Mirrors the
	// KM_SLACK_DEFAULT_ROUTER / KM_GITHUB_DEFAULT_ROUTER *bool tri-state pattern
	// exactly.
	if cfg.Network.NATGateway != nil {
		yamlNATGatewayEnabled := strconv.FormatBool(*cfg.Network.NATGateway)
		if envVal := os.Getenv("KM_NAT_GATEWAY_ENABLED"); envVal != "" && envVal != yamlNATGatewayEnabled {
			fmt.Fprintf(os.Stderr, "WARN: KM_NAT_GATEWAY_ENABLED=%s (env) overrides km-config.yaml network.nat_gateway=%s\n", envVal, yamlNATGatewayEnabled)
		} else if envVal == "" {
			os.Setenv("KM_NAT_GATEWAY_ENABLED", yamlNATGatewayEnabled) //nolint:errcheck
		}
	}

	// KM_PRIVATE_SUBNET_COUNT — caps how many private subnets (and therefore NAT
	// gateways) the network module builds. Consumed by
	// infra/live/<region>/network/terragrunt.hcl slice(..., 0,
	// tonumber(get_env("KM_PRIVATE_SUBNET_COUNT", <full list length>))). Absent key
	// => omit => full list => byte-identical to the pre-knob behaviour. Same
	// env-wins drift WARN as the *bool toggles above.
	//
	// An out-of-range value is reported and NOT exported: slice() with a bound past
	// the end of the list fails inside terraform with a message that names neither
	// the yaml key nor the file, so catching it here is the difference between a
	// one-line fix and a confusing plan failure.
	if cfg.Network.PrivateSubnetCount != nil {
		if err := config.ValidatePrivateSubnetCount(*cfg.Network.PrivateSubnetCount); err != nil {
			fmt.Fprintf(os.Stderr, "WARN: %v — ignoring the key; using all %d private subnets\n",
				err, config.DefaultPrivateSubnetCount)
		} else {
			yamlPrivateSubnetCount := strconv.Itoa(*cfg.Network.PrivateSubnetCount)
			if envVal := os.Getenv("KM_PRIVATE_SUBNET_COUNT"); envVal != "" && envVal != yamlPrivateSubnetCount {
				fmt.Fprintf(os.Stderr, "WARN: KM_PRIVATE_SUBNET_COUNT=%s (env) overrides km-config.yaml network.private_subnet_count=%s\n", envVal, yamlPrivateSubnetCount)
			} else if envVal == "" {
				os.Setenv("KM_PRIVATE_SUBNET_COUNT", yamlPrivateSubnetCount) //nolint:errcheck
			}
		}
	}
}

// EnsureSlackBotUserIDFromSSM auto-populates KM_SLACK_BOT_USER_ID from SSM at
// {prefix}slack/bot-user-id when the env var is not already set. Phase 91.1:
// removes the operator burden of `export KM_SLACK_BOT_USER_ID=$(aws ssm ...)`
// before every `km init`. The SSM parameter is written by `km slack init` /
// `km slack rotate-token` (Phase 91 Plan 04). env-wins semantics: when the
// operator has explicitly exported a value, this helper leaves it alone.
//
// Non-fatal on any error (missing param, network, IAM): logs a single WARN
// line to stderr and returns nil so the terragrunt.hcl fallback ("") applies.
// Callers should pass an awsCfg already validated by ValidateCredentials so we
// know the SSM Get can run.
func EnsureSlackBotUserIDFromSSM(ctx context.Context, cfg *config.Config, awsCfg aws.Config) {
	if os.Getenv("KM_SLACK_BOT_USER_ID") != "" {
		return // env wins
	}
	if cfg == nil {
		return
	}
	ssmClient := ssm.NewFromConfig(awsCfg)
	param := cfg.GetSsmPrefix() + "slack/bot-user-id"
	out, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(param)})
	if err != nil {
		// Common during first-install (param doesn't exist yet) — quiet WARN.
		fmt.Fprintf(os.Stderr, "  [info] KM_SLACK_BOT_USER_ID not auto-set (SSM %s unavailable: %v)\n", param, err)
		return
	}
	if out.Parameter == nil || out.Parameter.Value == nil || *out.Parameter.Value == "" {
		return
	}
	os.Setenv("KM_SLACK_BOT_USER_ID", *out.Parameter.Value) //nolint:errcheck
}

// commandPromptSearchPath returns the ordered list of absolute candidate paths a
// command @file is looked up in, given the km-config.yaml directory. profiles/ is
// the default home for command prompt templates, so a bare reference like
// "@review.txt" is found at profiles/review.txt without the operator spelling out
// the prefix. An explicit relative path ("@profiles/review.txt", "@sub/x.txt") is
// tried against configDir first, so existing configs keep working unchanged.
// configDir == "" falls back to ".".
func commandPromptSearchPath(configDir, relPath string) []string {
	if configDir == "" {
		configDir = "."
	}
	return []string{
		filepath.Join(configDir, relPath),             // explicit: @profiles/x.txt, @sub/x.txt
		filepath.Join(configDir, "profiles", relPath), // default home: bare @x.txt → profiles/x.txt
	}
}

// resolveCommandPromptFile returns the first existing (non-directory) file from
// the command-prompt search path, or ("", candidates, error) when none exist.
// The candidate list is returned on miss so callers can report exactly what was
// searched. Operator-workstation only — used by km init (to inline into SSM) and
// km doctor (to validate); the bridge Lambda never reads files.
func resolveCommandPromptFile(configDir, relPath string) (string, []string, error) {
	candidates := commandPromptSearchPath(configDir, relPath)
	for _, c := range candidates {
		if fi, statErr := os.Stat(c); statErr == nil && !fi.IsDir() {
			return c, candidates, nil
		}
	}
	return "", candidates, fmt.Errorf("not found in any of: %s", strings.Join(candidates, ", "))
}

// ResolveH1EventPrompts returns a copy of the H1 program list with each program's
// Events[*].Prompt resolved through the same @file convention used for command
// prompts (PublishH1CommandsToSSM / ResolveCommandPrompts):
//
//   - "@@literal"   → "@literal"  (strip one @, no file read)
//   - "@relative/p" → contents of the first hit on the command-prompt search path
//     (configDir, then configDir/profiles) — a bare "@p.txt" resolves to
//     profiles/p.txt; "@profiles/p.txt" still works.
//   - (other text)  → unchanged
//   - @file missing → hard error (callers surface to km init exit)
//
// Event prompts MUST be inlined here because they travel in the KM_H1_PROGRAMS env
// var to a filesystem-less Lambda — exactly like command prompts are inlined into
// SSM. Only the Events maps are copied; all other H1ProgramEntry fields are shared
// with the input (the input slice's entries are not mutated). configDir must be
// filepath.Dir(cfg.ConfigFilePath), not the shell CWD.
func ResolveH1EventPrompts(programs []config.H1ProgramEntry, configDir string) ([]config.H1ProgramEntry, error) {
	out := make([]config.H1ProgramEntry, len(programs))
	copy(out, programs)
	for i := range out {
		if len(out[i].Events) == 0 {
			continue
		}
		ev := make(map[string]config.H1EventEntry, len(out[i].Events))
		for name, entry := range out[i].Events {
			switch {
			case strings.HasPrefix(entry.Prompt, "@@"):
				entry.Prompt = entry.Prompt[1:]
			case strings.HasPrefix(entry.Prompt, "@"):
				relPath := entry.Prompt[1:]
				absPath, _, ferr := resolveCommandPromptFile(configDir, relPath)
				if ferr != nil {
					return nil, fmt.Errorf("h1 program %q event %q prompt @%s: %w", out[i].Handle, name, relPath, ferr)
				}
				data, rerr := os.ReadFile(absPath)
				if rerr != nil {
					return nil, fmt.Errorf("h1 program %q event %q prompt @%s: %w", out[i].Handle, name, relPath, rerr)
				}
				entry.Prompt = string(data)
			}
			ev[name] = entry
		}
		out[i].Events = ev
	}
	return out, nil
}

// ResolveWebhookPrompts returns a copy of the webhook source list with each
// rule's Prompt field resolved through the same @file convention used for
// command and H1 event prompts (ResolveCommandPrompts / ResolveH1EventPrompts):
//
//   - "@@literal"   → "@literal"  (strip one @, no file read)
//   - "@relative/p" → contents of the first hit on the command-prompt search
//     path (configDir, then configDir/profiles) — a bare "@p.txt" resolves to
//     profiles/p.txt; "@profiles/p.txt" still works.
//   - (other text)  → unchanged
//   - @file missing → hard error (callers surface to km init exit)
//
// Rule prompts MUST be inlined here because they travel in the KM_WEBHOOK_SOURCES
// env var to a filesystem-less Lambda — exactly like command and H1 event prompts
// are inlined. Only the Rules slices are copied; all other WebhookSource fields
// are shared with the input (the input slice's entries are not mutated). configDir
// must be filepath.Dir(cfg.ConfigFilePath), not the shell CWD.
func ResolveWebhookPrompts(sources []config.WebhookSource, configDir string) ([]config.WebhookSource, error) {
	out := make([]config.WebhookSource, len(sources))
	copy(out, sources)
	for i := range out {
		if len(out[i].Rules) == 0 {
			continue
		}
		rules := make([]config.WebhookRule, len(out[i].Rules))
		copy(rules, out[i].Rules)
		for j := range rules {
			switch {
			case strings.HasPrefix(rules[j].Prompt, "@@"):
				rules[j].Prompt = rules[j].Prompt[1:]
			case strings.HasPrefix(rules[j].Prompt, "@"):
				relPath := rules[j].Prompt[1:]
				absPath, _, ferr := resolveCommandPromptFile(configDir, relPath)
				if ferr != nil {
					return nil, fmt.Errorf("webhook source %q rule[%d] prompt @%s: %w", out[i].Name, j, relPath, ferr)
				}
				data, rerr := os.ReadFile(absPath)
				if rerr != nil {
					return nil, fmt.Errorf("webhook source %q rule[%d] prompt @%s: %w", out[i].Name, j, relPath, rerr)
				}
				rules[j].Prompt = string(data)
			}
		}
		out[i].Rules = rules
	}
	return out, nil
}

// ResolveCommandPrompts returns a copy of the commands map with each entry's
// Prompt field resolved through the @file convention (Phase 99 Plan 03):
//
//   - "@@literal"     → "@literal"  (strip one @, no file read)
//   - "@relative/p"   → contents of the first hit on the command-prompt search
//     path: filepath.Join(configDir, "relative/p"), then
//     filepath.Join(configDir, "profiles", "relative/p"). A bare "@p.txt" thus
//     resolves to profiles/p.txt by default; "@profiles/p.txt" still works.
//   - (other text)    → unchanged
//   - @file missing   → hard error (callers surface to km init exit)
//
// configDir must be filepath.Dir(cfg.ConfigFilePath) — the directory that holds
// km-config.yaml, NOT os.Getwd(). This prevents @file resolution from silently
// depending on the operator's shell CWD (Research Pitfall 6).
//
// The returned map is a shallow copy: only the Prompt field is mutated; all other
// GithubCommandEntry fields are forwarded unchanged. The input map is never modified.
//
// Exported so cmd_test can call it directly (testability seam).
func ResolveCommandPrompts(commands map[string]config.GithubCommandEntry, configDir string) (map[string]config.GithubCommandEntry, error) {
	out := make(map[string]config.GithubCommandEntry, len(commands))
	for verb, entry := range commands {
		resolved := entry // shallow copy
		switch {
		case strings.HasPrefix(entry.Prompt, "@@"):
			// @@ escape: strip one @, yield literal @-prefixed text. No file I/O.
			resolved.Prompt = entry.Prompt[1:]
		case strings.HasPrefix(entry.Prompt, "@"):
			// @file: read from the command-prompt search path (configDir, then
			// configDir/profiles). Operator-workstation only — the contents are
			// inlined into the SSM command doc; the bridge Lambda never reads files.
			relPath := entry.Prompt[1:]
			absPath, _, ferr := resolveCommandPromptFile(configDir, relPath)
			if ferr != nil {
				return nil, fmt.Errorf("github.commands[%s].prompt @%s: %w", verb, relPath, ferr)
			}
			data, err := os.ReadFile(absPath)
			if err != nil {
				return nil, fmt.Errorf("github.commands[%s].prompt @%s: %w", verb, relPath, err)
			}
			resolved.Prompt = string(data)
		default:
			// Inline text: unchanged.
		}
		out[verb] = resolved
	}
	return out, nil
}

// PublishGitHubCommandsToSSM resolves @file prompts in cfg.Github.Commands and writes
// the assembled command map to SSM {prefix}/config/github/commands as a plain String
// (NOT SecureString — commands are config, not secrets).
//
// Gate: when len(cfg.Github.Commands) == 0 the function returns nil without calling
// SSM at all — absent commands ⇒ dormant (byte-identical to pre-Phase-99 behaviour).
//
// Drift WARN: when the param already exists in SSM with a different value, a WARN
// is written to stderr before the new value is written. This mirrors the
// KM_GITHUB_REPOS env-wins WARN pattern (init.go ExportTerragruntEnvVars ~line 1086).
// Unlike env vars, SSM has no operator "export" path, so the yaml-derived value
// always wins — the WARN is informational only.
//
// Called from runInit after ExportTerragruntEnvVars and EnsureSlackBotUserIDFromSSM.
// Exported for testability (cmd_test injects a fake SSMReadWriteAPI).
func PublishGitHubCommandsToSSM(ctx context.Context, ssmClient SSMReadWriteAPI, cfg *config.Config, stderr io.Writer) error {
	if len(cfg.Github.Commands) == 0 {
		// Dormant: no commands configured → write nothing. Bridge reads an empty-map
		// default when the param is absent; no stale data scenario to guard.
		return nil
	}

	// Derive the config-file directory for @file resolution. When ConfigFilePath is
	// empty (Lambda cold start, or km-config.yaml not found), configDir defaults to
	// "." which matches the CWD — acceptable because @file prompts require the
	// operator to have a km-config.yaml; the Lambda never calls this function.
	configDir := "."
	if cfg.ConfigFilePath != "" {
		configDir = filepath.Dir(cfg.ConfigFilePath)
	}

	// Resolve @file prompts relative to the km-config.yaml directory.
	resolved, err := ResolveCommandPrompts(cfg.Github.Commands, configDir)
	if err != nil {
		return fmt.Errorf("km init: github commands @file resolution: %w", err)
	}

	// Marshal the resolved command map AND install-wide default_command into the
	// CommandSet envelope. Both travel together in the single SSM param so the
	// bridge Lambda has one source of truth (design D8). The envelope shape is:
	//   {"commands": {"name": {<CommandEntry>}, ...}, "default_command": "review"}
	// The bridge's SSMCommandsFetcher unmarshals this CommandSet and returns both
	// the command map and the default_command string to the cold-start wiring.
	type commandSetEnvelope struct {
		Commands       interface{} `json:"commands"`
		DefaultCommand string      `json:"default_command,omitempty"`
	}
	envelope := commandSetEnvelope{
		Commands:       resolved,
		DefaultCommand: cfg.Github.DefaultCommand,
	}
	commandsJSON, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("km init: marshal github commands: %w", err)
	}
	assembledVal := string(commandsJSON)

	// SSM rejects any parameter value containing "{{...}}" (it reserves that for
	// its own {{ssm:...}} parameter-reference syntax), and command templates use
	// the {{args}} placeholder. We own both ends (this writer and the bridge's
	// SSMCommandsFetcher / km github status reader), so we base64-encode the JSON
	// before storing it and decode on read. Stays a plain String (no KMS); sidesteps
	// {{}} and any other SSM-reserved sequence. See decodeGitHubCommandsParam.
	encodedVal := base64.StdEncoding.EncodeToString(commandsJSON)

	paramName := cfg.GetSsmPrefix() + "config/github/commands"

	// Drift check: read the current SSM value, decode it, and WARN when the decoded
	// JSON differs from the newly assembled JSON. Then write unconditionally (yaml
	// wins). Compare on decoded JSON so the WARN is human-readable and a value
	// written by an older raw-JSON build still compares correctly.
	existing, getErr := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(paramName),
		WithDecryption: aws.Bool(false), // plain String; decryption not needed
	})
	if getErr == nil && existing.Parameter != nil {
		existingDecoded := decodeGitHubCommandsParam(aws.ToString(existing.Parameter.Value))
		if existingDecoded != assembledVal {
			fmt.Fprintf(stderr, "WARN: SSM %s differs from km-config.yaml github.commands (prior=%s, new=%s)\n",
				paramName, existingDecoded, assembledVal)
		}
	}
	// ParameterNotFound is expected on first init — not an error.

	// Write the base64-encoded commands JSON to SSM as a plain String (NOT SecureString).
	if err := putSSMParam(ctx, ssmClient, paramName, encodedVal,
		ssmtypes.ParameterTypeString, "", true); err != nil {
		return fmt.Errorf("km init: write SSM %s: %w", paramName, err)
	}
	return nil
}

// decodeGitHubCommandsParam returns the JSON form of an SSM github-commands value.
// New km init builds store base64-encoded JSON (to dodge SSM's {{}} restriction);
// older builds may have stored raw JSON. Try base64 first; on failure treat the
// value as raw JSON. Mirrors the bridge's SSMCommandsFetcher decode path.
func decodeGitHubCommandsParam(val string) string {
	if decoded, err := base64.StdEncoding.DecodeString(val); err == nil {
		return string(decoded)
	}
	return val
}

// PublishH1CommandsToSSM assembles the install-wide HackerOne CommandSet from every
// configured program's commands and writes it (base64-encoded) to SSM
// {prefix}/config/h1/commands. The km-h1-bridge reads this at cold start via
// SSMCommandsFetcher (Plan 07) — a single install-wide command map + default_command,
// exactly like the GitHub bridge.
//
// HackerOne commands are declared PER-PROGRAM (h1.programs[].commands), but the
// bridge consumes ONE install-wide map (WebhookHandler.Commands). This function
// therefore MERGES every program's commands into one map. A command name defined
// by two programs is a config ambiguity; last-program-wins (deterministic by the
// programs[] order) and a WARN is emitted. The install-wide default_command is the
// first non-empty program DefaultCommand encountered (programs[] order).
//
// @file prompts are resolved relative to the km-config.yaml directory and inlined
// before writing (the bridge Lambda has no filesystem). The envelope shape matches
// the GitHub CommandSet: {"commands": {...}, "default_command": "triage"}, base64-
// encoded to dodge SSM's {{}} reserved-sequence restriction (the bridge decodes it).
//
// Gate: when no program declares any command the function returns nil without
// calling SSM (dormant — byte-identical to a pre-H1 install). Exported for testability.
func PublishH1CommandsToSSM(ctx context.Context, ssmClient SSMReadWriteAPI, cfg *config.Config, stderr io.Writer) error {
	// Merge every program's commands into one install-wide map; capture the first
	// non-empty per-program default_command.
	merged := map[string]config.H1CommandEntry{}
	defaultCommand := ""
	for _, prog := range cfg.H1.Programs {
		for name, entry := range prog.Commands {
			if _, dup := merged[name]; dup {
				fmt.Fprintf(stderr, "WARN: h1 command %q defined by multiple programs; last-program-wins (program %q)\n", name, prog.Handle)
			}
			merged[name] = entry
		}
		if defaultCommand == "" && prog.DefaultCommand != "" {
			defaultCommand = prog.DefaultCommand
		}
	}
	if len(merged) == 0 {
		// Dormant: no commands configured → write nothing. The bridge reads an
		// empty-map default when the param is absent (free-form dispatch only).
		return nil
	}

	// Resolve @file prompts relative to the km-config.yaml directory.
	configDir := "."
	if cfg.ConfigFilePath != "" {
		configDir = filepath.Dir(cfg.ConfigFilePath)
	}
	resolved := make(map[string]config.H1CommandEntry, len(merged))
	for name, entry := range merged {
		switch {
		case strings.HasPrefix(entry.Prompt, "@@"):
			// @@ escape: strip one @, yield literal @-prefixed text. No file I/O.
			entry.Prompt = entry.Prompt[1:]
		case strings.HasPrefix(entry.Prompt, "@"):
			// @file: read from the command-prompt search path (configDir, then
			// configDir/profiles). Inlined into the SSM doc; the bridge never reads files.
			relPath := entry.Prompt[1:]
			absPath, _, ferr := resolveCommandPromptFile(configDir, relPath)
			if ferr != nil {
				return fmt.Errorf("km init: h1 command %q prompt @%s: %w", name, relPath, ferr)
			}
			data, rerr := os.ReadFile(absPath)
			if rerr != nil {
				return fmt.Errorf("km init: h1 command %q prompt @%s: %w", name, relPath, rerr)
			}
			entry.Prompt = string(data)
		}
		resolved[name] = entry
	}

	// The bridge unmarshals a CommandSet envelope; match the GitHub shape exactly.
	type commandSetEnvelope struct {
		Commands       interface{} `json:"commands"`
		DefaultCommand string      `json:"default_command,omitempty"`
	}
	envelope := commandSetEnvelope{Commands: resolved, DefaultCommand: defaultCommand}
	commandsJSON, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("km init: marshal h1 commands: %w", err)
	}
	assembledVal := string(commandsJSON)
	encodedVal := base64.StdEncoding.EncodeToString(commandsJSON)

	paramName := cfg.GetSsmPrefix() + "config/h1/commands"

	// Drift WARN: compare on decoded JSON so the message is human-readable; yaml wins.
	existing, getErr := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(paramName),
		WithDecryption: aws.Bool(false),
	})
	if getErr == nil && existing.Parameter != nil {
		existingDecoded := decodeGitHubCommandsParam(aws.ToString(existing.Parameter.Value))
		if existingDecoded != assembledVal {
			fmt.Fprintf(stderr, "WARN: SSM %s differs from km-config.yaml h1 commands (prior=%s, new=%s)\n",
				paramName, existingDecoded, assembledVal)
		}
	}

	if err := putSSMParam(ctx, ssmClient, paramName, encodedVal,
		ssmtypes.ParameterTypeString, "", true); err != nil {
		return fmt.Errorf("km init: write SSM %s: %w", paramName, err)
	}
	return nil
}

// ensureArtifactsBucketExists checks that the configured artifacts bucket exists
// in S3. If it does not exist (404), it returns a hard-fail error naming both
// recovery commands so the operator knows their next step. This runs before any
// terragrunt invocation in the apply path so the operator gets an actionable
// message immediately rather than a confusing mid-flight failure.
//
// The io.Writer parameter is reserved for future structured output; the error
// message carries all operator-visible text. The s3client variadic parameter
// is the test seam — production callers pass no client and the real S3 client
// is constructed from the ambient AWS config.
func ensureArtifactsBucketExists(ctx context.Context, cfg *config.Config, _ io.Writer, s3client S3HeadBucketAPI) error {
	var c S3HeadBucketAPI
	if s3client != nil {
		c = s3client
	} else {
		awsCfg, err := awspkg.LoadAWSConfigInRegion(ctx, "klanker-terraform", cfg.PrimaryRegion)
		if err != nil {
			return fmt.Errorf("load AWS config: %w", err)
		}
		c = s3.NewFromConfig(awsCfg)
	}
	_, err := c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(cfg.ArtifactsBucket)})
	if err == nil {
		return nil
	}
	// Check for 404 / NotFound using smithy error pattern (matches test mock).
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		if code == "NotFound" || code == "NoSuchBucket" {
			return fmt.Errorf(`✗ artifacts bucket %s does not exist.

Run: km bootstrap --all --dry-run=false
(or `+"`km bootstrap --dry-run=false`"+` for just the SCP/artifacts subflow —
 `+"`km bootstrap --shared-ses`"+` alone does NOT create the artifacts bucket.)`, cfg.ArtifactsBucket)
		}
	}
	// Other errors (auth, network) propagate without masquerading as missing-bucket.
	return fmt.Errorf("HeadBucket %s: %w", cfg.ArtifactsBucket, err)
}

// upstreamOutputsExist checks whether each named upstream module has produced
// an outputs.json file. moduleDir is the directory of the module being probed
// (e.g. infra/live/use1/efs); upstream modules are resolved as siblings
// (infra/live/use1/<upstream>/outputs.json). Returns the names of any upstream
// modules whose outputs.json is missing.
//
// Phase 84.3 closure (d): used by RunInitPlanWithRunner to skip modules whose
// upstream dependencies have not yet been applied. Only efs has a non-empty
// upstreamOutputs list in Phase 84.3; all other modules carry a zero-value
// slice and are never probed.
func upstreamOutputsExist(moduleDir string, upstreamNames []string) (missing []string) {
	for _, up := range upstreamNames {
		outputsPath := filepath.Join(moduleDir, "..", up, "outputs.json")
		if _, err := os.Stat(outputsPath); errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, up)
		}
	}
	return missing
}

// RunInitWithRunner implements the full init flow using an InitRunner interface.
// This function is the testable core — runInit wraps it with real runner construction.
// Exported for use by tests in cmd_test package.
func RunInitWithRunner(runner InitRunner, repoRoot, region string) error {
	ctx := context.Background()
	regionLabel := compiler.RegionLabel(region)

	// Create region directory structure: infra/live/<regionLabel>/sandboxes/
	regionDir := filepath.Join(repoRoot, "infra", "live", regionLabel)
	sandboxesDir := filepath.Join(regionDir, "sandboxes")

	if err := os.MkdirAll(sandboxesDir, 0o755); err != nil {
		return fmt.Errorf("creating sandboxes directory: %w", err)
	}

	// Write region.hcl for this region
	regionHCL := fmt.Sprintf(`locals {
  region_label = "%s"
  region_full  = "%s"
}
`, regionLabel, region)
	if err := os.WriteFile(filepath.Join(regionDir, "region.hcl"), []byte(regionHCL), 0o644); err != nil {
		return fmt.Errorf("writing region.hcl: %w", err)
	}

	modules := regionalModules(regionDir)

	// Module header already printed by runInit

	for _, mod := range modules {
		// Check if directory exists
		if _, err := os.Stat(mod.dir); os.IsNotExist(err) {
			fmt.Printf("  [skip] %s — directory not found (run 'km init' after creating module)\n", mod.name)
			continue
		}
		if mod.skipForRegion(region) {
			fmt.Printf("  [skip] %s — primary-region-only module (region %s is not the primary)\n", mod.name, region)
			continue
		}

		// Check required env vars
		skipped := false
		for _, envVar := range mod.envReqs {
			if os.Getenv(envVar) == "" {
				fmt.Printf("  [skip] %s — %s not set\n", mod.name, envVar)
				skipped = true
				break
			}
		}
		if skipped {
			continue
		}

		// Phase 125: NAT gateway cost notice, scoped to the network module only.
		// Fires BEFORE the apply (not after) — this is the entire reason the
		// toggle exists, so the operator must see the bill before spending it,
		// not after.
		if mod.name == "network" && os.Getenv("KM_NAT_GATEWAY_ENABLED") == "true" {
			fmt.Println()
			fmt.Println("  NAT gateway cost notice:")
			fmt.Println("    Enabling network.nat_gateway provisions one NAT gateway + one Elastic IP")
			fmt.Println("    per AZ (4 AZs by default) — roughly $132/month baseline (~$0.045/hr each)")
			fmt.Println("    PLUS ~$0.045/GB of data processed through each NAT gateway.")
			fmt.Println("    Example: a GPU profile pulling 300GB of model weights costs ~$13.50 in")
			fmt.Println("    NAT data-processing charges alone, per box.")
			fmt.Println("    This toggle is reversible — disable network.nat_gateway and re-run")
			fmt.Println("    'km init' once no private sandboxes are running. 'km doctor' flags NAT")
			fmt.Println("    sitting idle (enabled with zero private sandboxes).")
			fmt.Println()
		}

		// Phase 125: refuse-to-disable-NAT pre-apply gate, scoped to the network
		// module only (T-125-17). Runs after the cost notice above — a disable
		// never prints a cost, so the two never collide — and can abort the
		// apply outright before terraform ever runs.
		if mod.name == "network" && InitNATDisableGuardHook != nil {
			if guardErr := InitNATDisableGuardHook(ctx); guardErr != nil {
				return guardErr
			}
		}

		// Phase 84: preflight check for the regional ses module.
		// The ses v2.0.0 module references "sandbox-email-shared" as a string constant —
		// no Terraform data source for SES rule sets exists. If the shared rule set
		// doesn't exist, the Terraform apply will fail mid-flight with RuleSetDoesNotExist.
		// Fail fast with a clear actionable message instead.
		if mod.name == "ses" && InitSESPreflight != nil {
			if preflightErr := InitSESPreflight(ctx); preflightErr != nil {
				return preflightErr
			}
		}

		// Phase 84: reconfigure the ses module before apply. The module source
		// changed from v1.0.0 to v2.0.0, which gives terragrunt a fresh cache
		// directory whose .terraform/ has never been initialized. Auto-init
		// doesn't fire when the backend config is new to this working tree.
		// Reconfigure is a no-op when the backend is already initialized.
		//
		// Phase 84.1-02: bound Reconfigure by reconfigureTimeout (default 2min).
		// Reconfigure is normally seconds; a 2-min bound surfaces a backend hang
		// quickly without artificially cutting off a slow first-init.
		if mod.name == "ses" {
			rcfgCtx, rcfgCancel := context.WithTimeout(ctx, reconfigureTimeout)
			err := runner.Reconfigure(rcfgCtx, mod.dir)
			rcfgCancel()
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					return fmt.Errorf("reconfiguring ses backend wedged after %s — see OPERATOR-GUIDE.md § Phase 84.1 state-digest recovery: %w", reconfigureTimeout, err)
				}
				return fmt.Errorf("reconfiguring ses backend: %w", err)
			}
		}

		// Phase 84.1-02 (GAP-5): per-module Apply timeout. Without this bound a
		// wedged terragrunt blocks km init forever (see 84-10-UAT.md lines 53-72:
		// the original incident hung 10+ minutes before manual Ctrl-C). The
		// default per-module bound comes from ModuleTimeoutFunc (test-overridable);
		// production maps long-DNS/IAM-propagation modules to 10min, lambda+ses
		// modules to 5min, and everything else to 3min.
		fmt.Printf("  Applying %s...", mod.name)
		timeout := ModuleTimeoutFunc(mod.name)
		applyCtx, applyCancel := context.WithTimeout(ctx, timeout)
		err := runner.Apply(applyCtx, mod.dir)
		applyCancel()
		if err != nil {
			fmt.Println() // newline after the "Applying X..." prefix on failure
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("module %s wedged after %s — kill orphan terragrunt PID (see heartbeat above) and consult OPERATOR-GUIDE.md § Phase 84.1 state-digest recovery for S3 state / DDB lock-table repair: %w", mod.name, timeout, err)
			}
			return fmt.Errorf("applying %s: %w", mod.name, err)
		}
		fmt.Println(" done")

		// After dynamodb-identities module: publish the operator identity NOW, not at
		// end of init. The {prefix}-identities table exists the instant this module
		// applies; publishing here decouples it from every LATER module's success. A
		// wedge on a later module (e.g. a dynamodb-slack-threads GSI backfill exceeding
		// its timeout) used to abort init before the end-of-init publish (Step 5) and
		// strand the operator public-key row → km slack test unknown_sender (incident
		// 2026-06-14). Warn-and-continue: a publish hiccup never aborts init, and runInit
		// re-runs the same idempotent publish as an end-of-init backstop.
		if mod.name == "dynamodb-identities" && PublishOperatorIdentityHook != nil {
			if idErr := PublishOperatorIdentityHook(ctx); idErr != nil {
				fmt.Printf("  ⚠ Operator identity publish failed (will retry at end of init): %v\n", idErr)
			} else {
				fmt.Println("  ✓ Operator identity published")
			}
		}

		// After network module: capture and save outputs.json
		if mod.name == "network" {
			outputMap, err := runner.Output(ctx, mod.dir)
			if err != nil {
				return fmt.Errorf("reading network outputs: %w", err)
			}

			outputJSON, err := json.MarshalIndent(outputMap, "", "  ")
			if err != nil {
				return fmt.Errorf("serializing outputs: %w", err)
			}

			outputsFile := filepath.Join(mod.dir, "outputs.json")
			if err := os.WriteFile(outputsFile, outputJSON, 0o644); err != nil {
				return fmt.Errorf("writing outputs.json: %w", err)
			}

			// Display network summary
			fmt.Printf("\n  Network outputs for %s:\n", region)
			if v, ok := outputMap["vpc_id"]; ok {
				fmt.Printf("    VPC:     %v\n", extractValue(v))
			}
			if v, ok := outputMap["public_subnets"]; ok {
				fmt.Printf("    Subnets: %v\n", extractValue(v))
			}
			if v, ok := outputMap["availability_zones"]; ok {
				fmt.Printf("    AZs:     %v\n", extractValue(v))
			}
			// Phase 125: private subnets + per-AZ NAT gateway ids/EIPs — printed
			// only when the module actually emitted them (network v1.1.0+; a
			// v1.0.0 module or NAT-disabled apply may omit or empty these).
			// The NAT EIPs are what live UAT step 4 compares an observed egress
			// source IP against, so print them in AZ order.
			if v, ok := outputMap["private_subnets"]; ok {
				fmt.Printf("    Private Subnets: %v\n", extractValue(v))
			}
			if v, ok := outputMap["nat_gateway_ids"]; ok {
				fmt.Printf("    NAT Gateways:    %v\n", extractValue(v))
			}
			if v, ok := outputMap["nat_eip_public_ips"]; ok {
				fmt.Printf("    NAT EIPs:        %v\n", extractValue(v))
			}
			fmt.Println()
		}

		// After efs module: capture outputs.json for compiler use
		if mod.name == "efs" {
			outputMap, err := runner.Output(ctx, mod.dir)
			if err != nil {
				return fmt.Errorf("reading efs outputs: %w", err)
			}
			outputJSON, err := json.MarshalIndent(outputMap, "", "  ")
			if err != nil {
				return fmt.Errorf("serializing efs outputs: %w", err)
			}
			outputsFile := filepath.Join(mod.dir, "outputs.json")
			if err := os.WriteFile(outputsFile, outputJSON, 0o644); err != nil {
				return fmt.Errorf("writing efs outputs.json: %w", err)
			}
			if v, ok := outputMap["filesystem_id"]; ok {
				fmt.Printf("  EFS filesystem: %v\n", extractValue(v))
			}
		}

		// After email-handler module: capture Lambda ARN for SES module
		if mod.name == "email-handler" {
			outputMap, outErr := runner.Output(ctx, mod.dir)
			if outErr == nil {
				if arnVal, ok := outputMap["lambda_function_arn"]; ok {
					arn := fmt.Sprintf("%v", extractValue(arnVal))
					os.Setenv("KM_EMAIL_HANDLER_ARN", arn)
					fmt.Printf("  Email handler ARN: %s\n", arn)
				}
			}
		}

		// After create-handler module: capture Lambda ARN for email-handler scheduling
		// AND persist as create_handler_lambda_arn in km-config.yaml so subsequent
		// km at create invocations can find it without manual operator paste.
		if mod.name == "create-handler" {
			outputMap, outErr := runner.Output(ctx, mod.dir)
			if outErr == nil {
				if arnVal, ok := outputMap["lambda_function_arn"]; ok {
					arn := fmt.Sprintf("%v", extractValue(arnVal))
					os.Setenv("KM_CREATE_HANDLER_ARN", arn)
					fmt.Printf("  Create handler ARN: %s\n", arn)
					if err := persistKMConfigFields(map[string]string{"create_handler_lambda_arn": arn}); err != nil {
						fmt.Printf("  Warning: could not persist create_handler_lambda_arn to km-config.yaml: %v\n", err)
					}
				}
			}
		}

		// After ttl-handler module: persist TTL Lambda ARN + scheduler role ARN
		// to km-config.yaml so km create / km at can wire TTL teardown without
		// manual operator paste.
		if mod.name == "ttl-handler" {
			outputMap, outErr := runner.Output(ctx, mod.dir)
			if outErr == nil {
				updates := map[string]string{}
				if arnVal, ok := outputMap["lambda_function_arn"]; ok {
					arn := fmt.Sprintf("%v", extractValue(arnVal))
					updates["ttl_lambda_arn"] = arn
					fmt.Printf("  TTL handler ARN: %s\n", arn)
				}
				if roleVal, ok := outputMap["scheduler_role_arn"]; ok {
					role := fmt.Sprintf("%v", extractValue(roleVal))
					updates["scheduler_role_arn"] = role
					fmt.Printf("  Scheduler role ARN: %s\n", role)
				}
				if err := persistKMConfigFields(updates); err != nil {
					fmt.Printf("  Warning: could not persist ttl-handler ARNs to km-config.yaml: %v\n", err)
				}
			}
		}

		// After lambda-webhook-bridge module: publish the Function URL to SSM
		// {prefix}config/webhooks/bridge-url. Unlike the GitHub/Slack/H1 bridges
		// (which require a separate `km github init` / `km slack init` / `km h1
		// init` to record their URL), the generic webhook bridge has no CLI verb
		// by design — `km init` is the ONLY path that can ever write this value.
		// Best-effort: a publish failure never aborts init (see
		// PublishWebhookBridgeURLHook doc comment).
		if mod.name == "lambda-webhook-bridge" && PublishWebhookBridgeURLHook != nil {
			outputMap, outErr := runner.Output(ctx, mod.dir)
			if outErr == nil {
				if urlVal, ok := outputMap["function_url"]; ok {
					functionURL := fmt.Sprintf("%v", extractValue(urlVal))
					fmt.Printf("  Webhook bridge URL: %s\n", functionURL)
					if pubErr := PublishWebhookBridgeURLHook(ctx, functionURL); pubErr != nil {
						fmt.Printf("  Warning: could not publish webhook bridge URL to SSM: %v\n", pubErr)
					}
				}
			}
		}

		// After wiz-outpost-connector: print the values to paste into the Wiz UI.
		if mod.name == wizOutpostModule {
			printWizOutputsAfterApply(ctx, runner, mod.dir, os.Stdout)
		}
	}

	fmt.Println()
	fmt.Println(strings.Repeat("─", 50))
	fmt.Printf("Init complete for %s. Ready for: km create <profile.yaml>\n", region)
	return nil
}

// ─── Phase 84.2: km init --plan ──────────────────────────────────────────────

// runInitPlan is the production entry point for km init --plan. Loads AWS config,
// validates credentials, calls ExportTerragruntEnvVars (Phase 84.1-01 contract),
// constructs the real *terragrunt.Runner, then delegates to RunInitPlanWithRunner
// (the testable core). Mirrors the runInit → RunInitWithRunner split at init.go.
//
// Phase 84.2. Per CONTEXT.md decisions: --plan is independent of --dry-run; it
// NEVER applies. --i-accept-destroys clears the exit code from 1 to 0 but still
// prints the trip list (operator-visibility contract).
func runInitPlan(cfg *config.Config, awsProfile, region string, verbose, acceptDestroys bool) error {
	// Phase 84.3 gap 4: hard-fail early on placeholder artifacts_bucket.
	// config.Load() is the primary gate; this is defense-in-depth for the plan path.
	if err := validateArtifactsBucket(cfg.ArtifactsBucket); err != nil {
		return fmt.Errorf("artifacts_bucket misconfigured: %w", err)
	}

	ctx := context.Background()

	// 1. Validate AWS credentials (matches runInit credential check)
	awsCfg, err := awspkg.LoadAWSConfig(ctx, awsProfile)
	if err != nil {
		return fmt.Errorf("failed to load AWS config (profile=%s): %w", awsProfile, err)
	}
	if err := awspkg.ValidateCredentials(ctx, awsCfg); err != nil {
		return fmt.Errorf("AWS credential validation failed: %w", err)
	}

	// 2. Export env vars — Phase 84.1-01 contract (init.go ExportTerragruntEnvVars pattern).
	//    MUST happen exactly once before any terragrunt invocation.
	ExportTerragruntEnvVars(cfg)
	exportPlatformKMSKeyARN(ctx, awsCfg, cfg)
	if err := prepareSlackDefaultRoute(cfg); err != nil {
		return fmt.Errorf("km init --plan: %w", err)
	}
	// Plan: never resolves or writes the table; the hash of the LIVE table keeps
	// the env diff honest. km doctor reports config-vs-table drift.
	exportSlackRoutesHashFromSSM(ctx, cfg, &productionSSMParamStore{client: ssm.NewFromConfig(awsCfg)})

	// 3. Construct runner (Verbose=false — RunInitPlanWithRunner captures stdout
	//    per-module and echoes based on verbose flag post-hoc).
	repoRoot := findRepoRoot()
	runner := terragrunt.NewRunner(awsProfile, repoRoot)
	runner.Verbose = false

	// 4. Delegate to testable core
	return RunInitPlanWithRunner(runner, repoRoot, region, verbose, acceptDestroys)
}

// runInitPlanWithWriter is the writer-aware test seam for runInitPlan.
// Production callers use runInitPlan (which writes to os.Stdout via fmt.Print*);
// cmd_test uses this directly to exercise the plan loop without real AWS.
// Note: output currently goes via fmt.Print* to os.Stdout; the w parameter is
// reserved for future full writer-routing and is accepted but not used here
// (bootstrap plan tests capture os.Stdout via pipe for trip/summary assertions).
//
// Phase 84.2 test seam — referenced by init_plan_test.go.
func runInitPlanWithWriter(cfg *config.Config, awsProfile, region string, w io.Writer, verbose, acceptDestroys bool) error {
	// Phase 84.3 gap 4: validate artifacts_bucket before any terragrunt work.
	// Defense-in-depth: runInitPlan also validates, but tests call this seam directly.
	if err := validateArtifactsBucket(cfg.ArtifactsBucket); err != nil {
		return fmt.Errorf("artifacts_bucket misconfigured: %w", err)
	}
	repoRoot := findRepoRoot()
	runner := terragrunt.NewRunner(awsProfile, repoRoot)
	runner.Verbose = false
	_ = w // output goes via fmt.Print* to os.Stdout; w param reserved for future writer wiring
	return RunInitPlanWithRunner(runner, repoRoot, region, verbose, acceptDestroys)
}

// RunInitPlanWithRunner is the testable core of runInitPlan: runs the per-module
// plan loop + gate against an injected InitRunner. Mirrors RunInitWithRunner.
// Production callers go through runInitPlan which constructs the real *terragrunt.Runner;
// cmd_test uses this directly with a mockPlanRunner.
//
// The split keeps the production-only AWS setup (LoadAWSConfig, ValidateCredentials,
// ExportTerragruntEnvVars) out of the testable core so Wave 0 tests don't need
// real AWS / env-var manipulation.
func RunInitPlanWithRunner(runner InitRunner, repoRoot, region string, verbose, acceptDestroys bool) error {
	ctx := context.Background()
	regionLabel := compiler.RegionLabel(region)
	regionDir := filepath.Join(repoRoot, "infra", "live", regionLabel)

	if err := ensureRegionHCL(regionDir, regionLabel, region); err != nil {
		return err
	}

	fmt.Printf("km init --plan: %s (%s)\n", region, regionLabel)
	fmt.Println()

	// Gap #1 (Phase 84.4.1.1): build Lambda zips before planning so
	// filebase64sha256(build/create-handler.zip) succeeds on fresh clones.
	// Warn-and-continue mirrors runInit's behavior at init.go:491-496.
	fmt.Printf("Building Lambdas [%s]...\n", version.String())
	if err := BuildLambdaZipsFunc(repoRoot); err != nil {
		fmt.Printf("  [warn] Lambda build failed: %v\n", err)
	}

	// Module loop (matches RunInitWithRunner skip semantics)
	modules := regionalModules(regionDir)
	reports := make([]planreport.Report, 0, len(modules))

	for _, m := range modules {
		if _, err := os.Stat(m.dir); os.IsNotExist(err) {
			fmt.Printf("  [skip] %s — directory not found\n", m.name)
			continue
		}
		if m.skipForRegion(region) {
			fmt.Printf("  [skip] %s — primary-region-only module (region %s is not the primary)\n", m.name, region)
			continue
		}
		skipped := false
		for _, envVar := range m.envReqs {
			if os.Getenv(envVar) == "" {
				fmt.Printf("  [skip] %s — %s not set\n", m.name, envVar)
				skipped = true
				break
			}
		}
		if skipped {
			continue
		}

		// Phase 84.3 closure (d): skip modules whose upstream outputs.json is missing.
		// This handles fresh installs where only some modules have been applied.
		// Skipped modules are NOT passed to planreport.Evaluate — gate only counts planned modules.
		if missing := upstreamOutputsExist(m.dir, m.upstreamOutputs); len(missing) > 0 {
			for _, up := range missing {
				fmt.Printf("  [skip] %s — depends on %s/outputs.json (apply %s first)\n", m.name, up, up)
			}
			continue
		}

		report, planErr := planModule(ctx, runner, m, verbose)
		if planErr != nil {
			// Hard plan failure — stop loop with module-named stderr.
			return fmt.Errorf("planning %s: %w", m.name, planErr)
		}
		reports = append(reports, report)
	}

	// Gate
	result := planreport.Evaluate(reports, acceptDestroys)
	if result.Blocked {
		printTripBlock("km init --plan", result.Trips)
		return fmt.Errorf("destroy-class gate tripped (re-run with --i-accept-destroys to override)")
	}
	if len(result.Trips) > 0 {
		// Override active — trips listed for visibility per CONTEXT.md Decision 3.
		printTripBlock("km init --plan", result.Trips)
		fmt.Println("  (override active via --i-accept-destroys — exit 0; no apply will run)")
	}

	printAggregateSummary(reports)
	fmt.Println("Run 'km init --dry-run=false' to apply.")
	return nil
}

// ensureRegionHCL writes infra/live/<regionLabel>/region.hcl if missing — the file
// is gitignored, so fresh clones don't have it, and the foundation+regional
// terragrunt.hcl files all `read_terragrunt_config("../region.hcl")`.
// Idempotent; matches the cluster.go bootstrap pattern.
func ensureRegionHCL(regionDir, regionLabel, region string) error {
	regionHCLPath := filepath.Join(regionDir, "region.hcl")
	if _, err := os.Stat(regionHCLPath); err == nil {
		return nil
	}
	if err := os.MkdirAll(regionDir, 0o755); err != nil {
		return fmt.Errorf("creating region directory: %w", err)
	}
	regionHCL := fmt.Sprintf("locals {\n  region_label = %q\n  region_full  = %q\n}\n", regionLabel, region)
	if err := os.WriteFile(regionHCLPath, []byte(regionHCL), 0o644); err != nil {
		return fmt.Errorf("writing region.hcl: %w", err)
	}
	return nil
}

// planModule runs PlanWithOutput + ShowPlanJSON + planreport.Parse for a single module.
// Returns (Report{ParseFailed: true}, nil) when show/parse fails — the gate treats
// parse-fail as a conservative trip per the locked algorithm. Returns (Report{}, error)
// only when terragrunt plan itself fails (hard-stop signal for the caller).
//
// Per RESEARCH § Pitfall 1, the planFile path passed to PlanWithOutput MUST be absolute —
// os.CreateTemp returns abs paths on macOS/Linux.
//
// Per Pitfall 3, plan failure ≠ parse failure: hard-stop on plan failure (return error),
// conservative-trip on parse failure (return Report{ParseFailed: true}).
func planModule(ctx context.Context, runner InitRunner, m regionalModule, verbose bool) (planreport.Report, error) {
	// Per-module timeout via the existing ModuleTimeoutFunc (init.go).
	// Inherits Phase 84.1-02 runner-layer heartbeat for free via runBounded.
	timeout := ModuleTimeoutFunc(m.name)
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tmpFile, err := os.CreateTemp("", "km-plan-"+m.name+"-*.tfplan")
	if err != nil {
		// Temp-file create failed — log warning and conservative-trip.
		fmt.Fprintf(os.Stderr, "  warning: %s tempfile create: %v (conservative-trip)\n", m.name, err)
		return planreport.Report{Module: m.name, ParseFailed: true, ParseError: err}, nil
	}
	tmpPath := tmpFile.Name()
	tmpFile.Close() // PlanWithOutput owns the file from here
	defer os.Remove(tmpPath)

	var stdoutBuf bytes.Buffer
	fmt.Printf("  Planning %s...", m.name)
	if err := runner.PlanWithOutput(pctx, m.dir, tmpPath, &stdoutBuf); err != nil {
		fmt.Println(" FAILED")
		if errors.Is(err, context.DeadlineExceeded) {
			return planreport.Report{}, fmt.Errorf("module %s wedged after %s: %w", m.name, timeout, err)
		}
		return planreport.Report{}, err
	}

	jsonBytes, err := runner.ShowPlanJSON(pctx, m.dir, tmpPath)
	if err != nil {
		fmt.Println(" parse-fail (warn)")
		fmt.Fprintf(os.Stderr, "  warning: %s show -json: %v (conservative-trip)\n", m.name, err)
		// cmd.Output() in ShowPlanJSON puts terragrunt's stderr in *exec.ExitError.Stderr.
		// Surface it so operators can see why the JSON render failed (provider mismatch,
		// missing lambda zip, stale terragrunt cache, etc.) instead of just "exit status 1".
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			indented := strings.ReplaceAll(strings.TrimRight(string(exitErr.Stderr), "\n"), "\n", "\n    ")
			fmt.Fprintf(os.Stderr, "    %s\n", indented)
		}
		return planreport.Report{Module: m.name, ParseFailed: true, ParseError: err}, nil
	}
	report, err := planreport.Parse(jsonBytes)
	if err != nil {
		fmt.Println(" parse-fail (warn)")
		fmt.Fprintf(os.Stderr, "  warning: %s planreport.Parse: %v (conservative-trip)\n", m.name, err)
		return planreport.Report{Module: m.name, ParseFailed: true, ParseError: err}, nil
	}
	report.Module = m.name
	fmt.Printf(" %s\n", summarizeReport(report))
	if verbose && stdoutBuf.Len() > 0 {
		os.Stdout.Write(stdoutBuf.Bytes())
		fmt.Println()
	}
	return report, nil
}

// summarizeReport returns a one-line summary like "2 to add, 0 to change, 1 to destroy".
// Appends " ⚠" when there is ≥1 destroy or replace, " ✓" when fully clean.
func summarizeReport(r planreport.Report) string {
	adds := len(r.Adds)
	changes := len(r.Changes)
	destroys := len(r.Destroys) + len(r.Replaces) // replaces are destructive
	suffix := " ✓"
	if destroys > 0 {
		suffix = " ⚠"
	}
	return fmt.Sprintf("%d to add, %d to change, %d to destroy%s", adds, changes, destroys, suffix)
}

// printTripBlock prints the destroy-class gate trip block per the locked format
// in CONTEXT.md decisions § Trip block format. Always full —
// never abbreviated by --verbose absence.
func printTripBlock(invoker string, trips []planreport.Trip) {
	fmt.Println()
	fmt.Printf("✗ %s would destroy %d protected resources:\n\n", invoker, len(trips))
	// Group by module for readable output
	byModule := map[string][]planreport.Trip{}
	moduleOrder := []string{}
	for _, t := range trips {
		if _, ok := byModule[t.Module]; !ok {
			moduleOrder = append(moduleOrder, t.Module)
		}
		byModule[t.Module] = append(byModule[t.Module], t)
	}
	for _, mod := range moduleOrder {
		fmt.Printf("  %s:\n", mod)
		for _, t := range byModule[mod] {
			if t.Action == "PARSE-FAIL" {
				fmt.Printf("    - <parse failed> [PARSE-FAIL] — %s\n", t.Reason)
				continue
			}
			fmt.Printf("    - %-40s [%s]\n", t.Address, t.Action)
		}
		fmt.Println()
	}
	fmt.Println("These resource types are on the protected list because past incidents")
	fmt.Println("caused unrecoverable data loss (see pkg/terragrunt/planreport/protected.go).")
	fmt.Println()
	fmt.Println("To proceed anyway, re-run with --i-accept-destroys (you must understand")
	fmt.Println("why each resource is destroying — terragrunt apply will not ask again).")
	fmt.Println()
}

// printAggregateSummary prints the cross-module roll-up after a clean (or override-cleared) plan.
func printAggregateSummary(reports []planreport.Report) {
	var totalAdds, totalChanges, totalDestroys int
	for _, r := range reports {
		totalAdds += len(r.Adds)
		totalChanges += len(r.Changes)
		totalDestroys += len(r.Destroys) + len(r.Replaces)
	}
	fmt.Println()
	fmt.Printf("Total across %d modules: %d to add, %d to change, %d to destroy\n",
		len(reports), totalAdds, totalChanges, totalDestroys)
	fmt.Println()
}

// ─────────────────────────────────────────────────────────────────────────────

func extractValue(v interface{}) interface{} {
	if m, ok := v.(map[string]interface{}); ok {
		if val, exists := m["value"]; exists {
			return val
		}
	}
	return v
}

// LoadNetworkOutputs reads the shared network outputs for a specific region.
// If the local outputs.json is missing, it falls back to querying the remote
// Terraform state via `terragrunt output -json` and caches the result locally.
func LoadNetworkOutputs(repoRoot, regionLabel string) (*NetworkOutputs, error) {
	outputsFile := filepath.Join(repoRoot, "infra", "live", regionLabel, "network", "outputs.json")

	data, err := os.ReadFile(outputsFile)
	if err != nil {
		if os.IsNotExist(err) {
			data, err = fetchAndCacheOutputs(repoRoot, regionLabel, "network")
			if err != nil {
				return nil, fmt.Errorf("network not initialized for region %s and remote state query failed: %w", regionLabel, err)
			}
		} else {
			return nil, fmt.Errorf("reading network outputs: %w", err)
		}
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing network outputs: %w", err)
	}

	outputs := &NetworkOutputs{}
	if err := extractTFOutput(raw, "vpc_id", &outputs.VPCID); err != nil {
		return nil, err
	}
	if err := extractTFOutput(raw, "public_subnets", &outputs.PublicSubnets); err != nil {
		return nil, err
	}
	if err := extractTFOutput(raw, "availability_zones", &outputs.AvailabilityZones); err != nil {
		return nil, err
	}
	_ = extractTFOutput(raw, "sandbox_mgmt_sg_id", &outputs.SandboxMgmtSGID)

	// Phase 125: private_subnets and nat_gateway_ids are new outputs on network
	// module v1.1.0. Non-fatal (`_ =`), same as sandbox_mgmt_sg_id above: a
	// network module still on v1.0.0, or a create-handler Lambda whose bundled
	// infra/live/<region>/network/outputs.json predates this apply, simply won't
	// have these keys — a hard error here would break `km create` entirely
	// rather than just disabling private placement.
	//
	// fetchAndCacheOutputs (the S3 raw-tfstate fallback used by `km create
	// --remote` and the create-handler Lambda) needs NO code change for this:
	// it re-serializes ALL outputs from the tfstate unfiltered and caches them
	// to this same outputs.json path, so these two keys flow through the
	// extraction calls above automatically once the module emits them.
	_ = extractTFOutput(raw, "private_subnets", &outputs.PrivateSubnets)
	_ = extractTFOutput(raw, "nat_gateway_ids", &outputs.NATGatewayIDs)

	return outputs, nil
}

// LoadEFSOutputs reads the EFS filesystem ID from efs/outputs.json for the given region.
// Returns ("", nil) when the file doesn't exist and remote state has no outputs (EFS not initialized).
func LoadEFSOutputs(repoRoot, regionLabel string) (string, error) {
	outputsFile := filepath.Join(repoRoot, "infra", "live", regionLabel, "efs", "outputs.json")
	data, err := os.ReadFile(outputsFile)
	if err != nil {
		if os.IsNotExist(err) {
			data, err = fetchAndCacheOutputs(repoRoot, regionLabel, "efs")
			if err != nil {
				// EFS is optional — if remote state also has nothing, that's fine.
				return "", nil
			}
		} else {
			return "", fmt.Errorf("reading efs outputs: %w", err)
		}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", fmt.Errorf("parsing efs outputs: %w", err)
	}
	var fsID string
	if err := extractTFOutput(raw, "filesystem_id", &fsID); err != nil {
		return "", err
	}
	return fsID, nil
}

// fetchAndCacheOutputs reads the Terraform state file directly from S3 for the
// given module (e.g. "network", "efs") and extracts outputs. The result is cached
// to outputs.json locally. This allows commands like `km create` to work without
// terragrunt installed and without a prior `km init`, as long as the infrastructure
// was already provisioned.
//
// State bucket: tf-{prefix}-state-{regionLabel}  (prefix = KM_RESOURCE_PREFIX env var, default "km")
// State key:    tf-{prefix}/{regionLabel}/{module}/terraform.tfstate
func fetchAndCacheOutputs(repoRoot, regionLabel, module string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Use KM_RESOURCE_PREFIX env var (set by ExportTerragruntEnvVars) to mirror site.hcl naming.
	resourcePrefix := os.Getenv("KM_RESOURCE_PREFIX")
	if resourcePrefix == "" {
		resourcePrefix = "km"
	}
	bucket := fmt.Sprintf("tf-%s-state-%s", resourcePrefix, regionLabel)
	key := fmt.Sprintf("tf-%s/%s/%s/terraform.tfstate", resourcePrefix, regionLabel, module)

	awsProfile := os.Getenv("AWS_PROFILE")
	if awsProfile == "" {
		awsProfile = "klanker-terraform"
	}
	awsCfg, err := awspkg.LoadAWSConfig(ctx, awsProfile)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}

	s3Client := s3.NewFromConfig(awsCfg)
	resp, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("reading state s3://%s/%s: %w", bucket, key, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading state body: %w", err)
	}

	// Parse the tfstate and extract outputs from the root module.
	var state struct {
		Outputs map[string]json.RawMessage `json:"outputs"`
	}
	if err := json.Unmarshal(body, &state); err != nil {
		return nil, fmt.Errorf("parsing tfstate: %w", err)
	}
	if len(state.Outputs) == 0 {
		return nil, fmt.Errorf("no outputs in state s3://%s/%s", bucket, key)
	}

	// Re-serialize outputs in the same format as `terragrunt output -json`.
	data, err := json.MarshalIndent(state.Outputs, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("serializing %s outputs: %w", module, err)
	}

	// Cache locally so subsequent calls use the file directly.
	moduleDir := filepath.Join(repoRoot, "infra", "live", regionLabel, module)
	outputsFile := filepath.Join(moduleDir, "outputs.json")
	if writeErr := os.MkdirAll(moduleDir, 0o755); writeErr == nil {
		if writeErr = os.WriteFile(outputsFile, data, 0o644); writeErr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not cache %s outputs: %v\n", module, writeErr)
		}
	}

	return data, nil
}

func extractTFOutput(raw map[string]json.RawMessage, key string, target interface{}) error {
	data, ok := raw[key]
	if !ok {
		return fmt.Errorf("missing output %q", key)
	}
	var wrapper struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return fmt.Errorf("parsing output %q: %w", key, err)
	}
	if err := json.Unmarshal(wrapper.Value, target); err != nil {
		return fmt.Errorf("parsing output %q value: %w", key, err)
	}
	return nil
}

// lambdaBuild describes a Lambda to cross-compile and zip.
type lambdaBuild struct {
	name   string // zip filename without extension
	srcDir string // Go source directory relative to repo root
}

// lambdaBuilds returns the ordered list of Lambdas that `km init` cross-compiles
// and packages. This MUST stay in lockstep with the `build-lambdas` Makefile
// target — a Lambda missing here is silently never built by `km init`, so its
// terragrunt unit fails on filebase64sha256(missing-zip) at apply time.
func lambdaBuilds() []lambdaBuild {
	return []lambdaBuild{
		{name: "ttl-handler", srcDir: "cmd/ttl-handler"},
		{name: "budget-enforcer", srcDir: "cmd/budget-enforcer"},
		{name: "github-token-refresher", srcDir: "cmd/github-token-refresher"},
		{name: "email-create-handler", srcDir: "cmd/email-create-handler"},
		{name: "create-handler", srcDir: "cmd/create-handler"},
		// Phase 63: Slack-notify bridge Lambda — accepts signed envelopes from sandboxes.
		{name: "km-slack-bridge", srcDir: "cmd/km-slack-bridge"},
		// Phase 97: GitHub comment-trigger bridge Lambda — verifies webhooks, dispatches @-mentions.
		{name: "km-github-bridge", srcDir: "cmd/km-github-bridge"},
		// Phase 103: HackerOne comment-trigger bridge Lambda — verifies webhooks, dispatches
		// auto-triage events + @-handle comment keywords. Missing here ⇒ zip never built
		// (memory project_km_init_skips_existing_lambda_zips).
		{name: "km-h1-bridge", srcDir: "cmd/km-h1-bridge"},
		// Phase 127: generic webhook ingress bridge Lambda — verifies per-source
		// auth (bearer/HMAC), matches operator-declared rules, dispatches to a
		// sandbox alias. Missing here ⇒ zip never built (memory
		// project_km_init_skips_existing_lambda_zips).
		{name: "km-webhook-bridge", srcDir: "cmd/km-webhook-bridge"},
		// Phase 121 (plan 09): quota-alerter Lambda — DDB-Stream triggered, sends exactly
		// one SES operator alert per (sandbox, action, window) breach. Missing here ⇒ zip
		// never built ⇒ filebase64sha256 fails at apply time (same footgun as Phase 97).
		{name: "km-quota-alerter", srcDir: "cmd/km-quota-alerter"},
	}
}

// LambdaBuildNames returns the zip names `km init` builds. Exported for testing only.
func LambdaBuildNames() []string {
	builds := lambdaBuilds()
	names := make([]string, len(builds))
	for i, lb := range builds {
		names[i] = lb.name
	}
	return names
}

// buildLambdaZips cross-compiles Lambda binaries for linux/arm64 and packages them as zips.
// Always rebuilds each zip (removes any existing one first) so code changes are
// picked up. Equivalent to `make build-lambdas`.
func buildLambdaZips(repoRoot string) error {
	buildDir := filepath.Join(repoRoot, "build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return fmt.Errorf("create build dir: %w", err)
	}

	lambdas := lambdaBuilds()

	// Ensure terraform binary is current (version-aware cache via sidecar file).
	// Phase 84.4.1: replaced the os.IsNotExist-only check with terraformIsCurrent
	// so a stale 1.6.6 binary is re-downloaded when tfDesiredVersion bumps.
	//
	// Gated on the ttl-handler source actually being present, because that zip is
	// the only thing this binary is ever put into (see the bundling branch
	// below). Ungated, a repo-less install pulled ~90MB from
	// releases.hashicorp.com on every run and then skipped every Lambda — and in
	// the operator image, whose filesystem is discarded per run, that download
	// repeated on every single `km init --plan`.
	terraformPath := filepath.Join(buildDir, "terraform")
	needTerraform := false
	for _, lb := range lambdas {
		if lb.name == "ttl-handler" {
			if _, err := os.Stat(filepath.Join(repoRoot, lb.srcDir)); err == nil {
				needTerraform = true
			}
			break
		}
	}
	if needTerraform && !terraformIsCurrent(buildDir) {
		fmt.Printf("  Downloading terraform %s for linux/arm64...\n", tfDesiredVersion)
		if dlErr := downloadTerraform(buildDir); dlErr != nil {
			fmt.Printf("  [warn] terraform download failed: %v\n", dlErr)
			fmt.Printf("  TTL handler will use SDK-only teardown (less complete).\n")
		}
	}

	for _, lb := range lambdas {
		zipPath := filepath.Join(buildDir, lb.name+".zip")

		// Establish that we CAN rebuild before destroying what is already there.
		// The removal below and this check were once the other way round, which
		// deleted a prebuilt zip and then skipped — in a repo-less install (the
		// operator container image ships build/*.zip and no Go source) the first
		// run wiped the zips the Lambda-owning terragrunt modules read via
		// filebase64sha256(), and every run after it failed. The caller only
		// warns on error, so nothing surfaced it.
		srcPath := filepath.Join(repoRoot, lb.srcDir)
		if _, err := os.Stat(srcPath); os.IsNotExist(err) {
			kept := ""
			if _, zipErr := os.Stat(zipPath); zipErr == nil {
				// Only claim this where a zip is actually there to keep. On a
				// native install with neither source nor zip, "keeping existing"
				// would imply an artifact that does not exist.
				kept = fmt.Sprintf(" (keeping existing %s.zip)", lb.name)
			}
			fmt.Printf("  [skip] %s — source not found at %s%s\n", lb.name, lb.srcDir, kept)
			continue
		}

		// Always rebuild — ensures code changes are picked up.
		os.Remove(zipPath)

		fmt.Printf("  Building %s Lambda (linux/arm64)...\n", lb.name)

		// Cross-compile with version ldflags
		bootstrapPath := filepath.Join(buildDir, "bootstrap")
		ldflags := fmt.Sprintf("-X github.com/whereiskurt/klanker-maker/pkg/version.Number=%s -X github.com/whereiskurt/klanker-maker/pkg/version.GitCommit=%s",
			version.Number, version.GitCommit)
		buildCmd := exec.Command("go", "build", "-ldflags", ldflags, "-o", bootstrapPath, "./"+lb.srcDir+"/")
		buildCmd.Dir = repoRoot
		buildCmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("compile %s: %s: %w", lb.name, string(out), err)
		}

		// For ttl-handler, bundle terraform binary alongside bootstrap
		if lb.name == "ttl-handler" {
			filesToZip := []string{bootstrapPath}
			if _, tfErr := os.Stat(terraformPath); tfErr == nil {
				filesToZip = append(filesToZip, terraformPath)
				fmt.Printf("  Bundling terraform binary in ttl-handler.zip\n")
			}
			// Also bundle the ec2spot module for terraform destroy
			modulesDir := filepath.Join(repoRoot, "infra", "modules", "ec2spot", "v1.0.0")
			if _, modErr := os.Stat(modulesDir); modErr == nil {
				// Create a temporary directory structure for the zip
				tmpModDir := filepath.Join(buildDir, "lambda-modules", "infra", "modules", "ec2spot", "v1.0.0")
				os.MkdirAll(tmpModDir, 0o755)
				cpCmd := exec.Command("sh", "-c", fmt.Sprintf("cp %s/*.tf %s/", modulesDir, tmpModDir))
				cpCmd.CombinedOutput()
				// Add module files to zip with directory structure
				zipCmd := exec.Command("zip", "-j", zipPath, filesToZip[0])
				for _, f := range filesToZip[1:] {
					zipCmd.Args = append(zipCmd.Args, f)
				}
				if out, err := zipCmd.CombinedOutput(); err != nil {
					os.Remove(bootstrapPath)
					return fmt.Errorf("zip %s: %s: %w", lb.name, string(out), err)
				}
				// Add module directory structure
				addModCmd := exec.Command("zip", "-r", zipPath, "infra/")
				addModCmd.Dir = filepath.Join(buildDir, "lambda-modules")
				addModCmd.CombinedOutput()
				os.RemoveAll(filepath.Join(buildDir, "lambda-modules"))
			} else {
				zipCmd := exec.Command("zip", "-j", zipPath, filesToZip[0])
				for _, f := range filesToZip[1:] {
					zipCmd.Args = append(zipCmd.Args, f)
				}
				if out, err := zipCmd.CombinedOutput(); err != nil {
					os.Remove(bootstrapPath)
					return fmt.Errorf("zip %s: %s: %w", lb.name, string(out), err)
				}
			}
		} else {
			// Regular Lambda — just bootstrap
			zipCmd := exec.Command("zip", "-j", zipPath, bootstrapPath)
			if out, err := zipCmd.CombinedOutput(); err != nil {
				os.Remove(bootstrapPath)
				return fmt.Errorf("zip %s: %s: %w", lb.name, string(out), err)
			}
		}
		os.Remove(bootstrapPath)

		fmt.Printf("  Built %s.zip\n", lb.name)
	}

	return nil
}

// terraformIsCurrent returns true if the cached terraform binary at
// buildDir/terraform was downloaded for tfDesiredVersion, as recorded by the
// sidecar file buildDir/terraform.version.
//
// Phase 84.4.1: replaces the os.IsNotExist-only cache check at init.go:1594-1601.
// A pre-bump 1.6.6 binary was reused indefinitely because the old check only
// tested binary existence, not version match. This function reads the sidecar
// text file to compare. Cross-arch exec (linux/arm64 binary on macOS) is avoided.
//
// Closes TERRAFORM-VERSION-CACHE-INVALIDATION.
func terraformIsCurrent(buildDir string) bool {
	terraformPath := filepath.Join(buildDir, "terraform")
	if _, err := os.Stat(terraformPath); os.IsNotExist(err) {
		return false
	}
	versionFile := filepath.Join(buildDir, "terraform.version")
	cached, err := os.ReadFile(versionFile)
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(cached)) == tfDesiredVersion
}

// downloadTerraform downloads the terraform binary for linux/arm64 to the build directory.
// Version must satisfy infra/live/root.hcl's `required_version` constraint (>= 1.7.0).
// Bumped from 1.6.6 → 1.9.8 in Phase 84.4-08 UAT: km create on the rg fresh install failed
// with `Unsupported Terraform Core version` because the toolchain shipped 1.6.6 but root.hcl
// requires >= 1.7.0. The canonical km install escaped this only because its toolchain was
// uploaded before the root.hcl bump.
func downloadTerraform(buildDir string) error {
	url := fmt.Sprintf("https://releases.hashicorp.com/terraform/%s/terraform_%s_linux_arm64.zip", tfDesiredVersion, tfDesiredVersion)
	zipPath := filepath.Join(buildDir, "terraform_download.zip")

	// Download
	dlCmd := exec.Command("curl", "-sL", "-o", zipPath, url)
	if out, err := dlCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("download terraform: %s: %w", string(out), err)
	}

	// Unzip
	unzipCmd := exec.Command("unzip", "-o", zipPath, "terraform", "-d", buildDir)
	if out, err := unzipCmd.CombinedOutput(); err != nil {
		os.Remove(zipPath)
		return fmt.Errorf("unzip terraform: %s: %w", string(out), err)
	}
	os.Remove(zipPath)

	// Make executable
	os.Chmod(filepath.Join(buildDir, "terraform"), 0o755)

	// Phase 84.4.1: write sidecar version file so terraformIsCurrent() can
	// detect cached-binary staleness without exec'ing the cross-arch binary.
	// Closes TERRAFORM-VERSION-CACHE-INVALIDATION.
	versionFile := filepath.Join(buildDir, "terraform.version")
	if err := os.WriteFile(versionFile, []byte(tfDesiredVersion+"\n"), 0o644); err != nil {
		return fmt.Errorf("write terraform.version sidecar: %w", err)
	}
	return nil
}

// sidecarBuild describes a sidecar binary to cross-compile and upload to S3.
type sidecarBuild struct {
	name   string // binary name (also S3 key suffix)
	srcDir string // Go source directory relative to repo root
}

// buildAndUploadSidecars cross-compiles sidecar binaries for linux/amd64 and uploads
// them to s3://<bucket>/sidecars/. Also uploads the tracing config.yaml.
// Skips upload if the S3 object already exists.
// sidecarBuilds returns the ordered list of sidecar/helper binaries that
// `km init` builds and uploads to s3://<bucket>/sidecars/<name>. This MUST stay
// in lockstep with what the EC2 userdata bootstrap downloads — a binary the
// userdata fetches but that is missing here 404s at boot and (under set -e)
// aborts the whole bootstrap. km-github is gated in userdata on
// GitHubInboundEnabled, so its absence only breaks github-inbound sandboxes.
func sidecarBuilds() []sidecarBuild {
	return []sidecarBuild{
		{name: "dns-proxy", srcDir: "sidecars/dns-proxy"},
		{name: "http-proxy", srcDir: "sidecars/http-proxy"},
		{name: "audit-log", srcDir: "sidecars/audit-log/cmd"},
		{name: "km-slack", srcDir: "cmd/km-slack"},
		{name: "km-presence", srcDir: "cmd/km-presence"},
		// Phase 97 — sandbox-side GitHub helper (comment/review verbs). Downloaded
		// by userdata when notification.github.inbound.enabled. Missing upload here
		// 404s the gated download and aborts bootstrap.
		{name: "km-github", srcDir: "cmd/km-github"},
		// Phase 103 — sandbox-side HackerOne helper (comment/state/read verbs).
		// Downloaded by userdata (km-h1-inbound-poller, Plan 09) when
		// notification.h1.inbound.enabled. Missing upload here 404s the gated
		// download and aborts bootstrap (memory project_km_init_skips_existing_lambda_zips).
		{name: "km-h1", srcDir: "cmd/km-h1"},
		// Sandbox-side runtime egress narrowing helper. Downloaded by userdata
		// when spec.network.egress.runtimeDeny is set; a missing upload here 404s
		// that gated download and aborts bootstrap.
		{name: "km-netpolicy", srcDir: "cmd/km-netpolicy"},
		// Phase 133 — the secrets broker and its client. Userdata downloads both
		// when spec.secrets.sopsFile is set; a missing upload here 404s that
		// gated download and aborts bootstrap. They ship together with the
		// create-handler-rendered unit: half a deploy crash-loops the daemon.
		{name: "km-secretsd", srcDir: "cmd/km-secretsd"},
		{name: "km-env", srcDir: "cmd/km-env"},
		{name: "km-creds", srcDir: "cmd/km-creds"},
		{name: "km-volumes", srcDir: "cmd/km-volumes"},
	}
}

// SidecarBuildNames returns the sidecar names `km init` uploads. Exported for testing only.
func SidecarBuildNames() []string {
	builds := sidecarBuilds()
	names := make([]string, len(builds))
	for i, sc := range builds {
		names[i] = sc.name
	}
	return names
}

func buildAndUploadSidecars(repoRoot, bucket string) error {
	buildDir := filepath.Join(repoRoot, "build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return fmt.Errorf("create build dir: %w", err)
	}

	sidecars := sidecarBuilds()

	// Build and upload km binary for EC2 instances (linux/amd64).
	// Instances download this at boot from s3://<bucket>/sidecars/km.
	{
		fmt.Printf("  Building km (linux/amd64)...\n")
		kmPath := filepath.Join(buildDir, "km-linux")
		kmLdflags := fmt.Sprintf("-X github.com/whereiskurt/klanker-maker/pkg/version.Number=%s -X github.com/whereiskurt/klanker-maker/pkg/version.GitCommit=%s",
			version.Number, version.GitCommit)
		buildCmd := exec.Command("go", "build", "-ldflags", kmLdflags, "-o", kmPath, "./cmd/km/")
		buildCmd.Dir = repoRoot
		buildCmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("compile km: %s: %w", string(out), err)
		}
		fmt.Printf("  Uploading km to s3://%s/sidecars/km...\n", bucket)
		uploadCmd := exec.Command("aws", "s3", "cp", kmPath,
			fmt.Sprintf("s3://%s/sidecars/km", bucket),
			"--profile", "klanker-terraform")
		if out, err := uploadCmd.CombinedOutput(); err != nil {
			os.Remove(kmPath)
			return fmt.Errorf("upload km: %s: %w", string(out), err)
		}
		os.Remove(kmPath)
		fmt.Printf("  Uploaded sidecars/km\n")
	}

	for _, sc := range sidecars {
		s3Key := "sidecars/" + sc.name

		// Always rebuild and re-upload to ensure latest code.
		srcPath := filepath.Join(repoRoot, sc.srcDir)
		if _, err := os.Stat(srcPath); os.IsNotExist(err) {
			fmt.Printf("  [skip] %s — source not found at %s\n", sc.name, sc.srcDir)
			continue
		}

		fmt.Printf("  Building sidecar %s (linux/amd64)...\n", sc.name)

		// Cross-compile for linux/amd64 (EC2 and Fargate x86) with version ldflags
		binaryPath := filepath.Join(buildDir, sc.name)
		scLdflags := fmt.Sprintf("-X github.com/whereiskurt/klanker-maker/pkg/version.Number=%s -X github.com/whereiskurt/klanker-maker/pkg/version.GitCommit=%s",
			version.Number, version.GitCommit)
		buildCmd := exec.Command("go", "build", "-ldflags", scLdflags, "-o", binaryPath, "./"+sc.srcDir+"/")
		buildCmd.Dir = repoRoot
		buildCmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("compile sidecar %s: %s: %w", sc.name, string(out), err)
		}

		// Upload to S3
		fmt.Printf("  Uploading %s to s3://%s/%s...\n", sc.name, bucket, s3Key)
		uploadCmd := exec.Command("aws", "s3", "cp", binaryPath,
			fmt.Sprintf("s3://%s/%s", bucket, s3Key),
			"--profile", "klanker-terraform")
		if out, err := uploadCmd.CombinedOutput(); err != nil {
			os.Remove(binaryPath)
			return fmt.Errorf("upload sidecar %s: %s: %w", sc.name, string(out), err)
		}
		os.Remove(binaryPath)

		fmt.Printf("  Uploaded %s\n", sc.name)
	}

	// Always upload tracing config.yaml
	tracingConfig := filepath.Join(repoRoot, "sidecars", "tracing", "config.yaml")
	if _, err := os.Stat(tracingConfig); err == nil {
		s3Key := "sidecars/tracing/config.yaml"
		fmt.Printf("  Uploading tracing config.yaml...\n")
		uploadCmd := exec.Command("aws", "s3", "cp", tracingConfig,
			fmt.Sprintf("s3://%s/%s", bucket, s3Key),
			"--profile", "klanker-terraform")
		if out, err := uploadCmd.CombinedOutput(); err != nil {
			fmt.Printf("  [warn] tracing config upload failed: %s: %v\n", string(out), err)
		}
	}

	// Fetch and upload otelcol-contrib binary for EC2 km-tracing sidecar.
	// This is a third-party binary (not built from this repo).
	if err := fetchAndUploadOtelcolContrib(buildDir, bucket); err != nil {
		fmt.Printf("  [warn] otelcol-contrib upload failed: %v\n", err)
	}

	// Fetch and upload sops binary for Phase 89 SOPS secret injection.
	// S3 key binaries/sops is the contract consumed by 89-05's userdata block.
	if err := fetchAndUploadSops(buildDir, bucket); err != nil {
		return fmt.Errorf("fetchAndUploadSops: %w", err)
	}

	// Fetch and upload the herdr binary for km herdr / base/tools/herdr.
	// Non-fatal, unlike sops: a missing sops aborts boot because secrets are
	// load-bearing, whereas a missing herdr costs one `km herdr start`, which
	// re-ensures the binary over SSM anyway.
	if err := fetchAndUploadHerdr(buildDir, bucket); err != nil {
		fmt.Printf("  [warn] herdr upload failed: %v\n", err)
	}

	return nil
}

const otelcolContribVersion = "0.120.0"

const sopsVersion = "3.13.1"

// herdrVersion pins the Herdr release mirrored to s3://{bucket}/binaries/herdr.
//
// The release publishes bare per-platform binaries and NO checksum file (verified
// against the v0.8.2 release assets: no checksums.txt / .sha256 alongside the five
// binaries). So unlike every other fetcher in this file, verifySHA256 cannot be
// used here — there is nothing upstream to check the download against. herdrSHA256
// below is this repo's own trust-on-first-use pin instead, computed once from a
// verified download and hardcoded rather than fetched. That is actually STRONGER
// than a publisher-supplied checksums file: a re-cut or compromised upstream
// release fails the digest check here rather than silently re-verifying against
// its own replaced checksum. A profile that also extends base/userinit gets a
// SECOND herdr at ~/.local/bin, and the sandbox user's login PATH resolves that
// copy ahead of this one — see docs/herdr-remote-attach.md's "already installed"
// section. Since #106 that copy is no longer the old `curl herdr.dev/install.sh
// | sh`: it is the same 0.8.2 GitHub release asset checked against the same
// digest, so the two agree today. They are still two independent pins in two
// files, so bump them TOGETHER, deliberately, like any other dependency:
// re-download, re-hash, re-pin both here and in profiles/base/userinit.yaml.
const herdrVersion = "0.8.2"

// herdrSHA256 is the SHA-256 digest of herdr-linux-x86_64 for herdrVersion,
// computed locally on 2026-09-04 from a fresh download of
// https://github.com/herdrdev/herdr/releases/download/v0.8.2/herdr-linux-x86_64
// (`shasum -a 256`). See herdrVersion's comment for why this is pinned in source
// rather than verified against a published checksums file.
//
// var, not const: TestFetchAndUploadHerdr overrides it to exercise the
// mismatch/cache-removal paths without embedding the real ~22MB binary as a
// test fixture. Production always uses this default value.
var herdrSHA256 = "976150a14d490c94b243ea2e1a7eb2dfb67f12e36b182db90936f6728e6aecf4"

// FetchAndUploadSops downloads sops v{sopsVersion} (cached in build/) and uploads
// to s3://{bucket}/binaries/sops via aws-cli.
//
// AWS profile: the "klanker-terraform" literal is the project-wide convention
// (init.go has ~17 occurrences as of 2026-05; there is no cfg.GetAWSProfile()
// helper today). Future refactor: if a config-driven AWS profile method is
// introduced, sweep all sidecar-upload helpers at once rather than one-off.
//
// Exported so it can be tested from the _test package (cmd_test).
func FetchAndUploadSops(buildDir, bucket string) error {
	return fetchAndUploadSops(buildDir, bucket)
}

// fetchAndUploadSops is the internal implementation — see FetchAndUploadSops.
func fetchAndUploadSops(buildDir, bucket string) error {
	binaryPath := filepath.Join(buildDir, "sops")
	if _, err := os.Stat(binaryPath); err == nil {
		fmt.Printf("  sops already in %s (skip download)\n", binaryPath)
	} else {
		url := fmt.Sprintf("https://github.com/getsops/sops/releases/download/v%s/sops-v%s.linux.amd64",
			sopsVersion, sopsVersion)
		fmt.Printf("  Downloading sops v%s...\n", sopsVersion)
		dlCmd := exec.Command("curl", "-fsSL", url, "-o", binaryPath)
		if out, err := dlCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("download sops: %s: %w", string(out), err)
		}
		if err := os.Chmod(binaryPath, 0o755); err != nil {
			return fmt.Errorf("chmod sops: %w", err)
		}
	}
	s3Key := "binaries/sops"
	fmt.Printf("  Uploading sops to s3://%s/%s...\n", bucket, s3Key)
	uploadCmd := exec.Command("aws", "s3", "cp", binaryPath,
		fmt.Sprintf("s3://%s/%s", bucket, s3Key),
		"--profile", "klanker-terraform")
	if out, err := uploadCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("upload sops: %s: %w", string(out), err)
	}
	fmt.Printf("  Uploaded sops\n")
	return nil
}

// verifySHA256 checks that file at path hashes to the digest recorded for
// entryName in a `sha256sum`-format checksums file (`<hex>  <name>` per line).
//
// A missing entry is an ERROR, never a pass. This mirrors the trap the operator
// Dockerfile already documents: `sha256sum -c --ignore-missing` succeeds
// vacuously when nothing in the checksums file matches, so an upstream that
// renames its assets would silently turn verification off rather than fail.
func verifySHA256(path, checksumsPath, entryName string) error {
	sums, err := os.ReadFile(checksumsPath)
	if err != nil {
		return fmt.Errorf("read checksums: %w", err)
	}

	var want string
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == entryName {
			want = strings.ToLower(fields[0])
			break
		}
	}
	if want == "" {
		return fmt.Errorf("no checksum published for %q in %s", entryName, filepath.Base(checksumsPath))
	}

	got, err := sha256File(path)
	if err != nil {
		return fmt.Errorf("hash %s: %w", entryName, err)
	}
	if got != want {
		return fmt.Errorf("checksum mismatch for %s: want %s, got %s", entryName, want, got)
	}
	return nil
}

// sha256File returns the lowercase hex SHA-256 digest of the file at path.
// Shared by verifySHA256 (checked against a published checksums file) and
// fetchAndUploadHerdr (checked against the source-pinned herdrSHA256, since
// herdr's release publishes no checksums file at all).
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FetchAndUploadHerdr downloads herdr v{herdrVersion} linux/amd64 (cached in
// build/) and uploads it to s3://{bucket}/binaries/herdr.
//
// Exported so it can be tested from the _test package (cmd_test).
func FetchAndUploadHerdr(buildDir, bucket string) error {
	return fetchAndUploadHerdr(buildDir, bucket)
}

// fetchAndUploadHerdr is the internal implementation — see FetchAndUploadHerdr.
//
// Mirrors fetchAndUploadSops. Herdr ships a bare binary rather than a tarball,
// so there is no extraction step.
func fetchAndUploadHerdr(buildDir, bucket string) error {
	binaryPath := filepath.Join(buildDir, "herdr")
	if _, err := os.Stat(binaryPath); err == nil {
		// A cached build/herdr from a prior run is trusted only after it re-passes
		// the same digest check as a fresh download — otherwise a poisoned or
		// truncated cache would be reused forever, which is exactly the gap #106
		// closed for every other fetcher in this file.
		if err := verifyHerdrDigest(binaryPath); err != nil {
			return fmt.Errorf("verify cached herdr: %w", err)
		}
		fmt.Printf("  herdr already in %s (skip download)\n", binaryPath)
	} else {
		url := fmt.Sprintf("https://github.com/herdrdev/herdr/releases/download/v%s/herdr-linux-x86_64",
			herdrVersion)
		fmt.Printf("  Downloading herdr v%s...\n", herdrVersion)
		dlCmd := exec.Command("curl", "-fsSL", url, "-o", binaryPath)
		if out, err := dlCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("download herdr: %s: %w", string(out), err)
		}
		// Verify BEFORE chmod and BEFORE upload — this binary is uploaded to the
		// artifacts bucket and then fetched at boot by every sandbox extending
		// base/tools/herdr, so an unverified download here reaches the whole
		// fleet. See herdrSHA256's comment for why the digest is pinned in
		// source rather than checked against a published checksums file.
		if err := verifyHerdrDigest(binaryPath); err != nil {
			return fmt.Errorf("verify herdr: %w", err)
		}
		if err := os.Chmod(binaryPath, 0o755); err != nil {
			return fmt.Errorf("chmod herdr: %w", err)
		}
	}
	s3Key := "binaries/herdr"
	fmt.Printf("  Uploading herdr to s3://%s/%s...\n", bucket, s3Key)
	uploadCmd := exec.Command("aws", "s3", "cp", binaryPath,
		fmt.Sprintf("s3://%s/%s", bucket, s3Key),
		"--profile", "klanker-terraform")
	if out, err := uploadCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("upload herdr: %s: %w", string(out), err)
	}
	fmt.Printf("  Uploaded herdr\n")
	return nil
}

// verifyHerdrDigest hashes path and compares it against herdrSHA256, the
// source-pinned digest for herdrVersion (see herdrSHA256's comment for why
// there is no published checksums file to verify against instead). On
// mismatch it deletes the bad file — never leave a poisoned or truncated
// binary sitting in build/ for the next invocation to trust as a cache hit.
func verifyHerdrDigest(path string) error {
	got, err := sha256File(path)
	if err != nil {
		return err
	}
	if got != herdrSHA256 {
		_ = os.Remove(path)
		return fmt.Errorf("checksum mismatch for herdr-linux-x86_64: want %s, got %s", herdrSHA256, got)
	}
	return nil
}

// fetchAndUploadOtelcolContrib downloads the otelcol-contrib binary from the
// official GitHub releases and uploads it to s3://<bucket>/sidecars/otelcol-contrib.
// Skips the download if build/otelcol-contrib already exists.
func fetchAndUploadOtelcolContrib(buildDir, bucket string) error {
	binaryPath := filepath.Join(buildDir, "otelcol-contrib")

	// Skip download if already present
	if _, err := os.Stat(binaryPath); err == nil {
		fmt.Printf("  otelcol-contrib already in build/ (skip download)\n")
	} else {
		base := fmt.Sprintf(
			"https://github.com/open-telemetry/opentelemetry-collector-releases/releases/download/v%s",
			otelcolContribVersion,
		)
		tarball := fmt.Sprintf("otelcol-contrib_%s_linux_amd64.tar.gz", otelcolContribVersion)
		checksums := "opentelemetry-collector-releases_otelcol-contrib_checksums.txt"
		tarPath := filepath.Join(buildDir, tarball)
		sumPath := filepath.Join(buildDir, checksums)
		fmt.Printf("  Downloading otelcol-contrib v%s...\n", otelcolContribVersion)

		// Land the tarball on disk and verify it BEFORE extracting. This binary
		// is uploaded to the artifacts bucket and then fetched at boot by every
		// sandbox, so an unverified download here reaches the whole fleet.
		//
		// Verified against the checksums file the release publishes rather than
		// a hash pinned in this source, so bumping otelcolContribVersion stays a
		// one-line change. Hashing is done in Go, not by shelling out: km init
		// runs on the operator's workstation, and macOS has no sha256sum.
		for _, d := range []struct{ url, dest string }{
			{base + "/" + tarball, tarPath},
			{base + "/" + checksums, sumPath},
		} {
			cmd := exec.Command("curl", "-fsSL", "-o", d.dest, d.url)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("download %s: %s: %w", filepath.Base(d.dest), string(out), err)
			}
		}
		if err := verifySHA256(tarPath, sumPath, tarball); err != nil {
			return fmt.Errorf("verify otelcol-contrib: %w", err)
		}
		if out, err := exec.Command("tar", "xzf", tarPath, "-C", buildDir, "otelcol-contrib").CombinedOutput(); err != nil {
			return fmt.Errorf("extract otelcol-contrib: %s: %w", string(out), err)
		}
		_ = os.Remove(tarPath)
		_ = os.Remove(sumPath)
		if err := os.Chmod(binaryPath, 0o755); err != nil {
			return fmt.Errorf("chmod otelcol-contrib: %w", err)
		}
	}

	// Upload to S3
	s3Key := "sidecars/otelcol-contrib"
	fmt.Printf("  Uploading otelcol-contrib to s3://%s/%s...\n", bucket, s3Key)
	uploadCmd := exec.Command("aws", "s3", "cp", binaryPath,
		fmt.Sprintf("s3://%s/%s", bucket, s3Key),
		"--profile", "klanker-terraform")
	if out, err := uploadCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("upload otelcol-contrib: %s: %w", string(out), err)
	}
	fmt.Printf("  Uploaded otelcol-contrib\n")
	return nil
}

// buildAndPushSandboxImage builds the km-sandbox container image for linux/amd64
// and pushes it to ECR with versioned and latest tags. This is the base container
// image for ECS/Docker/EKS sandbox substrates.
func buildAndPushSandboxImage(repoRoot string, cfg *config.Config) error {
	accountID := cfg.ApplicationAccountID
	region := cfg.PrimaryRegion
	if accountID == "" || region == "" {
		return fmt.Errorf("accounts_application and region required for ECR push")
	}
	ecrRegistry := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", accountID, region)
	imageTag := version.Number

	// Ensure ECR repo exists
	ensureCmd := exec.Command("aws", "ecr", "describe-repositories",
		"--region", region,
		"--repository-names", "km-sandbox",
		"--profile", "klanker-terraform")
	if out, err := ensureCmd.CombinedOutput(); err != nil {
		fmt.Printf("  Creating km-sandbox ECR repository...\n")
		createCmd := exec.Command("aws", "ecr", "create-repository",
			"--region", region,
			"--repository-name", "km-sandbox",
			"--profile", "klanker-terraform")
		if out, err := createCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("create ECR repo: %s: %w", string(out), err)
		}
	} else {
		_ = out // repo exists
	}

	// ECR login
	loginCmd := exec.Command("bash", "-c",
		fmt.Sprintf("aws ecr get-login-password --region %s --profile klanker-terraform | docker login --username AWS --password-stdin %s", region, ecrRegistry))
	if out, err := loginCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ECR login: %s: %w", string(out), err)
	}

	// Build and push
	dockerfilePath := filepath.Join(repoRoot, "containers", "sandbox", "Dockerfile")
	contextPath := filepath.Join(repoRoot, "containers", "sandbox")
	versionTag := fmt.Sprintf("%s/km-sandbox:%s", ecrRegistry, imageTag)
	latestTag := fmt.Sprintf("%s/km-sandbox:latest", ecrRegistry)

	fmt.Printf("  Building km-sandbox image (linux/amd64)...\n")
	buildCmd := exec.Command("docker", "buildx", "build",
		"--platform", "linux/amd64",
		"--file", dockerfilePath,
		"--tag", versionTag,
		"--tag", latestTag,
		"--push",
		contextPath)
	buildCmd.Dir = repoRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker build+push: %s: %w", string(out), err)
	}

	return nil
}

// buildAndPushSidecarImages builds and pushes all 4 sidecar Docker images to ECR.
// Images: km-dns-proxy, km-http-proxy, km-audit-log, km-tracing.
func buildAndPushSidecarImages(repoRoot string, cfg *config.Config) error {
	accountID := cfg.ApplicationAccountID
	region := cfg.PrimaryRegion
	if accountID == "" || region == "" {
		return fmt.Errorf("accounts_application and region required for ECR push")
	}
	ecrRegistry := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", accountID, region)
	imageTag := version.Number

	// ECR login (may already be logged in from sandbox image push, but safe to repeat).
	loginCmd := exec.Command("bash", "-c",
		fmt.Sprintf("aws ecr get-login-password --region %s --profile klanker-terraform | docker login --username AWS --password-stdin %s", region, ecrRegistry))
	if out, err := loginCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ECR login: %s: %w", string(out), err)
	}

	type sidecar struct {
		name       string
		dockerfile string
		context    string
	}
	sidecars := []sidecar{
		{"km-dns-proxy", "sidecars/dns-proxy/Dockerfile", "."},
		{"km-http-proxy", "sidecars/http-proxy/Dockerfile", "."},
		{"km-audit-log", "sidecars/audit-log/Dockerfile", "."},
		{"km-tracing", "sidecars/tracing/Dockerfile", "sidecars/tracing/"},
	}

	for _, sc := range sidecars {
		// Ensure ECR repo exists.
		ensureCmd := exec.Command("aws", "ecr", "describe-repositories",
			"--region", region,
			"--repository-names", sc.name,
			"--profile", "klanker-terraform")
		if _, err := ensureCmd.CombinedOutput(); err != nil {
			fmt.Printf("  Creating %s ECR repository...\n", sc.name)
			createCmd := exec.Command("aws", "ecr", "create-repository",
				"--region", region,
				"--repository-name", sc.name,
				"--profile", "klanker-terraform")
			if out, err := createCmd.CombinedOutput(); err != nil {
				return fmt.Errorf("create ECR repo %s: %s: %w", sc.name, string(out), err)
			}
		}

		versionTag := fmt.Sprintf("%s/%s:%s", ecrRegistry, sc.name, imageTag)
		latestTag := fmt.Sprintf("%s/%s:latest", ecrRegistry, sc.name)
		dockerfilePath := filepath.Join(repoRoot, sc.dockerfile)
		contextPath := filepath.Join(repoRoot, sc.context)

		fmt.Printf("  Building %s (linux/amd64)...\n", sc.name)
		buildCmd := exec.Command("docker", "buildx", "build",
			"--platform", "linux/amd64",
			"--file", dockerfilePath,
			"--tag", versionTag,
			"--tag", latestTag,
			"--push",
			contextPath)
		buildCmd.Dir = repoRoot
		if out, err := buildCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("docker build+push %s: %s: %w", sc.name, string(out), err)
		}
		fmt.Printf("  ✓ %s pushed\n", sc.name)
	}

	return nil
}

// uploadCreateHandlerToolchain builds km (linux/arm64), downloads terragrunt,
// creates infra.tar.gz (source files only), and uploads everything to
// s3://<bucket>/toolchain/. The create-handler Lambda downloads these at cold start.
func uploadCreateHandlerToolchain(repoRoot, bucket string) error {
	buildDir := filepath.Join(repoRoot, "build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return fmt.Errorf("create build dir: %w", err)
	}

	// 1. Build km binary for linux/arm64 (stripped)
	kmPath := filepath.Join(buildDir, "km-toolchain")
	fmt.Printf("  Building km (linux/arm64, stripped)...\n")
	ldflags := fmt.Sprintf("-s -w -X github.com/whereiskurt/klanker-maker/pkg/version.Number=%s -X github.com/whereiskurt/klanker-maker/pkg/version.GitCommit=%s",
		version.Number, version.GitCommit)
	buildCmd := exec.Command("go", "build", "-ldflags", ldflags, "-o", kmPath, "./cmd/km/")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("compile km: %s: %w", string(out), err)
	}
	defer os.Remove(kmPath)

	// Upload km
	s3Upload(kmPath, bucket, "toolchain/km")
	fmt.Printf("  Uploaded toolchain/km\n")

	// 2. Ensure terraform binary is current (version-aware cache via sidecar file).
	// Phase 84.4.1: replaced the os.IsNotExist-only check with terraformIsCurrent
	// so a stale 1.6.6 binary is re-downloaded when tfDesiredVersion bumps.
	terraformPath := filepath.Join(buildDir, "terraform")
	if !terraformIsCurrent(buildDir) {
		fmt.Printf("  Downloading terraform %s for linux/arm64...\n", tfDesiredVersion)
		if dlErr := downloadTerraform(buildDir); dlErr != nil {
			return fmt.Errorf("download terraform: %w", dlErr)
		}
	}
	s3Upload(terraformPath, bucket, "toolchain/terraform")
	fmt.Printf("  Uploaded toolchain/terraform\n")

	// 3. Download terragrunt arm64 (always re-download to match local version)
	terragruntPath := filepath.Join(buildDir, "terragrunt")
	{
		tgVersion := "0.99.1"
		fmt.Printf("  Downloading terragrunt v%s for linux/arm64...\n", tgVersion)
		dlCmd := exec.Command("curl", "-fsSL",
			fmt.Sprintf("https://github.com/gruntwork-io/terragrunt/releases/download/v%s/terragrunt_linux_arm64", tgVersion),
			"-o", terragruntPath)
		if out, err := dlCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("download terragrunt: %s: %w", string(out), err)
		}
		os.Chmod(terragruntPath, 0o755)
	}
	s3Upload(terragruntPath, bucket, "toolchain/terragrunt")
	fmt.Printf("  Uploaded toolchain/terragrunt\n")

	// 4. Create infra.tar.gz (source + outputs.json + config anchors + Lambda zips — no .terraform caches)
	tarPath := filepath.Join(buildDir, "infra.tar.gz")
	fmt.Printf("  Creating infra.tar.gz...\n")
	tarCmd := exec.Command("tar", "czf", tarPath,
		"--exclude", ".terraform",
		"--exclude", ".terragrunt-cache",
		"--exclude", "*.tfstate*",
		"CLAUDE.md", "km-config.yaml",
		"infra/modules", "infra/live", "infra/templates",
		"build/budget-enforcer.zip", "build/github-token-refresher.zip",
		"build/ttl-handler.zip")
	tarCmd.Dir = repoRoot
	if out, err := tarCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("create infra tarball: %s: %w", string(out), err)
	}
	defer os.Remove(tarPath)
	s3Upload(tarPath, bucket, "toolchain/infra.tar.gz")
	fmt.Printf("  Uploaded toolchain/infra.tar.gz\n")

	// 5. Upload km-config.yaml for Lambda cold start
	kmConfigPath := filepath.Join(repoRoot, "km-config.yaml")
	if _, err := os.Stat(kmConfigPath); err == nil {
		s3Upload(kmConfigPath, bucket, "toolchain/km-config.yaml")
		fmt.Printf("  Uploaded toolchain/km-config.yaml\n")
	} else {
		fmt.Printf("  Warning: km-config.yaml not found at %s, skipping toolchain config upload\n", kmConfigPath)
	}

	return nil
}

// s3Upload uploads a local file to S3 using the AWS CLI.
func s3Upload(localPath, bucket, s3Key string) error {
	uploadCmd := exec.Command("aws", "s3", "cp", localPath,
		fmt.Sprintf("s3://%s/%s", bucket, s3Key),
		"--profile", "klanker-terraform")
	if out, err := uploadCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("upload %s: %s: %w", s3Key, string(out), err)
	}
	return nil
}

// ensureProxyCACert generates a CA cert+key for the MITM proxy (if not already
// in S3) and uploads both to s3://<bucket>/sidecars/km-proxy-ca.{crt,key}.
// The cert is installed in sandboxes' system trust store at boot; the key is
// passed to the proxy via KM_PROXY_CA_CERT so it can sign leaf certificates.
func ensureProxyCACert(repoRoot, bucket string) error {
	// Check if cert already exists in S3
	checkCmd := exec.Command("aws", "s3", "ls",
		fmt.Sprintf("s3://%s/sidecars/km-proxy-ca.crt", bucket),
		"--profile", "klanker-terraform")
	if out, err := checkCmd.CombinedOutput(); err == nil && len(out) > 0 {
		fmt.Printf("  Proxy CA cert already exists in S3\n")
		return nil
	}

	fmt.Printf("  Generating proxy CA cert+key...\n")

	// Generate ECDSA P-256 private key
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generate CA key: %w", err)
	}

	// Create self-signed CA certificate (valid 5 years)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "km-platform-ca"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(5 * 365 * 24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return fmt.Errorf("create CA cert: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return fmt.Errorf("marshal CA key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	// Write to temp files for S3 upload
	buildDir := filepath.Join(repoRoot, "build")
	os.MkdirAll(buildDir, 0o755)

	certPath := filepath.Join(buildDir, "km-proxy-ca.crt")
	keyPath := filepath.Join(buildDir, "km-proxy-ca.key")
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return fmt.Errorf("write CA cert: %w", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return fmt.Errorf("write CA key: %w", err)
	}
	defer os.Remove(certPath)
	defer os.Remove(keyPath)

	// Upload cert
	fmt.Printf("  Uploading proxy CA cert to s3://%s/sidecars/km-proxy-ca.crt...\n", bucket)
	uploadCert := exec.Command("aws", "s3", "cp", certPath,
		fmt.Sprintf("s3://%s/sidecars/km-proxy-ca.crt", bucket),
		"--profile", "klanker-terraform")
	if out, err := uploadCert.CombinedOutput(); err != nil {
		return fmt.Errorf("upload CA cert: %s: %w", string(out), err)
	}

	// Upload key
	fmt.Printf("  Uploading proxy CA key to s3://%s/sidecars/km-proxy-ca.key...\n", bucket)
	uploadKey := exec.Command("aws", "s3", "cp", keyPath,
		fmt.Sprintf("s3://%s/sidecars/km-proxy-ca.key", bucket),
		"--profile", "klanker-terraform")
	if out, err := uploadKey.CombinedOutput(); err != nil {
		return fmt.Errorf("upload CA key: %s: %w", string(out), err)
	}

	fmt.Printf("  Proxy CA cert+key generated and uploaded\n")
	return nil
}

// ensureSandboxHostedZone creates the sandboxes.{domain} hosted zone in the application
// account and sets up NS delegation from the parent zone in the account designated by
// accounts.dns_parent in km-config.yaml.
// Returns the zone ID of the sandboxes zone.
// Note: the AWS profile name 'klanker-management' is unchanged — it's just an SDK profile
// identifier, not the semantic field name. Renaming the profile is out of scope for phase 65.
func ensureSandboxHostedZone(ctx context.Context, cfg *config.Config) (string, error) {
	sandboxDomain := cfg.GetEmailDomain()

	fmt.Printf("  Setting up DNS zone for %s...\n", sandboxDomain)

	// 1. Create Route53 client for application account (where the zone will live)
	// Route53 is a global service but the SDK requires a region to resolve endpoints.
	appCfg, err := awspkg.LoadAWSConfigInRegion(ctx, "klanker-terraform", "us-east-1")
	if err != nil {
		return "", fmt.Errorf("load app AWS config: %w", err)
	}
	appR53 := route53.NewFromConfig(appCfg)

	// 2. Check if sandboxes.{domain} zone already exists in application account
	zoneID, err := findHostedZone(ctx, appR53, sandboxDomain)
	if err != nil {
		return "", fmt.Errorf("checking for existing zone: %w", err)
	}

	var nsRecords []string

	if zoneID != "" {
		fmt.Printf("  DNS zone %s already exists: %s\n", sandboxDomain, zoneID)

		// Fetch NS records from existing zone so we can verify delegation below.
		nsOut, nsErr := appR53.GetHostedZone(ctx, &route53.GetHostedZoneInput{
			Id: aws.String(zoneID),
		})
		if nsErr != nil {
			return zoneID, fmt.Errorf("zone exists but could not fetch NS records: %w", nsErr)
		}
		for _, ns := range nsOut.DelegationSet.NameServers {
			nsRecords = append(nsRecords, ns)
		}
	} else {
		// 3. Create the hosted zone
		callerRef := fmt.Sprintf("km-init-%d", time.Now().Unix())
		createOut, createErr := appR53.CreateHostedZone(ctx, &route53.CreateHostedZoneInput{
			Name:            aws.String(sandboxDomain),
			CallerReference: aws.String(callerRef),
			HostedZoneConfig: &route53types.HostedZoneConfig{
				Comment: aws.String("Sandbox email zone — created by km init"),
			},
		})
		if createErr != nil {
			return "", fmt.Errorf("create hosted zone %s: %w", sandboxDomain, createErr)
		}

		zoneID = strings.TrimPrefix(aws.ToString(createOut.HostedZone.Id), "/hostedzone/")
		fmt.Printf("  Created DNS zone %s: %s\n", sandboxDomain, zoneID)

		for _, ns := range createOut.DelegationSet.NameServers {
			nsRecords = append(nsRecords, ns)
		}
	}

	fmt.Printf("  NS records: %s\n", strings.Join(nsRecords, ", "))

	// 5. Create Route53 client for management account (where the parent zone lives)
	fmt.Println("  Checking NS delegation in management account (profile: klanker-management)...")
	mgmtCfg, err := awspkg.LoadAWSConfigInRegion(ctx, "klanker-management", "us-east-1")
	if err != nil {
		return zoneID, fmt.Errorf("could not load management AWS config (profile: klanker-management) for NS delegation: %w", err)
	}
	mgmtR53 := route53.NewFromConfig(mgmtCfg)

	// 6. Find the parent zone (cfg.Domain) in management account
	fmt.Printf("  Looking for parent zone %s in management account...\n", cfg.Domain)
	parentZoneID, err := findHostedZone(ctx, mgmtR53, cfg.Domain)
	if err != nil {
		return zoneID, fmt.Errorf("error searching for parent zone %s in management account: %w", cfg.Domain, err)
	}
	if parentZoneID == "" {
		return zoneID, fmt.Errorf("parent zone %s not found in management account — add NS delegation manually", cfg.Domain)
	}
	fmt.Printf("  Found parent zone: %s\n", parentZoneID)

	// 7. Check if NS delegation already exists in parent zone
	existingNS, err := mgmtR53.ListResourceRecordSets(ctx, &route53.ListResourceRecordSetsInput{
		HostedZoneId:    aws.String(parentZoneID),
		StartRecordName: aws.String(sandboxDomain),
		StartRecordType: route53types.RRTypeNs,
		MaxItems:        aws.Int32(1),
	})
	if err == nil && len(existingNS.ResourceRecordSets) > 0 {
		rrs := existingNS.ResourceRecordSets[0]
		if strings.TrimSuffix(aws.ToString(rrs.Name), ".") == sandboxDomain && rrs.Type == route53types.RRTypeNs {
			fmt.Printf("  NS delegation for %s already exists in management account\n", sandboxDomain)
			return zoneID, nil
		}
	}

	// 8. Create NS delegation record in parent zone
	nsRRs := make([]route53types.ResourceRecord, 0, len(nsRecords))
	for _, ns := range nsRecords {
		nsRRs = append(nsRRs, route53types.ResourceRecord{Value: aws.String(ns)})
	}
	_, err = mgmtR53.ChangeResourceRecordSets(ctx, &route53.ChangeResourceRecordSetsInput{
		HostedZoneId: aws.String(parentZoneID),
		ChangeBatch: &route53types.ChangeBatch{
			Comment: aws.String("NS delegation for sandbox email zone — created by km init"),
			Changes: []route53types.Change{
				{
					Action: route53types.ChangeActionUpsert,
					ResourceRecordSet: &route53types.ResourceRecordSet{
						Name:            aws.String(sandboxDomain),
						Type:            route53types.RRTypeNs,
						TTL:             aws.Int64(300),
						ResourceRecords: nsRRs,
					},
				},
			},
		},
	})
	if err != nil {
		return zoneID, fmt.Errorf("zone exists but NS delegation failed: %w", err)
	}

	fmt.Printf("  NS delegation added to %s zone in management account\n", sandboxDomain)
	return zoneID, nil
}

// findHostedZone looks for a hosted zone by name. Returns zone ID or "" if not found.
func findHostedZone(ctx context.Context, client *route53.Client, domain string) (string, error) {
	// Ensure trailing dot for Route53 API
	if !strings.HasSuffix(domain, ".") {
		domain += "."
	}
	out, err := client.ListHostedZonesByName(ctx, &route53.ListHostedZonesByNameInput{
		DNSName:  aws.String(domain),
		MaxItems: aws.Int32(1),
	})
	if err != nil {
		return "", err
	}
	for _, zone := range out.HostedZones {
		if aws.ToString(zone.Name) == domain {
			return strings.TrimPrefix(aws.ToString(zone.Id), "/hostedzone/"), nil
		}
	}
	return "", nil
}

// persistKMConfigFields reads km-config.yaml, merges the given top-level fields
// into it, and writes it back. Existing values for the listed keys are
// overwritten; other keys are preserved. No-op when updates is empty.
func persistKMConfigFields(updates map[string]string) error {
	if len(updates) == 0 {
		return nil
	}
	configPath := filepath.Join(findRepoRoot(), "km-config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}

	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		raw = make(map[string]interface{})
	}
	for k, v := range updates {
		raw[k] = v
	}

	newData, err := yaml.Marshal(raw)
	if err != nil {
		return err
	}

	header := "# km-config.yaml — generated by km configure\n# Add this file to .gitignore\n\n"
	return os.WriteFile(configPath, append([]byte(header), newData...), 0600)
}

// persistRoute53ZoneID writes the zone ID back to km-config.yaml.
func persistRoute53ZoneID(zoneID string) error {
	return persistKMConfigFields(map[string]string{"route53_zone_id": zoneID})
}

// forceLambdaColdStart updates the create-handler Lambda's environment to
// force a cold start on the next invocation. The Lambda caches the toolchain
// via sync.Once per container — updating the environment invalidates the
// container and triggers a fresh toolchain download.
//
// resourcePrefix is the km-config.yaml resource_prefix (e.g. "km", "kph") so
// the function name matches the prefix-namespaced Lambda created by terragrunt.
func forceLambdaColdStart(ctx context.Context, awsCfg aws.Config, resourcePrefix string) error {
	return ForceCreateHandlerColdStartWith(ctx, lambda.NewFromConfig(awsCfg), resourcePrefix+"-create-handler")
}

// ForceCreateHandlerColdStartWith updates the create-handler Lambda's
// environment using the supplied client and functionName, forcing a new
// execution environment so the next invocation re-downloads the toolchain.
// Exported for unit testing; production code should call forceLambdaColdStart.
// functionName should be cfg.GetResourcePrefix() + "-create-handler".
func ForceCreateHandlerColdStartWith(ctx context.Context, client lambdaConfigUpdater, functionName string) error {
	return upsertLambdaEnvVar(ctx, client, functionName, "TOOLCHAIN_VERSION", version.String())
}

// lambdaConfigUpdater is a narrow interface over the Lambda SDK client used by
// the cold-start helpers — exists solely to enable unit-test mocking without a
// real AWS connection. Includes Get because UpdateFunctionConfiguration replaces
// (does not merge) the Environment.Variables map, so we must fetch the current
// set before writing.
type lambdaConfigUpdater interface {
	GetFunctionConfiguration(ctx context.Context, input *lambda.GetFunctionConfigurationInput, optFns ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
	UpdateFunctionConfiguration(ctx context.Context, input *lambda.UpdateFunctionConfigurationInput, optFns ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error)
}

// upsertLambdaEnvVar fetches the Lambda's current Environment.Variables, sets
// key=value (overwriting if already present), and writes the merged map back.
// UpdateFunctionConfiguration REPLACES Environment.Variables on the AWS side,
// so a naive update wipes every var terragrunt set (KM_SLACK_THREADS_TABLE,
// KM_RESOURCE_PREFIX, etc.) and leaves the Lambda crashing with os.Exit(1) on
// next cold start. This helper preserves the rest of the env.
func upsertLambdaEnvVar(ctx context.Context, client lambdaConfigUpdater, functionName, key, value string) error {
	cfg, err := client.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{
		FunctionName: aws.String(functionName),
	})
	if err != nil {
		return fmt.Errorf("get %s configuration: %w", functionName, err)
	}
	vars := map[string]string{}
	if cfg.Environment != nil {
		for k, v := range cfg.Environment.Variables {
			vars[k] = v
		}
	}
	vars[key] = value
	_, err = client.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(functionName),
		Environment:  &lambdatypes.Environment{Variables: vars},
	})
	return err
}

// ForceSlackBridgeColdStartWith updates the Slack bridge Lambda's environment
// using the supplied client and functionName, forcing a new execution environment
// and invalidating the in-process SSMBotTokenFetcher cache (15-min TTL).
// Exported for unit testing; production code should call forceSlackBridgeColdStart.
// functionName should be cfg.GetResourcePrefix() + "-slack-bridge".
func ForceSlackBridgeColdStartWith(ctx context.Context, client lambdaConfigUpdater, functionName string) error {
	return upsertLambdaEnvVar(ctx, client, functionName, "TOKEN_ROTATION_TS", fmt.Sprintf("%d", time.Now().Unix()))
}

// forceSlackBridgeColdStart updates the km-slack-bridge Lambda's environment
// to force a new execution environment, invalidating the in-process
// SSMBotTokenFetcher cache (15-min TTL). Used by km slack rotate-token to
// make a newly-persisted bot token effective immediately rather than waiting
// for the cache TTL to expire.
//
// Distinct from forceLambdaColdStart (which targets km-create-handler with
// TOOLCHAIN_VERSION) — uses TOKEN_ROTATION_TS to keep the namespaces clean.
func forceSlackBridgeColdStart(ctx context.Context, awsCfgParam aws.Config, resourcePrefix string) error {
	return ForceSlackBridgeColdStartWith(ctx, lambda.NewFromConfig(awsCfgParam), resourcePrefix+"-slack-bridge")
}
