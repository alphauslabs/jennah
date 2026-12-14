package services

import (
	"context"
	"testing"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// End-to-end coverage of the selector WRITE paths, through the production
// authorization interceptor against a real store — the half that unit tests on the
// policy helpers cannot reach: presence semantics on UpdateRole, what a stored role
// actually round-trips, redaction on read, and assignment containment.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 TEST_SPANNER_DB=... go test ./jennah/services/ -run AgentSelectors_E2E
func TestAgentSelectors_E2E(t *testing.T) {
	ctx := context.Background()
	s := newAuthService(t, ctx)
	st := s.appdata.AuthStore

	rootEmail := uniqEmail("selroot")
	root, err := st.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: uuid.NewString(), Email: rootEmail, EmailVerified: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	entID := root.ActiveEnterpriseID
	rootCtx := ctxAs(root.UserID, entID, rootEmail)

	// join creates a fresh account and makes it a member of entID holding roleID.
	// Membership is granted on ACCEPT, never by email match, so this mirrors the real
	// path: root invites, the new account accepts, then the role is assigned.
	join := func(t *testing.T, label, roleID string) context.Context {
		t.Helper()
		email := uniqEmail(label)
		acct, err := st.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: uuid.NewString(), Email: email, EmailVerified: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if _, err := st.InviteMember(ctx, authstore.InviteInput{
			EnterpriseID:    entID,
			Email:           uniqEmail(label + "-inv"),
			Role:            authstore.RoleMember,
			InvitedByUserID: root.UserID,
			TokenHash:       token.HashInviteToken(label + "-" + acct.UserID),
			ExpiresAt:       now.Add(authstore.InviteTTL),
		}); err != nil {
			t.Fatalf("InviteMember(%s): %v", label, err)
		}
		if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(label+"-"+acct.UserID), acct.UserID, now); err != nil {
			t.Fatalf("AcceptInvitation(%s): %v", label, err)
		}
		if err := st.ChangeMemberRole(ctx, entID, acct.UserID, roleID); err != nil {
			t.Fatalf("ChangeMemberRole(%s): %v", label, err)
		}
		return ctxAs(acct.UserID, entID, email)
	}

	mw := authorizemw.UnaryInterceptor(st)
	createRole := func(ctx context.Context, in *authpb.CreateRoleRequest) (*authpb.CreateRoleResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_CreateRole_FullMethodName, in, s.CreateRole)
	}
	updateRole := func(ctx context.Context, in *authpb.UpdateRoleRequest) (*authpb.UpdateRoleResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_UpdateRole_FullMethodName, in, s.UpdateRole)
	}
	getRole := func(ctx context.Context, in *authpb.GetRoleRequest) (*authpb.GetRoleResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_GetRole_FullMethodName, in, s.GetRole)
	}
	createKey := func(ctx context.Context, in *authpb.CreateApiKeyRequest) (*authpb.CreateApiKeyResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_CreateApiKey_FullMethodName, in, s.CreateApiKey)
	}

	dataPlane := []string{
		string(authz.AgentAgentsRead), string(authz.AgentMemoryRead), string(authz.AgentMemoryWrite),
	}

	// --- Root defines a subtree role -----------------------------------------
	res, err := createRole(rootCtx, &authpb.CreateRoleRequest{
		Name:           "support-team",
		Permissions:    dataPlane,
		AgentSelectors: []string{"support.*"},
	})
	if err != nil {
		t.Fatalf("CreateRole(support.*): %v", err)
	}
	supportRole := res.GetRole()
	if got := supportRole.GetAgentSelectors(); len(got) != 1 || got[0] != "support.*" {
		t.Fatalf("stored selectors = %v, want [support.*]", got)
	}

	// A role created with no selectors reaches no agent — permissions without reach
	// is a legitimate, and default, combination.
	res, err = createRole(rootCtx, &authpb.CreateRoleRequest{Name: "reader-no-agents", Permissions: dataPlane})
	if err != nil {
		t.Fatalf("CreateRole(no selectors): %v", err)
	}
	if got := res.GetRole().GetAgentSelectors(); len(got) != 0 {
		t.Fatalf("selectors = %v, want none", got)
	}

	// --- Malformed selectors are InvalidArgument, not a denial ---------------
	for _, bad := range []string{"sup*.bot", "support/tier1/*", "support..*", "support.", ".support", "Support.*", "support*"} {
		if _, err := createRole(rootCtx, &authpb.CreateRoleRequest{
			Name: "bad-" + uuid.NewString(), Permissions: dataPlane, AgentSelectors: []string{bad},
		}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateRole(selector %q): got %v, want InvalidArgument", bad, err)
		}
	}

	// --- UpdateRole presence semantics --------------------------------------
	// An UNSET agent_selectors leaves the stored set alone. This is the case that
	// would silently revoke a team's access if the field were a bare repeated field:
	// a console that renames a role sends no selectors.
	upd, err := updateRole(rootCtx, &authpb.UpdateRoleRequest{
		RoleId: supportRole.GetRoleId(), Name: "support-team-renamed", Permissions: dataPlane,
	})
	if err != nil {
		t.Fatalf("UpdateRole(rename only): %v", err)
	}
	if got := upd.GetRole().GetAgentSelectors(); len(got) != 1 || got[0] != "support.*" {
		t.Fatalf("after a rename-only update, selectors = %v, want [support.*] preserved", got)
	}

	// A PRESENT but empty list clears them — an explicit revocation.
	upd, err = updateRole(rootCtx, &authpb.UpdateRoleRequest{
		RoleId:         supportRole.GetRoleId(),
		Name:           "support-team-renamed",
		Permissions:    dataPlane,
		AgentSelectors: &authpb.AgentSelectorList{},
	})
	if err != nil {
		t.Fatalf("UpdateRole(clear): %v", err)
	}
	if got := upd.GetRole().GetAgentSelectors(); len(got) != 0 {
		t.Fatalf("after an explicit empty list, selectors = %v, want cleared", got)
	}

	// And a present non-empty list replaces them.
	upd, err = updateRole(rootCtx, &authpb.UpdateRoleRequest{
		RoleId:         supportRole.GetRoleId(),
		Name:           "support-team-renamed",
		Permissions:    dataPlane,
		AgentSelectors: &authpb.AgentSelectorList{Selectors: []string{"support.tier1.*"}},
	})
	if err != nil {
		t.Fatalf("UpdateRole(replace): %v", err)
	}
	if got := upd.GetRole().GetAgentSelectors(); len(got) != 1 || got[0] != "support.tier1.*" {
		t.Fatalf("after a replace, selectors = %v, want [support.tier1.*]", got)
	}

	// --- UpdateRole: name and permissions are optional too -------------------
	// A dedicated role, because these assertions empty a permission set and the
	// delegated tests below rely on supportRole keeping its shape.
	res, err = createRole(rootCtx, &authpb.CreateRoleRequest{
		Name: "optional-fields", Permissions: dataPlane, AgentSelectors: []string{"support.*"},
	})
	if err != nil {
		t.Fatalf("CreateRole(optional-fields): %v", err)
	}
	optRole := res.GetRole()

	// THE CASE THIS WHOLE SHAPE EXISTS FOR: a request carrying only a new name.
	// It used to write an empty permission set over a live grant and answer OK,
	// because a bare repeated field cannot distinguish absent from empty.
	upd, err = updateRole(rootCtx, &authpb.UpdateRoleRequest{
		RoleId: optRole.GetRoleId(), Name: "optional-fields-renamed",
	})
	if err != nil {
		t.Fatalf("UpdateRole(name only): %v", err)
	}
	if got := upd.GetRole().GetPermissions(); len(got) != len(dataPlane) {
		t.Fatalf("after a name-only update, permissions = %v, want the original %v preserved", got, dataPlane)
	}
	if got := upd.GetRole().GetAgentSelectors(); len(got) != 1 || got[0] != "support.*" {
		t.Fatalf("after a name-only update, selectors = %v, want [support.*] preserved", got)
	}

	// A permissions-only request leaves the name alone, the other half of the
	// same bug.
	upd, err = updateRole(rootCtx, &authpb.UpdateRoleRequest{
		RoleId: optRole.GetRoleId(), Permissions: []string{string(authz.AgentMemoryRead)},
	})
	if err != nil {
		t.Fatalf("UpdateRole(permissions only): %v", err)
	}
	if got := upd.GetRole().GetName(); got != "optional-fields-renamed" {
		t.Fatalf("after a permissions-only update, name = %q, want it preserved", got)
	}

	// The two clearing signals disagreeing is an error, not a precedence rule.
	_, err = updateRole(rootCtx, &authpb.UpdateRoleRequest{
		RoleId:           optRole.GetRoleId(),
		Permissions:      dataPlane,
		ClearPermissions: true,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("UpdateRole(clear + non-empty): got %v, want InvalidArgument", err)
	}

	// And clearing, which is the operation the old ambiguity stood in for, is
	// reachable by saying so.
	upd, err = updateRole(rootCtx, &authpb.UpdateRoleRequest{
		RoleId: optRole.GetRoleId(), ClearPermissions: true,
	})
	if err != nil {
		t.Fatalf("UpdateRole(clear_permissions): %v", err)
	}
	if got := upd.GetRole().GetPermissions(); len(got) != 0 {
		t.Fatalf("after clear_permissions, permissions = %v, want empty", got)
	}
	if got := upd.GetRole().GetName(); got != "optional-fields-renamed" {
		t.Fatalf("clearing permissions moved the name to %q", got)
	}

	// --- Delegated caller: anti-escalation on both halves -------------------
	// A lead holds role management plus the support subtree, but NOT access:manage.
	res, err = createRole(rootCtx, &authpb.CreateRoleRequest{
		Name: "support-lead",
		Permissions: append([]string{
			string(authz.IAMRolesManage), string(authz.IAMRolesRead), string(authz.IAMMembersManage),
			string(authz.AgentAccessRead),
		}, dataPlane...),
		AgentSelectors: []string{"support.*"},
	})
	if err != nil {
		t.Fatalf("CreateRole(support-lead): %v", err)
	}
	leadRoleID := res.GetRole().GetRoleId()

	leadCtx := join(t, "lead", leadRoleID)

	// The lead may carve a narrower subtree...
	if _, err := createRole(leadCtx, &authpb.CreateRoleRequest{
		Name: "support-tier2", Permissions: dataPlane, AgentSelectors: []string{"support.tier2.*"},
	}); status.Code(err) != codes.PermissionDenied {
		// ...but only with access:manage, which the lead deliberately lacks: setting a
		// non-empty selector set is itself the privileged act.
		t.Fatalf("lead defining a role with selectors: got %v, want PermissionDenied (no access:manage)", err)
	}

	// ...and cannot escape their subtree even if they held access:manage, because
	// containment is checked separately. Give a second delegate both, scoped to
	// support.*, and confirm the boundary.
	res, err = createRole(rootCtx, &authpb.CreateRoleRequest{
		Name: "support-granter",
		Permissions: append([]string{
			string(authz.IAMRolesManage), string(authz.IAMRolesRead), string(authz.AgentAccessManage),
			string(authz.AgentAccessRead),
		}, dataPlane...),
		AgentSelectors: []string{"support.*"},
	})
	if err != nil {
		t.Fatalf("CreateRole(support-granter): %v", err)
	}
	granterCtx := join(t, "granter", res.GetRole().GetRoleId())

	// Inside the subtree: allowed.
	if _, err := createRole(granterCtx, &authpb.CreateRoleRequest{
		Name: "support-tier2", Permissions: dataPlane, AgentSelectors: []string{"support.tier2.*"},
	}); err != nil {
		t.Fatalf("granter carving support.tier2.*: %v", err)
	}
	// Outside it, and the raw-prefix trap, and blanket: all refused.
	for _, escape := range [][]string{
		{"finance.*"},
		{"supportive.*"},
		{"supportive-bot"},
		{"*"},
		{"support.tier3.*", "finance.ledger"}, // one good, one bad → whole set refused
	} {
		if _, err := createRole(granterCtx, &authpb.CreateRoleRequest{
			Name: "escape-" + uuid.NewString(), Permissions: dataPlane, AgentSelectors: escape,
		}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("granter requesting %v: got %v, want PermissionDenied", escape, err)
		}
	}

	// --- Read gating ---------------------------------------------------------
	// A member holding iam.roles:read but not agent.access:read sees the role without
	// its selectors — omitted, so it can never be mistaken for "no agent access".
	res, err = createRole(rootCtx, &authpb.CreateRoleRequest{
		Name:           "role-reader",
		Permissions:    []string{string(authz.IAMRolesRead)},
		AgentSelectors: []string{"support.*"},
	})
	if err != nil {
		t.Fatalf("CreateRole(role-reader): %v", err)
	}
	readerCtx := join(t, "reader", res.GetRole().GetRoleId())

	got, err := getRole(readerCtx, &authpb.GetRoleRequest{RoleId: leadRoleID})
	if err != nil {
		t.Fatalf("GetRole as a non-access:read caller: %v", err)
	}
	if sel := got.GetRole().GetAgentSelectors(); len(sel) != 0 {
		t.Errorf("selectors leaked to a caller without agent.access:read: %v", sel)
	}
	// The lead holds agent.access:read, so they see them.
	got, err = getRole(leadCtx, &authpb.GetRoleRequest{RoleId: leadRoleID})
	if err != nil {
		t.Fatalf("GetRole as an access:read caller: %v", err)
	}
	if sel := got.GetRole().GetAgentSelectors(); len(sel) != 1 || sel[0] != "support.*" {
		t.Errorf("selectors = %v, want [support.*] visible to an access:read caller", sel)
	}

	// --- API keys ------------------------------------------------------------
	// Omitted selectors default to NONE, not blanket.
	key, err := createKey(rootCtx, &authpb.CreateApiKeyRequest{Label: "no-agents"})
	if err != nil {
		t.Fatalf("CreateApiKey(no selectors): %v", err)
	}
	if sel := key.GetKey().GetAgentSelectors(); len(sel) != 0 {
		t.Fatalf("a key created without selectors carries %v, want none", sel)
	}
	// A key bound to one agent.
	key, err = createKey(rootCtx, &authpb.CreateApiKeyRequest{
		Label: "one-agent", AgentSelectors: []string{"support.tier1.bot-01"},
	})
	if err != nil {
		t.Fatalf("CreateApiKey(one agent): %v", err)
	}
	if sel := key.GetKey().GetAgentSelectors(); len(sel) != 1 || sel[0] != "support.tier1.bot-01" {
		t.Fatalf("key selectors = %v, want [support.tier1.bot-01]", sel)
	}
	// A key cannot exceed its creator's reach, and blanket needs access:manage.
	if _, err := createKey(granterCtx, &authpb.CreateApiKeyRequest{
		Label: "escape", AgentSelectors: []string{"finance.*"},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("key beyond the creator's reach: got %v, want PermissionDenied", err)
	}
	// Malformed → InvalidArgument.
	if _, err := createKey(rootCtx, &authpb.CreateApiKeyRequest{
		Label: "bad", AgentSelectors: []string{"sup*.bot"},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("malformed key selector: got %v, want InvalidArgument", err)
	}
}
