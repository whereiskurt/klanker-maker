package profile

import (
	"fmt"
	"regexp"
)

// assumeRoleArnRe is an exact IAM role ARN: one account, one role path/name, no wildcard.
// Compiled into the sandbox role's sts:AssumeRole grant (ec2spot v1.12.0), so a pattern
// here would be a pattern there; a profile names the roles it means, one by one.
var assumeRoleArnRe = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]+$`)

// ValidateAssumeRoleArns enforces that every spec.iam.assumeRoleArns entry is an exact
// role ARN. Shape-only: km validate needs no credentials and never resolves the role.
func ValidateAssumeRoleArns(arns []string) []ValidationError {
	var errs []ValidationError
	seen := map[string]bool{}
	for _, a := range arns {
		switch {
		case !assumeRoleArnRe.MatchString(a):
			errs = append(errs, ValidationError{
				Path:    "spec.iam.assumeRoleArns",
				Message: fmt.Sprintf("%q is not an exact IAM role ARN (arn:aws:iam::<12 digits>:role/<name>, no wildcard)", a),
			})
		case seen[a]:
			errs = append(errs, ValidationError{
				Path:    "spec.iam.assumeRoleArns",
				Message: fmt.Sprintf("%q is listed more than once", a),
			})
		}
		seen[a] = true
	}
	return errs
}
