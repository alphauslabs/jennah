package services

import (
	"context"
	"testing"

	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ctxWithPerms returns a context carrying the given effective permissions, as
// the authorization interceptor would attach for a request.
func ctxWithPerms(perms ...authz.Permission) context.Context {
	return authz.WithPermissions(context.Background(), authz.NewSet(perms...))
}

// TestCheckGrantable covers the role anti-escalation policy: unknown/wildcard →
// InvalidArgument, a held permission → ok, an unheld permission → PermissionDenied.
func TestCheckGrantable(t *testing.T) {
	admin := []authz.Permission{authz.AgentMemoryRead, authz.AgentMemoryWrite, authz.IAMApiKeysCreate}

	// Caller may grant permissions they hold.
	if err := checkGrantable(ctxWithPerms(admin...), []string{string(authz.AgentMemoryRead)}); err != nil {
		t.Fatalf("grant held perm: unexpected err %v", err)
	}
	// Unknown / wildcard → InvalidArgument.
	if err := checkGrantable(ctxWithPerms(admin...), []string{"agent.agents:*"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("wildcard: got %v, want InvalidArgument", err)
	}
	// A known permission the caller lacks → PermissionDenied (anti-escalation).
	if err := checkGrantable(ctxWithPerms(admin...), []string{string(authz.AgentAgentsDelete)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("escalation: got %v, want PermissionDenied", err)
	}
}

// TestCheckAssignableBuiltin is the regression guard for the built-in-role
// escalation fix: a caller holding only iam.members:manage cannot assign the
// full-catalog admin role, while an admin-equivalent caller can; assigning
// member requires holding the member permission set.
func TestCheckAssignableBuiltin(t *testing.T) {

	// A delegate holding only iam.members:manage may NOT assign admin (admin
	// grants the whole catalog, which the delegate does not hold).
	delegate := ctxWithPerms(authz.IAMMembersManage)
	if err := checkAssignableBuiltin(delegate, authz.RoleAdmin); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("delegate assigning admin: got %v, want PermissionDenied", err)
	}
	// The same delegate cannot assign member either (lacks the data-plane perms).
	if err := checkAssignableBuiltin(delegate, authz.RoleMember); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("delegate assigning member: got %v, want PermissionDenied", err)
	}

	// An admin-equivalent caller (holds every catalog permission) may assign admin.
	admin, _ := authz.Expand(authz.RoleAdmin)
	adminCtx := authz.WithPermissions(context.Background(), admin)
	if err := checkAssignableBuiltin(adminCtx, authz.RoleAdmin); err != nil {
		t.Fatalf("admin assigning admin: unexpected err %v", err)
	}
	if err := checkAssignableBuiltin(adminCtx, authz.RoleMember); err != nil {
		t.Fatalf("admin assigning member: unexpected err %v", err)
	}

	// A caller holding exactly the member set may assign member but not admin.
	member, _ := authz.Expand(authz.RoleMember)
	memberCtx := authz.WithPermissions(context.Background(), member)
	if err := checkAssignableBuiltin(memberCtx, authz.RoleMember); err != nil {
		t.Fatalf("member assigning member: unexpected err %v", err)
	}
	if err := checkAssignableBuiltin(memberCtx, authz.RoleAdmin); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member assigning admin: got %v, want PermissionDenied", err)
	}
}

// TestValidateKeyScopes covers API-key scope validation: empty → default (nil),
// management permission → InvalidArgument, escalation → PermissionDenied, and a
// valid held data-plane scope → returned as-is.
func TestValidateKeyScopes(t *testing.T) {
	caller := []authz.Permission{authz.AgentMemoryRead, authz.AgentMemoryWrite, authz.IAMApiKeysCreate}
	ctx := ctxWithPerms(caller...)

	// Empty → nil (member-equivalent default applied at resolution).
	if got, err := validateKeyScopes(ctx, nil); err != nil || got != nil {
		t.Fatalf("empty scopes: got %v err %v, want nil,nil", got, err)
	}
	// Valid held data-plane scope → returned.
	got, err := validateKeyScopes(ctx, []string{string(authz.AgentMemoryWrite)})
	if err != nil || len(got) != 1 {
		t.Fatalf("valid scope: got %v err %v", got, err)
	}
	// Management-class permission is never grantable to a key (even though the
	// caller holds iam.apikeys:create).
	if _, err := validateKeyScopes(ctx, []string{string(authz.IAMApiKeysCreate)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("management scope: got %v, want InvalidArgument", err)
	}
	// A data-plane permission the caller lacks → PermissionDenied.
	if _, err := validateKeyScopes(ctx, []string{string(authz.AgentAgentsDelete)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("escalation scope: got %v, want PermissionDenied", err)
	}
	// Unknown permission → InvalidArgument.
	if _, err := validateKeyScopes(ctx, []string{"bogus:perm"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown scope: got %v, want InvalidArgument", err)
	}
}
