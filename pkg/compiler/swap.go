package compiler

import "github.com/whereiskurt/klanker-maker/pkg/profile"

// stockAMIRootGB is the root volume size of the AMIs behind the slugs in the
// ec2spot module's ami_filters.
const stockAMIRootGB = 8

// effectiveRootVolumeSizeGB returns the root_volume_size_gb module input. An
// explicit rootVolumeSize is used as written. When it is omitted on a stock slug
// AMI, the volume grows by the swapfile so that default swap costs the sandbox no
// disk. A raw AMI ID keeps 0 (the AMI's own size): that size is unknown here, and
// EC2 rejects a root volume smaller than the AMI's snapshot.
func effectiveRootVolumeSizeGB(p *profile.SandboxProfile) int {
	r := p.Spec.Runtime
	if r.RootVolumeSize > 0 || r.SwapSizeGB() == 0 {
		return r.RootVolumeSize
	}
	switch r.AMI {
	case "", "amazon-linux-2023", "ubuntu-24.04", "ubuntu-22.04":
		return stockAMIRootGB + r.SwapSizeGB()
	}
	return 0
}
