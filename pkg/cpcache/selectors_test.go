package cpcache

import (
	"testing"
)

// TestRoleSelectorsRideTheRoleDelta pins that a role's agent selectors propagate
// on the SAME delta as its permissions, which is what lets the selector layer
// resolve on the hot path with no extra Spanner read and no second cached
// resource. A narrowing must take effect under the usual LWW ordering, and a
// tombstone must evict both dimensions together — a cached role that kept its
// selectors after deletion would keep granting agent access.
func TestRoleSelectorsRideTheRoleDelta(t *testing.T) {
	c := New()
	key := RoleKey("e1", "r1")

	c.Apply(Delta{
		Table:    TableRoles,
		Key:      key,
		Op:       OpUpsert,
		Row:      Row{EnterpriseID: "e1", Permissions: []string{"agent.memory:read"}, AgentSelectors: []string{"support.*"}},
		CommitTs: ts(100),
	})
	row, ok := c.LookupRole("e1", "r1")
	if !ok {
		t.Fatal("want a hit after upsert")
	}
	if len(row.AgentSelectors) != 1 || row.AgentSelectors[0] != "support.*" {
		t.Fatalf("AgentSelectors = %v, want [support.*]", row.AgentSelectors)
	}

	// A narrowing arrives as an ordinary update on the same key.
	c.Apply(Delta{
		Table:    TableRoles,
		Key:      key,
		Op:       OpUpsert,
		Row:      Row{EnterpriseID: "e1", Permissions: []string{"agent.memory:read"}, AgentSelectors: []string{"support.tier1.*"}},
		CommitTs: ts(200),
	})
	row, _ = c.LookupRole("e1", "r1")
	if len(row.AgentSelectors) != 1 || row.AgentSelectors[0] != "support.tier1.*" {
		t.Fatalf("after narrowing, AgentSelectors = %v, want [support.tier1.*]", row.AgentSelectors)
	}

	// An older delta must not resurrect the wider set (last-writer-wins by CommitTs).
	c.Apply(Delta{
		Table:    TableRoles,
		Key:      key,
		Op:       OpUpsert,
		Row:      Row{EnterpriseID: "e1", AgentSelectors: []string{"*"}},
		CommitTs: ts(150),
	})
	row, _ = c.LookupRole("e1", "r1")
	if len(row.AgentSelectors) != 1 || row.AgentSelectors[0] != "support.tier1.*" {
		t.Fatalf("a stale delta widened the selectors to %v", row.AgentSelectors)
	}

	// Deleting the role evicts it entirely, selectors included.
	c.Apply(Delta{Table: TableRoles, Key: key, Op: OpDelete, CommitTs: ts(300)})
	if _, ok := c.LookupRole("e1", "r1"); ok {
		t.Fatal("a tombstoned role must not resolve, or it keeps granting agent access")
	}
}

// TestAPIKeySelectorsRideTheKeyDelta pins the same property for an API key. A
// key's selectors are its own — never the creating user's — so they must travel in
// the key's cached row.
func TestAPIKeySelectorsRideTheKeyDelta(t *testing.T) {
	c := New()
	c.Apply(Delta{
		Table:    TableApiKeys,
		Key:      "hash1",
		Op:       OpUpsert,
		Row:      Row{KeyID: "k1", EnterpriseID: "e1", Scopes: []string{"agent.memory:write"}, AgentSelectors: []string{"support.tier1.bot-01"}},
		CommitTs: ts(100),
	})
	row, ok := c.LookupAPIKey("hash1")
	if !ok {
		t.Fatal("want a hit after upsert")
	}
	if len(row.AgentSelectors) != 1 || row.AgentSelectors[0] != "support.tier1.bot-01" {
		t.Fatalf("AgentSelectors = %v, want [support.tier1.bot-01]", row.AgentSelectors)
	}
	// A key row with no selectors resolves to no agent reach, not to a default.
	c.Apply(Delta{
		Table:    TableApiKeys,
		Key:      "hash2",
		Op:       OpUpsert,
		Row:      Row{KeyID: "k2", EnterpriseID: "e1", Scopes: []string{"agent.memory:write"}},
		CommitTs: ts(100),
	})
	row2, _ := c.LookupAPIKey("hash2")
	if len(row2.AgentSelectors) != 0 {
		t.Fatalf("AgentSelectors = %v, want none", row2.AgentSelectors)
	}
}
