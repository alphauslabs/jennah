package dsstore

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// add-commit-idempotency §6 — the request fingerprint. It exists so a key presented
// with a DIFFERENT body is refused rather than answered with another operation's
// outcome, which means two properties have to hold at once: it must be STABLE for one
// request (or a legitimate resend is refused) and SENSITIVE to anything that changes
// what the commit does (or a spent key answers work it never described).

// baseOps is the request every variant below is compared against. Deliberately
// many-columned: a row is a map, and a map is where an unstable encoding shows up.
func baseOps() []RowOp {
	return []RowOp{
		{Table: "accounts", Type: OpUpdate,
			Row: map[string]any{
				"status": "shipped", "version": int64(8), "score": 1.5,
				"active": true, "note": "n", "code": "c", "region": "us",
				"tier": "gold", "rank": int64(3), "ratio": 0.25,
			},
			Where: []Predicate{
				{Column: "account_id", Op: OpEquals, Value: "a1"},
				{Column: "version", Op: OpEquals, Value: int64(7)},
			},
			Expect: &RowExpectation{Kind: ExpectExactly, Count: 1}},
		{Table: "audit_log", Type: OpInsert,
			Row: map[string]any{"audit_id": "log-1", "note": "shipped"}},
	}
}

// §6.4 — STABLE ACROSS MAP ITERATION ORDERS. Go randomizes map iteration per range, so
// an encoding that walked a row's columns in iteration order would produce a different
// fingerprint on most calls — refusing legitimate resends at random. Run with -count
// above 1 as well; the internal repetition is what makes a single run meaningful.
func TestFingerprintIsStableAcrossMapIterationOrders(t *testing.T) {
	want := commitFingerprint(baseOps(), false)
	for i := 0; i < 200; i++ {
		// Rebuilt each time, so the maps are fresh and their iteration order varies.
		if got := commitFingerprint(baseOps(), false); got != want {
			t.Fatalf("iteration %d produced %s, want %s — the encoding depends on map ordering", i, got, want)
		}
	}
}

// §6.1 — NOT PROTO BYTES, enforced rather than remembered.
//
// Hashing `proto.Marshal` output would produce false mismatches during a ROLLING
// DEPLOY: protobuf map ordering is unspecified and the Go implementation's
// Deterministic option is stable only within a build, so two nodes on different
// binaries would fingerprint one request differently — turning a legitimate resend
// into an error at exactly the moment a caller is already retrying. That failure is
// intermittent, deploy-shaped, and would be very hard to attribute after the fact,
// which is why this is a test and not a comment.
func TestFingerprintDoesNotHashProtoBytes(t *testing.T) {
	src, err := os.ReadFile("idempotency.go")
	if err != nil {
		t.Fatalf("read idempotency.go: %v", err)
	}
	body := string(src)
	// Comments explain the prohibition, so look for the call shape rather than the word.
	for _, forbidden := range []string{"proto.Marshal(", "protojson.Marshal(", "MarshalDeterministic"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("the fingerprint path uses %s; protobuf serialization is not canonical across builds", forbidden)
		}
	}
	if !strings.Contains(body, "func canonicalCommitEncoding(") {
		t.Error("canonicalCommitEncoding is gone; the explicit encoder is the only thing that makes the fingerprint deploy-stable")
	}
	// The package must not reach for protobuf at all: the store layer is below the wire
	// shape, and an import here is the first step toward hashing it.
	if regexp.MustCompile(`"google\.golang\.org/protobuf`).MatchString(body) {
		t.Error("idempotency.go imports protobuf; the fingerprint must not depend on the wire encoding")
	}
}

// §6.2 — SENSITIVE TO EVERYTHING THAT CHANGES WHAT THE COMMIT DOES. Each variant must
// fingerprint differently from the base; a collision here means a spent key would
// answer a request it does not describe.
func TestFingerprintCoversEverythingThatChangesTheCommit(t *testing.T) {
	base := commitFingerprint(baseOps(), false)

	// withFirstOp applies a mutation to the first operation of a fresh base.
	withFirstOp := func(f func(op *RowOp)) []RowOp {
		ops := baseOps()
		f(&ops[0])
		return ops
	}

	for _, tc := range []struct {
		name   string
		ops    []RowOp
		reject bool
	}{
		{"reject_on_truncation flipped", baseOps(), true},
		{"different table", withFirstOp(func(op *RowOp) { op.Table = "audit_log" }), false},
		{"different operation type", withFirstOp(func(op *RowOp) { op.Type = OpUpsert }), false},
		{"different column value", withFirstOp(func(op *RowOp) { op.Row["status"] = "held" }), false},
		{"same value, different TYPE", withFirstOp(func(op *RowOp) { op.Row["version"] = "8" }), false},
		{"extra column", withFirstOp(func(op *RowOp) { op.Row["extra"] = "x" }), false},
		{"missing column", withFirstOp(func(op *RowOp) { delete(op.Row, "note") }), false},
		{"different predicate operator", withFirstOp(func(op *RowOp) { op.Where[1].Op = OpGreaterThan }), false},
		{"different predicate value", withFirstOp(func(op *RowOp) { op.Where[1].Value = int64(6) }), false},
		{"extra predicate", withFirstOp(func(op *RowOp) {
			op.Where = append(op.Where, Predicate{Column: "tier", Op: OpEquals, Value: "gold"})
		}), false},
		{"expectation removed", withFirstOp(func(op *RowOp) { op.Expect = nil }), false},
		{"expectation count changed", withFirstOp(func(op *RowOp) { op.Expect = &RowExpectation{Kind: ExpectExactly, Count: 2} }), false},
		{"expectation kind changed", withFirstOp(func(op *RowOp) { op.Expect = &RowExpectation{Kind: ExpectAtLeastOne} }), false},
		{"expectation of exactly zero, not absent", withFirstOp(func(op *RowOp) { op.Expect = &RowExpectation{Kind: ExpectExactly, Count: 0} }), false},
		{"operations reordered", []RowOp{baseOps()[1], baseOps()[0]}, false},
		{"an operation dropped", baseOps()[:1], false},
		{"no operations at all", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := commitFingerprint(tc.ops, tc.reject); got == base {
				t.Errorf("this change does not alter the fingerprint, so a key spent on the base request would answer it")
			}
		})
	}
}

// §6.2 — an expectation of exactly-zero and no expectation at all are DIFFERENT
// commits, and the distinction is the same one that made RowExpectation a message
// rather than a bare integer. Called out separately because a naive encoder that
// rendered a nil pointer's zero value would collapse exactly these two.
func TestFingerprintDistinguishesAbsentFromZeroExpectation(t *testing.T) {
	absent := baseOps()
	absent[0].Expect = nil
	zero := baseOps()
	zero[0].Expect = &RowExpectation{Kind: ExpectExactly, Count: 0}
	if commitFingerprint(absent, false) == commitFingerprint(zero, false) {
		t.Error("no expectation and `exactly: 0` fingerprint identically; assert-absence would be interchangeable with no condition")
	}
}

// §6.2 — values that print the same but are not the same must not collide. A caller
// whose column holds the string "1" and one whose column holds the integer 1 have made
// different commits, and answering one with the other's receipt is exactly the silent
// failure the fingerprint exists to prevent.
func TestFingerprintSeparatesValuesThatPrintAlike(t *testing.T) {
	seen := map[string]string{}
	for _, tc := range []struct {
		name string
		val  any
	}{
		{"string", "1"},
		{"int64", int64(1)},
		{"float64", float64(1)},
		{"bool", true},
		{"string true", "true"},
		{"nil", nil},
		{"string null", "null"},
		{"bytes", []byte{0x01}},
		{"timestamp", time.Unix(1, 0).UTC()},
		{"vector", []float32{1}},
	} {
		ops := []RowOp{{Table: "accounts", Type: OpUpsert, Row: map[string]any{"account_id": "a1", "col": tc.val}}}
		fp := commitFingerprint(ops, false)
		if prev, dup := seen[fp]; dup {
			t.Errorf("%s and %s fingerprint identically", tc.name, prev)
			continue
		}
		seen[fp] = tc.name
	}
}

// §6.2 — the same instant in two time zones is ONE value. The encoder normalizes to
// UTC, so a caller whose SDK sends a local-zone timestamp on the retry is not refused
// for a commit it has not changed.
func TestFingerprintNormalizesTimestampZones(t *testing.T) {
	utc := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	east := utc.In(time.FixedZone("east", 9*3600))
	opsAt := func(ts time.Time) []RowOp {
		return []RowOp{{Table: "accounts", Type: OpUpsert, Row: map[string]any{"account_id": "a1", "at": ts}}}
	}
	if commitFingerprint(opsAt(utc), false) != commitFingerprint(opsAt(east), false) {
		t.Error("the same instant in two zones fingerprints differently; a legitimate resend would be refused")
	}
	// Precision is kept, though: two instants a nanosecond apart are two commits.
	if commitFingerprint(opsAt(utc), false) == commitFingerprint(opsAt(utc.Add(time.Nanosecond)), false) {
		t.Error("timestamps a nanosecond apart fingerprint identically; the encoder is truncating")
	}
}

// §6.2 — the KEY ITSELF is excluded. It is not a parameter of the encoding at all
// (including it would be circular: the key names this content), so the same body
// fingerprints identically under any key. That is what lets a resend under the same
// key be recognized, and what makes two different keys over one body legal.
func TestFingerprintIgnoresTheKey(t *testing.T) {
	if commitFingerprint(baseOps(), false) != commitFingerprint(baseOps(), false) {
		t.Fatal("the fingerprint is not a function of the request alone")
	}
	if strings.Contains(canonicalCommitEncoding(baseOps(), false), "key") {
		t.Error("the canonical encoding mentions a key; the fingerprint must cover the body only")
	}
}

// The encoding is versioned, so a future change to it can be recognized rather than
// silently reinterpreting every stored fingerprint as a mismatch.
func TestCanonicalEncodingIsVersioned(t *testing.T) {
	if !strings.HasPrefix(canonicalCommitEncoding(baseOps(), false), "v1\n") {
		t.Error("the canonical encoding carries no version prefix")
	}
}
