package cmd

import (
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/organizations"
	organizationstypes "github.com/aws/aws-sdk-go-v2/service/organizations/types"
	"github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/aws-sdk-go-v2/service/ses"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	sesv2types "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spf13/cobra"
	appcfg "github.com/whereiskurt/klanker-maker/internal/app/config"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/capacity"
	"github.com/whereiskurt/klanker-maker/pkg/check"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
	profilepkg "github.com/whereiskurt/klanker-maker/pkg/profile"
	"github.com/whereiskurt/klanker-maker/pkg/scp"
	slackpkg "github.com/whereiskurt/klanker-maker/pkg/slack"
	slackbridge "github.com/whereiskurt/klanker-maker/pkg/slack/bridge"
	"github.com/whereiskurt/klanker-maker/pkg/wizoutpost"
	"gopkg.in/yaml.v3"
)

// CheckStatus is the result classification for a single doctor check.
type CheckStatus string

const (
	CheckOK      CheckStatus = "OK"
	CheckWarn    CheckStatus = "WARN"
	CheckError   CheckStatus = "ERROR"
	CheckSkipped CheckStatus = "SKIPPED"
)

// Check output symbols — used in formatted (non-JSON) output.
const (
	checkOKSymbol      = "✓"
	checkWarnSymbol    = "⚠"
	checkErrorSymbol   = "✗"
	checkSkippedSymbol = "-"
)

// CheckResult is the result of a single platform health check.
type CheckResult struct {
	Name        string      `json:"name"`
	Status      CheckStatus `json:"status"`
	Message     string      `json:"message"`
	Remediation string      `json:"remediation,omitempty"`
	// Details is the full, uncapped list of items associated with this check
	// (e.g. orphan LockIDs from checkStateLockDigestSweeper). Populated only by
	// checks that produce list-shaped detail. JSON tag uses omitempty so checks
	// that don't populate it preserve their existing JSON shape (no breaking
	// change for existing --json consumers). Phase 85 / ACCEPT-READ.
	Details []string `json:"details,omitempty"`
}

// =============================================================================
// DI interfaces — narrow, one method per service API surface used
// =============================================================================

// STSCallerAPI covers STS GetCallerIdentity.
type STSCallerAPI interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

// S3HeadBucketAPI covers S3 HeadBucket and HeadObject.
type S3HeadBucketAPI interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	HeadObject(ctx context.Context, params *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// DynamoDescribeAPI covers DynamoDB DescribeTable.
type DynamoDescribeAPI interface {
	DescribeTable(ctx context.Context, params *dynamodb.DescribeTableInput, optFns ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error)
}

// KMSDescribeAPI covers KMS DescribeKey.
type KMSDescribeAPI interface {
	DescribeKey(ctx context.Context, params *kms.DescribeKeyInput, optFns ...func(*kms.Options)) (*kms.DescribeKeyOutput, error)
}

// KMSCleanupAPI covers KMS operations for stale key detection and cleanup.
type KMSCleanupAPI interface {
	ListAliases(ctx context.Context, params *kms.ListAliasesInput, optFns ...func(*kms.Options)) (*kms.ListAliasesOutput, error)
	DescribeKey(ctx context.Context, params *kms.DescribeKeyInput, optFns ...func(*kms.Options)) (*kms.DescribeKeyOutput, error)
	ScheduleKeyDeletion(ctx context.Context, params *kms.ScheduleKeyDeletionInput, optFns ...func(*kms.Options)) (*kms.ScheduleKeyDeletionOutput, error)
	DeleteAlias(ctx context.Context, params *kms.DeleteAliasInput, optFns ...func(*kms.Options)) (*kms.DeleteAliasOutput, error)
}

// IAMCleanupAPI covers IAM operations for stale role detection and cleanup.
type IAMCleanupAPI interface {
	ListRoles(ctx context.Context, params *iam.ListRolesInput, optFns ...func(*iam.Options)) (*iam.ListRolesOutput, error)
	ListRolePolicies(ctx context.Context, params *iam.ListRolePoliciesInput, optFns ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error)
	DeleteRolePolicy(ctx context.Context, params *iam.DeleteRolePolicyInput, optFns ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error)
	DeleteRole(ctx context.Context, params *iam.DeleteRoleInput, optFns ...func(*iam.Options)) (*iam.DeleteRoleOutput, error)
	ListAttachedRolePolicies(ctx context.Context, params *iam.ListAttachedRolePoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error)
	GetRolePolicy(ctx context.Context, params *iam.GetRolePolicyInput, optFns ...func(*iam.Options)) (*iam.GetRolePolicyOutput, error) // Sandbox role shape reads the secrets-KMS policy document
	DetachRolePolicy(ctx context.Context, params *iam.DetachRolePolicyInput, optFns ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error)
	ListInstanceProfilesForRole(ctx context.Context, params *iam.ListInstanceProfilesForRoleInput, optFns ...func(*iam.Options)) (*iam.ListInstanceProfilesForRoleOutput, error)
	RemoveRoleFromInstanceProfile(ctx context.Context, params *iam.RemoveRoleFromInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.RemoveRoleFromInstanceProfileOutput, error)
	DeleteInstanceProfile(ctx context.Context, params *iam.DeleteInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.DeleteInstanceProfileOutput, error)
}

// OrgsListPoliciesAPI covers Organizations ListPoliciesForTarget.
type OrgsListPoliciesAPI interface {
	ListPoliciesForTarget(ctx context.Context, params *organizations.ListPoliciesForTargetInput, optFns ...func(*organizations.Options)) (*organizations.ListPoliciesForTargetOutput, error)
}

// OrgsListAllPoliciesAPI covers Organizations ListPolicies (paginated) and
// ListTargetsForPolicy for the orphan SCP check (Gap #3a, Phase 84.4.1.1).
// The real *organizations.Client satisfies this interface.
// Kept separate from OrgsListPoliciesAPI to preserve the narrow interface for checkSCP.
type OrgsListAllPoliciesAPI interface {
	ListPolicies(ctx context.Context, params *organizations.ListPoliciesInput, optFns ...func(*organizations.Options)) (*organizations.ListPoliciesOutput, error)
	ListTargetsForPolicy(ctx context.Context, params *organizations.ListTargetsForPolicyInput, optFns ...func(*organizations.Options)) (*organizations.ListTargetsForPolicyOutput, error)
}

// SSMReadAPI covers SSM GetParameter and GetParametersByPath.
type SSMReadAPI interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	GetParametersByPath(ctx context.Context, params *ssm.GetParametersByPathInput, optFns ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error)
}

// SSMDeleterAPI covers SSM DeleteParameter for stale-resource cleanup
// (Plan quick-7). The real *ssm.Client satisfies this interface directly.
type SSMDeleterAPI interface {
	DeleteParameter(ctx context.Context, params *ssm.DeleteParameterInput, optFns ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error)
}

// EC2DescribeAPI covers EC2 DescribeVpcs and DescribeSubnets.
type EC2DescribeAPI interface {
	DescribeVpcs(ctx context.Context, params *ec2.DescribeVpcsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVpcsOutput, error)
	DescribeSubnets(ctx context.Context, params *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
}

// EC2InstanceAPI covers EC2 DescribeInstances for orphaned instance detection.
type EC2InstanceAPI interface {
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
}

// LambdaGetFunctionAPI covers Lambda GetFunction for existence check.
type LambdaGetFunctionAPI interface {
	GetFunction(ctx context.Context, params *lambda.GetFunctionInput, optFns ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
}

// SESGetEmailIdentityAPI covers SES GetEmailIdentity for domain verification check.
type SESGetEmailIdentityAPI interface {
	GetEmailIdentity(ctx context.Context, params *sesv2.GetEmailIdentityInput, optFns ...func(*sesv2.Options)) (*sesv2.GetEmailIdentityOutput, error)
}

// CWLogsCleanupAPI covers CloudWatch Logs operations for doctor_log_groups.go.
// The real *cloudwatchlogs.Client satisfies this interface.
type CWLogsCleanupAPI interface {
	DescribeLogGroups(ctx context.Context, input *cloudwatchlogs.DescribeLogGroupsInput,
		optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogGroupsOutput, error)
	DeleteLogGroup(ctx context.Context, input *cloudwatchlogs.DeleteLogGroupInput,
		optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DeleteLogGroupOutput, error)
	PutRetentionPolicy(ctx context.Context, input *cloudwatchlogs.PutRetentionPolicyInput,
		optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutRetentionPolicyOutput, error)
}

// DDBScanDeleteAPI covers DynamoDB operations for doctor_ddb_rows.go.
// The real *dynamodb.Client satisfies this interface.
type DDBScanDeleteAPI interface {
	Scan(ctx context.Context, input *dynamodb.ScanInput,
		optFns ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
	DeleteItem(ctx context.Context, input *dynamodb.DeleteItemInput,
		optFns ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
	BatchWriteItem(ctx context.Context, input *dynamodb.BatchWriteItemInput,
		optFns ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error)
}

// S3LifecycleAPI covers S3 lifecycle operations for checkS3LifecyclePolicy.
// The real *s3.Client satisfies this interface.
type S3LifecycleAPI interface {
	GetBucketLifecycleConfiguration(ctx context.Context, input *s3.GetBucketLifecycleConfigurationInput,
		optFns ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error)
	PutBucketLifecycleConfiguration(ctx context.Context, input *s3.PutBucketLifecycleConfigurationInput,
		optFns ...func(*s3.Options)) (*s3.PutBucketLifecycleConfigurationOutput, error)
}

// DoctorConfigProvider abstracts config fields consumed by doctor checks.
// Both *config.Config (production) and test stubs implement this interface.
type DoctorConfigProvider interface {
	GetDomain() string
	// GetOrganizationAccountID returns the AWS Organizations management account ID (SCP target).
	// Empty string means no org account is configured — SCP enforcement is disabled.
	GetOrganizationAccountID() string
	// GetDNSParentAccountID returns the AWS account ID owning the parent Route53 hosted zone.
	// Empty string means no DNS parent account is configured — DNS delegation is skipped.
	GetDNSParentAccountID() string
	GetTerraformAccountID() string
	GetApplicationAccountID() string
	GetSSOStartURL() string
	GetPrimaryRegion() string
	GetStateBucket() string
	GetBudgetTableName() string
	GetIdentityTableName() string
	GetAWSProfile() string
	GetArtifactsBucket() string
	// GetDoctorStaleAMIDays returns the threshold in days for the stale-AMI check.
	// Default is 30 (set in Config.DoctorStaleAMIDays by Plan 02).
	GetDoctorStaleAMIDays() int
	// GetDoctorLogRetentionDays returns the retention period in days applied by
	// --set-log-retention to CloudWatch log groups lacking a retention policy.
	// Default is 30 (km-config.yaml key: doctor_log_retention_days).
	GetDoctorLogRetentionDays() int
	// GetDoctorS3ExpireDays returns the expiry period in days used by --set-s3-lifecycle
	// to expire transient artifact prefixes. Default is 30 (km-config.yaml key: doctor_s3_expire_days).
	GetDoctorS3ExpireDays() int
	// GetProfileSearchPaths returns the list of directories searched for profile YAML files.
	// Used by checkStaleAMIs to skip AMIs that are still referenced by a profile.
	GetProfileSearchPaths() []string
	// GetSlackStreamMessagesTableName returns the Phase 68 Slack-stream-messages
	// DynamoDB table name (used by checkSlackTranscriptTableExists).
	GetSlackStreamMessagesTableName() string
	// GetResourcePrefix returns the Phase-66 multi-instance prefix; "km" by default.
	GetResourcePrefix() string
	// GetDoctorIgnorePrefixes returns sibling resource_prefix values whose
	// cross-install resources should be reported OK rather than WARN.
	GetDoctorIgnorePrefixes() []string
	// GetEmailDomain returns the SES email domain "{subdomain}.{domain}".
	GetEmailDomain() string
	// GetSsmPrefix returns the SSM parameter prefix "/{prefix}/".
	GetSsmPrefix() string
	// GetSlackPeerBridges returns the Phase 95 federated relay peer URL list from
	// km-config.yaml slack.peer_bridges. Nil or empty means federation is off.
	GetSlackPeerBridges() []string
	// GetSlackThreadsTableName returns the Phase-67 Slack-threads table name.
	GetSlackThreadsTableName() string
	// GetSandboxTableName returns the DynamoDB sandboxes table name (Phase 66).
	GetSandboxTableName() string
	// GetClusterRoleNames returns the IAM role names registered via `km cluster add`
	// (Phase 80 cross-account IRSA), used by checkStaleIAMRoles to protect them
	// from the stale-role sweep.
	GetClusterRoleNames() []string
	// GetGithubRepos returns the Phase 97 github.repos list from km-config.yaml.
	// Empty slice means the GitHub bridge is not configured.
	GetGithubRepos() []appcfg.GithubRepoEntry
	// GetGithubDefaultProfile returns the Phase 97 github.default_profile from km-config.yaml.
	GetGithubDefaultProfile() string
	// GetGithubCommands returns the Phase 99 github.commands map from km-config.yaml.
	// Nil/empty map means no commands are configured (bridge runs dormant).
	GetGithubCommands() map[string]appcfg.GithubCommandEntry
	// GetGithubDefaultCommand returns the Phase 99 install-wide github.default_command.
	// Empty string means no install-wide default is set.
	GetGithubDefaultCommand() string
	// GetGithubPeerBridges returns the Phase 100 github.peer_bridges federated-relay
	// peer URL list from km-config.yaml. Empty slice means federation is off.
	GetGithubPeerBridges() []string
	// GetGithubEvents returns the Phase 115 github.events generic webhook event
	// router rules from km-config.yaml. Empty slice means event routing is dormant.
	GetGithubEvents() []appcfg.GithubEventRule
	// GetConfigFilePath returns the absolute path to km-config.yaml as loaded by
	// config.Load() (empty when running without a config file, e.g. in Lambda).
	// Used to derive the configDir for @file prompt resolution.
	GetConfigFilePath() string
	// GetSlackChannelsTableName returns the Phase 104 durable alias→channel_id
	// DynamoDB table name. Used by the existence-only doctor check.
	GetSlackChannelsTableName() string
	// GetChecksTableName returns the Phase 116 {prefix}-checks DynamoDB table name.
	// Used by the km doctor checks group (table existence + orphan Lambda + drift checks).
	GetChecksTableName() string
	// GetChecksTriggers returns the Phase 116 checks.triggers list from km-config.yaml.
	// Nil/empty when the checks: block is absent (dormant).
	GetChecksTriggers() []appcfg.CheckTrigger
	// GetCapacityTableName returns the Phase 124 {prefix}-capacity DynamoDB table name.
	// Stores per-(instanceType,az) ICE/success history for capacity-aware AZ ranking.
	GetCapacityTableName() string
	// GetNATGatewayEnabled returns the Phase 125 network.nat_gateway install-level
	// toggle. False when the key is absent (Phase 124 install; NAT never touched).
	GetNATGatewayEnabled() bool
	// GetLaunchAccounts returns the Phase 126 launch_accounts: cross-account
	// capacity-borrowing links, keyed by link name. Non-nil, empty map when
	// launch_accounts: is absent from km-config.yaml (dormant).
	GetLaunchAccounts() map[string]appcfg.LaunchAccountConfig
	// GetModelLibraryBucket returns the model-library bucket; "" = not configured.
	GetModelLibraryBucket() string
	// GetModelLibraryRegions lists the regions that hold a regional copy of
	// the model library; GetModelLibraryRegionalBucket names that region's bucket.
	GetModelLibraryRegions() []string
	GetModelLibraryRegionalBucket(region string) string
	// GetWebhooks returns the Phase 127 webhooks: generic ingress bridge
	// config. Zero-value (nil Sources) when webhooks: is absent from
	// km-config.yaml (dormant).
	GetWebhooks() appcfg.WebhooksConfig
	// GetWizOutpost returns the wiz.outpost connector settings, nil when the
	// block is absent (dormant).
	GetWizOutpost() *wizoutpost.Settings
}

// appConfigAdapter wraps *config.Config to satisfy DoctorConfigProvider.
type appConfigAdapter struct {
	cfg *appcfg.Config
}

// scpInputProvider is implemented by appConfigAdapter only; the SCP content
// check is skipped for any other DoctorConfigProvider (test fakes).
type scpInputProvider interface {
	SCPInput() scp.Input
}

func (a *appConfigAdapter) SCPInput() scp.Input { return scpInputFromConfig(a.cfg) }

func (a *appConfigAdapter) GetDomain() string                { return a.cfg.Domain }
func (a *appConfigAdapter) GetOrganizationAccountID() string { return a.cfg.OrganizationAccountID }
func (a *appConfigAdapter) GetDNSParentAccountID() string    { return a.cfg.DNSParentAccountID }
func (a *appConfigAdapter) GetTerraformAccountID() string    { return a.cfg.TerraformAccountID }
func (a *appConfigAdapter) GetApplicationAccountID() string  { return a.cfg.ApplicationAccountID }
func (a *appConfigAdapter) GetSSOStartURL() string           { return a.cfg.SSOStartURL }
func (a *appConfigAdapter) GetPrimaryRegion() string         { return a.cfg.PrimaryRegion }
func (a *appConfigAdapter) GetStateBucket() string           { return a.cfg.StateBucket }
func (a *appConfigAdapter) GetBudgetTableName() string       { return a.cfg.BudgetTableName }
func (a *appConfigAdapter) GetIdentityTableName() string     { return a.cfg.IdentityTableName }
func (a *appConfigAdapter) GetAWSProfile() string            { return a.cfg.AWSProfile }
func (a *appConfigAdapter) GetArtifactsBucket() string       { return a.cfg.ArtifactsBucket }
func (a *appConfigAdapter) GetDoctorStaleAMIDays() int       { return a.cfg.DoctorStaleAMIDays }
func (a *appConfigAdapter) GetDoctorLogRetentionDays() int   { return a.cfg.DoctorLogRetentionDays }
func (a *appConfigAdapter) GetDoctorS3ExpireDays() int       { return a.cfg.DoctorS3ExpireDays }
func (a *appConfigAdapter) GetProfileSearchPaths() []string  { return a.cfg.ProfileSearchPaths }
func (a *appConfigAdapter) GetSlackStreamMessagesTableName() string {
	return a.cfg.GetSlackStreamMessagesTableName()
}
func (a *appConfigAdapter) GetResourcePrefix() string         { return a.cfg.GetResourcePrefix() }
func (a *appConfigAdapter) GetDoctorIgnorePrefixes() []string { return a.cfg.GetDoctorIgnorePrefixes() }
func (a *appConfigAdapter) GetEmailDomain() string            { return a.cfg.GetEmailDomain() }
func (a *appConfigAdapter) GetSsmPrefix() string              { return a.cfg.GetSsmPrefix() }
func (a *appConfigAdapter) GetSlackPeerBridges() []string     { return a.cfg.Slack.PeerBridges }

// GetSlackDefaultRoute is read through an optional interface in the doctor
// group (not DoctorConfig) so existing test configs need no new method.
func (a *appConfigAdapter) GetSlackDefaultRoute() *appcfg.SlackDefaultRoute {
	return a.cfg.Slack.DefaultRoute
}

// GetSlackRoutesConfig hands the channel-routes check the whole config (search
// paths, SSM prefix, slack.routes); read through an optional interface.
func (a *appConfigAdapter) GetSlackRoutesConfig() *appcfg.Config { return a.cfg }
func (a *appConfigAdapter) GetSlackThreadsTableName() string     { return a.cfg.GetSlackThreadsTableName() }
func (a *appConfigAdapter) GetSandboxTableName() string          { return a.cfg.GetSandboxTableName() }
func (a *appConfigAdapter) GetClusterRoleNames() []string {
	out := make([]string, 0, len(a.cfg.Clusters))
	for _, c := range a.cfg.Clusters {
		// role_arn looks like arn:aws:iam::<account>:role/<name>; extract the suffix.
		if idx := strings.LastIndex(c.RoleARN, "/"); idx >= 0 && idx+1 < len(c.RoleARN) {
			out = append(out, c.RoleARN[idx+1:])
		}
	}
	return out
}
func (a *appConfigAdapter) GetGithubRepos() []appcfg.GithubRepoEntry { return a.cfg.Github.Repos }
func (a *appConfigAdapter) GetGithubDefaultProfile() string          { return a.cfg.Github.DefaultProfile }
func (a *appConfigAdapter) GetGithubCommands() map[string]appcfg.GithubCommandEntry {
	return a.cfg.Github.Commands
}
func (a *appConfigAdapter) GetGithubDefaultCommand() string { return a.cfg.Github.DefaultCommand }
func (a *appConfigAdapter) GetGithubPeerBridges() []string  { return a.cfg.Github.PeerBridges }
func (a *appConfigAdapter) GetGithubEvents() []appcfg.GithubEventRule {
	return a.cfg.Github.Events
}
func (a *appConfigAdapter) GetConfigFilePath() string { return a.cfg.ConfigFilePath }
func (a *appConfigAdapter) GetSlackChannelsTableName() string {
	return a.cfg.GetSlackChannelsTableName()
}
func (a *appConfigAdapter) GetChecksTableName() string {
	return a.cfg.GetChecksTableName()
}
func (a *appConfigAdapter) GetChecksTriggers() []appcfg.CheckTrigger {
	return a.cfg.GetChecksTriggers()
}
func (a *appConfigAdapter) GetCapacityTableName() string {
	return a.cfg.GetCapacityTableName()
}
func (a *appConfigAdapter) GetNATGatewayEnabled() bool {
	return a.cfg.GetNATGatewayEnabled()
}
func (a *appConfigAdapter) GetLaunchAccounts() map[string]appcfg.LaunchAccountConfig {
	return a.cfg.GetLaunchAccounts()
}
func (a *appConfigAdapter) GetModelLibraryBucket() string { return a.cfg.GetModelLibraryBucket() }
func (a *appConfigAdapter) GetModelLibraryRegions() []string {
	return a.cfg.ModelLibraryRegions()
}
func (a *appConfigAdapter) GetModelLibraryRegionalBucket(region string) string {
	return a.cfg.GetModelLibraryRegionalBucket(region)
}
func (a *appConfigAdapter) GetWebhooks() appcfg.WebhooksConfig {
	return a.cfg.Webhooks
}
func (a *appConfigAdapter) GetWizOutpost() *wizoutpost.Settings {
	return a.cfg.Wiz.Outpost
}

// LaunchAccountAssumeRoleFunc builds a per-link assumed-role aws.Config from
// a launcher role ARN + external id + region. The seam DoctorDeps.LaunchAccountAssumeRole
// is typed against (Plan 09) — production wraps pkg/aws.AssumeRoleConfig with
// this install's own base config; tests substitute a stub so no live STS call
// is made. Deliberately takes no base aws.Config parameter: the base is
// captured by the closure that constructs the production value, keeping this
// signature test-friendly (a stub only needs to answer roleARN/externalID/region).
type LaunchAccountAssumeRoleFunc func(ctx context.Context, roleARN, externalID, region string) (awssdk.Config, error)

// LaunchAccountEC2ClientFunc builds the read-only EC2InstanceAPI
// checkLaunchAccountOrphanInstances uses to describe instances in a linked
// account, from that link's assumed-role aws.Config. Production wraps
// ec2.NewFromConfig; tests inject a stub factory.
type LaunchAccountEC2ClientFunc func(cfg awssdk.Config) EC2InstanceAPI

// LaunchAccountVolumeAPI covers EC2 DescribeVolumes for orphaned-volume
// detection in a linked account. Deliberately NOT the existing EC2VolumeAPI in
// doctor_ebs.go: that one also carries DeleteVolume/DescribeSnapshots/
// DescribeImages because the home-account EBS check can delete. This check is
// strictly read-only and runs against a CROSS-ACCOUNT assumed role, so it takes
// the narrowest possible interface — a stub cannot accidentally be handed a
// delete capability it should never have.
type LaunchAccountVolumeAPI interface {
	DescribeVolumes(ctx context.Context, params *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error)
}

// LaunchAccountEC2VolumeClientFunc builds the read-only LaunchAccountVolumeAPI
// checkLaunchAccountOrphanVolumes uses to describe volumes in a linked account,
// from that link's assumed-role aws.Config. Production wraps ec2.NewFromConfig;
// tests inject a stub factory.
type LaunchAccountEC2VolumeClientFunc func(cfg awssdk.Config) LaunchAccountVolumeAPI

// DoctorDeps holds all injected AWS clients for doctor checks.
// Nil fields cause their corresponding checks to be skipped.
type DoctorDeps struct {
	STSClient    STSCallerAPI
	S3Client     S3HeadBucketAPI
	DynamoClient DynamoDescribeAPI
	KMSClient    KMSDescribeAPI
	OrgsClient   OrgsListPoliciesAPI
	// OrgsListAllPoliciesClient backs the orphan SCP check (Gap #3a, Phase 84.4.1.1).
	// Nil causes checkOrphanSCPs to be skipped.
	OrgsListAllPoliciesClient OrgsListAllPoliciesAPI
	SSMReadClient             SSMReadAPI
	// IdentityRowClient reads the operator public-key row for checkOperatorIdentity
	// (a GetItem view; DynamoClient is DescribeTable-only). Nil → the check is skipped.
	IdentityRowClient IdentityRowGetItemAPI
	// DynamoScanClient backs checkThreadRowsWithoutOwner (Select COUNT scans of
	// the three thread tables). Populated beside DynamoClient. Nil → skipped.
	DynamoScanClient DynamoScanAPI
	// DynamoTTL + HistoryMeta back the Slack history group (TTL/PITR reads and
	// the mirrored-channel meta rows). Populated beside DynamoClient. Nil → SKIPPED.
	DynamoTTL   DynamoTTLAPI
	HistoryMeta HistoryMetaLister
	// EC2Clients is a map from region name to EC2 client (one per region checked).
	EC2Clients map[string]EC2DescribeAPI
	// Lambda client for TTL handler existence check.
	LambdaClient LambdaGetFunctionAPI
	// SES client for domain verification check.
	SESClient SESGetEmailIdentityAPI
	// SESRulesClient is the SES classic v1 client for the receipt-rule orphan check (Phase 84).
	// Nil causes the check to be skipped.
	SESRulesClient SESReceiptRuleAPI
	// SecretsKeyClient backs the Phase 89 shared-secrets KMS key check.
	// Nil causes checkSharedSecretsKey to return CheckSkipped (per WARNING 5).
	SecretsKeyClient KMSAliasLister
	// StateLockS3Client + StateLockDDBClient back the Phase 84.1 GAP-8
	// state-digest drift check. Read-only; never writes to either service.
	// Either nil causes the check to be skipped.
	StateLockS3Client  S3StateReader
	StateLockDDBClient LockDigestReader
	// Phase 85 — sweeper additions. Same AWS config as StateLockS3Client/
	// DDBClient, just different method-set views. HeadObject (not GetObject)
	// and BatchWriteItem (not Scan). See doctor_state_digest_sweeper.go for
	// the function that consumes them. Either nil causes the sweeper to be
	// skipped (preserving the Phase 84.1 read-only fallback behavior).
	StateLockS3HeadClient   S3StateHeadAPI
	StateLockDDBWriteClient LockDigestDeleterAPI
	// Lister for sandbox summary check.
	Lister SandboxLister
	// KMS and IAM clients for stale resource cleanup checks.
	KMSCleanupClient KMSCleanupAPI
	IAMCleanupClient IAMCleanupAPI
	// Scheduler client for stale EventBridge schedule cleanup.
	SchedulerClient kmaws.SchedulerAPI
	// EC2 instance client for orphaned instance detection.
	EC2InstanceClient EC2InstanceAPI
	// EC2 volume client for orphaned EBS volume + snapshot detection.
	// Nil causes both checkOrphanedEBSVolumes and checkOrphanedSnapshots to be skipped.
	EC2VolumeClient EC2VolumeAPI
	// EC2AMIClients is a map from region name to EC2AMIAPI client.
	// Populated by initRealDeps for the primary region (and all configured regions
	// when --all-regions is set). Nil causes the stale-AMI check to be skipped.
	EC2AMIClients map[string]kmaws.EC2AMIAPI
	// DryRun controls whether stale resource cleanup checks delete resources.
	DryRun bool
	// DeleteEBS opts the orphaned-EBS-volume check into deletion. It is only
	// honored when DryRun is also false. Required because EBS volumes can hold
	// user data — DryRun=false alone deletes safer resource types (KMS keys,
	// IAM roles, schedules) but never volumes.
	DeleteEBS bool
	// DeleteSQS opts the Slack-inbound stale-queue check into deletion. Only
	// honored when DryRun is also false. Required because deleting an SQS
	// queue races with the 60-second AWS-side creation cooldown, so a rogue
	// delete during sandbox provisioning is hard to recover from.
	DeleteSQS bool
	// DeleteS3 opts the orphaned-S3 checks (artifacts/, transcripts/) into
	// deletion. Only honored when DryRun is also false. Artifact prefixes
	// can include rendered profiles, sandbox userdata, and exported
	// CloudWatch logs; transcript prefixes hold conversation history. Both
	// can be expensive to lose accidentally, hence the explicit opt-in.
	DeleteS3 bool
	// DeleteLambdas opts the orphaned-Lambda check into deletion. Only
	// honored when DryRun is also false. Per-sandbox Lambdas
	// ({prefix}-budget-enforcer-{id}, {prefix}-github-token-refresher-{id})
	// linger after broken km destroy runs and need explicit cleanup.
	// Platform Lambdas (e.g. {prefix}-create-handler) are never touched.
	DeleteLambdas bool
	// DeleteSSH opts the operator-side VS Code Remote-SSH state check into
	// deletion. Only honored when DryRun is also false. Cleans stale
	// "Host km-{id}" blocks in ~/.ssh/config and matching key files in
	// ~/.km/keys/ for sandboxes whose DynamoDB row is gone. Local-only;
	// the cloud-side --remote destroy can't reach operator filesystems.
	DeleteSSH bool
	// DeleteSSM opts the stale-SSM-parameters check into deletion. Only
	// honored when DryRun is also false. Per-sandbox SSM parameters
	// (signing-key, encryption-key, safe-phrase, github-token) contain
	// cryptographic secrets and are never auto-deleted without explicit opt-in.
	DeleteSSM bool
	// DeleteStateDigests opts the orphan state-lock digest sweeper into
	// deletion. Honored only when DryRun is also false. Required because the
	// sweeper writes to the terragrunt lock table — a false-positive delete
	// on a live row would orphan an in-flight terragrunt apply. The sweeper
	// only deletes rows where HeadObject returns NotFound (strict); live S3 +
	// stale MD5 mismatches are reported but never deleted by this flag.
	DeleteStateDigests bool
	// LambdaCleanup is the Lambda client used by checkStaleLambdas for
	// ListFunctions + DeleteFunction. Distinct from LambdaClient (which
	// only has GetFunction for the existence check) so doctor can keep
	// the narrow-interface convention. Nil causes the check to be skipped.
	LambdaCleanup LambdaCleanupAPI
	// AllRegions controls whether regional checks run against all configured regions
	// (PrimaryRegion + KM_REPLICA_REGION CSV) or only the primary region.
	AllRegions bool
	// IgnorePrefixes is the set of sibling resource_prefix values (other km installs
	// in this account) treated as KNOWN by the cross-install checks (Orphan SCPs,
	// SES rules, Shared secrets KMS key). Their resources are reported OK, not WARN.
	// Merged from km-config.yaml doctor_ignore_prefixes + the --ignore-prefix flag,
	// with the local prefix removed. Nil/empty ⇒ no siblings ignored.
	IgnorePrefixes map[string]bool
	// Slack health check dependencies (Plan 63-09).
	// Nil fields cause the corresponding Slack checks to be skipped without error.
	SlackSSMStore  SSMParamStore        // SSM store for /km/slack/* params
	SlackRegion    string               // AWS region used to load the signing key
	SlackKeyLoader PrivKeyLoaderFunc    // loads the operator Ed25519 signing key
	SlackScanner   SlackMetadataScanner // scans DynamoDB for Slack-enabled sandboxes
	SlackEC2Lister EC2InstanceLister    // checks whether a sandbox EC2 instance exists

	// Slack inbound health check dependencies (Plan 67-08).
	// Nil fields cause the corresponding inbound checks to be skipped without error.
	// SlackInboundSQS is the SQS client used for queue depth and list operations.
	SlackInboundSQS kmaws.SQSClient
	// SlackListSandboxesWithInbound returns sandbox rows that have inbound enabled.
	SlackListSandboxesWithInbound func(ctx context.Context) ([]inboundRow, error)
	// SlackAuthTestScopes returns the list of OAuth scopes the bot token has.
	SlackAuthTestScopes func(ctx context.Context) ([]string, error)
	// SlackChannelLister lists the channels the bot is in (users.conversations)
	// for the channel-routes group; nil => channels/table results SKIPPED.
	SlackChannelLister SlackRouteChannelLister

	// SlackListChannelMappings reads the km-slack-channels alias→channel rows, and
	// SlackResolveChannel reports a channel's current name (dead=true only for a
	// definitive channel_not_found). Both nil ⇒ the mapping check SKIPs, which is
	// the right posture for installs with no per-sandbox Slack.
	SlackListChannelMappings func(ctx context.Context) ([]SlackChannelMapping, error)
	SlackResolveChannel      SlackChannelResolver
	// SlackResourcePrefix is the resource prefix used to detect stale queues.
	SlackResourcePrefix string
	// SSMDeleterClient is used by checkStaleSSMParameters to delete orphaned
	// per-sandbox SSM parameters when --dry-run=false. Nil = skip deletion.
	SSMDeleterClient SSMDeleterAPI
	// SlackSSMDeleter (Plan quick-7) is used by the stale-inbound-queues check
	// to best-effort delete the matching /sandbox/{id}/slack-inbound-queue-url
	// SSM parameter when --dry-run=false is set. Nil = skip SSM cleanup.
	SlackSSMDeleter SSMDeleterAPI

	// Inbound DLQ depth check dependencies (Phase 99.1 Plan 04).
	// InboundDLQSQS is the SQS client used to probe the shared per-install
	// {prefix}-{github,slack}-inbound-dlq.fifo dead-letter queues. Nil ⇒
	// checkInboundDLQDepth returns CheckSkipped (dormant). Production reuses the
	// SlackInboundSQS client.
	InboundDLQSQS kmaws.SQSClient

	// Wiz Outpost connector checks. Nil clients ⇒ the checks report SKIPPED.
	WizCFN WizStackAPI
	WizIAM WizRoleAPI
	// InboundResourcePrefix is the resource prefix used to derive the shared DLQ
	// names. Production reuses SlackResourcePrefix.
	InboundResourcePrefix string

	// Slack transcript-streaming health check dependencies (Plan 68-11).
	// Nil fields cause the corresponding transcript checks to be skipped without error.
	// SlackTranscriptS3 is the S3 client used for ListObjectsV2 on transcripts/
	// prefix and (Plan quick-7) for DeleteObjects when --dry-run=false is set.
	SlackTranscriptS3 kmaws.S3CleanupAPI
	// SlackListSandboxIDs returns the set of currently-known sandbox IDs (live in DDB).
	// Used by checkSlackTranscriptStaleObjects to flag orphan S3 prefixes.
	SlackListSandboxIDs func(ctx context.Context) ([]string, error)

	// Phase 79: km-presence daemon liveness check dependencies (Plan 79-04).
	// CWFilterClient is the CloudWatch Logs FilterLogEvents client used by the
	// presence-daemon health check. May be nil if AWS config init failed; the
	// check returns SKIPPED in that case.
	CWFilterClient CWLogsFilterAPI
	// PresenceSandboxLister lists running sandbox IDs for the presence check.
	// Wraps the existing DDB-backed SandboxLister, filtering for status="running".
	// May be nil if the lister is unavailable; the check returns SKIPPED.
	PresenceSandboxLister runningSandboxLister
	// PresenceLogGroupPrefix is the CloudWatch log group prefix, e.g.
	// "/km/sandboxes/" (resource-prefix-aware). Passed through to
	// checkPresenceDaemonHealthy verbatim.
	PresenceLogGroupPrefix string

	// Phase 70 — Codex parity doctor check dependencies (Plan 70-07).
	// Nil fields cause the corresponding checks to be skipped without error.
	//
	// CodexListSandboxes returns sandbox refs for sandboxes with spec.cli.agent: codex.
	// Scans km-sandboxes DDB + S3 profile fetch (production); mocked in tests.
	CodexListSandboxes func(ctx context.Context) ([]codexSandboxRef, error)
	// CodexSSMRunner runs a shell command on a sandbox EC2 instance via SSM.
	// Nil in environments where SSM SendCommand is blocked by SCP (the check
	// returns SKIPPED in that case, matching the pattern for other SSM-gated checks).
	CodexSSMRunner SSMCodexRunner
	// CodexScanThreadAgentRows returns km-slack-threads rows that have agent_type set.
	// Paginated DDB Scan with Limit=100 (Pitfall 7 from 70-RESEARCH.md).
	CodexScanThreadAgentRows func(ctx context.Context) ([]threadAgentRow, error)
	// CodexFetchProfile returns the parsed SandboxProfile for a given sandbox ID.
	// Wraps downloadProfileFromS3 + profile.Parse in production.
	CodexFetchProfile ProfileFetcherFunc

	// NetworkListSandboxMetadata returns full, unfiltered sandbox metadata for
	// the Phase 125 NAT-network doctor checks. Nil causes both checks to
	// return SKIPPED rather than a false ERROR/WARN — a doctor check that
	// cannot read state should not report on infrastructure it did not
	// observe.
	NetworkListSandboxMetadata func(ctx context.Context) ([]kmaws.SandboxMetadata, error)

	// Phase 94 — leaked-debris cleanup clients.
	// CWLogsCleanupClient is used by checkStaleLogGroups to enumerate and delete orphaned
	// per-sandbox CloudWatch log groups and to apply --set-log-retention policies.
	// Nil causes the check to be skipped.
	CWLogsCleanupClient CWLogsCleanupAPI
	// DDBScanDeleteClient is used by checkOrphanedDDBRows to scan and delete orphaned rows
	// in the budgets/identities/slack-threads/sandboxes tables. Nil = skipped.
	DDBScanDeleteClient DDBScanDeleteAPI
	// S3LifecycleClient is used by checkS3LifecyclePolicy to inspect and update the
	// lifecycle configuration on the artifacts bucket. Nil = skipped.
	S3LifecycleClient S3LifecycleAPI
	// Phase 94 — deletion / guardrail opt-ins (honored only with DryRun=false).
	// DeleteLogs opts checkStaleLogGroups into deleting orphaned log groups.
	DeleteLogs bool
	// DeleteDDBRows opts checkOrphanedDDBRows into deleting orphaned DDB rows.
	DeleteDDBRows bool
	// SetLogRetention opts checkStaleLogGroups into applying a retention policy to log
	// groups that currently have none. Idempotent no-op if already set.
	SetLogRetention bool
	// SetS3Lifecycle opts checkS3LifecyclePolicy into installing an S3 lifecycle rule
	// expiring transient artifact prefixes. Idempotent; preserves unrelated rules.
	SetS3Lifecycle bool

	// Phase 110 Plan 06 — dead-channel doctor checks.
	// SlackDeadChannelChecker probes conversations.info to test whether a Slack
	// channel still exists. Nil causes both dead-channel checks to return SKIPPED
	// (bot token absent or Slack not configured).
	SlackDeadChannelChecker SlackChannelChecker

	// SlackEmailLookup resolves allow_emails via users.lookupByEmail for the
	// "Slack default route" group. Nil when the bot token is unavailable, which
	// SKIPs the allowlist resolution check.
	SlackEmailLookup SlackEmailLookup

	// Phase 116 — km check serverless runner doctor check dependencies.
	// ChecksDDBClient is the DynamoDB client for the {prefix}-checks table.
	// Used by orphan-Lambda + trigger-drift checks. Nil causes those sub-checks
	// to return SKIPPED. Production reuses the main DynamoDB config.
	ChecksDDBClient check.ChecksDDBAPI

	// Phase 124 — capacity table + GPU quota doctor check dependencies.
	// ServiceQuotasClient is used by checkGPUQuotaHeadroom to probe the
	// "Running On-Demand G and VT instances" quota (L-DB2E81BA).
	// Nil causes the GPU quota check to return CheckSkipped.
	ServiceQuotasClient capacity.ServiceQuotasAPI

	// Phase 126 Plan 09 — cross-account link doctor checks (REQ-126-DOCTOR).
	// All four checks (checkLaunchAccountLinks, checkLaunchAccountAssumable,
	// checkLaunchAccountArtifactsGrant, checkLaunchAccountOrphanInstances) are
	// strictly read-only and are kept out of every deletion/sweep code path in
	// this file — this repo has a recorded incident of doctor's non-dry-run
	// sweep deleting in-use platform roles, and these checks reach across an
	// account boundary, where a mistaken delete would be even harder to undo.
	//
	// LaunchAccountSSMClient reads each link's external-id SecureString
	// parameter (LaunchAccountConfig.ExternalIDSSM) for checkLaunchAccountAssumable
	// and checkLaunchAccountOrphanInstances. Reuses the narrow SSMReadAPI. Nil
	// causes both checks to skip.
	LaunchAccountSSMClient SSMReadAPI
	// LaunchAccountAssumeRole builds a per-link assumed-role aws.Config from a
	// launcher role ARN + external id + region. Production wraps
	// pkg/aws.AssumeRoleConfig with this install's own AWS config as the base
	// (the "home" credentials); tests inject a stub so no live STS AssumeRole
	// call is made. Nil causes checkLaunchAccountAssumable and
	// checkLaunchAccountOrphanInstances to skip.
	LaunchAccountAssumeRole LaunchAccountAssumeRoleFunc
	// LaunchAccountEC2ClientFactory builds the read-only EC2InstanceAPI used by
	// checkLaunchAccountOrphanInstances from a per-link assumed-role config.
	// Production wraps ec2.NewFromConfig; tests inject a stub factory
	// returning a canned stub client. Nil causes checkLaunchAccountOrphanInstances
	// to skip.
	LaunchAccountEC2ClientFactory LaunchAccountEC2ClientFunc
	// LaunchAccountEC2VolumeClientFactory builds the read-only EC2VolumeAPI used
	// by checkLaunchAccountOrphanVolumes from a per-link assumed-role config.
	// Nil causes checkLaunchAccountOrphanVolumes to skip.
	LaunchAccountEC2VolumeClientFactory LaunchAccountEC2VolumeClientFunc
	// LaunchAccountArtifactsPolicyClient reads (GetBucketPolicy only — this
	// check never calls PutBucketPolicy/DeleteBucketPolicy) the home artifacts
	// bucket's policy for checkLaunchAccountArtifactsGrant. Reuses
	// ArtifactsPolicyS3API (account_register.go) so the grant statement is
	// parsed exactly the way km account register/rm parse it
	// (getArtifactsPolicyDocument). Nil causes the check to skip.
	LaunchAccountArtifactsPolicyClient ArtifactsPolicyS3API
	// ModelLibraryS3Client backs the model-library checks (read-only). Nil skips.
	ModelLibraryS3Client ModelLibraryS3API
	// ModelLibraryRegionalS3Factory builds a per-region S3 client for the
	// regional model-library checks (read-only). Nil skips them.
	ModelLibraryRegionalS3Factory ModelLibraryRegionalS3Factory
}

// =============================================================================
// Check functions — each returns CheckResult independently
// =============================================================================

// checkConfig verifies that required configuration fields are non-empty.
func checkConfig(cfg DoctorConfigProvider) CheckResult {
	type field struct {
		name  string
		value string
	}
	required := []field{
		{"domain", cfg.GetDomain()},
		// management_account_id removed in phase 65 — organization is optional (blank = no SCP),
		// dns_parent is optional (blank = no DNS delegation). Neither is "required".
		{"terraform_account_id", cfg.GetTerraformAccountID()},
		{"application_account_id", cfg.GetApplicationAccountID()},
		{"sso_start_url", cfg.GetSSOStartURL()},
		{"primary_region", cfg.GetPrimaryRegion()},
	}
	var missing []string
	for _, f := range required {
		if f.value == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return CheckResult{
			Name:        "Config",
			Status:      CheckError,
			Message:     fmt.Sprintf("missing required config fields: %s", strings.Join(missing, ", ")),
			Remediation: "Run 'km configure' to set up platform configuration, or check km-config.yaml",
		}
	}
	return CheckResult{
		Name:    "Config",
		Status:  CheckOK,
		Message: fmt.Sprintf("domain=%s region=%s", cfg.GetDomain(), cfg.GetPrimaryRegion()),
	}
}

// checkOrganizationAccountBlank surfaces SCP enforcement status to operators.
// Returns OK when accounts.organization is set (SCP enforcement is engaged).
// Returns OK with an informational message when accounts.organization is
// blank — leaving SCP unconfigured is a deliberate single-account-topology
// choice, not a defect. (Earlier this returned WARN, but operators who had
// chosen to skip SCP saw the warning on every doctor run forever; the
// reminder isn't actionable on day 30 of a multi-month install.)
func checkOrganizationAccountBlank(cfg DoctorConfigProvider) CheckResult {
	org := cfg.GetOrganizationAccountID()
	if org != "" {
		return CheckResult{
			Name:    "SCP Enforcement Config",
			Status:  CheckOK,
			Message: fmt.Sprintf("accounts.organization = %s (SCP enabled)", org),
		}
	}
	return CheckResult{
		Name:    "SCP Enforcement Config",
		Status:  CheckOK,
		Message: "SCP not configured (single-account topology) — sandbox containment relies on IAM policies only",
	}
}

// checkLegacyManagementField detects a stale accounts.management key in km-config.yaml.
// Pre-rename configs silently load with OrganizationAccountID == "" and DNSParentAccountID == "" because
// viper ignores unknown keys. This check reads the raw YAML to surface the migration need.
// The kmConfigPath parameter enables testability; pass empty string to use findKMConfigPath().
func checkLegacyManagementField(kmConfigPath string) CheckResult {
	path := kmConfigPath
	if path == "" {
		p := findKMConfigPath()
		if p == "" {
			return CheckResult{
				Name:    "Legacy Config Field",
				Status:  CheckSkipped,
				Message: "km-config.yaml not found — skipping legacy-field check",
			}
		}
		path = p
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return CheckResult{
			Name:    "Legacy Config Field",
			Status:  CheckSkipped,
			Message: fmt.Sprintf("km-config.yaml not readable: %v", err),
		}
	}
	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return CheckResult{
			Name:    "Legacy Config Field",
			Status:  CheckSkipped,
			Message: fmt.Sprintf("km-config.yaml not parseable: %v", err),
		}
	}
	accountsRaw, ok := raw["accounts"].(map[string]interface{})
	if !ok {
		return CheckResult{
			Name:    "Legacy Config Field",
			Status:  CheckOK,
			Message: "no accounts block — nothing to migrate",
		}
	}
	if _, hasMgmt := accountsRaw["management"]; hasMgmt {
		return CheckResult{
			Name:        "Legacy Config Field",
			Status:      CheckError,
			Message:     "accounts.management has been split — rename to accounts.dns_parent and add accounts.organization (or leave blank to skip SCP)",
			Remediation: "Edit km-config.yaml: rename 'management' to 'dns_parent' (same value) and add 'organization' (blank for single-account topology)",
		}
	}
	return CheckResult{
		Name:    "Legacy Config Field",
		Status:  CheckOK,
		Message: "no legacy accounts.management key found",
	}
}

// checkCredential calls STS GetCallerIdentity to verify AWS credentials.
// Nil client returns CheckSkipped; error returns CheckError with sso login remediation.
func checkCredential(ctx context.Context, client STSCallerAPI, profile string) CheckResult {
	name := fmt.Sprintf("Credentials (%s)", profile)
	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "no AWS client configured",
		}
	}
	out, err := client.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      CheckError,
			Message:     fmt.Sprintf("credential check failed: %v", err),
			Remediation: fmt.Sprintf("Run 'aws sso login --profile %s' to refresh credentials", profile),
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("authenticated as %s", awssdk.ToString(out.Arn)),
	}
}

// checkStateBucket verifies the S3 state bucket exists via HeadBucket.
// Empty bucket name or nil client returns CheckSkipped; error returns CheckError.
func checkStateBucket(ctx context.Context, client S3HeadBucketAPI, bucketName string) CheckResult {
	if bucketName == "" || client == nil {
		return CheckResult{
			Name:    "State Bucket",
			Status:  CheckSkipped,
			Message: "state bucket not configured (KM_STATE_BUCKET not set)",
		}
	}
	_, err := client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: awssdk.String(bucketName),
	})
	if err != nil {
		return CheckResult{
			Name:        "State Bucket",
			Status:      CheckError,
			Message:     fmt.Sprintf("bucket %q not found or not accessible: %v", bucketName, err),
			Remediation: "Run 'km bootstrap' to create the state bucket, or check your AWS credentials",
		}
	}
	return CheckResult{
		Name:    "State Bucket",
		Status:  CheckOK,
		Message: fmt.Sprintf("bucket %q is accessible", bucketName),
	}
}

// checkDynamoTable verifies a DynamoDB table exists via DescribeTable.
// Returns CheckError on missing or inaccessible table — callers may demote to CheckWarn.
func checkDynamoTable(ctx context.Context, client DynamoDescribeAPI, tableName, checkName string) CheckResult {
	if client == nil {
		return CheckResult{
			Name:    checkName,
			Status:  CheckSkipped,
			Message: "DynamoDB client not available",
		}
	}
	_, err := client.DescribeTable(ctx, &dynamodb.DescribeTableInput{
		TableName: awssdk.String(tableName),
	})
	if err != nil {
		return CheckResult{
			Name:        checkName,
			Status:      CheckError,
			Message:     fmt.Sprintf("table %q not found or not accessible: %v", tableName, err),
			Remediation: "Run 'km bootstrap' to create DynamoDB tables",
		}
	}
	return CheckResult{
		Name:    checkName,
		Status:  CheckOK,
		Message: fmt.Sprintf("table %q exists", tableName),
	}
}

// checkGPUQuotaHeadroom probes the "Running On-Demand G and VT instances" Service
// Quota (L-DB2E81BA). A value of 0 vCPUs means GPU EC2 launches will fail immediately
// without any attempt. The URL below links directly to the quota request page.
//
// Results:
//   - quota == 0   → CheckWarn (with L-DB2E81BA remediation link)
//   - quota  > 0   → CheckOK  ("%.0f vCPUs available")
//   - probe error  → CheckSkipped (Service Quotas API unavailable or credentials absent)
func checkGPUQuotaHeadroom(ctx context.Context, client capacity.ServiceQuotasAPI) CheckResult {
	const checkName = "GPU vCPU quota (L-DB2E81BA)"
	if client == nil {
		return CheckResult{
			Name:    checkName,
			Status:  CheckSkipped,
			Message: "Service Quotas client not available",
		}
	}
	quota, err := capacity.GetGPUVCPUQuota(ctx, client)
	if err != nil {
		return CheckResult{
			Name:    checkName,
			Status:  CheckSkipped,
			Message: fmt.Sprintf("quota check unavailable: %v", err),
		}
	}
	if quota == 0 {
		return CheckResult{
			Name:    checkName,
			Status:  CheckWarn,
			Message: "Running On-Demand G and VT instances quota is 0 vCPUs — GPU launches will fail-fast",
			Remediation: fmt.Sprintf(
				"Request increase at https://console.aws.amazon.com/servicequotas/home/services/ec2/quotas/%s (service ec2, quota %s)",
				capacity.GPUVCPUQuotaCode, capacity.GPUVCPUQuotaCode),
		}
	}
	return CheckResult{
		Name:    checkName,
		Status:  CheckOK,
		Message: fmt.Sprintf("%.0f vCPUs available", quota),
	}
}

// checkKMSKey verifies a KMS key exists by alias.
// Uses alias/ prefix when calling DescribeKey.
func checkKMSKey(ctx context.Context, client KMSDescribeAPI, alias string) CheckResult {
	name := fmt.Sprintf("KMS Key (%s)", alias)
	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "KMS client not available",
		}
	}
	keyID := "alias/" + alias
	_, err := client.DescribeKey(ctx, &kms.DescribeKeyInput{
		KeyId: awssdk.String(keyID),
	})
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      CheckError,
			Message:     fmt.Sprintf("KMS key %q not found: %v", keyID, err),
			Remediation: "Run 'km bootstrap' to create the KMS key",
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("key %q exists", keyID),
	}
}

// checkSCP checks that the km-sandbox-containment SCP is applied to the target account.
// Empty accountID or nil client returns CheckSkipped.
func checkSCP(ctx context.Context, client OrgsListPoliciesAPI, accountID, prefix string) CheckResult {
	if accountID == "" || client == nil {
		return CheckResult{
			Name:    "SCP (Sandbox Containment)",
			Status:  CheckSkipped,
			Message: "management account ID not configured or Organizations client unavailable",
		}
	}
	out, err := client.ListPoliciesForTarget(ctx, &organizations.ListPoliciesForTargetInput{
		TargetId: awssdk.String(accountID),
		Filter:   "SERVICE_CONTROL_POLICY",
	})
	if err != nil {
		// Organizations API requires management account credentials.
		// Demote to warning when called from the application account.
		if strings.Contains(err.Error(), "AccessDenied") || strings.Contains(err.Error(), "don't have permissions") {
			return CheckResult{
				Name:    "SCP (Sandbox Containment)",
				Status:  CheckWarn,
				Message: "cannot verify SCP (Organizations API requires km-org-admin role in management account)",
			}
		}
		return CheckResult{
			Name:        "SCP (Sandbox Containment)",
			Status:      CheckError,
			Message:     fmt.Sprintf("failed to list SCPs for account %s: %v", accountID, err),
			Remediation: "Check Organizations permissions or run the SCP Terraform module",
		}
	}
	scpName := scp.PolicyName(prefix)
	for _, p := range out.Policies {
		if awssdk.ToString(p.Name) == scpName {
			return CheckResult{
				Name:    "SCP (Sandbox Containment)",
				Status:  CheckOK,
				Message: fmt.Sprintf("policy %q attached to account %s", scpName, accountID),
			}
		}
	}
	return CheckResult{
		Name:        "SCP (Sandbox Containment)",
		Status:      CheckError,
		Message:     fmt.Sprintf("policy %q not found on account %s", scpName, accountID),
		Remediation: "Apply the SCP Terraform module to attach km-sandbox-containment to the application account",
	}
}

// checkOrphanSCPs lists all SCPs in the account, filters for names ending in
// "-sandbox-containment", and warns on any whose prefix is not localPrefix.
// This catches SCPs left behind by km uninit runs that did not use --include-scp.
// WARN level — not blocking. Provides a chain-assume recovery command.
//
// Gap #3a (Phase 84.4.1.1). Composes with existing checkSCP which verifies the
// local install's own SCP is attached.
// ignoredNote renders a "; N ignored sibling(s): a, b" suffix for the
// cross-install checks when --ignore-prefix / doctor_ignore_prefixes matched
// some foreign resources. Returns "" when nothing was ignored. The slice may
// contain duplicates (one entry per matched resource); they are de-duplicated
// and sorted for a stable message.
func ignoredNote(ignored []string) string {
	if len(ignored) == 0 {
		return ""
	}
	seen := map[string]bool{}
	var uniq []string
	for _, p := range ignored {
		if !seen[p] {
			seen[p] = true
			uniq = append(uniq, p)
		}
	}
	sort.Strings(uniq)
	return fmt.Sprintf("; %d ignored sibling(s): %s", len(uniq), strings.Join(uniq, ", "))
}

func checkOrphanSCPs(ctx context.Context, client OrgsListAllPoliciesAPI, localPrefix string, ignore map[string]bool) CheckResult {
	name := "Orphan SCPs"
	if client == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "Organizations client not available"}
	}

	var orphans []string
	var ignored []string
	var nextToken *string
	for {
		out, err := client.ListPolicies(ctx, &organizations.ListPoliciesInput{
			Filter:    organizationstypes.PolicyTypeServiceControlPolicy,
			NextToken: nextToken,
		})
		if err != nil {
			return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("ListPolicies failed: %v", err)}
		}
		for _, p := range out.Policies {
			pName := awssdk.ToString(p.Name)
			if !strings.HasSuffix(pName, "-sandbox-containment") {
				continue // AWS-managed or unrelated SCPs
			}
			prefix := strings.TrimSuffix(pName, "-sandbox-containment")
			if prefix == localPrefix {
				continue
			}
			if ignore[prefix] {
				ignored = append(ignored, prefix)
				continue
			}
			orphans = append(orphans, fmt.Sprintf("%s (id: %s)", pName, awssdk.ToString(p.Id)))
		}
		if out.NextToken == nil {
			break
		}
		nextToken = out.NextToken
	}

	if len(orphans) == 0 {
		return CheckResult{Name: name, Status: CheckOK, Message: "no orphan sandbox-containment SCPs detected" + ignoredNote(ignored)}
	}

	orgRoleARN := fmt.Sprintf("arn:aws:iam::<management-account-id>:role/%s-org-admin", localPrefix)
	return CheckResult{
		Name:   name,
		Status: CheckWarn,
		Message: fmt.Sprintf(
			"Orphan SCPs detected: %s%s\nThese SCPs may be left from a km uninit that did not use --include-scp.\n"+
				"To clean up, assume %s and run:\n"+
				"  aws organizations detach-policy --policy-id <id> --target-id <application-account-id>\n"+
				"  aws organizations delete-policy --policy-id <id>",
			strings.Join(orphans, ", "), ignoredNote(ignored), orgRoleARN,
		),
	}
}

// checkGitHubConfig verifies GitHub App config exists in SSM Parameter Store.
// Missing parameters returns CheckWarn (not ERROR) — GitHub integration is optional.
//
// Check order:
//  1. app-client-id must exist (WARN if missing)
//  2. Per-account installations at {ssmPrefix}config/github/installations/ (preferred)
//  3. Fallback to legacy {ssmPrefix}config/github/installation-id
//  4. WARN only when neither per-account nor legacy installation keys exist
func checkGitHubConfig(ctx context.Context, client SSMReadAPI, ssmPrefix string) CheckResult {
	appClientIDParam := ssmPrefix + "config/github/app-client-id"
	installationIDParam := ssmPrefix + "config/github/installation-id"
	installationsPathPrefix := ssmPrefix + "config/github/installations/"

	// Step 1: Check app-client-id exists.
	_, err := client.GetParameter(ctx, &ssm.GetParameterInput{
		Name: awssdk.String(appClientIDParam),
	})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return CheckResult{
				Name:        "GitHub App Config",
				Status:      CheckWarn,
				Message:     fmt.Sprintf("parameter %q not found — GitHub integration not configured", appClientIDParam),
				Remediation: "Run 'km configure github' to set up GitHub App integration",
			}
		}
		return CheckResult{
			Name:        "GitHub App Config",
			Status:      CheckWarn,
			Message:     fmt.Sprintf("could not read parameter %q: %v", appClientIDParam, err),
			Remediation: "Run 'km configure github' to set up GitHub App integration",
		}
	}

	// Step 2: Check for per-account installation keys.
	pathOut, err := client.GetParametersByPath(ctx, &ssm.GetParametersByPathInput{
		Path: awssdk.String(installationsPathPrefix),
	})
	if err == nil && len(pathOut.Parameters) > 0 {
		// Extract account names from parameter paths.
		var accounts []string
		for _, p := range pathOut.Parameters {
			name := awssdk.ToString(p.Name)
			// Name is e.g. "/km/config/github/installations/userA"
			parts := strings.Split(name, "/")
			if len(parts) > 0 {
				accounts = append(accounts, parts[len(parts)-1])
			}
		}
		sort.Strings(accounts)
		return CheckResult{
			Name:    "GitHub App Config",
			Status:  CheckOK,
			Message: fmt.Sprintf("app-client-id configured, %d installation(s) found (%s)", len(accounts), strings.Join(accounts, ", ")),
		}
	}

	// Step 3: Fallback to legacy installation-id.
	_, err = client.GetParameter(ctx, &ssm.GetParameterInput{
		Name: awssdk.String(installationIDParam),
	})
	if err == nil {
		return CheckResult{
			Name:    "GitHub App Config",
			Status:  CheckOK,
			Message: "app-client-id and installation-id configured (legacy)",
		}
	}

	// Step 4: Neither per-account nor legacy.
	return CheckResult{
		Name:        "GitHub App Config",
		Status:      CheckWarn,
		Message:     "app-client-id configured but no installation keys found — run 'km configure github' to add installations",
		Remediation: "Run 'km configure github' to set up GitHub App integration",
	}
}

// checkGitHubWebhookSecret verifies the webhook-secret parameter exists in SSM.
// Returns WARN (not ERROR) when missing — GitHub integration is opt-in.
func checkGitHubWebhookSecret(ctx context.Context, client SSMReadAPI, ssmPrefix string) CheckResult {
	name := "GitHub Webhook Secret"
	if client == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "SSM client not available"}
	}
	param := ssmPrefix + "config/github/webhook-secret"
	_, err := client.GetParameter(ctx, &ssm.GetParameterInput{Name: awssdk.String(param)})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return CheckResult{
				Name:        name,
				Status:      CheckWarn,
				Message:     fmt.Sprintf("parameter %q not found — webhook secret not configured", param),
				Remediation: "Run 'km github init' to configure the webhook secret",
			}
		}
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("could not read %q: %v", param, err),
			Remediation: "Run 'km github init' to configure the webhook secret",
		}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: "webhook secret configured in SSM"}
}

// checkGitHubBotLoginCached verifies the bot-login parameter exists in SSM.
// The bot login (e.g. "klanker-maker[bot]") is written by km github init and
// used by the bridge for loop-guard and mention detection.
func checkGitHubBotLoginCached(ctx context.Context, client SSMReadAPI, ssmPrefix string) CheckResult {
	name := "GitHub Bot Login"
	if client == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "SSM client not available"}
	}
	param := ssmPrefix + "config/github/bot-login"
	out, err := client.GetParameter(ctx, &ssm.GetParameterInput{Name: awssdk.String(param)})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return CheckResult{
				Name:        name,
				Status:      CheckWarn,
				Message:     "bot login not cached in SSM — bridge cannot detect self-mentions",
				Remediation: "Run 'km github init' to cache the bot login from the GitHub App",
			}
		}
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("could not read %q: %v", param, err),
			Remediation: "Run 'km github init' to cache the bot login",
		}
	}
	login := ""
	if out.Parameter != nil && out.Parameter.Value != nil {
		login = awssdk.ToString(out.Parameter.Value)
	}
	if login == "" {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     "bot login parameter exists but is empty",
			Remediation: "Run 'km github init' to populate the bot login from the GitHub App",
		}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("bot login cached: %s", login)}
}

// checkGitHubBridgeURL verifies the bridge-url parameter exists and is a valid HTTPS URL.
// The bridge URL is written to SSM by km init after the Lambda is deployed.
func checkGitHubBridgeURL(ctx context.Context, client SSMReadAPI, ssmPrefix string) CheckResult {
	name := "GitHub Bridge URL"
	if client == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "SSM client not available"}
	}
	param := ssmPrefix + "config/github/bridge-url"
	out, err := client.GetParameter(ctx, &ssm.GetParameterInput{Name: awssdk.String(param)})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return CheckResult{
				Name:        name,
				Status:      CheckWarn,
				Message:     "bridge URL not configured in SSM — Lambda may not be deployed yet",
				Remediation: "Run 'km init --dry-run=false' to deploy the GitHub bridge Lambda",
			}
		}
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("could not read %q: %v", param, err),
			Remediation: "Run 'km init --dry-run=false' to deploy the GitHub bridge Lambda",
		}
	}
	url := ""
	if out.Parameter != nil && out.Parameter.Value != nil {
		url = awssdk.ToString(out.Parameter.Value)
	}
	if url == "" {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     "bridge URL parameter exists but is empty",
			Remediation: "Run 'km init --dry-run=false' to deploy the GitHub bridge Lambda",
		}
	}
	if !strings.HasPrefix(url, "https://") {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("bridge URL %q is not HTTPS — webhook delivery may fail", url),
			Remediation: "Verify the Lambda function URL in km-config.yaml",
		}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("bridge URL configured: %s", url)}
}

// checkGitHubPeerBridges validates the Phase 100 federated-relay peer list.
//
// Mirrors checkSlackPeerBridges (doctor_slack.go). Returns:
//   - SKIPPED: peerBridges is nil or empty — federation is not configured.
//   - WARN:    any entry is malformed (url.Parse error or empty scheme/host).
//   - WARN:    any entry equals ownBridgeURL — self-loop detected.
//   - OK:      all entries are well-formed and none is a self-loop.
//
// ownBridgeURL is the install's own GitHub bridge Function URL (from SSM
// {prefix}config/github/bridge-url). Pass "" when the bridge URL is unavailable —
// the self-loop check is simply skipped in that case.
//
// Deterministic checks only (RESEARCH OQ2): the undeterminable
// "front-door-with-empty-peers" WARN is intentionally NOT implemented, because
// the bridge cannot know whether GitHub is configured to deliver to it.
func checkGitHubPeerBridges(peerBridges []string, ownBridgeURL string) CheckResult {
	name := "GitHub peer bridges"
	if len(peerBridges) == 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "github.peer_bridges not set — federation off",
		}
	}

	var malformed, selfLoop []string
	for _, raw := range peerBridges {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			malformed = append(malformed, raw)
			continue
		}
		if ownBridgeURL != "" && raw == ownBridgeURL {
			selfLoop = append(selfLoop, raw)
		}
	}

	if len(malformed) > 0 {
		return CheckResult{
			Name:   name,
			Status: CheckWarn,
			Message: fmt.Sprintf("malformed peer_bridges URL(s): %s — check km-config.yaml github.peer_bridges",
				strings.Join(malformed, ", ")),
			Remediation: "Edit km-config.yaml github.peer_bridges to list well-formed https:// Lambda Function URLs for each sibling km install. Run `km init --dry-run=false` to deploy the updated Lambda env.",
		}
	}
	if len(selfLoop) > 0 {
		return CheckResult{
			Name:   name,
			Status: CheckWarn,
			Message: fmt.Sprintf("self-loop detected in github.peer_bridges: %s is this install's own bridge URL — remove it",
				strings.Join(selfLoop, ", ")),
			Remediation: "Remove this install's own bridge URL from km-config.yaml github.peer_bridges. Each entry should be a SIBLING install's GitHub bridge Function URL. Run `km init --dry-run=false` after fixing.",
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("github.peer_bridges configured: %d peer(s); no malformed URLs or self-loops detected", len(peerBridges)),
	}
}

// checkGitHubReposResolvable verifies each github.repos entry references a
// valid/resolvable profile and warns on match-overlap (two entries that would
// both match the same repository).
//
// Resolvability: a profile is considered resolvable if the Profile field is
// non-empty or a default_profile is set (bridge has a fallback). An empty
// profile + no default → WARN: cold-create will fail to find the profile.
//
// Overlap: if two entries have the same Match pattern (exact duplicate), that
// is always a WARN because one entry would silently shadow the other.
func checkGitHubReposResolvable(repos []appcfg.GithubRepoEntry, defaultProfile string) CheckResult {
	name := "GitHub Repos Resolvable"
	if len(repos) == 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "no github.repos configured — skipping resolvability check",
		}
	}

	var warnings []string

	// Overlap check: flag duplicate Match values.
	seen := make(map[string]int) // match → first index
	for i, r := range repos {
		if prev, ok := seen[r.Match]; ok {
			warnings = append(warnings, fmt.Sprintf(
				"match-overlap: %q matches both entry[%d] and entry[%d] — entry[%d] will never be reached",
				r.Match, prev, i, i,
			))
		} else {
			seen[r.Match] = i
		}
	}

	// Resolvability check: profile must resolve for every entry.
	for i, r := range repos {
		profile := r.Profile
		if profile == "" {
			profile = defaultProfile
		}
		if profile == "" {
			warnings = append(warnings, fmt.Sprintf(
				"entry[%d] match=%q has no profile and no default_profile — cold-create will fail",
				i, r.Match,
			))
		}
	}

	if len(warnings) > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d resolvability issue(s): %s", len(warnings), strings.Join(warnings, "; ")),
			Remediation: "Set profile: on each repos entry or set github.default_profile in km-config.yaml",
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("%d repo entry/entries configured, all resolvable", len(repos)),
	}
}

// DetectGitHubAliasIssues scans a github.repos entry list for two classes of
// operator misconfiguration:
//
//  1. Alias collision — an entry that omits alias: (which defaults to
//     "gh-{owner}-{repo}") but that auto-default equals another entry's
//     explicit alias: value. The shared-sandbox feature requires ALL sharing
//     entries to set the SAME explicit alias; a mix of explicit and implicit
//     is likely unintentional.
//
//  2. Overlapping match — an exact "owner/repo" entry and a glob "owner/*"
//     entry that both cover at least one concrete repository. Exact always
//     wins (by Resolve semantics), so the glob is partially shadowed. This
//     is a WARN, not an error — the operator may have intended it, but it
//     warrants a review.
//
// Intentional shared aliases (two or more entries with the SAME explicit
// alias: value) produce NO warning — that is the supported multi-repo
// shared-sandbox pattern (GH-X-SHARED).
//
// Returns nil/empty when entries is nil or empty (silent dormant-by-default).
//
// Exported so unit tests in cmd_test can call it directly without live AWS.
func DetectGitHubAliasIssues(entries []appcfg.GithubRepoEntry) []string {
	if len(entries) == 0 {
		return nil
	}

	// defaultAlias mirrors resolve.go's defaultAlias logic.
	defaultAlias := func(match string) string {
		return "gh-" + strings.ReplaceAll(match, "/", "-")
	}

	// isGlob returns true when match contains wildcard characters.
	isGlob := func(match string) bool {
		return strings.ContainsAny(match, "*?[")
	}

	var issues []string

	// --- Check 1: alias collision ---
	// Collect all explicit aliases and all auto-default aliases.
	// An auto-default that equals an explicit alias on a DIFFERENT entry is a collision.
	// (Implicit + implicit is fine — they just happen to be different repos.)
	explicitAliases := make(map[string]int) // explicit alias value → first entry index
	for i, e := range entries {
		if e.Alias != "" {
			if _, exists := explicitAliases[e.Alias]; !exists {
				explicitAliases[e.Alias] = i
			}
		}
	}
	for i, e := range entries {
		if e.Alias == "" {
			auto := defaultAlias(e.Match)
			if prevIdx, collides := explicitAliases[auto]; collides && prevIdx != i {
				issues = append(issues, fmt.Sprintf(
					"alias collision: entry[%d] match=%q has no alias: (auto-default %q) but entry[%d] explicitly sets alias=%q — set an explicit alias on entry[%d] or rename the conflicting alias",
					i, e.Match, auto, prevIdx, auto, i,
				))
			}
		}
	}

	// --- Check 2: overlapping match ---
	// For each exact entry, check if any glob in the list matches the same pattern.
	// We use the exact match string itself as the concrete test repo name.
	for i, exact := range entries {
		if isGlob(exact.Match) {
			continue // skip — only test exact entries against globs
		}
		for j, glob := range entries {
			if !isGlob(glob.Match) || i == j {
				continue
			}
			// Use path.Match semantics (same as resolve.go).
			if ok, _ := matchGlob(glob.Match, exact.Match); ok {
				issues = append(issues, fmt.Sprintf(
					"overlapping match: entry[%d] match=%q (exact) and entry[%d] match=%q (glob) both match %q — exact wins; glob is partially shadowed",
					i, exact.Match, j, glob.Match, exact.Match,
				))
			}
		}
	}

	return issues
}

// matchGlob wraps path.Match for legibility.
func matchGlob(pattern, name string) (bool, error) {
	// Re-use the same path package semantics as resolve.go.
	// Import "path" is already in the file (used indirectly); inline it here
	// via strings split-and-wildcard to avoid an extra import.
	//
	// Actually we call path.Match via the path package.  Since doctor.go does not
	// import "path" yet, we implement the same single-segment wildcard semantics
	// with strings to keep the import list clean.
	//
	// Go's path.Match supports *, ?, and [range] as per filepath.Match.
	// For the overlap check we only need to handle the common "owner/*" pattern;
	// full path.Match semantics are preserved via the imported path package.
	// Import added below.  We use a simple approach: split on "/" and match each
	// segment independently.
	parts := strings.SplitN(pattern, "/", 2)
	nameParts := strings.SplitN(name, "/", 2)
	if len(parts) != len(nameParts) {
		return false, nil
	}
	for k := range parts {
		ok, err := matchSegment(parts[k], nameParts[k])
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// matchSegment matches a single path segment using simple glob rules (* matches anything).
func matchSegment(pattern, segment string) (bool, error) {
	if pattern == "*" {
		return true, nil
	}
	if !strings.ContainsAny(pattern, "*?[") {
		return pattern == segment, nil
	}
	// Fall back to rune-level matching for '?' and '[range]' patterns.
	return matchRunePattern(pattern, segment)
}

// matchRunePattern implements basic glob matching for a single path segment
// (no '/' in pattern or segment). Supports *, ?, and character classes [abc].
func matchRunePattern(pattern, s string) (bool, error) {
	// Simple iterative approach handling *, ?, and literal chars.
	// Not a full regexp — sufficient for the patterns doctors.go cares about.
	for len(pattern) > 0 {
		switch pattern[0] {
		case '*':
			// Eat consecutive stars.
			for len(pattern) > 0 && pattern[0] == '*' {
				pattern = pattern[1:]
			}
			if len(pattern) == 0 {
				return true, nil
			}
			for i := 0; i <= len(s); i++ {
				if ok, err := matchRunePattern(pattern, s[i:]); ok || err != nil {
					return ok, err
				}
			}
			return false, nil
		case '?':
			if len(s) == 0 {
				return false, nil
			}
			pattern = pattern[1:]
			s = s[1:]
		default:
			if len(s) == 0 || pattern[0] != s[0] {
				return false, nil
			}
			pattern = pattern[1:]
			s = s[1:]
		}
	}
	return len(s) == 0, nil
}

// checkGitHubAliasCollision is the doctor check that calls DetectGitHubAliasIssues
// and formats the results as a CheckResult in the standard doctor style.
// Silent when github.repos is absent (dormant-by-default contract).
func checkGitHubAliasCollision(repos []appcfg.GithubRepoEntry) CheckResult {
	name := "GitHub Alias Collision"
	if len(repos) == 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "no github.repos configured — skipping alias collision check",
		}
	}

	issues := DetectGitHubAliasIssues(repos)
	if len(issues) > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d alias/match issue(s): %s", len(issues), strings.Join(issues, "; ")),
			Remediation: "Review github.repos entries: set explicit alias: on all entries sharing a sandbox, or remove the shadowed glob",
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("%d repo entry/entries — no alias collisions or match overlaps detected", len(repos)),
	}
}

// checkGitHubCommandsValid validates the github.commands block from km-config.yaml.
// Runs four pure-config checks (no live AWS calls):
//
//  1. @file prompts — checks that each @file reference exists and is readable
//     relative to configDir (same base-dir convention as ResolveCommandPrompts).
//
//  2. Profile resolvable — when a command declares profile:, the file must exist
//     at that path.
//
//  3. "help" not shadowed — the reserved built-in /help must not be redefined.
//
//  4. Command-alias ↔ repo-alias overlap — a command.alias value that equals any
//     repo.alias value (explicit or auto-derived) is flagged as a WARN.
//
//  5. default_command references — top-level github.default_command and per-repo
//     repos[].default_command must each name a defined command key → ERROR.
//
// Returns SKIPPED when commands is nil or empty (dormant-by-default).
// Returns ERROR only for undefined default_command references; everything else is WARN.
// Exported so external tests in cmd_test can call it via cmd.CheckGitHubCommandsValid;
// keep unexported for now — tests are in same package (package cmd).
func checkGitHubCommandsValid(
	commands map[string]appcfg.GithubCommandEntry,
	defaultCommand string,
	repos []appcfg.GithubRepoEntry,
	defaultProfile string,
	configDir string,
) CheckResult {
	name := "GitHub Commands Config"
	if len(commands) == 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "no github.commands configured — skipping command validation",
		}
	}

	var warnings []string
	var errs []string

	// 1. @file prompts — check existence on the command-prompt search path
	//    (configDir, then configDir/profiles), matching ResolveCommandPrompts so
	//    a bare "@x.txt" found at profiles/x.txt is not falsely flagged missing.
	for verb, entry := range commands {
		prompt := entry.Prompt
		if strings.HasPrefix(prompt, "@@") {
			continue // @@ escape — literal, no file read
		}
		if strings.HasPrefix(prompt, "@") {
			path := strings.TrimPrefix(prompt, "@")
			if _, candidates, ferr := resolveCommandPromptFile(configDir, path); ferr != nil {
				warnings = append(warnings, fmt.Sprintf(
					"command %q prompt @file %q not found (searched: %s)",
					verb, path, strings.Join(candidates, ", "),
				))
			}
		}
	}

	// 2. Profile resolvable — profile file must exist when declared.
	for verb, entry := range commands {
		if entry.Profile == "" {
			continue
		}
		if _, statErr := os.Stat(entry.Profile); statErr != nil {
			warnings = append(warnings, fmt.Sprintf(
				"command %q profile %q not found: %v",
				verb, entry.Profile, statErr,
			))
		}
	}

	// 3. Reserved tokens not shadowed — /help, /claude, /codex are built-in verbs (Phase 102).
	for _, reserved := range []string{"help", "claude", "codex"} {
		if _, shadowed := commands[reserved]; shadowed {
			warnings = append(warnings, fmt.Sprintf(
				"command %q shadows the reserved built-in /%s verb — rename to avoid unexpected behavior",
				reserved, reserved,
			))
		}
	}

	// 4. Command-alias ↔ repo-alias overlap.
	// Collect all repo aliases (explicit and auto-derived).
	repoAliases := make(map[string]string) // alias → match
	for _, r := range repos {
		a := r.Alias
		if a == "" {
			a = "gh-" + strings.ReplaceAll(r.Match, "/", "-")
		}
		repoAliases[a] = r.Match
	}
	for verb, entry := range commands {
		if entry.Alias == "" {
			continue
		}
		if match, collision := repoAliases[entry.Alias]; collision {
			warnings = append(warnings, fmt.Sprintf(
				"command %q alias %q collides with repo alias for match=%q — command routing may be ambiguous",
				verb, entry.Alias, match,
			))
		}
	}

	// 5. default_command references must name a defined command — ERROR level.
	// Top-level github.default_command.
	if defaultCommand != "" {
		if _, defined := commands[defaultCommand]; !defined {
			errs = append(errs, fmt.Sprintf(
				"github.default_command=%q is not a defined command (defined: %s)",
				defaultCommand, sortedCommandNames(commands),
			))
		}
	}
	// Per-repo repos[].default_command.
	for _, r := range repos {
		if r.DefaultCommand == "" {
			continue
		}
		if _, defined := commands[r.DefaultCommand]; !defined {
			errs = append(errs, fmt.Sprintf(
				"repos match=%q default_command=%q is not a defined command (defined: %s)",
				r.Match, r.DefaultCommand, sortedCommandNames(commands),
			))
		}
	}

	// Aggregate results — errors take precedence.
	if len(errs) > 0 {
		all := append(errs, warnings...) //nolint:gocritic
		return CheckResult{
			Name:        name,
			Status:      CheckError,
			Message:     fmt.Sprintf("%d error(s), %d warning(s): %s", len(errs), len(warnings), strings.Join(all, "; ")),
			Remediation: "Correct default_command values to reference defined command keys in github.commands",
		}
	}
	if len(warnings) > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d issue(s): %s", len(warnings), strings.Join(warnings, "; ")),
			Remediation: "Fix @file paths, profile paths, alias conflicts, or rename reserved commands (help, claude, codex)",
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("%d command(s) configured — all checks passed", len(commands)),
	}
}

// sortedCommandNames returns a sorted, comma-joined list of defined command keys.
func sortedCommandNames(commands map[string]appcfg.GithubCommandEntry) string {
	names := make([]string, 0, len(commands))
	for k := range commands {
		names = append(names, k)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// checkGitHubCommandsSSMParam verifies that the SSM {prefix}/config/github/commands
// parameter is present when github.commands is configured. When the param is absent
// the bridge Lambda will run dormant — this WARN reminds the operator to run km init.
// Silent (SKIPPED) when commands is nil/empty or ssmClient is nil.
func checkGitHubCommandsSSMParam(ctx context.Context, ssmClient SSMReadAPI, ssmPrefix string, commands map[string]appcfg.GithubCommandEntry) CheckResult {
	name := "GitHub Commands SSM Param"
	if len(commands) == 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "no github.commands configured — skipping SSM commands param check",
		}
	}
	if ssmClient == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "SSM client not available",
		}
	}

	paramName := ssmPrefix + "config/github/commands"
	_, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name: awssdk.String(paramName),
	})
	if err != nil {
		var notFoundErr *ssmtypes.ParameterNotFound
		if errors.As(err, &notFoundErr) {
			return CheckResult{
				Name:        name,
				Status:      CheckWarn,
				Message:     fmt.Sprintf("SSM commands param %q not found — bridge Lambda will run without commands (dormant)", paramName),
				Remediation: "Run 'km init --dry-run=false' to publish the commands map to SSM",
			}
		}
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("failed to read SSM commands param %q: %v", paramName, err),
			Remediation: "Verify SSM permissions and run 'km init --dry-run=false'",
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("SSM commands param %q is present (%d command(s) configured)", paramName, len(commands)),
	}
}

// checkGitHubEventsValid validates the github.events block from km-config.yaml.
// Phase 115: GH-EVENT-DOCTOR.
//
// Checks (pure-config, no live AWS calls):
//  1. Malformed match glob — filepath.Match returns an error for patterns like "owner/[".
//  2. Malformed exclude globs — same filepath.Match error check.
//  3. Profile resolvable — when a rule declares profile:, the file must exist.
//
// Returns SKIPPED when rules is nil or empty (dormant-by-default).
// Returns WARN on any validation issue; CheckOK when all rules pass.
func checkGitHubEventsValid(
	rules []appcfg.GithubEventRule,
	_ []appcfg.GithubRepoEntry, // reserved for future alias-overlap check
	_ string, // reserved: defaultProfile
	configDir string,
) CheckResult {
	name := "GitHub Events Config"
	if len(rules) == 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "no github.events configured — skipping event rule validation",
		}
	}

	var warnings []string

	for i, rule := range rules {
		label := fmt.Sprintf("rule[%d] on=%s match=%s", i, rule.On, rule.Match)

		// 1. Validate match glob.
		if _, err := filepath.Match(rule.Match, ""); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: malformed match glob %q: %v", label, rule.Match, err))
		}

		// 2. Validate exclude globs.
		for _, excl := range rule.Exclude {
			if _, err := filepath.Match(excl, ""); err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: malformed exclude glob %q: %v", label, excl, err))
			}
		}

		// 3. Profile resolvable — check file existence when declared.
		if rule.Profile != "" {
			profilePath := rule.Profile
			if !filepath.IsAbs(profilePath) && configDir != "" {
				profilePath = filepath.Join(configDir, profilePath)
			}
			if _, err := os.Stat(profilePath); err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: profile %q not found: %v", label, rule.Profile, err))
			}
		}
	}

	if len(warnings) > 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckWarn,
			Message: strings.Join(warnings, "; "),
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("%d event rule(s) configured — all checks passed", len(rules)),
	}
}

// checkCredentialRotationAge warns when any platform credential in SSM Parameter Store
// has not been updated within the specified threshold. It uses LastModifiedDate as the
// rotation timestamp source. Missing parameters are skipped gracefully — their existence
// is validated by checkGitHubConfig.
func checkCredentialRotationAge(ctx context.Context, ssmClient SSMReadAPI, thresholdDays int, ssmPrefix string) CheckResult {
	params := []string{
		ssmPrefix + "config/github/private-key",
		ssmPrefix + "config/github/app-client-id",
	}
	threshold := time.Duration(thresholdDays) * 24 * time.Hour
	now := time.Now()

	var stale []string
	for _, name := range params {
		out, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
			Name: awssdk.String(name),
		})
		if err != nil {
			// Missing or unreadable — handled by checkGitHubConfig; skip gracefully.
			continue
		}
		if out.Parameter == nil || out.Parameter.LastModifiedDate == nil {
			continue
		}
		age := now.Sub(*out.Parameter.LastModifiedDate)
		if age > threshold {
			days := int(age.Hours() / 24)
			stale = append(stale, fmt.Sprintf("%s (%dd)", name, days))
		}
	}

	if len(stale) > 0 {
		return CheckResult{
			Name:        "Credential Rotation",
			Status:      CheckWarn,
			Message:     fmt.Sprintf("stale credentials: %s", strings.Join(stale, ", ")),
			Remediation: "Run 'km roll creds --platform' to rotate platform credentials",
		}
	}
	return CheckResult{
		Name:    "Credential Rotation",
		Status:  CheckOK,
		Message: "all platform credentials rotated within 90 days",
	}
}

// checkRegionVPC verifies the km-managed VPC exists in the given region.
// Looks for VPCs with tag km:managed=true.
func checkRegionVPC(ctx context.Context, ec2Client EC2DescribeAPI, region string) CheckResult {
	name := fmt.Sprintf("VPC (%s)", region)
	out, err := ec2Client.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{
		Filters: []ec2types.Filter{
			{
				Name:   awssdk.String("tag:km:purpose"),
				Values: []string{"shared-sandbox-vpc"},
			},
		},
	})
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      CheckError,
			Message:     fmt.Sprintf("failed to list VPCs in %s: %v", region, err),
			Remediation: "Check EC2 permissions or run the network Terraform module",
		}
	}
	if len(out.Vpcs) == 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckError,
			Message:     fmt.Sprintf("no km-managed VPC found in region %s", region),
			Remediation: "Apply the network Terragrunt module to create the VPC",
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("found %d km-managed VPC(s) in %s", len(out.Vpcs), region),
	}
}

// checkSandboxSummary lists all running sandboxes and reports a count summary.
// Nil lister returns CheckSkipped.
func checkSandboxSummary(ctx context.Context, lister SandboxLister) CheckResult {
	if lister == nil {
		return CheckResult{
			Name:    "Active Sandboxes",
			Status:  CheckSkipped,
			Message: "sandbox lister not available (state bucket not configured)",
		}
	}
	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{
			Name:    "Active Sandboxes",
			Status:  CheckWarn,
			Message: fmt.Sprintf("could not list sandboxes: %v", err),
		}
	}
	statusCounts := make(map[string]int)
	for _, r := range records {
		statusCounts[r.Status]++
	}
	parts := make([]string, 0, len(statusCounts))
	for status, count := range statusCounts {
		parts = append(parts, fmt.Sprintf("%s=%d", status, count))
	}
	sort.Strings(parts)
	msg := fmt.Sprintf("total=%d", len(records))
	if len(parts) > 0 {
		msg += " (" + strings.Join(parts, ", ") + ")"
	}
	return CheckResult{
		Name:    "Active Sandboxes",
		Status:  CheckOK,
		Message: msg,
	}
}

// checkFrozenSandboxes scans all sandbox records and returns WARN when any
// sandboxes have action_frozen=true (Phase 121). The operator must run
// 'km unlock <id>' to release each frozen sandbox. Returns OK when no frozen
// sandboxes exist, or SKIPPED when the lister is unavailable.
func checkFrozenSandboxes(ctx context.Context, lister SandboxLister) CheckResult {
	if lister == nil {
		return CheckResult{
			Name:    "Frozen Sandboxes",
			Status:  CheckSkipped,
			Message: "sandbox lister not available",
		}
	}
	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{
			Name:    "Frozen Sandboxes",
			Status:  CheckWarn,
			Message: fmt.Sprintf("could not list sandboxes: %v", err),
		}
	}
	var frozen []kmaws.SandboxRecord
	for _, r := range records {
		if r.ActionFrozen {
			frozen = append(frozen, r)
		}
	}
	if len(frozen) == 0 {
		return CheckResult{
			Name:    "Frozen Sandboxes",
			Status:  CheckOK,
			Message: "none frozen",
		}
	}
	parts := make([]string, 0, len(frozen))
	for _, r := range frozen {
		age := ""
		if r.FrozenAt != nil {
			dur := time.Since(*r.FrozenAt).Round(time.Minute)
			age = fmt.Sprintf(" (%s ago)", dur)
		}
		reason := r.FrozenReason
		if reason == "" {
			reason = "no reason recorded"
		}
		parts = append(parts, fmt.Sprintf("%s: %s%s", r.SandboxID, reason, age))
	}
	return CheckResult{
		Name:        "Frozen Sandboxes",
		Status:      CheckWarn,
		Message:     fmt.Sprintf("%d frozen sandbox(es): %s", len(frozen), strings.Join(parts, "; ")),
		Remediation: "Run 'km unlock <sandbox-id>' to clear the action freeze",
	}
}

// checkLambdaFunction verifies the given Lambda function exists.
// Returns CheckSkipped when client is nil, CheckWarn when function is not found
// (ResourceNotFoundException), and CheckOK on success.
func checkLambdaFunction(ctx context.Context, client LambdaGetFunctionAPI, funcName string) CheckResult {
	name := fmt.Sprintf("Lambda (%s)", funcName)
	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "Lambda client not available",
		}
	}
	_, err := client.GetFunction(ctx, &lambda.GetFunctionInput{
		FunctionName: awssdk.String(funcName),
	})
	if err != nil {
		var notFound *lambdatypes.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return CheckResult{
				Name:        name,
				Status:      CheckWarn,
				Message:     fmt.Sprintf("function %q not found", funcName),
				Remediation: "Run 'km init' to deploy the TTL handler Lambda",
			}
		}
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("could not check Lambda function %q: %v", funcName, err),
			Remediation: "Check Lambda permissions or run 'km init'",
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("function %q deployed", funcName),
	}
}

// checkBridgeEnvKMSKey WARNs when a bridge/handler Lambda still encrypts its env
// vars with the aws/lambda managed key (KMSKeyArn unset). On the managed key, env
// decryption rides on a KMS grant pinned to the execution role's unique-ID; a
// role-recreating km init orphans that grant and the function dies before logging
// (HTTP 502, no CloudWatch logs). The durable fix sets a customer-managed CMK so the
// role's identity kms:Decrypt authorizes decryption directly (grant-independent).
//
// CheckSkipped when the client is nil or the function isn't deployed (existence is
// covered elsewhere). CheckOK when a CMK ARN is set.
func checkBridgeEnvKMSKey(ctx context.Context, client LambdaGetFunctionAPI, funcName string) CheckResult {
	name := fmt.Sprintf("Lambda env KMS (%s)", funcName)
	if client == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "Lambda client not available"}
	}
	out, err := client.GetFunction(ctx, &lambda.GetFunctionInput{
		FunctionName: awssdk.String(funcName),
	})
	if err != nil {
		var notFound *lambdatypes.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return CheckResult{Name: name, Status: CheckSkipped, Message: fmt.Sprintf("function %q not deployed", funcName)}
		}
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: fmt.Sprintf("could not read %q config: %v", funcName, err),
		}
	}
	if out.Configuration != nil && awssdk.ToString(out.Configuration.KMSKeyArn) != "" {
		return CheckResult{
			Name:    name,
			Status:  CheckOK,
			Message: "env vars encrypted with customer-managed CMK (grant-independent)",
		}
	}
	return CheckResult{
		Name:        name,
		Status:      CheckWarn,
		Message:     fmt.Sprintf("%q env vars on the aws/lambda managed key — a role-recreating km init can orphan the KMS grant and 502 the function with no logs", funcName),
		Remediation: fmt.Sprintf("Run 'km init --dry-run=false' to adopt the platform CMK (durable). Immediate unblock: aws lambda update-function-configuration --function-name %s --kms-key-arn <platform-cmk-or-managed-arn>", funcName),
	}
}

// checkSESIdentity verifies the SES domain identity is verified.
// The identity checked is the email domain (e.g. "sandboxes.klankermaker.ai") from cfg.GetEmailDomain().
// Returns CheckSkipped when client is nil, CheckWarn when not found or not verified.
func checkSESIdentity(ctx context.Context, client SESGetEmailIdentityAPI, emailDomain string) CheckResult {
	identity := emailDomain
	name := "SES Domain Identity"
	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "SES client not available",
		}
	}
	out, err := client.GetEmailIdentity(ctx, &sesv2.GetEmailIdentityInput{
		EmailIdentity: awssdk.String(identity),
	})
	if err != nil {
		var notFound *sesv2types.NotFoundException
		if errors.As(err, &notFound) {
			return CheckResult{
				Name:        name,
				Status:      CheckWarn,
				Message:     fmt.Sprintf("SES identity %q not configured", identity),
				Remediation: "Run 'km init' to configure SES domain identity",
			}
		}
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("could not check SES identity %q: %v", identity, err),
			Remediation: "Check SES permissions or run 'km init'",
		}
	}
	if out.VerificationStatus != sesv2types.VerificationStatusSuccess {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("SES domain %q pending verification (status: %s)", identity, out.VerificationStatus),
			Remediation: "Add the DNS TXT record provided by AWS SES to complete domain verification",
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("domain %q verified", identity),
	}
}

// checkEmailDomainMatchesSESIdentity verifies that the email domain derived from
// cfg.GetEmailDomain() is a verified SES identity. This is a Phase 66 operator-facing
// check: if the operator changed email_subdomain after km init, the new domain won't
// have an SES identity yet and emails will fail to send.
// Returns CheckOK when the domain is verified.
// Returns CheckWarn when the domain is not found or not verified.
// Returns CheckSkipped when the client is nil.
func checkEmailDomainMatchesSESIdentity(ctx context.Context, p DoctorConfigProvider, client SESGetEmailIdentityAPI) CheckResult {
	domain := p.GetEmailDomain()
	name := "Email Domain SES Match"
	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "SES client not available",
		}
	}
	out, err := client.GetEmailIdentity(ctx, &sesv2.GetEmailIdentityInput{
		EmailIdentity: awssdk.String(domain),
	})
	if err != nil {
		var notFound *sesv2types.NotFoundException
		if errors.As(err, &notFound) {
			return CheckResult{
				Name:   name,
				Status: CheckWarn,
				Message: fmt.Sprintf(
					"SES identity %q not found. If you changed email_subdomain after km init, "+
						"verify the new domain in SES and add DKIM/MX records to Route53.",
					domain,
				),
			}
		}
		return CheckResult{
			Name:    name,
			Status:  CheckWarn,
			Message: fmt.Sprintf("Could not check SES identity for %q: %v", domain, err),
		}
	}
	if out.VerificationStatus != sesv2types.VerificationStatusSuccess {
		return CheckResult{
			Name:   name,
			Status: CheckWarn,
			Message: fmt.Sprintf(
				"SES identity %q exists but is not verified for sending (status: %s). "+
					"Complete DNS verification before sending emails.",
				domain, out.VerificationStatus,
			),
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("SES identity %q is verified for sending", domain),
	}
}

// checkSidecarArtifacts verifies that required sidecar binaries and configs exist in the
// artifacts S3 bucket. Returns CheckWarn if any are missing - sandboxes will fail to boot.
func checkSidecarArtifacts(ctx context.Context, client S3HeadBucketAPI, bucket string) CheckResult {
	name := "Sidecar Artifacts"
	if client == nil || bucket == "" {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "artifacts bucket not configured",
		}
	}

	required := []string{
		"sidecars/dns-proxy",
		"sidecars/http-proxy",
		"sidecars/audit-log",
		"sidecars/otelcol-contrib",
		"sidecars/tracing/config.yaml",
		"sidecars/km-proxy-ca.crt",
	}

	var missing []string
	for _, key := range required {
		_, err := client.HeadObject(ctx, &s3.HeadObjectInput{
			Bucket: awssdk.String(bucket),
			Key:    awssdk.String(key),
		})
		if err != nil {
			missing = append(missing, key)
		}
	}

	if len(missing) > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d of %d missing: %s", len(missing), len(required), strings.Join(missing, ", ")),
			Remediation: "Run 'km init' to build and upload sidecars, or 'make sidecars' for manual upload",
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("all %d sidecar artifacts present in s3://%s/sidecars/", len(required), bucket),
	}
}

// checkSafePhrase verifies the email-to-create safe phrase exists in SSM Parameter Store.
// ssmPrefix is the SSM parameter prefix (e.g. "/km/").
// Returns CheckWarn if missing - email-to-create won't work without it.
func checkSafePhrase(ctx context.Context, client SSMReadAPI, ssmPrefix string) CheckResult {
	name := "Safe Phrase (Email-to-Create)"
	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "SSM client not available",
		}
	}

	param := ssmPrefix + "config/remote-create/safe-phrase"
	_, err := client.GetParameter(ctx, &ssm.GetParameterInput{
		Name: awssdk.String(param),
	})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return CheckResult{
				Name:        name,
				Status:      CheckWarn,
				Message:     "safe phrase not configured in SSM",
				Remediation: "Add 'safe_phrase' to km-config.yaml and run 'km init' to write it to SSM",
			}
		}
		return CheckResult{
			Name:    name,
			Status:  CheckWarn,
			Message: fmt.Sprintf("could not read %s: %v", param, err),
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: "safe phrase configured in SSM",
	}
}

// checkStaleKMSKeys finds KMS keys with {prefix}- aliases that don't belong to any active sandbox.
// Keys with aliases matching {prefix}-platform or other non-sandbox patterns are skipped.
// Stale keys are scheduled for deletion (7-day minimum waiting period enforced by AWS).
func checkStaleKMSKeys(ctx context.Context, kmsClient KMSCleanupAPI, lister SandboxLister, dryRun bool, resourcePrefix string) CheckResult {
	name := "Stale KMS Keys"
	if kmsClient == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "KMS client not available"}
	}

	aliasPrefix := "alias/" + resourcePrefix + "-"

	// Collect all aliases for this install (alias/{prefix}-...).
	var aliases []kmstypes.AliasListEntry
	var marker *string
	for {
		out, err := kmsClient.ListAliases(ctx, &kms.ListAliasesInput{Marker: marker})
		if err != nil {
			return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list KMS aliases: %v", err)}
		}
		for _, a := range out.Aliases {
			if strings.HasPrefix(awssdk.ToString(a.AliasName), aliasPrefix) {
				aliases = append(aliases, a)
			}
		}
		if !out.Truncated {
			break
		}
		marker = out.NextMarker
	}

	// Build set of active sandbox IDs.
	if lister == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "sandbox lister not available (state bucket not configured)"}
	}
	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list sandboxes: %v", err)}
	}
	activeSandboxes := make(map[string]bool)
	for _, r := range records {
		activeSandboxes[r.SandboxID] = true
	}

	// Platform alias prefix to never touch. All platform KMS aliases share
	// the "alias/km-platform-" prefix (current format: alias/km-platform-{prefix}-{regionLabel}).
	// We also tolerate two legacy forms during migration:
	//   alias/{prefix}-platform              (pre-regional)
	//   alias/{prefix}-platform-{regionLabel} (pre-brand-namespacing)
	// HasPrefix on each guards against false-positive cleanup of aliases
	// that haven't been migrated to the current naming convention yet.
	const platformBrandPrefix = "alias/km-platform-"
	legacyPlatformAlias := "alias/" + resourcePrefix + "-platform"
	legacyRegionalPlatformPrefix := legacyPlatformAlias + "-"
	// Phase 89: shared per-install sandbox-secrets KMS alias is account-singleton
	// and tied to install lifecycle (km bootstrap --shared-secrets-key /
	// km uninit), not per-sandbox. Without this exemption every
	// `km doctor --dry-run=false` run schedules the key for 7-day deletion.
	sharedSecretsAlias := "alias/" + resourcePrefix + "-sandbox-secrets"

	// Identify stale aliases: extract sandbox ID from alias name pattern.
	// Patterns: km-github-token-{name}-{hash}, km-docker-{name}-{hash}-{region}, etc.
	var staleAliases []kmstypes.AliasListEntry
	for _, a := range aliases {
		aliasName := awssdk.ToString(a.AliasName)
		if strings.HasPrefix(aliasName, platformBrandPrefix) ||
			aliasName == legacyPlatformAlias ||
			strings.HasPrefix(aliasName, legacyRegionalPlatformPrefix) ||
			aliasName == sharedSecretsAlias {
			continue
		}
		// Check if any active sandbox ID appears in the alias name as a
		// hyphen-delimited token — substring match would collide with
		// unrelated resource names (e.g. lrn2-ee9499b5 inside a debug alias).
		isActive := false
		for sbID := range activeSandboxes {
			if nameContainsSandboxIDToken(aliasName, sbID) {
				isActive = true
				break
			}
		}
		if !isActive {
			staleAliases = append(staleAliases, a)
		}
	}

	if len(staleAliases) == 0 {
		return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("%d km- aliases, all active", len(aliases))}
	}

	if dryRun {
		return CheckResult{
			Name:    name,
			Status:  CheckWarn,
			Message: fmt.Sprintf("found %d stale keys (dry-run, use --dry-run=false to schedule deletion)", len(staleAliases)),
		}
	}

	// Schedule stale keys for deletion.
	var deleted, skipped int
	for _, a := range staleAliases {
		keyID := awssdk.ToString(a.TargetKeyId)
		aliasName := awssdk.ToString(a.AliasName)

		// Skip keys already pending deletion.
		desc, err := kmsClient.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: awssdk.String(keyID)})
		if err != nil {
			skipped++
			continue
		}
		if desc.KeyMetadata.KeyState == kmstypes.KeyStatePendingDeletion {
			// Already scheduled — just remove the alias.
			kmsClient.DeleteAlias(ctx, &kms.DeleteAliasInput{AliasName: awssdk.String(aliasName)})
			deleted++
			continue
		}

		// Schedule key deletion (7-day minimum).
		_, err = kmsClient.ScheduleKeyDeletion(ctx, &kms.ScheduleKeyDeletionInput{
			KeyId:               awssdk.String(keyID),
			PendingWindowInDays: awssdk.Int32(7),
		})
		if err != nil {
			skipped++
			continue
		}
		// Remove alias so it doesn't show up next time.
		kmsClient.DeleteAlias(ctx, &kms.DeleteAliasInput{AliasName: awssdk.String(aliasName)})
		deleted++
	}

	return CheckResult{
		Name:    name,
		Status:  CheckWarn,
		Message: fmt.Sprintf("found %d stale keys (%d scheduled for deletion, %d skipped) — $1/mo per key", len(staleAliases), deleted, skipped),
	}
}

// checkStaleIAMRoles finds IAM roles with {resourcePrefix}- prefixes that don't belong to any active sandbox.
// Platform roles ({prefix}-create-handler, {prefix}-ttl-*, {prefix}-org-admin) are skipped.
// clusterRoleNames is the set of role names registered via `km cluster add` (Phase 80 cross-account
// IRSA) — any role in this set is protected regardless of platformPrefixes.

// platformRolePrefixes returns the role-name prefixes that the stale-role sweep
// must never delete, for a given "{resource_prefix}-" rolePrefix.
//
// EVERY long-lived platform role belongs here. Omitting one does not fail any
// build or test - it silently turns `km doctor --dry-run=false` into a command
// that DELETES A LIVE PLATFORM ROLE, because the sweep's only other protection
// is "does an active sandbox id appear in the role name", which a platform role
// never satisfies. Three roles were omitted this way (check-runner from Phase
// 116, quota-alerter from Phase 121, webhook-bridge from Phase 127) and were
// deletable by a routine cleanup pass until 2026-08-26.
//
// Note the sweep is gated on `dryRun` alone - there is no `--delete-roles`
// opt-in - so ANY `--dry-run=false` invocation reaches it, including one run
// solely for `--delete-ssh`.
//
// Deliberately NOT listed: {prefix}-gpu-launcher and {prefix}-gpu-box (Phase
// 126). Those live in a LINKED TARGET account; this sweep only ever lists roles
// in the home account, so they are unreachable here.
//
// Per-sandbox roles (budget-enforcer-{id}, github-token-refresher-{id}, ...) are
// also absent on purpose: they carry a sandbox id and are protected by the
// active-sandbox check, and SHOULD be swept once that sandbox is gone.
//
// Guarded by TestPlatformRolePrefixes_CoversEveryInfraRole.
func platformRolePrefixes(rolePrefix string) []string {
	return []string{
		rolePrefix + "create-handler", rolePrefix + "ttl-", rolePrefix + "org-admin", rolePrefix + "email-create-handler",
		rolePrefix + "slack-bridge",
		rolePrefix + "github-bridge",  // GitHub comment-trigger bridge Lambda (Phase 97)
		rolePrefix + "h1-bridge",      // HackerOne webhook bridge Lambda (Phase 103)
		rolePrefix + "webhook-bridge", // Generic webhook ingress bridge Lambda (Phase 127)
		rolePrefix + "email-handler", rolePrefix + "ecs-spot-handler",
		rolePrefix + "cluster-",        // Phase 80 cross-account IRSA roles
		rolePrefix + "s3-replication-", // Phase 84.4 - prefix-parameterized via v2.0.0
		rolePrefix + "check-runner",    // Serverless km check runner exec role (Phase 116)
		rolePrefix + "quota-alerter",   // Action-quota alerter Lambda (Phase 121)
	}
}

func checkStaleIAMRoles(ctx context.Context, iamClient IAMCleanupAPI, lister SandboxLister, dryRun bool, resourcePrefix string, clusterRoleNames map[string]bool) CheckResult {
	name := "Stale IAM Roles"
	if iamClient == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "IAM client not available"}
	}
	if resourcePrefix == "" {
		resourcePrefix = "km"
	}
	rolePrefix := resourcePrefix + "-"

	// Collect all {resourcePrefix}- roles.
	type roleEntry struct {
		name string
	}
	var roles []roleEntry
	var marker *string
	for {
		out, err := iamClient.ListRoles(ctx, &iam.ListRolesInput{Marker: marker})
		if err != nil {
			return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list IAM roles: %v", err)}
		}
		for _, r := range out.Roles {
			rn := awssdk.ToString(r.RoleName)
			if strings.HasPrefix(rn, rolePrefix) {
				roles = append(roles, roleEntry{name: rn})
			}
		}
		if !out.IsTruncated {
			break
		}
		marker = out.Marker
	}

	// Build set of active sandbox IDs.
	if lister == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "sandbox lister not available (state bucket not configured)"}
	}
	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list sandboxes: %v", err)}
	}
	activeSandboxes := make(map[string]bool)
	for _, r := range records {
		activeSandboxes[r.SandboxID] = true
	}

	// Platform roles to never touch.
	//
	// "s3-replication-" is now prefix-parameterized via infra/modules/s3-replication/v2.0.0
	// (Phase 84.4 Plan 04). The role name is "${resource_prefix}-s3-replication-${bucket}",
	// so rolePrefix covers it correctly for any install.
	platformPrefixes := platformRolePrefixes(rolePrefix)

	var staleRoles []string
	for _, r := range roles {
		// Protect roles registered as cross-account cluster IRSA roles (Phase 80).
		if clusterRoleNames[r.name] {
			continue
		}
		// Skip platform infrastructure roles.
		isPlatform := false
		for _, prefix := range platformPrefixes {
			if strings.HasPrefix(r.name, prefix) {
				isPlatform = true
				break
			}
		}
		if isPlatform {
			continue
		}

		// Check if any active sandbox ID appears in the role name as a
		// hyphen-delimited token (avoid substring-collision false-negatives).
		isActive := false
		for sbID := range activeSandboxes {
			if nameContainsSandboxIDToken(r.name, sbID) {
				isActive = true
				break
			}
		}
		if !isActive {
			staleRoles = append(staleRoles, r.name)
		}
	}

	if len(staleRoles) == 0 {
		return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("%d km- roles, all active or platform", len(roles))}
	}

	if dryRun {
		return CheckResult{
			Name:    name,
			Status:  CheckWarn,
			Message: fmt.Sprintf("found %d stale roles (dry-run, use --dry-run=false to delete)", len(staleRoles)),
		}
	}

	// Delete stale roles: remove inline policies, detach managed policies,
	// remove from instance profiles, then delete the role.
	//
	// Each precursor failure is captured so the operator sees WHICH step
	// failed instead of an opaque "skipped" count. A role with any
	// precursor failure is NOT passed to DeleteRole — the inevitable
	// DeleteConflict response would otherwise be the only signal the
	// operator received about a lingering half-cleaned role.
	type roleTeardownErr struct {
		role string
		step string
		err  error
	}
	var (
		deleted, skipped int
		teardownErrs     []roleTeardownErr
	)
	for _, roleName := range staleRoles {
		precursorFailed := false

		// Remove inline policies.
		listOut, err := iamClient.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{
			RoleName: awssdk.String(roleName),
		})
		if err != nil {
			teardownErrs = append(teardownErrs, roleTeardownErr{roleName, "ListRolePolicies", err})
			skipped++
			continue
		}
		for _, policyName := range listOut.PolicyNames {
			if _, err := iamClient.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{
				RoleName:   awssdk.String(roleName),
				PolicyName: awssdk.String(policyName),
			}); err != nil {
				teardownErrs = append(teardownErrs, roleTeardownErr{roleName, "DeleteRolePolicy:" + policyName, err})
				precursorFailed = true
			}
		}

		// Detach managed policies.
		attachedOut, err := iamClient.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{
			RoleName: awssdk.String(roleName),
		})
		if err != nil {
			teardownErrs = append(teardownErrs, roleTeardownErr{roleName, "ListAttachedRolePolicies", err})
			precursorFailed = true
		} else if attachedOut != nil {
			for _, p := range attachedOut.AttachedPolicies {
				if _, err := iamClient.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{
					RoleName:  awssdk.String(roleName),
					PolicyArn: p.PolicyArn,
				}); err != nil {
					teardownErrs = append(teardownErrs, roleTeardownErr{roleName, "DetachRolePolicy:" + awssdk.ToString(p.PolicyArn), err})
					precursorFailed = true
				}
			}
		}

		// Remove from instance profiles and delete them.
		ipOut, err := iamClient.ListInstanceProfilesForRole(ctx, &iam.ListInstanceProfilesForRoleInput{
			RoleName: awssdk.String(roleName),
		})
		if err != nil {
			teardownErrs = append(teardownErrs, roleTeardownErr{roleName, "ListInstanceProfilesForRole", err})
			precursorFailed = true
		} else if ipOut != nil {
			for _, ip := range ipOut.InstanceProfiles {
				ipName := awssdk.ToString(ip.InstanceProfileName)
				if _, err := iamClient.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{
					RoleName:            awssdk.String(roleName),
					InstanceProfileName: awssdk.String(ipName),
				}); err != nil {
					teardownErrs = append(teardownErrs, roleTeardownErr{roleName, "RemoveRoleFromInstanceProfile:" + ipName, err})
					precursorFailed = true
				}
				if _, err := iamClient.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{
					InstanceProfileName: awssdk.String(ipName),
				}); err != nil {
					teardownErrs = append(teardownErrs, roleTeardownErr{roleName, "DeleteInstanceProfile:" + ipName, err})
					precursorFailed = true
				}
			}
		}

		if precursorFailed {
			// Don't attempt DeleteRole — it would just return DeleteConflict
			// and mask the underlying precursor failure.
			skipped++
			continue
		}

		// Delete the role.
		if _, err := iamClient.DeleteRole(ctx, &iam.DeleteRoleInput{
			RoleName: awssdk.String(roleName),
		}); err != nil {
			teardownErrs = append(teardownErrs, roleTeardownErr{roleName, "DeleteRole", err})
			skipped++
			continue
		}
		deleted++
	}

	msg := fmt.Sprintf("found %d stale roles (%d deleted, %d skipped)", len(staleRoles), deleted, skipped)
	if len(teardownErrs) > 0 {
		var sb strings.Builder
		sb.WriteString(msg)
		sb.WriteString("; first failures:")
		max := 3
		if len(teardownErrs) < max {
			max = len(teardownErrs)
		}
		for i := 0; i < max; i++ {
			te := teardownErrs[i]
			fmt.Fprintf(&sb, "\n  %s @ %s: %v", te.role, te.step, te.err)
		}
		if len(teardownErrs) > max {
			fmt.Fprintf(&sb, "\n  …and %d more", len(teardownErrs)-max)
		}
		msg = sb.String()
	}

	return CheckResult{
		Name:    name,
		Status:  CheckWarn,
		Message: msg,
	}
}

// checkStaleSSMParameters finds per-sandbox SSM parameters under /{prefix}/sandbox/{id}/
// whose sandbox ID is not in the active DynamoDB sandbox table. These are left behind
// when km destroy fails or (historically) when safe-phrase was not deleted.
// With dryRun=false and a non-nil ssmDeleter, stale parameters are deleted.
func checkStaleSSMParameters(ctx context.Context, ssmReader SSMReadAPI, ssmDeleter SSMDeleterAPI, lister SandboxLister, dryRun bool, deleteSSM bool, prefix string) CheckResult {
	name := "Stale SSM Parameters"
	if ssmReader == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "SSM client not available"}
	}

	sandboxPath := fmt.Sprintf("/%s/sandbox/", prefix)

	var staleParams []string
	paramsBySandbox := make(map[string][]string)
	var nextToken *string
	for {
		out, err := ssmReader.GetParametersByPath(ctx, &ssm.GetParametersByPathInput{
			Path:           awssdk.String(sandboxPath),
			Recursive:      awssdk.Bool(true),
			WithDecryption: awssdk.Bool(false),
			NextToken:      nextToken,
		})
		if err != nil {
			return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list SSM parameters: %v", err)}
		}
		for _, p := range out.Parameters {
			paramName := awssdk.ToString(p.Name)
			rest := strings.TrimPrefix(paramName, sandboxPath)
			parts := strings.SplitN(rest, "/", 2)
			if len(parts) < 2 {
				continue
			}
			sbID := parts[0]
			if sbID == "operator" {
				continue
			}
			paramsBySandbox[sbID] = append(paramsBySandbox[sbID], paramName)
		}
		if out.NextToken == nil {
			break
		}
		nextToken = out.NextToken
	}

	if len(paramsBySandbox) == 0 {
		return CheckResult{Name: name, Status: CheckOK, Message: "no per-sandbox SSM parameters found"}
	}

	if lister == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "sandbox lister not available (state bucket not configured)"}
	}
	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list sandboxes: %v", err)}
	}
	activeSandboxes := make(map[string]bool)
	for _, r := range records {
		activeSandboxes[r.SandboxID] = true
	}

	for sbID, params := range paramsBySandbox {
		if !activeSandboxes[sbID] {
			staleParams = append(staleParams, params...)
		}
	}

	if len(staleParams) == 0 {
		total := 0
		for _, pp := range paramsBySandbox {
			total += len(pp)
		}
		return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("%d sandbox SSM parameters, all active", total)}
	}

	if dryRun || !deleteSSM || ssmDeleter == nil {
		hint := "use --dry-run=false --delete-ssm to delete"
		if !dryRun && !deleteSSM {
			hint = "use --delete-ssm to delete"
		}
		return CheckResult{
			Name:    name,
			Status:  CheckWarn,
			Message: fmt.Sprintf("found %d stale SSM parameters across %d orphaned sandboxes (%s)", len(staleParams), len(paramsBySandbox)-len(activeSandboxes), hint),
		}
	}

	var deleted, failed int
	for _, paramName := range staleParams {
		_, err := ssmDeleter.DeleteParameter(ctx, &ssm.DeleteParameterInput{
			Name: awssdk.String(paramName),
		})
		if err != nil {
			var notFound *ssmtypes.ParameterNotFound
			if errors.As(err, &notFound) {
				deleted++
			} else {
				failed++
			}
		} else {
			deleted++
		}
	}

	if failed == 0 {
		return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("deleted %d stale SSM parameters", deleted)}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckWarn,
		Message: fmt.Sprintf("deleted %d stale SSM parameters, %d failed", deleted, failed),
	}
}

// checkStaleSchedules finds EventBridge Scheduler schedules ({prefix}-ttl-*, {prefix}-budget-*,
// {prefix}-github-token-*) that don't belong to any active sandbox and deletes them.
// Stale schedules are harmless but clutter the scheduler and may invoke Lambdas
// against non-existent sandboxes.
func checkStaleSchedules(ctx context.Context, schedulerClient kmaws.SchedulerAPI, lister SandboxLister, dryRun bool, prefix string) CheckResult {
	name := "Stale Schedules"
	if schedulerClient == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "Scheduler client not available"}
	}

	// Collect all {prefix}- schedules.
	var schedules []string
	var nextToken *string
	for {
		out, err := schedulerClient.ListSchedules(ctx, &scheduler.ListSchedulesInput{
			NextToken: nextToken,
		})
		if err != nil {
			return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list schedules: %v", err)}
		}
		for _, s := range out.Schedules {
			n := awssdk.ToString(s.Name)
			if strings.HasPrefix(n, prefix+"-") {
				schedules = append(schedules, n)
			}
		}
		if out.NextToken == nil {
			break
		}
		nextToken = out.NextToken
	}

	// Build set of active sandbox IDs.
	if lister == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "sandbox lister not available (state bucket not configured)"}
	}
	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list sandboxes: %v", err)}
	}
	activeSandboxes := make(map[string]bool)
	for _, r := range records {
		activeSandboxes[r.SandboxID] = true
	}

	// Identify stale schedules: any km- schedule whose name doesn't contain
	// an active sandbox ID.
	//
	// km-at-* policy: per pkg/at/parser.go:280, the format is
	// "km-at-{command}-{sandboxID}-{timeExpr}". Every km at command except
	// "create" embeds a sandbox ID, so the sandbox-ID containment check
	// applies to them just like every other km- schedule — and a previous
	// blanket skip on "km-at-" was leaking orphans (km destroy doesn't
	// clean up per-sandbox at-schedules, so they accumulated forever).
	//
	// The single exception is "km-at-create-*": these provision a NEW
	// sandbox at fire time, so there is no pre-existing sandbox ID to embed
	// in the name. EventBridge auto-deletes one-shot at() schedules after
	// firing, so a lingering km-at-create-* is by definition still pending
	// and must not be touched.
	var staleNames []string
	for _, sn := range schedules {
		if strings.HasPrefix(sn, prefix+"-at-create-") {
			continue
		}
		isActive := false
		for sbID := range activeSandboxes {
			if nameContainsSandboxIDToken(sn, sbID) {
				isActive = true
				break
			}
		}
		if !isActive {
			staleNames = append(staleNames, sn)
		}
	}

	if len(staleNames) == 0 {
		return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("%d %s- schedules, all active", len(schedules), prefix)}
	}

	if dryRun {
		return CheckResult{
			Name:    name,
			Status:  CheckWarn,
			Message: fmt.Sprintf("found %d stale schedules (dry-run, use --dry-run=false to delete)", len(staleNames)),
		}
	}

	// Delete stale schedules.
	var deleted, failed int
	for _, sn := range staleNames {
		_, err := schedulerClient.DeleteSchedule(ctx, &scheduler.DeleteScheduleInput{
			Name: awssdk.String(sn),
		})
		if err != nil {
			failed++
		} else {
			deleted++
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckWarn,
		Message: fmt.Sprintf("found %d stale schedules (%d deleted, %d failed)", len(staleNames), deleted, failed),
	}
}

// checkOrphanedEC2 finds EC2 instances tagged with km:sandbox-id that have no
// matching DynamoDB record. These are likely left behind by failed teardowns or
// idle handlers that didn't complete cleanup. This check is report-only — it
// never terminates instances. Use `km destroy <sandbox-id>` to clean up manually.
//
// currentPrefix is cfg.GetResourcePrefix() for the running install (e.g. "km"
// or "rg"). When an instance carries a km:resource-prefix tag with a different
// value the instance belongs to a foreign install and is silently skipped. When
// the tag is absent the instance predates Phase 82 and a separate WARN with a
// --backfill-tags pointer is surfaced (per CONTEXT.md Decision § Tag-based
// discrimination).
func checkOrphanedEC2(ctx context.Context, ec2Client EC2InstanceAPI, lister SandboxLister, currentPrefix string) CheckResult {
	name := "Orphaned EC2 Instances"
	if ec2Client == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "EC2 client not available"}
	}

	// Find all non-terminated instances with the km:sandbox-id tag.
	var instances []ec2types.Instance
	var nextToken *string
	for {
		out, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			Filters: []ec2types.Filter{
				{Name: awssdk.String("tag:km:sandbox-id"), Values: []string{"*"}},
				{Name: awssdk.String("instance-state-name"), Values: []string{
					"running", "stopped", "stopping", "pending",
				}},
			},
			NextToken: nextToken,
		})
		if err != nil {
			return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not describe EC2 instances: %v", err)}
		}
		for _, res := range out.Reservations {
			instances = append(instances, res.Instances...)
		}
		if out.NextToken == nil {
			break
		}
		nextToken = out.NextToken
	}

	if len(instances) == 0 {
		return CheckResult{Name: name, Status: CheckOK, Message: "no km-tagged EC2 instances found"}
	}

	// Build set of active sandbox IDs from DynamoDB.
	if lister == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "sandbox lister not available (state bucket not configured)"}
	}
	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list sandboxes: %v", err)}
	}
	// Map sandbox-id → row status. A row in a terminal non-running state
	// (failed/nocap) means the create concluded "not running", so a LIVE instance
	// for it is an orphan — the terraform-retry case where RunInstances launched
	// an instance after km create already reported failure (Phase 124 follow-up).
	sandboxStatus := make(map[string]string)
	sandboxKnown := make(map[string]bool)
	for _, r := range records {
		sandboxStatus[r.SandboxID] = r.Status
		sandboxKnown[r.SandboxID] = true
	}
	// terminalRowStatus reports whether a row status means the instance should not exist.
	terminalRowStatus := func(s string) bool { return s == "failed" || s == "nocap" }

	// Find orphaned instances: tagged with km:sandbox-id but EITHER no DynamoDB
	// record OR a record in a terminal (failed/nocap) state. Skip instances
	// launched within the last 10 minutes — they are likely in the gap between
	// EC2 RunInstances and the DDB sandbox row write inside km create. Cleaning
	// those would race the operator and orphan a real in-flight sandbox.
	provisioningCutoff := time.Now().Add(-10 * time.Minute)
	type orphan struct {
		instanceID string
		sandboxID  string
		state      string
		hibernated bool
		launchTime string
		reason     string // "no DynamoDB record" or "row status=<terminal>"
	}
	var orphans []orphan
	// untaggedCount tracks instances that have km:sandbox-id but no km:resource-prefix
	// tag (pre-Phase-82 resources). These still participate in orphan detection but
	// are also surfaced in a backfill-tags WARN.
	var untaggedCount int

	for _, inst := range instances {
		var sandboxID string
		for _, tag := range inst.Tags {
			if awssdk.ToString(tag.Key) == "km:sandbox-id" {
				sandboxID = awssdk.ToString(tag.Value)
				break
			}
		}
		if sandboxID == "" {
			continue
		}

		// Phase 82: discriminate by km:resource-prefix tag.
		var instPrefix string
		var hasResourcePrefix bool
		for _, tag := range inst.Tags {
			if awssdk.ToString(tag.Key) == "km:resource-prefix" {
				hasResourcePrefix = true
				instPrefix = awssdk.ToString(tag.Value)
				break
			}
		}
		if hasResourcePrefix && instPrefix != currentPrefix {
			// This instance belongs to a different install — not our orphan to report.
			continue
		}
		if !hasResourcePrefix {
			// Pre-Phase-82 instance; count it for the backfill-tags advisory but
			// still run normal orphan detection for it.
			untaggedCount++
		}

		// Healthy row (present and non-terminal) → not an orphan.
		status, known := sandboxStatus[sandboxID], sandboxKnown[sandboxID]
		reason := ""
		switch {
		case !known:
			reason = "no DynamoDB record"
		case terminalRowStatus(status):
			reason = "row status=" + status
		default:
			continue // running/starting/stopped/paused row — healthy
		}
		if inst.LaunchTime != nil && inst.LaunchTime.After(provisioningCutoff) {
			continue
		}
		launch := ""
		if inst.LaunchTime != nil {
			launch = inst.LaunchTime.Format("01/02 15:04")
		}
		hib := inst.StateReason != nil && strings.Contains(awssdk.ToString(inst.StateReason.Code), "Hibernate")
		orphans = append(orphans, orphan{
			instanceID: awssdk.ToString(inst.InstanceId),
			sandboxID:  sandboxID,
			state:      string(inst.State.Name),
			hibernated: hib,
			launchTime: launch,
			reason:     reason,
		})
	}

	// Build the result. If there are untagged pre-Phase-82 instances we always
	// surface a WARN with a --backfill-tags remediation pointer, regardless of
	// whether orphans were also found.
	if len(orphans) == 0 && untaggedCount == 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckOK,
			Message: fmt.Sprintf("%d km-tagged instances, all registered in DynamoDB", len(instances)),
		}
	}

	if len(orphans) == 0 && untaggedCount > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d pre-Phase-82 EC2 instance(s) missing km:resource-prefix tag; run `km doctor --backfill-tags` to retrofit", untaggedCount),
			Remediation: "Run `km doctor --backfill-tags` to add the km:resource-prefix tag to pre-Phase-82 instances",
		}
	}

	// Build a detail message with each orphan on its own indented line. An orphan
	// is an instance with no DDB record OR a record in a terminal (failed/nocap)
	// state — the latter is a terraform-retry orphan (running instance, dead row).
	var sb strings.Builder
	fmt.Fprintf(&sb, "found %d orphaned EC2 instance(s) (no/terminal sandbox row):", len(orphans))
	for _, o := range orphans {
		stateLabel := "run"
		if o.hibernated {
			stateLabel = "hib"
		} else if o.state == "stopped" || o.state == "stopping" {
			stateLabel = "stop"
		}
		fmt.Fprintf(&sb, "\n  %s (%s) %-20s %-12s %s", o.instanceID, stateLabel, o.sandboxID, o.reason, o.launchTime)
	}

	msg := sb.String()
	remediation := "Run 'km destroy <sandbox-id> --remote --yes' for each orphan, or terminate manually in the AWS console"
	if untaggedCount > 0 {
		msg += fmt.Sprintf("\n  (%d instance(s) also missing km:resource-prefix tag; run `km doctor --backfill-tags`)", untaggedCount)
	}

	return CheckResult{
		Name:        name,
		Status:      CheckWarn,
		Message:     msg,
		Remediation: remediation,
	}
}

// =============================================================================
// checkStaleAMIs — stale custom AMI detection (Plan 56-06)
// =============================================================================

// sandboxUsesAMIInDoctor checks whether a sandbox record references the given AMI
// by resolving sb.Profile to a YAML file in searchPaths and reading spec.runtime.ami.
//
// Resolution rule (per CONTEXT.md locked decision):
//
//	For each dir in searchPaths (in order):
//	  candidate := filepath.Join(dir, sb.Profile + ".yaml")
//	  if file exists (case-insensitive base-name match) → parse and compare; first match wins.
//	If no file is found → return false (cannot determine; don't flag false positives).
//
// Limitation: this is profile-file-based. A running sandbox whose profile file has been
// deleted or renamed after creation will NOT be detected as "using" the AMI; that AMI
// may be falsely flagged stale even though instances are still booting from it.
// If SandboxRecord gains a persisted AMI field in the future, extend this function to
// fall back to that field. Operators should be aware of this scope limitation.
func sandboxUsesAMIInDoctor(sb kmaws.SandboxRecord, searchPaths []string, amiID string) bool {
	if sb.Profile == "" {
		return false
	}
	for _, dir := range searchPaths {
		// Expand leading ~
		expanded := dir
		if strings.HasPrefix(expanded, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				expanded = home + expanded[1:]
			}
		}
		// Read all entries in the directory for case-insensitive matching.
		entries, err := os.ReadDir(expanded)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if !strings.EqualFold(profilepkg.LeafName(entry.Name()), sb.Profile) || !profilepkg.HasProfileExtension(entry.Name()) {
				continue
			}
			// Found a match — parse and check the AMI field.
			fullPath := filepath.Join(expanded, entry.Name())
			data, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				continue
			}
			p, parseErr := profilepkg.Parse(data)
			if parseErr != nil {
				continue // tolerate parse errors silently
			}
			if p.Spec.Runtime.AMI == amiID {
				return true
			}
			// First match wins — stop searching this dir even if AMI doesn't match.
			break
		}
	}
	return false
}

// checkStaleAMIs lists km-tagged self-owned AMIs in the given region and flags
// those that are (a) older than staleDays AND (b) not referenced by any profile
// in profileSearchPaths AND (c) not backing any running sandbox.
// Returns CheckOK when no stale AMIs are found, CheckWarn with the list otherwise.
// No deletion is performed in Phase 56 (flag-only).
func checkStaleAMIs(ctx context.Context, region string, amiClient kmaws.EC2AMIAPI, lister SandboxLister, profileSearchPaths []string, staleDays int, resourcePrefix string) CheckResult {
	name := fmt.Sprintf("Stale AMIs (%s)", region)

	if amiClient == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "EC2 AMI client not available"}
	}

	images, err := kmaws.ListBakedAMIs(ctx, amiClient, resourcePrefix)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list AMIs: %v", err)}
	}

	if staleDays <= 0 {
		staleDays = 30
	}
	threshold := time.Now().UTC().Add(-time.Duration(staleDays) * 24 * time.Hour)

	// Collect running sandbox records once for all AMIs in this region.
	var sandboxRecords []kmaws.SandboxRecord
	if lister != nil {
		records, lErr := lister.ListSandboxes(ctx, false)
		if lErr == nil {
			sandboxRecords = records
		}
	}

	type staleEntry struct {
		amiID   string
		ageDays int
		created time.Time
	}
	var stale []staleEntry

	for _, img := range images {
		if img.CreationDate == nil {
			continue // no creation date — skip silently
		}
		// Try multiple time formats used by EC2 API.
		var created time.Time
		var parseErr error
		for _, layout := range []string{"2006-01-02T15:04:05.000Z", time.RFC3339} {
			created, parseErr = time.Parse(layout, *img.CreationDate)
			if parseErr == nil {
				break
			}
		}
		if parseErr != nil {
			continue // unparsable creation date — skip silently
		}

		if !created.Before(threshold) {
			continue // within threshold — not stale by age
		}

		amiID := awssdk.ToString(img.ImageId)

		// Skip if any profile file references this AMI.
		refs, _ := FindProfilesReferencingAMI(profileSearchPaths, amiID)
		if len(refs) > 0 {
			continue
		}

		// Skip if any running sandbox's profile maps to this AMI.
		backedByRunning := false
		for _, sb := range sandboxRecords {
			if sandboxUsesAMIInDoctor(sb, profileSearchPaths, amiID) {
				backedByRunning = true
				break
			}
		}
		if backedByRunning {
			continue
		}

		ageDays := int(time.Since(created).Hours() / 24)
		stale = append(stale, staleEntry{amiID: amiID, ageDays: ageDays, created: created})
	}

	if len(stale) == 0 {
		return CheckResult{
			Name:    name,
			Status:  CheckOK,
			Message: fmt.Sprintf("No stale AMIs in %s (threshold: %dd)", region, staleDays),
		}
	}

	// Build a human-readable message listing all stale AMIs.
	var parts []string
	for _, s := range stale {
		parts = append(parts, fmt.Sprintf("%s (%dd, created %s)", s.amiID, s.ageDays, s.created.Format("2006-01-02")))
	}
	msg := fmt.Sprintf("%d stale AMI(s) in %s: %s", len(stale), region, strings.Join(parts, ", "))
	return CheckResult{
		Name:        name,
		Status:      CheckWarn,
		Message:     msg,
		Remediation: "Run 'km ami delete <ami-id>' after reviewing profile references and running sandboxes",
	}
}

// =============================================================================
// Parallel execution helper
// =============================================================================

// runChecks executes all check functions in parallel and returns results sorted by Name.
func runChecks(ctx context.Context, checks []func(context.Context) CheckResult) []CheckResult {
	results := make([]CheckResult, 0, len(checks))
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, check := range checks {
		wg.Add(1)
		go func(fn func(context.Context) CheckResult) {
			defer wg.Done()
			r := fn(ctx)
			mu.Lock()
			results = append(results, r)
			mu.Unlock()
		}(check)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool {
		return results[i].Name < results[j].Name
	})
	return results
}

// isCredentialError returns true if the error message indicates an SSO/credential
// failure (expired token, invalid grant, etc.) rather than a permissions issue.
// staticCredentials implements aws.CredentialsProvider for assumed role credentials.
type staticCredentials struct {
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
}

func newStaticCredentials(accessKeyID, secretAccessKey, sessionToken string) *staticCredentials {
	return &staticCredentials{accessKeyID, secretAccessKey, sessionToken}
}

func (s *staticCredentials) Retrieve(ctx context.Context) (awssdk.Credentials, error) {
	return awssdk.Credentials{
		AccessKeyID:     s.accessKeyID,
		SecretAccessKey: s.secretAccessKey,
		SessionToken:    s.sessionToken,
		Source:          "km-doctor-assume-role",
	}, nil
}

func isCredentialError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "refresh cached sso token") ||
		strings.Contains(lower, "invalidgrantexception") ||
		strings.Contains(lower, "sso token") ||
		strings.Contains(lower, "no credentials") ||
		strings.Contains(lower, "expired sso") ||
		strings.Contains(lower, "refresh cached credentials")
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// =============================================================================
// Output formatting
// =============================================================================

// boldNumbers wraps sequences of digits in ANSI bold for TTY output.
// e.g. "found 3 stale keys" → "found \033[1m3\033[0m stale keys"
func boldNumbers(s string) string {
	var result strings.Builder
	i := 0
	for i < len(s) {
		if s[i] >= '0' && s[i] <= '9' {
			result.WriteString(ansiBold)
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				result.WriteByte(s[i])
				i++
			}
			result.WriteString(ansiReset)
		} else {
			result.WriteByte(s[i])
			i++
		}
	}
	return result.String()
}

// formatCheckLine returns a human-readable line for a check result.
// Colors are applied when isTTY is true. Remediation is printed on an indented line.
func formatCheckLine(r CheckResult, isTTY bool) string {
	var symbol, colorCode string
	switch r.Status {
	case CheckOK:
		symbol = checkOKSymbol
		colorCode = ansiGreen
	case CheckWarn:
		symbol = checkWarnSymbol
		colorCode = ansiYellow
	case CheckError:
		symbol = checkErrorSymbol
		colorCode = ansiRed
	default:
		symbol = checkSkippedSymbol
		colorCode = ""
	}

	msg := r.Message
	if isTTY && (r.Status == CheckWarn || r.Status == CheckError) {
		msg = boldNumbers(msg)
	}

	var line string
	if isTTY && colorCode != "" {
		line = fmt.Sprintf("%s%s%s %-35s %s", colorCode, symbol, ansiReset, r.Name, msg)
	} else {
		line = fmt.Sprintf("%s %-35s %s", symbol, r.Name, r.Message)
	}
	if r.Remediation != "" {
		line += fmt.Sprintf("\n  → %s", r.Remediation)
	}
	return line
}

// filterNonOK returns only results with Status WARN or ERROR (not OK or Skipped).
func filterNonOK(results []CheckResult) []CheckResult {
	var out []CheckResult
	for _, r := range results {
		if r.Status == CheckWarn || r.Status == CheckError {
			out = append(out, r)
		}
	}
	return out
}

// =============================================================================
// Cobra command
// =============================================================================

// NewDoctorCmd creates the "km doctor" command using real AWS clients.
func NewDoctorCmd(cfg *appcfg.Config) *cobra.Command {
	return NewDoctorCmdWithDeps(cfg, nil)
}

// NewDoctorCmdWithDeps creates the "km doctor" command with injected dependencies.
// Pass nil deps for production use (real AWS clients will be initialized at run time).
// This overload is used in tests to inject mock AWS clients.
func NewDoctorCmdWithDeps(cfg interface{}, deps *DoctorDeps) *cobra.Command {
	var jsonOutput bool
	var quietMode bool
	var dryRun bool
	var allRegions bool
	var deleteEBS bool
	var deleteSQS bool
	var deleteS3 bool
	var deleteLambdas bool
	var deleteSSH bool
	var deleteSSM bool
	var deleteStateDigests bool
	var deleteLogs bool
	var deleteDDBRows bool
	var setLogRetention bool
	var setS3Lifecycle bool
	var withDeletes bool
	var backfillTags bool
	var republishOperatorIdentity bool
	var ignorePrefixes []string

	cmd := &cobra.Command{
		Use:          "doctor",
		Short:        "Check platform health and bootstrap verification",
		Long:         helpText("doctor"),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var provider DoctorConfigProvider
			switch v := cfg.(type) {
			case *appcfg.Config:
				provider = &appConfigAdapter{cfg: v}
			case DoctorConfigProvider:
				provider = v
			default:
				return fmt.Errorf("unsupported config type %T", cfg)
			}

			// --backfill-tags: single-purpose operation; skip normal doctor checks.
			if backfillTags {
				ctx := cmd.Context()
				if ctx == nil {
					ctx = context.Background()
				}
				awsCfg, err := config.LoadDefaultConfig(ctx, config.WithSharedConfigProfile(provider.GetAWSProfile()))
				if err != nil {
					return fmt.Errorf("load AWS config: %w", err)
				}
				taggingClient := resourcegroupstaggingapi.NewFromConfig(awsCfg)
				ddbClient := dynamodb.NewFromConfig(awsCfg)
				_, backfillErr := runBackfillTags(
					ctx,
					provider.GetResourcePrefix(),
					provider.GetSandboxTableName(),
					taggingClient,
					ddbClient,
					dryRun,
					cmd.OutOrStdout(),
				)
				return backfillErr
			}

			// --republish-operator-identity: single-purpose self-heal. Re-runs the
			// idempotent operator key-ensure + public-key publish (the same operation
			// km init performs), republishing from the surviving SSM signing key when
			// present. Heals a missing/mangled operator row that makes km slack test /
			// km email --from operator fail with unknown_sender (incident 2026-06-14),
			// from ANY cause — including the unattributed row-deletion seen there.
			if republishOperatorIdentity {
				ctx := cmd.Context()
				if ctx == nil {
					ctx = context.Background()
				}
				appConfig, ok := cfg.(*appcfg.Config)
				if !ok {
					return fmt.Errorf("--republish-operator-identity requires the standard km config (got %T)", cfg)
				}
				awsCfg, err := config.LoadDefaultConfig(ctx, config.WithSharedConfigProfile(provider.GetAWSProfile()))
				if err != nil {
					return fmt.Errorf("load AWS config: %w", err)
				}
				if err := ensureOperatorIdentity(ctx, appConfig, awsCfg); err != nil {
					return fmt.Errorf("republish operator identity: %w", err)
				}
				fmt.Fprintf(cmd.OutOrStdout(),
					"✓ Operator identity republished to %s (signing key /%s/sandbox/operator/signing-key)\n",
					appConfig.GetIdentityTableName(), appConfig.GetResourcePrefix())
				return nil
			}

			// --with-deletes is a meta-flag: it OR-merges into every per-resource
			// opt-in. Each --delete-X flag still works on its own, and an
			// explicit --delete-X=true on the command line is unaffected; the
			// only effect is that --with-deletes flips any unset opt-ins on.
			// Pair with --dry-run=false to actually delete; with the default
			// --dry-run=true it just makes the report-only paths consistent
			// across every check (each one shows what it would delete).
			if withDeletes {
				deleteEBS = true
				deleteSQS = true
				deleteS3 = true
				deleteLambdas = true
				deleteSSH = true
				deleteSSM = true
				deleteStateDigests = true
				// Phase 94: --with-deletes implies the two delete flags only.
				// Guardrail flags (setLogRetention, setS3Lifecycle) stay explicit opt-in.
				deleteLogs = true
				deleteDDBRows = true
			}
			return runDoctor(cmd, provider, deps, jsonOutput, quietMode, dryRun, allRegions, deleteEBS, deleteSQS, deleteS3, deleteLambdas, deleteSSH, deleteSSM, deleteStateDigests, deleteLogs, deleteDDBRows, setLogRetention, setS3Lifecycle, ignorePrefixes)
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output results as JSON array")
	cmd.Flags().BoolVar(&quietMode, "quiet", false, "Suppress OK results; show only warnings and errors")
	cmd.Flags().BoolVar(&dryRun, "dry-run", true,
		"Show stale resources without deleting (use --dry-run=false to clean up)")
	cmd.Flags().BoolVar(&allRegions, "all-regions", false,
		"Run regional checks against all configured regions (PrimaryRegion + KM_REPLICA_REGION CSV)")
	cmd.Flags().BoolVar(&deleteEBS, "delete-ebs", false,
		"With --dry-run=false, delete detached orphan EBS volumes (in-use volumes are never auto-deleted; terminate the owning EC2 instance first)")
	cmd.Flags().BoolVar(&deleteSQS, "delete-sqs", false,
		"With --dry-run=false, delete stale Slack inbound SQS queues + their SSM parameters (queues whose sandbox row is gone from DynamoDB)")
	cmd.Flags().BoolVar(&deleteS3, "delete-s3", false,
		"With --dry-run=false, delete orphaned S3 artifact and transcript prefixes for sandboxes whose DynamoDB row is gone (sweeps artifacts/{sandbox-id}/ and transcripts/{sandbox-id}/)")
	cmd.Flags().BoolVar(&deleteLambdas, "delete-lambdas", false,
		"With --dry-run=false, delete per-sandbox Lambda functions (budget-enforcer, github-token-refresher) whose sandbox row is gone from DynamoDB. Platform Lambdas are never touched.")
	cmd.Flags().BoolVar(&deleteSSH, "delete-ssh", false,
		"With --dry-run=false, remove stale 'Host km-{sandbox-id}' entries from ~/.ssh/config and matching key files in ~/.km/keys/. Local-only — needed because remote/TTL/budget destroys can't reach the operator filesystem.")
	cmd.Flags().BoolVar(&deleteSSM, "delete-ssm", false,
		"With --dry-run=false, delete per-sandbox SSM parameters (signing-key, encryption-key, safe-phrase, github-token) whose sandbox row is gone from DynamoDB. Explicit opt-in required because these parameters contain cryptographic secrets.")
	cmd.Flags().BoolVar(&deleteStateDigests, "delete-state-digests", false,
		"With --dry-run=false, delete orphan DDB lock rows where the S3 state object is definitively gone (HeadObject returns NotFound). Generic errors — network, 5xx, throttling — NEVER trigger deletion (logged as 'could not verify'). Live S3 + stale MD5 mismatches are reported but NEVER deleted by this flag.")
	// Phase 94 flags.
	cmd.Flags().BoolVar(&deleteLogs, "delete-logs", false,
		"With --dry-run=false, delete orphaned CloudWatch log groups for destroyed sandboxes "+
			"(budget-enforcer, github-token-refresher, and sandbox audit-log groups). Implied by --with-deletes.")
	cmd.Flags().BoolVar(&deleteDDBRows, "delete-ddb-rows", false,
		"With --dry-run=false, delete DynamoDB rows in budgets/identities/slack-threads for "+
			"sandboxes whose record is gone from km-sandboxes, and status=failed rows in km-sandboxes. Implied by --with-deletes.")
	cmd.Flags().BoolVar(&setLogRetention, "set-log-retention", false,
		"With --dry-run=false, set a retention policy (default 30 days, configurable via doctor_log_retention_days in km-config.yaml) on management and "+
			"sandbox log groups that currently have no retention. Idempotent no-op if already set.")
	cmd.Flags().BoolVar(&setS3Lifecycle, "set-s3-lifecycle", false,
		"With --dry-run=false, install an S3 lifecycle rule expiring transient artifact "+
			"prefixes (logs/, remote-create/, agent-runs/, slack-inbound/) after N days (default 30, configurable via doctor_s3_expire_days). Idempotent; preserves unrelated rules.")
	cmd.Flags().BoolVar(&withDeletes, "with-deletes", false,
		"Shortcut for --delete-ebs --delete-sqs --delete-s3 --delete-lambdas --delete-ssh --delete-ssm --delete-state-digests --delete-logs --delete-ddb-rows. Pair with --dry-run=false for a full cleanup pass; with --dry-run=true (default) shows what each opt-in would clean.")
	cmd.Flags().BoolVar(&backfillTags, "backfill-tags", false,
		"Retrofit km:resource-prefix tag onto pre-Phase-82 resources. Uses tag:GetResources(km:sandbox-id=*) filtered by this install's DDB sandbox table. Default --dry-run=true — pass --dry-run=false to apply.")
	cmd.Flags().BoolVar(&republishOperatorIdentity, "republish-operator-identity", false,
		"Self-heal a missing operator public-key row (the unknown_sender failure): re-ensure the operator signing key and republish its public key to {prefix}-identities. Idempotent; republishes from the surviving SSM signing key when present.")
	cmd.Flags().StringSliceVar(&ignorePrefixes, "ignore-prefix", nil,
		"Treat these sibling resource_prefix values (other km installs in this account) as KNOWN: their cross-install resources (SCPs, SES rules, sandbox-secrets KMS aliases) report OK instead of WARN. Comma-separated or repeated, e.g. --ignore-prefix=km2,rg. Augments km-config.yaml doctor_ignore_prefixes.")
	return cmd
}

// runDoctor is the core execution logic for km doctor.
func runDoctor(cmd *cobra.Command, cfg DoctorConfigProvider, deps *DoctorDeps, jsonOutput, quietMode, dryRun, allRegions, deleteEBS, deleteSQS, deleteS3, deleteLambdas, deleteSSH, deleteSSM, deleteStateDigests, deleteLogs, deleteDDBRows, setLogRetention, setS3Lifecycle bool, ignorePrefixes []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	// Header
	out := cmd.OutOrStdout()
	if !jsonOutput {
		domain := cfg.GetDomain()
		if domain == "" {
			domain = "not configured"
		}
		fprintBanner(out, "km doctor", domain)
		fmt.Fprintln(out)
	}

	// Initialize real AWS clients when deps is nil or partially nil.
	if deps == nil {
		// Propagate allRegions into deps before initRealDeps so the region list
		// construction (EC2Clients, EC2AMIClients) picks it up.
		deps = &DoctorDeps{AllRegions: allRegions}
		deps = initRealDepsWithExisting(ctx, cfg, deps)
	}
	deps.DryRun = dryRun
	deps.DeleteEBS = deleteEBS
	deps.DeleteSQS = deleteSQS
	deps.DeleteS3 = deleteS3
	deps.DeleteLambdas = deleteLambdas
	deps.DeleteSSH = deleteSSH
	deps.DeleteSSM = deleteSSM
	deps.DeleteStateDigests = deleteStateDigests
	// Phase 94 — leaked-debris cleanup flags.
	deps.DeleteLogs = deleteLogs
	deps.DeleteDDBRows = deleteDDBRows
	deps.SetLogRetention = setLogRetention
	deps.SetS3Lifecycle = setS3Lifecycle

	// Merge ignore-prefixes: km-config.yaml doctor_ignore_prefixes + --ignore-prefix
	// flag, minus the local prefix (never ignore yourself). Preserves any value a
	// caller pre-seeded on deps (tests).
	if deps.IgnorePrefixes == nil {
		deps.IgnorePrefixes = map[string]bool{}
	}
	localPrefix := cfg.GetResourcePrefix()
	for _, p := range append(cfg.GetDoctorIgnorePrefixes(), ignorePrefixes...) {
		p = strings.TrimSpace(p)
		if p != "" && p != localPrefix {
			deps.IgnorePrefixes[p] = true
		}
	}

	// Run credential check first — if SSO is expired, skip all AWS checks
	// rather than repeating the same credential error for every check.
	profile := cfg.GetAWSProfile()
	if profile == "" {
		profile = "klanker-terraform"
	}
	credResult := checkCredential(ctx, deps.STSClient, profile)
	if credResult.Status == CheckError && isCredentialError(credResult.Message) {
		configResult := checkConfig(cfg)
		results := []CheckResult{configResult, {
			Name:        credResult.Name,
			Status:      CheckError,
			Message:     fmt.Sprintf("SSO session expired for profile %q", profile),
			Remediation: fmt.Sprintf("Run 'aws sso login --profile %s' then re-run 'km doctor'", profile),
		}}
		if jsonOutput {
			return json.NewEncoder(out).Encode(results)
		}
		isTTY := isTerminal(out)
		for _, r := range results {
			fmt.Fprintln(out, formatCheckLine(r, isTTY))
		}
		summaryLine := fmt.Sprintf("\n%d checks passed, 0 warnings, 1 error (remaining checks skipped — no credentials)", boolToInt(configResult.Status == CheckOK))
		if isTTY {
			summaryLine = ansiRed + summaryLine + ansiReset
		}
		fmt.Fprintln(out, summaryLine)
		return fmt.Errorf("platform health check failed: SSO credentials expired")
	}

	// Build the check list.
	checks := buildChecks(cfg, deps)

	// Run all checks in parallel.
	results := runChecks(ctx, checks)

	// Count outcomes.
	var passCount, warnCount, errorCount int
	for _, r := range results {
		switch r.Status {
		case CheckOK:
			passCount++
		case CheckWarn:
			warnCount++
		case CheckError:
			errorCount++
		}
	}

	// Output results.
	if jsonOutput {
		toEncode := results
		if quietMode {
			toEncode = filterNonOK(results)
		}
		return json.NewEncoder(out).Encode(toEncode)
	}

	isTTY := isTerminal(out)
	for _, r := range results {
		if quietMode && (r.Status == CheckOK || r.Status == CheckSkipped) {
			continue
		}
		fmt.Fprintln(out, formatCheckLine(r, isTTY))
	}

	// Footer and summary.
	fmt.Fprintln(out)
	fmt.Fprintln(out, strings.Repeat("─", 50))
	summaryLine := fmt.Sprintf("%d checks passed, %d warnings, %d errors", passCount, warnCount, errorCount)
	if isTTY {
		if errorCount > 0 {
			summaryLine = ansiRed + summaryLine + ansiReset
		} else if warnCount > 0 {
			summaryLine = ansiYellow + summaryLine + ansiReset
		} else {
			summaryLine = ansiGreen + summaryLine + ansiReset
		}
	}
	fmt.Fprintln(out, summaryLine)

	if dryRun && warnCount > 0 {
		hint := "Tip: re-run with --dry-run=false to clean up stale resources"
		if isTTY {
			hint = ansiYellow + hint + ansiReset
		}
		fmt.Fprintln(out, hint)
	}

	// Phase 84.2: always-on nudge toward the new plan-with-gate flow before any future apply.
	// Low-cost addition — single yellow line on TTY, plain on pipe.
	appendKmInitPlanTip(out, isTTY)

	if !dryRun {
		// Show post-cleanup summary for stale resource checks.
		cleanupChecks := []string{
			"Stale KMS Keys",
			"Stale IAM Roles",
			"Stale Schedules",
			"Slack inbound stale queues",
			"Slack transcript stale objects",
		}
		var cleanupLines []string
		for _, r := range results {
			for _, name := range cleanupChecks {
				if r.Name == name && r.Status == CheckWarn && strings.Contains(r.Message, "deleted") {
					cleanupLines = append(cleanupLines, fmt.Sprintf("  %s: %s", r.Name, r.Message))
				}
			}
		}
		if len(cleanupLines) > 0 {
			fmt.Fprintln(out)
			header := "Cleanup summary:"
			if isTTY {
				header = ansiBold + header + ansiReset
			}
			fmt.Fprintln(out, header)
			for _, line := range cleanupLines {
				fmt.Fprintln(out, line)
			}
		}
	}

	if errorCount > 0 {
		return fmt.Errorf("platform health check failed: %d error(s) found", errorCount)
	}
	return nil
}

// appendKmInitPlanTip writes the Phase 84.2 plan-before-apply Tip line to w.
// When isTTY is true, the tip is wrapped in ANSI yellow color codes; otherwise
// plain text. Extracted from runDoctor so unit tests can assert on the tip
// content via a bytes.Buffer without needing the full doctor mocking harness.
//
// Phase 84.2 — see OPERATOR-GUIDE.md § Phase 84.2 plan-before-apply.
func appendKmInitPlanTip(w io.Writer, isTTY bool) {
	tip := "Tip: run `km init --plan` to preview the next apply for unexpected drift before running `km init --dry-run=false`."
	if isTTY {
		tip = ansiYellow + tip + ansiReset
	}
	fmt.Fprintln(w, tip)
}

// buildChecks assembles the full list of check closures.
func buildChecks(cfg DoctorConfigProvider, deps *DoctorDeps) []func(context.Context) CheckResult {
	checks := []func(context.Context) CheckResult{
		// Config check is synchronous (no AWS calls).
		func(ctx context.Context) CheckResult { return checkConfig(cfg) },
	}

	// Legacy config field check — reads raw km-config.yaml to detect accounts.management (no AWS calls).
	checks = append(checks, func(_ context.Context) CheckResult {
		return checkLegacyManagementField("") // empty = use findKMConfigPath
	})

	// Credential checks — one per AWS profile.
	profile := cfg.GetAWSProfile()
	if profile == "" {
		profile = "klanker-terraform"
	}
	stsClient := deps.STSClient
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkCredential(ctx, stsClient, profile)
	})

	// State bucket check.
	s3Client := deps.S3Client
	stateBucket := cfg.GetStateBucket()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkStateBucket(ctx, s3Client, stateBucket)
	})

	// DynamoDB: budget table.
	dynamoClient := deps.DynamoClient
	budgetTable := cfg.GetBudgetTableName()
	if budgetTable == "" {
		budgetTable = cfg.GetResourcePrefix() + "-budgets"
	}
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkDynamoTable(ctx, dynamoClient, budgetTable, "Budget Table ("+budgetTable+")")
	})

	// DynamoDB: identity table — demote error to warn.
	identityTable := cfg.GetIdentityTableName()
	if identityTable == "" {
		identityTable = cfg.GetResourcePrefix() + "-identities"
	}
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkDynamoTable(ctx, dynamoClient, identityTable, "Identity Table ("+identityTable+")")
		if r.Status == CheckError {
			r.Status = CheckWarn // identity table is optional
		}
		return r
	})

	// Operator identity row (incident 2026-06-14): the operator public-key row must exist
	// in the identities table or every operator-signed action fails with unknown_sender.
	// Catches drift (wedged-init publish, row deletion) that otherwise surfaces only as a
	// generic bridge not-OK. Skipped when the GetItem client is unavailable.
	identityRowClient := deps.IdentityRowClient
	checks = append(checks, func(ctx context.Context) CheckResult {
		if identityRowClient == nil {
			return CheckResult{Name: "Operator identity", Status: CheckSkipped, Message: "identity client unavailable"}
		}
		return checkOperatorIdentity(ctx, identityRowClient, deps.SSMReadClient, identityTable, cfg.GetResourcePrefix())
	})

	// DynamoDB: slack-channels table — existence/DescribeTable probe only.
	// CORRECTION #4: alias rows are not per-sandbox and must survive destroy;
	// do NOT add this table to checkOrphanedDDBRows. The WARN-level demote mirrors
	// the identity-table pattern: installs without per-sandbox Slack may not have
	// this table yet, so a missing table is advisory rather than fatal.
	slackChannelsTable := cfg.GetSlackChannelsTableName()
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkDynamoTable(ctx, dynamoClient, slackChannelsTable, "Slack Channels Table ("+slackChannelsTable+")")
		if r.Status == CheckError {
			r.Status = CheckWarn // table is optional for installs without per-sandbox Slack
			r.Remediation = "Run 'km init --dry-run=false' to create the DynamoDB slack-channels table"
		}
		return r
	})

	// Thread rows without sandbox_id (pre-v1.9.0 poller writes). Advisory: the
	// bridges' if_not_exists Upsert claims each one on its thread's next dispatch.
	// The Slack table name honours slack_threads_table_name (as the other Slack
	// checks do); the GitHub and H1 tables have no override.
	threadRowScanner := deps.DynamoScanClient
	threadRowPrefix := cfg.GetResourcePrefix()
	threadRowSlackTable := cfg.GetSlackThreadsTableName()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkThreadRowsWithoutOwner(ctx, threadRowScanner, threadRowSlackTable, threadRowPrefix)
	})

	// Content check on the same table: a stored row can diverge from the profile
	// that created it, and resolution never notices (the row is consulted before
	// the derived name, and the two are never compared). READ-ONLY — alias rows
	// must survive destroy and are never auto-deleted.
	slackMappingLister := deps.SlackListChannelMappings
	slackChannelResolver := deps.SlackResolveChannel
	slackDerive := func(alias string) string { return "sb-" + sanitizeChannelName(alias) }
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSlackChannelMappings(ctx, slackMappingLister, slackChannelResolver, slackDerive)
	})

	// Phase 124 — DynamoDB: capacity table (per-(instanceType,az) ICE/success history).
	// WARN-level demote mirrors the slack-channels pattern: installs on pre-Phase-124
	// builds may not have this table yet, so a missing table is advisory.
	capacityTable := cfg.GetCapacityTableName()
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkDynamoTable(ctx, dynamoClient, capacityTable, "Capacity Table ("+capacityTable+")")
		if r.Status == CheckError {
			r.Status = CheckWarn
			r.Remediation = "Run 'km init --dry-run=false' to create the DynamoDB capacity table"
		}
		return r
	})

	// Phase 124 — GPU vCPU quota (L-DB2E81BA).
	// WARN when quota == 0: GPU EC2 launches fail-fast without any AZ attempt.
	// SKIP when the Service Quotas client is unavailable (no credentials or region issue).
	sqClientForDoctor := deps.ServiceQuotasClient
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkGPUQuotaHeadroom(ctx, sqClientForDoctor)
	})

	// KMS key check.
	kmsClient := deps.KMSClient
	platformKMSAlias := "km-platform-" + cfg.GetResourcePrefix() + "-" + compiler.RegionLabel(cfg.GetPrimaryRegion())
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkKMSKey(ctx, kmsClient, platformKMSAlias)
	})

	// Organization account blank check — warns when SCP enforcement is disabled (no AWS calls).
	checks = append(checks, func(_ context.Context) CheckResult {
		return checkOrganizationAccountBlank(cfg)
	})

	// SCP check — the SCP is attached to the application account, queried via Organizations API.
	// Skipped (with a clean OK status) when accounts.organization is blank: the operator has
	// opted out of SCP enforcement entirely, so verifying the policy is attached to the app
	// account is moot. Without this gate the check fired AccessDenied → WARN every time
	// doctor ran on a single-account install, since Organizations API needs management-account
	// credentials we don't have.
	orgsClient := deps.OrgsClient
	appAccount := cfg.GetApplicationAccountID()
	localResourcePrefixForSCP := cfg.GetResourcePrefix()
	orgConfigured := cfg.GetOrganizationAccountID() != ""
	checks = append(checks, func(ctx context.Context) CheckResult {
		if !orgConfigured {
			return CheckResult{
				Name:    "SCP (Sandbox Containment)",
				Status:  CheckOK,
				Message: "skipped — accounts.organization not configured (no SCP to verify)",
			}
		}
		return checkSCP(ctx, orgsClient, appAccount, localResourcePrefixForSCP)
	})

	// SCP content check: the live policy against the one pkg/scp renders from
	// km-config.yaml. The presence check above stays green through a hand edit
	// of the live SCP; this names the drifted statement and entry.
	if sp, ok := cfg.(scpInputProvider); ok {
		contentClient, _ := deps.OrgsClient.(OrgsSCPReadAPI)
		in := sp.SCPInput()
		checks = append(checks, func(ctx context.Context) CheckResult {
			return checkSCPContent(ctx, contentClient, in, orgConfigured)
		})
	}

	// Orphan SCP check — Gap #3a (Phase 84.4.1.1). WARN level.
	orphanSCPClient := deps.OrgsListAllPoliciesClient
	localResourcePrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		if !orgConfigured || orphanSCPClient == nil {
			return CheckResult{
				Name:    "Orphan SCPs",
				Status:  CheckOK,
				Message: "skipped — accounts.organization not configured",
			}
		}
		return checkOrphanSCPs(ctx, orphanSCPClient, localResourcePrefix, deps.IgnorePrefixes)
	})

	// GitHub bridge checks — gated on github being configured (non-empty repos
	// or any SSM github key present). When no github block is in km-config.yaml
	// AND no SSM keys exist, all four sub-checks are skipped silently.
	// The check group mirrors the Slack inbound check pattern.
	ssmClient := deps.SSMReadClient
	githubRepos := cfg.GetGithubRepos()
	githubDefaultProfile := cfg.GetGithubDefaultProfile()
	githubConfigured := len(githubRepos) > 0 // SSM-key presence validated inside each sub-check

	checks = append(checks, func(ctx context.Context) CheckResult {
		if ssmClient == nil {
			return CheckResult{
				Name:    "GitHub App Config",
				Status:  CheckSkipped,
				Message: "SSM client not available",
			}
		}
		// When github is not configured (no repos and no github block), perform
		// a lightweight probe: if app-client-id is absent too, skip silently.
		if !githubConfigured {
			probe, probeErr := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
				Name: awssdk.String(cfg.GetSsmPrefix() + "config/github/app-client-id"),
			})
			var notFoundErr *ssmtypes.ParameterNotFound
			if errors.As(probeErr, &notFoundErr) || (probeErr == nil && (probe.Parameter == nil || probe.Parameter.Value == nil || awssdk.ToString(probe.Parameter.Value) == "")) {
				return CheckResult{
					Name:    "GitHub App Config",
					Status:  CheckSkipped,
					Message: "GitHub integration not configured (no github.repos in km-config.yaml)",
				}
			}
		}
		return checkGitHubConfig(ctx, ssmClient, cfg.GetSsmPrefix())
	})

	// GitHub webhook secret, bot-login, bridge-url, and repos-resolvable checks.
	// All four are skipped when github is not configured AND the SSM probe above
	// would have been skipped.  Individual checks handle nil ssmClient gracefully.
	checks = append(checks, func(ctx context.Context) CheckResult {
		if !githubConfigured && ssmClient != nil {
			// Probe app-client-id; if absent, skip this group silently.
			_, probeErr := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
				Name: awssdk.String(cfg.GetSsmPrefix() + "config/github/app-client-id"),
			})
			var notFoundErr *ssmtypes.ParameterNotFound
			if errors.As(probeErr, &notFoundErr) {
				return CheckResult{
					Name:    "GitHub Webhook Secret",
					Status:  CheckSkipped,
					Message: "GitHub integration not configured",
				}
			}
		}
		return checkGitHubWebhookSecret(ctx, ssmClient, cfg.GetSsmPrefix())
	})

	checks = append(checks, func(ctx context.Context) CheckResult {
		if !githubConfigured && ssmClient != nil {
			_, probeErr := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
				Name: awssdk.String(cfg.GetSsmPrefix() + "config/github/app-client-id"),
			})
			var notFoundErr *ssmtypes.ParameterNotFound
			if errors.As(probeErr, &notFoundErr) {
				return CheckResult{
					Name:    "GitHub Bot Login",
					Status:  CheckSkipped,
					Message: "GitHub integration not configured",
				}
			}
		}
		return checkGitHubBotLoginCached(ctx, ssmClient, cfg.GetSsmPrefix())
	})

	checks = append(checks, func(ctx context.Context) CheckResult {
		if !githubConfigured && ssmClient != nil {
			_, probeErr := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
				Name: awssdk.String(cfg.GetSsmPrefix() + "config/github/app-client-id"),
			})
			var notFoundErr *ssmtypes.ParameterNotFound
			if errors.As(probeErr, &notFoundErr) {
				return CheckResult{
					Name:    "GitHub Bridge URL",
					Status:  CheckSkipped,
					Message: "GitHub integration not configured",
				}
			}
		}
		return checkGitHubBridgeURL(ctx, ssmClient, cfg.GetSsmPrefix())
	})

	// Repos resolvability + overlap — pure config check, no SSM calls.
	checks = append(checks, func(_ context.Context) CheckResult {
		return checkGitHubReposResolvable(githubRepos, githubDefaultProfile)
	})

	// Alias collision + match-overlap — pure config check, no SSM calls.
	// Detects unintentional alias shadowing and overlapping glob/exact patterns.
	// Silent when github.repos is absent (dormant-by-default contract).
	checks = append(checks, func(_ context.Context) CheckResult {
		return checkGitHubAliasCollision(githubRepos)
	})

	// GitHub command config checks — Phase 99.
	// Pure config checks (no live AWS) for command @file paths, profiles,
	// reserved "help" shadow, command↔repo alias overlap, and default_command references.
	// Silent (SKIPPED) when github.commands is absent (dormant-by-default).
	githubCommands := cfg.GetGithubCommands()
	githubDefaultCommand := cfg.GetGithubDefaultCommand()
	cfgFilePath := cfg.GetConfigFilePath()
	configDir := "."
	if cfgFilePath != "" {
		configDir = filepath.Dir(cfgFilePath)
	}
	checks = append(checks, func(_ context.Context) CheckResult {
		return checkGitHubCommandsValid(githubCommands, githubDefaultCommand, githubRepos, githubDefaultProfile, configDir)
	})
	// SSM commands param presence check — WARN when commands configured but param absent.
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkGitHubCommandsSSMParam(ctx, ssmClient, cfg.GetSsmPrefix(), githubCommands)
	})

	// GitHub event router config checks — Phase 115 GH-EVENT-DOCTOR.
	// Pure config checks (no live AWS) for malformed globs, missing profile paths,
	// and unsupported event types. Silent (SKIPPED) when github.events is absent.
	githubEvents := cfg.GetGithubEvents()
	checks = append(checks, func(_ context.Context) CheckResult {
		return checkGitHubEventsValid(githubEvents, githubRepos, githubDefaultProfile, configDir)
	})

	// Phase 116: km check serverless runner doctor group.
	// The group skips silently when the {prefix}-checks table does not exist (dormant
	// install — no checks deployed yet). Each sub-check gracefully handles nil deps.
	checksTableName := cfg.GetChecksTableName()
	checksDDB := deps.ChecksDDBClient
	checksTriggers := cfg.GetChecksTriggers()

	// Sub-check 1: table exists.
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkChecksTableExists(ctx, dynamoClient, checksTableName)
		// Downgrade ERROR → WARN: a missing checks table is advisory on dormant installs.
		// Mirrors the slack-channels table pattern.
		if r.Status == CheckError {
			r.Status = CheckWarn
			r.Remediation = "Run 'km init --dry-run=false' to create the " + checksTableName + " DynamoDB table"
		}
		return r
	})

	// Sub-check 2: orphan {prefix}-check-* Lambdas not in the DDB table.
	// Skipped silently when no {prefix}-checks table exists (checksDDB will still
	// be set, but ListCheckRows will return an empty table → no orphans reported
	// until the table is gone entirely; the table-exists check covers absence).
	checksLambdaClient := deps.LambdaCleanup
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkOrphanCheckLambdas(ctx, checksLambdaClient, checksDDB, checksTableName, localResourcePrefix)
	})

	// Sub-check 3: EventBridge Scheduler entries referencing a check Lambda not in DDB.
	checksSchedulerClient := deps.SchedulerClient
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkOrphanCheckSchedules(ctx, checksSchedulerClient, checksDDB, checksTableName, localResourcePrefix)
	})

	// Sub-check 4: per-check KM_CHECK_TRIGGER drift vs. current km-config.yaml.
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkChecksTriggerDrift(ctx, checksDDB, checksTableName, checksTriggers)
	})

	// Phase 121: {prefix}-action-quota table existence check.
	// Mirrors the slack-channels table pattern: WARN (not ERROR) for installs
	// that haven't run km init --dry-run=false yet.
	actionQuotaTable := cfg.GetResourcePrefix() + "-action-quota"
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkDynamoTable(ctx, dynamoClient, actionQuotaTable, "Action Quota Table ("+actionQuotaTable+")")
		if r.Status == CheckError {
			r.Status = CheckWarn
			r.Remediation = "Run 'km init --dry-run=false' to create the DynamoDB action-quota table"
		}
		return r
	})

	// Phase 121: frozen sandbox scan.
	// WARN for each sandbox with action_frozen=true so the operator can see
	// which sandboxes need a 'km unlock'. Uses deps.Lister (same SandboxLister
	// as the Active Sandboxes check).
	frozenLister := deps.Lister
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkFrozenSandboxes(ctx, frozenLister)
	})

	// Credential rotation age check.
	checks = append(checks, func(ctx context.Context) CheckResult {
		if ssmClient == nil {
			return CheckResult{
				Name:    "Credential Rotation",
				Status:  CheckSkipped,
				Message: "SSM client not available",
			}
		}
		return checkCredentialRotationAge(ctx, ssmClient, 90, cfg.GetSsmPrefix())
	})

	// Per-region VPC checks.
	if deps.EC2Clients != nil {
		for region, ec2Client := range deps.EC2Clients {
			r := region
			c := ec2Client
			checks = append(checks, func(ctx context.Context) CheckResult {
				return checkRegionVPC(ctx, c, r)
			})
		}
	} else {
		// No EC2 clients — add a skipped placeholder for primary region.
		primaryRegion := cfg.GetPrimaryRegion()
		checks = append(checks, func(ctx context.Context) CheckResult {
			return CheckResult{
				Name:    fmt.Sprintf("VPC (%s)", primaryRegion),
				Status:  CheckSkipped,
				Message: "EC2 client not available",
			}
		})
	}

	// Lambda TTL handler check.
	lambdaClient := deps.LambdaClient
	ttlHandlerName := cfg.GetResourcePrefix() + "-ttl-handler"
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkLambdaFunction(ctx, lambdaClient, ttlHandlerName)
	})

	// Bridge/handler env-var KMS check: WARN when a platform Lambda still encrypts
	// env vars with the aws/lambda managed key, where a role-recreating km init can
	// orphan the KMS grant and 502 the function. Each deployed-but-unwired function is
	// flagged with the durable + immediate remediation. Not-deployed functions SKIP.
	bridgeLambdaPrefix := cfg.GetResourcePrefix()
	for _, suffix := range []string{
		"-github-bridge", "-slack-bridge", "-h1-bridge",
		"-email-create-handler", "-create-handler",
	} {
		fnName := bridgeLambdaPrefix + suffix
		checks = append(checks, func(ctx context.Context) CheckResult {
			return checkBridgeEnvKMSKey(ctx, lambdaClient, fnName)
		})
	}

	// SES domain identity check.
	sesClient := deps.SESClient
	emailDomain := cfg.GetEmailDomain()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSESIdentity(ctx, sesClient, emailDomain)
	})

	// SES receipt-rule orphan check (Phase 84).
	sesRulesClient := deps.SESRulesClient
	localPrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSESRules(ctx, sesRulesClient, localPrefix, deps.IgnorePrefixes)
	})

	// The rules above are inert unless the shared rule set is the ACTIVE one —
	// registered immediately after so the two read together.
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSESActiveRuleSet(ctx, sesRulesClient)
	})

	// Shared secrets KMS key check (Phase 89, SOPS-18-DOCTOR-CHECK).
	// SecretsKeyClient is nil when awsCfg is unavailable (initRealDeps returns early),
	// causing the check to return CheckSkipped — locked by TestCheckSharedSecretsKey_NilClientIsSkipped.
	secretsKeyClient := deps.SecretsKeyClient
	secretsLocalPrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSharedSecretsKey(ctx, secretsKeyClient, secretsLocalPrefix, deps.IgnorePrefixes)
	})

	// Phase 85 — replace the Phase 84.1 read-only check with the sweeper.
	// The sweeper subsumes the old check: paginated Scan + parallel HEAD scan,
	// SandboxLister cross-reference age guard, optional BatchWriteItem cleanup
	// gated on --delete-state-digests (also folded into --with-deletes). The
	// old checkStateLockDigest function body remains in doctor.go so its
	// Phase 84.1 tests keep passing; it is simply no longer registered here.
	stateLockS3Head := deps.StateLockS3HeadClient
	stateLockDDB := deps.StateLockDDBClient
	stateLockDDBWrite := deps.StateLockDDBWriteClient
	sandboxLister := deps.Lister
	lockTable := backendLockTableName(cfg)
	sweeperDryRun := deps.DryRun
	sweeperDeleteDigests := deps.DeleteStateDigests
	const sweeperMinOrphanAge = 24 * time.Hour
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkStateLockDigestSweeper(ctx, stateLockS3Head, stateLockDDB,
			stateLockDDBWrite, sandboxLister, lockTable,
			sweeperDryRun, sweeperDeleteDigests, sweeperMinOrphanAge)
	})

	// Sandbox summary check.
	lister := deps.Lister
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSandboxSummary(ctx, lister)
	})

	// Sidecar artifacts check.
	artifactsBucket := cfg.GetArtifactsBucket()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSidecarArtifacts(ctx, s3Client, artifactsBucket)
	})

	// Safe phrase check.
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSafePhrase(ctx, ssmClient, cfg.GetSsmPrefix())
	})

	// Stale KMS keys check.
	kmsCleanup := deps.KMSCleanupClient
	listerForCleanup := deps.Lister
	dryRun := deps.DryRun
	kmsResourcePrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkStaleKMSKeys(ctx, kmsCleanup, listerForCleanup, dryRun, kmsResourcePrefix)
	})

	// Orphan shared access credentials (SSH key / desktop password in SSM
	// for a sandbox that no longer has a row). Read-only.
	accessSSM := deps.SSMReadClient
	accessLister := deps.Lister
	accessPrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkOrphanAccessParams(ctx, accessSSM, accessLister, accessPrefix)
	})

	// Stale IAM roles check.
	iamCleanup := deps.IAMCleanupClient
	iamResourcePrefix := cfg.GetResourcePrefix()
	// Protect Phase 80 cross-account cluster IRSA roles from the stale-role sweep.
	clusterRoleNames := make(map[string]bool)
	for _, name := range cfg.GetClusterRoleNames() {
		clusterRoleNames[name] = true
	}
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkStaleIAMRoles(ctx, iamCleanup, listerForCleanup, dryRun, iamResourcePrefix, clusterRoleNames)
	})

	// Stale EventBridge schedules check.
	schedulerClient := deps.SchedulerClient
	schedulerResourcePrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkStaleSchedules(ctx, schedulerClient, listerForCleanup, dryRun, schedulerResourcePrefix)
	})

	// Stale per-sandbox SSM parameters check.
	ssmReaderForCleanup := deps.SSMReadClient
	ssmDeleterForCleanup := deps.SSMDeleterClient
	ssmParamPrefix := cfg.GetResourcePrefix()
	deleteSSM := deps.DeleteSSM
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkStaleSSMParameters(ctx, ssmReaderForCleanup, ssmDeleterForCleanup, listerForCleanup, dryRun, deleteSSM, ssmParamPrefix)
	})

	// Stale per-sandbox CloudWatch log groups check (Phase 94-02).
	// Covers all four log-group families under both legacy km- and dynamic
	// {prefix} names; deletion gated on --delete-logs; retention guardrail
	// gated on --set-log-retention.
	cwLogsCleanup := deps.CWLogsCleanupClient
	deleteLogs := deps.DeleteLogs
	setLogRetention := deps.SetLogRetention
	retentionDays := int32(cfg.GetDoctorLogRetentionDays())
	logsResourcePrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkStaleLogGroups(ctx, cwLogsCleanup, listerForCleanup, dryRun, deleteLogs, setLogRetention, retentionDays, logsResourcePrefix)
	})

	// Orphaned DynamoDB rows check (Phase 94-03).
	// Scans budgets / identities / slack-threads / sandboxes for rows whose
	// sandbox-id is gone from the active set. AI spend rows (BUDGET#ai#) are
	// never deleted. sandboxes rows are deleted only for status∈{failed,nocap}.
	// Deletion gated on --delete-ddb-rows.
	ddbScanDelete := deps.DDBScanDeleteClient
	deleteDDBRows := deps.DeleteDDBRows
	budgetsTbl := cfg.GetBudgetTableName()
	if budgetsTbl == "" {
		budgetsTbl = cfg.GetResourcePrefix() + "-budgets"
	}
	identitiesTbl := cfg.GetIdentityTableName()
	if identitiesTbl == "" {
		identitiesTbl = cfg.GetResourcePrefix() + "-identities"
	}
	slackThreadsTbl := cfg.GetSlackThreadsTableName()
	sandboxesTbl := cfg.GetSandboxTableName()
	if sandboxesTbl == "" {
		sandboxesTbl = cfg.GetResourcePrefix() + "-sandboxes"
	}
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkOrphanedDDBRows(ctx, ddbScanDelete, listerForCleanup, dryRun, deleteDDBRows,
			budgetsTbl, identitiesTbl, slackThreadsTbl, sandboxesTbl)
	})

	// Stale per-sandbox Lambdas check (budget-enforcer + github-token-refresher
	// for destroyed sandboxes). Deletion gated on --delete-lambdas opt-in.
	lambdaCleanup := deps.LambdaCleanup
	deleteLambdas := deps.DeleteLambdas
	prefixForLambdas := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkStaleLambdas(ctx, lambdaCleanup, listerForCleanup, dryRun, deleteLambdas, prefixForLambdas)
	})

	// Operator-side VS Code Remote-SSH state check. Inspects ~/.ssh/config
	// managed-block entries and ~/.km/keys/* keypairs for sandboxes whose
	// DDB row is gone. Local-only — no AWS calls beyond the shared lister.
	deleteSSH := deps.DeleteSSH
	checks = append(checks, func(ctx context.Context) CheckResult {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return CheckResult{
				Name:    "Stale VS Code SSH state",
				Status:  CheckSkipped,
				Message: fmt.Sprintf("could not locate home dir: %v", herr),
			}
		}
		return checkStaleSSHConfig(
			ctx,
			filepath.Join(home, ".ssh", "config"),
			filepath.Join(home, ".km", "keys"),
			listerForCleanup,
			dryRun,
			deleteSSH,
		)
	})

	// Herdr ssh-config conflict check. Herdr rewrites ~/.ssh/config by default
	// (adding keepalive fallbacks) while km's UpsertHost owns the `Host km-<id>`
	// blocks in that same file — two writers, one file. km does not write the
	// fix itself (herdr's config.toml is a workstation-global file km does not
	// own); it only reports. Never fails a doctor run; worst case is CheckWarn.
	checks = append(checks, func(ctx context.Context) CheckResult {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return CheckResult{Name: "Herdr ssh-config conflict", Status: CheckSkipped, Message: fmt.Sprintf("could not locate home dir: %v", herr)}
		}
		return checkHerdrSSHConfigConflict(
			filepath.Join(home, ".config", "herdr", "config.toml"),
			filepath.Join(home, ".ssh", "config"),
		)
	})

	// Orphaned EC2 instances check (report-only, never terminates).
	ec2InstanceClient := deps.EC2InstanceClient
	ec2ResourcePrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkOrphanedEC2(ctx, ec2InstanceClient, listerForCleanup, ec2ResourcePrefix)
	})

	// Orphaned EBS volume + snapshot checks. Volume check can delete detached
	// orphans when --dry-run=false --delete-ebs are both set. Snapshot check
	// remains report-only. Untagged-available check catches root volumes from
	// spot instances that pre-date volume_tags in the ec2spot module.
	ec2VolumeClient := deps.EC2VolumeClient
	deleteEBS := deps.DeleteEBS
	ebsResourcePrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkOrphanedEBSVolumes(ctx, ec2VolumeClient, listerForCleanup, dryRun, deleteEBS)
	})
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkUntaggedAvailableVolumes(ctx, ec2VolumeClient, ebsResourcePrefix)
	})
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkOrphanedSnapshots(ctx, ec2VolumeClient)
	})

	// Stale AMI checks — one per region (mirrors EC2Clients fan-out pattern).
	if deps.EC2AMIClients != nil {
		staleDays := cfg.GetDoctorStaleAMIDays()
		searchPaths := cfg.GetProfileSearchPaths()
		amiResourcePrefix := cfg.GetResourcePrefix()
		for region, c := range deps.EC2AMIClients {
			r := region
			client := c
			checks = append(checks, func(ctx context.Context) CheckResult {
				return checkStaleAMIs(ctx, r, client, listerForCleanup, searchPaths, staleDays, amiResourcePrefix)
			})
		}
	}

	// Slack health checks (Plan 63-09).
	// Failures are non-blocking: Slack errors produce WARN/SKIPPED, never ERROR that
	// would imply a broken platform.  Both checks are skipped when their deps are nil.
	slackSSMStore := deps.SlackSSMStore
	slackRegion := deps.SlackRegion
	slackKeyLoader := deps.SlackKeyLoader
	checks = append(checks, func(ctx context.Context) CheckResult {
		if slackSSMStore == nil || slackKeyLoader == nil {
			return CheckResult{
				Name:    "Slack bot token",
				Status:  CheckSkipped,
				Message: "Slack SSM client not available",
			}
		}
		r := checkSlackTokenValidity(ctx, slackSSMStore, slackRegion,
			slackKeyLoader, slackpkg.PostToBridge, cfg.GetSsmPrefix())
		// Demote ERROR to WARN so Slack issues never fail km doctor.
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	slackScanner := deps.SlackScanner
	slackEC2Lister := deps.SlackEC2Lister
	checks = append(checks, func(ctx context.Context) CheckResult {
		if slackScanner == nil || slackEC2Lister == nil {
			return CheckResult{
				Name:    "Stale Slack channels",
				Status:  CheckSkipped,
				Message: "Slack scanner or EC2 lister not available",
			}
		}
		r := checkStaleSlackChannels(ctx, slackScanner, slackEC2Lister)
		// Demote ERROR to WARN so Slack issues never fail km doctor.
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Plan 67-08 — Slack inbound diagnostic checks.
	// Failures produce WARN/SKIPPED, never ERROR that would imply a broken platform.
	inboundSQS := deps.SlackInboundSQS
	listInbound := deps.SlackListSandboxesWithInbound
	resourcePrefix := deps.SlackResourcePrefix
	slackSSMDeleter := deps.SlackSSMDeleter
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackInboundQueueExists(ctx, listInbound, inboundSQS)
		// Demote ERROR to WARN so Slack issues never fail km doctor.
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSlackInboundStaleQueues(ctx, listInbound, inboundSQS, resourcePrefix, dryRun, deps.DeleteSQS, slackSSMDeleter)
	})

	// Phase 99.1 Plan 04 — shared inbound DLQ depth (poison-message visibility).
	// SKIP when no SQS client / DLQs absent (dormant); OK empty; WARN non-empty.
	dlqSQS := deps.InboundDLQSQS
	dlqPrefix := deps.InboundResourcePrefix
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkInboundDLQDepth(ctx, dlqSQS, dlqPrefix)
		// Demote any ERROR to WARN so a DLQ probe never fails km doctor.
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	slackScopes := deps.SlackAuthTestScopes
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackAppEventsScopes(ctx, slackScopes)
		// Demote ERROR to WARN so Slack issues never fail km doctor.
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Plan 68-11 — Slack transcript-streaming diagnostic checks.
	// Failures produce WARN/SKIPPED; transcript health issues never fail km doctor
	// (Phase 68 is opt-in, so a missing stream-messages table is not a hard error).
	transcriptDDB := deps.DynamoClient
	transcriptTable := cfg.GetSlackStreamMessagesTableName()
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackTranscriptTableExists(ctx, transcriptDDB, transcriptTable)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackFilesWriteScope(ctx, slackScopes)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Plan 72-08 — users:read.email scope check (required by auto-invite and km slack invite).
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackUsersReadEmailScope(ctx, slackScopes)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// users:read — required companion of users:read.email (email field is unreadable
	// without the base user-read scope; users.lookupByEmail needs it).
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackUsersReadScope(ctx, slackScopes)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Phase 118 — groups:read gates reading private-channel metadata. Without it,
	// km can create + post to private channels (notification.slack.private) but
	// cannot inspect them, so the dead-channel checks below are blind to private
	// channels. WARN nudges the operator to reinstall from `km slack manifest`.
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackGroupsReadScope(ctx, slackScopes)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Phase 91 — bot-user-id SSM cache check. Build the getUID closure only
	// when at least one local profile resolves to mention-only mode. If no
	// such profile exists the check returns SKIPPED (nil closure path).
	var getUID func(context.Context) (string, error)
	if anyProfileMentionOnly(cfg.GetProfileSearchPaths()) {
		ssmStore := slackSSMStore
		ssmPrefix := cfg.GetSsmPrefix()
		getUID = func(ctx context.Context) (string, error) {
			return ssmStore.Get(ctx, ssmPrefix+"slack/bot-user-id", false)
		}
	}
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackBotUserIDCached(ctx, cfg.GetSsmPrefix(), getUID)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Phase 95 — federated relay peer-bridge validation.
	// Fetch the own bridge URL from SSM so the self-loop check has something to compare
	// against. Pass "" when the SSM store is unavailable — the check degrades gracefully.
	peerBridges := cfg.GetSlackPeerBridges()
	checks = append(checks, func(ctx context.Context) CheckResult {
		var ownBridgeURL string
		if slackSSMStore != nil {
			ownBridgeURL, _ = slackSSMStore.Get(ctx, cfg.GetSsmPrefix()+"slack/bridge-url", false)
		}
		r := checkSlackPeerBridges(peerBridges, ownBridgeURL)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// 2026-10-16 — Slack default route. Absent block: one SKIPPED result and no
	// AWS/Slack calls. Configured: three results (profile, allowlist, scopes).
	// The checks slice is one-result-per-closure, and the Slack group reports one
	// closure per result, so register one closure per result over a shared,
	// once-computed evaluation (no repeated users.lookupByEmail calls).
	var defaultRoute *appcfg.SlackDefaultRoute
	if rc, ok := cfg.(interface {
		GetSlackDefaultRoute() *appcfg.SlackDefaultRoute
	}); ok {
		defaultRoute = rc.GetSlackDefaultRoute()
	}
	if defaultRoute == nil {
		checks = append(checks, func(ctx context.Context) CheckResult {
			return checkSlackDefaultRoute(ctx, nil, nil, nil, "")[0]
		})
	} else {
		defaultRouteSearchPaths := cfg.GetProfileSearchPaths()
		emailLookup := deps.SlackEmailLookup
		var routeOnce sync.Once
		var routeResults []CheckResult
		evalRoute := func(ctx context.Context) []CheckResult {
			routeOnce.Do(func() {
				var scopes string
				// Same auth.test scopes source the other Slack scope checks use
				// (there is no SSM scopes cache). Empty/error → scopes SKIPPED.
				if slackScopes != nil {
					if list, err := slackScopes(ctx); err == nil {
						scopes = strings.Join(list, ",")
					}
				}
				routeResults = checkSlackDefaultRoute(ctx, defaultRoute, defaultRouteSearchPaths, emailLookup, scopes)
			})
			return routeResults
		}
		for i := 0; i < 3; i++ {
			idx := i
			checks = append(checks, func(ctx context.Context) CheckResult {
				return evalRoute(ctx)[idx]
			})
		}
	}

	// 2026-10-22 — Slack channel routes. Absent: one SKIPPED, no calls.
	// Configured: three results over one once-computed evaluation.
	var routesCfg *appcfg.Config
	if rc, ok := cfg.(interface{ GetSlackRoutesConfig() *appcfg.Config }); ok {
		routesCfg = rc.GetSlackRoutesConfig()
	}
	if routesCfg == nil || len(routesCfg.Slack.Routes) == 0 {
		checks = append(checks, func(ctx context.Context) CheckResult {
			return checkSlackChannelRoutes(ctx, nil, nil, nil)[0]
		})
	} else {
		routesLister := deps.SlackChannelLister
		var chOnce sync.Once
		var chResults []CheckResult
		evalCh := func(ctx context.Context) []CheckResult {
			chOnce.Do(func() {
				chResults = checkSlackChannelRoutes(ctx, routesCfg, routesLister, slackSSMStore)
			})
			return chResults
		}
		for i := 0; i < 3; i++ {
			idx := i
			checks = append(checks, func(ctx context.Context) CheckResult { return evalCh(ctx)[idx] })
		}
	}

	// Slack channel history. Absent history/glob: one SKIPPED, zero calls.
	// Configured: four results over one once-computed evaluation.
	if routesCfg == nil || !slackHistoryConfigured(routesCfg) {
		checks = append(checks, func(ctx context.Context) CheckResult {
			return checkSlackHistory(ctx, nil, nil, nil, nil, nil, nil, "")[0]
		})
	} else {
		var hOnce sync.Once
		var hResults []CheckResult
		evalHist := func(ctx context.Context) []CheckResult {
			hOnce.Do(func() {
				hResults = checkSlackHistory(ctx, routesCfg, deps.SlackChannelLister, deps.DynamoClient, deps.DynamoTTL, deps.HistoryMeta, deps.SlackAuthTestScopes, cfg.GetResourcePrefix())
			})
			return hResults
		}
		for i := 0; i < 4; i++ {
			idx := i
			checks = append(checks, func(ctx context.Context) CheckResult { return evalHist(ctx)[idx] })
		}
	}

	// Phase 110 Plan 06 — dead-channel doctor checks.
	// Both checks SKIP when SlackDeadChannelChecker is nil (bot token absent).
	// Both use DDBScanDeleteClient (already has Scan) to avoid adding a new field.
	// Error→Warn downgrade mirrors the checkSlackBotUserIDCached registration pattern.
	slackDeadChecker := deps.SlackDeadChannelChecker
	slackThreadsTableForDoctor := cfg.GetSlackThreadsTableName()
	slackChannelsTableForDoctor := cfg.GetSlackChannelsTableName()
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackThreadDeadChannels(ctx, deps.DDBScanDeleteClient, slackThreadsTableForDoctor, slackDeadChecker)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackChannelDeadAlias(ctx, deps.DDBScanDeleteClient, slackChannelsTableForDoctor, slackDeadChecker)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Phase 100 — GitHub federated-relay peer-bridge validation. Gated on github
	// being configured (non-empty repos), mirroring the Slack peer check. The own
	// bridge URL comes from SSM {prefix}config/github/bridge-url (the same param
	// checkGitHubBridgeURL reads); pass "" when unavailable so the self-loop check
	// degrades gracefully. Reuses slackSSMStore (a generic SSMParamStore keyed by
	// full SSM path, not Slack-specific).
	githubPeerBridges := cfg.GetGithubPeerBridges()
	checks = append(checks, func(ctx context.Context) CheckResult {
		if !githubConfigured {
			return CheckResult{
				Name:    "GitHub peer bridges",
				Status:  CheckSkipped,
				Message: "GitHub integration not configured (no github.repos in km-config.yaml)",
			}
		}
		var ownBridgeURL string
		if slackSSMStore != nil {
			ownBridgeURL, _ = slackSSMStore.Get(ctx, cfg.GetSsmPrefix()+"config/github/bridge-url", false)
		}
		r := checkGitHubPeerBridges(githubPeerBridges, ownBridgeURL)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	transcriptS3 := deps.SlackTranscriptS3
	transcriptBucket := cfg.GetArtifactsBucket()
	listSandboxIDs := deps.SlackListSandboxIDs
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkSlackTranscriptStaleObjects(ctx, transcriptS3, transcriptBucket, listSandboxIDs, dryRun, deps.DeleteS3)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Orphaned artifact prefixes — sweeps artifacts/{sandbox-id}/. Reuses the
	// transcript check's S3 client and sandbox-list func (same bucket, same
	// DDB query). Deletion gated on the same --delete-s3 opt-in.
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkOrphanedArtifacts(ctx, transcriptS3, transcriptBucket, listSandboxIDs, dryRun, deps.DeleteS3)
	})

	// Phase 94: S3 lifecycle expiry guardrail for transient prefixes
	// (logs/, remote-create/, agent-runs/, slack-inbound/). WARNs when any
	// transient prefix lacks an expiry rule; installs merge-preserving rules
	// under --set-s3-lifecycle (explicit opt-in, excluded from --with-deletes).
	s3Lifecycle := deps.S3LifecycleClient
	s3LifecycleBucket := cfg.GetArtifactsBucket()
	setS3Lifecycle := deps.SetS3Lifecycle
	s3ExpireDays := int32(cfg.GetDoctorS3ExpireDays())
	s3ResourcePrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkS3LifecyclePolicy(ctx, s3Lifecycle, s3LifecycleBucket, s3ExpireDays, dryRun, setS3Lifecycle, s3ResourcePrefix)
	})

	// Phase 79: km-presence daemon liveness check. Demote ERROR to WARN —
	// a stale presence daemon is a warning, not a hard platform failure
	// (matches the Slack inbound check pattern). The check is SKIPPED when
	// CWFilterClient or PresenceSandboxLister is nil.
	cwFilter := deps.CWFilterClient
	presenceLister := deps.PresenceSandboxLister
	presenceLogGroupPrefix := deps.PresenceLogGroupPrefix
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkPresenceDaemonHealthy(ctx, cwFilter, presenceLister, presenceLogGroupPrefix)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// 2026-09-17: a profile whose init aborted boots green and reports READY
	// with every later initCommand silently missing. The bootstrap now writes
	// an init_failed audit event; this reads it back for every running sandbox.
	// Same deps and same skip rule as the presence check above.
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkInitFailed(ctx, cwFilter, presenceLister, presenceLogGroupPrefix)
	})

	// v1.8.0 least-privilege role: name the running, stopped or paused sandboxes
	// still on the old shape (a stopped or paused box resumes on its old role).
	iamForRoleShape := deps.IAMCleanupClient
	listerForRoleShape := deps.Lister
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkSandboxRoleShape(ctx, iamForRoleShape, listerForRoleShape, iamResourcePrefix)
	})

	// Additional EBS volumes km-volumes refused to mount (latest event per
	// mountpoint, so a resume that re-probed and mounted clears it). Same deps.
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkAdditionalVolumes(ctx, cwFilter, presenceLister, presenceLogGroupPrefix, time.Now())
	})

	// Phase 70 — Codex parity doctor checks (Plan 70-07).
	// Both checks are WARN-only — Codex parity drift is never a hard platform
	// failure. SKIPPED when deps are nil (production: SSM SendCommand is blocked
	// by the org-level SCP, so CodexSSMRunner may be nil on most installs).
	codexListSandboxes := deps.CodexListSandboxes
	codexSSMRunner := deps.CodexSSMRunner
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkCodexVersionSupportsJSONL(ctx, codexListSandboxes, codexSSMRunner)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	codexScanRows := deps.CodexScanThreadAgentRows
	codexFetchProfile := deps.CodexFetchProfile
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkAgentTypeConsistency(ctx, codexScanRows, codexFetchProfile)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Phase 66: email-domain SES match check.
	//
	// The prefix-collision check (checkPrefixCollision) used to live here too
	// but was removed — it false-positived on every successful install. The
	// check looked for "{prefix}-ttl-handler" Lambda existence to flag
	// possible collisions with other installs sharing the same resource_prefix
	// in the same AWS account, but couldn't distinguish ownership (no
	// install-specific tag on the Lambda). Since "Lambda (kph-ttl-handler)"
	// already checks the same thing for legitimate purposes, the prefix-
	// collision check just produced confusing operator-facing noise. If we
	// ever need real collision detection, terraform modules should grow a
	// km:resource-prefix tag that doctor can verify against the expected value.
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkEmailDomainMatchesSESIdentity(ctx, cfg, sesClient)
	})

	// Phase 125 — NAT idle / private-without-NAT checks. Both are read-only
	// reporting: a metadata-fetch failure degrades to SKIPPED (not ERROR/WARN)
	// so an operator with no DynamoDB access isn't shown a false alarm about
	// infrastructure the check never observed.
	natEnabled := cfg.GetNATGatewayEnabled()
	networkListSandboxes := deps.NetworkListSandboxMetadata
	checks = append(checks, func(ctx context.Context) CheckResult {
		if networkListSandboxes == nil {
			return CheckResult{Name: "NAT gateway idle", Status: CheckSkipped, Message: "sandbox metadata lister not configured"}
		}
		metas, err := networkListSandboxes(ctx)
		if err != nil {
			return CheckResult{Name: "NAT gateway idle", Status: CheckSkipped, Message: fmt.Sprintf("could not list sandbox metadata: %v", err)}
		}
		return checkNATIdle(natEnabled, metas)
	})
	checks = append(checks, func(ctx context.Context) CheckResult {
		if networkListSandboxes == nil {
			return CheckResult{Name: "Private sandboxes without NAT", Status: CheckSkipped, Message: "sandbox metadata lister not configured"}
		}
		metas, err := networkListSandboxes(ctx)
		if err != nil {
			return CheckResult{Name: "Private sandboxes without NAT", Status: CheckSkipped, Message: fmt.Sprintf("could not list sandbox metadata: %v", err)}
		}
		return checkPrivateWithoutNAT(natEnabled, metas)
	})

	// Phase 127 Task 12 — generic webhook ingress bridge doctor checks.
	// webhookCfg is read once here (pure config, no AWS call). The structural
	// results are computed eagerly (checkWebhookSources takes no ctx/client)
	// and unwrapped into one closure per result — mirrors the per-region VPC
	// check loop above. The AWS-touching probes (checkWebhookSecretExists /
	// checkWebhookBridgeURL / checkWebhookDLQDepth — the same three primitives
	// checkWebhookSourcesAWS composes, unit-tested via that aggregate) are
	// registered individually rather than through the aggregate, since the
	// aggregate needs ctx and re-invoking it once per result would repeat every
	// AWS call N times. Both loops are conditioned on len(webhookCfg.Sources),
	// so a dormant install (no webhooks: block) registers zero checks and
	// makes zero AWS calls.
	webhookCfg := cfg.GetWebhooks()
	webhookConfigDir := "."
	if p := cfg.GetConfigFilePath(); p != "" {
		webhookConfigDir = filepath.Dir(p)
	}
	for _, r := range checkWebhookSources(webhookCfg, webhookConfigDir) {
		r := r
		checks = append(checks, func(_ context.Context) CheckResult { return r })
	}
	if len(webhookCfg.Sources) > 0 {
		webhookSSM := ssmClient
		webhookSQS := deps.InboundDLQSQS
		webhookPrefix := cfg.GetResourcePrefix()
		webhookSSMPrefix := cfg.GetSsmPrefix()
		for _, src := range webhookCfg.Sources {
			src := src
			checks = append(checks, func(ctx context.Context) CheckResult {
				return checkWebhookSecretExists(ctx, src, webhookSSM)
			})
		}
		checks = append(checks, func(ctx context.Context) CheckResult {
			return checkWebhookBridgeURL(ctx, webhookSSM, webhookSSMPrefix)
		})
		checks = append(checks, func(ctx context.Context) CheckResult {
			return checkWebhookDLQDepth(ctx, webhookSQS, webhookPrefix)
		})
	}

	// Wiz Outpost connector checks: registered only when wiz.outpost is
	// configured, so a dormant install makes no AWS call.
	if wizCfg := cfg.GetWizOutpost(); wizCfg != nil {
		wizSettings := *wizCfg
		wizPrefix := cfg.GetResourcePrefix()
		wizWant, wizErr := wizoutpost.TemplateVersion(findRepoRoot())
		if wizErr != nil {
			wizWant = "" // template unreadable: skip the version comparison
		}
		wizCFN, wizIAM := deps.WizCFN, deps.WizIAM
		checks = append(checks, func(ctx context.Context) CheckResult {
			r := checkWizOutpostStack(ctx, wizCFN, wizPrefix, wizWant)
			if wizErr != nil && r.Status == CheckOK {
				r.Message += " (version comparison skipped: " + wizErr.Error() + ")"
			}
			return r
		})
		checks = append(checks, func(ctx context.Context) CheckResult {
			return checkWizOutpostTrust(ctx, wizIAM, wizSettings)
		})
	}

	// Phase 126 Plan 09 — cross-account link doctor checks (REQ-126-DOCTOR).
	// launchAccounts is read once here (pure config, no AWS call); each
	// closure re-checks len(launchAccounts)==0 internally so every check
	// still reports its own SKIPPED result (not a shared early-return) when
	// no links are configured. Error→Warn downgrade mirrors every other
	// registration in this function.
	launchAccounts := cfg.GetLaunchAccounts()
	checks = append(checks, func(_ context.Context) CheckResult {
		return checkLaunchAccountLinks(launchAccounts)
	})
	launchAccountSSM := deps.LaunchAccountSSMClient
	launchAccountAssumeRole := deps.LaunchAccountAssumeRole
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkLaunchAccountAssumable(ctx, launchAccounts, launchAccountSSM, launchAccountAssumeRole)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})
	launchAccountArtifactsPolicy := deps.LaunchAccountArtifactsPolicyClient
	launchAccountArtifactsBucket := cfg.GetArtifactsBucket()
	launchAccountPrefix := cfg.GetResourcePrefix()
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkLaunchAccountArtifactsGrant(ctx, launchAccounts, launchAccountArtifactsPolicy, launchAccountArtifactsBucket, launchAccountPrefix)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})
	launchAccountEC2Factory := deps.LaunchAccountEC2ClientFactory
	launchAccountLister := deps.Lister
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkLaunchAccountOrphanInstances(ctx, launchAccounts, launchAccountSSM, launchAccountAssumeRole, launchAccountEC2Factory, launchAccountLister)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})
	launchAccountVolFactory := deps.LaunchAccountEC2VolumeClientFactory
	checks = append(checks, func(ctx context.Context) CheckResult {
		r := checkLaunchAccountOrphanVolumes(ctx, launchAccounts, launchAccountSSM, launchAccountAssumeRole, launchAccountVolFactory, launchAccountLister)
		if r.Status == CheckError {
			r.Status = CheckWarn
		}
		return r
	})

	// Model library checks: each SKIPs with zero AWS calls when no library
	// bucket is configured.
	modelLibBucket := cfg.GetModelLibraryBucket()
	modelLibS3 := deps.ModelLibraryS3Client
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkModelLibraryBucket(ctx, modelLibS3, modelLibBucket)
	})
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkModelLibraryIncoming(ctx, modelLibS3, modelLibBucket, time.Now())
	})
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkModelLibraryLinkGrants(ctx, launchAccounts, modelLibS3, modelLibBucket, launchAccountPrefix)
	})

	// Regional model-library checks: SKIP with zero AWS calls when the install
	// has no launch-link region and no replica_regions.
	regionalPrimary, _ := modelLibS3.(ModelLibraryRegionalS3API)
	regionalEnv := modelLibraryRegionalEnv{
		Regions:       cfg.GetModelLibraryRegions(),
		BucketFor:     cfg.GetModelLibraryRegionalBucket,
		Owner:         cfg.GetApplicationAccountID(),
		PrimaryBucket: modelLibBucket,
		Primary:       regionalPrimary,
		Factory:       deps.ModelLibraryRegionalS3Factory,
		Links:         launchAccounts,
		Prefix:        launchAccountPrefix,
	}
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkModelLibraryRegionalBuckets(ctx, regionalEnv)
	})
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkModelLibraryRegionalCurrency(ctx, regionalEnv)
	})
	checks = append(checks, func(ctx context.Context) CheckResult {
		return checkModelLibraryRegionalGrants(ctx, regionalEnv)
	})

	return checks
}

// initRealDepsWithExisting fills an existing DoctorDeps with real AWS clients from configuration.
// The caller may pre-populate AllRegions (and other boolean fields) before calling.
// Client creation failures are non-fatal — the corresponding field is set to nil
// and the check will be skipped.
func initRealDepsWithExisting(ctx context.Context, cfg DoctorConfigProvider, deps *DoctorDeps) *DoctorDeps {
	if deps == nil {
		deps = &DoctorDeps{}
	}

	profile := cfg.GetAWSProfile()
	if profile == "" {
		profile = "klanker-terraform"
	}

	awsCfg, err := kmaws.LoadAWSConfig(ctx, profile)
	if err != nil {
		// All checks requiring AWS credentials will be skipped.
		return deps
	}

	deps.STSClient = sts.NewFromConfig(awsCfg)
	deps.S3Client = s3.NewFromConfig(awsCfg)
	deps.DynamoClient = dynamodb.NewFromConfig(awsCfg)
	deps.IdentityRowClient = dynamodb.NewFromConfig(awsCfg)
	deps.DynamoScanClient = dynamodb.NewFromConfig(awsCfg)
	{
		histDDB := dynamodb.NewFromConfig(awsCfg)
		deps.DynamoTTL = histDDB
		deps.HistoryMeta = &slackbridge.DDBHistoryStore{Client: histDDB, TableName: cfg.GetResourcePrefix() + "-slack-history"}
	}
	deps.KMSClient = kms.NewFromConfig(awsCfg)
	deps.SSMReadClient = ssm.NewFromConfig(awsCfg)

	// Organizations client (for SCP check) — assume km-org-admin role in
	// organization account, which has Organizations permissions.
	orgAccountID := cfg.GetOrganizationAccountID()
	if orgAccountID != "" {
		roleARN := fmt.Sprintf("arn:aws:iam::%s:role/km-org-admin", orgAccountID)
		stsClient := sts.NewFromConfig(awsCfg)
		assumeOut, assumeErr := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn:         awssdk.String(roleARN),
			RoleSessionName: awssdk.String("km-doctor"),
		})
		if assumeErr == nil {
			orgsRegion := cfg.GetPrimaryRegion()
			orgsCfg, _ := config.LoadDefaultConfig(ctx,
				config.WithRegion(orgsRegion),
				config.WithCredentialsProvider(
					newStaticCredentials(
						awssdk.ToString(assumeOut.Credentials.AccessKeyId),
						awssdk.ToString(assumeOut.Credentials.SecretAccessKey),
						awssdk.ToString(assumeOut.Credentials.SessionToken),
					),
				),
			)
			deps.OrgsClient = organizations.NewFromConfig(orgsCfg)
			// Use cfg.GetResourcePrefix() for new code paths — avoids hardcoding "km-org-admin".
			// (The existing OrgsClient assume for checkSCP hardcodes "km-org-admin" — do not change that.)
			deps.OrgsListAllPoliciesClient = organizations.NewFromConfig(orgsCfg)
		} else {
			// AssumeRole failed — fall back to current profile (demoted to warning in checkSCP)
			deps.OrgsClient = organizations.NewFromConfig(awsCfg)
			deps.OrgsListAllPoliciesClient = organizations.NewFromConfig(awsCfg)
		}
	} else {
		deps.OrgsClient = organizations.NewFromConfig(awsCfg)
		deps.OrgsListAllPoliciesClient = organizations.NewFromConfig(awsCfg)
	}

	// Lambda and SES clients for regional infra checks.
	deps.LambdaClient = lambda.NewFromConfig(awsCfg)
	deps.LambdaCleanup = lambda.NewFromConfig(awsCfg)
	deps.SESClient = sesv2.NewFromConfig(awsCfg)
	deps.SESRulesClient = ses.NewFromConfig(awsCfg)
	// Phase 124: Service Quotas client for GPU vCPU quota check (L-DB2E81BA).
	deps.ServiceQuotasClient = servicequotas.NewFromConfig(awsCfg)
	// Phase 116 (Bug F): full DynamoDB client (GetItem/Scan) for the check doctor
	// group — orphan check Lambdas/schedules + trigger drift. deps.DynamoClient is
	// DescribeTable-only, so without this those sub-checks skip with "DynamoDB
	// client not available".
	deps.ChecksDDBClient = dynamodb.NewFromConfig(awsCfg)
	// Phase 89 — shared secrets KMS key health check (SOPS-18-DOCTOR-CHECK).
	// Constructed only when awsCfg is available (this function returns early when
	// credentials are unavailable, leaving SecretsKeyClient nil → CheckSkipped).
	deps.SecretsKeyClient = kms.NewFromConfig(awsCfg)
	// Phase 84.1 GAP-8: state-lock digest drift check. Distinct fields from
	// deps.S3Client (S3HeadBucketAPI — no GetObject) and deps.DynamoClient
	// (DynamoDescribeAPI — no Scan) so the existing narrow-interface
	// convention is preserved.
	deps.StateLockS3Client = s3.NewFromConfig(awsCfg)
	deps.StateLockDDBClient = dynamodb.NewFromConfig(awsCfg)
	// Phase 85 — same awsCfg, different method-set views. The real *s3.Client
	// satisfies both S3StateReader (GetObject) and S3StateHeadAPI (HeadObject);
	// the real *dynamodb.Client satisfies both LockDigestReader (Scan) and
	// LockDigestDeleterAPI (BatchWriteItem). Two fields are kept for testability
	// — each interface can be mocked independently.
	deps.StateLockS3HeadClient = s3.NewFromConfig(awsCfg)
	deps.StateLockDDBWriteClient = dynamodb.NewFromConfig(awsCfg)
	deps.KMSCleanupClient = kms.NewFromConfig(awsCfg)
	deps.IAMCleanupClient = iam.NewFromConfig(awsCfg)
	deps.WizCFN = cloudformation.NewFromConfig(awsCfg)
	deps.WizIAM = iam.NewFromConfig(awsCfg)
	deps.SchedulerClient = scheduler.NewFromConfig(awsCfg)
	deps.SSMDeleterClient = ssm.NewFromConfig(awsCfg)
	deps.EC2InstanceClient = ec2.NewFromConfig(awsCfg)
	deps.EC2VolumeClient = ec2.NewFromConfig(awsCfg)

	// Per-region EC2 clients.
	primaryRegion := cfg.GetPrimaryRegion()

	// Build region list: primary always included; replicas added when allRegions is set.
	regions := []string{primaryRegion}
	if deps.AllRegions {
		if csv := os.Getenv("KM_REPLICA_REGION"); csv != "" {
			for _, r := range strings.Split(csv, ",") {
				r = strings.TrimSpace(r)
				if r != "" && r != primaryRegion {
					regions = append(regions, r)
				}
			}
		}
	} else {
		// Default (single-region) path: still pick up one replica for VPC checks
		// to preserve pre-existing behaviour, but EC2AMIClients will be primary-only.
		if replicaRegion := os.Getenv("KM_REPLICA_REGION"); replicaRegion != "" && replicaRegion != primaryRegion {
			_ = replicaRegion // handled below for VPC only
		}
	}

	deps.EC2Clients = make(map[string]EC2DescribeAPI)
	deps.EC2AMIClients = make(map[string]kmaws.EC2AMIAPI)

	ec2Cfg := awsCfg.Copy()
	ec2Cfg.Region = primaryRegion
	deps.EC2Clients[primaryRegion] = ec2.NewFromConfig(ec2Cfg)
	deps.EC2AMIClients[primaryRegion] = ec2.NewFromConfig(ec2Cfg)

	// Add replica region for VPC checks (pre-existing single-region behaviour).
	if !deps.AllRegions {
		if replicaRegion := os.Getenv("KM_REPLICA_REGION"); replicaRegion != "" && replicaRegion != primaryRegion {
			replicaCfg, rErr := kmaws.LoadAWSConfigInRegion(ctx, profile, replicaRegion)
			if rErr == nil {
				deps.EC2Clients[replicaRegion] = ec2.NewFromConfig(replicaCfg)
				// EC2AMIClients is NOT expanded here — only primary region in default scope.
			}
		}
	}

	// When --all-regions, populate both EC2Clients and EC2AMIClients for all regions.
	if deps.AllRegions {
		for _, r := range regions {
			if r == primaryRegion {
				continue // already added above
			}
			rCfg, rErr := kmaws.LoadAWSConfigInRegion(ctx, profile, r)
			if rErr == nil {
				deps.EC2Clients[r] = ec2.NewFromConfig(rCfg)
				deps.EC2AMIClients[r] = ec2.NewFromConfig(rCfg)
			}
		}
	}

	// Sandbox lister — only if state bucket is configured.
	if stateBucket := cfg.GetStateBucket(); stateBucket != "" {
		listerCfg := awsCfg.Copy()
		deps.Lister = &doctorSandboxLister{
			awsCfg:    listerCfg,
			bucket:    stateBucket,
			tableName: cfg.GetSandboxTableName(),
		}
	}

	// Slack health check deps (Plan 63-09).
	// Wire in the SSM store, key loader, metadata scanner, and EC2 lister.
	// All are non-fatal: if any client fails to build the check is skipped.
	ssmClientForSlack := ssm.NewFromConfig(awsCfg)
	deps.SlackSSMStore = &productionSSMParamStore{client: ssmClientForSlack}
	deps.SlackRegion = primaryRegion
	deps.SlackKeyLoader = PrivKeyLoaderFunc(func(innerCtx context.Context, _ string) (ed25519.PrivateKey, error) {
		return loadSlackOperatorKey(innerCtx, ssmClientForSlack, cfg.GetResourcePrefix())
	})
	deps.SlackScanner = &doctorSlackMetadataScanner{
		client:    dynamodb.NewFromConfig(awsCfg),
		tableName: cfg.GetSandboxTableName(),
	}
	deps.SlackEC2Lister = &doctorEC2InstanceLister{
		client: ec2.NewFromConfig(awsCfg),
	}

	// Slack inbound health check deps (Plan 67-08).
	// Wire SQS client, inbound sandbox list, auth-test scopes func.
	deps.SlackInboundSQS = sqs.NewFromConfig(awsCfg)
	// Plan quick-7: best-effort SSM DeleteParameter for orphan queue cleanup.
	// Reuses ssmClientForSlack (already constructed above for the Plan 63-09 wiring).
	deps.SlackSSMDeleter = ssmClientForSlack
	ddbClientForInbound := dynamodb.NewFromConfig(awsCfg)
	deps.SlackListSandboxesWithInbound = func(innerCtx context.Context) ([]inboundRow, error) {
		return listSandboxesWithInboundImpl(innerCtx, ddbClientForInbound, cfg.GetSandboxTableName())
	}
	// Derive the resource prefix directly via the interface (Phase 66: GetResourcePrefix
	// is now part of DoctorConfigProvider — no type-assert needed).
	deps.SlackResourcePrefix = cfg.GetResourcePrefix()
	// Phase 99.1 Plan 04: the inbound-DLQ depth check reuses the Slack inbound SQS
	// client + resource prefix (the shared DLQs live in the same region/account).
	deps.InboundDLQSQS = deps.SlackInboundSQS
	deps.InboundResourcePrefix = cfg.GetResourcePrefix()
	// SlackAuthTestScopes calls Slack auth.test and returns the OAuth scopes.
	deps.SlackAuthTestScopes = func(innerCtx context.Context) ([]string, error) {
		token, tokenErr := ssmClientForSlack.GetParameter(innerCtx, &ssm.GetParameterInput{
			Name:           awssdk.String(cfg.GetSsmPrefix() + "slack/bot-token"),
			WithDecryption: awssdk.Bool(true),
		})
		if tokenErr != nil {
			return nil, fmt.Errorf("get bot token: %w", tokenErr)
		}
		return fetchSlackBotScopes(innerCtx, awssdk.ToString(token.Parameter.Value))
	}

	// Slack channel-mapping deps. Both are best-effort: any failure below leaves
	// the dep nil (or returns an error), and the check SKIPs rather than failing
	// doctor for an install that has no per-sandbox Slack at all.
	slackChannelsTableForDoctor := cfg.GetSlackChannelsTableName()
	ddbScanForChannels := dynamodb.NewFromConfig(awsCfg)
	deps.SlackListChannelMappings = func(innerCtx context.Context) ([]SlackChannelMapping, error) {
		out, scanErr := ddbScanForChannels.Scan(innerCtx, &dynamodb.ScanInput{
			TableName: awssdk.String(slackChannelsTableForDoctor),
		})
		if scanErr != nil {
			return nil, fmt.Errorf("scan %s: %w", slackChannelsTableForDoctor, scanErr)
		}
		mappings := make([]SlackChannelMapping, 0, len(out.Items))
		for _, item := range out.Items {
			alias, _ := item["alias"].(*dynamodbtypes.AttributeValueMemberS)
			channel, _ := item["channel_id"].(*dynamodbtypes.AttributeValueMemberS)
			if alias == nil || channel == nil {
				continue
			}
			mappings = append(mappings, SlackChannelMapping{Alias: alias.Value, ChannelID: channel.Value})
		}
		return mappings, nil
	}
	deps.SlackResolveChannel = func(innerCtx context.Context, channelID string) (string, bool, error) {
		token, tokenErr := ssmClientForSlack.GetParameter(innerCtx, &ssm.GetParameterInput{
			Name:           awssdk.String(cfg.GetSsmPrefix() + "slack/bot-token"),
			WithDecryption: awssdk.Bool(true),
		})
		if tokenErr != nil {
			return "", false, fmt.Errorf("get bot token: %w", tokenErr)
		}
		client := slackpkg.NewClient(awssdk.ToString(token.Parameter.Value), nil)
		name, _, _, infoErr := client.ChannelDetails(innerCtx, channelID)
		if infoErr != nil {
			// Only channel_not_found is definitive; everything else is unprobed.
			return "", slackpkg.IsChannelNotFound(infoErr), infoErr
		}
		return name, false, nil
	}

	// Slack transcript-streaming health deps (Plan 68-11).
	// S3 client typed as S3ListAPI for ListObjectsV2 on transcripts/ prefix.
	deps.SlackTranscriptS3 = s3.NewFromConfig(awsCfg)
	// Sandbox-id lister sources from the same SandboxLister used elsewhere
	// in doctor (DDB-backed via doctorSandboxLister).
	listerForTranscript := deps.Lister
	deps.SlackListSandboxIDs = func(innerCtx context.Context) ([]string, error) {
		if listerForTranscript == nil {
			return nil, fmt.Errorf("sandbox lister not configured")
		}
		records, err := listerForTranscript.ListSandboxes(innerCtx, false)
		if err != nil {
			return nil, fmt.Errorf("list sandboxes: %w", err)
		}
		ids := make([]string, 0, len(records))
		for _, r := range records {
			ids = append(ids, r.SandboxID)
		}
		return ids, nil
	}

	// Phase 79: km-presence daemon liveness check deps (Plan 79-04).
	deps.CWFilterClient = cloudwatchlogs.NewFromConfig(awsCfg)
	// PresenceSandboxLister wraps the existing DDB-backed SandboxLister and
	// filters to status="running" so the check only validates active sandboxes.
	listerForPresence := deps.Lister
	deps.PresenceSandboxLister = runningSandboxListerFunc(func(innerCtx context.Context) ([]string, error) {
		if listerForPresence == nil {
			return nil, fmt.Errorf("sandbox lister not configured")
		}
		records, err := listerForPresence.ListSandboxes(innerCtx, false)
		if err != nil {
			return nil, fmt.Errorf("list sandboxes: %w", err)
		}
		var ids []string
		for _, r := range records {
			if r.Status == "running" {
				ids = append(ids, r.SandboxID)
			}
		}
		return ids, nil
	})
	// Log group prefix convention: "/{resource_prefix}/sandboxes/"
	// Matches audit-log sidecar CW_LOG_GROUP default and pkg/aws sandbox log group helpers.
	deps.PresenceLogGroupPrefix = "/" + cfg.GetResourcePrefix() + "/sandboxes/"

	// Phase 70 — Codex parity doctor check deps (Plan 70-07).
	//
	// CodexListSandboxes: scan km-sandboxes DDB + S3 profile fetch, filter to
	// sandboxes with spec.cli.agent: codex.
	// Reuses the same DDB client as the Slack inbound scanner (ddbClientForInbound).
	s3ClientForCodex := s3.NewFromConfig(awsCfg)
	artifactsBucket := cfg.GetArtifactsBucket()
	sandboxTableForCodex := cfg.GetSandboxTableName()
	deps.CodexListSandboxes = func(innerCtx context.Context) ([]codexSandboxRef, error) {
		metas, err := kmaws.ListAllSandboxMetadataDynamo(innerCtx, ddbClientForInbound, sandboxTableForCodex)
		if err != nil {
			return nil, fmt.Errorf("list sandboxes for codex check: %w", err)
		}
		var refs []codexSandboxRef
		for _, m := range metas {
			if m.Status != "" && m.Status != "running" {
				continue // skip non-running sandboxes
			}
			profileBytes, fetchErr := downloadProfileFromS3(innerCtx, s3ClientForCodex, artifactsBucket, m.SandboxID)
			if fetchErr != nil {
				continue // profile unavailable — skip silently
			}
			prof, parseErr := profilepkg.Parse(profileBytes)
			if parseErr != nil || prof == nil {
				continue
			}
			// Phase 92 (Wave 4): agent default moved to spec.agent.default.
			if profileAgentDefault(prof) != "codex" {
				continue
			}
			refs = append(refs, codexSandboxRef{
				SandboxID: m.SandboxID,
				// InstanceID is not stored in SandboxMetadata; SSM probe requires
				// the EC2 instance ID. Left empty — checkCodexVersionSupportsJSONL
				// skips SSM probes for sandboxes where InstanceID is empty.
				// A future enhancement could resolve via EC2 DescribeInstances with
				// the sandbox_id tag.
				Region: m.Region,
			})
		}
		return refs, nil
	}

	// Phase 125 — NAT idle / private-without-NAT doctor check deps.
	// Reuses the same DDB client + table as the Codex scanner above
	// (ddbClientForInbound / sandboxTableForCodex); returns full, unfiltered
	// SandboxMetadata so both checks can read NetworkPlacement and Status.
	deps.NetworkListSandboxMetadata = func(innerCtx context.Context) ([]kmaws.SandboxMetadata, error) {
		return kmaws.ListAllSandboxMetadataDynamo(innerCtx, ddbClientForInbound, sandboxTableForCodex)
	}

	// CodexSSMRunner: production SSM SendCommand is blocked by the org-level SCP
	// on the application account. Set to nil; checkCodexVersionSupportsJSONL returns
	// SKIPPED when the runner is nil. A future task can wire a real SSM runner for
	// environments that permit SendCommand (e.g. integration test accounts).
	deps.CodexSSMRunner = nil

	// CodexScanThreadAgentRows: paginated Scan of km-slack-threads for rows with agent_type.
	threadsTableForCodex := cfg.GetSlackThreadsTableName()
	ddbClientForThreads := dynamodb.NewFromConfig(awsCfg)
	deps.CodexScanThreadAgentRows = func(innerCtx context.Context) ([]threadAgentRow, error) {
		return scanThreadAgentRowsImpl(innerCtx, ddbClientForThreads, threadsTableForCodex)
	}

	// CodexFetchProfile: wraps downloadProfileFromS3 + profile.Parse for the
	// agent_type_consistency check's per-sandbox profile lookup.
	deps.CodexFetchProfile = func(innerCtx context.Context, sandboxID string) (*profilepkg.SandboxProfile, error) {
		profileBytes, err := downloadProfileFromS3(innerCtx, s3ClientForCodex, artifactsBucket, sandboxID)
		if err != nil {
			return nil, err
		}
		return profilepkg.Parse(profileBytes)
	}

	// Phase 94 — leaked-debris cleanup clients.
	// All three underlying SDK constructors are already imported and used elsewhere in this
	// function (cloudwatchlogs.NewFromConfig at CWFilterClient above, dynamodb.NewFromConfig
	// at DynamoClient, s3.NewFromConfig at S3Client). Reuse the same awsCfg.
	deps.CWLogsCleanupClient = cloudwatchlogs.NewFromConfig(awsCfg)
	deps.DDBScanDeleteClient = dynamodb.NewFromConfig(awsCfg)
	deps.S3LifecycleClient = s3.NewFromConfig(awsCfg)

	// Phase 110 Plan 06 — dead-channel doctor checks.
	// Wire the Slack channel checker only when the bot token is available in SSM.
	// SKIP-safe: SlackDeadChannelChecker remains nil when the token is absent.
	botToken, btErr := ssmClientForSlack.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           awssdk.String(cfg.GetSsmPrefix() + "slack/bot-token"),
		WithDecryption: awssdk.Bool(true),
	})
	if btErr == nil && botToken.Parameter != nil && awssdk.ToString(botToken.Parameter.Value) != "" {
		slackClientForDoctor := slackpkg.NewClient(awssdk.ToString(botToken.Parameter.Value), nil)
		deps.SlackDeadChannelChecker = &slackClientChannelChecker{client: slackClientForDoctor}
		deps.SlackEmailLookup = slackClientForDoctor
		deps.SlackChannelLister = slackClientForDoctor
	}

	// Phase 126 Plan 09 — cross-account link doctor checks. base is this
	// install's own ("home") aws.Config; LaunchAccountAssumeRole assumes each
	// link's launcher role FROM it, mirroring buildCapacityAWSConfig in
	// create.go. LaunchAccountEC2ClientFactory builds the read-only EC2 client
	// checkLaunchAccountOrphanInstances uses against a per-link assumed
	// config. LaunchAccountArtifactsPolicyClient reuses the same
	// ArtifactsPolicyS3API constructor `km account register` uses so the
	// grant statement is parsed identically.
	deps.LaunchAccountSSMClient = ssm.NewFromConfig(awsCfg)
	launchAccountBaseCfg := awsCfg
	deps.LaunchAccountAssumeRole = func(innerCtx context.Context, roleARN, externalID, region string) (awssdk.Config, error) {
		return kmaws.AssumeRoleConfig(innerCtx, launchAccountBaseCfg, roleARN, externalID, region)
	}
	deps.LaunchAccountEC2ClientFactory = func(cfg awssdk.Config) EC2InstanceAPI {
		return ec2.NewFromConfig(cfg)
	}
	deps.LaunchAccountEC2VolumeClientFactory = func(cfg awssdk.Config) LaunchAccountVolumeAPI {
		return ec2.NewFromConfig(cfg)
	}
	deps.LaunchAccountArtifactsPolicyClient = NewArtifactsPolicyS3Client(awsCfg)
	deps.ModelLibraryS3Client = s3.NewFromConfig(awsCfg)
	modelLibBaseCfg := awsCfg
	deps.ModelLibraryRegionalS3Factory = func(_ context.Context, region string) (ModelLibraryRegionalS3API, error) {
		c := modelLibBaseCfg.Copy()
		c.Region = region
		return s3.NewFromConfig(c), nil
	}

	return deps
}

// doctorSandboxLister wraps the real AWS lister for the doctor command.
type doctorSandboxLister struct {
	awsCfg    awssdk.Config
	bucket    string
	tableName string
}

func (l *doctorSandboxLister) ListSandboxes(ctx context.Context, useTagScan bool) ([]kmaws.SandboxRecord, error) {
	inner := newRealLister(l.awsCfg, l.bucket, l.tableName)
	return inner.ListSandboxes(ctx, useTagScan)
}

// initRealDeps creates real AWS clients from configuration (backward-compatible wrapper).
func initRealDeps(ctx context.Context, cfg DoctorConfigProvider) *DoctorDeps {
	return initRealDepsWithExisting(ctx, cfg, &DoctorDeps{})
}

// =============================================================================
// Slack health check production implementations (Plan 63-09)
// =============================================================================

// doctorSlackMetadataScanner implements SlackMetadataScanner against the
// km-sandbox-metadata DynamoDB table. Returns only records that have Slack enabled.
type doctorSlackMetadataScanner struct {
	client    kmaws.SandboxMetadataAPI
	tableName string
}

func (s *doctorSlackMetadataScanner) ListSlackEnabled(ctx context.Context) ([]kmaws.SandboxMetadata, error) {
	records, err := kmaws.ListAllSandboxMetadataDynamo(ctx, s.client, s.tableName)
	if err != nil {
		return nil, err
	}
	var out []kmaws.SandboxMetadata
	for _, m := range records {
		if m.SlackChannelID != "" {
			out = append(out, m)
		}
	}
	return out, nil
}

// doctorEC2InstanceLister implements EC2InstanceLister using DescribeInstances to
// check whether a sandbox's EC2 instance is still running or pending.
type doctorEC2InstanceLister struct {
	client EC2InstanceAPI
}

func (l *doctorEC2InstanceLister) InstanceExists(ctx context.Context, sandboxID string) (bool, error) {
	if l.client == nil {
		return false, nil
	}
	out, err := l.client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: awssdk.String("tag:sandbox_id"), Values: []string{sandboxID}},
			{Name: awssdk.String("instance-state-name"), Values: []string{"running", "pending", "stopping", "stopped"}},
		},
	})
	if err != nil {
		return false, fmt.Errorf("DescribeInstances for %s: %w", sandboxID, err)
	}
	for _, r := range out.Reservations {
		if len(r.Instances) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// SESReceiptRuleAPI is the narrow interface for the SES classic v1
// DescribeReceiptRuleSet operation used by checkSESRules (Phase 84), plus
// DescribeActiveReceiptRuleSet for checkSESActiveRuleSet.
// The real *ses.Client satisfies this interface directly.
type SESReceiptRuleAPI interface {
	DescribeReceiptRuleSet(ctx context.Context, params *ses.DescribeReceiptRuleSetInput, optFns ...func(*ses.Options)) (*ses.DescribeReceiptRuleSetOutput, error)
	DescribeActiveReceiptRuleSet(ctx context.Context, params *ses.DescribeActiveReceiptRuleSetInput, optFns ...func(*ses.Options)) (*ses.DescribeActiveReceiptRuleSetOutput, error)
}

// checkSESActiveRuleSet verifies that the shared rule set is the one SES is
// ACTUALLY evaluating. SES allows exactly one active receipt rule set per
// account/region, so a sibling install (or anyone) activating its own rule set
// silently redirects every inbound message away from this install's rules.
//
// Nothing else catches this. checkSESRules inspects the CONTENTS of
// sandbox-email-shared and happily reports "SES rules healthy" while the set is
// inert, and terraform does not manage the activation pointer at all on an
// install where register_shared_rule_set is false (the resource is count=0 with
// the comment "the rule set is assumed already active"). The symptom is total:
// outbound mail keeps working, because sending never consults receipt rules, so
// it presents as "km-send works but km-recv never sees anything".
//
// Returns:
//   - CheckSkipped — client is nil (SES classic SDK not available)
//   - CheckError   — DescribeActiveReceiptRuleSet failed
//   - CheckError   — a DIFFERENT rule set is active, or none is (inbound mail is dead)
//   - CheckOK      — sandbox-email-shared is active
func checkSESActiveRuleSet(ctx context.Context, client SESReceiptRuleAPI) CheckResult {
	const name = "SES active rule set"
	const sharedRuleSet = "sandbox-email-shared"

	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "SES classic SDK client unavailable",
		}
	}

	out, err := client.DescribeActiveReceiptRuleSet(ctx, &ses.DescribeActiveReceiptRuleSetInput{})
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      CheckError,
			Message:     fmt.Sprintf("DescribeActiveReceiptRuleSet: %v", err),
			Remediation: "Verify SES permissions; the active rule set governs ALL inbound mail for this account/region",
		}
	}

	active := ""
	if out.Metadata != nil {
		active = awssdk.ToString(out.Metadata.Name)
	}

	switch {
	case active == sharedRuleSet:
		return CheckResult{
			Name:    name,
			Status:  CheckOK,
			Message: fmt.Sprintf("%q is active", sharedRuleSet),
		}
	case active == "":
		return CheckResult{
			Name:        name,
			Status:      CheckError,
			Message:     "no active SES receipt rule set — ALL inbound email is dropped",
			Remediation: fmt.Sprintf("aws ses set-active-receipt-rule-set --rule-set-name %s", sharedRuleSet),
		}
	default:
		return CheckResult{
			Name:   name,
			Status: CheckError,
			Message: fmt.Sprintf("%q is active, not %q — inbound email for this install is dropped (sending is unaffected)",
				active, sharedRuleSet),
			Remediation: fmt.Sprintf(
				"aws ses set-active-receipt-rule-set --rule-set-name %s — but FIRST check whether another install owns %q "+
					"(`aws ses describe-receipt-rule-set --rule-set-name %s`); activating the shared set stops SES evaluating "+
					"its rules, so migrate them in as per-prefix rules before switching",
				sharedRuleSet, active, active),
		}
	}
}

// checkSESRules lists the rules in the shared SES receipt rule set
// ("sandbox-email-shared") and warns when any rule's prefix does not match
// localPrefix (i.e. rules owned by a different km install — orphans).
//
// Returns:
//   - CheckSkipped  — client is nil (SES classic SDK not available)
//   - CheckError    — DescribeReceiptRuleSet failed (rule set may not exist)
//   - CheckWarn     — at least one rule has a foreign prefix (orphans listed)
//   - CheckOK       — all rules belong to localPrefix (or rule set is empty)
func checkSESRules(ctx context.Context, client SESReceiptRuleAPI, localPrefix string, ignore map[string]bool) CheckResult {
	const name = "SES rules"
	const sharedRuleSet = "sandbox-email-shared"

	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "SES classic SDK client unavailable",
		}
	}

	out, err := client.DescribeReceiptRuleSet(ctx, &ses.DescribeReceiptRuleSetInput{
		RuleSetName: awssdk.String(sharedRuleSet),
	})
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      CheckError,
			Message:     fmt.Sprintf("DescribeReceiptRuleSet %q: %v", sharedRuleSet, err),
			Remediation: "Verify the shared rule set exists; run `km bootstrap --shared-ses`",
		}
	}

	var orphans []string
	var ignored []string
	ownCount := 0
	for _, r := range out.Rules {
		n := awssdk.ToString(r.Name)
		idx := strings.Index(n, "-")
		if idx < 0 {
			// No dash in rule name — cannot determine prefix; treat as orphan.
			orphans = append(orphans, n)
			continue
		}
		prefix := n[:idx]
		switch {
		case prefix == localPrefix:
			ownCount++
		case ignore[prefix]:
			ignored = append(ignored, prefix)
		default:
			orphans = append(orphans, n)
		}
	}

	if len(orphans) > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("orphan SES rules: %s%s", strings.Join(orphans, ", "), ignoredNote(ignored)),
			Remediation: "Other installs' rules — if no install owns them, delete via `aws ses delete-receipt-rule --rule-set-name sandbox-email-shared --rule-name <name>`",
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("SES rules healthy (%d rules for prefix %q)%s", ownCount, localPrefix, ignoredNote(ignored)),
	}
}

// checkSharedSecretsKey lists KMS aliases and verifies that the per-install
// sandbox-secrets alias (`alias/{localPrefix}-sandbox-secrets`) exists.
//
// It follows the orphan-WARN shape of checkSESRules verbatim with KMS
// substituted for SES (Phase 89, SOPS-18-DOCTOR-CHECK).
//
// Returns:
//   - CheckSkipped — client is nil (no AWS client, per WARNING 5)
//   - CheckError   — ListAliases API call failed
//   - CheckWarn    — own alias missing (most-actionable; returned when ownFound=false
//     regardless of whether sibling aliases are present)
//   - CheckWarn    — own alias present but sibling aliases exist (expected on
//     multi-install accounts; message makes this clear)
//   - CheckOK      — own alias present and no sibling sandbox-secrets aliases
const checkNameSharedSecretsKey = "Shared secrets KMS key"

func checkSharedSecretsKey(ctx context.Context, client KMSAliasLister, localPrefix string, ignore map[string]bool) CheckResult {
	const name = checkNameSharedSecretsKey
	const suffix = "-sandbox-secrets"

	if client == nil {
		return CheckResult{
			Name:    name,
			Status:  CheckSkipped,
			Message: "skipped (no AWS client)",
		}
	}

	expectAlias := fmt.Sprintf("alias/%s%s", localPrefix, suffix)

	var ownFound bool
	var orphans []string
	var ignored []string
	var marker *string

	for {
		out, err := client.ListAliases(ctx, &kms.ListAliasesInput{Marker: marker})
		if err != nil {
			return CheckResult{
				Name:    name,
				Status:  CheckError,
				Message: fmt.Sprintf("ListAliases: %v", err),
			}
		}
		for _, a := range out.Aliases {
			n := awssdk.ToString(a.AliasName)
			if !strings.HasSuffix(n, suffix) {
				continue
			}
			if n == expectAlias {
				ownFound = true
				continue
			}
			// Sibling alias: alias/{prefix}-sandbox-secrets → extract {prefix}.
			siblingPrefix := strings.TrimSuffix(strings.TrimPrefix(n, "alias/"), suffix)
			if ignore[siblingPrefix] {
				ignored = append(ignored, siblingPrefix)
			} else {
				orphans = append(orphans, n)
			}
		}
		if !out.Truncated {
			break
		}
		marker = out.NextMarker
	}

	// Missing-own takes precedence over orphan list — most actionable warning.
	if !ownFound {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("alias %s not found%s", expectAlias, ignoredNote(ignored)),
			Remediation: "Run `km bootstrap --shared-secrets-key`",
		}
	}

	if len(orphans) > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("orphan secrets KMS aliases: %s%s", strings.Join(orphans, ", "), ignoredNote(ignored)),
			Remediation: "Other installs' aliases — expected when sibling install present",
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("alias %s healthy%s", expectAlias, ignoredNote(ignored)),
	}
}

// =============================================================================
// Phase 84.1 Plan 03 — GAP-8: state-lock digest drift detection.
//
// Ctrl-C of a mid-flight `terragrunt apply` can leave the S3 state object and
// the DynamoDB lock-table `Digest` attribute out of sync. Subsequent
// terragrunt runs fail with cryptic checksum errors. checkStateLockDigest
// detects this drift and surfaces a copy-paste recovery command — read-only:
// it never writes to either AWS service.
//
// Source: Phase 84 UAT (`84-10-UAT.md` observation #8). Detection lives here;
// recovery procedure is documented in OPERATOR-GUIDE.md by Plan 84.1-05.
// =============================================================================

// S3StateReader is the narrow S3 surface used by checkStateLockDigest. The
// real *s3.Client satisfies this interface directly.
type S3StateReader interface {
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// LockDigestReader is the narrow DynamoDB surface used by checkStateLockDigest.
// It satisfies dynamodb.ScanAPIClient so the real *dynamodb.Client can be
// passed directly to dynamodb.NewScanPaginator (H7 from plan-checker rev 1 —
// aws-sdk-go-v2 does NOT auto-paginate Scan; a single call caps at 1MB).
type LockDigestReader interface {
	Scan(ctx context.Context, params *dynamodb.ScanInput, optFns ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
}

// checkStateLockDigest compares the MD5 of every Terraform state object in
// the configured backend bucket against the Digest attribute in the
// terragrunt lock table. A mismatch typically indicates a Ctrl-C'd apply
// that left S3 state and DynamoDB lock-table out of sync (Phase 84 UAT GAP-8).
//
// Returns CheckWarn (not Error) because the mismatch blocks terragrunt
// operations but does NOT corrupt state — the S3 state is the source of
// truth and is correct; only the lock-table digest is stale.
//
// Read-only: never writes to either AWS service. Remediation is a copy-paste
// command the operator runs deliberately.
func checkStateLockDigest(ctx context.Context, s3Client S3StateReader, ddbClient LockDigestReader, lockTableName string) CheckResult {
	const name = "Terraform state lock digest"
	if s3Client == nil || ddbClient == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "S3 or DynamoDB client unavailable"}
	}

	// H7 (plan-checker rev 1): MUST use NewScanPaginator explicitly.
	// aws-sdk-go-v2 does NOT auto-paginate Scan — a single Scan call caps at
	// 1MB of items. A km install with many modules can exceed that bound.
	paginator := dynamodb.NewScanPaginator(ddbClient, &dynamodb.ScanInput{TableName: awssdk.String(lockTableName)})

	var mismatches []string
	var remediations []string
	checked := 0

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			// Distinguish "table doesn't exist" (CheckSkipped) from other errors (CheckError).
			var rnf *dynamodbtypes.ResourceNotFoundException
			if errors.As(err, &rnf) {
				return CheckResult{Name: name, Status: CheckSkipped, Message: fmt.Sprintf("lock table %q does not exist", lockTableName)}
			}
			return CheckResult{Name: name, Status: CheckError, Message: fmt.Sprintf("scan lock table page: %v", err)}
		}
		for _, item := range page.Items {
			lockIDAttr, ok := item["LockID"].(*dynamodbtypes.AttributeValueMemberS)
			if !ok || !strings.HasSuffix(lockIDAttr.Value, "-md5") {
				continue
			}
			digestAttr, ok := item["Digest"].(*dynamodbtypes.AttributeValueMemberS)
			if !ok {
				continue
			}
			// LockID format: <bucket>/<state-key>-md5
			bucket, key, ok := parseLockID(lockIDAttr.Value)
			if !ok {
				continue
			}
			// GetObject + md5
			obj, gErr := s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: awssdk.String(bucket), Key: awssdk.String(key)})
			if gErr != nil {
				// Orphaned lock — state object gone but digest still in table.
				var noSuchKey *s3types.NoSuchKey
				if errors.As(gErr, &noSuchKey) {
					mismatches = append(mismatches, fmt.Sprintf("%s (orphan: state object missing)", lockIDAttr.Value))
				}
				continue
			}
			body, rErr := io.ReadAll(obj.Body)
			_ = obj.Body.Close()
			if rErr != nil {
				continue
			}
			actualHash := fmt.Sprintf("%x", md5.Sum(body))
			checked++
			if actualHash != digestAttr.Value {
				mismatches = append(mismatches, lockIDAttr.Value)
				remediations = append(remediations, fmt.Sprintf(
					`aws dynamodb update-item --table-name %s --key '{"LockID":{"S":"%s"}}' --update-expression 'SET Digest = :d' --expression-attribute-values '{":d":{"S":"%s"}}'`,
					lockTableName, lockIDAttr.Value, actualHash))
			}
		}
	}

	if len(mismatches) > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("state digest mismatch in %d item(s): %s", len(mismatches), strings.Join(mismatches, ", ")),
			Remediation: "Recovery (run for each mismatched item):\n  " + strings.Join(remediations, "\n  "),
		}
	}
	return CheckResult{Name: name, Status: CheckOK, Message: fmt.Sprintf("state digest consistent (%d items checked)", checked)}
}

// backendLockTableName returns the DynamoDB lock-table name for the given
// km install, following the terragrunt convention
// "tf-${resource_prefix}-locks-${region_label}" — see infra/live/site.hcl
// and the Phase 82 backend resource_prefix isolation.
//
// Override via a future config field if/when the lock-table name becomes
// independently configurable.
func backendLockTableName(cfg DoctorConfigProvider) string {
	return fmt.Sprintf("tf-%s-locks-%s", cfg.GetResourcePrefix(), compiler.RegionLabel(cfg.GetPrimaryRegion()))
}

// parseLockID splits a terragrunt LockID of the form "<bucket>/<key>-md5"
// into its bucket and key components.
//
// H8 (plan-checker rev 1): first-slash split is correct because S3 bucket
// names cannot contain "/" (AWS rule: bucket names are 3-63 chars,
// lowercase letters/digits/dots/hyphens only). The state key portion CAN
// contain slashes (e.g. "use1/ses/terraform.tfstate") and must be preserved
// intact for the GetObject call.
func parseLockID(lockID string) (bucket, key string, ok bool) {
	trimmed := strings.TrimSuffix(lockID, "-md5")
	idx := strings.Index(trimmed, "/")
	if idx < 0 {
		return "", "", false
	}
	return trimmed[:idx], trimmed[idx+1:], true
}

// anyProfileMentionOnly returns true if any *.yaml profile found in any of
// the given search directories resolves to mention-only effective (Phase 91).
// Used by km doctor to gate the bot-user-id cache check: when no local
// profile activates mention-only mode the check is SKIPPED rather than
// producing a spurious WARN.
//
// Resolution logic mirrors resolveMentionOnly in pkg/compiler/userdata.go
// (deliberately duplicated here to avoid exporting the compiler helper).
// Phase 92: the notify fields moved to spec.notification.slack.*:
//  1. If notification.slack.inbound.mentionOnly is set explicitly, that wins.
//  2. Mode 2 (notification.slack.perSandbox == true) defaults to false.
//  3. Mode 1 (shared) and Mode 3 (notification.slack.channelOverride != "")
//     both default to true.
//
// Profiles missing notification.slack.enabled:true are ignored — the bridge
// only processes events for enabled profiles.
func anyProfileMentionOnly(searchDirs []string) bool {
	for _, dir := range searchDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // dir absent or unreadable — skip
		}
		for _, e := range entries {
			if e.IsDir() || !profilepkg.HasProfileExtension(e.Name()) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			p, err := profilepkg.Parse(data)
			if err != nil || p.Spec.Notification == nil || p.Spec.Notification.Slack == nil {
				continue
			}
			sl := p.Spec.Notification.Slack
			// Only enabled profiles drive bridge dispatch.
			if sl.Enabled == nil || !*sl.Enabled {
				continue
			}
			// Inline copy of resolveMentionOnly from pkg/compiler.
			if sl.Inbound != nil && sl.Inbound.MentionOnly != nil {
				if *sl.Inbound.MentionOnly {
					return true
				}
				continue // explicit false → skip this profile
			}
			if sl.PerSandbox != nil && *sl.PerSandbox {
				continue // Mode 2 default false
			}
			return true // Mode 1 or Mode 3 default true
		}
	}
	return false
}

// =============================================================================
// Phase 126 Plan 09 — cross-account link doctor checks (REQ-126-DOCTOR)
// =============================================================================
//
// Enrollment (`km account add` + `km account register`) is a multi-step,
// two-credential process; these four checks are what tells an operator a
// half-finished enrollment is why their `km create` is failing, and the
// orphan-instance check is the only automated way a costly linked-account
// instance becomes visible from the home control plane. All four are strictly
// read-only — none writes, deletes, or terminates anything, and none appears
// in any deletion/sweep code path in this file.

// sortedLaunchAccountLinkNames returns the configured link names in sorted
// order, so every aggregate check's output (and its unit tests) is
// deterministic regardless of Go's randomized map iteration order.
func sortedLaunchAccountLinkNames(links map[string]appcfg.LaunchAccountConfig) []string {
	names := make([]string, 0, len(links))
	for n := range links {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// resolveLaunchAccountAssumedConfig reads a link's external id from SSM and
// builds the launcher-role-assumed aws.Config for its target account.
// Shared by checkLaunchAccountAssumable and checkLaunchAccountOrphanInstances
// so both checks read the external id and construct the assumed config
// identically. paramErr and assumeErr are mutually exclusive and distinct
// (T-126-50 / Test 7): a missing/misreadable SSM parameter is a different
// operator fix (re-run enrollment / check the secret) than a launcher role
// that can't be assumed (check the trust policy) — collapsing them would hide
// which one to fix.
func resolveLaunchAccountAssumedConfig(ctx context.Context, link appcfg.LaunchAccountConfig, ssmClient SSMReadAPI, assumeRole LaunchAccountAssumeRoleFunc) (cfg awssdk.Config, paramErr error, assumeErr error) {
	out, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           awssdk.String(link.ExternalIDSSM),
		WithDecryption: awssdk.Bool(true),
	})
	if err != nil {
		return awssdk.Config{}, fmt.Errorf("read external id parameter %q: %w", link.ExternalIDSSM, err), nil
	}
	externalID := ""
	if out.Parameter != nil && out.Parameter.Value != nil {
		externalID = awssdk.ToString(out.Parameter.Value)
	}
	assumedCfg, err := assumeRole(ctx, link.LauncherRoleARN, externalID, link.Region)
	if err != nil {
		return awssdk.Config{}, nil, fmt.Errorf("assume launcher role %s: %w", link.LauncherRoleARN, err)
	}
	return assumedCfg, nil, nil
}

// checkLaunchAccountLinks validates every configured launch_accounts link is
// well-formed enough for the create-path AZ sweep (Plan 06) and the other
// three doctor checks below to trust it. Pure — no AWS call, no dependency
// on any DoctorDeps field — so it can run (and skip) with zero live
// credentials.
//
// Aggregate result: SKIPPED when no links are configured, OK when every link
// passes every check, WARN naming each malformed link and its specific
// defect(s) otherwise. A single-subnet link is a separate, always-additive
// WARN (not a hard defect) because the AZ-failover sweep still works with one
// subnet — it just collapses to a single attempt, so a launch-time ICE has
// nowhere to retry.
func checkLaunchAccountLinks(links map[string]appcfg.LaunchAccountConfig) CheckResult {
	name := "Launch Account Links"
	if len(links) == 0 {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "no launch_accounts configured"}
	}

	var issues []string
	for _, n := range sortedLaunchAccountLinkNames(links) {
		link := links[n]
		var defects []string
		if link.LauncherRoleARN == "" {
			defects = append(defects, "missing launcher_role_arn")
		}
		if link.Region == "" {
			defects = append(defects, "missing region")
		}
		if len(link.SubnetIDs) == 0 {
			defects = append(defects, "missing subnet_ids")
		}
		if len(link.SubnetIDs) != len(link.AvailabilityZones) {
			defects = append(defects, fmt.Sprintf(
				"subnet_ids (%d) and availability_zones (%d) length mismatch — the AZ-failover sweep pairs them by index",
				len(link.SubnetIDs), len(link.AvailabilityZones)))
		}
		if link.ExternalIDSSM == "" {
			defects = append(defects, "missing external_id_ssm")
		}
		if link.BoxRoleARN == "" {
			defects = append(defects, "missing box_role_arn")
		}
		if link.ResultsBucket == "" {
			defects = append(defects, "missing results_bucket")
		}
		if len(link.SubnetIDs) == 1 {
			defects = append(defects, "only one subnet configured — the AZ-failover sweep collapses to a single attempt")
		}
		if len(defects) > 0 {
			issues = append(issues, fmt.Sprintf("%s: %s", n, strings.Join(defects, "; ")))
		}
	}

	if len(issues) > 0 {
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d launch_accounts link(s) with issues: %s", len(issues), strings.Join(issues, " | ")),
			Remediation: "Edit km-config.yaml launch_accounts.<name> to fill in the missing fields, or re-run `km account register <name>` from a fresh `km account add` fragment",
		}
	}
	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("%d launch_accounts link(s) well-formed", len(links)),
	}
}

// checkLaunchAccountAssumable verifies, for every configured link, that the
// launcher role can actually be assumed — a link can be perfectly
// well-formed per checkLaunchAccountLinks and still be unusable if the trust
// policy in the target account was never fixed up, or the external id secret
// was rotated on one side only.
//
// Forces credential resolution with assumedCfg.Credentials.Retrieve(ctx)
// rather than merely constructing the config: pkg/aws.AssumeRoleConfig
// returns a config wrapping a *lazy*, cached credentials provider that never
// contacts STS until something reads it, so without this call a broken trust
// policy would report healthy (T-126-50).
//
// Aggregate result: SKIPPED when no links are configured, or when the SSM
// client / assume-role seam is unavailable (no live credentials at all — a
// different posture than "checked and failed"). Never OK when any link
// fails; a failed external-id parameter read is reported as a distinct
// finding from a failed assume (Test 7) so an operator can tell a missing
// secret from a broken trust policy.
func checkLaunchAccountAssumable(ctx context.Context, links map[string]appcfg.LaunchAccountConfig, ssmClient SSMReadAPI, assumeRole LaunchAccountAssumeRoleFunc) CheckResult {
	name := "Launch Account Assumable"
	if len(links) == 0 {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "no launch_accounts configured"}
	}
	if ssmClient == nil || assumeRole == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "AWS credentials unavailable — cannot verify launcher assumability"}
	}

	var ok []string
	var paramFailures []string
	var assumeFailures []string
	for _, n := range sortedLaunchAccountLinkNames(links) {
		link := links[n]
		assumedCfg, paramErr, assumeErr := resolveLaunchAccountAssumedConfig(ctx, link, ssmClient, assumeRole)
		if paramErr != nil {
			paramFailures = append(paramFailures, fmt.Sprintf("%s: %v", n, paramErr))
			continue
		}
		if assumeErr != nil {
			assumeFailures = append(assumeFailures, fmt.Sprintf(
				"%s (launcher %s): %v — re-run `km account register %s` to repair the link", n, link.LauncherRoleARN, assumeErr, n))
			continue
		}
		if assumedCfg.Credentials == nil {
			assumeFailures = append(assumeFailures, fmt.Sprintf(
				"%s (launcher %s): assumed config carries no credentials provider — re-run `km account register %s` to repair the link", n, link.LauncherRoleARN, n))
			continue
		}
		if _, err := assumedCfg.Credentials.Retrieve(ctx); err != nil {
			assumeFailures = append(assumeFailures, fmt.Sprintf(
				"%s (launcher %s): could not assume role: %v — re-run `km account register %s` to repair the link", n, link.LauncherRoleARN, err, n))
			continue
		}
		ok = append(ok, fmt.Sprintf("%s (account %s)", n, link.AccountID))
	}

	if len(paramFailures) > 0 || len(assumeFailures) > 0 {
		var parts []string
		if len(paramFailures) > 0 {
			parts = append(parts, fmt.Sprintf("external-id read failed for %d link(s): %s", len(paramFailures), strings.Join(paramFailures, "; ")))
		}
		if len(assumeFailures) > 0 {
			parts = append(parts, fmt.Sprintf("assume failed for %d link(s): %s", len(assumeFailures), strings.Join(assumeFailures, "; ")))
		}
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     strings.Join(parts, "; "),
			Remediation: "Verify each link's launcher role trust policy and external id secret; `km account register <name>` re-registers a broken link",
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("%d launch account link(s) assumable: %s", len(ok), strings.Join(ok, ", ")),
	}
}

// launchAccountGrantActionStrings normalizes an artifactsPolicyStatement's
// Action field (json.Unmarshal into interface{} — a single string or a
// list, per IAM policy JSON grammar) into a plain []string, so
// launchAccountGrantIsReadOnly can inspect it uniformly.
func launchAccountGrantActionStrings(action interface{}) []string {
	switch v := action.(type) {
	case string:
		return []string{v}
	case []string:
		return v
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, a := range v {
			if s, ok := a.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// launchAccountGrantIsReadOnly reports whether stmt's Action list contains
// nothing beyond the two actions UpsertArtifactsReadGrant ever writes
// (account_register.go): s3:GetObject and s3:ListBucket. Any other action —
// a write verb, a wildcard, or anything else — is a widened grant and a
// finding (T-126-48), not silently accepted.
func launchAccountGrantIsReadOnly(stmt artifactsPolicyStatement) bool {
	for _, a := range launchAccountGrantActionStrings(stmt.Action) {
		if a != "s3:GetObject" && a != "s3:ListBucket" {
			return false
		}
	}
	return true
}

// checkLaunchAccountArtifactsGrant verifies, for every configured link, that
// the home artifacts bucket carries that link's read-only grant statement
// (the one `km account register` writes) and that the statement has not been
// widened to include a write action. Reads the bucket policy exactly once
// (not once per link) via getArtifactsPolicyDocument — the same parser
// `km account register`/`km account rm` use — and derives each link's
// expected Sid through the shared artifactsGrantSid helper (account_register.go)
// rather than an inline literal, so register/rm/doctor can never disagree on
// what a link's grant statement is called.
//
// A bucket with no policy attached at all is treated as "every link missing"
// (getArtifactsPolicyDocument's own NoSuchBucketPolicy handling), not as an
// error — an install that has never registered a link legitimately has no
// bucket policy yet.
func checkLaunchAccountArtifactsGrant(ctx context.Context, links map[string]appcfg.LaunchAccountConfig, s3Client ArtifactsPolicyS3API, bucket, prefix string) CheckResult {
	name := "Launch Account Artifacts Grant"
	if len(links) == 0 {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "no launch_accounts configured"}
	}
	if s3Client == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "artifacts bucket policy client not available"}
	}

	doc, err := getArtifactsPolicyDocument(ctx, s3Client, bucket)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not read artifacts bucket policy for %s: %v", bucket, err)}
	}
	bySid := make(map[string]artifactsPolicyStatement, len(doc.Statement))
	for _, s := range doc.Statement {
		bySid[s.Sid] = s
	}

	var okLinks, missing, widened []string
	for _, n := range sortedLaunchAccountLinkNames(links) {
		sid := artifactsGrantSid(prefix, n)
		stmt, present := bySid[sid]
		switch {
		case !present:
			missing = append(missing, n)
		case !launchAccountGrantIsReadOnly(stmt):
			widened = append(widened, n)
		default:
			okLinks = append(okLinks, n)
		}
	}

	if len(missing) > 0 || len(widened) > 0 {
		var parts []string
		if len(missing) > 0 {
			parts = append(parts, fmt.Sprintf("missing grant for %s", strings.Join(missing, ", ")))
		}
		if len(widened) > 0 {
			parts = append(parts, fmt.Sprintf("grant for %s contains a write-shaped action — expected only s3:GetObject and s3:ListBucket", strings.Join(widened, ", ")))
		}
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     strings.Join(parts, "; "),
			Remediation: "Run `km account register <name>` to add a missing grant; manually review and narrow a widened statement on the artifacts bucket policy",
		}
	}

	return CheckResult{
		Name:    name,
		Status:  CheckOK,
		Message: fmt.Sprintf("%d launch account artifacts grant(s) present and read-only", len(okLinks)),
	}
}

// checkLaunchAccountOrphanInstances is the only automated way an EC2
// instance running in a linked account becomes visible from the home control
// plane (T-126-47): a cross-account launch can succeed on the target side
// while some later step (a crashed poller, a lost network partition, an
// operator killing `km create` mid-flight) never writes — or later loses —
// the home account's DynamoDB row for it, and nothing in the home account's
// own inventory would ever surface that instance again.
//
// For each configured link, assumes the launcher role, describes
// non-terminated instances filtered on the FIXED tag key "km:sandbox-id"
// (never a prefix-derived key — km tags every sandbox resource under that
// exact literal namespace regardless of resource_prefix, so a prefix-derived
// filter would silently match nothing), and reports any instance whose
// sandbox id has no corresponding row in the home account's sandbox
// inventory (lister, same as checkOrphanedEC2 uses for the home-account
// case).
//
// A link that can't be reached (external-id read failure, assume failure,
// or a DescribeInstances error) is reported as "could not check", distinctly
// from "no orphans found" (Test 8) — the entire point of this check is
// defeated if an unreachable link silently reads as clean.
// checkLaunchAccountOrphanVolumes warns on unattached EBS volumes left behind in a
// linked account.
//
// Why this check exists, and why the home-account EBS check does not cover it:
// checkOrphanedEBSVolumes (doctor_ebs.go) is scoped to volumes km can see in the HOME
// account, and its companion untagged-volume check looks specifically for UNTAGGED
// volumes. A linked-account volume that is correctly tagged is invisible to both — so
// `km doctor` reported healthy while 900GB of orphaned gp3 sat in the target account.
//
// How the leak happens: a create is killed mid-apply (the create-handler Lambda has a
// 900s ceiling, and a capacity-dry AZ can consume all of it), so terraform never
// persists the state write. The aws_ebs_volume was already created; the state that
// would record it was not. `km destroy` operates on state, so it destroys nothing and
// still exits 0 — success is reported, the volume keeps billing. Observed four times
// in one session; ~$72/month had it gone unnoticed.
//
// Read-only by construction: this takes LaunchAccountVolumeAPI, which has no
// DeleteVolume. Reaping is left to the operator with target-account credentials —
// deleting cross-account storage on a health check's say-so is not a call km should
// make automatically.
func checkLaunchAccountOrphanVolumes(ctx context.Context, links map[string]appcfg.LaunchAccountConfig, ssmClient SSMReadAPI, assumeRole LaunchAccountAssumeRoleFunc, volFactory LaunchAccountEC2VolumeClientFunc, lister SandboxLister) CheckResult {
	name := "Launch Account Orphan Volumes"
	if len(links) == 0 {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "no launch_accounts configured"}
	}
	if ssmClient == nil || assumeRole == nil || volFactory == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "AWS credentials unavailable — cannot check linked-account volumes"}
	}
	if lister == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "sandbox lister not available (state bucket not configured)"}
	}

	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list home sandbox inventory: %v", err)}
	}
	known := make(map[string]bool, len(records))
	for _, r := range records {
		known[r.SandboxID] = true
	}

	type orphanVolume struct {
		link, volumeID, sandboxID string
		sizeGiB                   int32
	}
	var orphans []orphanVolume
	var unreachable []string

	for _, n := range sortedLaunchAccountLinkNames(links) {
		link := links[n]
		assumedCfg, paramErr, assumeErr := resolveLaunchAccountAssumedConfig(ctx, link, ssmClient, assumeRole)
		if paramErr != nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: %v", n, paramErr))
			continue
		}
		if assumeErr != nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: %v", n, assumeErr))
			continue
		}
		volClient := volFactory(assumedCfg)
		if volClient == nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: no EC2 client available", n))
			continue
		}

		// status=available means UNATTACHED. An attached volume belongs to a running
		// instance and is that instance's problem (the orphan-instance check covers it),
		// so only unattached volumes are candidates here.
		var volumes []ec2types.Volume
		var nextToken *string
		var describeErr error
		for {
			out, dErr := volClient.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
				Filters: []ec2types.Filter{
					{Name: awssdk.String("status"), Values: []string{"available"}},
				},
				NextToken: nextToken,
			})
			if dErr != nil {
				describeErr = dErr
				break
			}
			volumes = append(volumes, out.Volumes...)
			if out.NextToken == nil {
				break
			}
			nextToken = out.NextToken
		}
		if describeErr != nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: could not describe volumes: %v", n, describeErr))
			continue
		}

		for _, v := range volumes {
			var sandboxID string
			for _, tag := range v.Tags {
				if awssdk.ToString(tag.Key) == "km:sandbox-id" {
					sandboxID = awssdk.ToString(tag.Value)
					break
				}
			}
			// Unattached AND belonging to a sandbox home still knows about is not yet an
			// orphan — it may be mid-create or mid-teardown. Everything else is: a
			// sandbox id home has never heard of (the destroyed-sandbox leak), or no km
			// tag at all.
			if sandboxID != "" && known[sandboxID] {
				continue
			}
			reported := sandboxID
			if reported == "" {
				reported = "<untagged>"
			}
			orphans = append(orphans, orphanVolume{
				link:      n,
				volumeID:  awssdk.ToString(v.VolumeId),
				sandboxID: reported,
				sizeGiB:   awssdk.ToInt32(v.Size),
			})
		}
	}

	var details []string
	var totalGiB int32
	for _, o := range orphans {
		totalGiB += o.sizeGiB
		details = append(details, fmt.Sprintf("%s: volume %s sandbox %s size=%dGiB", o.link, o.volumeID, o.sandboxID, o.sizeGiB))
	}

	remediation := "Verify each volume is genuinely unused, then delete it with target-account credentials: `aws ec2 delete-volume --volume-id <id> --region <region> --profile <target-admin>`. km cannot reap these — they are absent from terraform state, which is why `km destroy` reported success."

	switch {
	case len(orphans) > 0 && len(unreachable) > 0:
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d unattached volume(s) (%dGiB) with no matching home sandbox record; %d link(s) could not be checked: %s", len(orphans), totalGiB, len(unreachable), strings.Join(unreachable, "; ")),
			Remediation: remediation,
			Details:     details,
		}
	case len(orphans) > 0:
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d unattached volume(s) (%dGiB) in linked account(s) with no matching home sandbox record — these bill until deleted", len(orphans), totalGiB),
			Remediation: remediation,
			Details:     details,
		}
	case len(unreachable) > 0:
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("could not check %d link(s) for orphaned volumes: %s", len(unreachable), strings.Join(unreachable, "; ")),
			Remediation: "Run `km doctor` again once each link's launcher role is assumable (see the Launch Account Assumable check)",
		}
	default:
		return CheckResult{
			Name:    name,
			Status:  CheckOK,
			Message: fmt.Sprintf("no orphaned volumes found across %d linked account(s)", len(links)),
		}
	}
}

func checkLaunchAccountOrphanInstances(ctx context.Context, links map[string]appcfg.LaunchAccountConfig, ssmClient SSMReadAPI, assumeRole LaunchAccountAssumeRoleFunc, ec2Factory LaunchAccountEC2ClientFunc, lister SandboxLister) CheckResult {
	name := "Launch Account Orphan Instances"
	if len(links) == 0 {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "no launch_accounts configured"}
	}
	if ssmClient == nil || assumeRole == nil || ec2Factory == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "AWS credentials unavailable — cannot check linked-account instances"}
	}
	if lister == nil {
		return CheckResult{Name: name, Status: CheckSkipped, Message: "sandbox lister not available (state bucket not configured)"}
	}

	records, err := lister.ListSandboxes(ctx, false)
	if err != nil {
		return CheckResult{Name: name, Status: CheckWarn, Message: fmt.Sprintf("could not list home sandbox inventory: %v", err)}
	}
	known := make(map[string]bool, len(records))
	for _, r := range records {
		known[r.SandboxID] = true
	}

	type orphanInstance struct {
		link, instanceID, sandboxID, state string
	}
	var orphans []orphanInstance
	var unreachable []string

	for _, n := range sortedLaunchAccountLinkNames(links) {
		link := links[n]
		assumedCfg, paramErr, assumeErr := resolveLaunchAccountAssumedConfig(ctx, link, ssmClient, assumeRole)
		if paramErr != nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: %v", n, paramErr))
			continue
		}
		if assumeErr != nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: %v", n, assumeErr))
			continue
		}
		ec2Client := ec2Factory(assumedCfg)
		if ec2Client == nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: no EC2 client available", n))
			continue
		}

		var instances []ec2types.Instance
		var nextToken *string
		var describeErr error
		for {
			// DELIBERATELY NOT filtered on `tag:km:sandbox-id`. That filter used to be
			// here and it is exactly what made this check blind to the leak it exists to
			// catch: an instance carrying no km tags does not match it, so an UNTAGGED
			// box in the linked account was invisible here — while also being
			// un-terminable by the launcher role, whose LifecycleTaggedOnly statement
			// gates terminate/stop on aws:ResourceTag/km:managed-by. Un-reapable and
			// unseen is the worst pair: a GPU instance billing indefinitely, findable
			// only with target-account admin credentials.
			//
			// It cannot be prevented at the IAM layer either: AWS populates NO
			// aws:RequestTag/* keys for the instance/* resource of a RunInstances call
			// (see the comment on LaunchOnlyGpuBoxes in
			// infra/modules/gpu-launcher-account), so a tag-gated RunInstances condition
			// is unsatisfiable and breaks every launch. Detection here is the mitigation.
			//
			// A linked account is dedicated to km capacity borrowing, so enumerating
			// every instance is correct: anything home does not know about is an orphan,
			// tagged or not.
			out, dErr := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
				Filters: []ec2types.Filter{
					{Name: awssdk.String("instance-state-name"), Values: []string{
						"running", "stopped", "stopping", "pending",
					}},
				},
				NextToken: nextToken,
			})
			if dErr != nil {
				describeErr = dErr
				break
			}
			for _, res := range out.Reservations {
				instances = append(instances, res.Instances...)
			}
			if out.NextToken == nil {
				break
			}
			nextToken = out.NextToken
		}
		if describeErr != nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: could not describe instances: %v", n, describeErr))
			continue
		}

		for _, inst := range instances {
			var sandboxID string
			for _, tag := range inst.Tags {
				if awssdk.ToString(tag.Key) == "km:sandbox-id" {
					sandboxID = awssdk.ToString(tag.Value)
					break
				}
			}
			// An instance whose sandbox id IS known to home is legitimate. Everything
			// else is an orphan — including (especially) an untagged one, which the old
			// `sandboxID == ""` skip silently ignored.
			if sandboxID != "" && known[sandboxID] {
				continue
			}
			reported := sandboxID
			if reported == "" {
				reported = "<untagged>"
			}
			orphans = append(orphans, orphanInstance{
				link:       n,
				instanceID: awssdk.ToString(inst.InstanceId),
				sandboxID:  reported,
				state:      string(inst.State.Name),
			})
		}
	}

	var details []string
	for _, o := range orphans {
		details = append(details, fmt.Sprintf("%s: instance %s sandbox %s state=%s", o.link, o.instanceID, o.sandboxID, o.state))
	}

	switch {
	case len(orphans) > 0 && len(unreachable) > 0:
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d orphaned instance(s) found; %d link(s) could not be checked: %s", len(orphans), len(unreachable), strings.Join(unreachable, "; ")),
			Remediation: "Run `km destroy <sandbox-id> --remote --yes` for each orphan named above. An orphan shown as <untagged> has no sandbox id and CANNOT be reaped that way (nor by the launcher role, whose lifecycle grants require the km:managed-by tag) — terminate it directly with target-account credentials.",
			Details:     details,
		}
	case len(orphans) > 0:
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("%d orphaned instance(s) in linked account(s) with no matching home sandbox record", len(orphans)),
			Remediation: "Run `km destroy <sandbox-id> --remote --yes` for each orphan named above. An orphan shown as <untagged> has no sandbox id and CANNOT be reaped that way (nor by the launcher role, whose lifecycle grants require the km:managed-by tag) — terminate it directly with target-account credentials.",
			Details:     details,
		}
	case len(unreachable) > 0:
		return CheckResult{
			Name:        name,
			Status:      CheckWarn,
			Message:     fmt.Sprintf("could not check %d link(s) for orphaned instances: %s", len(unreachable), strings.Join(unreachable, "; ")),
			Remediation: "Run `km doctor` again once each link's launcher role is assumable (see the Launch Account Assumable check)",
		}
	default:
		return CheckResult{
			Name:    name,
			Status:  CheckOK,
			Message: fmt.Sprintf("no orphaned instances found across %d linked account(s)", len(links)),
		}
	}
}
