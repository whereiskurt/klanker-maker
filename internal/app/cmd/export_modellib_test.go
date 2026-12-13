package cmd

import (
	"context"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// regionHead answers HeadBucket with the error configured for its region.
type regionHead struct {
	region string
	errs   map[string]error
	seen   *[]string
}

func (h regionHead) HeadBucket(_ context.Context, in *s3.HeadBucketInput, _ ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	*h.seen = append(*h.seen, h.region+":"+awssdk.ToString(in.Bucket)+"@"+awssdk.ToString(in.ExpectedBucketOwner))
	return &s3.HeadBucketOutput{}, h.errs[h.region]
}

// SetModelLibraryHeadForTest makes every model-library HeadBucket answer
// errByRegion[client region] (absent = the bucket exists) and returns the
// "region:bucket@expected-owner" triples checked. Restored on cleanup.
func SetModelLibraryHeadForTest(t *testing.T, errByRegion map[string]error) *[]string {
	t.Helper()
	orig := newModelLibraryHeader
	t.Cleanup(func() { newModelLibraryHeader = orig })
	var seen []string
	newModelLibraryHeader = func(c awssdk.Config) modelLibraryBucketHeader {
		return regionHead{region: c.Region, errs: errByRegion, seen: &seen}
	}
	return &seen
}
