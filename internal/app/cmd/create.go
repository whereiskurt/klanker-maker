package cmd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	dynamodbpkg "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ec2svc "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	iampkg "github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	sqsvc "github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/goccy/go-yaml"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"github.com/whereiskurt/klanker-maker/internal/app/config"
	awspkg "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/capacity"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
	githubpkg "github.com/whereiskurt/klanker-maker/pkg/github"
	"github.com/whereiskurt/klanker-maker/pkg/localnumber"
	"github.com/whereiskurt/klanker-maker/pkg/profile"
	"github.com/whereiskurt/klanker-maker/pkg/quota"
	slack "github.com/whereiskurt/klanker-maker/pkg/slack"
	"github.com/whereiskurt/klanker-maker/pkg/sshkey"
	"github.com/whereiskurt/klanker-maker/pkg/terragrunt"
)

// ErrGitHubNotConfigured is returned by generateAndStoreGitHubToken when the
// GitHub App SSM parameters are not found. Callers convert this to a clean
// "skipped (not configured)" log message rather than showing a stack trace.
var ErrGitHubNotConfigured = errors.New("GitHub App not configured in SSM — run 'km configure github' first")

// sweepDecision returns (retry, failFast) for the km create AZ-sweep loop.
//
//   - retry=true, failFast=false: iterate-class error (ICE/SpotPrice/SpotLimit/WaiterTimeout)
//     and more AZ attempts remain — caller should rotate AZ and continue.
//   - retry=false, failFast=true: non-retriable error class (Quota/Auth/Invalid) — caller
//     should abort immediately without burning further AZ attempts.
//   - retry=false, failFast=false: iterate-class exhausted (last AZ) or ClassUnknown — caller
//     should print a summary message and return an error.
func sweepDecision(class capacity.ErrorClass, attempt, maxAttempts int) (retry bool, failFast bool) {
	switch {
	case class.ShouldIterate() && attempt < maxAttempts-1:
		return true, false
	case class == capacity.ClassQuota || class == capacity.ClassAuth || class == capacity.ClassInvalid:
		return false, true
	default:
		return false, false
	}
}

// bestEffortRecordCapacity writes a capacity outcome to the store after a
// terragrunt apply attempt. It is invoked from the AZ sweep loop on both the
// success and ICE-class failure branches. The write is best-effort: on error
// the function logs a warning and returns without propagating the error, so a
// DDB outage or permission gap never blocks a create.
//
// If store is nil (docker substrate or ranking skipped), it is a no-op.
// Only ClassSuccess triggers RecordSuccess; only ClassICE triggers RecordICE;
// all other classes (SpotPrice, Quota, Auth, Unknown …) are ignored.
func bestEffortRecordCapacity(ctx context.Context, store capacity.CapacityStore, instanceType, az string, class capacity.ErrorClass, success bool) {
	if store == nil {
		return
	}
	// Use a short deadline so a slow DDB call never delays the create result.
	bCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if success {
		if err := store.RecordSuccess(bCtx, instanceType, az); err != nil {
			log.Warn().Err(err).Str("instanceType", instanceType).Str("az", az).
				Msg("capacity: RecordSuccess failed (best-effort, ignored)")
		}
		return
	}
	if class == capacity.ClassICE {
		if err := store.RecordICE(bCtx, instanceType, az); err != nil {
			log.Warn().Err(err).Str("instanceType", instanceType).Str("az", az).
				Msg("capacity: RecordICE failed (best-effort, ignored)")
		}
	}
}

// checkPrivateSubnetGuard fails a create fast when the profile requests
// private-subnet placement but the install has no NAT gateways. Pure —
// takes only the profile bool and the NAT-gateway-ID slice
// from network outputs, so it is table-testable without an AWS session
// (Phase 125, REQ-125-PLUMB). Mirrors the mountEFS guard's shape: name the
// exact km-config.yaml key and the command that fixes it.
func checkPrivateSubnetGuard(wantsPrivate bool, natGatewayIDs []string) error {
	if !wantsPrivate {
		return nil
	}
	// Phase 125 live-UAT finding: this originally tested len(privateSubnets) > 0,
	// which is ALWAYS true — the private subnets exist unconditionally and remain
	// as routeless islands when network.nat_gateway is false (that is precisely
	// what makes the toggle reversible). The guard could therefore never fire, and
	// `km create` happily provisioned priv-e8e27350 into a private subnet whose
	// route table had no default route: no egress, not even reachable by SSM, and
	// so completely unmanageable.
	//
	// NAT gateway IDs are the correct signal — they are empty exactly when the
	// install has no egress path for private subnets.
	if len(natGatewayIDs) > 0 {
		return nil
	}
	return fmt.Errorf("profile requests spec.network.privateSubnet but this install has no NAT gateway — " +
		"set network.nat_gateway: true in km-config.yaml and run 'km init --dry-run=false' first")
}

// resolveSandboxSubnets is the SINGLE placement-resolution point (Phase 125,
// REQ-125-PLUMB): it decides, once, which subnet list a sandbox's ENI lands
// in — privateSubnets when the profile asks for private placement,
// publicSubnets otherwise. Every downstream consumer (the Phase 124 AZ sweep,
// the budget.go recompile path) must read the result of this call rather than
// re-deciding placement itself, so the decision can never be forked or made
// twice with different answers. Pure — no AWS session needed to test it.
func resolveSandboxSubnets(wantsPrivate bool, publicSubnets, privateSubnets []string) []string {
	if wantsPrivate {
		return privateSubnets
	}
	return publicSubnets
}

// natServedAZs derives the subset of availabilityZones that have a NAT gateway,
// for RankAZs' natAZs parameter (Phase 125). The network module builds
// nat_gateway_ids and availability_zones from the SAME index space (one NAT
// gateway per AZ, in AZ order) — index i of natGatewayIDs is the NAT gateway
// (or empty string) for availabilityZones[i]. That index-pairing assumption is
// the whole correctness argument for this function: if the two slices were
// ever built independently, or in a different order, this derivation would
// silently pair the wrong AZ with the wrong NAT gateway.
//
// Always returns a non-nil slice (possibly empty) — the caller only invokes
// this for private sandboxes, and RankAZs treats a non-nil-but-empty natAZs
// as "private placement requested, but no AZ has NAT" rather than "no filter".
func natServedAZs(availabilityZones, natGatewayIDs []string) []string {
	served := make([]string, 0, len(availabilityZones))
	for i, az := range availabilityZones {
		if i < len(natGatewayIDs) && natGatewayIDs[i] != "" {
			served = append(served, az)
		}
	}
	return served
}

// assertLaunchAccountEmitted fails closed when a launch account was resolved for
// this create but the compiled service.hcl does not actually carry the locals the
// sandbox terragrunt template needs to build its cross-account provider.
//
// This exists because the dormancy mechanism is structurally FAIL-OPEN. The
// template reads:
//
//	launch_account    = try(local.svc_config.locals.launch_account, "")
//	assume_role_block = local.launch_account != "" ? "...assume_role..." : ""
//
// `try(..., "")` cannot distinguish "no launch account was requested" from "a
// launch account was requested but went missing somewhere in the pipeline". Both
// evaluate to the empty string, and the empty string means *use the home
// account's credentials*. For a feature whose entire purpose is placing a
// $10/hr GPU instance in one specific account, silently building it in the wrong
// account is worse than any error — it looks like success, and the operator only
// discovers it by auditing resources by hand.
//
// Live UAT (sb-8d5820ce) hit exactly this: `--launch-account` was dropped from the
// uploaded profile, the Lambda re-compiled without it, and every resource landed
// in the home account while `km create` and `km destroy` both reported success.
//
// Both create paths call this, so the create-handler Lambda — which runs
// `km create` internally — inherits the same guard.
func assertLaunchAccountEmitted(serviceHCL string, target *LaunchTarget) error {
	if target == nil || target.LinkName == "" {
		return nil
	}
	want := fmt.Sprintf("launch_account       = %q", target.LinkName)
	if strings.Contains(serviceHCL, want) {
		return nil
	}
	// Accept any whitespace alignment the emitter might use.
	if regexp.MustCompile(`launch_account\s*=\s*"` + regexp.QuoteMeta(target.LinkName) + `"`).MatchString(serviceHCL) {
		return nil
	}
	return fmt.Errorf(
		"internal error: launch account %q was resolved for this sandbox but the compiled "+
			"service.hcl does not declare it — refusing to continue.\n\n"+
			"Continuing would build this sandbox in the HOME account instead of %s, because the "+
			"sandbox terragrunt template treats a missing launch_account local as \"no cross-account "+
			"launch requested\" and falls back to home credentials.\n\n"+
			"This is a bug in km, not a misconfiguration. Please report it with the profile used.",
		target.LinkName, target.AccountID)
}

// applyLaunchAccountNetwork overwrites the placement-relevant fields of a
// compiler.NetworkConfig from a resolved LaunchTarget: subnets (both the public
// list and the resolved sandbox-subnet list — a linked account's subnets are
// always public, T-126-33), availability zones, and the three service.hcl
// launch-account locals plan 02 wired in. Shared by runCreate and
// runCreateRemote so the link-to-network mapping cannot drift between the two
// call sites (T-126-31: an unwired remote path would silently launch into the
// home account with a link-shaped profile).
func applyLaunchAccountNetwork(network *compiler.NetworkConfig, target *LaunchTarget) {
	network.VPCID = target.VPCID
	network.PublicSubnets = target.SubnetIDs
	network.SandboxSubnets = target.SubnetIDs
	network.AvailabilityZones = target.AvailabilityZones
	network.LaunchAccount = target.LinkName
	network.LauncherRoleARN = target.LauncherRoleARN
	network.LauncherExternalID = target.ExternalID
	// Reuse the linked account's pre-provisioned security group and instance
	// profile instead of creating per-sandbox ones. Not an optimisation — the
	// launcher role holds neither ec2:CreateSecurityGroup nor iam:CreateRole, so
	// creating them is unauthorised and the apply fails outright.
	network.ExistingSecurityGroupID = target.SecurityGroupID
	network.ExistingInstanceProfile = instanceProfileNameFromRoleARN(target.BoxRoleARN)
}

// instanceProfileNameFromRoleARN derives the box instance-profile name from the
// box role ARN. infra/modules/gpu-launcher-account names the two identically
// ("${resource_prefix}-gpu-box"), so the profile name is the role ARN's final
// path segment — which avoids threading a fourth field through the link record,
// the handoff fragment, `km account register` and km-config.yaml just to carry a
// value that is already determined.
//
// Returns "" for an empty or malformed ARN, which leaves the ec2spot module
// creating its own profile — the pre-126 behaviour, and the safe direction to
// fail for a same-account sandbox.
func instanceProfileNameFromRoleARN(roleARN string) string {
	if roleARN == "" {
		return ""
	}
	idx := strings.LastIndex(roleARN, "/")
	if idx < 0 || idx == len(roleARN)-1 {
		return ""
	}
	return roleARN[idx+1:]
}

// ec2SubnetDescriber is the minimal EC2 interface hydrateLaunchAccountVPCID
// needs. Narrowed for testability (a stub in tests, *ec2svc.Client in
// production), following this package's established narrow-interface
// convention (see doctor.go's EC2DescribeAPI).
type ec2SubnetDescriber interface {
	DescribeSubnets(ctx context.Context, params *ec2svc.DescribeSubnetsInput, optFns ...func(*ec2svc.Options)) (*ec2svc.DescribeSubnetsOutput, error)
}

// resolveLaunchTargetVPCID looks up the VPC id that owns a link's first subnet.
// The launch_accounts link record carries subnet ids but no VPC id (config
// schema doesn't have one, and neither does any output of the
// gpu-launcher-account enrollment module) — without resolving it here,
// infra/modules/ec2spot/v1.3.0 receives an empty vpc_id, self-provisions a
// brand-new, disconnected VPC (its create_vpc = vpc_id == "" branch), and then
// tries to place the instance's ENI into a subnet from a DIFFERENT vpc (the
// link's real one) — AWS rejects that at apply time ("subnet belongs to a
// different network"). All of a link's subnets are provisioned together by
// the same enrollment run, so the first subnet's VPC is authoritative for all
// of them.
func resolveLaunchTargetVPCID(ctx context.Context, client ec2SubnetDescriber, target *LaunchTarget) (string, error) {
	if len(target.SubnetIDs) == 0 {
		return "", fmt.Errorf("launch_accounts.%s has no subnet_ids to resolve a VPC from", target.LinkName)
	}
	out, err := client.DescribeSubnets(ctx, &ec2svc.DescribeSubnetsInput{
		SubnetIds: []string{target.SubnetIDs[0]},
	})
	if err != nil {
		return "", fmt.Errorf("describe subnet %s for launch_accounts.%s: %w", target.SubnetIDs[0], target.LinkName, err)
	}
	if len(out.Subnets) == 0 || out.Subnets[0].VpcId == nil || *out.Subnets[0].VpcId == "" {
		return "", fmt.Errorf("subnet %s for launch_accounts.%s has no VPC id in the DescribeSubnets response", target.SubnetIDs[0], target.LinkName)
	}
	return *out.Subnets[0].VpcId, nil
}

// hydrateLaunchAccountVPCID resolves and sets target.VPCID in place, using the
// launcher-role-assumed config (via buildCapacityAWSConfig — same fail-closed
// contract, T-126-29: never falls back to a home-account lookup). A no-op for
// a home create (target == nil). Called once per create, right after
// ResolveLaunchTarget, in both runCreate and runCreateRemote.
func hydrateLaunchAccountVPCID(ctx context.Context, base aws.Config, target *LaunchTarget) error {
	if target == nil {
		return nil
	}
	assumedCfg, err := buildCapacityAWSConfig(ctx, base, target)
	if err != nil {
		return err
	}
	vpcID, err := resolveLaunchTargetVPCID(ctx, ec2svc.NewFromConfig(assumedCfg, func(o *ec2svc.Options) { o.Region = target.Region }), target)
	if err != nil {
		return fmt.Errorf("resolve VPC id for launch_accounts.%s: %w", target.LinkName, err)
	}
	target.VPCID = vpcID
	return nil
}

// resolveLaunchRegion returns the effective region for a create — the linked
// target's region when a target is in effect, the profile's own region
// otherwise — plus a non-empty warning string when a linked launch overrides a
// conflicting profile region (empty warning = nothing to report). Pure and
// table-testable: the account carries its region (this plan's "Decisions
// recorded"), so a conflict is a warning, never an error.
func resolveLaunchRegion(profileRegion string, target *LaunchTarget) (region string, warning string) {
	if target == nil {
		return profileRegion, ""
	}
	if profileRegion != "" && profileRegion != target.Region {
		warning = fmt.Sprintf(
			"profile region %q differs from launch_accounts.%s's region %q — the account carries its region; using %q",
			profileRegion, target.LinkName, target.Region, target.Region,
		)
	}
	return target.Region, warning
}

// launchAccountCapacityNamespace returns the DynamoCapacityStore account
// namespace for a resolved launch target: "" (home, unnamespaced) when target
// is nil, the linked account id otherwise. Extracted so the home-account-stays-
// empty invariant (pkg/capacity.DynamoCapacityStore's doc comment) is
// table-testable without an AWS session.
func launchAccountCapacityNamespace(target *LaunchTarget) string {
	if target == nil {
		return ""
	}
	return target.AccountID
}

// resolveLaunchNATServedAZs returns the NAT-served-AZ filter for capacity.RankAZs:
// always nil for a linked launch (T-126-33 — the linked account's network has no
// NAT gateway concept at all, so a filter derived from it would drop every
// zone), otherwise the Phase 125 home-account behavior unchanged.
func resolveLaunchNATServedAZs(target *LaunchTarget, wantsPrivate bool, availabilityZones, natGatewayIDs []string) []string {
	if target != nil {
		return nil
	}
	if !wantsPrivate {
		return nil
	}
	return natServedAZs(availabilityZones, natGatewayIDs)
}

// buildCapacityAWSConfig returns the AWS config the capacity gate's EC2-offerings
// and Service-Quotas clients are built from: base unchanged for a home launch
// (target == nil), or the launcher-role-assumed config for a linked one.
//
// FAIL-CLOSED (T-126-29, the single most dangerous silent-wrong-answer in this
// phase): on an assume-role failure this returns a non-nil error and a zero
// aws.Config — there is deliberately no fallback branch that continues with
// base/home credentials. A caller that ignores the error and uses the returned
// config anyway would silently report the home account's quota under the
// linked account's name.
func buildCapacityAWSConfig(ctx context.Context, base aws.Config, target *LaunchTarget) (aws.Config, error) {
	if target == nil {
		return base, nil
	}
	assumedCfg, err := awspkg.AssumeRoleConfig(ctx, base, target.LauncherRoleARN, target.ExternalID, target.Region)
	if err != nil {
		return aws.Config{}, fmt.Errorf(
			"assume launcher role %s for launch_accounts.%s: %w — run `km doctor` to check the link",
			target.LauncherRoleARN, target.LinkName, err,
		)
	}
	return assumedCfg, nil
}

// networkPlacementLabel returns the exact "private"/"public" literal that
// SandboxMetadata.NetworkPlacement, the km init NAT-disable guard
// (natDisableGuard), and the km doctor checks (Plan 07) all compare against.
func networkPlacementLabel(wantsPrivate bool) string {
	if wantsPrivate {
		return "private"
	}
	return "public"
}

// ErrAmbiguousInstallation is returned by resolveInstallationID when allowedRepos
// contains only wildcards (or bare repos) AND multiple per-owner installation
// parameters exist under /km/config/github/installations/. Without a concrete
// owner to disambiguate and with multiple installations on file, the function
// cannot pick one safely. Candidates lists the owner names (the trailing path
// segment of each /km/config/github/installations/<owner> parameter), sorted.
//
// Callers should use errors.As(err, &target) where target is *ErrAmbiguousInstallation
// to recover the candidate list and present a remediation hint.
type ErrAmbiguousInstallation struct {
	Candidates []string
}

func (e *ErrAmbiguousInstallation) Error() string {
	example := ""
	if len(e.Candidates) > 0 {
		example = e.Candidates[0]
	}
	return fmt.Sprintf(
		"ambiguous GitHub App installation: found %d candidates (%s); "+
			"either set /km/config/github/installation-id to disambiguate, "+
			"or add an owner-prefixed entry like %q to spec.sourceAccess.github.allowedRepos",
		len(e.Candidates), strings.Join(e.Candidates, ", "), example+"/*")
}

// SSMGetPutAPI is a narrow interface covering the SSM operations used by
// generateAndStoreGitHubToken and resolveInstallationID. *ssm.Client satisfies
// this interface. GetParametersByPath is used by resolveInstallationID to
// enumerate /km/config/github/installations/ when no concrete owner can be
// extracted from allowedRepos (e.g. wildcard-only).
type SSMGetPutAPI interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	PutParameter(ctx context.Context, params *ssm.PutParameterInput, optFns ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
	GetParametersByPath(ctx context.Context, params *ssm.GetParametersByPathInput, optFns ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error)
}

// NewCreateCmd creates the "km create" subcommand.
// Usage: km create <profile.yaml> [--on-demand] [--aws-profile <name>]
//
// Command flow:
//  1. Parse and validate the profile (fail early on invalid input)
//  2. Validate AWS credentials (fail early before any provisioning)
//  3. Compile the profile into Terragrunt artifacts
//  4. Create and populate the sandbox directory
//  5. Run terragrunt apply (streams output in real time)
//  6. On failure: attempt sandbox dir cleanup
//
// Security notes:
//   - NETW-05 (IMDSv2): enforced at the Terraform module level via
//     http_tokens = "required" in the ec2spot module. No create command code needed.
//   - NETW-07 (SOPS): decryption happens at provision time via site.hcl's
//     run_cmd("sops", "--decrypt", ...) pattern. SSM parameter ARNs are written
//     into tfvars by the compiler; user-data decrypts at boot using the instance
//     IAM role. No SOPS handling needed in the create command.
func NewCreateCmd(cfg *config.Config) *cobra.Command {
	var onDemand bool
	var noBedrock bool
	var awsProfile string
	var verbose bool
	var remote bool
	var local bool
	var sandboxIDOverride string
	var aliasOverride string
	var substrateOverride string
	var dockerShortcut bool
	var ttlOverride string
	var idleOverride string
	var computeBudgetOverride float64
	var aiBudgetOverride float64
	// Phase 86: prompt queue flags
	var prompts []string
	var wait bool
	// Phase 124: --wait-for-capacity outer backoff (operator-only; never forwarded to Lambda subprocess)
	var waitForCapacity string
	// Phase 126: --launch-account overrides spec.runtime.launchAccount. An
	// explicitly empty value ("--launch-account=") forces the home account even
	// when the profile names a link — see ResolveLaunchTarget.
	var launchAccountFlag string

	cmd := &cobra.Command{
		Use:   "create <profile.yaml> [alias]",
		Short: "Provision a new sandbox from a profile",
		Long:  helpText("create"),
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Positional disambiguation: with two positionals the profile is the
			// one ending in .yaml/.yml and the other is the alias, in either
			// order. The one-positional form plus --alias is unchanged.
			profilePath, resolvedAlias, argErr := resolveCreateArgs(args, aliasOverride)
			if argErr != nil {
				return argErr
			}
			aliasOverride = resolvedAlias

			if awsProfile == "" && os.Getenv("KM_REMOTE_CREATE") == "" {
				awsProfile = "klanker-terraform"
			}

			// --docker is a shortcut for --substrate=docker
			if dockerShortcut {
				substrateOverride = "docker"
			}

			// Phase 124: validate --wait-for-capacity duration early (before any I/O).
			// NoOptDefVal means bare --wait-for-capacity uses "30m"; =Nm parses the override.
			// --wait-for-capacity is operator-only and never forwarded to the Lambda subprocess.
			if waitForCapacity != "" {
				if _, durErr := time.ParseDuration(waitForCapacity); durErr != nil {
					return fmt.Errorf("--wait-for-capacity: invalid duration %q: %w", waitForCapacity, durErr)
				}
			}

			// Phase 86 PQ-03: queue requires systemd → EC2 substrate only.
			// Fail before any AWS call so operators get a clear error immediately.
			if len(prompts) > 0 {
				isDocker := dockerShortcut || substrateOverride == "docker"
				if isDocker {
					return fmt.Errorf("--prompt requires EC2 substrate (systemd-backed runner); queue requires EC2")
				}
			}

			// Phase 86 PQ-02: resolve @file / @@ escapes operator-side before any
			// SSM or AWS interaction. A missing file surfaces here, not inside Lambda.
			resolvedPrompts, resolveErr := resolvePrompts(prompts)
			if resolveErr != nil {
				return resolveErr
			}

			// wait is passed through to doStep16PromptPush below (Plan 86-04).

			// Phase 126: nil means "flag not supplied" (defer to the profile);
			// Changed("launch-account") distinguishes that from an explicitly empty
			// override, which forces the home account (see ResolveLaunchTarget).
			var launchAccountOverride *string
			if cmd.Flags().Changed("launch-account") {
				launchAccountOverride = &launchAccountFlag
			}

			// Auto-detect remote vs local based on substrate.
			// EC2/ECS default to --remote (no local terraform needed).
			// Docker defaults to --local (runs on operator's machine).
			// Explicit --remote or --local flags override the auto-detection.
			useRemote := remote
			if !remote && !local {
				// If running inside the create-handler Lambda, always use local
				// (the Lambda IS the remote — going remote again would recurse).
				if os.Getenv("KM_REMOTE_CREATE") != "" {
					useRemote = false
				} else {
					// Neither flag explicitly set — auto-detect from profile substrate
					sub := substrateOverride
					if sub == "" {
						data, readErr := os.ReadFile(profilePath)
						if readErr == nil {
							p, parseErr := profile.Parse(data)
							if parseErr == nil {
								sub = string(p.Spec.Runtime.Substrate)
							}
						}
					}
					if sub == "" || sub == "ec2" || sub == "ecs" {
						useRemote = true // EC2/ECS default to remote
					}
				}
			}

			if useRemote {
				// Step 1–15 run inside the Lambda via runCreateRemote.
				// Step 16 (prompt queue push) runs OPERATOR-side after Lambda
				// returns — RESEARCH.md Pitfall #1: Lambda is untouched.
				sandboxID, remoteErr := runCreateRemote(cfg, profilePath, onDemand, noBedrock, awsProfile, aliasOverride, ttlOverride, idleOverride, computeBudgetOverride, aiBudgetOverride, launchAccountOverride)
				if remoteErr != nil {
					return remoteErr
				}
				// Phase 86 Step 16: operator-side prompt queue push.
				// *ExitCodeError from doStep16PromptPush flows up through RunE's
				// error return; the outermost Execute() boundary detects it via
				// errors.As and calls os.Exit(exitErr.Code) after all defers run.
				if len(resolvedPrompts) > 0 {
					if err := doStep16PromptPush(cmd.Context(), cfg, sandboxID, resolvedPrompts, noBedrock, awsProfile, wait); err != nil {
						return err // typed error flows up unchanged
					}
				}
				return nil
			}

			// Local path: runCreate handles Steps 1–15. Step 16 runs after it returns.
			if err := runCreate(cfg, profilePath, onDemand, noBedrock, awsProfile, verbose, sandboxIDOverride, aliasOverride, substrateOverride, ttlOverride, idleOverride, computeBudgetOverride, aiBudgetOverride, waitForCapacity, launchAccountOverride); err != nil {
				return err
			}
			// Phase 86 Step 16: operator-side prompt queue push (local path).
			// sandboxIDOverride is the ID that runCreate used (passed in via --sandbox-id).
			// For non-Lambda local creates, the sandbox ID is derived inside runCreate;
			// Step 16 is called via the remote path above in normal usage. The local path
			// only runs inside the Lambda (KM_REMOTE_CREATE=true) or via --local flag.
			// In the Lambda case, prompts are empty (prompts were pushed from operator-side).
			// Via --local for testing, doStep16PromptPush is a no-op when prompts empty.
			if len(resolvedPrompts) > 0 && sandboxIDOverride != "" {
				if err := doStep16PromptPush(cmd.Context(), cfg, sandboxIDOverride, resolvedPrompts, noBedrock, awsProfile, wait); err != nil {
					return err // typed error flows up unchanged
				}
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&onDemand, "on-demand", false,
		"Override spot: true in the profile — use on-demand instances instead")
	cmd.Flags().StringVar(&awsProfile, "aws-profile", "klanker-terraform",
		"AWS CLI profile to use")
	cmd.Flags().BoolVar(&verbose, "verbose", false,
		"Show full terragrunt/terraform output")
	cmd.Flags().BoolVar(&remote, "remote", false,
		"Force remote create via Lambda (default for EC2/ECS substrates)")
	cmd.Flags().BoolVar(&local, "local", false,
		"Force local create with terragrunt (default for Docker substrate)")
	cmd.Flags().StringVar(&sandboxIDOverride, "sandbox-id", "",
		"Use a specific sandbox ID instead of generating one (used by create-handler Lambda)")
	cmd.Flags().MarkHidden("sandbox-id")
	cmd.Flags().StringVar(&aliasOverride, "alias", "",
		"Human-friendly alias for the sandbox (e.g. orc, wrkr). Overrides profile metadata.alias template.")
	cmd.Flags().StringVar(&substrateOverride, "substrate", "",
		"Override profile substrate (ec2, ecs, docker)")
	cmd.Flags().BoolVar(&noBedrock, "no-bedrock", false,
		"Disable Bedrock access — removes IAM permissions and Bedrock env vars")
	cmd.Flags().BoolVar(&dockerShortcut, "docker", false,
		"Shortcut for --substrate=docker")
	cmd.Flags().StringVar(&ttlOverride, "ttl", "",
		"Override spec.lifecycle.ttl (e.g. 3h, 30m). Use 0 to disable auto-destroy.")
	cmd.Flags().StringVar(&idleOverride, "idle", "",
		"Override spec.lifecycle.idleTimeout (e.g. 30m, 2h).")
	cmd.Flags().Float64Var(&computeBudgetOverride, "compute", 0,
		"Override spec.budget.compute.maxSpendUSD (e.g. 2.00)")
	cmd.Flags().Float64Var(&aiBudgetOverride, "ai", 0,
		"Override spec.budget.ai.maxSpendUSD (e.g. 10.00)")
	// Phase 86: prompt queue flags
	cmd.Flags().StringArrayVar(&prompts, "prompt", nil,
		"Queue a prompt (repeatable). @file reads from file UTF-8; @@x escapes literal @x. Requires EC2 substrate.")
	cmd.Flags().BoolVar(&wait, "wait", false,
		"Block km create until the queue drains. Exit code propagates from the first failing prompt (0 = all done).")
	// Phase 124: --wait-for-capacity outer backoff.
	// Bare --wait-for-capacity => 30m; --wait-for-capacity=15m overrides; absent => disabled.
	// Re-sweeps all AZs every ~5 min until the deadline elapses or a non-iterate failure occurs.
	// NEVER forwarded to the cold-create Lambda km create subprocess (operator-only).
	cmd.Flags().StringVar(&waitForCapacity, "wait-for-capacity", "",
		"Re-sweep all AZs on a backoff until capacity is available or the deadline elapses (e.g. --wait-for-capacity=30m). "+
			"Bare --wait-for-capacity uses the default 30m. Iterate-class errors retry; fail-fast errors (quota/auth/invalid) exit immediately.")
	cmd.Flag("wait-for-capacity").NoOptDefVal = "30m"
	// Phase 126: --launch-account overrides spec.runtime.launchAccount for this
	// create. An explicitly empty value ("--launch-account=") forces the home
	// account even when the profile names a link.
	cmd.Flags().StringVar(&launchAccountFlag, "launch-account", "",
		"Override spec.runtime.launchAccount — launch into this registered launch_accounts link instead. "+
			"An explicitly empty value forces the home account even when the profile names a link.")

	return cmd
}

// S3Putter is a minimal interface for S3 PutObject, used by uploadSopsBundleIfPresent.
// Satisfied by *s3.Client (the real client) and by fake structs in tests.
type S3Putter interface {
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// uploadSopsBundleIfPresent uploads the SOPS-encrypted bundle from the profile's
// Spec.Secrets.SopsFile (resolved relative to profilePath) to S3 at:
//
//	s3://{artifactBucket}/sandboxes/{sandboxID}/secrets.enc.yaml
//
// It is a no-op when p is nil, Spec.Secrets is nil, or SopsFile is empty.
// Pre-flight validates the bundle (profile.ValidateSopsBundleFile) before any S3 call.
// Phase 89 SOPS-11-COMPILER-UPLOAD.
func uploadSopsBundleIfPresent(ctx context.Context, s3c S3Putter, artifactBucket, sandboxID, profilePath string, p *profile.SandboxProfile) error {
	if p == nil || p.Spec.Secrets == nil || p.Spec.Secrets.SopsFile == "" {
		return nil
	}
	// Absolute paths are used by the create-handler Lambda after patchProfileForSops
	// rewrites a relative operator-side path to /tmp/{sandbox-id}-secrets.enc.yaml.
	// Without this guard, filepath.Join("/tmp", "/tmp/x") returns "/tmp/tmp/x".
	bundlePath := p.Spec.Secrets.SopsFile
	if !filepath.IsAbs(bundlePath) {
		bundlePath = filepath.Join(filepath.Dir(profilePath), bundlePath)
	}
	if err := profile.ValidateSopsBundleFile(bundlePath); err != nil {
		return fmt.Errorf("sops bundle pre-flight: %w", err)
	}
	bundleBytes, err := os.ReadFile(bundlePath)
	if err != nil {
		return fmt.Errorf("read sops bundle %s: %w", bundlePath, err)
	}
	if _, err := s3c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(artifactBucket),
		Key:         aws.String(fmt.Sprintf("sandboxes/%s/secrets.enc.yaml", sandboxID)),
		Body:        bytes.NewReader(bundleBytes),
		ContentType: aws.String("application/x-yaml"),
	}); err != nil {
		return fmt.Errorf("upload sops bundle: %w", err)
	}
	fmt.Fprintf(os.Stderr, "  ✓ SOPS bundle uploaded to s3://%s/sandboxes/%s/secrets.enc.yaml\n", artifactBucket, sandboxID)
	return nil
}

// runCreate executes the full create workflow.
func runCreate(cfg *config.Config, profilePath string, onDemand bool, noBedrock bool, awsProfile string, verbose bool, sandboxIDOverride string, aliasOverride string, substrateOverride string, ttlOverride string, idleOverride string, computeBudgetOverride float64, aiBudgetOverride float64, waitForCapacity string, launchAccountOverride *string, clonedFromOverride ...string) error {
	createStart := time.Now()
	ctx := context.Background()

	// Suppress structured JSON log output when not verbose — user sees fmt.Printf step summaries instead.
	if !verbose {
		origLogger := log.Logger
		log.Logger = zerolog.New(io.Discard)
		defer func() { log.Logger = origLogger }()
	}

	// Step 1: Read profile file
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		return fmt.Errorf("cannot read profile %s: %w", profilePath, err)
	}

	// Step 2: Parse profile to check for extends field
	parsed, err := profile.Parse(raw)
	if err != nil {
		return fmt.Errorf("failed to parse profile %s: %w", profilePath, err)
	}

	// Step 3: Resolve inheritance chain if extends is present
	var resolvedProfile *profile.SandboxProfile
	if parsed.Extends.IsSet() {
		// Abstract fragments cannot be created — they are partial bases for inheritance only.
		if profile.IsAbstractFragment(raw) {
			return fmt.Errorf("cannot create a sandbox from an abstract fragment (metadata.abstract: true); use a concrete leaf profile that extends it")
		}

		log.Debug().Str("extends", strings.Join(parsed.Extends.List(), ",")).Msg("resolving full inheritance DAG")
		// Resolve the LEAF by name so the full multi-parent DAG is walked (Plan 03).
		// Derive leaf name: strip .yaml suffix from the base filename.
		leafName := profile.LeafName(profilePath)
		fileDir := filepath.Dir(profilePath)
		searchPaths := append([]string{fileDir}, cfg.ProfileSearchPaths...)
		resolvedProfile, err = profile.Resolve(leafName, searchPaths)
		if err != nil {
			return fmt.Errorf("failed to resolve extends %q: %w", strings.Join(parsed.Extends.List(), ","), err)
		}
		// Validate the fully-merged profile (not the raw partial child bytes).
		// Marshal the resolved struct to YAML and run the full Validate() pipeline
		// (schema + semantic) on the merged result. This correctly handles partial
		// child profiles that inherit required fields from their parents.
		mergedBytes, marshalErr := yaml.Marshal(resolvedProfile)
		if marshalErr != nil {
			return fmt.Errorf("failed to marshal resolved profile %s: %w", profilePath, marshalErr)
		}
		allErrs := profile.Validate(mergedBytes)
		if len(allErrs) > 0 {
			for _, e := range allErrs {
				fmt.Fprintf(os.Stderr, "ERROR: %s: %s\n", profilePath, e.Error())
			}
			return fmt.Errorf("profile %s failed validation", profilePath)
		}
	} else {
		// No extends — validate raw bytes and use parsed profile directly
		errs := profile.Validate(raw)
		if len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(os.Stderr, "ERROR: %s: %s\n", profilePath, e.Error())
			}
			return fmt.Errorf("profile %s failed validation", profilePath)
		}
		resolvedProfile = parsed
	}

	// Step 4: Generate sandbox ID (or use override from create-handler Lambda)
	sandboxID := sandboxIDOverride
	if sandboxID == "" {
		sandboxID = compiler.GenerateSandboxID(resolvedProfile.Metadata.Prefix)
	} else if !compiler.IsValidSandboxID(sandboxID) {
		return fmt.Errorf("invalid sandbox ID override %q: must match pattern [a-z][a-z0-9]{0,11}-[a-f0-9]{8}", sandboxID)
	}

	// Assign persistent local number for this sandbox (non-fatal if unavailable).
	lnState, lnErr := localnumber.Load()
	if lnErr != nil {
		log.Warn().Err(lnErr).Msg("could not load local sandbox numbers (non-fatal)")
		lnState = &localnumber.State{Next: 1, Map: map[string]int{}}
	}
	assignedNum := localnumber.Assign(lnState, sandboxID)
	if saveErr := localnumber.Save(lnState); saveErr != nil {
		log.Warn().Err(saveErr).Msg("could not save local sandbox numbers (non-fatal)")
	}

	substrate := resolvedProfile.Spec.Runtime.Substrate
	if substrateOverride != "" {
		substrate = substrateOverride
		resolvedProfile.Spec.Runtime.Substrate = substrateOverride
	}

	// Reject docker/ecs substrates when container images aren't being built.
	// Without ECR pushes, the local docker daemon (docker substrate) or ECS
	// task pull step (ecs substrate) would fail mid-create with a confusing
	// "image not found" error. Fail fast with a clear remediation.
	if (substrate == "docker" || substrate == "ecs") && !cfg.ShouldBuildContainerImages() {
		return fmt.Errorf("substrate %q requires container images, but container_substrates_enabled is false in km-config.yaml; "+
			"set container_substrates_enabled: true and re-run `km init` to push images to ECR", substrate)
	}

	spot := resolvedProfile.Spec.Runtime.Spot && !onDemand

	// substrateLabel differentiates ec2spot vs ec2demand for km list display.
	substrateLabel := string(substrate)
	if substrate == "ec2" {
		if spot {
			substrateLabel = "ec2spot"
		} else {
			substrateLabel = "ec2demand"
		}
	}

	// Apply --ttl and --idle overrides (after profile resolution, before compilation).
	if err := applyLifecycleOverrides(resolvedProfile, ttlOverride, idleOverride); err != nil {
		return err
	}

	// Apply --compute and --ai budget overrides.
	applyBudgetOverrides(resolvedProfile, computeBudgetOverride, aiBudgetOverride)

	// --no-bedrock: disable Bedrock access entirely
	if noBedrock {
		resolvedProfile.Spec.Execution.UseBedrock = false
		stripBedrockEnvVars(resolvedProfile)
	}

	printBanner("km create", sandboxID)
	fmt.Fprintf(os.Stderr, "  Substrate: %s, Spot: %v\n", substrate, spot)

	// Step 5: Load and validate AWS credentials (fail before any provisioning)
	awsCfg, err := awspkg.LoadAWSConfig(ctx, awsProfile)
	if err != nil {
		return fmt.Errorf("failed to load AWS config (profile=%s): %w", awsProfile, err)
	}
	if err := awspkg.ValidateCredentials(ctx, awsCfg); err != nil {
		return fmt.Errorf("AWS credential validation failed — check that profile %q is configured: %w", awsProfile, err)
	}

	// Export config-derived env vars so terragrunt's site.hcl resolves the
	// backend bucket against the operator's resource_prefix. Local-substrate
	// km create runs terragrunt directly; without this, non-default prefix
	// installs hit 403 HeadBucket. Same pattern as runInit / slack.go.
	ExportTerragruntEnvVars(cfg)
	// Resolve the platform CMK ARN so the per-sandbox budget-enforcer Lambda encrypts
	// its env vars under it (grant-independent decrypt; survives role recreation).
	exportPlatformKMSKeyARN(ctx, awsCfg, cfg)

	// Phase 126: resolve the launch-account link once, early — after profile
	// resolution and AWS credentials are validated (the external-id read needs a
	// real SSM client), and before any terragrunt artifact is written or uploaded.
	// Nil when no link is in effect: a profile naming no launchAccount (and no
	// --launch-account override) takes this exact path with zero config lookup and
	// zero SSM read (ResolveLaunchTarget's own dormancy guarantee).
	launchTarget, err := ResolveLaunchTarget(ctx, cfg, resolvedProfile, launchAccountOverride, &productionSSMParamStore{client: ssm.NewFromConfig(awsCfg)})
	if err != nil {
		return err
	}
	if hydrateErr := hydrateLaunchAccountVPCID(ctx, awsCfg, launchTarget); hydrateErr != nil {
		return hydrateErr
	}

	// Step 5c: Enforce sandbox limit before any provisioning.
	if cfg.StateBucket != "" {
		s3Client := s3.NewFromConfig(awsCfg)
		activeCount, limitErr := checkSandboxLimit(ctx, s3Client, cfg.StateBucket, cfg.MaxSandboxes)
		if limitErr != nil {
			// Best-effort operator notification — don't block on SES failure.
			if cfg.OperatorEmail != "" {
				sesClient := sesv2.NewFromConfig(awsCfg)
				notifDomain := cfg.Domain
				if notifDomain == "" {
					notifDomain = "klankermaker.ai"
				}
				if notifErr := awspkg.SendLimitNotification(ctx, sesClient, cfg.OperatorEmail, sandboxID, notifDomain, activeCount, cfg.MaxSandboxes); notifErr != nil {
					log.Warn().Err(notifErr).Msg("failed to send sandbox limit notification (non-fatal)")
				}
			}
			fmt.Fprintf(os.Stderr, "\nERROR: %s\n", limitErr)
			return limitErr
		}
	}

	// Step 5b: Export config values as env vars for Terragrunt's site.hcl get_env() calls.
	// Export config values as env vars for Terragrunt's site.hcl get_env() calls.
	// Always set from config — config file values take precedence over pre-existing env.
	// This is critical for Lambda remote-create where the subprocess inherits minimal env.
	if cfg.ApplicationAccountID != "" {
		os.Setenv("KM_ACCOUNTS_APPLICATION", cfg.ApplicationAccountID)
	}
	if cfg.OrganizationAccountID != "" {
		os.Setenv("KM_ACCOUNTS_ORGANIZATION", cfg.OrganizationAccountID)
	}
	if cfg.DNSParentAccountID != "" {
		os.Setenv("KM_ACCOUNTS_DNS_PARENT", cfg.DNSParentAccountID)
	}
	if cfg.Domain != "" {
		os.Setenv("KM_DOMAIN", cfg.Domain)
	}
	if cfg.PrimaryRegion != "" {
		os.Setenv("KM_REGION", cfg.PrimaryRegion)
	}
	if cfg.ArtifactsBucket != "" {
		os.Setenv("KM_ARTIFACTS_BUCKET", cfg.ArtifactsBucket)
	}
	// Model library: exported only when the box can read it (bucket exists;
	// a linked launch's link is on gpu-launcher-account >= v1.2.0). The bucket
	// is chosen by launch region (replica_regions); the region is resolved
	// here without its warning, which Step 6 prints.
	libRegion, _ := resolveLaunchRegion(resolvedProfile.Spec.Runtime.Region, launchTarget)
	applyModelLibraryExportForLaunch(ctx, cfg, libRegion, launchTarget, awsCfg, os.Stderr)
	if cfg.Route53ZoneID != "" {
		os.Setenv("KM_ROUTE53_ZONE_ID", cfg.Route53ZoneID)
	}
	if cfg.OperatorEmail != "" {
		os.Setenv("KM_OPERATOR_EMAIL", cfg.OperatorEmail)
		os.Setenv("KM_AWS_PROFILE", awsProfile)
	}
	// Phase 67/68 drift fix (RESEARCH Pattern 7): export Slack table names so the compiler
	// picks up the correct names when resource_prefix is set. pkg/compiler/userdata.go and
	// service_hcl.go read these env vars with "km-slack-threads"/"km-slack-stream-messages"
	// as fallbacks; without these exports, custom-prefix installs use the wrong DDB tables.
	os.Setenv("KM_SLACK_THREADS_TABLE", cfg.GetSlackThreadsTableName())
	os.Setenv("KM_SLACK_STREAM_TABLE", cfg.GetSlackStreamMessagesTableName())

	// Step 6: Load shared network config for the profile's region.
	// For docker substrate, skip LoadNetworkOutputs — there are no Terragrunt network outputs.
	// Build a minimal NetworkConfig from km-config.yaml fields instead.
	repoRoot := findRepoRoot()
	// Phase 126: a launch target carries its own region (this plan's "Decisions
	// recorded" section) — a conflicting profile region is not wrong, it is simply
	// overridden, so this is a warning rather than a validation error.
	region, regionWarning := resolveLaunchRegion(resolvedProfile.Spec.Runtime.Region, launchTarget)
	if regionWarning != "" {
		fmt.Fprintf(os.Stderr, "  [warn] %s\n", regionWarning)
	}
	regionLabel := compiler.RegionLabel(region)
	artifactsBucket := cfg.ArtifactsBucket
	if artifactsBucket == "" {
		artifactsBucket = os.Getenv("KM_ARTIFACTS_BUCKET")
	}
	var network *compiler.NetworkConfig
	if substrate == "docker" {
		// Docker substrate: construct minimal NetworkConfig — no Terragrunt outputs needed.
		network = &compiler.NetworkConfig{
			EmailDomain:     cfg.GetEmailDomain(),
			ArtifactsBucket: artifactsBucket,
		}
	} else if launchTarget != nil {
		// Phase 126: source placement from the link record instead of the home
		// account's network outputs — no LoadNetworkOutputs call, no home NAT-
		// gateway guard needed here (the launchAccount+privateSubnet mutex in
		// pkg/profile.ValidateSemantic, plan 01, already makes a private-subnet
		// linked profile unreachable by the time we get here).
		network = &compiler.NetworkConfig{
			RegionLabel:     regionLabel,
			EmailDomain:     cfg.GetEmailDomain(),
			ArtifactsBucket: artifactsBucket,
		}
		applyLaunchAccountNetwork(network, launchTarget)

		if guardErr := checkLaunchAccountEFSGuard(resolvedProfile.Spec.Runtime.MountEFS, launchTarget.EFSID); guardErr != nil {
			return guardErr
		}
	} else {
		networkOutputs, err := LoadNetworkOutputs(repoRoot, regionLabel)
		if err != nil {
			return fmt.Errorf("failed to load network config for %s: %w\nRun 'km init --region %s' first", region, err, region)
		}
		network = &compiler.NetworkConfig{
			VPCID:             networkOutputs.VPCID,
			PublicSubnets:     networkOutputs.PublicSubnets,
			AvailabilityZones: networkOutputs.AvailabilityZones,
			RegionLabel:       regionLabel,
			EmailDomain:       cfg.GetEmailDomain(),
			ArtifactsBucket:   artifactsBucket,
			PrivateSubnets:    networkOutputs.PrivateSubnets,
			NATGatewayIDs:     networkOutputs.NATGatewayIDs,
		}

		// Phase 125: fail fast, before any terragrunt artifact hits disk, when the
		// profile asks for private-subnet placement but this install has no NAT
		// gateway. Mirrors the mountEFS guard directly below (same shape: load
		// outputs, check a profile bool against install state, name the fix).
		if guardErr := checkPrivateSubnetGuard(resolvedProfile.Spec.Network.PrivateSubnet, networkOutputs.NATGatewayIDs); guardErr != nil {
			return guardErr
		}
	}

	// Phase 121 Plan 07: populate install-level action quota defaults on the
	// NetworkConfig so the compiler can resolve them with per-profile limits.
	network.InstallLimits = installLimitsToQuota(cfg.GetLimitsConfig())

	// Step 6a-efs: Load EFS outputs for shared filesystem mount (Phase 43).
	// Only applies to non-docker substrates; docker does not support EFS mounts.
	if substrate != "docker" {
		efsID, err := LoadEFSOutputs(repoRoot, regionLabel)
		if err != nil {
			return fmt.Errorf("failed to load EFS outputs for %s: %w", regionLabel, err)
		}
		network.EFSFilesystemID = efsID

		// Validate: profile requests EFS mount but EFS not initialized.
		if resolvedProfile.Spec.Runtime.MountEFS && efsID == "" {
			return fmt.Errorf("profile requests mountEFS but EFS is not initialized for region %s — run 'km init --region %s' first", regionLabel, region)
		}
	}

	// Step 6b: Resolve spot rate for budget enforcement (BUDG-03).
	// When budget.compute is set, we need a non-zero spot rate so the Lambda enforcer
	// can calculate compute spend as spot_rate * elapsed_minutes / 60. Without this,
	// compute spend is always $0.00 and enforcement never triggers.
	if resolvedProfile.Spec.Budget != nil && resolvedProfile.Spec.Budget.Compute != nil {
		instanceType := resolvedProfile.Spec.Runtime.InstanceType
		if instanceType == "" {
			instanceType = "t3.medium" // conservative default
		}
		// The AWS Pricing API is only available in us-east-1 (global endpoint).
		pricingCfg := awsCfg.Copy()
		pricingCfg.Region = "us-east-1"
		pricingClient := pricing.NewFromConfig(pricingCfg)
		spotRate, pricingErr := awspkg.GetSpotRate(ctx, pricingClient, instanceType, region)
		if pricingErr != nil || spotRate == 0 {
			// Static fallback — non-fatal, GetSpotRate uses on-demand approximation
			// which may return 0 for spot. Static table provides reasonable estimates.
			spotRate = staticSpotRate(instanceType)
			log.Warn().
				Str("instanceType", instanceType).
				Float64("fallbackRate", spotRate).
				Msg("Pricing API unavailable or returned zero — using static spot rate fallback")
		}
		network.SpotRateUSD = spotRate
	}

	// Pass alias to compiler so userdata can set KM_SANDBOX_ALIAS and alias email delivery.
	network.Alias = aliasOverride

	// Step 6c: Resolve Slack channel before terragrunt apply so a Slack failure aborts
	// the create before any infra is provisioned. Shared mode: no API calls (SSM only).
	// Per-sandbox mode: conversations.create + inviteShared. Override mode: ChannelInfo validate.
	// On failure: aborts create with a clear error; no half-built sandboxes.
	// Disabled (non-fatal skip) when profile does not set notifySlackEnabled.
	var slackChannelID string
	var slackPerSandbox bool
	if sl := notificationSlack(resolvedProfile); sl != nil && sl.Enabled != nil && *sl.Enabled {
		ssmClientForSlack := ssm.NewFromConfig(awsCfg)
		ssmStore := &productionSSMParamStore{client: ssmClientForSlack}
		botToken, _ := ssmStore.Get(ctx, cfg.GetSsmPrefix()+"slack/bot-token", true)
		if botToken == "" {
			return fmt.Errorf("profile requires Slack notifications but %sslack/bot-token is not configured — run km slack init first", cfg.GetSsmPrefix())
		}
		slackClient := slack.NewClient(botToken, nil)
		// Phase 104.3: build the durable DDB channel store so resolveSlackChannel
		// hits the O(1) alias→channel_id path on recreate. cfg.GetSlackChannelsTableName()
		// derives "{prefix}-slack-channels" at runtime — no TF env var required.
		ddbClientForSlack := dynamodbpkg.NewFromConfig(awsCfg)
		channelStore := &awspkg.SlackChannelStore{
			Client:    ddbClientForSlack,
			TableName: cfg.GetSlackChannelsTableName(),
		}
		chID, perSb, slackErr := resolveSlackChannel(ctx, resolvedProfile, sandboxID, aliasOverride, slackClient, channelStore, ssmStore, cfg.GetSsmPrefix())
		if slackErr != nil {
			return fmt.Errorf("provision Slack channel: %w", slackErr)
		}
		slackChannelID = chID
		slackPerSandbox = perSb

		// Phase 68 Plan 10: emit an audience-containment warning when transcript
		// streaming is enabled. Surfaces the channel id + member count to the
		// operator BEFORE terragrunt apply runs, so they can abort if the
		// audience is wider than expected. Non-blocking: ChannelInfo failures
		// degrade gracefully to "Audience: unknown" rather than aborting create.
		if sl := notificationSlack(resolvedProfile); sl != nil && sl.Transcript != nil &&
			sl.Transcript.Enabled != nil && *sl.Transcript.Enabled && slackChannelID != "" {
			printTranscriptWarning(ctx, slackClient, slackChannelID)
		}
	}

	// Step 6d: Phase 73 — generate per-sandbox VS Code SSH keypair on the operator's laptop.
	// When KM_VSCODE_SSH_PUBKEY is set (--remote path: Lambda subprocess invocation),
	// reuse the operator-generated pubkey rather than regenerating one in a read-only
	// Lambda filesystem with no $HOME. This guarantees the operator's private key
	// matches the sandbox's authorized_keys.
	if profile.IsVSCodeEnabled(runtimeVSCode(resolvedProfile)) {
		if envPub := os.Getenv("KM_VSCODE_SSH_PUBKEY"); envPub != "" {
			network.VSCodeSSHPubKey = envPub
			fmt.Fprintln(os.Stderr, "  ✓ VS Code keypair received from operator (KM_VSCODE_SSH_PUBKEY)")
		} else {
			homeDir, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("locate home directory for vscode keypair: %w", err)
			}
			privPath := filepath.Join(homeDir, ".km", "keys", sandboxID)
			pubPath := privPath + ".pub"
			pubLine, err := sshkey.GenerateAndWrite(privPath, pubPath, "km-"+sandboxID)
			if err != nil {
				return fmt.Errorf("generate vscode ssh keypair: %w", err)
			}
			network.VSCodeSSHPubKey = pubLine
			fmt.Fprintf(os.Stderr, "  ✓ VS Code keypair written to %s\n", privPath)
			publishCreateCredential(ctx, cfg, sshKeyKind, sandboxID, privPath, nil)
		}
	}

	// Step 6e: Phase 93 — generate per-sandbox KasmVNC credential on the operator's laptop.
	// When KM_DESKTOP_KASM_USER/KM_DESKTOP_KASM_PASS are set (Lambda subprocess path), those
	// are reused directly (no file write). Otherwise a fresh credential is written to
	// ~/.km/desktop/<id> and threaded into NetworkConfig for the userdata template.
	// Mirrors the VSCode keypair pattern at Step 6d above.
	if profile.IsDesktopEnabled(resolvedProfile.Spec.Runtime.Desktop) {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("locate home directory for desktop credential: %w", err)
		}
		cred, err := GenerateDesktopCredential(homeDir, sandboxID, network)
		if err != nil {
			return fmt.Errorf("desktop credential: %w", err)
		}
		if cred != "" {
			credPath := filepath.Join(homeDir, ".km", "desktop", sandboxID)
			fmt.Fprintf(os.Stderr, "  + Desktop credential written to %s\n", credPath)
			publishCreateCredential(ctx, cfg, desktopCredKind, sandboxID, credPath, []byte(cred))
		}
	}

	// Step 7: Compile profile into Terragrunt/Docker artifacts.
	// For docker substrate, compile once and dispatch immediately — no AZ retry loop needed.
	// Docker substrate does not use EBS volumes — BDM lookup is not needed; pass nil.
	{
		artifacts, err := compiler.Compile(resolvedProfile, sandboxID, onDemand, network, nil)
		if err != nil {
			return fmt.Errorf("failed to compile profile: %w", err)
		}
		if substrate == "docker" {
			return runCreateDocker(ctx, cfg, awsCfg, resolvedProfile, sandboxID, artifacts, verbose, noBedrock, aliasOverride, assignedNum)
		}
	}

	// Step 7-10: Create sandbox dir, populate, and apply (non-docker path).
	// For spot instances, retry across available AZs on capacity failure.
	maxAttempts := len(network.AvailabilityZones)
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if onDemand {
		maxAttempts = 1 // on-demand doesn't need AZ rotation
	}

	// Phase 125: resolve placement ONCE, into network.SandboxSubnets, before the Phase
	// 124 AZ sweep begins (REQ-125-PLUMB). network.PublicSubnets is left untouched here
	// — it still holds the true public list for the ECS path and anything that
	// legitimately wants it. The sweep below is retargeted to read SandboxSubnets, never
	// PublicSubnets directly, so a private profile's ENI never lands on a public subnet
	// mid-sweep.
	network.SandboxSubnets = resolveSandboxSubnets(resolvedProfile.Spec.Network.PrivateSubnet, network.PublicSubnets, network.PrivateSubnets)

	// Phase 124.04: Pre-order network.AvailabilityZones by capacity preference before the
	// sweep loop. RankAZs drops non-offering AZs, gates on GPU quota (fail-fast at 0 headroom),
	// and orders by: azPreference hint > last-success sticky > deprioritize fresh-ICE AZs.
	// On *QuotaError: fail fast immediately — AZ rotation cannot fix a regional quota wall.
	// On any other error: log warn and keep original AZ order (ranking is best-effort, non-fatal).
	// network.SandboxSubnets (the Phase 125 resolved placement list — private or public,
	// decided above) is reordered in lockstep to preserve AZ[i] <-> subnet[i] pairing.
	//
	// Phase 124.07: capacityStore and rankInstanceType are hoisted so the sweep loop can
	// write RecordSuccess/RecordICE after each apply attempt. A nil capacityStore (docker
	// substrate) is a no-op inside bestEffortRecordCapacity.
	var capacityStore capacity.CapacityStore
	var rankInstanceType string
	if substrate != "docker" && len(network.AvailabilityZones) > 0 {
		rankInstanceType = resolvedProfile.Spec.Runtime.InstanceType
		if rankInstanceType == "" {
			rankInstanceType = "t3.medium"
		}

		// Phase 126: the quota gate must read the LINKED account's headroom, never
		// the home account's — a failed assume-role aborts the create rather than
		// silently falling back to the home config (T-126-29). buildCapacityAWSConfig
		// returns base unchanged for a home launch (target == nil) or the launcher-
		// role-assumed config for a linked one; on assume failure it returns an
		// error and NO config — there is no branch below that falls back to awsCfg.
		capacityCfg, cfgErr := buildCapacityAWSConfig(ctx, awsCfg, launchTarget)
		if cfgErr != nil {
			return cfgErr
		}
		ec2OfferingsClient := ec2svc.NewFromConfig(capacityCfg, func(o *ec2svc.Options) {
			o.Region = region
		})
		sqClient := sqsvc.NewFromConfig(capacityCfg, func(o *sqsvc.Options) {
			o.Region = region
		})
		// Capacity writes always stay home — DynamoDB client is never built from
		// the assumed-role config, only the account NAMESPACE (below) changes.
		ddbForCapacity := dynamodbpkg.NewFromConfig(awsCfg)
		// Phase 126: "" (home account, unnamespaced); a linked launch namespaces
		// its rows by the link's account id so home and linked sticky-AZ history
		// never collide in the shared table.
		capacityStore = capacity.NewDynamoCapacityStore(ddbForCapacity, cfg.GetCapacityTableName(), launchAccountCapacityNamespace(launchTarget))

		// Phase 125: nil for a public sandbox (RankAZs applies no NAT filter —
		// byte-identical to Phase 124). For a private sandbox, the AZ list actually
		// served by a NAT gateway, so the sweep never rotates into a NAT-less AZ.
		// Phase 126: always nil for a linked launch — the linked account's network
		// is lean by design and has no NAT gateway concept at all (this plan's
		// "Decisions recorded"); a NAT filter derived from a NAT-less network would
		// drop every zone (T-126-33).
		natAZs := resolveLaunchNATServedAZs(launchTarget, resolvedProfile.Spec.Network.PrivateSubnet, network.AvailabilityZones, network.NATGatewayIDs)

		ranked, rankErr := capacity.RankAZs(ctx, rankInstanceType, region,
			resolvedProfile.Spec.Runtime.AZPreference,
			capacityStore, ec2OfferingsClient, sqClient,
			network.AvailabilityZones, natAZs)
		if rankErr != nil {
			var qe *capacity.QuotaError
			if errors.As(rankErr, &qe) {
				fmt.Fprintf(os.Stderr, "\n  ✗ Provisioning pre-flight failed: GPU/vCPU quota is exhausted.\n")
				fmt.Fprintf(os.Stderr, "  Quota code: %s (Running On-Demand G and VT instances)\n", capacity.GPUVCPUQuotaCode)
				fmt.Fprintf(os.Stderr, "  Request an increase: https://console.aws.amazon.com/servicequotas/home/services/ec2/quotas/%s\n\n", capacity.GPUVCPUQuotaCode)
				return fmt.Errorf("provisioning blocked: GPU vCPU quota %s is exhausted (headroom=0)", capacity.GPUVCPUQuotaCode)
			}
			log.Warn().Err(rankErr).Str("instanceType", rankInstanceType).
				Msg("capacity: AZ ranking failed; keeping original AZ order")
		} else if len(ranked) > 0 {
			// Build a subnet map keyed by AZ so we can reorder subnets in lockstep.
			// Reads the Phase 125 resolved SandboxSubnets placement list — never the
			// raw public-subnet field — so a private profile's ENI stays private
			// through every reorder.
			subnetByAZ := make(map[string]string, len(network.AvailabilityZones))
			for i, az := range network.AvailabilityZones {
				if i < len(network.SandboxSubnets) {
					subnetByAZ[az] = network.SandboxSubnets[i]
				}
			}
			network.AvailabilityZones = ranked
			reorderedSubnets := make([]string, 0, len(ranked))
			for _, az := range ranked {
				if subnet, ok := subnetByAZ[az]; ok {
					reorderedSubnets = append(reorderedSubnets, subnet)
				}
			}
			if len(reorderedSubnets) > 0 {
				network.SandboxSubnets = reorderedSubnets
			}
			// Recompute maxAttempts: RankAZs may drop non-offering AZs, so
			// len(network.AvailabilityZones) could be smaller now.
			// on-demand keeps maxAttempts=1 regardless.
			if !onDemand {
				maxAttempts = len(network.AvailabilityZones)
				if maxAttempts < 1 {
					maxAttempts = 1
				}
			}
		}
	}

	// Phase 56.1: BDM collision detection for additionalVolume + raw AMI combinations.
	// Look up the AMI's block device mappings once (before the AZ retry loop) so the
	// compiler can pick a non-colliding device name for the additional EBS volume.
	var amiBDMDevices []string
	if compiler.IsRawAMIID(resolvedProfile.Spec.Runtime.AMI) &&
		(resolvedProfile.Spec.Runtime.AdditionalVolume != nil ||
			len(resolvedProfile.Spec.Runtime.AdditionalSnapshots) > 0) {
		ec2Client := ec2svc.NewFromConfig(awsCfg)
		devices, lookupErr := awspkg.AMIBDMDeviceNames(ctx, ec2Client, resolvedProfile.Spec.Runtime.AMI)
		if lookupErr != nil {
			log.Warn().Err(lookupErr).Str("ami", resolvedProfile.Spec.Runtime.AMI).Msg("BDM lookup failed; defaulting to /dev/sdf")
		} else {
			amiBDMDevices = devices
		}
	}

	// Phase 87 — Layer 2 AWS pre-flight: validate snapshot IDs, state, region, size.
	// MUST run before compiler so zero terragrunt artifacts hit disk on failure.
	// Uses the sandbox's resolved target region (not operator default profile region).
	if len(resolvedProfile.Spec.Runtime.AdditionalSnapshots) > 0 {
		snapPreflightClient := ec2svc.NewFromConfig(awsCfg, func(o *ec2svc.Options) {
			o.Region = region
		})
		if err := profile.ValidateSnapshotsAWS(ctx, snapPreflightClient, resolvedProfile); err != nil {
			return fmt.Errorf("snapshot pre-flight failed: %w", err)
		}
	}

	var sandboxDir string
	var artifacts *compiler.CompiledArtifacts
	runner := terragrunt.NewRunner(awsProfile, repoRoot)
	runner.Verbose = verbose

	// Phase 124: --wait-for-capacity outer backoff.
	// Duration already validated in NewCreateCmd.RunE; parse it here to set the deadline.
	// A zero waitCapDeadline means the flag was absent (fail-fast mode, default).
	var waitCapDeadline time.Time
	if waitForCapacity != "" {
		dur, _ := time.ParseDuration(waitForCapacity) // already validated above — error impossible
		waitCapDeadline = time.Now().Add(dur)
	}
	// capacityRetryInterval is the sleep between outer AZ re-sweeps when
	// --wait-for-capacity is set and all AZs returned iterate-class errors.
	const capacityRetryInterval = 5 * time.Minute

	// Save the initial AZ/subnet order established by RankAZs so each outer re-sweep
	// starts from the same preferred order (inner loop rotates the slices in-place).
	// network.SandboxSubnets is the Phase 125 resolved placement list.
	initialAZs := append([]string{}, network.AvailabilityZones...)
	initialSubnets := append([]string{}, network.SandboxSubnets...)

	for outerSweep := 0; ; outerSweep++ {
		if outerSweep > 0 {
			// Restore the ranked AZ/subnet order for each fresh re-sweep.
			network.AvailabilityZones = append([]string{}, initialAZs...)
			network.SandboxSubnets = append([]string{}, initialSubnets...)
		}

		// exhaustedIterateClass is set when all AZs returned iterate-class errors and no
		// fail-fast condition was hit. The outer loop then decides whether to wait or exit.
		exhaustedIterateClass := false

		for attempt := 0; attempt < maxAttempts; attempt++ {
			if attempt > 0 {
				// Rotate subnets and AZs so index 0 points to the next AZ
				network.SandboxSubnets = append(network.SandboxSubnets[1:], network.SandboxSubnets[0])
				network.AvailabilityZones = append(network.AvailabilityZones[1:], network.AvailabilityZones[0])
				fmt.Fprintf(os.Stderr, "  Retrying in %s (%s)...\n", network.AvailabilityZones[0], network.SandboxSubnets[0])
			}

			// Step 7: Compile profile into Terragrunt artifacts
			var compileErr error
			artifacts, compileErr = compiler.Compile(resolvedProfile, sandboxID, onDemand, network, amiBDMDevices)
			if compileErr != nil {
				return fmt.Errorf("failed to compile profile: %w", compileErr)
			}
			if guardErr := assertLaunchAccountEmitted(artifacts.ServiceHCL, launchTarget); guardErr != nil {
				return guardErr
			}

			// Step 8: Create sandbox directory
			var dirErr error
			sandboxDir, dirErr = terragrunt.CreateSandboxDir(repoRoot, regionLabel, sandboxID)
			if dirErr != nil {
				return fmt.Errorf("failed to create sandbox directory: %w", dirErr)
			}

			// Step 8.5: Upload full user-data to S3 if it exceeded the 16KB limit.
			// The bootstrap stub in artifacts.UserData downloads this at boot.
			if artifacts.FullUserData != "" {
				artifactBucketForUD := cfg.ArtifactsBucket
				if artifactBucketForUD == "" {
					artifactBucketForUD = os.Getenv("KM_ARTIFACTS_BUCKET")
				}
				if artifactBucketForUD != "" {
					s3ClientUD := s3.NewFromConfig(awsCfg)
					udKey := fmt.Sprintf("artifacts/%s/km-userdata.sh", sandboxID)
					if _, putErr := s3ClientUD.PutObject(ctx, &s3.PutObjectInput{
						Bucket:      aws.String(artifactBucketForUD),
						Key:         aws.String(udKey),
						Body:        bytes.NewReader([]byte(artifacts.FullUserData)),
						ContentType: aws.String("application/x-shellscript"),
					}); putErr != nil {
						return fmt.Errorf("upload full user-data to S3: %w", putErr)
					}
					fmt.Fprintf(os.Stderr, "  ✓ Bootstrap script uploaded to S3 (%d bytes)\n", len(artifacts.FullUserData))
				}
			}

			// Step 8.6: Upload SOPS-encrypted bundle to S3 (Phase 89 SOPS-11).
			// Pre-flight validates the bundle before any AWS call; non-empty
			// artifactsBucket is required for the upload to proceed.
			if artifactsBucket != "" {
				s3ClientSops := s3.NewFromConfig(awsCfg)
				if sopsErr := uploadSopsBundleIfPresent(ctx, s3ClientSops, artifactsBucket, sandboxID, profilePath, resolvedProfile); sopsErr != nil {
					_ = terragrunt.CleanupSandboxDir(sandboxDir)
					return sopsErr
				}
			}

			// Step 9: Populate sandbox directory with compiled artifacts
			if err := terragrunt.PopulateSandboxDir(sandboxDir, artifacts.ServiceHCL, artifacts.UserData); err != nil {
				_ = terragrunt.CleanupSandboxDir(sandboxDir)
				return fmt.Errorf("failed to populate sandbox directory: %w", err)
			}

			// Step 10: Run terragrunt apply
			if attempt == 0 {
				fmt.Printf("\nProvisioning infrastructure...")
			}

			// Spinner: print dots while apply runs in background
			spinDone := make(chan struct{})
			if !verbose {
				go func() {
					ticker := time.NewTicker(2 * time.Second)
					defer ticker.Stop()
					for {
						select {
						case <-spinDone:
							return
						case <-ticker.C:
							fmt.Print(".")
						}
					}
				}()
			}

			var applyStderr strings.Builder
			applyErr := runner.ApplyWithStderr(ctx, sandboxDir, &applyStderr)
			close(spinDone)

			if applyErr == nil {
				// Success — record sticky last-success so RankAZs can prefer this AZ next time.
				bestEffortRecordCapacity(ctx, capacityStore, rankInstanceType, network.AvailabilityZones[0], capacity.ClassSuccess, true)
				fmt.Println(" done")
				fmt.Fprintf(os.Stderr, "  ✓ Infrastructure provisioned")
				if attempt > 0 || outerSweep > 0 {
					fmt.Fprintf(os.Stderr, " (AZ: %s, attempt %d/%d)", network.AvailabilityZones[0], attempt+1, maxAttempts)
					if outerSweep > 0 {
						fmt.Fprintf(os.Stderr, " after %d re-sweep(s)", outerSweep)
					}
				}
				fmt.Println()
				break
			}

			// Apply failed — classify to decide: iterate to next AZ, fail-fast, or exhaust.
			stderrStr := applyStderr.String()
			class := capacity.ClassifyError(stderrStr, applyErr)

			// Phase 124.07: Record ICE so RankAZs can deprioritize this AZ on the next create.
			// Best-effort: a store error is logged and dropped — never blocks the create path.
			bestEffortRecordCapacity(ctx, capacityStore, rankInstanceType, network.AvailabilityZones[0], class, false)

			// Clean up the failed sandbox dir before retry or exit.
			// CleanupSandboxDir is the between-attempt "taint": it wipes state so
			// the next attempt starts fresh (no explicit -replace/-taint needed).
			if cleanErr := terragrunt.CleanupSandboxDir(sandboxDir); cleanErr != nil {
				log.Warn().Err(cleanErr).Msg("failed to clean up sandbox directory after apply failure")
			}

			retry, failFast := sweepDecision(class, attempt, maxAttempts)
			if retry {
				fmt.Fprintf(os.Stderr, "\n  ✗ Capacity unavailable in %s\n", network.AvailabilityZones[0])
				continue
			}

			// Final failure — no more inner retries.
			fmt.Println() // newline after spinner dots
			if failFast {
				// Fail-fast class (Quota/Auth/Invalid): never benefits from waiting.
				// Short-circuit the outer loop too — return immediately.
				if class == capacity.ClassQuota {
					fmt.Fprintf(os.Stderr, "\n  ✗ Provisioning failed: GPU/vCPU quota limit reached.\n")
					fmt.Fprintf(os.Stderr, "  Quota code: %s (Running On-Demand G and VT instances)\n", capacity.GPUVCPUQuotaCode)
					fmt.Fprintf(os.Stderr, "  Request an increase: https://console.aws.amazon.com/servicequotas/home/services/ec2/quotas/%s\n\n", capacity.GPUVCPUQuotaCode)
				} else {
					fmt.Fprintf(os.Stderr, "ERROR: provisioning failed: %v\n", applyErr)
				}
				return fmt.Errorf("provisioning failed for sandbox %s", sandboxID)
			} else if class.ShouldIterate() {
				// Iterate-class exhausted — signal outer loop to decide whether to wait.
				exhaustedIterateClass = true
			} else {
				// ClassUnknown or other non-iterate, non-failfast — no benefit in waiting.
				fmt.Fprintf(os.Stderr, "ERROR: provisioning failed: %v\n", applyErr)
				return fmt.Errorf("provisioning failed for sandbox %s", sandboxID)
			}
			break // exit inner for-loop; outer loop handles exhaustedIterateClass
		}

		if !exhaustedIterateClass {
			// Either succeeded (inner loop broke on applyErr == nil) or a fatal error
			// already returned above. Either way, exit the outer loop.
			break
		}

		// All AZs exhausted with iterate-class errors (ICE/SpotPrice/SpotLimit/WaiterTimeout).
		fmt.Fprintf(os.Stderr, "\n  ✗ Capacity unavailable in all %d AZs.\n", maxAttempts)
		if !waitCapDeadline.IsZero() && time.Now().Before(waitCapDeadline) {
			// --wait-for-capacity: sleep, then re-sweep the full AZ list.
			fmt.Fprintf(os.Stderr, "  Waiting %v before re-sweeping (deadline: %s, --wait-for-capacity)...\n",
				capacityRetryInterval, waitCapDeadline.Format("15:04:05 MST"))
			select {
			case <-ctx.Done():
				return fmt.Errorf("provisioning cancelled while waiting for capacity: %w", ctx.Err())
			case <-time.After(capacityRetryInterval):
			}
			continue // outer loop re-sweeps all AZs
		}
		// Fail-fast path (no --wait-for-capacity, or deadline elapsed).
		fmt.Fprintf(os.Stderr, "  Use on-demand: km create --on-demand %s\n\n", profilePath)
		return fmt.Errorf("provisioning failed for sandbox %s", sandboxID)
	}

	// Step 11: Write sandbox metadata to S3 so km list/status can read it without tag API calls.
	// Non-fatal: sandbox is provisioned even if metadata write fails.
	now := time.Now().UTC()
	// For remote creates, use the original creation timestamp (written pre-provisioning in Step 8b)
	// so TTL counts from when the sandbox was requested, not when provisioning finished.
	if os.Getenv("KM_REMOTE_CREATE") == "true" {
		tbl := cfg.GetSandboxTableName()
		if existing, readErr := awspkg.ReadSandboxMetadataDynamo(ctx, dynamodbpkg.NewFromConfig(awsCfg), tbl, sandboxID); readErr == nil && existing != nil && !existing.CreatedAt.IsZero() {
			now = existing.CreatedAt
		}
	}
	var ttlExpiry *time.Time
	if !isTTLDisabled(resolvedProfile.Spec.Lifecycle.TTL) {
		if d, parseErr := time.ParseDuration(resolvedProfile.Spec.Lifecycle.TTL); parseErr == nil {
			t := now.Add(d)
			ttlExpiry = &t
		} else {
			log.Warn().Str("ttl", resolvedProfile.Spec.Lifecycle.TTL).Err(parseErr).
				Msg("failed to parse TTL duration — TTL schedule not created")
		}
	}

	// Determine artifact bucket for S3 operations.
	artifactBucket := cfg.ArtifactsBucket
	if artifactBucket == "" {
		artifactBucket = os.Getenv("KM_ARTIFACTS_BUCKET")
	}

	s3Client := s3.NewFromConfig(awsCfg)

	// Step 11a: Record MLflow run for session tracking (OBSV-09).
	// Non-fatal: sandbox is provisioned even if MLflow write fails.
	mlflowRun := awspkg.MLflowRun{
		SandboxID:   sandboxID,
		ProfileName: resolvedProfile.Metadata.Name,
		Substrate:   substrateLabel,
		Region:      resolvedProfile.Spec.Runtime.Region,
		TTL:         resolvedProfile.Spec.Lifecycle.TTL,
		StartTime:   now,
		Experiment:  "klanker-maker",
	}
	if mlflowErr := awspkg.WriteMLflowRun(ctx, s3Client, artifactBucket, mlflowRun); mlflowErr != nil {
		log.Warn().Err(mlflowErr).Str("sandbox_id", sandboxID).
			Msg("failed to write MLflow run record (non-fatal)")
	} else {
		log.Info().Str("sandbox_id", sandboxID).Msg("MLflow run record written")
	}

	// Alias comes from --alias flag only (metadata.alias auto-generation removed).
	sandboxAlias := aliasOverride
	sandboxTableName := cfg.GetSandboxTableName()
	dynamoClientCreate := dynamodbpkg.NewFromConfig(awsCfg)

	// Write sandbox metadata to DynamoDB. Non-fatal: sandbox is provisioned even if metadata write fails.
	{
		meta := awspkg.SandboxMetadata{
			SandboxID:      sandboxID,
			ProfileName:    resolvedProfile.Metadata.Name,
			Substrate:      substrateLabel,
			Region:         region,
			CreatedAt:      now,
			TTLExpiry:      ttlExpiry,
			IdleTimeout:    resolvedProfile.Spec.Lifecycle.IdleTimeout,
			MaxLifetime:    resolvedProfile.Spec.Lifecycle.MaxLifetime,
			TeardownPolicy: resolvedProfile.Spec.Lifecycle.TeardownPolicy,
			CreatedBy:      "cli",
			Alias:          sandboxAlias,
			// Phase 125: record whether this sandbox's ENI landed on a private or
			// public subnet, so the km init NAT-disable guard and km doctor can see it.
			NetworkPlacement: networkPlacementLabel(resolvedProfile.Spec.Network.PrivateSubnet),
			// Phase 63 — Slack metadata. Populated from Step 6c resolution.
			SlackChannelID:  slackChannelID,
			SlackPerSandbox: slackPerSandbox,
		}
		// Phase 126: record which account holds the instance — empty for a home
		// create, the link name for a linked one. km destroy/doctor/the ttl-handler
		// (plan 08) all key off this to know which account to reach into.
		if launchTarget != nil {
			meta.LaunchAccount = launchTarget.LinkName
		}
		// SlackArchiveOnDestroy: persist *bool from profile so km destroy (Plan 63-09) is
		// self-contained and does not need to re-read the original profile YAML at teardown time.
		// nil round-trips as nil through DynamoDB (omitempty on marshal).
		if sl := notificationSlack(resolvedProfile); sl != nil {
			meta.SlackArchiveOnDestroy = sl.ArchiveOnDestroy
		}
		if len(clonedFromOverride) > 0 && clonedFromOverride[0] != "" {
			meta.ClonedFrom = clonedFromOverride[0]
		} else if os.Getenv("KM_REMOTE_CREATE") == "true" {
			// Remote create subprocess: preserve ClonedFrom from the "starting" record
			// written by runCreateRemote (otherwise this PutItem overwrites it).
			if existing, err := awspkg.ReadSandboxMetadataDynamo(ctx, dynamoClientCreate, sandboxTableName, sandboxID); err == nil && existing != nil && existing.ClonedFrom != "" {
				meta.ClonedFrom = existing.ClonedFrom
			}
		}
		if writeErr := awspkg.WriteSandboxMetadataDynamo(ctx, dynamoClientCreate, sandboxTableName, &meta); writeErr != nil {
			log.Warn().Err(writeErr).Str("sandbox_id", sandboxID).
				Msg("failed to write sandbox metadata to DynamoDB (non-fatal)")
		} else {
			if sandboxAlias != "" {
				fmt.Fprintf(os.Stderr, "  ✓ Metadata stored (alias: %s)\n", sandboxAlias)
			} else {
				fmt.Fprintf(os.Stderr, "  ✓ Metadata stored\n")
			}
		}

		// Phase 121 Plan 07: write the resolved action limits JSON to the sandbox row
		// so bridges (Slack, H1) can read it via FetchByChannel. Non-fatal.
		// Reuse the install limits already wired into network.InstallLimits so profile
		// and install defaults are resolved identically to what the compiler emitted.
		if resolvedAL := resolveActionLimitsJSON(resolvedProfile, network.InstallLimits); resolvedAL != "" {
			if alErr := awspkg.UpdateSandboxStringAttrDynamo(ctx, dynamoClientCreate, sandboxTableName, sandboxID, "action_limits", resolvedAL); alErr != nil {
				log.Warn().Err(alErr).Str("sandbox_id", sandboxID).
					Msg("failed to write action_limits to sandbox row (non-fatal)")
			} else {
				log.Debug().Str("sandbox_id", sandboxID).Msg("action_limits written to sandbox row")
			}
		}
	}

	// Step 11b: Store profile YAML in S3 so km destroy can load it for artifact upload.
	// When --ttl or --idle overrides were applied, upload the mutated profile so the
	// ttl-handler Lambda and destroy command see the overridden values.
	// Non-fatal: artifact upload in destroy will be skipped with a warning if unavailable.
	var profileYAMLBytes []byte
	if ttlOverride != "" || idleOverride != "" {
		// Serialize the mutated resolvedProfile so overrides are reflected in S3.
		mutatedYAML, marshalErr := yaml.Marshal(resolvedProfile)
		if marshalErr != nil {
			log.Warn().Err(marshalErr).Str("sandbox_id", sandboxID).
				Msg("failed to marshal mutated profile for S3 upload — falling back to raw file")
			profileYAMLBytes, _ = os.ReadFile(profilePath)
		} else {
			profileYAMLBytes = mutatedYAML
		}
	} else {
		profileYAMLBytes, _ = os.ReadFile(profilePath)
	}
	if len(profileYAMLBytes) > 0 {
		_, profilePutErr := s3Client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:      aws.String(artifactBucket),
			Key:         aws.String("artifacts/" + sandboxID + "/.km-profile.yaml"),
			Body:        bytes.NewReader(profileYAMLBytes),
			ContentType: aws.String("application/x-yaml"),
		})
		if profilePutErr != nil {
			log.Warn().Err(profilePutErr).Str("sandbox_id", sandboxID).
				Msg("failed to store profile in S3 (non-fatal — artifact upload in destroy may be skipped)")
		} else {
			log.Debug().Str("sandbox_id", sandboxID).Msg("profile stored in S3 for destroy retrieval")
		}
	}

	// Step 11c: Build and upload combined init script to S3.
	// This keeps user-data small (under 16KB) by offloading init to S3.
	if len(resolvedProfile.Spec.Execution.InitCommands) > 0 || len(resolvedProfile.Spec.Execution.InitScripts) > 0 {
		// Embedded init scripts (file contents inlined)
		profileDir := filepath.Dir(profilePath)
		var scripts []initScriptFile
		for _, scriptFile := range resolvedProfile.Spec.Execution.InitScripts {
			scriptPath := filepath.Join(profileDir, scriptFile)
			if _, statErr := os.Stat(scriptPath); os.IsNotExist(statErr) {
				scriptPath = filepath.Join(repoRoot, scriptFile)
			}
			scriptData, readErr := os.ReadFile(scriptPath)
			if readErr != nil {
				log.Warn().Err(readErr).Str("script", scriptFile).
					Msg("failed to read init script (non-fatal)")
				continue
			}
			scripts = append(scripts, initScriptFile{Name: filepath.Base(scriptFile), Body: scriptData})
		}

		initScript := buildInitScript(resolvedProfile.Spec.Execution.InitCommands, scripts)

		s3Key := fmt.Sprintf("artifacts/%s/km-init.sh", sandboxID)
		if _, putErr := s3Client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:      aws.String(artifactBucket),
			Key:         aws.String(s3Key),
			Body:        bytes.NewReader([]byte(initScript)),
			ContentType: aws.String("application/x-shellscript"),
		}); putErr != nil {
			log.Warn().Err(putErr).Msg("failed to upload init script to S3 (non-fatal)")
		} else {
			fmt.Fprintf(os.Stderr, "  ✓ Init script uploaded to S3 (%d bytes)\n", len(initScript))
		}
	}

	// Step 11d: Publish the resolved Slack channel ID to SSM Parameter Store at
	// /sandbox/{id}/slack-channel-id. The sandbox's cloud-init bootstrap (Phase
	// 67 gap closure in pkg/compiler/userdata.go) polls this path and the
	// operator-wide /km/slack/bridge-url and writes both into
	// /etc/profile.d/km-slack-runtime.sh.
	// Replaces the previous ssm:SendCommand path (denied by org-level SCP for
	// the application account). Non-fatal: sandbox is provisioned even on
	// PutParameter failure; the bootstrap WARN-logs and continues.
	if slackChannelID != "" {
		ssmClientForInject := ssm.NewFromConfig(awsCfg)
		ssmStoreForInject := &productionSSMParamStore{client: ssmClientForInject}
		putParamForInject := func(pctx context.Context, name, value string) error {
			_, err := ssmClientForInject.PutParameter(pctx, &ssm.PutParameterInput{
				Name:      aws.String(name),
				Value:     aws.String(value),
				Type:      ssmtypes.ParameterTypeString,
				Overwrite: aws.Bool(true),
			})
			return err
		}
		const (
			step11dSSMRetryMax   = 6
			step11dSSMRetryDelay = 5 * time.Second
		)
		runStep11dInject(ctx, ssmStoreForInject, putParamForInject, sandboxID, slackChannelID, step11dSSMRetryMax, step11dSSMRetryDelay, cfg.GetSsmPrefix())
	}

	// Step 11e: Provision per-sandbox SQS FIFO inbound queue (Phase 67-06).
	// Only runs when notifySlackInboundEnabled=true AND a per-sandbox channel was
	// created in Step 6c. The queue is created after Terraform apply so the EC2
	// instance ID is available for the SSM SendCommand env injection.
	// FATAL: failure rolls back the queue AND archives the Slack channel — km create
	// aborts (contrast with Step 11d which is non-fatal).
	if in := notificationSlackInbound(resolvedProfile); in != nil && in.Enabled != nil && *in.Enabled {
		sandboxDynamoClient := dynamodbpkg.NewFromConfig(awsCfg)
		step11eTableName := cfg.GetSandboxTableName()

		sqsRegion := resolvedProfile.Spec.Runtime.Region
		if sqsRegion == "" {
			sqsRegion = awsCfg.Region
		}
		sqsClientForInbound, sqsClientErr := awspkg.NewSQSClient(ctx, sqsRegion)
		if sqsClientErr != nil {
			// Roll back Slack channel on SQS client init failure.
			if slackChannelID != "" && slackPerSandbox {
				ssmClientForArchive := ssm.NewFromConfig(awsCfg)
				archiveBotToken, _ := (&productionSSMParamStore{client: ssmClientForArchive}).Get(ctx, cfg.GetSsmPrefix()+"slack/bot-token", true)
				if archiveBotToken != "" {
					archiveClient := slack.NewClient(archiveBotToken, nil)
					if archErr := archiveClient.ArchiveChannel(ctx, slackChannelID); archErr != nil {
						log.Warn().Err(archErr).Str("channel_id", slackChannelID).
							Msg("Step 11e rollback: failed to archive Slack channel")
					}
				}
			}
			return fmt.Errorf("km create: slack inbound provisioning (SQS client): %w", sqsClientErr)
		}

		ssmClientFor11e := ssm.NewFromConfig(awsCfg)
		ssmStoreFor11e := &productionSSMParamStore{client: ssmClientFor11e}
		// Fetch bridge URL once for the ready-announcement callback below.
		bridgeURLFor11e, _ := ssmStoreFor11e.Get(ctx, cfg.GetSsmPrefix()+"slack/bridge-url", false)

		// Phase 99.1: derive the shared (per-install) Slack-inbound DLQ ARN so the
		// new per-sandbox source queue carries a RedrivePolicy (poison-message
		// auto-eviction after 3 receives). Derive — do NOT call SQS — from region +
		// account ID + SlackInboundDLQName(prefix). When either region or account ID
		// is empty, leave DLQArn empty so provisioning stays dormant (no RedrivePolicy,
		// byte-identical to pre-99.1) rather than fabricating a partial ARN.
		slackDLQArn := ""
		if sqsRegion != "" && cfg.ApplicationAccountID != "" {
			slackDLQArn = awspkg.DLQArn(sqsRegion, cfg.ApplicationAccountID, awspkg.SlackInboundDLQName(cfg.GetResourcePrefix()))
		}
		step11eDeps := slackInboundDeps{
			Profile:   resolvedProfile,
			Cfg:       cfg,
			SandboxID: sandboxID,
			SQS:       sqsClientForInbound,
			DLQArn:    slackDLQArn,
			UpdateSandboxAttr: func(ictx context.Context, sid, attr, val string) error {
				return awspkg.UpdateSandboxStringAttrDynamo(ictx, sandboxDynamoClient, step11eTableName, sid, attr, val)
			},
			// Publish queue URL to SSM Parameter Store. The sandbox poller reads it
			// at startup with retry/backoff. SSM SendCommand is denied by an
			// org-level SCP for the application account, so we cannot inject the
			// value directly into the sandbox env file from this side.
			PutSSMParameter: func(ictx context.Context, name, val string) error {
				_, err := ssmClientFor11e.PutParameter(ictx, &ssm.PutParameterInput{
					Name:      aws.String(name),
					Value:     aws.String(val),
					Type:      ssmtypes.ParameterTypeString,
					Overwrite: aws.Bool(true),
				})
				return err
			},
			// Phase 67-07: ready announcement callbacks.
			PostOperatorSigned: makePostOperatorSigned(ssmClientFor11e, bridgeURLFor11e, cfg.GetResourcePrefix()),
			UpsertSlackThread: makeUpsertSlackThread(
				dynamodbpkg.NewFromConfig(awsCfg),
				cfg.GetSlackThreadsTableName(),
			),
		}

		inboundQueueURL, inboundErr := provisionSlackInboundQueue(ctx, step11eDeps)
		if inboundErr != nil {
			// Mirror Phase 63 channel-failure rollback: archive the per-sandbox channel.
			if slackChannelID != "" && slackPerSandbox {
				ssmClientForArchive := ssm.NewFromConfig(awsCfg)
				archiveBotToken, _ := (&productionSSMParamStore{client: ssmClientForArchive}).Get(ctx, cfg.GetSsmPrefix()+"slack/bot-token", true)
				if archiveBotToken != "" {
					archiveClient := slack.NewClient(archiveBotToken, nil)
					if archErr := archiveClient.ArchiveChannel(ctx, slackChannelID); archErr != nil {
						log.Warn().Err(archErr).Str("channel_id", slackChannelID).
							Msg("Step 11e rollback: failed to archive Slack channel")
					}
				}
			}
			return fmt.Errorf("km create: slack inbound provisioning: %w", inboundErr)
		}
		if inboundQueueURL != "" {
			log.Info().Str("sandbox_id", sandboxID).Str("queue_url", inboundQueueURL).
				Msg("Slack inbound queue provisioned")
		}

		// Phase 67-07: Post the "Sandbox ready" announcement to the per-sandbox channel.
		// Non-fatal: the sandbox is already provisioned; failure here does NOT abort km create.
		if slackChannelID != "" && slackPerSandbox {
			if annErr := postReadyAnnouncement(ctx, step11eDeps, slackChannelID); annErr != nil {
				log.Warn().Err(annErr).Str("sandbox_id", sandboxID).Msg("ready announcement error (non-fatal)")
			}
		}
	}

	// Step 11f: Provision per-sandbox GitHub inbound SQS FIFO queue (Phase 97-03).
	// Only runs when notification.github.inbound.enabled=true.
	// FATAL: failure rolls back the queue; km create aborts.
	if inbound := notificationGitHubInbound(resolvedProfile); inbound != nil && inbound.Enabled != nil && *inbound.Enabled {
		sandboxDynamoClientForGH := dynamodbpkg.NewFromConfig(awsCfg)
		step11fTableName := cfg.GetSandboxTableName()

		sqsRegionForGH := resolvedProfile.Spec.Runtime.Region
		if sqsRegionForGH == "" {
			sqsRegionForGH = awsCfg.Region
		}
		sqsClientForGH, sqsClientGHErr := awspkg.NewSQSClient(ctx, sqsRegionForGH)
		if sqsClientGHErr != nil {
			return fmt.Errorf("km create: github inbound provisioning (SQS client): %w", sqsClientGHErr)
		}

		ssmClientForGH := ssm.NewFromConfig(awsCfg)

		// Phase 99.1: derive the shared (per-install) GitHub-inbound DLQ ARN so the
		// new per-sandbox source queue carries a RedrivePolicy (poison-message
		// auto-eviction after 3 receives). Derive — do NOT call SQS — from region +
		// account ID + GitHubInboundDLQName(prefix). When either region or account ID
		// is empty, leave DLQArn empty so provisioning stays dormant (no RedrivePolicy,
		// byte-identical to pre-99.1) rather than fabricating a partial ARN.
		githubDLQArn := ""
		if sqsRegionForGH != "" && cfg.ApplicationAccountID != "" {
			githubDLQArn = awspkg.DLQArn(sqsRegionForGH, cfg.ApplicationAccountID, awspkg.GitHubInboundDLQName(cfg.GetResourcePrefix()))
		}
		step11fDeps := githubInboundDeps{
			Profile:   resolvedProfile,
			Cfg:       cfg,
			SandboxID: sandboxID,
			SQS:       sqsClientForGH,
			DLQArn:    githubDLQArn,
			UpdateSandboxAttr: func(ictx context.Context, sid, attr, val string) error {
				return awspkg.UpdateSandboxStringAttrDynamo(ictx, sandboxDynamoClientForGH, step11fTableName, sid, attr, val)
			},
			PutSSMParameter: func(ictx context.Context, name, val string) error {
				_, err := ssmClientForGH.PutParameter(ictx, &ssm.PutParameterInput{
					Name:      aws.String(name),
					Value:     aws.String(val),
					Type:      ssmtypes.ParameterTypeString,
					Overwrite: aws.Bool(true),
				})
				return err
			},
		}

		githubQueueURL, ghInboundErr := provisionGitHubInboundQueue(ctx, step11fDeps)
		if ghInboundErr != nil {
			return fmt.Errorf("km create: github inbound provisioning: %w", ghInboundErr)
		}
		if githubQueueURL != "" {
			log.Info().Str("sandbox_id", sandboxID).Str("queue_url", githubQueueURL).
				Msg("GitHub inbound queue provisioned")
		}
	}

	// Step 11g: Provision per-sandbox HackerOne inbound SQS FIFO queue (Phase 103-09).
	// Only runs when notification.h1.inbound.enabled=true (the dormancy gate — same
	// posture as the GitHub block above). FATAL: failure rolls back the queue; km create aborts.
	if inbound := notificationH1Inbound(resolvedProfile); inbound != nil && inbound.Enabled != nil && *inbound.Enabled {
		sandboxDynamoClientForH1 := dynamodbpkg.NewFromConfig(awsCfg)
		step11gTableName := cfg.GetSandboxTableName()

		sqsRegionForH1 := resolvedProfile.Spec.Runtime.Region
		if sqsRegionForH1 == "" {
			sqsRegionForH1 = awsCfg.Region
		}
		sqsClientForH1, sqsClientH1Err := awspkg.NewSQSClient(ctx, sqsRegionForH1)
		if sqsClientH1Err != nil {
			return fmt.Errorf("km create: h1 inbound provisioning (SQS client): %w", sqsClientH1Err)
		}

		ssmClientForH1 := ssm.NewFromConfig(awsCfg)

		// Phase 99.1 / 103-08: derive the shared (per-install) H1-inbound DLQ ARN so the
		// new per-sandbox source queue carries a RedrivePolicy (poison-message auto-eviction
		// after 3 receives). Derive — do NOT call SQS — from region + account ID +
		// H1InboundDLQName(prefix). When either region or account ID is empty, leave DLQArn
		// empty so provisioning stays dormant (no RedrivePolicy) rather than fabricating a
		// partial ARN.
		h1DLQArn := ""
		if sqsRegionForH1 != "" && cfg.ApplicationAccountID != "" {
			h1DLQArn = awspkg.DLQArn(sqsRegionForH1, cfg.ApplicationAccountID, awspkg.H1InboundDLQName(cfg.GetResourcePrefix()))
		}
		step11gDeps := h1InboundDeps{
			Profile:   resolvedProfile,
			Cfg:       cfg,
			SandboxID: sandboxID,
			SQS:       sqsClientForH1,
			DLQArn:    h1DLQArn,
			UpdateSandboxAttr: func(ictx context.Context, sid, attr, val string) error {
				return awspkg.UpdateSandboxStringAttrDynamo(ictx, sandboxDynamoClientForH1, step11gTableName, sid, attr, val)
			},
			PutSSMParameter: func(ictx context.Context, name, val string) error {
				_, err := ssmClientForH1.PutParameter(ictx, &ssm.PutParameterInput{
					Name:      aws.String(name),
					Value:     aws.String(val),
					Type:      ssmtypes.ParameterTypeString,
					Overwrite: aws.Bool(true),
				})
				return err
			},
		}

		h1QueueURL, h1InboundErr := provisionH1InboundQueue(ctx, step11gDeps)
		if h1InboundErr != nil {
			return fmt.Errorf("km create: h1 inbound provisioning: %w", h1InboundErr)
		}
		if h1QueueURL != "" {
			log.Info().Str("sandbox_id", sandboxID).Str("queue_url", h1QueueURL).
				Msg("HackerOne inbound queue provisioned")
		}
	}

	// Step 11h: Provision per-sandbox generic webhook inbound SQS FIFO queue (Phase 127).
	// Only runs when notification.webhook.inbound.enabled=true (the dormancy gate — same
	// posture as the GitHub/H1 blocks above). FATAL: failure rolls back the queue; km create aborts.
	if inbound := notificationWebhookInbound(resolvedProfile); inbound != nil && inbound.Enabled != nil && *inbound.Enabled {
		sandboxDynamoClientForWebhook := dynamodbpkg.NewFromConfig(awsCfg)
		step11hTableName := cfg.GetSandboxTableName()

		sqsRegionForWebhook := resolvedProfile.Spec.Runtime.Region
		if sqsRegionForWebhook == "" {
			sqsRegionForWebhook = awsCfg.Region
		}
		sqsClientForWebhook, sqsClientWebhookErr := awspkg.NewSQSClient(ctx, sqsRegionForWebhook)
		if sqsClientWebhookErr != nil {
			return fmt.Errorf("km create: webhook inbound provisioning (SQS client): %w", sqsClientWebhookErr)
		}

		ssmClientForWebhook := ssm.NewFromConfig(awsCfg)

		// Derive the shared (per-install) webhook-inbound DLQ ARN so the new
		// per-sandbox source queue carries a RedrivePolicy (poison-message
		// auto-eviction after 3 receives). Derive — do NOT call SQS — from region +
		// account ID + WebhookInboundDLQName(prefix). When either region or account ID
		// is empty, leave DLQArn empty so provisioning stays dormant (no RedrivePolicy)
		// rather than fabricating a partial ARN.
		webhookDLQArn := ""
		if sqsRegionForWebhook != "" && cfg.ApplicationAccountID != "" {
			webhookDLQArn = awspkg.DLQArn(sqsRegionForWebhook, cfg.ApplicationAccountID, awspkg.WebhookInboundDLQName(cfg.GetResourcePrefix()))
		}
		step11hDeps := webhookInboundDeps{
			Profile:   resolvedProfile,
			Cfg:       cfg,
			SandboxID: sandboxID,
			SQS:       sqsClientForWebhook,
			DLQArn:    webhookDLQArn,
			UpdateSandboxAttr: func(ictx context.Context, sid, attr, val string) error {
				return awspkg.UpdateSandboxStringAttrDynamo(ictx, sandboxDynamoClientForWebhook, step11hTableName, sid, attr, val)
			},
			PutSSMParameter: func(ictx context.Context, name, val string) error {
				_, err := ssmClientForWebhook.PutParameter(ictx, &ssm.PutParameterInput{
					Name:      aws.String(name),
					Value:     aws.String(val),
					Type:      ssmtypes.ParameterTypeString,
					Overwrite: aws.Bool(true),
				})
				return err
			},
		}

		webhookQueueURL, webhookInboundErr := provisionWebhookInboundQueue(ctx, step11hDeps)
		if webhookInboundErr != nil {
			return fmt.Errorf("km create: webhook inbound provisioning: %w", webhookInboundErr)
		}
		if webhookQueueURL != "" {
			log.Info().Str("sandbox_id", sandboxID).Str("queue_url", webhookQueueURL).
				Msg("Webhook inbound queue provisioned")
		}
	}

	// Step 12: Create EventBridge TTL schedule if TTL is configured.
	// Auto-discover Lambda ARN if not explicitly set.
	// Non-fatal: sandbox is provisioned; operator can re-schedule manually if this fails.
	ttlLambdaARN := cfg.TTLLambdaARN
	if ttlLambdaARN == "" && ttlExpiry != nil {
		// Auto-discover from the well-known Lambda function name.
		lambdaClient := lambda.NewFromConfig(awsCfg)
		fnOut, fnErr := lambdaClient.GetFunction(ctx, &lambda.GetFunctionInput{
			FunctionName: aws.String(cfg.GetResourcePrefix() + "-ttl-handler"),
		})
		if fnErr == nil {
			ttlLambdaARN = aws.ToString(fnOut.Configuration.FunctionArn)
			log.Debug().Str("arn", ttlLambdaARN).Msg("auto-discovered TTL handler Lambda ARN")
		} else {
			log.Warn().Err(fnErr).Msg("TTL handler Lambda not found — TTL schedule will not be created")
		}
	}
	// Auto-discover scheduler role ARN if not explicitly set.
	schedulerRoleARN := cfg.SchedulerRoleARN
	if schedulerRoleARN == "" && ttlExpiry != nil {
		iamClient := iampkg.NewFromConfig(awsCfg)
		roleOut, roleErr := iamClient.GetRole(ctx, &iampkg.GetRoleInput{
			RoleName: aws.String(cfg.GetResourcePrefix() + "-ttl-scheduler"),
		})
		if roleErr == nil {
			schedulerRoleARN = aws.ToString(roleOut.Role.Arn)
			log.Debug().Str("arn", schedulerRoleARN).Msg("auto-discovered TTL scheduler role ARN")
		} else {
			log.Warn().Err(roleErr).Msg("TTL scheduler role not found — run 'km init' to create it")
		}
	}
	if ttlExpiry != nil && ttlLambdaARN != "" && schedulerRoleARN != "" {
		schedInput := compiler.BuildTTLScheduleInput(sandboxID, *ttlExpiry, ttlLambdaARN, schedulerRoleARN, cfg.GetResourcePrefix())
		schedulerClient := scheduler.NewFromConfig(awsCfg)
		if err := awspkg.CreateTTLSchedule(ctx, schedulerClient, schedInput); err != nil {
			log.Error().Err(err).Str("sandbox_id", sandboxID).
				Msg("failed to create TTL schedule (non-fatal — sandbox is provisioned)")
		} else {
			fmt.Fprintf(os.Stderr, "  ✓ TTL schedule created (expires %s)\n", ttlExpiry.Local().Format("3:04 PM MST"))
			log.Info().Str("sandbox_id", sandboxID).Time("ttl_expiry", *ttlExpiry).
				Msg("TTL schedule created")
		}
	}

	// Step 12b: Write initial budget limits to DynamoDB if profile has a budget section.
	// Non-fatal: sandbox is provisioned even if budget write fails.
	if resolvedProfile.Spec.Budget != nil {
		tableName := cfg.BudgetTableName
		if tableName == "" {
			tableName = cfg.GetResourcePrefix() + "-budgets"
		}
		budgetClient := dynamodbpkg.NewFromConfig(awsCfg)

		var computeLimit, aiLimit float64
		if resolvedProfile.Spec.Budget.Compute != nil {
			computeLimit = resolvedProfile.Spec.Budget.Compute.MaxSpendUSD
		}
		if resolvedProfile.Spec.Budget.AI != nil {
			aiLimit = resolvedProfile.Spec.Budget.AI.MaxSpendUSD
		}
		warningThreshold := resolvedProfile.Spec.Budget.WarningThreshold
		if warningThreshold == 0 {
			warningThreshold = 0.80 // default 80%
		}

		if budgetErr := awspkg.SetBudgetLimits(ctx, budgetClient, tableName, sandboxID, computeLimit, aiLimit, warningThreshold); budgetErr != nil {
			log.Warn().Err(budgetErr).Str("sandbox_id", sandboxID).
				Msg("failed to write budget limits (non-fatal)")
		} else {
			log.Info().
				Str("sandbox_id", sandboxID).
				Float64("compute_limit", computeLimit).
				Float64("ai_limit", aiLimit).
				Float64("warning_threshold", warningThreshold).
				Msg("Budget limits set")
			fmt.Fprintf(os.Stderr, "  ✓ Budget: compute $%.2f, AI $%.2f, warning at %.0f%%\n",
				computeLimit, aiLimit, warningThreshold*100)
		}
	}

	// Step 12c: Deploy per-sandbox budget-enforcer Lambda + EventBridge schedule.
	// Non-fatal: consistent with the "km create budget init is non-fatal" pattern
	// established in Phase 06-06. Sandbox is provisioned even if enforcer deploy fails.
	if artifacts.BudgetEnforcerHCL != "" && launchTarget != nil {
		fmt.Fprintf(os.Stderr, "  - Budget enforcer skipped: %s\n", budgetEnforcerLinkedNote(launchTarget.LinkName))
	}
	if shouldDeployBudgetEnforcer(artifacts.BudgetEnforcerHCL, launchTarget) {
		budgetEnforcerDir := filepath.Join(sandboxDir, "budget-enforcer")
		if mkErr := os.MkdirAll(budgetEnforcerDir, 0o755); mkErr != nil {
			log.Warn().Err(mkErr).Str("sandbox_id", sandboxID).
				Msg("failed to create budget-enforcer directory (non-fatal)")
		} else {
			// Read instance_id and role_arn from the parent sandbox's terraform outputs.
			// These are needed by the budget-enforcer Lambda to stop instances and revoke IAM.
			outputs, outErr := runner.Output(ctx, sandboxDir)
			if outErr != nil {
				log.Warn().Err(outErr).Str("sandbox_id", sandboxID).
					Msg("failed to read sandbox outputs for budget-enforcer (non-fatal)")
			} else {
				// Terraform output -json wraps values as {"name": {"value": ...}}.
				// Extract instance_id from ec2spot_instances map and role_arn string.
				instanceID := extractOutputInstanceID(outputs)
				roleARN := extractOutputString(outputs, "iam_role_arn")

				// Write a separate HCL file with instance_id and role_arn for the budget-enforcer.
				// service.hcl is a locals{} block that can't have values appended after the
				// closing brace, so we write a sibling file that the budget-enforcer reads.
				outputsHCL := fmt.Sprintf("locals {\n  budget_enforcer_instance_id = \"%s\"\n  budget_enforcer_role_arn    = \"%s\"\n}\n", instanceID, roleARN)
				outputsPath := filepath.Join(sandboxDir, "sandbox-outputs.hcl")
				if writeErr := os.WriteFile(outputsPath, []byte(outputsHCL), 0o644); writeErr != nil {
					log.Warn().Err(writeErr).Msg("failed to write sandbox-outputs.hcl (non-fatal)")
				}

				log.Info().Str("instance_id", instanceID).Str("role_arn", roleARN).
					Msg("resolved sandbox outputs for budget-enforcer")
			}

			hclPath := filepath.Join(budgetEnforcerDir, "terragrunt.hcl")
			if writeErr := os.WriteFile(hclPath, []byte(artifacts.BudgetEnforcerHCL), 0o644); writeErr != nil {
				log.Warn().Err(writeErr).Str("sandbox_id", sandboxID).
					Msg("failed to write budget-enforcer/terragrunt.hcl (non-fatal)")
			} else {
				if beErr := runner.Apply(ctx, budgetEnforcerDir); beErr != nil {
					log.Warn().Err(beErr).Str("sandbox_id", sandboxID).
						Msg("budget-enforcer apply failed (non-fatal — sandbox is provisioned)")
				} else {
					fmt.Fprintf(os.Stderr, "  ✓ Budget enforcer Lambda deployed\n")
					log.Info().Str("sandbox_id", sandboxID).Msg("budget enforcer Lambda deployed")
				}
			}
		}
	}

	// Step 12d: Generate and store safe phrase for email override authorization.
	// The safe phrase is a 32-char random hex string stored in SSM at
	// /{resource_prefix}/sandbox/{id}/safe-phrase. It is shown once to the
	// operator here — never stored in profile YAML. Non-fatal: sandbox is
	// provisioned even if safe phrase generation fails.
	{
		buf := make([]byte, 16)
		if _, randErr := cryptorand.Read(buf); randErr != nil {
			log.Warn().Err(randErr).Str("sandbox_id", sandboxID).
				Msg("Step 12d: failed to generate safe phrase random bytes (non-fatal)")
		} else {
			phrase := hex.EncodeToString(buf)
			phrasePath := cfg.GetSsmPrefix() + "sandbox/" + sandboxID + "/safe-phrase"
			phraseSMSClient := ssm.NewFromConfig(awsCfg)
			kmsKeyARNForPhrase := os.Getenv("KM_PLATFORM_KMS_KEY_ARN")
			if kmsKeyARNForPhrase == "" {
				kmsKeyARNForPhrase = cfg.GetPlatformKMSAlias()
			}
			_, phraseErr := phraseSMSClient.PutParameter(ctx, &ssm.PutParameterInput{
				Name:      aws.String(phrasePath),
				Value:     aws.String(phrase),
				Type:      ssmtypes.ParameterTypeSecureString,
				KeyId:     aws.String(kmsKeyARNForPhrase),
				Overwrite: aws.Bool(true),
			})
			if phraseErr != nil {
				log.Warn().Err(phraseErr).Str("sandbox_id", sandboxID).
					Msg("Step 12d: failed to store safe phrase in SSM (non-fatal)")
			} else {
				fmt.Fprintf(os.Stderr, "  ✓ Safe phrase: %s\n", phrase)
				fmt.Printf("    Email: %s@%s\n", sandboxID, cfg.GetEmailDomain())
				log.Info().Str("sandbox_id", sandboxID).
					Msg("Step 12d: safe phrase stored in SSM")
			}
		}
	}

	// Step 13a: Generate GitHub App installation token and write to SSM.
	// Guarded by sourceAccess.github with non-empty allowedRepos — deny-by-default
	// ensures empty repos is treated the same as no github config.
	// Non-fatal: sandbox is provisioned even if GitHub token generation fails.
	var resolvedInstallationID string
	if resolvedProfile.Spec.SourceAccess.GitHub != nil && len(resolvedProfile.Spec.SourceAccess.GitHub.AllowedRepos) > 0 {
		ssmClient := ssm.NewFromConfig(awsCfg)
		kmsKeyARN := os.Getenv("KM_PLATFORM_KMS_KEY_ARN")
		if kmsKeyARN == "" {
			kmsKeyARN = cfg.GetPlatformKMSAlias()
		}
		gh := resolvedProfile.Spec.SourceAccess.GitHub
		// Pass the github-inbound write permission verb set so the token can post
		// comments and reviews back (Pitfall 6 fix — Phase 97, plan 02).
		// CompilePermissions maps: comment→issues:write, review→pull_requests:write,
		// push→contents:write, checks→checks:write. The result is the github-inbound
		// write set {issues:write, pull_requests:write, contents:write, checks:write}.
		githubWriteVerbs := []string{"comment", "review", "push", "checks"}
		instID, tokenErr := generateAndStoreGitHubToken(ctx, ssmClient, sandboxID, kmsKeyARN, gh.AllowedRepos, githubWriteVerbs, cfg.GetSsmPrefix())
		if tokenErr != nil {
			var ambig *ErrAmbiguousInstallation
			switch {
			case errors.Is(tokenErr, ErrGitHubNotConfigured):
				fmt.Printf("  ⊘ GitHub token: skipped (not configured)\n")
			case errors.As(tokenErr, &ambig):
				// Loud warning — operator has multiple per-owner installations
				// configured but allowedRepos is wildcard-only, so we cannot
				// pick one safely. Surface both fix paths.
				fmt.Fprintf(os.Stderr, "  ⚠ GitHub token: skipped — ambiguous installation\n")
				fmt.Fprintf(os.Stderr, "    Candidates: %s\n", strings.Join(ambig.Candidates, ", "))
				fmt.Fprintf(os.Stderr, "    Fix: either (a) set /km/config/github/installation-id in SSM to pick one,\n")
				fmt.Fprintf(os.Stderr, "         or  (b) add an owner-prefixed entry like %q to spec.sourceAccess.github.allowedRepos\n",
					ambig.Candidates[0]+"/*")
				log.Warn().Strs("candidates", ambig.Candidates).Str("sandbox_id", sandboxID).
					Msg("Step 13a: GitHub App installation ambiguous — token not generated (non-fatal)")
			default:
				log.Warn().Err(tokenErr).Str("sandbox_id", sandboxID).
					Msg("Step 13a: GitHub App token generation failed (non-fatal — sandbox is provisioned)")
			}
		} else {
			resolvedInstallationID = instID
			fmt.Fprintf(os.Stderr, "  ✓ GitHub token stored in SSM\n")
		}
	}

	// Step 13b: Deploy github-token/ Terragrunt directory.
	// Non-fatal: consistent with budget-enforcer pattern from Phase 06-06.
	// Sandbox is provisioned even if github-token Lambda deploy fails.
	// Inject the resolved installation ID into the compiled HCL so the
	// EventBridge Scheduler event carries the correct per-sandbox value.
	if artifacts.GitHubTokenHCL != "" {
		if resolvedInstallationID != "" {
			artifacts.GitHubTokenHCL = strings.Replace(
				artifacts.GitHubTokenHCL,
				`installation_id      = ""`,
				fmt.Sprintf(`installation_id      = "%s"`, resolvedInstallationID),
				1,
			)
		}
		githubTokenDir := filepath.Join(sandboxDir, "github-token")
		if mkErr := os.MkdirAll(githubTokenDir, 0o755); mkErr != nil {
			log.Warn().Err(mkErr).Str("sandbox_id", sandboxID).
				Msg("Step 13b: failed to create github-token directory (non-fatal)")
		} else {
			hclPath := filepath.Join(githubTokenDir, "terragrunt.hcl")
			if writeErr := os.WriteFile(hclPath, []byte(artifacts.GitHubTokenHCL), 0o644); writeErr != nil {
				log.Warn().Err(writeErr).Str("sandbox_id", sandboxID).
					Msg("Step 13b: failed to write github-token/terragrunt.hcl (non-fatal)")
			} else {
				if ghErr := runner.Apply(ctx, githubTokenDir); ghErr != nil {
					log.Warn().Err(ghErr).Str("sandbox_id", sandboxID).
						Msg("Step 13b: github-token apply failed (non-fatal — sandbox is provisioned)")
				} else {
					fmt.Fprintf(os.Stderr, "  ✓ GitHub token refresher Lambda deployed\n")
					log.Info().Str("sandbox_id", sandboxID).Msg("github-token refresher Lambda deployed")
				}
			}
		}
	}

	// Step 13: Provision SES email identity for the sandbox.
	// Non-fatal: sandbox is still usable without email.
	emailDomain := cfg.GetEmailDomain()
	sesClient := sesv2.NewFromConfig(awsCfg)
	emailAddr, emailErr := awspkg.ProvisionSandboxEmail(ctx, sesClient, sandboxID, emailDomain)
	if emailErr != nil {
		log.Warn().Err(emailErr).Msg("failed to provision sandbox email (non-fatal)")
	} else {
		fmt.Fprintf(os.Stderr, "  ✓ Email: %s\n", emailAddr)
		log.Info().Str("email", emailAddr).Msg("sandbox email provisioned")
	}

	fmt.Println()
	fmt.Println(strings.Repeat("─", 50))
	elapsed := time.Since(createStart).Round(time.Second)
	fmt.Printf("Sandbox #%d %s created successfully. (%s)\n", assignedNum, sandboxID, elapsed)
	if ttlExpiry != nil {
		fmt.Printf("  TTL: %s (expires %s)\n", resolvedProfile.Spec.Lifecycle.TTL, ttlExpiry.Local().Format("3:04:05 PM MST"))
	}

	// Step 14: Send lifecycle notification if operator email is configured.
	operatorEmail := cfg.OperatorEmail
	if operatorEmail == "" {
		operatorEmail = os.Getenv("KM_OPERATOR_EMAIL")
	}
	if operatorEmail != "" {
		profileName := ""
		ttl := ""
		if resolvedProfile.Metadata.Name != "" {
			profileName = resolvedProfile.Metadata.Name
		}
		if !isTTLDisabled(resolvedProfile.Spec.Lifecycle.TTL) {
			ttl = resolvedProfile.Spec.Lifecycle.TTL
		}
		if err := awspkg.SendCreateNotification(ctx, sesClient, operatorEmail, sandboxID, emailDomain, cfg.GetResourcePrefix(), profileName, ttl); err != nil {
			log.Warn().Err(err).Msg("failed to send created notification (non-fatal)")
		}
	}

	// Step 15: Provision sandbox identity (Ed25519 signing key + DynamoDB public key).
	// Non-fatal: sandbox is provisioned even if identity setup fails.
	// Only runs when profile has an email section (email policy configured).
	if resolvedProfile.Spec.Email != nil {
		identitySMSClient := ssm.NewFromConfig(awsCfg)
		// KMS key alias: use platform KMS key ARN when set; fallback to cfg.GetPlatformKMSAlias().
		// Same approach as Step 13a GitHub token provisioning.
		kmsKeyAlias := os.Getenv("KM_PLATFORM_KMS_KEY_ARN")
		if kmsKeyAlias == "" {
			kmsKeyAlias = cfg.GetPlatformKMSAlias()
		}

		pubKey, identErr := awspkg.GenerateSandboxIdentity(ctx, identitySMSClient, cfg.GetResourcePrefix(), sandboxID, kmsKeyAlias)
		if identErr != nil {
			log.Warn().Err(identErr).Str("sandbox_id", sandboxID).
				Msg("failed to provision sandbox identity (non-fatal)")
		} else {
			// Conditionally generate X25519 encryption key if profile requires/allows encryption.
			var encPubKey *[32]byte
			enc := resolvedProfile.Spec.Email.Encryption
			if enc == "optional" || enc == "required" {
				encPubKey, identErr = awspkg.GenerateEncryptionKey(ctx, identitySMSClient, cfg.GetResourcePrefix(), sandboxID, kmsKeyAlias)
				if identErr != nil {
					log.Warn().Err(identErr).Str("sandbox_id", sandboxID).
						Msg("failed to generate encryption key (non-fatal — signing key still published)")
				}
			}

			// Publish identity to DynamoDB.
			identityTableName := cfg.IdentityTableName
			if identityTableName == "" {
				identityTableName = cfg.GetResourcePrefix() + "-identities"
			}
			identityEmailAddr := fmt.Sprintf("%s@%s", sandboxID, emailDomain)
			dynamoIdentClient := dynamodbpkg.NewFromConfig(awsCfg)
			signing := resolvedProfile.Spec.Email.Signing
			verifyInbound := resolvedProfile.Spec.Email.VerifyInbound
			encryption := resolvedProfile.Spec.Email.Encryption
			alias := aliasOverride
			if alias == "" {
				alias = resolvedProfile.Spec.Email.Alias
			}
			allowedSenders := resolvedProfile.Spec.Email.AllowedSenders
			if pubErr := awspkg.PublishIdentity(ctx, dynamoIdentClient, identityTableName, sandboxID, identityEmailAddr, pubKey, encPubKey, signing, verifyInbound, encryption, alias, allowedSenders); pubErr != nil {
				log.Warn().Err(pubErr).Str("sandbox_id", sandboxID).
					Msg("failed to publish identity to DynamoDB (non-fatal)")
			} else {
				log.Info().Str("sandbox_id", sandboxID).Msg("sandbox identity provisioned and published")
				fmt.Fprintf(os.Stderr, "  ✓ Identity: Ed25519 key pair provisioned\n")
			}
		}
	}

	return nil
}

// runCreateDocker handles the full docker create workflow.
// It provisions a local sandbox via Docker Compose without any Terragrunt involvement.
// Steps: create sandbox dir, create IAM roles via SDK, assume roles for scoped creds,
// inject credentials into compose YAML, write docker-compose.yml, run docker compose up -d,
// write S3 metadata, write MLflow run record.
func runCreateDocker(ctx context.Context, cfg *config.Config, awsCfg aws.Config, resolvedProfile *profile.SandboxProfile, sandboxID string, artifacts *compiler.CompiledArtifacts, verbose bool, noBedrock bool, aliasOverride string, assignedNum int) error {
	createStart := time.Now()
	fmt.Printf("\nProvisioning docker sandbox %s...\n", sandboxID)

	// Step D1: Create sandbox directory ~/.km/sandboxes/{sandboxID}/
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("get home directory: %w", err)
	}
	sandboxLocalDir := filepath.Join(homeDir, ".km", "sandboxes", sandboxID)
	if err := os.MkdirAll(sandboxLocalDir, 0o700); err != nil {
		return fmt.Errorf("create sandbox local directory %s: %w", sandboxLocalDir, err)
	}
	fmt.Fprintf(os.Stderr, "  ✓ Sandbox directory created: %s\n", sandboxLocalDir)

	// Step D2: Get current AWS region and account ID for role naming.
	region := resolvedProfile.Spec.Runtime.Region
	if region == "" {
		region = awsCfg.Region
	}
	if region == "" {
		region = "us-east-1"
	}
	stsClient := sts.NewFromConfig(awsCfg)
	callerIDOut, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return fmt.Errorf("get caller identity for docker role creation: %w", err)
	}
	accountID := aws.ToString(callerIDOut.Account)

	// Step D3: Create IAM roles via SDK (not Terraform).
	iamClient := iampkg.NewFromConfig(awsCfg)
	sandboxRoleName := fmt.Sprintf("km-docker-%s-%s", sandboxID, region)
	sidecarRoleName := fmt.Sprintf("km-sidecar-%s-%s", sandboxID, region)

	// Trust policy allows both ec2.amazonaws.com and the operator account for STS AssumeRole.
	sandboxTrustPolicy := fmt.Sprintf(`{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {"Service": "ec2.amazonaws.com"},
      "Action": "sts:AssumeRole"
    },
    {
      "Effect": "Allow",
      "Principal": {"AWS": "arn:aws:iam::%s:root"},
      "Action": "sts:AssumeRole"
    }
  ]
}`, accountID)

	sidecarTrustPolicy := fmt.Sprintf(`{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {"AWS": "arn:aws:iam::%s:root"},
      "Action": "sts:AssumeRole"
    }
  ]
}`, accountID)

	// Create sandbox role.
	sandboxRoleOut, sandboxRoleErr := iamClient.CreateRole(ctx, &iampkg.CreateRoleInput{
		RoleName:                 aws.String(sandboxRoleName),
		AssumeRolePolicyDocument: aws.String(sandboxTrustPolicy),
		Description:              aws.String(fmt.Sprintf("km docker sandbox role for %s", sandboxID)),
		Tags: []iamtypes.Tag{
			{Key: aws.String("km:sandbox-id"), Value: aws.String(sandboxID)},
			{Key: aws.String("km:substrate"), Value: aws.String("docker")},
		},
	})
	if sandboxRoleErr != nil {
		log.Warn().Err(sandboxRoleErr).Str("role", sandboxRoleName).Msg("failed to create sandbox IAM role (non-fatal)")
	} else {
		fmt.Fprintf(os.Stderr, "  ✓ IAM role created: %s\n", sandboxRoleName)
		// Attach inline policy scoping the sandbox role to its own resources.
		sandboxArtifactBucket := cfg.ArtifactsBucket
		if sandboxArtifactBucket == "" {
			sandboxArtifactBucket = os.Getenv("KM_ARTIFACTS_BUCKET")
		}
		var policyStatements []string
		if !noBedrock {
			policyStatements = append(policyStatements, `{
      "Effect": "Allow",
      "Action": ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"],
      "Resource": "*"
    }`)
		}
		policyStatements = append(policyStatements, fmt.Sprintf(`{
      "Effect": "Allow",
      "Action": ["ssm:GetParameter", "ssm:GetParameters", "ssm:GetParametersByPath"],
      "Resource": "arn:aws:ssm:%s:%s:parameter/%s/sandbox/%s/*"
    }`, region, accountID, cfg.GetResourcePrefix(), sandboxID))
		policyStatements = append(policyStatements, fmt.Sprintf(`{
      "Effect": "Allow",
      "Action": ["s3:PutObject", "s3:GetObject"],
      "Resource": "arn:aws:s3:::%s/sandboxes/%s/*"
    }`, sandboxArtifactBucket, sandboxID))
		sandboxPolicyDoc := fmt.Sprintf(`{
  "Version": "2012-10-17",
  "Statement": [
    %s
  ]
}`, strings.Join(policyStatements, ",\n    "))
		_, putErr := iamClient.PutRolePolicy(ctx, &iampkg.PutRolePolicyInput{
			RoleName:       aws.String(sandboxRoleName),
			PolicyName:     aws.String("km-sandbox-inline"),
			PolicyDocument: aws.String(sandboxPolicyDoc),
		})
		if putErr != nil {
			log.Warn().Err(putErr).Str("role", sandboxRoleName).Msg("failed to attach inline policy to sandbox role (non-fatal)")
		}
	}

	// Create sidecar role.
	sidecarRoleOut, sidecarRoleErr := iamClient.CreateRole(ctx, &iampkg.CreateRoleInput{
		RoleName:                 aws.String(sidecarRoleName),
		AssumeRolePolicyDocument: aws.String(sidecarTrustPolicy),
		Description:              aws.String(fmt.Sprintf("km docker sidecar role for %s", sandboxID)),
		Tags: []iamtypes.Tag{
			{Key: aws.String("km:sandbox-id"), Value: aws.String(sandboxID)},
			{Key: aws.String("km:substrate"), Value: aws.String("docker")},
		},
	})
	if sidecarRoleErr != nil {
		log.Warn().Err(sidecarRoleErr).Str("role", sidecarRoleName).Msg("failed to create sidecar IAM role (non-fatal)")
	} else {
		fmt.Fprintf(os.Stderr, "  ✓ IAM role created: %s\n", sidecarRoleName)
		// Sidecar role inline policy: DynamoDB budget table + S3 audit/OTEL prefix.
		artifactBucket := cfg.ArtifactsBucket
		if artifactBucket == "" {
			artifactBucket = os.Getenv("KM_ARTIFACTS_BUCKET")
		}
		sidecarPolicyDoc := fmt.Sprintf(`{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem"],
      "Resource": "arn:aws:dynamodb:%s:%s:table/km-budget-%s"
    },
    {
      "Effect": "Allow",
      "Action": ["s3:PutObject", "s3:GetObject"],
      "Resource": "arn:aws:s3:::%s/audit/%s/*"
    }
  ]
}`, region, accountID, sandboxID, artifactBucket, sandboxID)
		_, putErr := iamClient.PutRolePolicy(ctx, &iampkg.PutRolePolicyInput{
			RoleName:       aws.String(sidecarRoleName),
			PolicyName:     aws.String("km-sidecar-inline"),
			PolicyDocument: aws.String(sidecarPolicyDoc),
		})
		if putErr != nil {
			log.Warn().Err(putErr).Str("role", sidecarRoleName).Msg("failed to attach inline policy to sidecar role (non-fatal)")
		}
	}

	// Step D4: Wait for roles to propagate (IAM eventual consistency — Pitfall 4).
	// Poll GetRole until available, then wait additional 5s before AssumeRole.
	sandboxRoleARN := ""
	sidecarRoleARN := ""
	if sandboxRoleErr == nil && sandboxRoleOut.Role != nil {
		sandboxRoleARN = aws.ToString(sandboxRoleOut.Role.Arn)
		// Poll until role is reachable.
		for i := 0; i < 10; i++ {
			_, pollErr := iamClient.GetRole(ctx, &iampkg.GetRoleInput{RoleName: aws.String(sandboxRoleName)})
			if pollErr == nil {
				break
			}
			sleep(2 * time.Second)
		}
	}
	if sidecarRoleErr == nil && sidecarRoleOut.Role != nil {
		sidecarRoleARN = aws.ToString(sidecarRoleOut.Role.Arn)
		// Poll until role is reachable.
		for i := 0; i < 10; i++ {
			_, pollErr := iamClient.GetRole(ctx, &iampkg.GetRoleInput{RoleName: aws.String(sidecarRoleName)})
			if pollErr == nil {
				break
			}
			sleep(2 * time.Second)
		}
	}
	// Step D6: Inject role ARNs into compose YAML.
	// Credentials are handled by cred-refresh sidecar (mounts host ~/.aws).
	composeYAML := artifacts.DockerComposeYAML
	composeYAML = strings.ReplaceAll(composeYAML, "PLACEHOLDER_SANDBOX_ROLE_ARN", sandboxRoleARN)
	composeYAML = strings.ReplaceAll(composeYAML, "PLACEHOLDER_SIDECAR_ROLE_ARN", sidecarRoleARN)

	// Step D6.5: Generate MITM CA cert for docker substrate.
	// The http-proxy sidecar reads KM_PROXY_CA_CERT (base64 PEM with cert+key).
	// The main container installs the cert portion into the OS trust store.
	caCertPEM, caKeyPEM, caErr := generateSelfSignedCA("km-proxy-ca")
	if caErr != nil {
		log.Warn().Err(caErr).Msg("failed to generate proxy CA cert (non-fatal, MITM inspection disabled)")
		composeYAML = strings.ReplaceAll(composeYAML, "PLACEHOLDER_PROXY_CA_B64", "")
	} else {
		// Proxy needs both cert+key concatenated, base64-encoded.
		combined := append(caCertPEM, caKeyPEM...)
		caB64 := base64.StdEncoding.EncodeToString(combined)
		composeYAML = strings.ReplaceAll(composeYAML, "PLACEHOLDER_PROXY_CA_B64", caB64)

		// Write cert to sandbox dir so main container can install it.
		certPath := filepath.Join(sandboxLocalDir, "km-proxy-ca.crt")
		if writeErr := os.WriteFile(certPath, caCertPEM, 0o644); writeErr != nil {
			log.Warn().Err(writeErr).Msg("failed to write CA cert file")
		}
		fmt.Fprintf(os.Stderr, "  ✓ MITM proxy CA cert generated\n")
	}

	// Step D7: Write docker-compose.yml to sandbox directory.
	composeFilePath := filepath.Join(sandboxLocalDir, "docker-compose.yml")
	if err := os.WriteFile(composeFilePath, []byte(composeYAML), 0o600); err != nil {
		return fmt.Errorf("write docker-compose.yml: %w", err)
	}
	fmt.Fprintf(os.Stderr, "  ✓ docker-compose.yml written to %s\n", composeFilePath)

	// Step D7b: Write km-audit-init.sh — creates named pipe and shell audit hook.
	auditInitPath := filepath.Join(sandboxLocalDir, "km-audit-init.sh")
	auditInitScript := compiler.GenerateAuditInitScript(sandboxID)
	if err := os.WriteFile(auditInitPath, []byte(auditInitScript), 0o755); err != nil {
		return fmt.Errorf("write km-audit-init.sh: %w", err)
	}

	// Step D8: Write .km-ttl file with TTL expiry timestamp (ISO8601).
	now := time.Now().UTC()
	if !isTTLDisabled(resolvedProfile.Spec.Lifecycle.TTL) {
		if d, parseErr := time.ParseDuration(resolvedProfile.Spec.Lifecycle.TTL); parseErr == nil {
			ttlExpiry := now.Add(d)
			ttlPath := filepath.Join(sandboxLocalDir, ".km-ttl")
			if writeErr := os.WriteFile(ttlPath, []byte(ttlExpiry.Format(time.RFC3339)), 0o600); writeErr != nil {
				log.Warn().Err(writeErr).Str("sandbox_id", sandboxID).Msg("failed to write .km-ttl file (non-fatal)")
			}
		}
	}

	// Step D8.5: ECR docker login so compose can pull images.
	ecrRegistry := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", accountID, region)
	ecrLoginCmd := exec.CommandContext(ctx, "bash", "-c",
		fmt.Sprintf("aws ecr get-login-password --region %s --profile klanker-terraform | docker login --username AWS --password-stdin %s", region, ecrRegistry))
	if out, loginErr := ecrLoginCmd.CombinedOutput(); loginErr != nil {
		log.Warn().Err(loginErr).Str("output", string(out)).Msg("ECR docker login failed (non-fatal, images may fail to pull)")
	}

	// Step D9: Run `docker compose up -d`.
	// Use DockerComposeExecFunc (package-level var) so tests can override.
	if err := DockerComposeExecFunc(ctx, sandboxID, composeFilePath, verbose); err != nil {
		// Keep sandbox dir for debugging — user runs km destroy to clean up.
		fmt.Printf("  [warn] docker compose up failed — sandbox dir preserved at %s\n", sandboxLocalDir)
		return fmt.Errorf("docker compose up failed for sandbox %s: %w", sandboxID, err)
	}
	fmt.Fprintf(os.Stderr, "  ✓ docker compose up -d completed\n")

	// Step D10: Write S3 metadata so km list/status work unchanged.
	artifactBucket := cfg.ArtifactsBucket
	if artifactBucket == "" {
		artifactBucket = os.Getenv("KM_ARTIFACTS_BUCKET")
	}
	s3Client := s3.NewFromConfig(awsCfg)

	// Write MLflow run record (non-fatal).
	mlflowRun := awspkg.MLflowRun{
		SandboxID:   sandboxID,
		ProfileName: resolvedProfile.Metadata.Name,
		Substrate:   string(resolvedProfile.Spec.Runtime.Substrate),
		Region:      region,
		TTL:         resolvedProfile.Spec.Lifecycle.TTL,
		StartTime:   now,
		Experiment:  "klanker-maker",
	}
	if mlflowErr := awspkg.WriteMLflowRun(ctx, s3Client, artifactBucket, mlflowRun); mlflowErr != nil {
		log.Warn().Err(mlflowErr).Str("sandbox_id", sandboxID).Msg("failed to write MLflow run record (non-fatal)")
	}

	// Write sandbox metadata to DynamoDB (Docker substrate also uses DynamoDB — user explicitly required this).
	{
		var ttlExpiry *time.Time
		if !isTTLDisabled(resolvedProfile.Spec.Lifecycle.TTL) {
			if d, parseErr := time.ParseDuration(resolvedProfile.Spec.Lifecycle.TTL); parseErr == nil {
				t := now.Add(d)
				ttlExpiry = &t
			}
		}
		dockerTableName := cfg.GetSandboxTableName()
		dockerDynamoClient := dynamodbpkg.NewFromConfig(awsCfg)

		sandboxAlias := aliasOverride

		meta := awspkg.SandboxMetadata{
			SandboxID:      sandboxID,
			ProfileName:    resolvedProfile.Metadata.Name,
			Substrate:      "docker",
			Region:         region,
			CreatedAt:      now,
			TTLExpiry:      ttlExpiry,
			IdleTimeout:    resolvedProfile.Spec.Lifecycle.IdleTimeout,
			MaxLifetime:    resolvedProfile.Spec.Lifecycle.MaxLifetime,
			TeardownPolicy: resolvedProfile.Spec.Lifecycle.TeardownPolicy,
			CreatedBy:      "cli",
			Alias:          sandboxAlias,
		}
		if writeErr := awspkg.WriteSandboxMetadataDynamo(ctx, dockerDynamoClient, dockerTableName, &meta); writeErr != nil {
			log.Warn().Err(writeErr).Str("sandbox_id", sandboxID).Msg("failed to write sandbox metadata to DynamoDB (non-fatal)")
		} else {
			if sandboxAlias != "" {
				fmt.Fprintf(os.Stderr, "  ✓ Metadata stored (alias: %s)\n", sandboxAlias)
			} else {
				fmt.Fprintf(os.Stderr, "  ✓ Metadata stored (substrate=docker)\n")
			}
		}
	}

	// Step D10.5: Provision sandbox identity (Ed25519 signing key + DynamoDB public key).
	// Non-fatal: sandbox is provisioned even if identity setup fails.
	// Only runs when profile has an email section (email policy configured).
	if resolvedProfile.Spec.Email != nil {
		identitySSMClient := ssm.NewFromConfig(awsCfg)
		kmsKeyAlias := os.Getenv("KM_PLATFORM_KMS_KEY_ARN")
		if kmsKeyAlias == "" {
			kmsKeyAlias = cfg.GetPlatformKMSAlias()
		}

		pubKey, identErr := awspkg.GenerateSandboxIdentity(ctx, identitySSMClient, cfg.GetResourcePrefix(), sandboxID, kmsKeyAlias)
		if identErr != nil {
			log.Warn().Err(identErr).Str("sandbox_id", sandboxID).
				Msg("failed to provision sandbox identity (non-fatal)")
		} else {
			// Conditionally generate X25519 encryption key if profile requires/allows encryption.
			var encPubKey *[32]byte
			enc := resolvedProfile.Spec.Email.Encryption
			if enc == "optional" || enc == "required" {
				encPubKey, identErr = awspkg.GenerateEncryptionKey(ctx, identitySSMClient, cfg.GetResourcePrefix(), sandboxID, kmsKeyAlias)
				if identErr != nil {
					log.Warn().Err(identErr).Str("sandbox_id", sandboxID).
						Msg("failed to generate encryption key (non-fatal — signing key still published)")
				}
			}

			// Publish identity to DynamoDB.
			// Derive email domain the same way as Step 13 in the main create path.
			emailDomain := cfg.GetEmailDomain()
			identityTableName := cfg.IdentityTableName
			if identityTableName == "" {
				identityTableName = cfg.GetResourcePrefix() + "-identities"
			}
			identityEmailAddr := fmt.Sprintf("%s@%s", sandboxID, emailDomain)
			dynamoIdentClient := dynamodbpkg.NewFromConfig(awsCfg)
			signing := resolvedProfile.Spec.Email.Signing
			verifyInbound := resolvedProfile.Spec.Email.VerifyInbound
			encryption := resolvedProfile.Spec.Email.Encryption
			alias := aliasOverride
			if alias == "" {
				alias = resolvedProfile.Spec.Email.Alias
			}
			allowedSenders := resolvedProfile.Spec.Email.AllowedSenders
			if pubErr := awspkg.PublishIdentity(ctx, dynamoIdentClient, identityTableName, sandboxID, identityEmailAddr, pubKey, encPubKey, signing, verifyInbound, encryption, alias, allowedSenders); pubErr != nil {
				log.Warn().Err(pubErr).Str("sandbox_id", sandboxID).
					Msg("failed to publish identity to DynamoDB (non-fatal)")
			} else {
				log.Info().Str("sandbox_id", sandboxID).Msg("sandbox identity provisioned and published")
				fmt.Fprintf(os.Stderr, "  ✓ Identity: Ed25519 key pair provisioned\n")
			}
		}
	}

	// Step D11: Print success banner.
	elapsed := time.Since(createStart).Round(time.Second)
	fmt.Println()
	fmt.Println(strings.Repeat("─", 50))
	fmt.Printf("Sandbox #%d %s created successfully (docker). (%s)\n", assignedNum, sandboxID, elapsed)
	if !isTTLDisabled(resolvedProfile.Spec.Lifecycle.TTL) {
		if d, err := time.ParseDuration(resolvedProfile.Spec.Lifecycle.TTL); err == nil {
			ttlExpiry := now.Add(d)
			fmt.Printf("  TTL: %s (expires %s)\n", resolvedProfile.Spec.Lifecycle.TTL, ttlExpiry.Local().Format("3:04:05 PM MST"))
		}
	}
	if aliasOverride != "" {
		fmt.Printf("  Hint: km shell %s\n", aliasOverride)
	} else {
		fmt.Printf("  Hint: km shell %s\n", sandboxID)
	}

	return nil
}

// DockerComposeExecFunc is the package-level function for running docker compose up -d.
// Tests can replace this variable to avoid actually running docker.
var DockerComposeExecFunc = func(ctx context.Context, sandboxID, composeFilePath string, verbose bool) error {
	return runDockerComposeUp(ctx, sandboxID, composeFilePath, verbose)
}

// runDockerComposeUp runs `docker compose -f {path} -p km-{sandboxID} up -d`.
// generateSelfSignedCA creates an ephemeral CA certificate and private key for MITM proxy.
// Returns PEM-encoded cert and key as separate byte slices.
func generateSelfSignedCA(cn string) (certPEM []byte, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate CA key: %w", err)
	}

	serial, _ := cryptorand.Int(cryptorand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"klankermaker"}},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
	}

	certDER, err := x509.CreateCertificate(cryptorand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("create CA cert: %w", err)
	}

	var certBuf, keyBuf bytes.Buffer
	pem.Encode(&certBuf, &pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyDER, _ := x509.MarshalECPrivateKey(key)
	pem.Encode(&keyBuf, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	return certBuf.Bytes(), keyBuf.Bytes(), nil
}

func runDockerComposeUp(ctx context.Context, sandboxID, composeFilePath string, verbose bool) error {
	args := []string{"compose", "-f", composeFilePath, "-p", "km-" + sandboxID, "up", "-d"}
	dockerCmd := exec.CommandContext(ctx, "docker", args...)
	if verbose {
		dockerCmd.Stdout = os.Stdout
		dockerCmd.Stderr = os.Stderr
	} else {
		dockerCmd.Stdout = io.Discard
		dockerCmd.Stderr = io.Discard
	}
	return dockerCmd.Run()
}

// runCreateRemote compiles the profile locally, uploads artifacts to S3, and publishes
// a SandboxCreate event to EventBridge so the create-handler Lambda can run terragrunt
// in a compute environment that bundles the required binaries.
//
// This is the --remote dispatch path for km create. It performs Steps 1-7 of runCreate
// (parse, validate, generate ID, compile) but does NOT create a sandbox directory or
// run terragrunt locally. Instead it:
//  1. Uploads compiled artifacts to S3 under remote-create/{sandbox-id}/
//  2. Publishes a SandboxCreate EventBridge event with the artifact location
//
// The create-handler Lambda downloads the artifacts, runs km create as a subprocess,
// and sends notifications on success/failure.
func runCreateRemote(cfg *config.Config, profilePath string, onDemand bool, noBedrock bool, awsProfile string, aliasOverride string, ttlOverride string, idleOverride string, computeBudgetOverride float64, aiBudgetOverride float64, launchAccountOverride *string, clonedFromOverride ...string) (string, error) {
	ctx := context.Background()

	// Step 1: Read profile file
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		return "", fmt.Errorf("cannot read profile %s: %w", profilePath, err)
	}

	// Step 2: Parse profile
	parsed, err := profile.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("failed to parse profile %s: %w", profilePath, err)
	}

	// Step 3: Resolve inheritance + validate
	var resolvedProfile *profile.SandboxProfile
	if parsed.Extends.IsSet() {
		// Abstract fragments cannot be created — they are partial bases for inheritance only.
		if profile.IsAbstractFragment(raw) {
			return "", fmt.Errorf("cannot create a sandbox from an abstract fragment (metadata.abstract: true); use a concrete leaf profile that extends it")
		}

		// Resolve the LEAF by name so the full multi-parent DAG is walked (Plan 03).
		// Derive leaf name: strip .yaml suffix from the base filename.
		leafName := profile.LeafName(profilePath)
		fileDir := filepath.Dir(profilePath)
		searchPaths := append([]string{fileDir}, cfg.ProfileSearchPaths...)
		resolvedProfile, err = profile.Resolve(leafName, searchPaths)
		if err != nil {
			return "", fmt.Errorf("failed to resolve extends %q: %w", strings.Join(parsed.Extends.List(), ","), err)
		}
		// Validate the fully-merged profile (not the raw partial child bytes).
		mergedBytes, marshalErr := yaml.Marshal(resolvedProfile)
		if marshalErr != nil {
			return "", fmt.Errorf("failed to marshal resolved profile %s: %w", profilePath, marshalErr)
		}
		allErrs := profile.Validate(mergedBytes)
		if len(allErrs) > 0 {
			for _, e := range allErrs {
				fmt.Fprintf(os.Stderr, "ERROR: %s: %s\n", profilePath, e.Error())
			}
			return "", fmt.Errorf("profile %s failed validation", profilePath)
		}
	} else {
		errs := profile.Validate(raw)
		if len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(os.Stderr, "ERROR: %s: %s\n", profilePath, e.Error())
			}
			return "", fmt.Errorf("profile %s failed validation", profilePath)
		}
		resolvedProfile = parsed
	}

	// Step 4: Generate sandbox ID
	sandboxID := compiler.GenerateSandboxID(resolvedProfile.Metadata.Prefix)
	printBanner("km create --remote", sandboxID)

	// Step 5: Load AWS credentials
	awsCfg, err := awspkg.LoadAWSConfig(ctx, awsProfile)
	if err != nil {
		return "", fmt.Errorf("failed to load AWS config (profile=%s): %w", awsProfile, err)
	}
	if err := awspkg.ValidateCredentials(ctx, awsCfg); err != nil {
		return "", fmt.Errorf("AWS credential validation failed — check that profile %q is configured: %w", awsProfile, err)
	}

	// Phase 126: resolve the launch-account link, exactly as the local path does
	// (see runCreate) — early, before any artifact is uploaded or dispatched.
	// This IS a second, easy-to-miss network-resolution site (126-RESEARCH.md §
	// "Create-flow changes" step 2): leaving it unwired would make --remote
	// silently launch into the home account with a link-shaped profile
	// (T-126-31).
	launchTarget, err := ResolveLaunchTarget(ctx, cfg, resolvedProfile, launchAccountOverride, &productionSSMParamStore{client: ssm.NewFromConfig(awsCfg)})
	if err != nil {
		return "", err
	}
	if hydrateErr := hydrateLaunchAccountVPCID(ctx, awsCfg, launchTarget); hydrateErr != nil {
		return "", hydrateErr
	}

	// Step 5c: Enforce sandbox limit before dispatching remote create.
	if cfg.StateBucket != "" {
		s3Client := s3.NewFromConfig(awsCfg)
		activeCount, limitErr := checkSandboxLimit(ctx, s3Client, cfg.StateBucket, cfg.MaxSandboxes)
		if limitErr != nil {
			if cfg.OperatorEmail != "" {
				sesClient := sesv2.NewFromConfig(awsCfg)
				notifDomain := cfg.Domain
				if notifDomain == "" {
					notifDomain = "klankermaker.ai"
				}
				if notifErr := awspkg.SendLimitNotification(ctx, sesClient, cfg.OperatorEmail, sandboxID, notifDomain, activeCount, cfg.MaxSandboxes); notifErr != nil {
					log.Warn().Err(notifErr).Msg("failed to send sandbox limit notification (non-fatal)")
				}
			}
			fmt.Fprintf(os.Stderr, "\nERROR: %s\n", limitErr)
			return "", limitErr
		}
	}

	// Step 6: Load network config for compilation
	repoRoot := findRepoRoot()
	// Phase 126: same region resolution as the local path — the account carries
	// its region; a conflicting profile region is overridden with a warning.
	region, regionWarning := resolveLaunchRegion(resolvedProfile.Spec.Runtime.Region, launchTarget)
	if regionWarning != "" {
		fmt.Fprintf(os.Stderr, "  [warn] %s\n", regionWarning)
	}
	regionLabel := compiler.RegionLabel(region)
	// LoadNetworkOutputs → fetchAndCacheOutputs reads KM_RESOURCE_PREFIX
	// (init.go:891) to build the S3 state-bucket path. On non-default-prefix
	// installs this otherwise defaults to "km" and queries the wrong bucket.
	ExportTerragruntEnvVars(cfg)
	remoteArtifactsBucket := cfg.ArtifactsBucket
	if remoteArtifactsBucket == "" {
		remoteArtifactsBucket = os.Getenv("KM_ARTIFACTS_BUCKET")
	}
	var network *compiler.NetworkConfig
	if launchTarget != nil {
		// Phase 126: source placement from the link record instead of the home
		// account's network outputs — same mapping as the local path
		// (applyLaunchAccountNetwork), factored into one function so the two
		// call sites cannot drift (T-126-31).
		network = &compiler.NetworkConfig{
			RegionLabel:     regionLabel,
			EmailDomain:     cfg.GetEmailDomain(),
			ArtifactsBucket: remoteArtifactsBucket,
		}
		applyLaunchAccountNetwork(network, launchTarget)

		// Persist the RESOLVED link name back onto the profile before it is
		// serialized to .km-profile.yaml (REQ-126-LAUNCH). `--launch-account`
		// is a CLI override that otherwise lives only in launchTarget, and the
		// create-handler Lambda re-compiles from the uploaded profile — so
		// without this write-back the override is silently dropped on the
		// remote path and the sandbox is built in the HOME account. Found by
		// live UAT (sb-8d5820ce): service.hcl was correct locally, the
		// uploaded profile had no spec.runtime.launchAccount, and every
		// resource landed in the home account.
		resolvedProfile.Spec.Runtime.LaunchAccount = launchTarget.LinkName

		if guardErr := checkLaunchAccountEFSGuard(resolvedProfile.Spec.Runtime.MountEFS, launchTarget.EFSID); guardErr != nil {
			return "", guardErr
		}
	} else {
		networkOutputs, loadErr := LoadNetworkOutputs(repoRoot, regionLabel)
		if loadErr != nil {
			return "", fmt.Errorf("failed to load network config for %s: %w\nRun 'km init --region %s' first", region, loadErr, region)
		}
		network = &compiler.NetworkConfig{
			VPCID:             networkOutputs.VPCID,
			PublicSubnets:     networkOutputs.PublicSubnets,
			AvailabilityZones: networkOutputs.AvailabilityZones,
			RegionLabel:       regionLabel,
			EmailDomain:       cfg.GetEmailDomain(),
			ArtifactsBucket:   remoteArtifactsBucket,
			PrivateSubnets:    networkOutputs.PrivateSubnets,
			NATGatewayIDs:     networkOutputs.NATGatewayIDs,
		}

		// Phase 125: same fail-fast guard as the local create path — before any
		// artifact is uploaded to S3 or dispatched to the create-handler Lambda.
		if guardErr := checkPrivateSubnetGuard(resolvedProfile.Spec.Network.PrivateSubnet, networkOutputs.NATGatewayIDs); guardErr != nil {
			return "", guardErr
		}
	}

	// Apply --ttl and --idle overrides (after profile resolution, before compilation).
	if err := applyLifecycleOverrides(resolvedProfile, ttlOverride, idleOverride); err != nil {
		return "", err
	}

	// Apply --compute and --ai budget overrides.
	applyBudgetOverrides(resolvedProfile, computeBudgetOverride, aiBudgetOverride)

	// --no-bedrock: disable Bedrock access entirely
	if noBedrock {
		resolvedProfile.Spec.Execution.UseBedrock = false
		stripBedrockEnvVars(resolvedProfile)
	}

	// Phase 56.1 + Phase 87: BDM collision detection for additionalVolume / additionalSnapshots
	// + raw AMI combinations. Snapshots-only profiles must also trigger BDM lookup so the
	// compiler can pick non-colliding device names (RESEARCH.md Risk #4).
	var remoteAmiBDMDevices []string
	if compiler.IsRawAMIID(resolvedProfile.Spec.Runtime.AMI) &&
		(resolvedProfile.Spec.Runtime.AdditionalVolume != nil ||
			len(resolvedProfile.Spec.Runtime.AdditionalSnapshots) > 0) {
		ec2Client := ec2svc.NewFromConfig(awsCfg)
		devices, lookupErr := awspkg.AMIBDMDeviceNames(ctx, ec2Client, resolvedProfile.Spec.Runtime.AMI)
		if lookupErr != nil {
			log.Warn().Err(lookupErr).Str("ami", resolvedProfile.Spec.Runtime.AMI).Msg("BDM lookup failed; defaulting to /dev/sdf")
		} else {
			remoteAmiBDMDevices = devices
		}
	}

	// Phase 87 — Layer 2 AWS pre-flight: validate snapshot IDs, state, region, size.
	// MUST run before compiler so zero terragrunt artifacts hit disk on failure.
	// Uses the sandbox's resolved target region.
	if len(resolvedProfile.Spec.Runtime.AdditionalSnapshots) > 0 {
		snapPreflightClient := ec2svc.NewFromConfig(awsCfg, func(o *ec2svc.Options) {
			o.Region = region
		})
		if err := profile.ValidateSnapshotsAWS(ctx, snapPreflightClient, resolvedProfile); err != nil {
			return "", fmt.Errorf("snapshot pre-flight failed: %w", err)
		}
	}

	// Phase 73: generate per-sandbox VS Code SSH keypair on the operator's laptop
	// before remote compile. The pubkey is embedded into the userdata template at
	// boot (Plan 73-04). Mirrors runCreate Step 6d so --remote and --local both
	// produce identical authorized_keys content.
	if profile.IsVSCodeEnabled(runtimeVSCode(resolvedProfile)) {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate home directory for vscode keypair: %w", err)
		}
		privPath := filepath.Join(homeDir, ".km", "keys", sandboxID)
		pubPath := privPath + ".pub"
		pubLine, err := sshkey.GenerateAndWrite(privPath, pubPath, "km-"+sandboxID)
		if err != nil {
			return "", fmt.Errorf("generate vscode ssh keypair: %w", err)
		}
		network.VSCodeSSHPubKey = pubLine
		fmt.Fprintf(os.Stderr, "  ✓ VS Code keypair written to %s\n", privPath)
		publishCreateCredential(ctx, cfg, sshKeyKind, sandboxID, privPath, nil)
	}

	// Phase 93: generate per-sandbox KasmVNC credential on the operator's laptop
	// before remote compile. The credential is embedded into the userdata template at
	// boot (Plan 93-03). Mirrors the VSCode keypair block above.
	// Credential is written to ~/.km/desktop/<id> and uploaded as desktop-creds.txt
	// so the create-handler Lambda can set KM_DESKTOP_KASM_USER/KM_DESKTOP_KASM_PASS
	// for the km create subprocess (which then reads env instead of writing its own file).
	if profile.IsDesktopEnabled(resolvedProfile.Spec.Runtime.Desktop) {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate home directory for desktop credential: %w", err)
		}
		cred, err := GenerateDesktopCredential(homeDir, sandboxID, network)
		if err != nil {
			return "", fmt.Errorf("desktop credential (remote): %w", err)
		}
		credPath := filepath.Join(homeDir, ".km", "desktop", sandboxID)
		fmt.Fprintf(os.Stderr, "  ✓ Desktop credential written to %s\n", credPath)
		if cred != "" {
			publishCreateCredential(ctx, cfg, desktopCredKind, sandboxID, credPath, []byte(cred))
		}
	}

	// Model library: same decision as the local path (the create-handler re-runs
	// it), so this compile and the remote one agree.
	applyModelLibraryExportForLaunch(ctx, cfg, region, launchTarget, awsCfg, os.Stderr)

	// Step 7: Compile profile into artifacts
	artifacts, err := compiler.Compile(resolvedProfile, sandboxID, onDemand, network, remoteAmiBDMDevices)
	if err != nil {
		return "", fmt.Errorf("failed to compile profile: %w", err)
	}
	if err := assertLaunchAccountEmitted(artifacts.ServiceHCL, launchTarget); err != nil {
		return "", err
	}

	// Determine artifact bucket
	artifactBucket := cfg.ArtifactsBucket
	if artifactBucket == "" {
		artifactBucket = os.Getenv("KM_ARTIFACTS_BUCKET")
	}
	if artifactBucket == "" {
		return "", fmt.Errorf("artifact bucket not configured — set KM_ARTIFACTS_BUCKET or configure via km configure")
	}

	// Determine operator email
	remoteOperatorEmail := cfg.OperatorEmail
	if remoteOperatorEmail == "" {
		remoteOperatorEmail = os.Getenv("KM_OPERATOR_EMAIL")
	}

	// Step 8: Upload compiled artifacts to S3 under remote-create/{sandbox-id}/
	artifactPrefix := "remote-create/" + sandboxID
	s3Client := s3.NewFromConfig(awsCfg)

	type artifact struct {
		key     string
		content string
		mime    string
	}
	// Choose the profile YAML uploaded to S3 as .km-profile.yaml — the bytes the
	// create-handler Lambda runs `km create` on. See selectRemoteProfileYAML.
	remoteProfileYAML, err := selectRemoteProfileYAML(parsed.Extends.IsSet(), resolvedProfile, raw, noBedrock, ttlOverride, idleOverride)
	if err != nil {
		return "", err
	}
	toUpload := []artifact{
		{key: artifactPrefix + "/service.hcl", content: artifacts.ServiceHCL, mime: "text/plain"},
		{key: artifactPrefix + "/user-data.sh", content: artifacts.UserData, mime: "text/plain"},
		{key: artifactPrefix + "/.km-profile.yaml", content: remoteProfileYAML, mime: "application/x-yaml"},
	}
	if artifacts.BudgetEnforcerHCL != "" {
		toUpload = append(toUpload, artifact{
			key:     artifactPrefix + "/budget-enforcer.hcl",
			content: artifacts.BudgetEnforcerHCL,
			mime:    "text/plain",
		})
	}
	if artifacts.GitHubTokenHCL != "" {
		toUpload = append(toUpload, artifact{
			key:     artifactPrefix + "/github-token.hcl",
			content: artifacts.GitHubTokenHCL,
			mime:    "text/plain",
		})
	}
	if network.VSCodeSSHPubKey != "" {
		toUpload = append(toUpload, artifact{
			key:     artifactPrefix + "/vscode-pubkey.txt",
			content: network.VSCodeSSHPubKey,
			mime:    "text/plain",
		})
	}
	// Phase 93: upload KasmVNC credential so the create-handler Lambda can propagate
	// KM_DESKTOP_KASM_USER/KM_DESKTOP_KASM_PASS to the km create subprocess.
	// The Lambda subprocess then reads these env vars (Step 6e) instead of regenerating,
	// ensuring operator ~/.km/desktop/<id> and sandbox authorized credential agree.
	if network.DesktopKasmUser != "" && network.DesktopKasmPass != "" {
		toUpload = append(toUpload, artifact{
			key:     artifactPrefix + "/desktop-creds.txt",
			content: network.DesktopKasmUser + ":" + network.DesktopKasmPass,
			mime:    "text/plain",
		})
	}

	// Phase 89: include the SOPS bundle in remote-create artifacts so the
	// create-handler Lambda can rewrite the profile to an absolute path before
	// invoking km create (which then uploads to the sandbox's S3 destination).
	// Pre-flight validates the bundle on the operator workstation so a bad
	// bundle fails fast, before any S3 write or EventBridge dispatch.
	if resolvedProfile.Spec.Secrets != nil && resolvedProfile.Spec.Secrets.SopsFile != "" {
		bundlePath := filepath.Join(filepath.Dir(profilePath), resolvedProfile.Spec.Secrets.SopsFile)
		if err := profile.ValidateSopsBundleFile(bundlePath); err != nil {
			return "", fmt.Errorf("sops bundle pre-flight (remote): %w", err)
		}
		bundleBytes, readErr := os.ReadFile(bundlePath)
		if readErr != nil {
			return "", fmt.Errorf("read sops bundle %s: %w", bundlePath, readErr)
		}
		toUpload = append(toUpload, artifact{
			key:     artifactPrefix + "/.km-secrets-bundle.enc.yaml",
			content: string(bundleBytes),
			mime:    "application/x-yaml",
		})
	}

	fmt.Fprintf(os.Stderr, "  Uploading artifacts to s3://%s/%s/\n", artifactBucket, artifactPrefix)
	for _, a := range toUpload {
		_, putErr := s3Client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:      aws.String(artifactBucket),
			Key:         aws.String(a.key),
			Body:        strings.NewReader(a.content),
			ContentType: aws.String(a.mime),
		})
		if putErr != nil {
			return "", fmt.Errorf("upload artifact %s: %w", a.key, putErr)
		}
	}

	sandboxAlias := aliasOverride

	// Step 8b: Write "starting" metadata to DynamoDB so km list shows the sandbox immediately.
	remoteSubstrateLabel := string(resolvedProfile.Spec.Runtime.Substrate)
	if resolvedProfile.Spec.Runtime.Substrate == "ec2" {
		if resolvedProfile.Spec.Runtime.Spot && !onDemand {
			remoteSubstrateLabel = "ec2spot"
		} else {
			remoteSubstrateLabel = "ec2demand"
		}
	}
	tableName := cfg.GetSandboxTableName()
	dynamoClient := dynamodbpkg.NewFromConfig(awsCfg)
	startingMeta := &awspkg.SandboxMetadata{
		SandboxID:   sandboxID,
		ProfileName: resolvedProfile.Metadata.Name,
		Substrate:   remoteSubstrateLabel,
		Region:      region,
		Status:      "starting",
		CreatedAt:   time.Now().UTC(),
		IdleTimeout: resolvedProfile.Spec.Lifecycle.IdleTimeout,
		MaxLifetime: resolvedProfile.Spec.Lifecycle.MaxLifetime,
		CreatedBy:   "remote",
		Alias:       sandboxAlias,
		// Phase 125: recorded here (not just at the local create.go:1196 site) so
		// --remote placement survives even though the create-handler Lambda does the
		// actual AZ sweep — this starting row is what km list/doctor see immediately.
		NetworkPlacement: networkPlacementLabel(resolvedProfile.Spec.Network.PrivateSubnet),
	}
	if len(clonedFromOverride) > 0 && clonedFromOverride[0] != "" {
		startingMeta.ClonedFrom = clonedFromOverride[0]
	}
	// Phase 126: record which account holds the instance on the "starting" row
	// too — km destroy/doctor must see this even if the create-handler Lambda
	// never gets to overwrite this row (plan 08's cold-clone fallback).
	if launchTarget != nil {
		startingMeta.LaunchAccount = launchTarget.LinkName
	}
	if writeErr := awspkg.WriteSandboxMetadataDynamo(ctx, dynamoClient, tableName, startingMeta); writeErr != nil {
		fmt.Fprintf(os.Stderr, "  [warn] failed to write provisioning metadata: %v\n", writeErr)
	} else {
		fmt.Fprintf(os.Stderr, "  ✓ Metadata stored (status: starting)\n")
	}

	// Step 9: Publish SandboxCreate event to EventBridge
	ebClient := eventbridge.NewFromConfig(awsCfg)
	detail := awspkg.SandboxCreateDetail{
		SandboxID:      sandboxID,
		ArtifactBucket: artifactBucket,
		ArtifactPrefix: artifactPrefix,
		OperatorEmail:  remoteOperatorEmail,
		OnDemand:       onDemand,
		Alias:          sandboxAlias,
	}
	if ebErr := awspkg.PutSandboxCreateEvent(ctx, ebClient, detail); ebErr != nil {
		return "", fmt.Errorf("publish SandboxCreate event: %w", ebErr)
	}

	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, strings.Repeat("─", 46))
	fmt.Fprintf(os.Stderr, "Remote create dispatched: %s\n", sandboxID)
	fmt.Fprintf(os.Stderr, "  Artifacts: s3://%s/%s/\n", artifactBucket, artifactPrefix)
	fmt.Fprintf(os.Stderr, "  Lambda will provision and send notification.\n")

	return sandboxID, nil
}

// extractRepoOwner returns the owner portion of a "owner/repo" string.
// Returns empty string for bare repos (no slash), wildcards ("*"), and empty strings.
func extractRepoOwner(repo string) string {
	if repo == "" || repo == "*" {
		return ""
	}
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) < 2 {
		return ""
	}
	return parts[0]
}

// resolveInstallationID determines the GitHub App installation ID to use.
// It extracts unique owners from allowedRepos (format "owner/repo"), then:
//  1. For the first non-empty owner found, tries /km/config/github/installations/{owner}.
//     If found, returns its value. If ParameterNotFound, falls back to legacy.
//  2. If NO concrete owner could be extracted (all wildcards / bare repos), the
//     function enumerates /km/config/github/installations/ via GetParametersByPath
//     BEFORE consulting the legacy key:
//     - exactly one installation parameter -> auto-select and return its value
//     - two or more -> return *ErrAmbiguousInstallation with sorted candidates
//     - zero -> fall through to legacy /km/config/github/installation-id
//     A non-nil enumeration error is treated as a soft failure and we still try
//     the legacy key (preserves graceful degradation on AccessDenied).
//  3. If the legacy key is also missing (ParameterNotFound), returns ErrGitHubNotConfigured.
func resolveInstallationID(ctx context.Context, ssmClient SSMGetPutAPI, allowedRepos []string, ssmPrefix string) (string, error) {
	withDecryption := true

	// Extract unique owners from allowedRepos.
	var firstOwner string
	for _, repo := range allowedRepos {
		if owner := extractRepoOwner(repo); owner != "" {
			firstOwner = owner
			break
		}
	}

	// Concrete-owner path: try per-account key, then legacy fallback. This branch
	// MUST NOT call GetParametersByPath (regression guard in tests).
	if firstOwner != "" {
		perAccountOut, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
			Name:           aws.String(ssmPrefix + "config/github/installations/" + firstOwner),
			WithDecryption: &withDecryption,
		})
		if err == nil {
			return *perAccountOut.Parameter.Value, nil
		}
		var notFound *ssmtypes.ParameterNotFound
		if !errors.As(err, &notFound) {
			return "", fmt.Errorf("read per-account installation ID for %q from SSM: %w", firstOwner, err)
		}
		// Per-account key not found — fall through to legacy.
	} else {
		// Wildcard-only / bare-repos path: enumerate per-owner installations to
		// auto-select when the operator has exactly one installation on file.
		pathOut, pathErr := ssmClient.GetParametersByPath(ctx, &ssm.GetParametersByPathInput{
			Path:           aws.String(ssmPrefix + "config/github/installations/"),
			Recursive:      aws.Bool(false),
			WithDecryption: aws.Bool(true),
		})
		if pathErr == nil {
			switch n := len(pathOut.Parameters); {
			case n == 1:
				return aws.ToString(pathOut.Parameters[0].Value), nil
			case n >= 2:
				owners := make([]string, 0, n)
				for _, p := range pathOut.Parameters {
					name := aws.ToString(p.Name)
					// Name is e.g. "/km/config/github/installations/orgA"
					parts := strings.Split(name, "/")
					if len(parts) > 0 {
						owners = append(owners, parts[len(parts)-1])
					}
				}
				sort.Strings(owners)
				// Gap D fix (98-06): before returning ErrAmbiguousInstallation, check
				// whether the operator has pinned a single installation via the legacy
				// /config/github/installation-id key. If set, that explicit pin wins
				// over the enumerated ambiguity — the refresher schedule carries a
				// non-empty installation_id (not the empty string that caused every
				// km-github-token-refresher invocation to fail with ParameterNotFound).
				pinnedOut, pinnedErr := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
					Name:           aws.String(ssmPrefix + "config/github/installation-id"),
					WithDecryption: &withDecryption,
				})
				if pinnedErr == nil && pinnedOut.Parameter != nil && aws.ToString(pinnedOut.Parameter.Value) != "" {
					return aws.ToString(pinnedOut.Parameter.Value), nil
				}
				return "", &ErrAmbiguousInstallation{Candidates: owners}
			}
			// n == 0: fall through to legacy lookup.
		}
		// pathErr != nil: enumeration failed (e.g. AccessDenied). Don't block —
		// fall through to legacy so a working legacy key still resolves.
	}

	// Fall back to legacy single installation-id.
	legacyOut, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(ssmPrefix + "config/github/installation-id"),
		WithDecryption: &withDecryption,
	})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return "", ErrGitHubNotConfigured
		}
		return "", fmt.Errorf("read installation-id from SSM: %w", err)
	}
	return *legacyOut.Parameter.Value, nil
}

// generateAndStoreGitHubToken reads GitHub App credentials from SSM, generates an
// installation token, and writes it to SSM at /sandbox/{sandboxID}/github-token.
//
// Called from runCreate when profile.Spec.SourceAccess.GitHub is non-nil.
// Returns ErrGitHubNotConfigured when any SSM parameter is missing (ParameterNotFound).
// Returns a wrapped error for all other failures — the caller treats this as non-fatal.
func generateAndStoreGitHubToken(ctx context.Context, ssmClient SSMGetPutAPI, sandboxID, kmsKeyARN string, allowedRepos, permissions []string, ssmPrefix string) (string, error) {
	withDecryption := true

	appClientIDOut, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(ssmPrefix + "config/github/app-client-id"),
		WithDecryption: &withDecryption,
	})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return "", ErrGitHubNotConfigured
		}
		return "", fmt.Errorf("read app-client-id from SSM: %w", err)
	}

	privateKeyOut, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(ssmPrefix + "config/github/private-key"),
		WithDecryption: &withDecryption,
	})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return "", ErrGitHubNotConfigured
		}
		return "", fmt.Errorf("read private-key from SSM: %w", err)
	}

	installationID, err := resolveInstallationID(ctx, ssmClient, allowedRepos, ssmPrefix)
	if err != nil {
		return "", err
	}

	appClientID := *appClientIDOut.Parameter.Value
	privateKeyPEM := []byte(*privateKeyOut.Parameter.Value)

	jwtToken, err := githubpkg.GenerateGitHubAppJWT(appClientID, privateKeyPEM)
	if err != nil {
		return "", fmt.Errorf("generate GitHub App JWT: %w", err)
	}

	perms := githubpkg.CompilePermissions(permissions)
	token, err := githubpkg.ExchangeForInstallationToken(ctx, jwtToken, installationID, allowedRepos, perms)
	if err != nil {
		// Gap D fix (98-06): a 422 from GitHub means at least one requested permission
		// level is not granted by the installation (e.g. contents:write on a
		// contents:read install). Rather than 422-ing the ENTIRE token mint (which
		// would block all comment/review posting), retry once with a reduced permission
		// set that drops contents:write. Comment and review verbs do not need
		// contents:write — only push does. If the reduced set also fails, surface the
		// error so the operator can fix the App permissions.
		//
		// This makes review-only sandboxes work against contents:read installations
		// regardless of what the operator has in their githubWriteVerbs list.
		if strings.Contains(err.Error(), "422") {
			// Drop contents:write and retry. Keep other permissions unchanged.
			reducedPerms := make(map[string]string, len(perms))
			for k, v := range perms {
				if k == "contents" && v == "write" {
					continue // drop the over-broad contents:write
				}
				reducedPerms[k] = v
			}
			log.Warn().Str("sandbox_id", sandboxID).
				Str("installation_id", installationID).
				Msg("generateAndStoreGitHubToken: 422 on full permission set, retrying without contents:write")
			token, err = githubpkg.ExchangeForInstallationToken(ctx, jwtToken, installationID, allowedRepos, reducedPerms)
		}
		if err != nil {
			return "", fmt.Errorf("exchange JWT for installation token: %w", err)
		}
	}

	if err := githubpkg.WriteTokenToSSM(ctx, ssmClient, strings.Trim(ssmPrefix, "/"), sandboxID, token, kmsKeyARN, false); err != nil {
		return "", fmt.Errorf("write token to SSM: %w", err)
	}

	return installationID, nil
}

// findRepoRoot locates the repository root by walking up from the executable
// or the current working directory looking for a CLAUDE.md anchor file.
// Falls back to the current working directory if not found.
func findRepoRoot() string {
	// Environment override for Lambda/container contexts where runtime.Caller
	// and CWD don't point to the repo root.
	if envRoot := os.Getenv("KM_REPO_ROOT"); envRoot != "" {
		return envRoot
	}

	// Try runtime caller path first (works in tests)
	_, thisFile, _, ok := runtime.Caller(0)
	if ok {
		// Walk up from this source file's location
		dir := filepath.Dir(thisFile)
		for i := 0; i < 6; i++ {
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
				return dir
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}

	// Fall back to cwd
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	// Walk up from cwd looking for go.mod
	dir := cwd
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return cwd
}

// checkSandboxLimit checks if the active sandbox count has reached the configured limit.
// Returns (activeCount, error). Error is non-nil when limit is reached.
// If maxSandboxes is 0, the check is skipped (unlimited).
// Active sandboxes are those whose Status != "destroyed".
// Reads from DynamoDB (with S3 fallback on ResourceNotFoundException).
func checkSandboxLimit(ctx context.Context, s3Client awspkg.S3ListAPI, bucket string, maxSandboxes int) (int, error) {
	if maxSandboxes <= 0 {
		return 0, nil
	}
	// Try DynamoDB if s3Client carries an awsCfg context — instead just try S3 here
	// since checkSandboxLimit is called before the DynamoDB client is wired.
	// The DynamoDB-powered path goes through newRealLister used by km list.
	// checkSandboxLimit is a non-critical best-effort check so S3 is fine here.
	records, err := awspkg.ListAllSandboxesByS3(ctx, s3Client, bucket)
	if err != nil {
		// Non-fatal: if we can't list, allow creation (don't block on list failure)
		log.Warn().Err(err).Msg("checkSandboxLimit: failed to list sandboxes — skipping limit check")
		return 0, nil
	}
	activeCount := 0
	for _, r := range records {
		if r.Status != "destroyed" {
			activeCount++
		}
	}
	if activeCount >= maxSandboxes {
		return activeCount, fmt.Errorf("sandbox limit reached (%d/%d) — increase max_sandboxes in km-config.yaml or destroy unused sandboxes", activeCount, maxSandboxes)
	}
	return activeCount, nil
}

// profileYAMLForUpload returns the profile YAML to upload for remote create.
// If the profile was modified (e.g. --no-bedrock), applies targeted text
// replacements to the original YAML rather than re-marshaling (which would
// emit zero-value fields that the schema rejects).
// selectRemoteProfileYAML chooses the profile YAML uploaded to S3 as .km-profile.yaml —
// the bytes the create-handler Lambda runs `km create` on.
//
// The MERGED (flattened) profile is uploaded whenever:
//  1. extendsSet — the Lambda has NO profiles/base/** fragments in its search paths,
//     so it cannot resolve `extends:`. Uploading the raw child would fail the subprocess
//     with `profile "base/os/redhat" not found` (the Phase 120 remote-create bug). The
//     resolved profile has extends cleared (profile.Resolve / TestResolveExtendsCleared)
//     and every base merged in, so it is self-contained.
//  2. ttl/idle overrides — the Lambda must observe the overridden lifecycle values.
//  3. a launch account is in force — `--launch-account` is a CLI override written
//     back onto resolvedProfile.Spec.Runtime.LaunchAccount, so it exists ONLY in the
//     marshaled form. The raw bytes are whatever the operator's file said, which for a
//     flag-supplied link is nothing at all. Uploading raw here drops the override, the
//     Lambda re-compiles without it, and the sandbox is built in the HOME account
//     (REQ-126-LAUNCH; found by live UAT).
//
// resolvedProfile already carries all mutations (extends merge, ttl/idle, --no-bedrock
// strip applied upstream), so marshaling it is the complete, correct picture. A monolithic,
// override-free, bedrock-default profile keeps the raw-bytes path to preserve
// comments/formatting (profileYAMLForUpload also applies the --no-bedrock string edits).
func selectRemoteProfileYAML(extendsSet bool, resolvedProfile *profile.SandboxProfile, raw []byte, noBedrock bool, ttlOverride, idleOverride string) (string, error) {
	launchAccountSet := resolvedProfile != nil && resolvedProfile.Spec.Runtime.LaunchAccount != ""
	if extendsSet || ttlOverride != "" || idleOverride != "" || launchAccountSet {
		mergedYAML, err := yaml.Marshal(resolvedProfile)
		if err != nil {
			if extendsSet {
				// No safe fallback for extends — raw bytes would fail in the Lambda.
				return "", fmt.Errorf("failed to marshal resolved (flattened) profile for remote upload: %w", err)
			}
			if launchAccountSet {
				// No safe fallback for a launch account either: falling back to raw
				// silently relocates the sandbox to the home account, which looks
				// like success. Fail closed instead.
				return "", fmt.Errorf("failed to marshal profile carrying launchAccount %q for remote upload: %w",
					resolvedProfile.Spec.Runtime.LaunchAccount, err)
			}
			log.Warn().Err(err).Msg("failed to marshal mutated profile for remote upload — using raw")
			return profileYAMLForUpload(resolvedProfile, raw, noBedrock), nil
		}
		return string(mergedYAML), nil
	}
	return profileYAMLForUpload(resolvedProfile, raw, noBedrock), nil
}

func profileYAMLForUpload(_ *profile.SandboxProfile, raw []byte, noBedrock bool) string {
	if !noBedrock {
		return string(raw)
	}
	s := string(raw)
	// Set useBedrock to false
	s = strings.Replace(s, "useBedrock: true", "useBedrock: false", 1)
	// Remove Bedrock-specific env vars from the YAML
	for _, line := range []string{
		"CLAUDE_CODE_USE_BEDROCK: \"1\"",
		"CLAUDE_CODE_USE_BEDROCK: 1",
	} {
		s = strings.Replace(s, line, "", 1)
	}
	return s
}

// stripBedrockEnvVars removes Bedrock-related environment variables from
// the profile's spec.execution.env map. Called when --no-bedrock is set.
func stripBedrockEnvVars(p *profile.SandboxProfile) {
	if p.Spec.Execution.Env == nil {
		return
	}
	bedrockKeys := []string{
		"CLAUDE_CODE_USE_BEDROCK",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL",
	}
	for _, k := range bedrockKeys {
		delete(p.Spec.Execution.Env, k)
	}
}

// applyLifecycleOverrides applies --ttl and --idle CLI overrides to the resolved profile.
// It validates the override values and re-runs semantic validation after mutation.
//
// TTL semantics:
//   - "" (empty): no override, profile value unchanged
//   - "0" or "0s": disable auto-destroy — sets TTL to "0" (passes schema validation);
//     isTTLDisabled() guards all schedule/expiry code paths
//   - any other value: parsed as a duration and written to Spec.Lifecycle.TTL
//
// When TTL is "0", the TTL >= idle check in ValidateSemantic is skipped
// because the rule only fires when TTL is a real duration.
func applyLifecycleOverrides(p *profile.SandboxProfile, ttlOverride, idleOverride string) error {
	if ttlOverride != "" {
		ttlOverride = normalizeDuration(ttlOverride)
		if ttlOverride == "0" || ttlOverride == "0s" {
			// TTL=0 means "no auto-destroy" — store "0" (passes schema validation).
			// All TTL schedule/expiry code checks isTTLDisabled() to skip scheduling.
			p.Spec.Lifecycle.TTL = "0"
			fmt.Println("  --ttl 0: auto-destroy disabled (hibernate on idle instead)")
		} else {
			if _, err := time.ParseDuration(ttlOverride); err != nil {
				return fmt.Errorf("invalid --ttl value %q: %w", ttlOverride, err)
			}
			p.Spec.Lifecycle.TTL = ttlOverride
		}
	}
	if idleOverride != "" {
		idleOverride = normalizeDuration(idleOverride)
		if _, err := time.ParseDuration(idleOverride); err != nil {
			return fmt.Errorf("invalid --idle value %q: %w", idleOverride, err)
		}
		p.Spec.Lifecycle.IdleTimeout = idleOverride
	}
	// Re-validate semantic constraints after override to catch conflicts
	// (e.g. --idle 48h with profile ttl=24h).
	if ttlOverride != "" || idleOverride != "" {
		if semanticErrs := profile.ValidateSemantic(p); len(semanticErrs) > 0 {
			for _, e := range semanticErrs {
				fmt.Fprintf(os.Stderr, "ERROR: flag override conflict: %s\n", e.Error())
			}
			return fmt.Errorf("flag overrides conflict with profile values — check --ttl and --idle compatibility")
		}
	}
	return nil
}

// applyBudgetOverrides applies --compute and --ai CLI overrides to the resolved profile.
// Zero values mean "no override" (keep profile defaults).
func applyBudgetOverrides(p *profile.SandboxProfile, computeOverride, aiOverride float64) {
	if computeOverride > 0 {
		if p.Spec.Budget.Compute == nil {
			p.Spec.Budget.Compute = &profile.ComputeBudget{}
		}
		p.Spec.Budget.Compute.MaxSpendUSD = computeOverride
	}
	if aiOverride > 0 {
		if p.Spec.Budget.AI == nil {
			p.Spec.Budget.AI = &profile.AIBudget{}
		}
		p.Spec.Budget.AI.MaxSpendUSD = aiOverride
	}
}

// normalizeDuration converts common duration shorthand to Go-compatible format.
// e.g. "16hr" → "16h", "30min" → "30m", "2hrs" → "2h"
// formatInitCommandLines returns the two lines that go into /tmp/km-init.sh
// for a single profile initCommand: a `[km-init] <cmd>` echo and the command
// itself. Single quotes inside cmd are escaped using the standard `'\”`
// dance (close quote, literal quote, reopen quote) so the surrounding echo
// quotes can never close prematurely. Without escaping, a cmd like
// `su - sandbox -c 'nvm install 22'` makes the echo line shell-parse as
// "echo string + bare command", running `nvm install 22` as root before
// the real su line runs — which silently breaks `set -e`-guarded scripts.
func formatInitCommandLines(cmd string) string {
	quotedCmd := strings.ReplaceAll(cmd, "'", `'\''`)
	return fmt.Sprintf("echo '[km-init] %s'\n%s\n", quotedCmd, cmd)
}

// initScriptFile is one spec.execution.initScripts entry, already read.
type initScriptFile struct {
	Name string
	Body []byte
}

// initFailedMarker is where the generated init script records a failure for
// the bootstrap (and a later km shell --root) to read. Overridable through
// KM_INIT_STATE_DIR only so the script can be executed for real in a test.
const initFailedMarker = `${KM_INIT_STATE_DIR:-/var/lib/km}/init-failed`

// buildInitScript renders /tmp/km-init.sh: every initCommand (and every
// initScript, inlined) as a numbered step under one `set -e`.
//
// Fail-fast is deliberate and stays: a profile whose CA-trust step failed must
// not run the twenty commands that assume it succeeded. What was wrong was
// SILENCE. A non-existent npm pin (`claude-code@2.1.171`, never published)
// aborted the script at step 3 of 13, the caller printed "Init complete", and
// the box reported SANDBOX_READY with no gh, no Playwright and no plugins —
// the third recorded instance of exactly this shape. So the script now:
//
//   - numbers its steps (KM_INIT_STEP / KM_INIT_TOTAL), so a failure can say
//     how many commands were abandoned, not just which one died;
//   - traps ERR to name the failing command, its exit code and its position on
//     stderr, and to write the same facts to /var/lib/km/init-failed for the
//     bootstrap to turn into a WARNING line and an init_failed audit event.
//
// set -E (errtrace) makes the trap fire inside functions and subshells an
// inlined initScript may define, so BASH_COMMAND names the real culprit.
func buildInitScript(initCommands []string, scripts []initScriptFile) string {
	var b strings.Builder
	total := len(initCommands) + len(scripts)
	b.WriteString("#!/bin/bash\nset -eE\n")
	fmt.Fprintf(&b, "KM_INIT_TOTAL=%d\nKM_INIT_STEP=0\n", total)
	b.WriteString(`trap 'rc=$?; echo "[km-init] FAILED (exit $rc) at step $KM_INIT_STEP/$KM_INIT_TOTAL: ${BASH_COMMAND}" >&2; ` +
		`mkdir -p "$(dirname "` + initFailedMarker + `")" 2>/dev/null; ` +
		`printf "exit=%s\nstep=%s\ntotal=%s\ncommand=%s\n" "$rc" "$KM_INIT_STEP" "$KM_INIT_TOTAL" ` +
		`"$(printf %s "$BASH_COMMAND" | tr "\n" " " | head -c 500)" > "` + initFailedMarker + `" 2>/dev/null; ` +
		`exit $rc' ERR` + "\n")
	b.WriteString("echo '[km-init] Starting profile init...'\n")

	step := 0
	for _, cmd := range initCommands {
		step++
		fmt.Fprintf(&b, "KM_INIT_STEP=%d\n", step)
		b.WriteString(formatInitCommandLines(cmd))
	}
	for _, sc := range scripts {
		step++
		fmt.Fprintf(&b, "\nKM_INIT_STEP=%d\necho '[km-init] Running %s'\n", step, sc.Name)
		b.Write(sc.Body)
		b.WriteString("\n")
	}

	b.WriteString("echo '[km-init] Profile init complete'\n")
	return b.String()
}

func normalizeDuration(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Replace(s, "hrs", "h", 1)
	s = strings.Replace(s, "hr", "h", 1)
	s = strings.Replace(s, "min", "m", 1)
	s = strings.Replace(s, "sec", "s", 1)
	return s
}

// isTTLDisabled returns true when TTL is effectively disabled (empty or "0").
// TTL "0" is the --ttl 0 sentinel meaning "never auto-destroy".
func isTTLDisabled(ttl string) bool {
	return ttl == "" || ttl == "0"
}

// extractOutputString reads a string value from terraform output -json format.
// Terraform wraps outputs as {"name": {"value": "...", "type": "string"}}.
func extractOutputString(outputs map[string]interface{}, key string) string {
	raw, ok := outputs[key]
	if !ok {
		return ""
	}
	if s, ok := raw.(string); ok {
		return s
	}
	if m, ok := raw.(map[string]interface{}); ok {
		if v, ok := m["value"].(string); ok {
			return v
		}
	}
	return ""
}

// extractOutputInstanceID extracts the first EC2 instance ID from the
// ec2spot_instances terraform output map.
func extractOutputInstanceID(outputs map[string]interface{}) string {
	raw, ok := outputs["ec2spot_instances"]
	if !ok {
		return ""
	}
	if m, ok := raw.(map[string]interface{}); ok {
		if v, ok := m["value"]; ok {
			raw = v
		}
	}
	instMap, ok := raw.(map[string]interface{})
	if !ok {
		return ""
	}
	for _, v := range instMap {
		if inst, ok := v.(map[string]interface{}); ok {
			if id, ok := inst["instance_id"].(string); ok {
				return id
			}
		}
	}
	return ""
}

// randomPassword returns an n-character base62 password using crypto/rand.
// The returned string contains only [A-Za-z0-9] — never a colon or newline —
// so it is safe to store in "user:pass" credential files.
func randomPassword(n int) (string, error) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, n)
	randBuf := make([]byte, n)
	if _, err := cryptorand.Read(randBuf); err != nil {
		return "", fmt.Errorf("cryptorand read: %w", err)
	}
	for i := range buf {
		buf[i] = alphabet[int(randBuf[i])%len(alphabet)]
	}
	return string(buf), nil
}

// GenerateDesktopCredential generates a per-sandbox KasmVNC credential and stores it at
// ~/.km/desktop/<sandboxID> in "user:pass" format (mode 0600). It threads the user and
// password into network.DesktopKasmUser and network.DesktopKasmPass.
//
// When KM_DESKTOP_KASM_USER + KM_DESKTOP_KASM_PASS are set (Lambda subprocess path),
// the env values are used directly and no file is written — the operator's laptop already
// holds the credential file.
//
// Returns the "user:pass" credential when it was generated here, so the caller can
// publish it to SSM for the other analysts (shared_cred.go); "" on the env path, because
// the create-handler subprocess must not publish — the laptop already did, and the
// Lambda has no grant on /{prefix}/access/.
//
// Phase 93 (DSK-08-CREDENTIAL). Mirrors the VSCode keypair pattern at lines 616-638.
func GenerateDesktopCredential(homeDir, sandboxID string, network *compiler.NetworkConfig) (string, error) {
	// Lambda subprocess path: reuse the operator-generated credential.
	if envUser := os.Getenv("KM_DESKTOP_KASM_USER"); envUser != "" {
		if envPass := os.Getenv("KM_DESKTOP_KASM_PASS"); envPass != "" {
			network.DesktopKasmUser = envUser
			network.DesktopKasmPass = envPass
			return "", nil
		}
	}

	// Local path: generate a fresh random password.
	pass, err := randomPassword(16)
	if err != nil {
		return "", fmt.Errorf("generate desktop password: %w", err)
	}
	const user = "kasm"

	desktopDir := filepath.Join(homeDir, ".km", "desktop")
	if err := os.MkdirAll(desktopDir, 0o700); err != nil {
		return "", fmt.Errorf("create desktop credential dir: %w", err)
	}
	credPath := filepath.Join(desktopDir, sandboxID)
	cred := user + ":" + pass
	if err := os.WriteFile(credPath, []byte(cred), 0o600); err != nil {
		return "", fmt.Errorf("write desktop credential: %w", err)
	}

	network.DesktopKasmUser = user
	network.DesktopKasmPass = pass
	return cred, nil
}

// installLimitsToQuota converts a config.LimitsConfig (install-level action quota
// defaults from km-config.yaml) to a quota.Limits map for use in ResolveLimits.
// Each action field is only added when its ActionLimitConfig is non-nil (dormancy:
// absent action → not in map → not enforced). This is the install-default analog of
// compiler.profileLimitsToQuota (Phase 121 Plan 07).
func installLimitsToQuota(lc config.LimitsConfig) quota.Limits {
	out := make(quota.Limits)
	addAction := func(a quota.Action, s *config.ActionLimitConfig) {
		if s == nil {
			return
		}
		out[a] = quota.ActionLimit{
			Lifetime: s.Lifetime,
			PerHour:  s.PerHour,
			PerDay:   s.PerDay,
			OnBreach: quota.OnBreach(s.OnBreach),
		}
	}
	addAction(quota.ActionGithubPR, lc.GithubPR)
	addAction(quota.ActionGithubComment, lc.GithubComment)
	addAction(quota.ActionGithubReview, lc.GithubReview)
	addAction(quota.ActionEmailSend, lc.EmailSend)
	addAction(quota.ActionSlackPost, lc.SlackPost)
	addAction(quota.ActionH1Comment, lc.H1Comment)
	return out
}

// resolveActionLimitsJSON returns the JSON-encoded resolved quota.Limits for the
// given profile and install defaults, or "" when the resolved map is empty (dormant).
// Used by km create to write the action_limits attr to the sandbox row so bridges
// can read it via FetchByChannel. Mirrors the compiler's resolution logic exactly.
func resolveActionLimitsJSON(p *profile.SandboxProfile, installDefaults quota.Limits) string {
	profileLimits := profileLimitsToQuotaCreate(p)
	resolved := quota.ResolveLimits(profileLimits, installDefaults)
	if len(resolved) == 0 {
		return ""
	}
	b, err := json.Marshal(resolved)
	if err != nil {
		return ""
	}
	return string(b)
}

// profileLimitsToQuotaCreate mirrors compiler.profileLimitsToQuota without the
// import cycle. The compiler version lives in pkg/compiler (which cannot be
// imported here to avoid a cycle); this copy is in the cmd layer. Both are
// derived from the same profile.LimitsSpec → quota.Limits mapping.
func profileLimitsToQuotaCreate(p *profile.SandboxProfile) quota.Limits {
	out := make(quota.Limits)
	if p.Spec.Limits == nil {
		return out
	}
	ls := p.Spec.Limits
	addAction := func(a quota.Action, s *profile.ActionLimitSpec) {
		if s == nil {
			return
		}
		out[a] = quota.ActionLimit{
			Lifetime: s.Lifetime,
			PerHour:  s.PerHour,
			PerDay:   s.PerDay,
			OnBreach: quota.OnBreach(s.OnBreach),
		}
	}
	addAction(quota.ActionGithubPR, ls.GithubPR)
	addAction(quota.ActionGithubComment, ls.GithubComment)
	addAction(quota.ActionGithubReview, ls.GithubReview)
	addAction(quota.ActionEmailSend, ls.EmailSend)
	addAction(quota.ActionSlackPost, ls.SlackPost)
	addAction(quota.ActionH1Comment, ls.H1Comment)
	return out
}

// shouldDeployBudgetEnforcer reports whether km create deploys the per-sandbox
// budget-enforcer Lambda. Not for a capacity-link launch: the enforcer is a
// home-account Lambda that stops the sandbox's instance and revokes its home IAM
// role, and a linked sandbox has neither — it runs as the link's pre-baked box
// role in another account. Deploying it anyway failed every linked create with
// "MalformedPolicyDocument: Resource must be in ARN format" (the empty role ARN),
// leaving a half-built Lambda role (found live 2026-12-11). Budget metering is
// already documented as unsupported on linked boxes.
func shouldDeployBudgetEnforcer(hcl string, target *LaunchTarget) bool {
	return hcl != "" && target == nil
}

func budgetEnforcerLinkedNote(link string) string {
	return fmt.Sprintf("capacity-link launches (%s) run in another account, where the home budget enforcer cannot stop the instance or revoke its role; see docs/cross-account-capacity-borrowing.md", link)
}
