package profile

import "testing"

func TestValidateAssumeRoleArns(t *testing.T) {
	good := "arn:aws:iam::427284555693:role/dc35-operator-box"
	if errs := ValidateAssumeRoleArns([]string{good}); len(errs) != 0 {
		t.Fatalf("exact ARN rejected: %v", errs)
	}
	for _, bad := range []string{
		"arn:aws:iam::427284555693:role/dc35-*",      // wildcard
		"arn:aws:iam::427284555693:user/kurt",        // not a role
		"arn:aws:sts::427284555693:assumed-role/x/y", // a session, not a role
		"dc35-operator-box",                          // bare name
		"arn:aws:iam::12345:role/short-account",      // not twelve digits
	} {
		if errs := ValidateAssumeRoleArns([]string{bad}); len(errs) != 1 {
			t.Errorf("%q: want one error, got %v", bad, errs)
		}
	}
	if errs := ValidateAssumeRoleArns([]string{good, good}); len(errs) != 1 {
		t.Errorf("duplicate: want one error, got %v", errs)
	}
	if errs := ValidateAssumeRoleArns(nil); len(errs) != 0 {
		t.Errorf("empty list must validate: %v", errs)
	}
}
