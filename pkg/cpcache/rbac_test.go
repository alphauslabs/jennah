package cpcache

import "testing"

// A membership upsert becomes a hit keyed by (userId, enterpriseId); a tombstone
// evicts it (a removed member is no longer found).
func TestMembershipApplyAndTombstone(t *testing.T) {
	c := New()
	if _, ok := c.LookupMembership("u1", "e1"); ok {
		t.Fatal("empty cache should miss membership")
	}
	c.Apply(Delta{
		Table: TableMemberships, Key: MembershipKey("u1", "e1"), Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", MembershipRole: "member"}, CommitTs: ts(100),
	})
	row, ok := c.LookupMembership("u1", "e1")
	if !ok || row.MembershipRole != "member" {
		t.Fatalf("membership hit: ok=%v role=%q", ok, row.MembershipRole)
	}
	// Tombstone (removal) with a newer commit evicts it.
	c.Apply(Delta{
		Table: TableMemberships, Key: MembershipKey("u1", "e1"), Op: OpDelete,
		Row: Row{EnterpriseID: "e1"}, CommitTs: ts(200),
	})
	if _, ok := c.LookupMembership("u1", "e1"); ok {
		t.Fatal("tombstoned membership should miss")
	}
}

// A role upsert carries its permission set; keys are scoped per enterprise.
func TestRoleApplyAndScope(t *testing.T) {
	c := New()
	c.Apply(Delta{
		Table: TableRoles, Key: RoleKey("e1", "r1"), Op: OpUpsert,
		Row: Row{EnterpriseID: "e1", Permissions: []string{"agent.memory:read", "agent.memory:write"}}, CommitTs: ts(100),
	})
	row, ok := c.LookupRole("e1", "r1")
	if !ok || len(row.Permissions) != 2 {
		t.Fatalf("role hit: ok=%v perms=%v", ok, row.Permissions)
	}
	// Same RoleId under a different enterprise is a distinct key (tenant scoping).
	if _, ok := c.LookupRole("e2", "r1"); ok {
		t.Fatal("role must be scoped per enterprise")
	}
}
