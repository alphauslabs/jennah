package authstore_test

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
)

// TestUpdateRoleWritesOnlyWhatIsSupplied is the regression guard for the whole
// change, exercised against the emulator so it covers the mutation and not just
// the argument plumbing.
//
// UpdateRole once wrote Name and Permissions on every call, because neither
// carries presence on the wire. A caller renaming a role therefore emptied the
// permission set its holders were relying on, and got a 200 and the emptied role
// back. Each subtest below is one field being left alone while another moves.
func TestUpdateRoleWritesOnlyWhatIsSupplied(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	_, entID := signup(t, ctx, st, uniq("roleupd-root")+"@x.com")

	// One role per subtest: these mutate, and sharing would make the order matter.
	fresh := func(t *testing.T, name string) *authstore.Role {
		t.Helper()
		r, err := st.CreateRole(ctx, entID, uniq(name), []string{
			string(authz.AgentMemoryRead), string(authz.AgentMemoryWrite),
		}, map[authz.Namespace][]string{
			authz.NamespaceAgent:   {"support.*"},
			authz.NamespaceDataset: {"billing.*"},
		})
		if err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		return r
	}

	t.Run("rename keeps the permissions and both selector sets", func(t *testing.T) {
		role := fresh(t, "rename")
		newName := uniq("renamed")
		got, err := st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{Name: &newName})
		if err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
		if got.Name != newName {
			t.Errorf("name = %q, want the new one", got.Name)
		}
		if !sameSet(got.Permissions, role.Permissions) {
			t.Errorf("permissions = %v, want the original %v; a rename must not revoke a live grant",
				got.Permissions, role.Permissions)
		}
		if !sameSet(got.AgentSelectors, role.AgentSelectors) || !sameSet(got.DatasetSelectors, role.DatasetSelectors) {
			t.Errorf("selectors = %v / %v, want them untouched", got.AgentSelectors, got.DatasetSelectors)
		}
	})

	t.Run("changing permissions keeps the name", func(t *testing.T) {
		role := fresh(t, "perms")
		perms := []string{string(authz.AgentMemoryRead)}
		got, err := st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{Permissions: &perms})
		if err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
		if got.Name != role.Name {
			t.Errorf("name = %q, want the original %q", got.Name, role.Name)
		}
		if !sameSet(got.Permissions, perms) {
			t.Errorf("permissions = %v, want %v", got.Permissions, perms)
		}
	})

	t.Run("an unsupplied permission set is not an empty one", func(t *testing.T) {
		role := fresh(t, "unsupplied")
		newName := uniq("still-granted")
		// The shape that used to be destructive: a name, and nothing else.
		got, err := st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{Name: &newName})
		if err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
		if len(got.Permissions) == 0 {
			t.Fatal("the permission set was emptied by an update that never mentioned it")
		}
		// And the explicit clear, which is the operation that ambiguity used to
		// stand in for, still works.
		empty := []string{}
		got, err = st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{Permissions: &empty})
		if err != nil {
			t.Fatalf("UpdateRole(clear): %v", err)
		}
		if len(got.Permissions) != 0 {
			t.Errorf("permissions = %v, want an explicit clear to empty them", got.Permissions)
		}
	})

	t.Run("one selector namespace does not disturb the other", func(t *testing.T) {
		role := fresh(t, "selectors")
		got, err := st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{
			Selectors: map[authz.Namespace][]string{authz.NamespaceAgent: {"eu.*"}},
		})
		if err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
		if !sameSet(got.AgentSelectors, []string{"eu.*"}) {
			t.Errorf("agent selectors = %v, want the replacement", got.AgentSelectors)
		}
		if !sameSet(got.DatasetSelectors, role.DatasetSelectors) {
			t.Errorf("dataset selectors = %v, want them untouched", got.DatasetSelectors)
		}
		if !sameSet(got.Permissions, role.Permissions) || got.Name != role.Name {
			t.Errorf("a selector-only update moved the name or the permissions: %+v", got)
		}
	})

	t.Run("an empty update changes nothing but is not an error", func(t *testing.T) {
		role := fresh(t, "noop")
		got, err := st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{})
		if err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
		if got.Name != role.Name || !sameSet(got.Permissions, role.Permissions) ||
			!sameSet(got.AgentSelectors, role.AgentSelectors) || !sameSet(got.DatasetSelectors, role.DatasetSelectors) {
			t.Errorf("an update supplying nothing changed something: %+v vs %+v", got, role)
		}
	})

	t.Run("a missing role is still not found", func(t *testing.T) {
		name := "whatever"
		if _, err := st.UpdateRole(ctx, entID, "no-such-role", authstore.RoleUpdate{Name: &name}); !errors.Is(err, authstore.ErrRoleNotFound) {
			t.Errorf("UpdateRole(missing) = %v, want ErrRoleNotFound", err)
		}
	})

	t.Run("an unsupplied name cannot collide with itself", func(t *testing.T) {
		// Uniqueness is only queried when the name is actually written. If it were
		// checked unconditionally against an unsupplied (empty) name, an update
		// would either collide with a blank-named row or check nothing meaningful.
		role := fresh(t, "nocollide")
		perms := []string{string(authz.AgentMemoryRead)}
		if _, err := st.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{Permissions: &perms}); err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
	})
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}
