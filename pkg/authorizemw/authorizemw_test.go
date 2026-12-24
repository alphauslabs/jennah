package authorizemw

import (
	"context"
	"errors"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeResolver returns a fixed grant (or an error) for a user principal.
type fakeResolver struct {
	perms authz.PermissionSet
	sels  authz.SelectorSet
	err   error
}

func (f fakeResolver) ResolveForUser(context.Context, string, string) (authz.Grant, error) {
	return authz.Grant{Permissions: f.perms, Selectors: authz.AgentGrants(f.sels)}, f.err
}

// invoke runs the interceptor for a method with the given identity and reports
// whether the handler ran plus the returned error.
func invoke(t *testing.T, r Resolver, id *authctx.Identity, method string) (ran bool, err error) {
	t.Helper()
	ctx := context.Background()
	if id != nil {
		ctx = authctx.With(ctx, id)
	}
	ic := UnaryInterceptor(r)
	_, err = ic(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
		ran = true
		return nil, nil
	})
	return ran, err
}

func code(err error) codes.Code { return status.Code(err) }

func TestUserPermittedMethodProceeds(t *testing.T) {
	r := fakeResolver{perms: authz.NewSet(authz.AgentAgentsCreate)}
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	ran, err := invoke(t, r, id, agentpb.AgentService_CreateAgent_FullMethodName)
	if err != nil || !ran {
		t.Fatalf("permitted CreateAgent: ran=%v err=%v", ran, err)
	}
}

func TestUserMissingPermissionDenied(t *testing.T) {
	// member-equivalent set lacks agents:delete.
	r := fakeResolver{perms: authz.NewSet(authz.AgentAgentsRead)}
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	ran, err := invoke(t, r, id, agentpb.AgentService_DeleteAgent_FullMethodName)
	if ran || code(err) != codes.PermissionDenied {
		t.Fatalf("DeleteAgent without perm: ran=%v err=%v (want PermissionDenied)", ran, err)
	}
}

func TestUnmappedMethodDeniedFailClosed(t *testing.T) {
	r := fakeResolver{perms: authz.NewSet(authz.AgentAgentsCreate)}
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	ran, err := invoke(t, r, id, "/jennahapi.auth.v1.AuthService/SomeFutureUngatedRPC")
	if ran || code(err) != codes.PermissionDenied {
		t.Fatalf("unmapped method: ran=%v err=%v (want PermissionDenied)", ran, err)
	}
}

func TestNoPermissionMethodBypasses(t *testing.T) {
	// WhoAmI requires no catalog permission; even an empty set proceeds.
	r := fakeResolver{perms: authz.NewSet()}
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	ran, err := invoke(t, r, id, authpb.AuthService_WhoAmI_FullMethodName)
	if err != nil || !ran {
		t.Fatalf("WhoAmI: ran=%v err=%v", ran, err)
	}
}

func TestNoIdentityPassesThrough(t *testing.T) {
	// An authmw-allowlisted method reaches the interceptor with no identity.
	ran, err := invoke(t, fakeResolver{}, nil, authpb.AuthService_StartLogin_FullMethodName)
	if err != nil || !ran {
		t.Fatalf("no-identity passthrough: ran=%v err=%v", ran, err)
	}
}

func TestNotMemberDenied(t *testing.T) {
	r := fakeResolver{err: authstore.ErrNotMember}
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	ran, err := invoke(t, r, id, agentpb.AgentService_ListAgents_FullMethodName)
	if ran || code(err) != codes.PermissionDenied {
		t.Fatalf("not-member: ran=%v err=%v (want PermissionDenied)", ran, err)
	}
}

func TestResolverErrorFailsClosedInternal(t *testing.T) {
	r := fakeResolver{err: errors.New("spanner unavailable")}
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	ran, err := invoke(t, r, id, agentpb.AgentService_ListAgents_FullMethodName)
	if ran || code(err) != codes.Internal {
		t.Fatalf("resolver error: ran=%v err=%v (want Internal)", ran, err)
	}
}

func TestAPIKeyEvaluatedAgainstScopes(t *testing.T) {
	// A key scoped to only memory:write may commit memory but not delete agents.
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e", ViaAPIKey: true, Scopes: []string{string(authz.AgentMemoryWrite)}}
	if ran, err := invoke(t, nil, id, agentpb.MemoryService_CommitMemory_FullMethodName); err != nil || !ran {
		t.Fatalf("scoped key CommitMemory: ran=%v err=%v", ran, err)
	}
	if ran, err := invoke(t, nil, id, agentpb.AgentService_DeleteAgent_FullMethodName); ran || code(err) != codes.PermissionDenied {
		t.Fatalf("scoped key DeleteAgent: ran=%v err=%v (want PermissionDenied)", ran, err)
	}
}

func TestUnscopedAPIKeyGetsMemberDefault(t *testing.T) {
	// A key with no scopes defaults to the member data-plane set: it can create
	// agents but cannot manage keys (management-class is never in the default).
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e", ViaAPIKey: true}
	if ran, err := invoke(t, nil, id, agentpb.AgentService_CreateAgent_FullMethodName); err != nil || !ran {
		t.Fatalf("unscoped key CreateAgent: ran=%v err=%v", ran, err)
	}
	if ran, err := invoke(t, nil, id, authpb.AuthService_CreateApiKey_FullMethodName); ran || code(err) != codes.PermissionDenied {
		t.Fatalf("unscoped key CreateApiKey: ran=%v err=%v (want PermissionDenied)", ran, err)
	}
}

// TestTransferRootReachesHandler pins the interceptor's half of the identity-based
// authorization contract: TransferRoot is on the no-permission allowlist, so the
// interceptor MUST let an ordinary admin through and leave the decision to the
// handler (which checks live root status inside its Spanner transaction). If this
// ever starts denying, someone has added a permission entry for TransferRoot —
// which cannot work, because root and admin hold identical permission sets.
func TestTransferRootReachesHandler(t *testing.T) {
	// An admin-equivalent caller: every catalog permission.
	adminPerms, _ := authz.Expand(authz.RoleAdmin)
	r := fakeResolver{perms: adminPerms}
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	if ran, err := invoke(t, r, id, authpb.AuthService_TransferRoot_FullMethodName); err != nil || !ran {
		t.Fatalf("admin reaching TransferRoot handler: ran=%v err=%v (interceptor must not decide this)", ran, err)
	}
	// A member with no management permissions also reaches the handler — the
	// interceptor does not gate this method at all; the handler refuses non-roots.
	memberPerms, _ := authz.Expand(authz.RoleMember)
	if ran, err := invoke(t, fakeResolver{perms: memberPerms}, id, authpb.AuthService_TransferRoot_FullMethodName); err != nil || !ran {
		t.Fatalf("member reaching TransferRoot handler: ran=%v err=%v", ran, err)
	}
}

// The billing read is gated like any other read: a caller whose effective
// permissions omit billing.plan:read never reaches the handler, so no subscription
// data is produced for it to leak. The built-in member holds the permission, which
// is what keeps today's console working for ordinary members.
func TestBillingStateGatedByPermission(t *testing.T) {
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	m := billingpb.BillingService_GetBillingState_FullMethodName

	// A custom role shaped like "contractor": full data plane, no commercial view.
	narrow := authz.NewSet(authz.AgentAgentsRead, authz.AgentMemoryRead, authz.IAMMembersRead)
	if ran, err := invoke(t, fakeResolver{perms: narrow}, id, m); ran || code(err) != codes.PermissionDenied {
		t.Fatalf("caller without billing.plan:read: ran=%v err=%v (want PermissionDenied)", ran, err)
	}

	memberPerms, _ := authz.Expand(authz.RoleMember)
	if ran, err := invoke(t, fakeResolver{perms: memberPerms}, id, m); err != nil || !ran {
		t.Fatalf("member reading billing state: ran=%v err=%v (member must keep its pre-permission reach)", ran, err)
	}

	// A key scoped away from billing is refused for the same reason a custom role
	// is — the scope set IS the key's effective permissions.
	key := &authctx.Identity{UserID: "u", EnterpriseID: "e", ViaAPIKey: true, Scopes: []string{string(authz.AgentMemoryWrite)}}
	if ran, err := invoke(t, nil, key, m); ran || code(err) != codes.PermissionDenied {
		t.Fatalf("scoped key reading billing state: ran=%v err=%v (want PermissionDenied)", ran, err)
	}
	// ...while an unscoped key inherits the member default, which includes it.
	unscoped := &authctx.Identity{UserID: "u", EnterpriseID: "e", ViaAPIKey: true}
	if ran, err := invoke(t, nil, unscoped, m); err != nil || !ran {
		t.Fatalf("unscoped key reading billing state: ran=%v err=%v", ran, err)
	}
}

// The interceptor's half of the non-delegable bind rule: BindMarketplaceRegistration
// is on the no-permission allowlist, so even a caller holding nothing reaches the
// handler, where the live Memberships role decides. If this starts denying, someone
// has added a billing manage permission — which the catalog deliberately lacks,
// because binding commits the enterprise to a paid agreement.
func TestBindReachesHandlerRegardlessOfPermissions(t *testing.T) {
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	m := billingpb.BillingService_BindMarketplaceRegistration_FullMethodName
	for _, perms := range []authz.PermissionSet{authz.NewSet(), mustExpand(t, authz.RoleMember), mustExpand(t, authz.RoleAdmin)} {
		if ran, err := invoke(t, fakeResolver{perms: perms}, id, m); err != nil || !ran {
			t.Fatalf("bind must reach the handler (perms=%v): ran=%v err=%v", perms.Slice(), ran, err)
		}
	}
}

func mustExpand(t *testing.T, role string) authz.PermissionSet {
	t.Helper()
	s, ok := authz.Expand(role)
	if !ok {
		t.Fatalf("Expand(%s) not ok", role)
	}
	return s
}

func TestOAuthIntersectionAndManagementStripping(t *testing.T) {
	live := fakeResolver{
		perms: authz.NewSet(authz.AgentAgentsRead, authz.AgentMemoryRead, authz.IAMApiKeysCreate, authz.IAMMembersManage),
		sels:  authz.NewSelectorSet(authz.Selector("support.*")),
	}
	id := &authctx.Identity{
		UserID:         "u",
		EnterpriseID:   "e",
		ViaOAuth:       true,
		OAuthGrantID:   "g1",
		Scopes:         []string{string(authz.AgentAgentsRead), string(authz.AgentMemoryWrite), string(authz.IAMApiKeysCreate)},
		AgentSelectors: []string{"support.bot-01", "sales.bot-02"},
	}

	var gotPerms authz.PermissionSet
	var gotSels authz.SelectorGrants
	ic := UnaryInterceptor(live)
	ctx := authctx.With(context.Background(), id)
	_, err := ic(ctx, nil, &grpc.UnaryServerInfo{FullMethod: agentpb.AgentService_ListAgents_FullMethodName}, func(ctx context.Context, _ any) (any, error) {
		gotPerms, _ = authz.FromContext(ctx)
		gotSels, _ = authz.SelectorsFromContext(ctx)
		return nil, nil
	})
	if err != nil {
		t.Fatalf("expected ListAgents allowed, got %v", err)
	}
	// Management-class iam.apikeys:create stripped, unheld agent.memory:write dropped, unconsented agent.memory:read excluded.
	if gotPerms.Has(authz.IAMApiKeysCreate) || gotPerms.Has(authz.AgentMemoryWrite) || gotPerms.Has(authz.AgentMemoryRead) {
		t.Fatalf("unexpected intersected perms: %v", gotPerms.Slice())
	}
	if !gotPerms.Has(authz.AgentAgentsRead) {
		t.Fatalf("expected agent.agents:read in perms: %v", gotPerms.Slice())
	}
	if s := gotSels.For(authz.NamespaceAgent).Strings(); len(s) != 1 || s[0] != "support.bot-01" {
		t.Fatalf("intersected agent selectors = %v, want [support.bot-01]", s)
	}

	// Management RPC denied even when both live user and grant carry iam.apikeys:create.
	if ran, err := invoke(t, live, id, authpb.AuthService_CreateApiKey_FullMethodName); ran || code(err) != codes.PermissionDenied {
		t.Fatalf("oauth CreateApiKey: ran=%v err=%v, want PermissionDenied", ran, err)
	}

	// Removed user denied immediately.
	removed := fakeResolver{err: authstore.ErrNotMember}
	if ran, err := invoke(t, removed, id, agentpb.AgentService_ListAgents_FullMethodName); ran || code(err) != codes.PermissionDenied {
		t.Fatalf("removed user oauth call: ran=%v err=%v, want PermissionDenied", ran, err)
	}

	// Nil resolver fails closed for OAuth principal.
	if ran, err := invoke(t, nil, id, agentpb.AgentService_ListAgents_FullMethodName); ran || code(err) != codes.PermissionDenied {
		t.Fatalf("nil resolver oauth call: ran=%v err=%v, want PermissionDenied", ran, err)
	}

	// Empty scopes grant no permissions (unlike unscoped API keys).
	empty := &authctx.Identity{UserID: "u", EnterpriseID: "e", ViaOAuth: true, OAuthGrantID: "g2"}
	if ran, err := invoke(t, live, empty, agentpb.AgentService_ListAgents_FullMethodName); ran || code(err) != codes.PermissionDenied {
		t.Fatalf("empty-scope oauth call: ran=%v err=%v, want PermissionDenied", ran, err)
	}
}
