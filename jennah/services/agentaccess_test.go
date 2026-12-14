package services

import (
	"context"
	"testing"

	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ctxWithGrant returns a context carrying both halves of a resolved grant, as the
// authorization interceptor attaches them for a request.
func ctxWithGrant(t *testing.T, perms []authz.Permission, selectors ...string) context.Context {
	t.Helper()
	set, err := authz.ParseSelectorSet(authz.NamespaceAgent, selectors)
	if err != nil {
		t.Fatalf("test setup %v: %v", selectors, err)
	}
	ctx := authz.WithPermissions(context.Background(), authz.NewSet(perms...))
	return authz.WithSelectors(ctx, authz.AgentGrants(set))
}

// visibleAgents is the reach used by the FILTERING path (ListAgents). It must be the
// resolved selector set and nothing more: no permission widens it, so a listing can
// never show more than a direct read would allow.
func TestVisibleAgents(t *testing.T) {
	// A subtree selector passes through as-is.
	got := visibleAgents(ctxWithGrant(t, []authz.Permission{authz.AgentAgentsRead}, "support.*"))
	if !got.Match("support.tier1.bot") || got.Match("finance.ledger") {
		t.Errorf("reach = %v, want only the support subtree", got.Strings())
	}

	// The blanket set — what root and admin resolve to — reads as unrestricted.
	got = visibleAgents(ctxWithGrant(t, []authz.Permission{authz.AgentAgentsRead}, string(authz.BlanketSelector)))
	if !got.IsBlanket() {
		t.Errorf("reach for a blanket holder = %v, want blanket", got.Strings())
	}

	// agent.access:manage does NOT widen the listing: a delegate scoped to one subtree
	// sees only that subtree, even though they administer access.
	got = visibleAgents(ctxWithGrant(t, []authz.Permission{authz.AgentAccessManage}, "support.*"))
	if got.IsBlanket() || got.Match("finance.ledger") {
		t.Errorf("reach for a scoped access:manage holder = %v, want only the support subtree", got.Strings())
	}

	// Default-deny: a member with no selectors reaches nothing.
	got = visibleAgents(ctxWithGrant(t, []authz.Permission{authz.AgentAgentsRead, authz.AgentMemoryRead}))
	if !got.IsEmpty() || got.Match("any.agent") {
		t.Errorf("reach for a selector-less member = %v, want empty", got.Strings())
	}

	// Nothing attached at all (the interceptor never ran) must read as EMPTY, so a
	// listing returns nothing rather than every agent in the enterprise.
	if got = visibleAgents(context.Background()); !got.IsEmpty() {
		t.Errorf("reach with no attached grant = %v, want empty (fail-closed)", got.Strings())
	}
}

// canReachAgent backs CreateAgent's coverage check. It must agree with the
// interceptor's rule exactly, including the segment anchoring — a spawn path that
// accepted "supportive-bot" for a "support.*" holder would let a caller create an
// agent outside their subtree and then reach it.
func TestCanReachAgentMatchesTheInterceptorRule(t *testing.T) {
	ctx := ctxWithGrant(t, []authz.Permission{authz.AgentAgentsCreate}, "support.*")
	for id, want := range map[string]bool{
		"support":              true,
		"support.tier1.bot-09": true,
		"supportive-bot":       false,
		"supportive.bot":       false,
		"acme.support.bot":     false,
		"finance.ledger":       false,
	} {
		if got := canReachAgent(ctx, id); got != want {
			t.Errorf("canReachAgent(%q) = %v, want %v", id, got, want)
		}
	}

	// A plain built-in member holds agent.agents:create yet no selectors, so it can
	// create nothing — the spawn path grants nothing, by design.
	member := ctxWithGrant(t, []authz.Permission{authz.AgentAgentsCreate})
	if canReachAgent(member, "anything.at.all") {
		t.Error("a member with no selectors must not be able to create an agent")
	}

	// A blanket holder (root/admin) may create anywhere.
	admin := ctxWithGrant(t, []authz.Permission{authz.AgentAgentsCreate}, string(authz.BlanketSelector))
	if !canReachAgent(admin, "finance.ledger") {
		t.Error("a blanket holder should be able to create any id")
	}
	// A scoped access:manage holder may not create outside their subtree.
	scoped := ctxWithGrant(t, []authz.Permission{authz.AgentAgentsCreate, authz.AgentAccessManage}, "support.*")
	if canReachAgent(scoped, "finance.ledger") {
		t.Error("a scoped access:manage holder must not create outside their subtree")
	}
}

// TestCheckGrantableSelectors covers the selector half of anti-escalation, which is
// checked INDEPENDENTLY of the permission half.
func TestCheckGrantableSelectors(t *testing.T) {
	lead := func() context.Context {
		return ctxWithGrant(t, []authz.Permission{authz.IAMRolesManage}, "support.*")
	}

	// Within the caller's subtree → allowed, and normalized on the way out.
	got, err := checkGrantableSelectors(lead(), authz.NamespaceAgent, []string{"support.tier1.*", "support.tier1.*"})
	if err != nil {
		t.Fatalf("granting a narrower subtree: %v", err)
	}
	if len(got) != 1 || got[0] != "support.tier1.*" {
		t.Fatalf("normalized set = %v, want [support.tier1.*]", got)
	}

	// Outside it → PermissionDenied.
	if _, err := checkGrantableSelectors(lead(), authz.NamespaceAgent, []string{"finance.*"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("escaping the subtree: got %v, want PermissionDenied", err)
	}
	// The raw-prefix trap must not pass containment either.
	if _, err := checkGrantableSelectors(lead(), authz.NamespaceAgent, []string{"supportive.*"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("supportive.*: got %v, want PermissionDenied", err)
	}
	// Malformed → InvalidArgument, not a denial: the caller's grammar is wrong, not
	// their authority.
	for _, bad := range []string{"sup*.bot", "support/tier1/*", "support..*", "support."} {
		if _, err := checkGrantableSelectors(lead(), authz.NamespaceAgent, []string{bad}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("selector %q: got %v, want InvalidArgument", bad, err)
		}
	}
	// The blanket selector needs agent.access:manage, even from a caller whose own
	// reach is blanket by delegation.
	if _, err := checkGrantableSelectors(ctxWithGrant(t, []authz.Permission{authz.IAMRolesManage}, "*"),
		authz.NamespaceAgent, []string{"*"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("blanket grant without access:manage: got %v, want PermissionDenied", err)
	}
	// With access:manage AND blanket reach of their own (root/admin), blanket is
	// grantable.
	if _, err := checkGrantableSelectors(
		ctxWithGrant(t, []authz.Permission{authz.IAMRolesManage, authz.AgentAccessManage}, string(authz.BlanketSelector)),
		authz.NamespaceAgent, []string{"*"}); err != nil {
		t.Fatalf("blanket grant with access:manage and blanket reach: %v", err)
	}

	// access:manage does NOT exempt its holder from containment. A delegate scoped to
	// one subtree cannot grant another, which is the escalation that made the earlier
	// exemption unsafe: their permission lets them SET selectors, never widen them.
	scopedGranter := ctxWithGrant(t,
		[]authz.Permission{authz.IAMRolesManage, authz.AgentAccessManage}, "support.*")
	if _, err := checkGrantableSelectors(scopedGranter, authz.NamespaceAgent, []string{"support.tier2.*"}); err != nil {
		t.Fatalf("scoped granter carving inside their subtree: %v", err)
	}
	for _, escape := range []string{"finance.*", "supportive.*", "*"} {
		if _, err := checkGrantableSelectors(scopedGranter, authz.NamespaceAgent, []string{escape}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("scoped granter requesting %q: got %v, want PermissionDenied", escape, err)
		}
	}
	// An empty request is always fine — a role with permissions and no agent reach is
	// legitimate (and is what the built-in member effectively is).
	if got, err := checkGrantableSelectors(lead(), authz.NamespaceAgent, nil); err != nil || got != nil {
		t.Fatalf("empty selector grant: got %v err=%v", got, err)
	}
	// Over the per-grant cap → InvalidArgument.
	many := make([]string, authz.MaxSelectorsPerGrant+1)
	for i := range many {
		many[i] = "support.a" + string(rune('a'+i%26)) + ".*"
	}
	if _, err := checkGrantableSelectors(lead(), authz.NamespaceAgent, many); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("over-cap set: got %v, want InvalidArgument", err)
	}
}

// Changing a role's selectors requires agent.access:manage on top of
// iam.roles:manage, so delegating role administration does not implicitly delegate
// widening agent access.
func TestRequireSelectorManage(t *testing.T) {
	if err := requireSelectorManage(ctxWithPerms(authz.IAMRolesManage), authz.NamespaceAgent); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("roles:manage alone: got %v, want PermissionDenied", err)
	}
	if err := requireSelectorManage(ctxWithPerms(authz.IAMRolesManage, authz.AgentAccessManage), authz.NamespaceAgent); err != nil {
		t.Fatalf("with access:manage: %v", err)
	}
}
