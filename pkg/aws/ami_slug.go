// Package aws — ami_slug.go
// Create-time resolution of AMI slugs that the ec2spot module cannot look up
// itself.
package aws

import (
	"context"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// amiSlugQuery is the DescribeImages query a resolvable slug stands for.
type amiSlugQuery struct {
	owner string
	name  string
}

// resolvableAMISlugs maps each slug km resolves at create time to its query.
// These slugs exist because an AMI id is per region: a profile that pinned the
// us-east-1 DLAMI id could not launch in any other region, so every region (and
// every capacity link) needed its own leaf with a hand-resolved id. A slug is
// resolved in the launch region by km create instead, and the compiler only
// ever sees the raw id.
var resolvableAMISlugs = map[string]amiSlugQuery{
	"dlami-ubuntu-24.04": {
		owner: "amazon",
		name:  "Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)*",
	},
}

// IsResolvableAMISlug reports whether s is a slug that km create resolves to a
// raw AMI id in the launch region (as opposed to a slug the ec2spot module looks
// up itself, or a raw id).
func IsResolvableAMISlug(s string) bool {
	_, ok := resolvableAMISlugs[s]
	return ok
}

// ResolveAMISlug returns the newest available image (by CreationDate) matching
// slug, in the region the client is configured for. An empty result is an error
// rather than a fallback: launching some other image in place of the one the
// profile named would be a silent wrong answer.
func ResolveAMISlug(ctx context.Context, client EC2AMIAPI, slug string) (string, error) {
	q, ok := resolvableAMISlugs[slug]
	if !ok {
		return "", fmt.Errorf("AMI slug %q is not resolvable at create time", slug)
	}
	out, err := client.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Owners: []string{q.owner},
		Filters: []types.Filter{
			{Name: awssdk.String("name"), Values: []string{q.name}},
			{Name: awssdk.String("state"), Values: []string{"available"}},
		},
	})
	if err != nil {
		return "", fmt.Errorf("resolve AMI slug %s: %w", slug, err)
	}
	var newestID, newestDate string
	for _, img := range out.Images {
		// CreationDate is ISO 8601 in UTC with a fixed layout, so a string
		// comparison orders it correctly.
		d := awssdk.ToString(img.CreationDate)
		if img.ImageId != nil && (newestID == "" || d > newestDate) {
			newestID, newestDate = *img.ImageId, d
		}
	}
	if newestID == "" {
		return "", fmt.Errorf("resolve AMI slug %s: no image matched in this region (owner %s, name %q)", slug, q.owner, q.name)
	}
	return newestID, nil
}
