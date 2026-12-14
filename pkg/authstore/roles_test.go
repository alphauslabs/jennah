package authstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/token"
)

// TestRolesCRUD exercises custom-role create/get/list/update, name rules, and
// permission validation against the emulator.
func TestRolesCRUD(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	_, entID := signup(t, ctx, st, uniq("roles-root")+"@x.com")

	// Create a role with a valid grant set.
	role, err := st.CreateRole(ctx, entID, "memory-writer", []string{
		string(authz.AgentMemoryRead), string(authz.AgentMemoryWrite),
	}, nil)
	if err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	if role.RoleID == "" || role.Name != "memory-writer" || len(role.Permissions) != 2 {
		t.Fatalf("CreateRole result: %+v", role)
	}

	// A built-in name is reserved.
	if _, err := st.CreateRole(ctx, entID, authz.RoleAdmin, nil, nil); !errors.Is(err, authstore.ErrRoleNameReserved) {
		t.Fatalf("CreateRole(admin): want ErrRoleNameReserved, got %v", err)
	}
	// A blank name is rejected on both write paths. Roles.Name is NOT NULL, which
	// in Spanner does not exclude "", so this is the only thing stopping a
	// nameless role: the second one would then fail as a duplicate of a name
	// nobody typed, since names are unique within the enterprise.
	if _, err := st.CreateRole(ctx, entID, "   ", nil, nil); !errors.Is(err, authstore.ErrRoleNameBlank) {
		t.Fatalf("CreateRole(blank): want ErrRoleNameBlank, got %v", err)
	}
	blank := "   "
	if _, err := st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{Name: &blank}); !errors.Is(err, authstore.ErrRoleNameBlank) {
		t.Fatalf("UpdateRole(blank): want ErrRoleNameBlank, got %v", err)
	}
	// Surrounding whitespace is trimmed rather than stored, so it cannot produce
	// two roles that look identical in every listing.
	spaced, err := st.CreateRole(ctx, entID, "  spaced-name  ", nil, nil)
	if err != nil {
		t.Fatalf("CreateRole(spaced): %v", err)
	}
	if spaced.Name != "spaced-name" {
		t.Fatalf("stored name = %q, want it trimmed", spaced.Name)
	}
	if _, err := st.CreateRole(ctx, entID, "spaced-name", nil, nil); !errors.Is(err, authstore.ErrRoleNameTaken) {
		t.Fatalf("CreateRole(untrimmed dup): want ErrRoleNameTaken, got %v", err)
	}
	// Cleared away so the listing assertion below still means what it says.
	if err := st.DeleteRole(ctx, entID, spaced.RoleID); err != nil {
		t.Fatalf("DeleteRole(spaced): %v", err)
	}

	// A duplicate name is rejected.
	if _, err := st.CreateRole(ctx, entID, "memory-writer", nil, nil); !errors.Is(err, authstore.ErrRoleNameTaken) {
		t.Fatalf("CreateRole(dup): want ErrRoleNameTaken, got %v", err)
	}
	// A wildcard/unknown permission is rejected.
	if _, err := st.CreateRole(ctx, entID, "bad", []string{"agent.agents:*"}, nil); !errors.Is(err, authstore.ErrInvalidPermission) {
		t.Fatalf("CreateRole(wildcard): want ErrInvalidPermission, got %v", err)
	}

	// Get + GetByName resolve the same role.
	got, err := st.GetRole(ctx, entID, role.RoleID)
	if err != nil || got.Name != "memory-writer" {
		t.Fatalf("GetRole: %+v err=%v", got, err)
	}
	byName, err := st.GetRoleByName(ctx, entID, "memory-writer")
	if err != nil || byName.RoleID != role.RoleID {
		t.Fatalf("GetRoleByName: %+v err=%v", byName, err)
	}

	// Update replaces name + permissions.
	newName, newPerms := "reader", []string{string(authz.AgentMemoryRead)}
	upd, err := st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{Name: &newName, Permissions: &newPerms})
	if err != nil || upd.Name != "reader" || len(upd.Permissions) != 1 {
		t.Fatalf("UpdateRole: %+v err=%v", upd, err)
	}

	// List returns the single custom role.
	roles, err := st.ListRoles(ctx, entID)
	if err != nil || len(roles) != 1 || roles[0].RoleID != role.RoleID {
		t.Fatalf("ListRoles: %+v err=%v", roles, err)
	}

	// Tenant isolation: another enterprise sees none of it.
	_, otherEnt := signup(t, ctx, st, uniq("roles-other")+"@x.com")
	if rs, err := st.ListRoles(ctx, otherEnt); err != nil || len(rs) != 0 {
		t.Fatalf("ListRoles(other): %+v err=%v, want empty", rs, err)
	}
	if _, err := st.GetRole(ctx, otherEnt, role.RoleID); !errors.Is(err, authstore.ErrRoleNotFound) {
		t.Fatalf("GetRole(cross-tenant): want ErrRoleNotFound, got %v", err)
	}
}

// TestDeleteRoleInUse verifies a role assigned to a member cannot be deleted
// until the member is reassigned off it, and that ResolveForUser reflects the
// assignment.
func TestDeleteRoleInUse(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	now := time.Now()
	rootUser, entID := signup(t, ctx, st, uniq("del-root")+"@x.com")

	// A second member to assign the custom role to: invite an email, then have a
	// freshly signed-up user accept it (membership is granted on accept, not by
	// email match).
	memberUser, _ := signup(t, ctx, st, uniq("del-mem")+"@x.com")
	raw, _ := invite(t, ctx, st, entID, uniq("del-mem-inv")+"@x.com", authstore.RoleMember, rootUser, now.Add(authstore.InviteTTL))
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), memberUser, now); err != nil {
		t.Fatalf("AcceptInvitation: %v", err)
	}

	role, err := st.CreateRole(ctx, entID, "svc", []string{string(authz.AgentMemoryWrite)}, nil)
	if err != nil {
		t.Fatalf("CreateRole: %v", err)
	}

	// Assign the custom role to the member.
	if err := st.ChangeMemberRole(ctx, entID, memberUser, role.RoleID); err != nil {
		t.Fatalf("ChangeMemberRole(custom): %v", err)
	}
	// ResolveForUser now returns the custom role's grants.
	grant, err := st.ResolveForUser(ctx, memberUser, entID)
	if err != nil || !grant.Permissions.Has(authz.AgentMemoryWrite) || grant.Permissions.Has(authz.AgentAgentsDelete) {
		t.Fatalf("ResolveForUser(custom): %v err=%v", grant.Permissions.Slice(), err)
	}
	// The role was created with no selectors, so it confers agent.memory:write and
	// yet reaches no agent — the default-deny half of the grant.
	if !grant.Selectors.IsEmpty() {
		t.Fatalf("ResolveForUser(custom) selectors = %v, want empty", grant.Selectors.Strings())
	}

	// Deletion hard-fails while in use.
	if err := st.DeleteRole(ctx, entID, role.RoleID); !errors.Is(err, authstore.ErrRoleInUse) {
		t.Fatalf("DeleteRole(in-use): want ErrRoleInUse, got %v", err)
	}

	// Reassign the member to a built-in role, then deletion succeeds.
	if err := st.ChangeMemberRole(ctx, entID, memberUser, authstore.RoleMember); err != nil {
		t.Fatalf("ChangeMemberRole(reassign): %v", err)
	}
	if err := st.DeleteRole(ctx, entID, role.RoleID); err != nil {
		t.Fatalf("DeleteRole(after reassign): %v", err)
	}
	if _, err := st.GetRole(ctx, entID, role.RoleID); !errors.Is(err, authstore.ErrRoleNotFound) {
		t.Fatalf("GetRole(after delete): want ErrRoleNotFound, got %v", err)
	}

	// ChangeMemberRole to a non-existent custom role is rejected.
	if err := st.ChangeMemberRole(ctx, entID, memberUser, "no-such-role-id"); !errors.Is(err, authstore.ErrRoleNotFound) {
		t.Fatalf("ChangeMemberRole(missing custom): want ErrRoleNotFound, got %v", err)
	}
}
