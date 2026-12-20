package cpcache

import (
	"testing"
	"time"
)

func ts(sec int) time.Time { return time.Unix(int64(sec), 0).UTC() }

func upsertEnt(id string, sec int) Delta {
	return Delta{Table: TableEnterprises, Key: id, Op: OpUpsert, Row: Row{EnterpriseID: id, TrialEndsAt: ts(sec)}, CommitTs: ts(sec)}
}

// A fresh cache misses everything; a single upsert becomes a hit.
func TestApplyUpsertThenLookup(t *testing.T) {
	c := New()
	if _, ok := c.LookupEnterprise("e1"); ok {
		t.Fatal("empty cache should miss")
	}
	c.Apply(upsertEnt("e1", 100))
	row, ok := c.LookupEnterprise("e1")
	if !ok {
		t.Fatal("want hit after upsert")
	}
	if row.TrialEndsAt != ts(100) {
		t.Fatalf("TrialEndsAt = %v, want %v", row.TrialEndsAt, ts(100))
	}
}

// Tier rides the enterprise delta so a counted-ceiling check can resolve a
// caller's limits from cache, and a tier change propagates under the same LWW
// ordering as the trial deadline.
func TestApplyEnterpriseTierPropagates(t *testing.T) {
	c := New()
	c.Apply(Delta{Table: TableEnterprises, Key: "e1", Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", TrialEndsAt: ts(100), Tier: "trial"}, CommitTs: ts(100)})
	row, ok := c.LookupEnterprise("e1")
	if !ok {
		t.Fatal("want hit after upsert")
	}
	if row.Tier != "trial" {
		t.Fatalf("Tier = %q, want %q", row.Tier, "trial")
	}

	// A tier change arrives as a newer upsert and replaces the cached value.
	c.Apply(Delta{Table: TableEnterprises, Key: "e1", Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", TrialEndsAt: ts(100), Tier: "pro"}, CommitTs: ts(200)})
	row, _ = c.LookupEnterprise("e1")
	if row.Tier != "pro" {
		t.Fatalf("Tier after upgrade = %q, want %q", row.Tier, "pro")
	}

	// A stale delta must not regress the tier (same LWW rule as TrialEndsAt).
	c.Apply(Delta{Table: TableEnterprises, Key: "e1", Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", TrialEndsAt: ts(100), Tier: "trial"}, CommitTs: ts(150)})
	row, _ = c.LookupEnterprise("e1")
	if row.Tier != "pro" {
		t.Fatalf("stale delta regressed the tier to %q", row.Tier)
	}
}

// Last-writer-wins: a newer commit replaces, an older or equal one is ignored.
func TestApplyLWW(t *testing.T) {
	c := New()
	c.Apply(upsertEnt("e1", 200))

	// Older delta must be ignored.
	c.Apply(Delta{Table: TableEnterprises, Key: "e1", Op: OpUpsert, Row: Row{EnterpriseID: "e1", TrialEndsAt: ts(50)}, CommitTs: ts(100)})
	row, _ := c.LookupEnterprise("e1")
	if row.TrialEndsAt != ts(200) {
		t.Fatalf("older delta won: TrialEndsAt=%v", row.TrialEndsAt)
	}

	// Equal commit ts is not newer → ignored.
	c.Apply(Delta{Table: TableEnterprises, Key: "e1", Op: OpUpsert, Row: Row{EnterpriseID: "e1", TrialEndsAt: ts(999)}, CommitTs: ts(200)})
	row, _ = c.LookupEnterprise("e1")
	if row.TrialEndsAt != ts(200) {
		t.Fatalf("equal-ts delta won: TrialEndsAt=%v", row.TrialEndsAt)
	}

	// Strictly newer wins.
	c.Apply(upsertEnt("e1", 300))
	row, _ = c.LookupEnterprise("e1")
	if row.TrialEndsAt != ts(300) {
		t.Fatalf("newer delta lost: TrialEndsAt=%v", row.TrialEndsAt)
	}
}

// A delete tombstones the key (lookup misses), and is itself LWW-ordered.
func TestApplyDeleteTombstone(t *testing.T) {
	c := New()
	c.Apply(upsertEnt("e1", 100))
	c.Apply(Delta{Table: TableEnterprises, Key: "e1", Op: OpDelete, CommitTs: ts(200)})
	if _, ok := c.LookupEnterprise("e1"); ok {
		t.Fatal("deleted key should miss")
	}

	// An older upsert must NOT resurrect the deleted key (out-of-order delete/upsert).
	c.Apply(upsertEnt("e1", 150))
	if _, ok := c.LookupEnterprise("e1"); ok {
		t.Fatal("stale upsert resurrected a tombstoned key")
	}

	// A newer upsert (post-delete) does bring it back (e.g. re-created id).
	c.Apply(upsertEnt("e1", 250))
	if _, ok := c.LookupEnterprise("e1"); !ok {
		t.Fatal("newer upsert after delete should restore the key")
	}
}

// Duplicate delivery of the same delta is a no-op (idempotent).
func TestApplyDuplicateIsIdempotent(t *testing.T) {
	c := New()
	d := upsertEnt("e1", 100)
	c.Apply(d)
	c.Apply(d)
	c.Apply(d)
	row, ok := c.LookupEnterprise("e1")
	if !ok || row.TrialEndsAt != ts(100) {
		t.Fatalf("duplicate apply changed state: ok=%v row=%+v", ok, row)
	}
}

// Each table keys independently; a key in one table does not appear in another.
func TestApplyTablesAreIndependent(t *testing.T) {
	c := New()
	c.Apply(Delta{Table: TableApiKeys, Key: "hashX", Op: OpUpsert, Row: Row{KeyID: "k1", EnterpriseID: "e1"}, CommitTs: ts(10)})
	c.Apply(Delta{Table: TableAgentDirectory, Key: AgentDirKey("e1", "a1"), Op: OpUpsert, Row: Row{EnterpriseID: "e1", AgentInstanceID: "a1", Region: "us-east-1"}, CommitTs: ts(10)})

	if _, ok := c.LookupEnterprise("hashX"); ok {
		t.Fatal("api-key hash leaked into enterprise map")
	}
	kr, ok := c.LookupAPIKey("hashX")
	if !ok || kr.KeyID != "k1" {
		t.Fatalf("api key lookup wrong: ok=%v kr=%+v", ok, kr)
	}
	ar, ok := c.LookupAgent("e1", "a1")
	if !ok || ar.Region != "us-east-1" {
		t.Fatalf("agent lookup wrong: ok=%v ar=%+v", ok, ar)
	}
	// A different (ent, agent) pair must not collide.
	if _, ok := c.LookupAgent("e1", "a2"); ok {
		t.Fatal("unexpected agent hit for a2")
	}
}

// An unknown table is ignored rather than panicking.
func TestApplyUnknownTableIgnored(t *testing.T) {
	c := New()
	c.Apply(Delta{Table: "Nope", Key: "x", Op: OpUpsert, CommitTs: ts(1)})
	// no panic, nothing stored
}

// The counted-ceiling checks read their counts from the cache, so the counts must
// be per-enterprise, must skip tombstones, and — for keys — must skip credentials
// that can no longer authenticate.
func TestCounts(t *testing.T) {
	c := New()
	now := ts(1000)
	future, past := ts(2000), ts(500)

	key := func(hash, ent string, revoked, expires time.Time) {
		c.Apply(Delta{Table: TableApiKeys, Key: hash, Op: OpUpsert,
			Row: Row{KeyID: hash, EnterpriseID: ent, RevokedAt: revoked, ExpiresAt: expires}, CommitTs: ts(1)})
	}
	key("k1", "e1", time.Time{}, time.Time{}) // live, non-expiring
	key("k2", "e1", time.Time{}, future)      // live, expires later
	key("k3", "e1", past, time.Time{})        // revoked -> frees its slot
	key("k4", "e1", time.Time{}, past)        // expired -> cannot authenticate
	key("k5", "e2", time.Time{}, time.Time{}) // another enterprise
	c.Apply(Delta{Table: TableApiKeys, Key: "k6", Op: OpDelete,
		Row: Row{KeyID: "k6", EnterpriseID: "e1"}, CommitTs: ts(2)}) // tombstoned
	if got := c.CountActiveAPIKeys("e1", now); got != 2 {
		t.Errorf("CountActiveAPIKeys(e1) = %d, want 2 (revoked, expired and tombstoned excluded)", got)
	}
	if got := c.CountActiveAPIKeys("e2", now); got != 1 {
		t.Errorf("CountActiveAPIKeys(e2) = %d, want 1", got)
	}
	if got := c.CountActiveAPIKeys("nobody", now); got != 0 {
		t.Errorf("CountActiveAPIKeys(nobody) = %d, want 0", got)
	}

	c.Apply(Delta{Table: TableAgentDirectory, Key: AgentDirKey("e1", "a1"), Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", AgentInstanceID: "a1"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableAgentDirectory, Key: AgentDirKey("e1", "a2"), Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", AgentInstanceID: "a2"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableAgentDirectory, Key: AgentDirKey("e1", "a3"), Op: OpDelete,
		Row: Row{EnterpriseID: "e1", AgentInstanceID: "a3"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableAgentDirectory, Key: AgentDirKey("e2", "a1"), Op: OpUpsert,
		Row: Row{EnterpriseID: "e2", AgentInstanceID: "a1"}, CommitTs: ts(1)})
	if got := c.CountAgents("e1"); got != 2 {
		t.Errorf("CountAgents(e1) = %d, want 2 (destroyed agent excluded)", got)
	}

	c.Apply(Delta{Table: TableMemberships, Key: MembershipKey("u1", "e1"), Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", MembershipRole: "root"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableMemberships, Key: MembershipKey("u2", "e1"), Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", MembershipRole: "member"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableMemberships, Key: MembershipKey("u3", "e1"), Op: OpDelete,
		Row: Row{EnterpriseID: "e1"}, CommitTs: ts(1)}) // removed member frees a seat
	if got := c.CountMemberships("e1"); got != 2 {
		t.Errorf("CountMemberships(e1) = %d, want 2 (removed member excluded)", got)
	}
}

func TestMaxCommitTsByTable(t *testing.T) {
	batch := []Delta{
		{Table: TableEnterprises, CommitTs: ts(10)},
		{Table: TableEnterprises, CommitTs: ts(30)},
		{Table: TableEnterprises, CommitTs: ts(20)},
		{Table: TableApiKeys, CommitTs: ts(5)},
	}
	got := MaxCommitTsByTable(batch)
	if !got[TableEnterprises].Equal(ts(30)) {
		t.Fatalf("enterprises max = %v, want %v", got[TableEnterprises], ts(30))
	}
	if !got[TableApiKeys].Equal(ts(5)) {
		t.Fatalf("apikeys max = %v, want %v", got[TableApiKeys], ts(5))
	}
	if _, ok := got[TableAgentDirectory]; ok {
		t.Fatal("table with no delta should be absent from the result")
	}
}

func TestCountsSummary(t *testing.T) {
	c := New()
	if got := c.Counts(); got != (Counts{}) {
		t.Fatalf("empty cache Counts() = %+v, want zero value", got)
	}

	c.Apply(Delta{Table: TableApiKeys, Key: "k1", Op: OpUpsert, Row: Row{KeyID: "k1", EnterpriseID: "e1"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableApiKeys, Key: "k2", Op: OpDelete, Row: Row{KeyID: "k2", EnterpriseID: "e1"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableEnterprises, Key: "e1", Op: OpUpsert, Row: Row{EnterpriseID: "e1"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableAgentDirectory, Key: AgentDirKey("e1", "a1"), Op: OpUpsert, Row: Row{EnterpriseID: "e1", AgentInstanceID: "a1"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableMemberships, Key: MembershipKey("u1", "e1"), Op: OpUpsert, Row: Row{EnterpriseID: "e1", MembershipRole: "root"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableRoles, Key: RoleKey("e1", "r1"), Op: OpUpsert, Row: Row{EnterpriseID: "e1"}, CommitTs: ts(1)})
	c.Apply(Delta{Table: TableDatasetDirectory, Key: DatasetKey("e1", "d1"), Op: OpUpsert, Row: Row{EnterpriseID: "e1"}, CommitTs: ts(1)})

	want := Counts{
		Keys:        2,
		Enterprises: 1,
		Agents:      1,
		Memberships: 1,
		Roles:       1,
		Datasets:    1,
	}
	if got := c.Counts(); got != want {
		t.Fatalf("Counts() = %+v, want %+v", got, want)
	}
}
