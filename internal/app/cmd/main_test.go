package cmd

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/whereiskurt/klanker-maker/internal/app/config"
	kmaws "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/modellib"
)

// testFailFastAWSConfig returns a minimal aws.Config whose credential provider
// errors immediately (no network, no SSO token refresh). Any AWS API call that
// tries to retrieve credentials will fail in microseconds rather than hitting
// real AWS endpoints or blocking on SSO refresh.
//
// We return (config, nil) — not (config, error) — because call sites such as
// ResolveSandboxID branch on the LoadAWSConfig error vs. proceeding. Returning
// a valid config that fails only at *API-call* time mirrors exactly what happens
// in production when credentials are unavailable, and lets the fast-path
// pattern-match in ResolveSandboxID still trigger correctly.
func testFailFastAWSConfig() awssdk.Config {
	return awssdk.Config{
		Region: "us-east-1",
		Credentials: awssdk.CredentialsProviderFunc(func(ctx context.Context) (awssdk.Credentials, error) {
			return awssdk.Credentials{}, errors.New("test: no real AWS credentials (fast-fail seam)")
		}),
	}
}

// TestMain zeroes the package's sleep seam for the entire cmd test binary.
//
// internal/app/cmd was ~487s of the ~600s `go test ./...` suite — almost all of
// it in production time.Sleep calls (port-forward bind waits, SSM retry pauses,
// boot grace) that the credential/OAuth/shell/agent tests exercise at full
// wall-clock. Routing those through `sleep` (clock.go) and no-op'ing it here
// removes the waits without changing control flow. Tests that genuinely need a
// real delay can restore `sleep` locally (save/restore) — none do today.
func TestMain(m *testing.M) {
	// Override the LoadAWSConfig seam so that every cobra command test that
	// reaches ResolveSandboxID (or any other call site) gets a credential
	// provider that errors instantly — no real SSO token refresh, no network
	// round-trip to ~/.aws/config.  Tests that need the real loader can restore
	// it locally (save/restore the var).  The known-8 configure/cluster/
	// bootstrap tests that depend on real AWS remain environmentally gated as
	// before; this seam only removes incidental overhead from the passing tests.
	kmaws.LoadAWSConfig = func(ctx context.Context, profile string) (awssdk.Config, error) {
		return testFailFastAWSConfig(), nil
	}
	kmaws.LoadAWSConfigInRegion = func(ctx context.Context, profile, region string) (awssdk.Config, error) {
		return testFailFastAWSConfig(), nil
	}

	sleep = func(time.Duration) {}

	// internal/app/cmd tests never need real Lambda zips; the production default
	// downloads terraform + go-builds 9 lambdas per call (~15s), paid by every
	// TestRunInitPlan_* via RunInitPlanWithRunner. The two tests that exercise the
	// build-func contract override it locally (save/restore), so this global no-op
	// is safe.
	BuildLambdaZipsFunc = func(string) error { return nil }

	// Shared access-credential store: nil means "no SSM, legacy local-file
	// behaviour", which keeps every pre-existing vscode/desktop/herdr/tunnel
	// test byte-identical. Tests exercising the sync override this locally
	// (save/restore).
	NewSharedCredStoreFunc = func(context.Context, *config.Config) (*sharedCredStore, error) { return nil, nil }

	// Launch AMI: slug resolution and BDM lookups fail unless a test installs a
	// fake, so no test reaches EC2.
	NewAMIResolverEC2Func = func(awssdk.Config) kmaws.EC2AMIAPI { return failingAMIResolver{} }

	// Model library export decision: no S3 in tests (nil ⇒ no export).
	newModelLibraryHeader = func(awssdk.Config) modelLibraryBucketHeader { return nil }

	// km models: every external dependency fails loudly unless a test installs
	// a fake (no AWS, no Hugging Face, no sops).
	NewModelLibraryS3Func = func(context.Context, *config.Config, string) (modellib.S3API, error) {
		return nil, errors.New("test: model library S3 not faked")
	}
	NewHFClientFunc = func(string) modelsHF { return testNoHF{} }
	NewMirrorSSMFunc = func(context.Context, *config.Config) (SSMSendAPI, error) {
		return nil, errors.New("test: mirror SSM not faked")
	}
	ListModelBoxesFunc = func(context.Context, *config.Config) ([]kmaws.SandboxRecord, map[string]string, error) {
		return nil, nil, errors.New("test: sandbox listing not faked")
	}
	modelsSOPSDecryptFunc = func(context.Context, string) (string, error) { return "", errors.New("test: sops not faked") }
	NewModelsRegionRunnerFunc = func(string, string) ModelsRegionRunner { return failingModelsRegionRunner{} }
	NewModelsRegionPolicyS3Func = func(context.Context, string) (ArtifactsPolicyS3API, error) {
		return nil, errors.New("test: model library region S3 not faked")
	}

	// km-volumes state: km status asks the box over SSM only in production.
	statusVolumeStateLookup = func(context.Context, *kmaws.SandboxRecord) *volumesState { return nil }
	resumeVolumePollInterval = time.Millisecond
	resumeVolumePollBudget = 10 * time.Millisecond

	// Shrink the select-loop / ticker durations that the `sleep` seam does NOT
	// cover (these are time.After / time.NewTicker waits, not time.Sleep). The
	// shell port-forward reconnect/liveness loops and the SSM pollers otherwise
	// block tests on real 1–20s waits (e.g. TestAgentNonInteractive_IdleReset,
	// TestDesktop*, TestRunReconnectingPortForward). Production keeps the real
	// defaults; only this test binary overrides them. The control flow is
	// unchanged — the selects still fire, just ~instantly. A test that depends on
	// a specific duration restores its own value locally (save/restore) — see
	// TestAgentNonInteractive_IdleReset, which needs the poll loop to outlast the
	// idle-reset heartbeat ticker.
	AgentInitialPollDelay = time.Millisecond
	agentUtilPollInterval = time.Millisecond
	agentUtilInitialDelay = time.Millisecond
	portForwardReconnectBackoff = time.Millisecond
	portForwardBootGrace = time.Millisecond
	tunnelLivenessTick = time.Millisecond

	// Stop the AWS SDK from probing EC2 instance metadata (169.254.169.254) when
	// a test builds a real client without mocked deps. Off-instance that probe
	// times out after ~30s per call — the single biggest cost in this suite
	// (e.g. TestEmailSend_* spent 30s+ here before validating their args).
	// Disabling IMDS + supplying static dummy creds makes config.LoadDefaultConfig
	// return instantly. No real AWS call is made (tests mock at the client seam or
	// fail before the call); these only short-circuit credential discovery.
	os.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	os.Setenv("AWS_ACCESS_KEY_ID", "testing")
	os.Setenv("AWS_SECRET_ACCESS_KEY", "testing")
	os.Setenv("AWS_SESSION_TOKEN", "testing")
	if os.Getenv("AWS_REGION") == "" {
		os.Setenv("AWS_REGION", "us-east-1")
	}

	os.Exit(m.Run())
}

// failingAMIResolver is TestMain's EC2 AMI client: every call fails loudly.
type failingAMIResolver struct{}

func (failingAMIResolver) CreateImage(context.Context, *ec2.CreateImageInput, ...func(*ec2.Options)) (*ec2.CreateImageOutput, error) {
	return nil, errors.New("test: EC2 AMI client not faked")
}
func (failingAMIResolver) DescribeImages(context.Context, *ec2.DescribeImagesInput, ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error) {
	return nil, errors.New("test: EC2 AMI client not faked")
}
func (failingAMIResolver) DeregisterImage(context.Context, *ec2.DeregisterImageInput, ...func(*ec2.Options)) (*ec2.DeregisterImageOutput, error) {
	return nil, errors.New("test: EC2 AMI client not faked")
}
func (failingAMIResolver) CopyImage(context.Context, *ec2.CopyImageInput, ...func(*ec2.Options)) (*ec2.CopyImageOutput, error) {
	return nil, errors.New("test: EC2 AMI client not faked")
}
func (failingAMIResolver) CreateTags(context.Context, *ec2.CreateTagsInput, ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	return nil, errors.New("test: EC2 AMI client not faked")
}

// failingModelsRegionRunner keeps km models region add from reaching terragrunt
// unless a test installs a fake runner.
type failingModelsRegionRunner struct{}

func (failingModelsRegionRunner) Plan(context.Context, string) error {
	return errors.New("test: model library region runner not faked")
}

func (failingModelsRegionRunner) Apply(context.Context, string) error {
	return errors.New("test: model library region runner not faked")
}
