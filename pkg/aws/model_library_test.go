package aws

import "testing"

func TestModelLibraryBucketName(t *testing.T) {
	if got := ModelLibraryBucketName("km", "052251888500", "use1"); got != "km-models-052251888500-use1" {
		t.Errorf("got %q", got)
	}
}

func TestModelSlug(t *testing.T) {
	cases := map[string]string{
		"orcarouter/Qwen3.8-27B-Uncensored-FP8": "orcarouter--Qwen3.8-27B-Uncensored-FP8",
		"noslash":                               "",
		"a/b/c":                                 "",
		"":                                      "",
	}
	for in, want := range cases {
		if got := ModelSlug(in); got != want {
			t.Errorf("ModelSlug(%q) = %q, want %q", in, got, want)
		}
	}
}
