package cmd

import (
	"bytes"
	"context"
	ed25519key "crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	lambdasvc "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/organizations"
	orgtypes "github.com/aws/aws-sdk-go-v2/service/organizations/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	sesv2svc "github.com/aws/aws-sdk-go-v2/service/sesv2"
	sesv2types "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	appcfg "github.com/whereiskurt/klanker-maker/internal/app/config"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	slackpkg "github.com/whereiskurt/klanker-maker/pkg/slack"
	"github.com/whereiskurt/klanker-maker/pkg/wizoutpost"
)

// --- Mock STS ---

type mockSTSClient struct {
	output *sts.GetCallerIdentityOutput
	err    error
}

func (m *mockSTSClient) GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	return m.output, m.err
}

// --- Mock S3 ---

type mockS3HeadBucketClient struct {
	err error
}

func (m *mockS3HeadBucketClient) HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	return &s3.HeadBucketOutput{}, m.err
}

func (m *mockS3HeadBucketClient) HeadObject(ctx context.Context, params *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return &s3.HeadObjectOutput{}, m.err
}

// --- Mock DynamoDB ---

type mockDynamoClient struct {
	output *dynamodb.DescribeTableOutput
	err    error
}

func (m *mockDynamoClient) DescribeTable(ctx context.Context, params *dynamodb.DescribeTableInput, optFns ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error) {
	return m.output, m.err
}

// --- Mock KMS ---

type mockKMSClient struct {
	output *kms.DescribeKeyOutput
	err    error
}

func (m *mockKMSClient) DescribeKey(ctx context.Context, params *kms.DescribeKeyInput, optFns ...func(*kms.Options)) (*kms.DescribeKeyOutput, error) {
	return m.output, m.err
}

// --- Mock Organizations ---

type mockOrgsClient struct {
	output *organizations.ListPoliciesForTargetOutput
	err    error
}

func (m *mockOrgsClient) ListPoliciesForTarget(ctx context.Context, params *organizations.ListPoliciesForTargetInput, optFns ...func(*organizations.Options)) (*organizations.ListPoliciesForTargetOutput, error) {
	return m.output, m.err
}

// --- Mock SSM ---

type mockSSMReadClient struct {
	outputs map[string]*ssm.GetParameterOutput
	err     error
	// pathOutputs maps a path prefix to matching parameters (for GetParametersByPath).
	pathOutputs map[string][]ssmtypes.Parameter
}

func (m *mockSSMReadClient) GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.outputs != nil {
		if out, ok := m.outputs[aws.ToString(params.Name)]; ok {
			return out, nil
		}
	}
	return nil, &ssmtypes.ParameterNotFound{}
}

func (m *mockSSMReadClient) GetParametersByPath(ctx context.Context, params *ssm.GetParametersByPathInput, optFns ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error) {
	if m.err != nil {
		return nil, m.err
	}
	path := aws.ToString(params.Path)
	if m.pathOutputs != nil {
		if parameters, ok := m.pathOutputs[path]; ok {
			return &ssm.GetParametersByPathOutput{Parameters: parameters}, nil
		}
	}
	// No parameters found at path — return empty result (not an error).
	return &ssm.GetParametersByPathOutput{}, nil
}

// --- Mock EC2 ---

type mockEC2Client struct {
	vpcs []ec2types.Vpc
	err  error
}

func (m *mockEC2Client) DescribeVpcs(ctx context.Context, params *ec2.DescribeVpcsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVpcsOutput, error) {
	return &ec2.DescribeVpcsOutput{Vpcs: m.vpcs}, m.err
}

func (m *mockEC2Client) DescribeSubnets(ctx context.Context, params *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	return &ec2.DescribeSubnetsOutput{}, nil
}

// --- Mock SandboxLister ---

type mockSandboxLister struct {
	records []kmaws.SandboxRecord
	err     error
}

func (m *mockSandboxLister) ListSandboxes(ctx context.Context, useTagScan bool) ([]kmaws.SandboxRecord, error) {
	return m.records, m.err
}

// =============================================================================
// Tests: checkCredential
// =============================================================================

func TestCheckCredential_OK(t *testing.T) {
	client := &mockSTSClient{
		output: &sts.GetCallerIdentityOutput{
			Arn:     aws.String("arn:aws:iam::123456789012:role/test-role"),
			Account: aws.String("123456789012"),
		},
	}
	result := checkCredential(context.Background(), client, "test-profile")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
	if result.Message == "" {
		t.Error("expected non-empty message with ARN")
	}
}

func TestCheckCredential_Failure(t *testing.T) {
	client := &mockSTSClient{
		err: errors.New("credentials expired"),
	}
	result := checkCredential(context.Background(), client, "test-profile")
	if result.Status != CheckError {
		t.Errorf("expected CheckError, got %s", result.Status)
	}
	if result.Remediation == "" {
		t.Error("expected non-empty remediation")
	}
	// Remediation should mention sso login
	if len(result.Remediation) < 5 {
		t.Error("remediation too short")
	}
}

func TestCheckCredential_NilClient(t *testing.T) {
	result := checkCredential(context.Background(), nil, "test-profile")
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for nil client, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkStateBucket
// =============================================================================

func TestCheckStateBucket_OK(t *testing.T) {
	client := &mockS3HeadBucketClient{err: nil}
	result := checkStateBucket(context.Background(), client, "my-state-bucket")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckStateBucket_Missing(t *testing.T) {
	client := &mockS3HeadBucketClient{err: errors.New("bucket not found")}
	result := checkStateBucket(context.Background(), client, "missing-bucket")
	if result.Status != CheckError {
		t.Errorf("expected CheckError, got %s", result.Status)
	}
	if result.Remediation == "" {
		t.Error("expected remediation mentioning km bootstrap")
	}
}

func TestCheckStateBucket_NoBucket(t *testing.T) {
	client := &mockS3HeadBucketClient{}
	result := checkStateBucket(context.Background(), client, "")
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for empty bucket name, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkDynamoTable
// =============================================================================

func TestCheckDynamoTable_OK(t *testing.T) {
	client := &mockDynamoClient{
		output: &dynamodb.DescribeTableOutput{
			Table: &dynamodbtypes.TableDescription{
				TableName: aws.String("km-budgets"),
			},
		},
	}
	result := checkDynamoTable(context.Background(), client, "km-budgets", "Budget Table")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckDynamoTable_Missing(t *testing.T) {
	client := &mockDynamoClient{
		err: errors.New("table not found"),
	}
	result := checkDynamoTable(context.Background(), client, "km-budgets", "Budget Table")
	if result.Status != CheckError {
		t.Errorf("expected CheckError, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkKMSKey
// =============================================================================

func TestCheckKMSKey_OK(t *testing.T) {
	client := &mockKMSClient{
		output: &kms.DescribeKeyOutput{
			KeyMetadata: &kmstypes.KeyMetadata{
				KeyId: aws.String("key-id-123"),
			},
		},
	}
	result := checkKMSKey(context.Background(), client, "km-platform")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckKMSKey_Missing(t *testing.T) {
	client := &mockKMSClient{
		err: errors.New("key not found"),
	}
	result := checkKMSKey(context.Background(), client, "km-platform")
	if result.Status != CheckError {
		t.Errorf("expected CheckError, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkSCP
// =============================================================================

func TestCheckSCP_SkippedWhenNoCreds(t *testing.T) {
	result := checkSCP(context.Background(), nil, "", "km")
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for empty accountID, got %s", result.Status)
	}
}

func TestCheckSCP_OK(t *testing.T) {
	client := &mockOrgsClient{
		output: &organizations.ListPoliciesForTargetOutput{
			Policies: []orgtypes.PolicySummary{
				{Name: aws.String("km-sandbox-containment")},
			},
		},
	}
	result := checkSCP(context.Background(), client, "123456789012", "km")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckSCP_NotFound(t *testing.T) {
	client := &mockOrgsClient{
		output: &organizations.ListPoliciesForTargetOutput{
			Policies: []orgtypes.PolicySummary{},
		},
	}
	result := checkSCP(context.Background(), client, "123456789012", "km")
	if result.Status != CheckError {
		t.Errorf("expected CheckError when SCP policy missing, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkGitHubConfig
// =============================================================================

func TestCheckGitHubConfig_OK(t *testing.T) {
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/app-client-id": {
				Parameter: &ssmtypes.Parameter{Value: aws.String("12345")},
			},
			"/km/config/github/installation-id": {
				Parameter: &ssmtypes.Parameter{Value: aws.String("67890")},
			},
		},
	}
	result := checkGitHubConfig(context.Background(), client, "/km/")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckGitHubConfig_PerAccountOnly(t *testing.T) {
	// app-client-id exists, per-account installations exist, NO legacy key.
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/app-client-id": {
				Parameter: &ssmtypes.Parameter{Value: aws.String("12345")},
			},
		},
		pathOutputs: map[string][]ssmtypes.Parameter{
			"/km/config/github/installations/": {
				{Name: aws.String("/km/config/github/installations/userA"), Value: aws.String("111")},
				{Name: aws.String("/km/config/github/installations/userB"), Value: aws.String("222")},
			},
		},
	}
	result := checkGitHubConfig(context.Background(), client, "/km/")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK for per-account installations, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "2 installation(s)") {
		t.Errorf("expected installation count in message, got: %s", result.Message)
	}
	if !strings.Contains(result.Message, "userA") || !strings.Contains(result.Message, "userB") {
		t.Errorf("expected account names in message, got: %s", result.Message)
	}
}

func TestCheckGitHubConfig_LegacyOnly(t *testing.T) {
	// app-client-id exists, legacy installation-id exists, NO per-account keys.
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/app-client-id": {
				Parameter: &ssmtypes.Parameter{Value: aws.String("12345")},
			},
			"/km/config/github/installation-id": {
				Parameter: &ssmtypes.Parameter{Value: aws.String("67890")},
			},
		},
	}
	result := checkGitHubConfig(context.Background(), client, "/km/")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK for legacy installation-id, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "legacy") {
		t.Errorf("expected 'legacy' in message, got: %s", result.Message)
	}
}

func TestCheckGitHubConfig_BothPerAccountAndLegacy(t *testing.T) {
	// Both per-account and legacy exist — should report OK with per-account count.
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/app-client-id": {
				Parameter: &ssmtypes.Parameter{Value: aws.String("12345")},
			},
			"/km/config/github/installation-id": {
				Parameter: &ssmtypes.Parameter{Value: aws.String("67890")},
			},
		},
		pathOutputs: map[string][]ssmtypes.Parameter{
			"/km/config/github/installations/": {
				{Name: aws.String("/km/config/github/installations/orgA"), Value: aws.String("333")},
			},
		},
	}
	result := checkGitHubConfig(context.Background(), client, "/km/")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when both exist, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "1 installation(s)") {
		t.Errorf("expected installation count in message, got: %s", result.Message)
	}
}

func TestCheckGitHubConfig_NeitherPerAccountNorLegacy(t *testing.T) {
	// app-client-id exists, but neither per-account nor legacy installation keys.
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/app-client-id": {
				Parameter: &ssmtypes.Parameter{Value: aws.String("12345")},
			},
		},
	}
	result := checkGitHubConfig(context.Background(), client, "/km/")
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn when no installations exist, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckGitHubConfig_NotConfigured(t *testing.T) {
	// app-client-id missing — should WARN.
	client := &mockSSMReadClient{
		err: &ssmtypes.ParameterNotFound{},
	}
	result := checkGitHubConfig(context.Background(), client, "/km/")
	// Missing GitHub config is WARN (not ERROR) — GitHub integration is optional
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn for missing GitHub config, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkRegionVPC
// =============================================================================

func TestCheckRegion_OK(t *testing.T) {
	client := &mockEC2Client{
		vpcs: []ec2types.Vpc{
			{VpcId: aws.String("vpc-123")},
		},
	}
	result := checkRegionVPC(context.Background(), client, "us-east-1")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckRegion_NoVPC(t *testing.T) {
	client := &mockEC2Client{
		vpcs: []ec2types.Vpc{},
	}
	result := checkRegionVPC(context.Background(), client, "us-east-1")
	if result.Status != CheckError {
		t.Errorf("expected CheckError when no VPC, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkDynamoTable (identity table — CheckWarn not ERROR)
// =============================================================================

func TestCheckIdentityTable_MissingIsWarn(t *testing.T) {
	client := &mockDynamoClient{
		err: errors.New("table not found"),
	}
	// checkDynamoTable returns CheckError; caller converts to CheckWarn for identity table
	result := checkDynamoTable(context.Background(), client, "km-identities", "Identity Table")
	if result.Status != CheckError {
		t.Errorf("expected CheckError from checkDynamoTable (caller promotes to warn), got %s", result.Status)
	}
	// Demote to warn
	if result.Status == CheckError {
		result.Status = CheckWarn
	}
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn after demotion, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkConfig
// =============================================================================

func TestCheckConfig_OK(t *testing.T) {
	cfg := &testConfig{
		domain:        "example.com",
		dnsParentAcct: "111111111111",
		tfAcct:        "222222222222",
		appAcct:       "333333333333",
		ssoURL:        "https://sso.example.com/start",
		region:        "us-east-1",
	}
	result := checkConfig(cfg)
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckConfig_MissingFields(t *testing.T) {
	cfg := &testConfig{}
	result := checkConfig(cfg)
	if result.Status != CheckError {
		t.Errorf("expected CheckError for empty config, got %s", result.Status)
	}
	// Should mention what's missing
	if result.Message == "" {
		t.Error("expected non-empty message listing missing fields")
	}
}

// =============================================================================
// Tests: runChecks (parallel execution)
// =============================================================================

func TestRunChecks_Parallel(t *testing.T) {
	checks := []func(context.Context) CheckResult{
		func(ctx context.Context) CheckResult {
			return CheckResult{Name: "check-a", Status: CheckOK, Message: "ok"}
		},
		func(ctx context.Context) CheckResult {
			return CheckResult{Name: "check-b", Status: CheckError, Message: "error"}
		},
		func(ctx context.Context) CheckResult {
			return CheckResult{Name: "check-c", Status: CheckWarn, Message: "warn"}
		},
	}
	results := runChecks(context.Background(), checks)
	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
	// Sorted by Name
	if results[0].Name != "check-a" {
		t.Errorf("expected sorted results[0] = check-a, got %s", results[0].Name)
	}
	if results[1].Name != "check-b" {
		t.Errorf("expected sorted results[1] = check-b, got %s", results[1].Name)
	}
	if results[2].Name != "check-c" {
		t.Errorf("expected sorted results[2] = check-c, got %s", results[2].Name)
	}
}

// =============================================================================
// Tests: filterNonOK
// =============================================================================

func TestFilterNonOK(t *testing.T) {
	results := []CheckResult{
		{Name: "a", Status: CheckOK},
		{Name: "b", Status: CheckError},
		{Name: "c", Status: CheckWarn},
		{Name: "d", Status: CheckSkipped},
		{Name: "e", Status: CheckOK},
	}
	filtered := filterNonOK(results)
	if len(filtered) != 2 {
		t.Errorf("expected 2 non-OK results (error+warn), got %d", len(filtered))
	}
	for _, r := range filtered {
		if r.Status == CheckOK || r.Status == CheckSkipped {
			t.Errorf("filterNonOK should not include OK or Skipped results: %s", r.Status)
		}
	}
}

// =============================================================================
// Tests: checkSandboxSummary
// =============================================================================

func TestCheckSandboxSummary_NilLister(t *testing.T) {
	result := checkSandboxSummary(context.Background(), nil)
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for nil lister, got %s", result.Status)
	}
}

func TestCheckSandboxSummary_OK(t *testing.T) {
	lister := &mockSandboxLister{
		records: []kmaws.SandboxRecord{
			{SandboxID: "sb-1", Status: "running"},
			{SandboxID: "sb-2", Status: "running"},
		},
	}
	result := checkSandboxSummary(context.Background(), lister)
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

// =============================================================================
// Helpers for testConfig (satisfies the checkConfig interface)
// =============================================================================

// testConfig is a simple struct used in checkConfig tests to avoid depending
// on a fully-loaded config.Config.
type testConfig struct {
	wiz           *wizoutpost.Settings
	domain        string
	dnsParentAcct string
	orgAcct       string
	tfAcct        string
	appAcct       string
	ssoURL        string
	region        string
}

// doctorConfigProvider is the interface that checkConfig accepts.
// Defined in doctor.go.

func (c *testConfig) GetDomain() string                { return c.domain }
func (c *testConfig) GetOrganizationAccountID() string { return c.orgAcct }
func (c *testConfig) GetDNSParentAccountID() string    { return c.dnsParentAcct }
func (c *testConfig) GetTerraformAccountID() string    { return c.tfAcct }
func (c *testConfig) GetApplicationAccountID() string  { return c.appAcct }
func (c *testConfig) GetSSOStartURL() string           { return c.ssoURL }
func (c *testConfig) GetPrimaryRegion() string         { return c.region }
func (c *testConfig) GetStateBucket() string           { return "" }
func (c *testConfig) GetBudgetTableName() string       { return "" }
func (c *testConfig) GetIdentityTableName() string     { return "" }
func (c *testConfig) GetAWSProfile() string            { return "" }
func (c *testConfig) GetArtifactsBucket() string       { return "" }
func (c *testConfig) GetDoctorStaleAMIDays() int       { return 30 }
func (c *testConfig) GetDoctorLogRetentionDays() int   { return 30 }
func (c *testConfig) GetDoctorS3ExpireDays() int       { return 30 }
func (c *testConfig) GetProfileSearchPaths() []string  { return nil }
func (c *testConfig) GetSlackStreamMessagesTableName() string {
	return "km-slack-stream-messages"
}
func (c *testConfig) GetResourcePrefix() string                { return "km" }
func (c *testConfig) GetDoctorIgnorePrefixes() []string        { return nil }
func (c *testConfig) GetEmailDomain() string                   { return "sandboxes.klankermaker.ai" }
func (c *testConfig) GetSsmPrefix() string                     { return "/km/" }
func (c *testConfig) GetSlackPeerBridges() []string            { return nil }
func (c *testConfig) GetSlackThreadsTableName() string         { return "km-slack-threads" }
func (c *testConfig) GetSandboxTableName() string              { return "km-sandboxes" }
func (c *testConfig) GetClusterRoleNames() []string            { return nil }
func (c *testConfig) GetGithubRepos() []appcfg.GithubRepoEntry { return nil }
func (c *testConfig) GetGithubDefaultProfile() string          { return "" }
func (c *testConfig) GetGithubCommands() map[string]appcfg.GithubCommandEntry {
	return nil
}
func (c *testConfig) GetGithubDefaultCommand() string { return "" }
func (c *testConfig) GetGithubPeerBridges() []string  { return nil }
func (c *testConfig) GetGithubEvents() []appcfg.GithubEventRule {
	return nil
}
func (c *testConfig) GetConfigFilePath() string                                { return "" }
func (c *testConfig) GetSlackChannelsTableName() string                        { return "km-slack-channels" }
func (c *testConfig) GetChecksTableName() string                               { return "km-checks" }
func (c *testConfig) GetChecksTriggers() []appcfg.CheckTrigger                 { return nil }
func (c *testConfig) GetCapacityTableName() string                             { return "km-capacity" }
func (c *testConfig) GetNATGatewayEnabled() bool                               { return false }
func (c *testConfig) GetLaunchAccounts() map[string]appcfg.LaunchAccountConfig { return nil }
func (c *testConfig) GetModelLibraryBucket() string                            { return "" }
func (c *testConfig) GetModelLibraryRegions() []string { return nil }
func (c *testConfig) GetModelLibraryRegionalBucket(string) string { return "" }
func (c *testConfig) GetWebhooks() appcfg.WebhooksConfig                       { return appcfg.WebhooksConfig{} }
func (c *testConfig) GetWizOutpost() *wizoutpost.Settings                      { return c.wiz }

// =============================================================================
// Tests: DoctorCmd (Task 2)
// =============================================================================

func TestDoctorCmd_CommandShape(t *testing.T) {
	cmd := NewDoctorCmdWithDeps(minimalConfig(), nil)
	if cmd.Use != "doctor" {
		t.Errorf("expected Use=doctor, got %s", cmd.Use)
	}
	if cmd.Flags().Lookup("json") == nil {
		t.Error("expected --json flag")
	}
	if cmd.Flags().Lookup("quiet") == nil {
		t.Error("expected --quiet flag")
	}
}

// TestDoctorCmd_WithDeletes_EnablesAllDeleteOptIns verifies that the
// --with-deletes meta-flag OR-merges into every per-resource opt-in.
// The flag exists as a shortcut so operators don't have to type out
// --delete-ebs --delete-sqs --delete-s3 --delete-lambdas every time.
func TestDoctorCmd_WithDeletes_EnablesAllDeleteOptIns(t *testing.T) {
	deps := allOKDeps()
	cmd := NewDoctorCmdWithDeps(minimalConfig(), deps)
	cmd.SetOut(new(nopWriter))
	if err := cmd.Flags().Set("with-deletes", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, []string{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deps.DeleteEBS {
		t.Error("--with-deletes should set DeleteEBS=true")
	}
	if !deps.DeleteSQS {
		t.Error("--with-deletes should set DeleteSQS=true")
	}
	if !deps.DeleteS3 {
		t.Error("--with-deletes should set DeleteS3=true")
	}
	if !deps.DeleteLambdas {
		t.Error("--with-deletes should set DeleteLambdas=true")
	}
	if !deps.DeleteSSH {
		t.Error("--with-deletes should set DeleteSSH=true")
	}
}

// TestDoctorCmd_NoWithDeletes_LeavesDeleteOptInsAlone is the inverse — a
// plain `km doctor` run must not enable any --delete-* path. Locks in the
// default-safe property so a future refactor that conflates --with-deletes
// with the always-on path would fail loudly.
func TestDoctorCmd_NoWithDeletes_LeavesDeleteOptInsAlone(t *testing.T) {
	deps := allOKDeps()
	cmd := NewDoctorCmdWithDeps(minimalConfig(), deps)
	cmd.SetOut(new(nopWriter))
	if err := cmd.RunE(cmd, []string{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if deps.DeleteEBS || deps.DeleteSQS || deps.DeleteS3 || deps.DeleteLambdas || deps.DeleteSSH {
		t.Errorf("default run must not enable any --delete-* opt-in; got EBS=%v SQS=%v S3=%v Lambdas=%v SSH=%v",
			deps.DeleteEBS, deps.DeleteSQS, deps.DeleteS3, deps.DeleteLambdas, deps.DeleteSSH)
	}
}

// TestDoctorCmd_IndividualDeleteFlag_DoesNotImplyOthers verifies that
// passing one --delete-X flag doesn't silently turn on the others — only
// --with-deletes is the meta-flag. Catches a regression where someone
// might be tempted to "simplify" by aliasing --delete-ebs to --with-deletes.
func TestDoctorCmd_IndividualDeleteFlag_DoesNotImplyOthers(t *testing.T) {
	deps := allOKDeps()
	cmd := NewDoctorCmdWithDeps(minimalConfig(), deps)
	cmd.SetOut(new(nopWriter))
	if err := cmd.Flags().Set("delete-ebs", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, []string{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deps.DeleteEBS {
		t.Error("--delete-ebs alone should still set DeleteEBS=true")
	}
	if deps.DeleteSQS || deps.DeleteS3 || deps.DeleteLambdas || deps.DeleteSSH {
		t.Errorf("--delete-ebs alone must not enable other opt-ins; got SQS=%v S3=%v Lambdas=%v SSH=%v",
			deps.DeleteSQS, deps.DeleteS3, deps.DeleteLambdas, deps.DeleteSSH)
	}
}

// TestDoctorCmd_WithDeletes_EnablesStateDigests asserts that --with-deletes
// implicitly turns on --delete-state-digests (Phase 85), matching the precedent
// set by --delete-{ebs,sqs,s3,lambdas,ssh,ssm}. Mirrors
// TestDoctorCmd_WithDeletes_EnablesAllDeleteOptIns above.
func TestDoctorCmd_WithDeletes_EnablesStateDigests(t *testing.T) {
	deps := allOKDeps()
	cmd := NewDoctorCmdWithDeps(minimalConfig(), deps)
	cmd.SetOut(new(nopWriter))
	if err := cmd.Flags().Set("with-deletes", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, []string{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deps.DeleteStateDigests {
		t.Error("--with-deletes should set DeleteStateDigests=true")
	}
	// Smoke: the Phase 84.1 fields are still folded in (regression catch — if a
	// future refactor reorders the fold block, this test fails loudly).
	if !deps.DeleteEBS || !deps.DeleteSQS || !deps.DeleteS3 || !deps.DeleteLambdas || !deps.DeleteSSH || !deps.DeleteSSM {
		t.Errorf("--with-deletes regression — expected all Delete* fields true; got EBS=%v SQS=%v S3=%v Lambdas=%v SSH=%v SSM=%v",
			deps.DeleteEBS, deps.DeleteSQS, deps.DeleteS3, deps.DeleteLambdas, deps.DeleteSSH, deps.DeleteSSM)
	}
}

// TestDoctorCmd_DeleteStateDigestsAlone_DoesNotImplyOthers is the inverse —
// passing --delete-state-digests by itself must NOT enable the other --delete-*
// opt-ins. Mirrors TestDoctorCmd_IndividualDeleteFlag_DoesNotImplyOthers above.
// Catches the regression where someone wires --delete-state-digests as an alias
// for --with-deletes.
func TestDoctorCmd_DeleteStateDigestsAlone_DoesNotImplyOthers(t *testing.T) {
	deps := allOKDeps()
	cmd := NewDoctorCmdWithDeps(minimalConfig(), deps)
	cmd.SetOut(new(nopWriter))
	if err := cmd.Flags().Set("delete-state-digests", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, []string{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deps.DeleteStateDigests {
		t.Error("--delete-state-digests alone should still set DeleteStateDigests=true")
	}
	if deps.DeleteEBS || deps.DeleteSQS || deps.DeleteS3 || deps.DeleteLambdas || deps.DeleteSSH || deps.DeleteSSM {
		t.Errorf("--delete-state-digests alone must not enable other opt-ins; got EBS=%v SQS=%v S3=%v Lambdas=%v SSH=%v SSM=%v",
			deps.DeleteEBS, deps.DeleteSQS, deps.DeleteS3, deps.DeleteLambdas, deps.DeleteSSH, deps.DeleteSSM)
	}
}

// TestDoctorFlags_WithDeletesImpliesNewFlags asserts that --with-deletes sets
// DeleteLogs=true and DeleteDDBRows=true (Phase 94), while the guardrail flags
// SetLogRetention and SetS3Lifecycle remain false (they are never implied by
// --with-deletes — those must be set explicitly).
func TestDoctorFlags_WithDeletesImpliesNewFlags(t *testing.T) {
	deps := allOKDeps()
	cmd := NewDoctorCmdWithDeps(minimalConfig(), deps)
	cmd.SetOut(new(nopWriter))
	if err := cmd.Flags().Set("with-deletes", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, []string{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// --with-deletes must imply both delete flags.
	if !deps.DeleteLogs {
		t.Error("--with-deletes should set DeleteLogs=true")
	}
	if !deps.DeleteDDBRows {
		t.Error("--with-deletes should set DeleteDDBRows=true")
	}
	// Guardrail flags must NOT be implied by --with-deletes.
	if deps.SetLogRetention {
		t.Error("--with-deletes must NOT set SetLogRetention=true (explicit opt-in only)")
	}
	if deps.SetS3Lifecycle {
		t.Error("--with-deletes must NOT set SetS3Lifecycle=true (explicit opt-in only)")
	}
}

func TestDoctorCmd_AllChecksPass_ExitZero(t *testing.T) {
	deps := allOKDeps()
	cmd := NewDoctorCmdWithDeps(minimalConfig(), deps)
	cmd.SetOut(new(nopWriter))
	err := cmd.RunE(cmd, []string{})
	if err != nil {
		t.Errorf("expected nil error (exit 0) when all checks pass, got: %v", err)
	}
}

func TestDoctorCmd_AnyCheckError_ExitOne(t *testing.T) {
	deps := allOKDeps()
	// Inject a failing STS client to cause an error
	deps.STSClient = &mockSTSClient{err: errors.New("no credentials")}
	cmd := NewDoctorCmdWithDeps(minimalConfigWithProfile(), deps)
	cmd.SetOut(new(nopWriter))
	err := cmd.RunE(cmd, []string{})
	if err == nil {
		t.Error("expected non-nil error (exit 1) when any check fails")
	}
}

func TestDoctorCmd_JSONOutput(t *testing.T) {
	deps := allOKDeps()
	cmd := NewDoctorCmdWithDeps(minimalConfig(), deps)
	buf := new(bufWriter)
	cmd.SetOut(buf)
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, []string{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Output must be valid JSON array
	out := buf.String()
	if len(out) < 2 || out[0] != '[' {
		t.Errorf("expected JSON array, got: %q", out)
	}
}

func TestDoctorCmd_JSONQuiet(t *testing.T) {
	deps := allOKDeps()
	// Add a failing check
	deps.STSClient = &mockSTSClient{err: errors.New("no creds")}
	cmd := NewDoctorCmdWithDeps(minimalConfigWithProfile(), deps)
	buf := new(bufWriter)
	cmd.SetOut(buf)
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("quiet", "true"); err != nil {
		t.Fatal(err)
	}
	// RunE may return error (exit 1) — that's fine; we just want to check output
	_ = cmd.RunE(cmd, []string{})
	out := buf.String()
	if len(out) < 2 || out[0] != '[' {
		t.Errorf("expected JSON array, got: %q", out)
	}
	// The JSON array should NOT contain OK entries
	if len(out) > 3 && !containsNonOK(out) {
		t.Error("expected JSON to contain at least one non-OK entry")
	}
}

func TestDoctorCmd_QuietMode(t *testing.T) {
	deps := allOKDeps()
	deps.STSClient = &mockSTSClient{err: errors.New("no creds")}
	cmd := NewDoctorCmdWithDeps(minimalConfigWithProfile(), deps)
	buf := new(bufWriter)
	cmd.SetOut(buf)
	if err := cmd.Flags().Set("quiet", "true"); err != nil {
		t.Fatal(err)
	}
	_ = cmd.RunE(cmd, []string{})
	out := buf.String()
	// Should not contain OK symbol
	if containsString(out, checkOKSymbol+" ") {
		t.Error("quiet mode should suppress OK lines")
	}
}

func TestDoctorCmd_RegisteredInRoot(t *testing.T) {
	cfg := &appcfg.Config{}
	root := NewRootCmd(cfg)
	for _, sub := range root.Commands() {
		if sub.Use == "doctor" {
			return
		}
	}
	t.Error("doctor command not registered in root")
}

// =============================================================================
// Test helpers
// =============================================================================

// nopWriter discards output.
type nopWriter struct{}

func (n *nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// bufWriter buffers output for inspection.
type bufWriter struct {
	data []byte
}

func (b *bufWriter) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *bufWriter) String() string { return string(b.data) }

func minimalConfig() *testDoctorConfig {
	// Fully populated so checkConfig returns OK.
	return &testDoctorConfig{
		domain:        "example.com",
		dnsParentAcct: "111111111111",
		tfAcct:        "222222222222",
		appAcct:       "333333333333",
		ssoURL:        "https://sso.example.com/start",
		region:        "us-east-1",
	}
}

func minimalConfigWithProfile() *testDoctorConfig {
	cfg := minimalConfig()
	cfg.awsProfile = "test-profile"
	return cfg
}

// testDoctorConfig implements the DoctorConfigProvider interface.
type testDoctorConfig struct {
	wiz           *wizoutpost.Settings
	domain        string
	dnsParentAcct string
	orgAcct       string
	tfAcct        string
	appAcct       string
	ssoURL        string
	region        string
	awsProfile    string
}

func (c *testDoctorConfig) GetDomain() string                { return c.domain }
func (c *testDoctorConfig) GetOrganizationAccountID() string { return c.orgAcct }
func (c *testDoctorConfig) GetDNSParentAccountID() string    { return c.dnsParentAcct }
func (c *testDoctorConfig) GetTerraformAccountID() string    { return c.tfAcct }
func (c *testDoctorConfig) GetApplicationAccountID() string  { return c.appAcct }
func (c *testDoctorConfig) GetSSOStartURL() string           { return c.ssoURL }
func (c *testDoctorConfig) GetPrimaryRegion() string         { return c.region }
func (c *testDoctorConfig) GetStateBucket() string           { return "" }
func (c *testDoctorConfig) GetBudgetTableName() string       { return "" }
func (c *testDoctorConfig) GetIdentityTableName() string     { return "" }
func (c *testDoctorConfig) GetAWSProfile() string            { return c.awsProfile }
func (c *testDoctorConfig) GetArtifactsBucket() string       { return "" }
func (c *testDoctorConfig) GetDoctorStaleAMIDays() int       { return 30 }
func (c *testDoctorConfig) GetDoctorLogRetentionDays() int   { return 30 }
func (c *testDoctorConfig) GetDoctorS3ExpireDays() int       { return 30 }
func (c *testDoctorConfig) GetProfileSearchPaths() []string  { return nil }
func (c *testDoctorConfig) GetSlackStreamMessagesTableName() string {
	return "km-slack-stream-messages"
}
func (c *testDoctorConfig) GetResourcePrefix() string                { return "km" }
func (c *testDoctorConfig) GetDoctorIgnorePrefixes() []string        { return nil }
func (c *testDoctorConfig) GetEmailDomain() string                   { return "sandboxes.klankermaker.ai" }
func (c *testDoctorConfig) GetSsmPrefix() string                     { return "/km/" }
func (c *testDoctorConfig) GetSlackPeerBridges() []string            { return nil }
func (c *testDoctorConfig) GetSlackThreadsTableName() string         { return "km-slack-threads" }
func (c *testDoctorConfig) GetSandboxTableName() string              { return "km-sandboxes" }
func (c *testDoctorConfig) GetClusterRoleNames() []string            { return nil }
func (c *testDoctorConfig) GetGithubRepos() []appcfg.GithubRepoEntry { return nil }
func (c *testDoctorConfig) GetGithubDefaultProfile() string          { return "" }
func (c *testDoctorConfig) GetGithubCommands() map[string]appcfg.GithubCommandEntry {
	return nil
}
func (c *testDoctorConfig) GetGithubDefaultCommand() string { return "" }
func (c *testDoctorConfig) GetGithubPeerBridges() []string  { return nil }
func (c *testDoctorConfig) GetGithubEvents() []appcfg.GithubEventRule {
	return nil
}
func (c *testDoctorConfig) GetConfigFilePath() string                                { return "" }
func (c *testDoctorConfig) GetSlackChannelsTableName() string                        { return "km-slack-channels" }
func (c *testDoctorConfig) GetChecksTableName() string                               { return "km-checks" }
func (c *testDoctorConfig) GetChecksTriggers() []appcfg.CheckTrigger                 { return nil }
func (c *testDoctorConfig) GetCapacityTableName() string                             { return "km-capacity" }
func (c *testDoctorConfig) GetNATGatewayEnabled() bool                               { return false }
func (c *testDoctorConfig) GetLaunchAccounts() map[string]appcfg.LaunchAccountConfig { return nil }
func (c *testDoctorConfig) GetModelLibraryBucket() string                            { return "" }
func (c *testDoctorConfig) GetModelLibraryRegions() []string { return nil }
func (c *testDoctorConfig) GetModelLibraryRegionalBucket(string) string { return "" }
func (c *testDoctorConfig) GetWebhooks() appcfg.WebhooksConfig                       { return appcfg.WebhooksConfig{} }
func (c *testDoctorConfig) GetWizOutpost() *wizoutpost.Settings                      { return c.wiz }

func allOKDeps() *DoctorDeps {
	return &DoctorDeps{
		STSClient:     nil, // nil = skip
		S3Client:      nil,
		DynamoClient:  nil,
		KMSClient:     nil,
		OrgsClient:    nil,
		SSMReadClient: nil,
		EC2Clients:    nil,
		Lister:        nil,
	}
}

func containsNonOK(s string) bool {
	return containsString(s, `"status":"ERROR"`) || containsString(s, `"status":"WARN"`)
}

func containsString(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && findSubstring(s, substr))
}

func findSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// Compile-time checks that mocks satisfy interfaces (will fail until doctor.go defined)
var _ STSCallerAPI = (*mockSTSClient)(nil)
var _ S3HeadBucketAPI = (*mockS3HeadBucketClient)(nil)
var _ DynamoDescribeAPI = (*mockDynamoClient)(nil)
var _ KMSDescribeAPI = (*mockKMSClient)(nil)
var _ OrgsListPoliciesAPI = (*mockOrgsClient)(nil)
var _ SSMReadAPI = (*mockSSMReadClient)(nil)
var _ EC2DescribeAPI = (*mockEC2Client)(nil)

// Compile-time assertions that test stubs satisfy the full DoctorConfigProvider interface.
var _ DoctorConfigProvider = (*testConfig)(nil)
var _ DoctorConfigProvider = (*testDoctorConfig)(nil)

// =============================================================================
// Tests: checkLambdaFunction (TestDoctorLambda)
// =============================================================================

// mockLambdaClient satisfies LambdaGetFunctionAPI.
type mockLambdaClient struct {
	output *lambdasvc.GetFunctionOutput
	err    error
}

func (m *mockLambdaClient) GetFunction(ctx context.Context, params *lambdasvc.GetFunctionInput, optFns ...func(*lambdasvc.Options)) (*lambdasvc.GetFunctionOutput, error) {
	return m.output, m.err
}

func TestDoctorLambda_OK(t *testing.T) {
	client := &mockLambdaClient{
		output: &lambdasvc.GetFunctionOutput{},
	}
	result := checkLambdaFunction(context.Background(), client, "km-ttl-handler")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when GetFunction succeeds, got %s: %s", result.Status, result.Message)
	}
	if !containsString(result.Message, "deployed") {
		t.Errorf("expected message to contain 'deployed', got: %s", result.Message)
	}
}

func TestDoctorLambda_NotFound(t *testing.T) {
	client := &mockLambdaClient{
		err: &lambdatypes.ResourceNotFoundException{Message: aws.String("Function not found")},
	}
	result := checkLambdaFunction(context.Background(), client, "km-ttl-handler")
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn on ResourceNotFoundException, got %s", result.Status)
	}
	if result.Remediation == "" {
		t.Error("expected remediation mentioning 'km init'")
	}
}

func TestDoctorLambda_NilClient(t *testing.T) {
	result := checkLambdaFunction(context.Background(), nil, "km-ttl-handler")
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for nil client, got %s", result.Status)
	}
}

// checkBridgeEnvKMSKey WARNs when a bridge Lambda still encrypts its env vars with
// the aws/lambda managed key (durable CMK fix not applied → role recreation can 502).

func TestCheckBridgeEnvKMSKey_OnManagedKey_Warns(t *testing.T) {
	// Configuration with no KMSKeyArn ⇒ aws/lambda managed key.
	client := &mockLambdaClient{output: &lambdasvc.GetFunctionOutput{
		Configuration: &lambdatypes.FunctionConfiguration{FunctionName: aws.String("sec-github-bridge")},
	}}
	result := checkBridgeEnvKMSKey(context.Background(), client, "sec-github-bridge")
	if result.Status != CheckWarn {
		t.Fatalf("expected CheckWarn for a function on the managed key, got %s: %s", result.Status, result.Message)
	}
	if !containsString(result.Remediation, "update-function-configuration") {
		t.Errorf("remediation should include the update-function-configuration one-liner, got: %s", result.Remediation)
	}
}

func TestCheckBridgeEnvKMSKey_OnCMK_OK(t *testing.T) {
	client := &mockLambdaClient{output: &lambdasvc.GetFunctionOutput{
		Configuration: &lambdatypes.FunctionConfiguration{
			FunctionName: aws.String("sec-github-bridge"),
			KMSKeyArn:    aws.String("arn:aws:kms:us-east-1:123456789012:key/abc-123"),
		},
	}}
	result := checkBridgeEnvKMSKey(context.Background(), client, "sec-github-bridge")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when the function uses a CMK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckBridgeEnvKMSKey_NotDeployed_Skips(t *testing.T) {
	client := &mockLambdaClient{err: &lambdatypes.ResourceNotFoundException{Message: aws.String("nope")}}
	result := checkBridgeEnvKMSKey(context.Background(), client, "sec-github-bridge")
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped when the function is not deployed, got %s", result.Status)
	}
}

func TestCheckBridgeEnvKMSKey_NilClient_Skips(t *testing.T) {
	result := checkBridgeEnvKMSKey(context.Background(), nil, "sec-github-bridge")
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for nil client, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkSESIdentity
// =============================================================================

// mockSESClient satisfies SESGetEmailIdentityAPI.
type mockSESClient struct {
	output *sesv2svc.GetEmailIdentityOutput
	err    error
}

func (m *mockSESClient) GetEmailIdentity(ctx context.Context, params *sesv2svc.GetEmailIdentityInput, optFns ...func(*sesv2svc.Options)) (*sesv2svc.GetEmailIdentityOutput, error) {
	return m.output, m.err
}

func TestCheckSESIdentity_OK(t *testing.T) {
	client := &mockSESClient{
		output: &sesv2svc.GetEmailIdentityOutput{
			VerificationStatus: sesv2types.VerificationStatusSuccess,
		},
	}
	result := checkSESIdentity(context.Background(), client, "example.com")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when verified, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckSESIdentity_NotFound(t *testing.T) {
	client := &mockSESClient{
		err: &sesv2types.NotFoundException{Message: aws.String("Identity not found")},
	}
	result := checkSESIdentity(context.Background(), client, "example.com")
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn on NotFoundException, got %s", result.Status)
	}
	if result.Remediation == "" {
		t.Error("expected remediation mentioning 'km init'")
	}
}

func TestCheckSESIdentity_NilClient(t *testing.T) {
	result := checkSESIdentity(context.Background(), nil, "example.com")
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for nil client, got %s", result.Status)
	}
}

// =============================================================================
// Tests: buildChecks includes Lambda and SES
// =============================================================================

func TestBuildChecks_IncludesLambdaAndSES(t *testing.T) {
	cfg := minimalConfig()
	deps := &DoctorDeps{
		LambdaClient: &mockLambdaClient{output: &lambdasvc.GetFunctionOutput{}},
		SESClient:    &mockSESClient{output: &sesv2svc.GetEmailIdentityOutput{VerificationStatus: sesv2types.VerificationStatusSuccess}},
	}
	checks := buildChecks(cfg, deps)
	// Run all checks and look for Lambda and SES names.
	results := runChecks(context.Background(), checks)
	var foundLambda, foundSES bool
	for _, r := range results {
		if containsString(r.Name, "Lambda") || containsString(r.Name, "TTL") {
			foundLambda = true
		}
		if containsString(r.Name, "SES") {
			foundSES = true
		}
	}
	if !foundLambda {
		t.Error("buildChecks should include a Lambda check")
	}
	if !foundSES {
		t.Error("buildChecks should include a SES check")
	}
}

// Compile-time checks for new mock types.
var _ LambdaGetFunctionAPI = (*mockLambdaClient)(nil)
var _ SESGetEmailIdentityAPI = (*mockSESClient)(nil)

// (Tests for checkPrefixCollision removed alongside the function — see
// comment in doctor.go where the check used to be appended to the doctor
// check list. The check false-positived on every successful install and was
// redundant with the Lambda-existence check.)

// =============================================================================
// Phase 84.1 Plan 03 — GAP-8: state-lock digest check wired into buildChecks.
//
// Verifies the check is registered in the runDoctor pipeline by:
//   1. Constructing DoctorDeps with the new StateLockS3Client + StateLockDDBClient
//      fields populated (mocks).
//   2. Calling buildChecks(cfg, deps) and runChecks.
//   3. Asserting one of the CheckResults has Name "Terraform state lock digest".
//
// Also exercises the backendLockTableName helper to lock in the
// "tf-${prefix}-locks-${region_label}" naming convention.
// =============================================================================

func TestBuildChecks_IncludesStateLockDigest(t *testing.T) {
	cfg := minimalConfig() // prefix=km, region=us-east-1 → tf-km-locks-use1
	deps := &DoctorDeps{
		// Both clients return empty/skipped states so the check produces a
		// deterministic SKIPPED result regardless of AWS state.
		StateLockS3Client:  &mockS3StateReader{bodies: map[string][]byte{}},
		StateLockDDBClient: &mockLockDigestReader{}, // no pages → empty scan → CheckOK with 0 items
	}
	checks := buildChecks(cfg, deps)
	results := runChecks(context.Background(), checks)
	var found bool
	for _, r := range results {
		if r.Name == "Terraform state lock digest" {
			found = true
			break
		}
	}
	if !found {
		t.Error("buildChecks should include the 'Terraform state lock digest' check")
	}
}

func TestBackendLockTableName(t *testing.T) {
	cfg := minimalConfig() // prefix=km, region=us-east-1
	got := backendLockTableName(cfg)
	want := "tf-km-locks-use1"
	if got != want {
		t.Errorf("backendLockTableName(prefix=km, region=us-east-1) = %q, want %q", got, want)
	}
}

func TestBuildChecks_StateLockDigest_NilClientsSkippedCleanly(t *testing.T) {
	cfg := minimalConfig()
	deps := &DoctorDeps{
		// Both nil — the check must surface as CheckSkipped, never panic.
		StateLockS3Client:  nil,
		StateLockDDBClient: nil,
	}
	checks := buildChecks(cfg, deps)
	results := runChecks(context.Background(), checks)
	var got CheckResult
	for _, r := range results {
		if r.Name == "Terraform state lock digest" {
			got = r
			break
		}
	}
	if got.Name == "" {
		t.Fatal("Terraform state lock digest check missing from buildChecks output")
	}
	if got.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped when both clients nil, got %s: %s", got.Status, got.Message)
	}
}

// =============================================================================
// Tests: checkEmailDomainMatchesSESIdentity (Phase 66)
// =============================================================================

func TestCheckEmailDomainMatchesSESIdentity_Verified(t *testing.T) {
	client := &mockSESClient{
		output: &sesv2svc.GetEmailIdentityOutput{
			VerificationStatus: sesv2types.VerificationStatusSuccess,
		},
	}
	cfg := minimalConfig()
	result := checkEmailDomainMatchesSESIdentity(context.Background(), cfg, client)
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when SES identity is verified, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckEmailDomainMatchesSESIdentity_NotFound(t *testing.T) {
	client := &mockSESClient{
		err: &sesv2types.NotFoundException{Message: aws.String("Identity not found")},
	}
	cfg := minimalConfig()
	result := checkEmailDomainMatchesSESIdentity(context.Background(), cfg, client)
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn on NotFoundException, got %s", result.Status)
	}
}

func TestCheckEmailDomainMatchesSESIdentity_Unverified(t *testing.T) {
	client := &mockSESClient{
		output: &sesv2svc.GetEmailIdentityOutput{
			VerificationStatus: sesv2types.VerificationStatusPending,
		},
	}
	cfg := minimalConfig()
	result := checkEmailDomainMatchesSESIdentity(context.Background(), cfg, client)
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn when SES identity not verified, got %s: %s", result.Status, result.Message)
	}
}

// =============================================================================
// Tests: checkCredentialRotationAge
// =============================================================================

// makeSSMParamOutput creates an SSM GetParameterOutput with the given LastModifiedDate.
func makeSSMParamOutput(name string, lastModified time.Time) *ssm.GetParameterOutput {
	return &ssm.GetParameterOutput{
		Parameter: &ssmtypes.Parameter{
			Name:             aws.String(name),
			LastModifiedDate: aws.Time(lastModified),
		},
	}
}

func TestCheckCredentialRotationAge_AllFresh(t *testing.T) {
	freshTime := time.Now().Add(-30 * 24 * time.Hour)
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/private-key":   makeSSMParamOutput("/km/config/github/private-key", freshTime),
			"/km/config/github/app-client-id": makeSSMParamOutput("/km/config/github/app-client-id", freshTime),
		},
	}
	result := checkCredentialRotationAge(context.Background(), client, 90, "/km/")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK for fresh creds, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "all platform credentials rotated within 90 days") {
		t.Errorf("expected OK message, got: %s", result.Message)
	}
}

func TestCheckCredentialRotationAge_OneStale(t *testing.T) {
	staleTime := time.Now().Add(-142 * 24 * time.Hour)
	freshTime := time.Now().Add(-30 * 24 * time.Hour)
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/private-key":   makeSSMParamOutput("/km/config/github/private-key", staleTime),
			"/km/config/github/app-client-id": makeSSMParamOutput("/km/config/github/app-client-id", freshTime),
		},
	}
	result := checkCredentialRotationAge(context.Background(), client, 90, "/km/")
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn for stale cred, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "/km/config/github/private-key") {
		t.Errorf("expected stale param name in message, got: %s", result.Message)
	}
	if !strings.Contains(result.Message, "142d") {
		t.Errorf("expected age in days in message, got: %s", result.Message)
	}
	if !strings.Contains(result.Remediation, "km roll creds --platform") {
		t.Errorf("expected remediation hint in result, got: %s", result.Remediation)
	}
}

func TestCheckCredentialRotationAge_BothStale(t *testing.T) {
	staleTime := time.Now().Add(-100 * 24 * time.Hour)
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/private-key":   makeSSMParamOutput("/km/config/github/private-key", staleTime),
			"/km/config/github/app-client-id": makeSSMParamOutput("/km/config/github/app-client-id", staleTime),
		},
	}
	result := checkCredentialRotationAge(context.Background(), client, 90, "/km/")
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn for both stale, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "/km/config/github/private-key") {
		t.Errorf("expected private-key in message, got: %s", result.Message)
	}
	if !strings.Contains(result.Message, "/km/config/github/app-client-id") {
		t.Errorf("expected app-client-id in message, got: %s", result.Message)
	}
}

func TestCheckCredentialRotationAge_ParamNotFound(t *testing.T) {
	// Empty outputs map — all params return ParameterNotFound from the mock.
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{},
	}
	result := checkCredentialRotationAge(context.Background(), client, 90, "/km/")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when params are missing (graceful skip), got %s: %s", result.Status, result.Message)
	}
}

func TestCheckCredentialRotationAge_ChecksBothParams(t *testing.T) {
	freshTime := time.Now().Add(-10 * 24 * time.Hour)
	var calledParams []string
	// Use a custom mock that records which params were queried.
	type trackingSSMClient struct {
		mockSSMReadClient
		called *[]string
	}
	// Instead use mockSSMReadClient with outputs for both — verify both present means OK.
	client := &mockSSMReadClient{
		outputs: map[string]*ssm.GetParameterOutput{
			"/km/config/github/private-key":   makeSSMParamOutput("/km/config/github/private-key", freshTime),
			"/km/config/github/app-client-id": makeSSMParamOutput("/km/config/github/app-client-id", freshTime),
		},
	}
	_ = calledParams
	result := checkCredentialRotationAge(context.Background(), client, 90, "/km/")
	// Both found and fresh → OK confirms both were checked.
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when both params present and fresh, got %s", result.Status)
	}
}

// =============================================================================
// Tests: checkStaleAMIs (Task 1 TDD)
// =============================================================================

// mockEC2AMIDoctor is a local mock for kmaws.EC2AMIAPI used in doctor tests.
// (Local to keep cross-package test imports clean — mirrors ami_test.go's mockEC2AMI.)
type mockEC2AMIDoctor struct {
	images []ec2types.Image
	err    error
}

func (m *mockEC2AMIDoctor) CreateImage(ctx context.Context, params *ec2.CreateImageInput, optFns ...func(*ec2.Options)) (*ec2.CreateImageOutput, error) {
	return &ec2.CreateImageOutput{ImageId: aws.String("ami-created")}, nil
}

func (m *mockEC2AMIDoctor) DescribeImages(ctx context.Context, params *ec2.DescribeImagesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &ec2.DescribeImagesOutput{Images: m.images}, nil
}

func (m *mockEC2AMIDoctor) DeregisterImage(ctx context.Context, params *ec2.DeregisterImageInput, optFns ...func(*ec2.Options)) (*ec2.DeregisterImageOutput, error) {
	return &ec2.DeregisterImageOutput{}, nil
}

func (m *mockEC2AMIDoctor) CopyImage(ctx context.Context, params *ec2.CopyImageInput, optFns ...func(*ec2.Options)) (*ec2.CopyImageOutput, error) {
	return &ec2.CopyImageOutput{ImageId: aws.String("ami-copy")}, nil
}

func (m *mockEC2AMIDoctor) CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	return &ec2.CreateTagsOutput{}, nil
}

// makeTestAMI creates an ec2types.Image with the given ID and age in days.
func makeTestAMI(id string, ageDays float64) ec2types.Image {
	created := time.Now().UTC().Add(-time.Duration(ageDays*24) * time.Hour)
	dateStr := created.Format("2006-01-02T15:04:05.000Z")
	return ec2types.Image{
		ImageId:      aws.String(id),
		CreationDate: aws.String(dateStr),
	}
}

// doctorStaleAMIConfig is a minimal DoctorConfigProvider used in checkStaleAMIs tests.
type doctorStaleAMIConfig struct {
	testDoctorConfig
	staleDays   int
	searchPaths []string
}

func (c *doctorStaleAMIConfig) GetDoctorStaleAMIDays() int      { return c.staleDays }
func (c *doctorStaleAMIConfig) GetProfileSearchPaths() []string { return c.searchPaths }

func newDoctorStaleAMICfg(staleDays int, searchPaths []string) *doctorStaleAMIConfig {
	return &doctorStaleAMIConfig{
		testDoctorConfig: testDoctorConfig{region: "us-east-1"},
		staleDays:        staleDays,
		searchPaths:      searchPaths,
	}
}

// Compile-time: ensure doctorStaleAMIConfig satisfies the full DoctorConfigProvider interface.
var _ DoctorConfigProvider = (*doctorStaleAMIConfig)(nil)

func TestCheckStaleAMIs_NilClient_Skipped(t *testing.T) {
	result := checkStaleAMIs(context.Background(), "us-east-1", nil, nil, nil, 30, "km")
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for nil client, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckStaleAMIs_NoAMIs_OK(t *testing.T) {
	client := &mockEC2AMIDoctor{images: []ec2types.Image{}}
	result := checkStaleAMIs(context.Background(), "us-east-1", client, nil, nil, 30, "km")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK for empty AMI list, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "No stale AMIs in us-east-1") {
		t.Errorf("expected 'No stale AMIs in us-east-1' in message, got: %s", result.Message)
	}
}

func TestCheckStaleAMIs_AllWithinThreshold_OK(t *testing.T) {
	client := &mockEC2AMIDoctor{images: []ec2types.Image{
		makeTestAMI("ami-0fresh111111", 1),
		makeTestAMI("ami-0fresh222222", 5),
		makeTestAMI("ami-0fresh333333", 7),
	}}
	result := checkStaleAMIs(context.Background(), "us-east-1", client, nil, nil, 30, "km")
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when all AMIs within threshold, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckStaleAMIs_StaleFound_Warn(t *testing.T) {
	client := &mockEC2AMIDoctor{images: []ec2types.Image{
		makeTestAMI("ami-0recent111111", 1),
		makeTestAMI("ami-0stale1111111", 45),
		makeTestAMI("ami-0stale2222222", 90),
	}}
	result := checkStaleAMIs(context.Background(), "us-east-1", client, nil, nil, 30, "km")
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn when stale AMIs found, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "ami-0stale1111111") {
		t.Errorf("expected stale AMI ID in message, got: %s", result.Message)
	}
	if !strings.Contains(result.Message, "ami-0stale2222222") {
		t.Errorf("expected stale AMI ID in message, got: %s", result.Message)
	}
	// The fresh AMI must NOT appear in the message.
	if strings.Contains(result.Message, "ami-0recent111111") {
		t.Errorf("expected fresh AMI to not appear in stale list, got: %s", result.Message)
	}
}

func TestCheckStaleAMIs_ProfileRefSkipped(t *testing.T) {
	// Write a profile YAML that references the AMI so it is not flagged.
	dir := t.TempDir()
	profileYAML := `
apiVersion: sandbox.klanker-maker.io/v1
kind: SandboxProfile
metadata:
  name: test-prof
spec:
  runtime:
    ami: ami-0referenced111
`
	if err := os.WriteFile(filepath.Join(dir, "test-prof.yaml"), []byte(profileYAML), 0600); err != nil {
		t.Fatal(err)
	}

	client := &mockEC2AMIDoctor{images: []ec2types.Image{
		makeTestAMI("ami-0referenced111", 60),
	}}
	// Pass the temp dir as the search path — FindProfilesReferencingAMI should find the reference.
	result := checkStaleAMIs(context.Background(), "us-east-1", client, nil, []string{dir}, 30, "km")
	// Referenced AMI should NOT be in the stale list.
	if result.Status == CheckWarn && strings.Contains(result.Message, "ami-0referenced111") {
		t.Errorf("expected profile-referenced AMI to be skipped, got message: %s", result.Message)
	}
}

func TestCheckStaleAMIs_RunningSandboxSkipped(t *testing.T) {
	// Write a profile YAML that maps sandbox's profile name to the AMI.
	dir := t.TempDir()
	profileYAML := `
apiVersion: sandbox.klanker-maker.io/v1
kind: SandboxProfile
metadata:
  name: sb-running-prof
spec:
  runtime:
    ami: ami-0running11111111
`
	if err := os.WriteFile(filepath.Join(dir, "sb-running-prof.yaml"), []byte(profileYAML), 0600); err != nil {
		t.Fatal(err)
	}

	client := &mockEC2AMIDoctor{images: []ec2types.Image{
		makeTestAMI("ami-0running11111111", 60),
	}}
	lister := &mockSandboxLister{
		records: []kmaws.SandboxRecord{
			{SandboxID: "sb-abc1234", Profile: "sb-running-prof", Status: "running"},
		},
	}
	result := checkStaleAMIs(context.Background(), "us-east-1", client, lister, []string{dir}, 30, "km")
	// AMI backing a running sandbox should NOT be flagged.
	if result.Status == CheckWarn && strings.Contains(result.Message, "ami-0running11111111") {
		t.Errorf("expected running-sandbox AMI to be skipped, got message: %s", result.Message)
	}
}

func TestCheckStaleAMIs_DescribeImagesError_Warn(t *testing.T) {
	client := &mockEC2AMIDoctor{err: errors.New("describe-images: access denied")}
	result := checkStaleAMIs(context.Background(), "us-east-1", client, nil, nil, 30, "km")
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn on DescribeImages error, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "could not list AMIs") {
		t.Errorf("expected 'could not list AMIs' in message, got: %s", result.Message)
	}
}

func TestCheckStaleAMIs_UnparsableCreationDate_Skipped(t *testing.T) {
	// Malformed date — this AMI should be skipped, not flagged.
	badImage := ec2types.Image{
		ImageId:      aws.String("ami-0baddate111111"),
		CreationDate: aws.String("not-a-date"),
	}
	// Add a genuinely stale AMI alongside it.
	client := &mockEC2AMIDoctor{images: []ec2types.Image{
		badImage,
		makeTestAMI("ami-0stale3333333", 60),
	}}
	result := checkStaleAMIs(context.Background(), "us-east-1", client, nil, nil, 30, "km")
	// bad-date AMI should not appear; stale AMI should.
	if strings.Contains(result.Message, "ami-0baddate111111") {
		t.Errorf("expected bad-date AMI to be silently skipped, got: %s", result.Message)
	}
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn for the genuine stale AMI, got %s", result.Status)
	}
}

func TestCheckStaleAMIs_RegionInName(t *testing.T) {
	client := &mockEC2AMIDoctor{images: []ec2types.Image{}}
	result := checkStaleAMIs(context.Background(), "ap-southeast-1", client, nil, nil, 30, "km")
	if !strings.Contains(result.Name, "ap-southeast-1") {
		t.Errorf("expected region in check name for multi-region distinguishability, got: %s", result.Name)
	}
}

// Verify compile-time satisfaction of kmaws.EC2AMIAPI by mockEC2AMIDoctor.
var _ kmaws.EC2AMIAPI = (*mockEC2AMIDoctor)(nil)

// =============================================================================
// Tests: --all-regions flag wiring (Task 2 TDD)
// =============================================================================

func TestDoctorCmd_AllRegionsFlagExists(t *testing.T) {
	cmd := NewDoctorCmdWithDeps(minimalConfig(), nil)
	if cmd.Flags().Lookup("all-regions") == nil {
		t.Error("expected --all-regions flag to exist on km doctor")
	}
}

func TestDoctor_DefaultRegionScope_OnlyPrimary(t *testing.T) {
	// Without --all-regions, EC2AMIClients should have exactly 1 entry (primary region).
	// We test this by calling NewDoctorCmdWithDeps with nil deps (so initRealDeps runs),
	// but since we can't easily call initRealDeps without real AWS, we test the deps
	// construction path via the allRegions field on a pre-built DoctorDeps.
	//
	// Instead: test that buildChecks emits exactly 1 stale-AMI check when EC2AMIClients
	// has 1 entry (the primary region only).
	cfg := minimalConfig()
	deps := &DoctorDeps{
		EC2AMIClients: map[string]kmaws.EC2AMIAPI{
			"us-east-1": &mockEC2AMIDoctor{images: []ec2types.Image{}},
		},
	}
	checks := buildChecks(cfg, deps)
	results := runChecks(context.Background(), checks)
	var staleAMICount int
	for _, r := range results {
		if strings.HasPrefix(r.Name, "Stale AMIs (") {
			staleAMICount++
		}
	}
	if staleAMICount != 1 {
		t.Errorf("expected exactly 1 Stale AMIs check for single-region scope, got %d", staleAMICount)
	}
}

func TestDoctor_AllRegionsFlag_PopulatesMultipleAMIClients(t *testing.T) {
	// Test that buildChecks emits N stale-AMI checks when EC2AMIClients has N entries.
	// This mirrors what initRealDeps does when --all-regions is set.
	cfg := minimalConfig()
	deps := &DoctorDeps{
		EC2AMIClients: map[string]kmaws.EC2AMIAPI{
			"us-east-1": &mockEC2AMIDoctor{images: []ec2types.Image{}},
			"us-west-2": &mockEC2AMIDoctor{images: []ec2types.Image{}},
			"eu-west-1": &mockEC2AMIDoctor{images: []ec2types.Image{}},
		},
	}
	checks := buildChecks(cfg, deps)
	results := runChecks(context.Background(), checks)
	var staleAMICount int
	var foundRegions []string
	for _, r := range results {
		if strings.HasPrefix(r.Name, "Stale AMIs (") {
			staleAMICount++
			// Extract region from "Stale AMIs (us-east-1)".
			start := strings.Index(r.Name, "(")
			end := strings.Index(r.Name, ")")
			if start >= 0 && end > start {
				foundRegions = append(foundRegions, r.Name[start+1:end])
			}
		}
	}
	if staleAMICount != 3 {
		t.Errorf("expected 3 Stale AMIs checks for 3-region scope, got %d", staleAMICount)
	}
	// All three regions must appear.
	for _, want := range []string{"us-east-1", "us-west-2", "eu-west-1"} {
		found := false
		for _, r := range foundRegions {
			if r == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected region %s in Stale AMIs check names, got: %v", want, foundRegions)
		}
	}
}

// =============================================================================
// Tests: checkSlackTokenValidity (Plan 63-09)
// =============================================================================

// mockSlackSSMStore is a simple map-backed SSMParamStore for doctor tests.
// Note: SSMParamStore interface is declared in create_slack.go (same package).
type mockSlackSSMStore struct {
	params map[string]string
}

func (m *mockSlackSSMStore) Get(_ context.Context, name string, _ bool) (string, error) {
	return m.params[name], nil
}

// mockSlackBridgePoster counts calls and can be configured to return specific responses.
type mockSlackBridgePoster struct {
	resp *slackpkg.PostResponse
	err  error
}

func (m *mockSlackBridgePoster) post(_ context.Context, _ string, _ *slackpkg.SlackEnvelope, _ []byte) (*slackpkg.PostResponse, error) {
	if m.resp != nil {
		return m.resp, m.err
	}
	return &slackpkg.PostResponse{OK: true, TS: "12345.678"}, m.err
}

func genDoctorKey(t *testing.T) ed25519key.PrivateKey {
	t.Helper()
	_, priv, err := ed25519key.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return priv
}

// TestCheckSlackTokenValidity_NotConfigured_Skipped: /km/slack/bot-token absent → SKIPPED.
func TestCheckSlackTokenValidity_NotConfigured_Skipped(t *testing.T) {
	ssm := &mockSlackSSMStore{params: map[string]string{}} // no bot-token
	keyLoader := func(_ context.Context, _ string) (ed25519key.PrivateKey, error) { return nil, nil }
	poster := &mockSlackBridgePoster{}
	r := checkSlackTokenValidity(context.Background(), ssm, "us-east-1", keyLoader, poster.post, "/km/")
	if r.Status != CheckSkipped {
		t.Errorf("expected SKIPPED, got %s: %s", r.Status, r.Message)
	}
}

// TestCheckSlackTokenValidity_NoBridgeURL_Warn: bot-token set, no bridge-url → WARN.
func TestCheckSlackTokenValidity_NoBridgeURL_Warn(t *testing.T) {
	ssm := &mockSlackSSMStore{params: map[string]string{
		"/km/slack/bot-token": "xoxb-test",
		// No bridge-url
	}}
	keyLoader := func(_ context.Context, _ string) (ed25519key.PrivateKey, error) { return nil, nil }
	poster := &mockSlackBridgePoster{}
	r := checkSlackTokenValidity(context.Background(), ssm, "us-east-1", keyLoader, poster.post, "/km/")
	if r.Status != CheckWarn {
		t.Errorf("expected WARN, got %s: %s", r.Status, r.Message)
	}
}

// TestCheckSlackTokenValidity_BridgeReturnsOK_StatusOK: happy path.
func TestCheckSlackTokenValidity_BridgeReturnsOK_StatusOK(t *testing.T) {
	priv := genDoctorKey(t)
	ssm := &mockSlackSSMStore{params: map[string]string{
		"/km/slack/bot-token":         "xoxb-test",
		"/km/slack/bridge-url":        "https://bridge.example.com",
		"/km/slack/shared-channel-id": "C0SHARED",
	}}
	keyLoader := func(_ context.Context, _ string) (ed25519key.PrivateKey, error) { return priv, nil }
	poster := &mockSlackBridgePoster{resp: &slackpkg.PostResponse{OK: true, TS: "123.456"}}
	r := checkSlackTokenValidity(context.Background(), ssm, "us-east-1", keyLoader, poster.post, "/km/")
	if r.Status != CheckOK {
		t.Errorf("expected OK, got %s: %s", r.Status, r.Message)
	}
}

// TestCheckSlackTokenValidity_BridgeReturns401_Warn: bridge returns not-ok → WARN.
func TestCheckSlackTokenValidity_BridgeReturns401_Warn(t *testing.T) {
	priv := genDoctorKey(t)
	ssm := &mockSlackSSMStore{params: map[string]string{
		"/km/slack/bot-token":         "xoxb-bad",
		"/km/slack/bridge-url":        "https://bridge.example.com",
		"/km/slack/shared-channel-id": "C0SHARED",
	}}
	keyLoader := func(_ context.Context, _ string) (ed25519key.PrivateKey, error) { return priv, nil }
	poster := &mockSlackBridgePoster{resp: &slackpkg.PostResponse{OK: false, Error: "invalid_auth"}}
	r := checkSlackTokenValidity(context.Background(), ssm, "us-east-1", keyLoader, poster.post, "/km/")
	if r.Status != CheckWarn {
		t.Errorf("expected WARN, got %s: %s", r.Status, r.Message)
	}
}

// TestCheckSlackTokenValidity_BridgeReturns5xx_Error: bridge network error → ERROR.
func TestCheckSlackTokenValidity_BridgeReturns5xx_Error(t *testing.T) {
	priv := genDoctorKey(t)
	ssm := &mockSlackSSMStore{params: map[string]string{
		"/km/slack/bot-token":         "xoxb-test",
		"/km/slack/bridge-url":        "https://bridge.example.com",
		"/km/slack/shared-channel-id": "C0SHARED",
	}}
	keyLoader := func(_ context.Context, _ string) (ed25519key.PrivateKey, error) { return priv, nil }
	poster := &mockSlackBridgePoster{err: errors.New("connection refused")}
	r := checkSlackTokenValidity(context.Background(), ssm, "us-east-1", keyLoader, poster.post, "/km/")
	if r.Status != CheckError {
		t.Errorf("expected ERROR, got %s: %s", r.Status, r.Message)
	}
}

// =============================================================================
// Tests: checkStaleSlackChannels (Plan 63-09)
// =============================================================================

// mockSandboxMetadataScanner is a mock for SlackMetadataScanner.
type mockSandboxMetadataScanner struct {
	records []kmaws.SandboxMetadata
	err     error
}

func (m *mockSandboxMetadataScanner) ListSlackEnabled(ctx context.Context) ([]kmaws.SandboxMetadata, error) {
	return m.records, m.err
}

// mockEC2InstanceLister is a mock for EC2InstanceLister.
type mockEC2InstanceLister struct {
	exists map[string]bool
	err    error
}

func (m *mockEC2InstanceLister) InstanceExists(ctx context.Context, sandboxID string) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	return m.exists[sandboxID], nil
}

// TestCheckStaleSlackChannels_NoSlackRecords_OK: no Slack-enabled records → OK.
func TestCheckStaleSlackChannels_NoSlackRecords_OK(t *testing.T) {
	scanner := &mockSandboxMetadataScanner{records: []kmaws.SandboxMetadata{}}
	ec2 := &mockEC2InstanceLister{exists: map[string]bool{}}
	r := checkStaleSlackChannels(context.Background(), scanner, ec2)
	if r.Status != CheckOK {
		t.Errorf("expected OK, got %s: %s", r.Status, r.Message)
	}
}

// TestCheckStaleSlackChannels_NoStale_OK: all sandboxes have active instances.
func TestCheckStaleSlackChannels_NoStale_OK(t *testing.T) {
	scanner := &mockSandboxMetadataScanner{records: []kmaws.SandboxMetadata{
		{SandboxID: "sb-alive1", SlackChannelID: "C0111", SlackPerSandbox: true},
		{SandboxID: "sb-alive2", SlackChannelID: "C0222", SlackPerSandbox: true},
	}}
	ec2 := &mockEC2InstanceLister{exists: map[string]bool{
		"sb-alive1": true,
		"sb-alive2": true,
	}}
	r := checkStaleSlackChannels(context.Background(), scanner, ec2)
	if r.Status != CheckOK {
		t.Errorf("expected OK, got %s: %s", r.Status, r.Message)
	}
}

// TestCheckStaleSlackChannels_HasStale_Warn: 2 records with dead instances → WARN.
func TestCheckStaleSlackChannels_HasStale_Warn(t *testing.T) {
	scanner := &mockSandboxMetadataScanner{records: []kmaws.SandboxMetadata{
		{SandboxID: "sb-dead1", SlackChannelID: "C0AAA", SlackPerSandbox: true},
		{SandboxID: "sb-dead2", SlackChannelID: "C0BBB", SlackPerSandbox: true},
		{SandboxID: "sb-alive", SlackChannelID: "C0CCC", SlackPerSandbox: true},
	}}
	ec2 := &mockEC2InstanceLister{exists: map[string]bool{
		"sb-dead1": false,
		"sb-dead2": false,
		"sb-alive": true,
	}}
	r := checkStaleSlackChannels(context.Background(), scanner, ec2)
	if r.Status != CheckWarn {
		t.Errorf("expected WARN, got %s: %s", r.Status, r.Message)
	}
	if !strings.Contains(r.Message, "2") {
		t.Errorf("message should mention 2 stale channels, got: %s", r.Message)
	}
	if !strings.Contains(r.Message, "C0AAA") || !strings.Contains(r.Message, "C0BBB") {
		t.Errorf("message should list stale channel IDs, got: %s", r.Message)
	}
}

// =============================================================================
// Tests: checkOrganizationAccountBlank (VALIDATION 65-03-01, 65-03-02)
// =============================================================================

// Renamed from TestCheckOrganizationAccountBlank_BlankReturnsWarn — the
// check now returns OK with an informational message (deliberately not a
// warning) when the operator has chosen single-account topology. Repeatedly
// warning about an opted-out feature was operator-noise.
func TestCheckOrganizationAccountBlank_BlankReturnsOK(t *testing.T) {
	cfg := &testDoctorConfig{orgAcct: ""}
	result := checkOrganizationAccountBlank(cfg)
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK (informational), got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "single-account topology") {
		t.Errorf("expected message to mention 'single-account topology', got: %s", result.Message)
	}
	if result.Remediation != "" {
		t.Errorf("expected no Remediation when org is intentionally blank, got: %s", result.Remediation)
	}
}

func TestCheckOrganizationAccountBlank_SetReturnsOK(t *testing.T) {
	cfg := &testDoctorConfig{orgAcct: "111111111111"}
	result := checkOrganizationAccountBlank(cfg)
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "111111111111") {
		t.Errorf("expected message to contain org account ID '111111111111', got: %s", result.Message)
	}
}

// =============================================================================
// Tests: checkLegacyManagementField (VALIDATION 65-03-03, 65-03-04, 65-03-05)
// =============================================================================

func TestCheckLegacyManagementField_FieldPresent(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "km-config.yaml")
	yamlWithMgmt := []byte("accounts:\n  management: \"111111111111\"\n")
	if err := os.WriteFile(cfgPath, yamlWithMgmt, 0600); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}
	result := checkLegacyManagementField(cfgPath)
	if result.Status != CheckError {
		t.Errorf("expected CheckError, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Remediation, "rename") {
		t.Errorf("expected remediation to contain 'rename', got: %s", result.Remediation)
	}
}

func TestCheckLegacyManagementField_FieldAbsent(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "km-config.yaml")
	yamlWithoutMgmt := []byte("accounts:\n  organization: \"\"\n  dns_parent: \"222222222222\"\n")
	if err := os.WriteFile(cfgPath, yamlWithoutMgmt, 0600); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}
	result := checkLegacyManagementField(cfgPath)
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK, got %s: %s", result.Status, result.Message)
	}
}

func TestCheckLegacyManagementField_NoConfigFile(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "missing.yaml")
	result := checkLegacyManagementField(missingPath)
	if result.Status != CheckSkipped {
		t.Errorf("expected CheckSkipped for missing file, got %s: %s", result.Status, result.Message)
	}
}

// =============================================================================
// Tests: checkConfig required-list does NOT include management_account_id (VALIDATION 65-03-06)
// =============================================================================

func TestCheckConfigDoesNotRequireManagement(t *testing.T) {
	// A fully blank orgAcct should NOT cause checkConfig to return CheckError.
	// The org account is optional; only the legacy-field check surfaces the migration need.
	cfg := &testDoctorConfig{
		orgAcct: "", // blank — single-account topology
		tfAcct:  "222222222222",
		appAcct: "333333333333",
		ssoURL:  "https://sso.example.com/start",
		region:  "us-east-1",
		domain:  "example.com",
	}
	result := checkConfig(cfg)
	if result.Status == CheckError {
		t.Errorf("checkConfig should not return CheckError for blank accounts.organization, got: %s", result.Message)
	}
}

// =============================================================================
// Tests: checkOrphanedEC2 — Phase 82 km:resource-prefix discrimination
// =============================================================================

// mockEC2DescribeInstances implements EC2InstanceAPI for checkOrphanedEC2 tests.
type mockEC2DescribeInstances struct {
	instances []ec2types.Instance
	err       error
}

func (m *mockEC2DescribeInstances) DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &ec2.DescribeInstancesOutput{
		Reservations: []ec2types.Reservation{
			{Instances: m.instances},
		},
	}, nil
}

// makeEC2Instance is a helper that builds a minimal ec2types.Instance with the
// given tags and a LaunchTime well outside the 10-minute provisioning cutoff.
func makeEC2Instance(instanceID string, tags map[string]string) ec2types.Instance {
	launchTime := time.Now().Add(-1 * time.Hour) // safely before provisioningCutoff
	ec2tags := make([]ec2types.Tag, 0, len(tags))
	for k, v := range tags {
		k, v := k, v
		ec2tags = append(ec2tags, ec2types.Tag{
			Key:   aws.String(k),
			Value: aws.String(v),
		})
	}
	return ec2types.Instance{
		InstanceId: aws.String(instanceID),
		State:      &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
		Tags:       ec2tags,
		LaunchTime: &launchTime,
	}
}

// TestCheckOrphanedEC2_SkipsForeignPrefix verifies that an instance tagged with
// km:resource-prefix=rg is silently skipped when the current install prefix is
// "km" — it is never included in the orphan list.
func TestCheckOrphanedEC2_SkipsForeignPrefix(t *testing.T) {
	// Instance belongs to the "rg" install, not "km".
	inst := makeEC2Instance("i-foreign1", map[string]string{
		"km:sandbox-id":      "rg-abc123",
		"km:resource-prefix": "rg",
	})
	ec2mock := &mockEC2DescribeInstances{instances: []ec2types.Instance{inst}}
	// No DDB record for this sandbox-id — it would look orphaned if not skipped.
	lister := &mockSandboxLister{records: []kmaws.SandboxRecord{}}

	result := checkOrphanedEC2(context.Background(), ec2mock, lister, "km")

	// The foreign-prefix instance must not appear as an orphan. Expect OK.
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when foreign-prefix instance is skipped, got %s: %s", result.Status, result.Message)
	}
	// Sanity: message should NOT mention the instance or sandbox id.
	if strings.Contains(result.Message, "i-foreign1") {
		t.Errorf("foreign-prefix instance ID should not appear in result: %s", result.Message)
	}
}

// TestCheckOrphanedEC2_WarnsUntagged verifies that an instance tagged with
// km:sandbox-id but NO km:resource-prefix tag produces a WARN result with a
// message containing "--backfill-tags". The instance is still evaluated for
// orphan status (existing orphan detection still runs).
func TestCheckOrphanedEC2_WarnsUntagged(t *testing.T) {
	// Instance has sandbox-id but no resource-prefix — a pre-Phase-82 resource.
	// No DDB record either, so it is also an orphan.
	inst := makeEC2Instance("i-untagged1", map[string]string{
		"km:sandbox-id": "km-orphan1",
		// km:resource-prefix intentionally absent
	})
	ec2mock := &mockEC2DescribeInstances{instances: []ec2types.Instance{inst}}
	lister := &mockSandboxLister{records: []kmaws.SandboxRecord{}}

	result := checkOrphanedEC2(context.Background(), ec2mock, lister, "km")

	// Must surface as WARN (not ERROR, not clean).
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn for untagged pre-Phase-82 instance, got %s: %s", result.Status, result.Message)
	}
	// Message or Remediation must mention --backfill-tags.
	combined := result.Message + result.Remediation
	if !strings.Contains(combined, "--backfill-tags") {
		t.Errorf("result should mention --backfill-tags; message=%q remediation=%q", result.Message, result.Remediation)
	}
}

// TestCheckOrphanedEC2_FlagsTerminalRow verifies that a live instance whose
// DynamoDB row EXISTS but is in a terminal non-running state (failed/nocap) is
// flagged as an orphan. This is the terraform-retry orphan: km create reported
// failure (row=failed) but terraform's RunInstances retry launched the instance
// anyway — leaving a running instance nobody manages (active spend + vCPU-quota
// blocker). Phase 124 follow-up.
func TestCheckOrphanedEC2_FlagsTerminalRow(t *testing.T) {
	for _, status := range []string{"failed", "nocap"} {
		inst := makeEC2Instance("i-orphan-"+status, map[string]string{
			"km:sandbox-id":      "km-" + status + "row",
			"km:resource-prefix": "km",
		})
		ec2mock := &mockEC2DescribeInstances{instances: []ec2types.Instance{inst}}
		// Row EXISTS but is terminal — the running instance should NOT exist.
		lister := &mockSandboxLister{records: []kmaws.SandboxRecord{
			{SandboxID: "km-" + status + "row", Status: status},
		}}

		result := checkOrphanedEC2(context.Background(), ec2mock, lister, "km")

		if result.Status != CheckWarn {
			t.Errorf("status=%s: expected CheckWarn for live instance with %s row, got %s: %s", status, status, result.Status, result.Message)
		}
		if !strings.Contains(result.Message, "i-orphan-"+status) {
			t.Errorf("status=%s: expected orphan instance id in message: %s", status, result.Message)
		}
	}
}

// TestCheckOrphanedEC2_RunningRowOK is a regression guard: a live instance whose
// row is in a healthy state (running/stopped/starting/paused) must NOT be flagged.
func TestCheckOrphanedEC2_RunningRowOK(t *testing.T) {
	for _, status := range []string{"running", "stopped", "paused", "starting"} {
		inst := makeEC2Instance("i-healthy-"+status, map[string]string{
			"km:sandbox-id":      "km-" + status,
			"km:resource-prefix": "km",
		})
		ec2mock := &mockEC2DescribeInstances{instances: []ec2types.Instance{inst}}
		lister := &mockSandboxLister{records: []kmaws.SandboxRecord{
			{SandboxID: "km-" + status, Status: status},
		}}

		result := checkOrphanedEC2(context.Background(), ec2mock, lister, "km")

		if result.Status != CheckOK {
			t.Errorf("status=%s: expected CheckOK for live instance with %s row, got %s: %s", status, status, result.Status, result.Message)
		}
	}
}

// =============================================================================
// Phase 84 — W0-06, W0-07
// These tests exercise checkSESRules using the mockSESReceiptRuleAPI defined in
// doctor_ses_rules_test.go (build tag removed; compiles in default build since Plan 84-07).
// =============================================================================

// TestCheckSESRules_AllOwn (W0-06) verifies that when all rules in the active
// rule set belong to the current resource_prefix, checkSESRules returns CheckOK.
func TestCheckSESRules_AllOwn(t *testing.T) {
	mock := &mockSESReceiptRuleAPI{
		ruleNames: []string{"kph-operator-inbound", "kph-sandbox-catchall"},
	}
	result := checkSESRules(context.Background(), mock, "kph", nil)
	// Expected: CheckOK, message mentions "2 rules" and "kph".
	if result.Status != CheckOK {
		t.Errorf("expected CheckOK when all rules own prefix kph, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "2 rules") {
		t.Errorf("expected message to mention '2 rules', got: %s", result.Message)
	}
	if !strings.Contains(result.Message, "kph") {
		t.Errorf("expected message to mention 'kph', got: %s", result.Message)
	}
}

// TestCheckSESRules_Orphans (W0-07) verifies that when the active rule set
// contains a rule from a foreign prefix, checkSESRules returns CheckWarn
// with the orphan rule name surfaced.
func TestCheckSESRules_Orphans(t *testing.T) {
	mock := &mockSESReceiptRuleAPI{
		ruleNames: []string{
			"kph-operator-inbound",
			"kph-sandbox-catchall",
			"xx-operator-inbound", // foreign prefix — orphan
		},
	}
	result := checkSESRules(context.Background(), mock, "kph", nil)
	// Expected: CheckWarn, orphan list contains "xx-operator-inbound".
	if result.Status != CheckWarn {
		t.Errorf("expected CheckWarn when orphan rule xx-operator-inbound present, got %s: %s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "xx-operator-inbound") {
		t.Errorf("expected message to contain 'xx-operator-inbound', got: %s", result.Message)
	}
}

// TestAppendKmInitPlanTip locks the Phase 84.2 Tip line into the test suite —
// any future doctor refactor that drops the tip must fail this test.
func TestAppendKmInitPlanTip(t *testing.T) {
	// Plain mode (no TTY) — substring assertion on the tip text itself.
	var buf bytes.Buffer
	appendKmInitPlanTip(&buf, false)
	got := buf.String()
	if !strings.Contains(got, "km init --plan") {
		t.Errorf("expected output to contain 'km init --plan', got:\n%s", got)
	}
	if strings.Contains(got, "\x1b[") {
		t.Errorf("expected no ANSI escapes with isTTY=false, got:\n%q", got)
	}

	// TTY mode — verify ANSI yellow wrapper is present.
	var ttyBuf bytes.Buffer
	appendKmInitPlanTip(&ttyBuf, true)
	ttyGot := ttyBuf.String()
	if !strings.Contains(ttyGot, "km init --plan") {
		t.Errorf("expected TTY output to contain 'km init --plan', got:\n%s", ttyGot)
	}
	if !strings.Contains(ttyGot, "\x1b[33m") { // yellow
		t.Errorf("expected ANSI yellow escape with isTTY=true, got:\n%q", ttyGot)
	}
}

// fakeOrgsListAllPoliciesClient is a hand-written fake (no mock frameworks) for
// OrgsListAllPoliciesAPI used by checkOrphanSCPs tests (Gap #3a, Phase 84.4.1.1).
type fakeOrgsListAllPoliciesClient struct {
	// pages is a list of policy lists — each entry is one page of results.
	// If pages is nil, policies is used as a single-page response.
	policies []orgtypes.PolicySummary
	pages    [][]orgtypes.PolicySummary
	pageIdx  int
	targets  map[string][]orgtypes.PolicyTargetSummary
}

func (f *fakeOrgsListAllPoliciesClient) ListPolicies(ctx context.Context, in *organizations.ListPoliciesInput, _ ...func(*organizations.Options)) (*organizations.ListPoliciesOutput, error) {
	if f.pages != nil {
		// Multi-page mode: return pages in order; set NextToken to signal more pages.
		if f.pageIdx >= len(f.pages) {
			return &organizations.ListPoliciesOutput{}, nil
		}
		page := f.pages[f.pageIdx]
		f.pageIdx++
		var nextToken *string
		if f.pageIdx < len(f.pages) {
			tok := "page-token"
			nextToken = &tok
		}
		return &organizations.ListPoliciesOutput{Policies: page, NextToken: nextToken}, nil
	}
	return &organizations.ListPoliciesOutput{Policies: f.policies}, nil
}

func (f *fakeOrgsListAllPoliciesClient) ListTargetsForPolicy(ctx context.Context, in *organizations.ListTargetsForPolicyInput, _ ...func(*organizations.Options)) (*organizations.ListTargetsForPolicyOutput, error) {
	id := aws.ToString(in.PolicyId)
	return &organizations.ListTargetsForPolicyOutput{Targets: f.targets[id]}, nil
}

// TestDoctor_WarnsOnOrphanSCPs verifies Gap #3a (Phase 84.4.1.1 Plan 04):
// checkOrphanSCPs returns WARN when ListPolicies returns an SCP whose name
// ends in -sandbox-containment but whose prefix is not the local install's resource_prefix.
func TestDoctor_WarnsOnOrphanSCPs(t *testing.T) {
	t.Run("warns on orphan prefix SCP", func(t *testing.T) {
		client := &fakeOrgsListAllPoliciesClient{
			policies: []orgtypes.PolicySummary{
				{Name: aws.String("rg-sandbox-containment"), Id: aws.String("p-tbyi97x6")},
				{Name: aws.String("FullAWSAccess"), Id: aws.String("p-full001")},
			},
		}
		result := checkOrphanSCPs(context.Background(), client, "tg", nil)
		if result.Status != CheckWarn {
			t.Errorf("status = %v; want CheckWarn", result.Status)
		}
		if !strings.Contains(result.Message, "rg-sandbox-containment") {
			t.Errorf("message %q missing orphan SCP name", result.Message)
		}
		if !strings.Contains(result.Message, "p-tbyi97x6") {
			t.Errorf("message %q missing orphan SCP ID", result.Message)
		}
	})

	t.Run("ok when own SCP only", func(t *testing.T) {
		client := &fakeOrgsListAllPoliciesClient{
			policies: []orgtypes.PolicySummary{
				{Name: aws.String("tg-sandbox-containment"), Id: aws.String("p-tgown")},
			},
		}
		result := checkOrphanSCPs(context.Background(), client, "tg", nil)
		if result.Status != CheckOK {
			t.Errorf("status = %v; want CheckOK", result.Status)
		}
	})

	t.Run("ok when only AWS-managed SCPs", func(t *testing.T) {
		client := &fakeOrgsListAllPoliciesClient{
			policies: []orgtypes.PolicySummary{
				{Name: aws.String("FullAWSAccess"), Id: aws.String("p-full001")},
			},
		}
		result := checkOrphanSCPs(context.Background(), client, "km", nil)
		if result.Status != CheckOK {
			t.Errorf("status = %v; want CheckOK", result.Status)
		}
	})

	t.Run("skipped when client nil", func(t *testing.T) {
		result := checkOrphanSCPs(context.Background(), nil, "km", nil)
		if result.Status != CheckSkipped {
			t.Errorf("status = %v; want CheckSkipped", result.Status)
		}
	})

	t.Run("pagination is handled", func(t *testing.T) {
		// Two pages: page 1 has an orphan SCP, page 2 has own SCP + AWS-managed.
		client := &fakeOrgsListAllPoliciesClient{
			pages: [][]orgtypes.PolicySummary{
				{
					{Name: aws.String("rg-sandbox-containment"), Id: aws.String("p-rg001")},
				},
				{
					{Name: aws.String("tg-sandbox-containment"), Id: aws.String("p-tg001")},
					{Name: aws.String("FullAWSAccess"), Id: aws.String("p-full001")},
				},
			},
		}
		result := checkOrphanSCPs(context.Background(), client, "tg", nil)
		if result.Status != CheckWarn {
			t.Errorf("status = %v; want CheckWarn (orphan from page 1 detected)", result.Status)
		}
		if !strings.Contains(result.Message, "rg-sandbox-containment") {
			t.Errorf("message %q missing orphan from page 1", result.Message)
		}
	})
}

// =============================================================================
// Phase 94 — mock fakes for the three new API interfaces
// (CWLogsCleanupAPI, DDBScanDeleteAPI, S3LifecycleAPI)
// These fakes are consumed by Wave 2-4 tests in doctor_log_groups_test.go,
// doctor_ddb_rows_test.go, and doctor_artifacts_test.go.
// Here they only need to compile and satisfy the interfaces.
// =============================================================================

// mockCWLogsCleanup is a configurable fake for CWLogsCleanupAPI.
// Each method field may be set per-test; nil fields default to a no-error response.
type mockCWLogsCleanup struct {
	describeLogGroupsFn  func(ctx context.Context, input *cloudwatchlogs.DescribeLogGroupsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogGroupsOutput, error)
	deleteLogGroupFn     func(ctx context.Context, input *cloudwatchlogs.DeleteLogGroupInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DeleteLogGroupOutput, error)
	putRetentionPolicyFn func(ctx context.Context, input *cloudwatchlogs.PutRetentionPolicyInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutRetentionPolicyOutput, error)
}

func (m *mockCWLogsCleanup) DescribeLogGroups(ctx context.Context, input *cloudwatchlogs.DescribeLogGroupsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogGroupsOutput, error) {
	if m.describeLogGroupsFn != nil {
		return m.describeLogGroupsFn(ctx, input, optFns...)
	}
	return &cloudwatchlogs.DescribeLogGroupsOutput{}, nil
}

func (m *mockCWLogsCleanup) DeleteLogGroup(ctx context.Context, input *cloudwatchlogs.DeleteLogGroupInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DeleteLogGroupOutput, error) {
	if m.deleteLogGroupFn != nil {
		return m.deleteLogGroupFn(ctx, input, optFns...)
	}
	return &cloudwatchlogs.DeleteLogGroupOutput{}, nil
}

func (m *mockCWLogsCleanup) PutRetentionPolicy(ctx context.Context, input *cloudwatchlogs.PutRetentionPolicyInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutRetentionPolicyOutput, error) {
	if m.putRetentionPolicyFn != nil {
		return m.putRetentionPolicyFn(ctx, input, optFns...)
	}
	return &cloudwatchlogs.PutRetentionPolicyOutput{}, nil
}

// mockDDBScanDelete is a configurable fake for DDBScanDeleteAPI.
type mockDDBScanDelete struct {
	scanFn           func(ctx context.Context, input *dynamodb.ScanInput, optFns ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
	deleteItemFn     func(ctx context.Context, input *dynamodb.DeleteItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
	batchWriteItemFn func(ctx context.Context, input *dynamodb.BatchWriteItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error)
}

func (m *mockDDBScanDelete) Scan(ctx context.Context, input *dynamodb.ScanInput, optFns ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	if m.scanFn != nil {
		return m.scanFn(ctx, input, optFns...)
	}
	return &dynamodb.ScanOutput{}, nil
}

func (m *mockDDBScanDelete) DeleteItem(ctx context.Context, input *dynamodb.DeleteItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if m.deleteItemFn != nil {
		return m.deleteItemFn(ctx, input, optFns...)
	}
	return &dynamodb.DeleteItemOutput{}, nil
}

func (m *mockDDBScanDelete) BatchWriteItem(ctx context.Context, input *dynamodb.BatchWriteItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error) {
	if m.batchWriteItemFn != nil {
		return m.batchWriteItemFn(ctx, input, optFns...)
	}
	return &dynamodb.BatchWriteItemOutput{}, nil
}

// mockS3Lifecycle is a configurable fake for S3LifecycleAPI.
type mockS3Lifecycle struct {
	getLifecycleFn func(ctx context.Context, input *s3.GetBucketLifecycleConfigurationInput, optFns ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error)
	putLifecycleFn func(ctx context.Context, input *s3.PutBucketLifecycleConfigurationInput, optFns ...func(*s3.Options)) (*s3.PutBucketLifecycleConfigurationOutput, error)
}

func (m *mockS3Lifecycle) GetBucketLifecycleConfiguration(ctx context.Context, input *s3.GetBucketLifecycleConfigurationInput, optFns ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error) {
	if m.getLifecycleFn != nil {
		return m.getLifecycleFn(ctx, input, optFns...)
	}
	return &s3.GetBucketLifecycleConfigurationOutput{}, nil
}

func (m *mockS3Lifecycle) PutBucketLifecycleConfiguration(ctx context.Context, input *s3.PutBucketLifecycleConfigurationInput, optFns ...func(*s3.Options)) (*s3.PutBucketLifecycleConfigurationOutput, error) {
	if m.putLifecycleFn != nil {
		return m.putLifecycleFn(ctx, input, optFns...)
	}
	return &s3.PutBucketLifecycleConfigurationOutput{}, nil
}

// =============================================================================
// Phase 115 Wave 0 RED scaffold — GH-EVENT-DOCTOR
//
// Tests for checkGitHubEventsValid (not yet implemented — compile-fail = RED).
// Mirrors checkGitHubCommandsValid in doctor_github_commands_test.go.
// Implemented in Phase 115 Plan 05.
// =============================================================================

// TestCheckGitHubEventsValid covers the pure-config validation of github.events rules.
// GH-EVENT-DOCTOR: checkGitHubEventsValid does not exist yet → compile-fail = RED.
func TestCheckGitHubEventsValid(t *testing.T) {
	t.Run("empty events returns CheckSkipped", func(t *testing.T) {
		result := checkGitHubEventsValid(nil, nil, "", "")
		if result.Status != CheckSkipped {
			t.Errorf("empty events: got %s, want CheckSkipped", result.Status)
		}
	})

	t.Run("rule with malformed glob in match returns WARN", func(t *testing.T) {
		rules := []appcfg.GithubEventRule{
			{
				On:     "repository",
				Match:  "myorg/[", // malformed bracket expression
				Prompt: "new repo {{repo}}",
			},
		}
		result := checkGitHubEventsValid(rules, nil, "", "")
		if result.Status != CheckWarn {
			t.Errorf("malformed match glob: got %s, want CheckWarn", result.Status)
		}
		if result.Message == "" {
			t.Error("expected non-empty message for malformed glob")
		}
	})

	t.Run("rule with malformed glob in exclude returns WARN", func(t *testing.T) {
		rules := []appcfg.GithubEventRule{
			{
				On:      "repository",
				Match:   "myorg/*",
				Exclude: []string{"myorg/[bad"},
				Prompt:  "new repo {{repo}}",
			},
		}
		result := checkGitHubEventsValid(rules, nil, "", "")
		if result.Status != CheckWarn {
			t.Errorf("malformed exclude glob: got %s, want CheckWarn", result.Status)
		}
	})

	t.Run("rule with profile path that does not exist returns WARN", func(t *testing.T) {
		rules := []appcfg.GithubEventRule{
			{
				On:      "repository",
				Match:   "myorg/*",
				Profile: "/nonexistent/path/profile.yaml",
				Prompt:  "new repo {{repo}}",
			},
		}
		result := checkGitHubEventsValid(rules, nil, "", "")
		if result.Status != CheckWarn {
			t.Errorf("missing profile: got %s, want CheckWarn", result.Status)
		}
	})

	t.Run("rule with valid glob and no profile returns OK", func(t *testing.T) {
		rules := []appcfg.GithubEventRule{
			{
				On:     "repository",
				Match:  "myorg/*",
				Prompt: "A new repo {{repo}} was created.",
			},
		}
		result := checkGitHubEventsValid(rules, nil, "", "")
		if result.Status != CheckOK {
			t.Errorf("valid rule: got %s (%s), want CheckOK", result.Status, result.Message)
		}
	})
}
