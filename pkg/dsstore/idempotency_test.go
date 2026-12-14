package dsstore

import (
	"regexp"
	"strings"
	"testing"
)

// add-commit-idempotency §3 — unit-level guards over the commit-key DDL. The
// emulator tests in emulator_idempotency_test.go establish that it is valid Spanner;
// these establish that it says what the contract says, which a valid-DDL test cannot.

// The retention interval is rendered from the configured value, and it is rendered
// in DAYS. Spike 1.1 found `INTERVAL 6 HOUR` and `INTERVAL 90 MINUTE` to be DDL
// parse errors, so a well-meant change to a finer unit would not fail a review, a
// build, or a unit test — it would fail at migrate time against a live database.
// This is the test that fails first.
func TestCommitKeyRetentionIsWholeDaysOnly(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)INTERVAL\s+\d+\s+(HOUR|MINUTE|SECOND|WEEK|MONTH|YEAR)`)
	for _, days := range []int{1, 7, 30} {
		stmts := append(DataPlaneDDL(days), ReplaceCommitKeyRetentionDDL(days))
		for _, s := range stmts {
			if forbidden.MatchString(s) {
				t.Errorf("DDL uses a sub-day or non-day interval, which Spanner rejects: %s", s)
			}
			if !strings.Contains(s, "ROW DELETION POLICY") {
				t.Errorf("statement carries no row deletion policy: %s", s)
			}
		}
	}
}

// The configured window reaches the DDL. A policy hardcoded to one day would pass
// every other test here and quietly ignore the deployment's configuration.
func TestCommitKeyRetentionUsesTheConfiguredWindow(t *testing.T) {
	for _, days := range []struct {
		in   int
		want string
	}{{1, "INTERVAL 1 DAY"}, {3, "INTERVAL 3 DAY"}, {30, "INTERVAL 30 DAY"}} {
		create := DataPlaneDDL(days.in)[0]
		if !strings.Contains(create, days.want) {
			t.Errorf("CREATE for %d days lacks %q:\n%s", days.in, days.want, create)
		}
		if replace := ReplaceCommitKeyRetentionDDL(days.in); !strings.Contains(replace, days.want) {
			t.Errorf("REPLACE for %d days lacks %q: %s", days.in, days.want, replace)
		}
	}
}

// The TTL column must be the COMMIT timestamp, not a separately-written expiry.
// Retention is measured from when the commit landed, and a second timestamp column
// could disagree with the receipt the row replays.
func TestCommitKeyTTLColumnIsTheCommitTimestamp(t *testing.T) {
	create := DataPlaneDDL(1)[0]
	if !strings.Contains(create, "OLDER_THAN(CommitTimestamp,") {
		t.Errorf("the policy does not measure from CommitTimestamp:\n%s", create)
	}
	if !strings.Contains(create, "allow_commit_timestamp=true") {
		t.Errorf("CommitTimestamp is not a commit-timestamp column, so it cannot be written by the commit itself:\n%s", create)
	}
}

// The record holds the receipt MATERIAL, not just a marker. A row that recorded only
// "this key was used" could not answer a resend with the original receipt, which is
// the whole contract.
func TestCommitKeyRowHoldsTheReceiptAndFingerprint(t *testing.T) {
	create := DataPlaneDDL(1)[0]
	for _, col := range []string{"EnterpriseId", "DatasetId", "IdempotencyKey", "Fingerprint", "CommitTimestamp", "Receipt"} {
		if !strings.Contains(create, col) {
			t.Errorf("the commit-key table has no %s column:\n%s", col, create)
		}
	}
	if !strings.Contains(create, "PRIMARY KEY (EnterpriseId, DatasetId, IdempotencyKey)") {
		t.Errorf("the key is not (EnterpriseId, DatasetId, IdempotencyKey), so keys could collide across tenants:\n%s", create)
	}
}

// A key column narrower than the documented maximum would truncate a caller's key,
// and two keys that differ past the cut would collide — one intent answered with
// another's receipt.
func TestCommitKeyColumnFitsTheDocumentedMaximum(t *testing.T) {
	create := DataPlaneDDL(1)[0]
	if !strings.Contains(create, "IdempotencyKey  STRING(256)") {
		t.Errorf("IdempotencyKey is not STRING(%d):\n%s", MaxIdempotencyKeyLen, create)
	}
	if MaxIdempotencyKeyLen != 256 {
		t.Errorf("MaxIdempotencyKeyLen = %d; the column width above must be updated with it", MaxIdempotencyKeyLen)
	}
}
