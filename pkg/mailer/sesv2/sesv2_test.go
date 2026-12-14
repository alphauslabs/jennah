package sesv2

import "testing"

// The role ARN is a plain config literal, shape-checked at startup because a typo
// is otherwise discovered from a per-approver delivery failure hours later. The
// config layer and this package share this one implementation so they cannot drift
// on what counts as a role ARN.
func TestValidateRoleARN(t *testing.T) {
	if err := ValidateRoleARN("arn:aws:iam::123456789012:role/jennah-mailer"); err != nil {
		t.Errorf("a valid role ARN was rejected: %v", err)
	}
	// Leading/trailing whitespace is a copy-paste artifact, not an error.
	if err := ValidateRoleARN("  arn:aws:iam::123456789012:role/jennah-mailer\n"); err != nil {
		t.Errorf("a padded role ARN was rejected: %v", err)
	}
	for _, bad := range []string{
		"",                                     // unset reaches here only by mistake
		"service-admin",                        // a bare role name
		"arn:aws:sts::1:assumed-role/x",        // the assumed-role ARN, not the role
		"arn:aws:iam::1:user/x",                // a user, not a role
		"projects/p/secrets/s/versions/latest", // an unresolved secret reference
	} {
		if err := ValidateRoleARN(bad); err == nil {
			t.Errorf("ValidateRoleARN(%q) = nil, want an error", bad)
		}
	}
}
