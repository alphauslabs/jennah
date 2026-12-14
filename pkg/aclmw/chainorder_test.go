package aclmw_test

import (
	"context"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/aclmw"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// stubResolver stands in for *authstore.Store, returning a fixed grant.
type stubResolver struct{ grant authz.Grant }

func (s stubResolver) ResolveForUser(context.Context, string, string) (authz.Grant, error) {
	return s.grant, nil
}

// runChain runs authorizemw followed by aclmw, in the order run.go wires them,
// and reports which stage answered.
func runChain(t *testing.T, grant authz.Grant, method string, req any) (ran bool, err error) {
	t.Helper()
	ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u", EnterpriseID: "e"})
	info := &grpc.UnaryServerInfo{FullMethod: method}
	final := func(context.Context, any) (any, error) {
		ran = true
		return nil, nil
	}
	inner := aclmw.UnaryInterceptor(nil)
	outer := authorizemw.UnaryInterceptor(stubResolver{grant: grant})
	_, err = outer(ctx, req, info, func(ctx context.Context, req any) (any, error) {
		return inner(ctx, req, info, final)
	})
	return ran, err
}

func selectors(t *testing.T, ss ...string) authz.SelectorSet {
	t.Helper()
	set, err := authz.ParseSelectorSet(authz.NamespaceAgent, ss)
	if err != nil {
		t.Fatalf("test setup: %v", err)
	}
	return set
}

// The two layers compose: permission AND selector must both pass.
func TestChainRequiresBothLayers(t *testing.T) {
	req := &agentpb.QueryMemoryRequest{AgentInstanceId: "support.tier1.bot-01"}
	method := agentpb.MemoryService_QueryMemory_FullMethodName

	// Both present → allowed.
	ran, err := runChain(t, authz.Grant{
		Permissions: authz.NewSet(authz.AgentMemoryRead),
		Selectors:   authz.AgentGrants(selectors(t, "support.*")),
	}, method, req)
	if err != nil || !ran {
		t.Fatalf("both layers satisfied: ran=%v err=%v", ran, err)
	}

	// Permission only → denied by the selector layer, which now answers as the
	// resource's own not-found so the refusal discloses no agent's existence.
	ran, err = runChain(t, authz.Grant{
		Permissions: authz.NewSet(authz.AgentMemoryRead),
	}, method, req)
	if ran || status.Code(err) != codes.NotFound {
		t.Fatalf("permission without a selector: ran=%v err=%v, want NotFound", ran, err)
	}

	// Selector only → denied by the permission layer.
	ran, err = runChain(t, authz.Grant{
		Selectors: authz.AgentGrants(selectors(t, "support.*")),
	}, method, req)
	if ran || status.Code(err) != codes.PermissionDenied {
		t.Fatalf("selector without a permission: ran=%v err=%v, want PermissionDenied", ran, err)
	}
}

// Ordering matters for what a denial reveals: a caller missing BOTH is stopped by
// authorizemw, so the message names the missing permission and never discloses
// whether a selector would have matched (i.e. whether that agent exists).
func TestPermissionDenialPrecedesSelectorDenial(t *testing.T) {
	ran, err := runChain(t, authz.Grant{}, // holds nothing at all
		agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "finance.ledger"})
	if ran {
		t.Fatal("the handler ran for a caller holding nothing")
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
	if msg := status.Convert(err).Message(); msg != `caller lacks the "agent.memory:read" permission` {
		t.Errorf("denial came from the selector layer (%q); the permission layer must answer first "+
			"so a denial never reveals whether the agent exists", msg)
	}
}

// The chain as wired attaches the grant before the selector layer runs, so the
// fail-closed branch in aclmw is unreachable in the real server. This pins
// that: an authorized caller with an empty selector set must get the selector
// layer's denial, not the "no resolved selectors" one.
func TestChainAlwaysAttachesResolvedSelectors(t *testing.T) {
	_, err := runChain(t, authz.Grant{Permissions: authz.NewSet(authz.AgentMemoryRead)},
		agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "support.bot"})
	// What this guards is that the grant was ATTACHED before the selector layer ran, and
	// the three outcomes are still distinguishable: the selector layer refusing gives the
	// resource's not-found, an unattached grant gives the fail-closed "not permitted",
	// and a pass would give no error at all. The refusal no longer names the namespace,
	// deliberately: on the wire that announced the agent exists.
	if got, want := status.Code(err), codes.NotFound; got != want {
		t.Errorf("code = %v, want %v: the grant was not attached before the selector layer", got, want)
	}
	if got, want := status.Convert(err).Message(), authz.NotFoundMessage(authz.FamilyAgent); got != want {
		t.Errorf("message = %q, want %q, which is what an unknown agent id receives", got, want)
	}
}
