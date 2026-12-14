package services

import (
	"context"
	"reflect"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
)

// TestCallerPermissions covers the WhoAmI permissions source: the sorted catalog
// strings of the set the authorization interceptor attached, and nil when none
// were attached (pass-through mode → console falls back to the built-in role).
func TestCallerPermissions(t *testing.T) {
	// No permissions attached → nil.
	if got := callerPermissions(context.Background()); got != nil {
		t.Errorf("no perms: got %v, want nil", got)
	}

	// Attached set → sorted string slice.
	ctx := authz.WithPermissions(context.Background(),
		authz.NewSet(authz.IAMRolesManage, authz.AgentMemoryRead))
	got := callerPermissions(ctx)
	want := []string{string(authz.AgentMemoryRead), string(authz.IAMRolesManage)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("callerPermissions = %v, want %v (sorted)", got, want)
	}
}

// TestMemberProtoRoleMapping verifies memberProto surfaces a built-in role on
// the Role enum and a custom role's id on CustomRoleId (with Role left
// ROLE_UNSPECIFIED), so a client can tell the two apart.
func TestMemberProtoRoleMapping(t *testing.T) {
	// Built-in role → Role enum, no custom id.
	got := memberProto(&authstore.Member{UserID: "u1", Email: "a@x.io", Role: authz.RoleAdmin})
	if got.GetRole() != authpb.Role_ROLE_ADMIN {
		t.Errorf("builtin: Role = %v, want ROLE_ADMIN", got.GetRole())
	}
	if got.GetCustomRoleId() != "" {
		t.Errorf("builtin: CustomRoleId = %q, want empty", got.GetCustomRoleId())
	}

	// Custom role id → CustomRoleId, Role left unspecified.
	got = memberProto(&authstore.Member{UserID: "u2", Email: "b@x.io", Role: "role-abc123"})
	if got.GetRole() != authpb.Role_ROLE_UNSPECIFIED {
		t.Errorf("custom: Role = %v, want ROLE_UNSPECIFIED", got.GetRole())
	}
	if got.GetCustomRoleId() != "role-abc123" {
		t.Errorf("custom: CustomRoleId = %q, want role-abc123", got.GetCustomRoleId())
	}

	// Owner (root) is a built-in, surfaced on the enum.
	got = memberProto(&authstore.Member{UserID: "u3", Role: authz.RoleRoot})
	if got.GetRole() != authpb.Role_ROLE_ROOT {
		t.Errorf("root: Role = %v, want ROLE_ROOT", got.GetRole())
	}
	if got.GetCustomRoleId() != "" {
		t.Errorf("root: CustomRoleId = %q, want empty", got.GetCustomRoleId())
	}
}
