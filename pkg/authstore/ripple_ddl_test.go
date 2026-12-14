package authstore

import (
	"strings"
	"testing"
)

// TestRippleTablesInDDL pins the two tables add-ripple-login adds. RippleOrgs
// must stay keyed by RippleOrgId alone: that primary key is what serializes two
// racing first sign-ins from one org into a single enterprise. The attempts
// table must keep a TTL so throttle rows never accumulate.
func TestRippleTablesInDDL(t *testing.T) {
	orgs := indexOfContains("CREATE TABLE IF NOT EXISTS RippleOrgs (")
	if orgs < 0 {
		t.Fatal("DDL is missing RippleOrgs")
	}
	if !strings.Contains(DDL[orgs], "PRIMARY KEY (RippleOrgId)") {
		t.Errorf("RippleOrgs must be keyed by RippleOrgId alone: %q", DDL[orgs])
	}
	attempts := indexOfContains("CREATE TABLE IF NOT EXISTS RippleLoginAttempts (")
	if attempts < 0 {
		t.Fatal("DDL is missing RippleLoginAttempts")
	}
	if !strings.Contains(DDL[attempts], "ROW DELETION POLICY (OLDER_THAN(WindowStart, INTERVAL 1 DAY))") {
		t.Errorf("RippleLoginAttempts needs its TTL: %q", DDL[attempts])
	}
}
