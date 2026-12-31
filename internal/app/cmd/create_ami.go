package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2svc "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/rs/zerolog/log"

	awspkg "github.com/whereiskurt/klanker-maker/pkg/aws"
	"github.com/whereiskurt/klanker-maker/pkg/compiler"
	"github.com/whereiskurt/klanker-maker/pkg/profile"
)

// NewAMIResolverEC2Func builds the EC2 client km create uses for the launch
// image: resolving an AMI slug and reading the image's block device mappings.
// Tests replace it in TestMain with a client that fails, so no test reaches EC2
// by accident.
var NewAMIResolverEC2Func = func(cfg aws.Config) awspkg.EC2AMIAPI {
	return ec2svc.NewFromConfig(cfg)
}

// resolveProfileAMI replaces a create-time AMI slug (dlami-ubuntu-24.04) with
// the newest matching image id in cfg's region, and prints the mapping. Any other
// value, raw id or module-resolved slug, is left alone without an AWS call.
//
// cfg must be the launch-scoped config: an AMI id exists in one region, and for a
// capacity link the image must be looked up from the link account's side.
func resolveProfileAMI(ctx context.Context, cfg aws.Config, p *profile.SandboxProfile, out io.Writer) error {
	slug := p.Spec.Runtime.AMI
	if !awspkg.IsResolvableAMISlug(slug) {
		return nil
	}
	id, err := awspkg.ResolveAMISlug(ctx, NewAMIResolverEC2Func(cfg), slug)
	if err != nil {
		return fmt.Errorf("%w (region %s)", err, cfg.Region)
	}
	p.Spec.Runtime.AMI = id
	fmt.Fprintf(out, "  AMI: %s → %s (%s)\n", slug, id, cfg.Region)
	return nil
}

// prepareLaunchAMI resolves a create-time AMI slug and, when the profile adds
// EBS volumes to a raw-id image, returns that image's block device names so the
// compiler can pick a non-colliding device (Phase 56.1). Both run against the
// launch-scoped config in the launch region: the home config for a home launch,
// the link's assumed-role config for a linked one.
//
// A profile with neither a resolvable slug nor an extra volume on a raw id
// returns at once without building a config or a client, so the dormant case
// makes no AWS call. A failed assume-role aborts the create (fail closed, like
// the capacity gate); a failed BDM lookup only warns and leaves the compiler on
// its /dev/sdf default, as before.
func prepareLaunchAMI(ctx context.Context, base aws.Config, target *LaunchTarget, region string, p *profile.SandboxProfile, out io.Writer) ([]string, error) {
	rt := &p.Spec.Runtime
	needsBDM := rt.AdditionalVolume != nil || len(rt.AdditionalSnapshots) > 0
	resolvable := awspkg.IsResolvableAMISlug(rt.AMI)
	if !resolvable && !(needsBDM && compiler.IsRawAMIID(rt.AMI)) {
		return nil, nil
	}

	cfg, err := buildCapacityAWSConfig(ctx, base, target)
	if err != nil {
		return nil, err
	}
	// A home launch keeps the operator's config, whose region may not be the
	// launch region; the image must come from the region the instance runs in.
	if region != "" {
		cfg.Region = region
	}

	if err := resolveProfileAMI(ctx, cfg, p, out); err != nil {
		return nil, err
	}
	if !needsBDM || !compiler.IsRawAMIID(rt.AMI) {
		return nil, nil
	}
	devices, lookupErr := awspkg.AMIBDMDeviceNames(ctx, NewAMIResolverEC2Func(cfg), rt.AMI)
	if lookupErr != nil {
		log.Warn().Err(lookupErr).Str("ami", rt.AMI).Msg("BDM lookup failed; defaulting to /dev/sdf")
		return nil, nil
	}
	return devices, nil
}

// resolveAMIAndCompile is runCreate's first compile, preceded by the launch-AMI
// step: a create-time slug is resolved to the launch region's image id, and a raw
// image's block device names are read, before anything reaches the compiler. The
// compiler refuses an unresolved slug, so compiling first failed every profile
// that inherits dlami-ubuntu-24.04 (all of profiles/gpu-*). The returned device
// names are the ones the AZ sweep compiles with; runCreate resolves nothing else.
//
// Docker ignores the AMI, so it compiles the profile as written and builds no
// client.
func resolveAMIAndCompile(ctx context.Context, base aws.Config, target *LaunchTarget, region, substrate string, p *profile.SandboxProfile, sandboxID string, onDemand bool, network *compiler.NetworkConfig, out io.Writer) (*compiler.CompiledArtifacts, []string, error) {
	var devices []string
	if substrate != "docker" {
		var err error
		devices, err = prepareLaunchAMI(ctx, base, target, region, p, out)
		if err != nil {
			return nil, nil, fmt.Errorf("launch AMI: %w", err)
		}
	}
	artifacts, err := compiler.Compile(p, sandboxID, onDemand, network, devices)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to compile profile: %w", err)
	}
	return artifacts, devices, nil
}
