package aclmw

import (
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-memory-scopes: one scope id, two field names.
//
// Every HTTP route now binds `scope_id`; `agent_instance_id` survives as a
// deprecated alias for gRPC and SDK callers written against the older name. The
// interceptor must read BOTH, and these tests exist because the failure mode of
// reading only one is silent and total: a request carrying the field this
// interceptor does not look at names no resource as far as the loop is concerned,
// and a request naming no resource falls through UNCHECKED. That is not a denial,
// it is the selector layer switching itself off for the whole memory data plane.

// The current field name is gated. This is the regression guard for the hole the
// proto's path rebinding would otherwise have opened.
func TestScopeIDFieldIsGated(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), "support.*")

	ran, err := invoke(t, member(), g, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{ScopeId: "finance.ledger"})
	if ran {
		t.Fatal("the handler ran for an out-of-reach scope named in scope_id; the selector check was SKIPPED")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}

	// And the matching case still passes, so the gate is a gate and not a wall.
	ran, err = invoke(t, member(), g, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{ScopeId: "support.tier1.bot-01"})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want the handler to run for an in-reach scope", ran, err)
	}
}

// The deprecated field is gated exactly as it was, so an SDK caller that has not
// moved to the new name is neither newly refused nor newly exempt.
func TestDeprecatedAgentInstanceIDFieldIsStillGated(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), "support.*")

	if ran, err := invoke(t, member(), g, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "finance.ledger"}); ran || status.Code(err) != codes.NotFound {
		t.Fatalf("ran=%v err=%v, want NotFound for an out-of-reach agent_instance_id", ran, err)
	}
	if ran, err := invoke(t, member(), g, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "support.tier1.bot-01"}); err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want the handler to run", ran, err)
	}
}

// A request naming TWO different scopes is refused rather than resolved by
// precedence. The interceptor is what decides which id the caller's selectors are
// matched against, so it cannot admit a request that names two and leave the
// handler to pick.
func TestTwoDifferentScopesAreRefused(t *testing.T) {
	// Both ids are within reach, so nothing here is a selector failure: the refusal
	// is about the request naming two scopes, not about permission.
	g := grantWith(authz.NewSet(authz.AgentMemoryWrite), "support.*")
	ran, err := invoke(t, member(), g, agentpb.MemoryService_CommitMemory_FullMethodName,
		&agentpb.CommitMemoryRequest{ScopeId: "support.a", AgentInstanceId: "support.b"})
	if ran {
		t.Fatal("the handler ran for a request naming two different scopes")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

// Setting both fields to the SAME id is redundant, not ambiguous, and is admitted
// on the strength of the one scope it names.
func TestBothFieldsWithOneValueIsAdmitted(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentMemoryWrite), "support.*")
	ran, err := invoke(t, member(), g, agentpb.MemoryService_CommitMemory_FullMethodName,
		&agentpb.CommitMemoryRequest{ScopeId: "support.a", AgentInstanceId: "support.a"})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want the handler to run", ran, err)
	}
}

// The ScopeService lifecycle RPCs carry scope_id and are gated by it, which is the
// same trigger the memory RPCs use. CreateScope is deliberately absent: it is
// handler-enforced, and TestCreateAgentIsHandlerEnforced's reasoning applies to it
// unchanged.
func TestScopeServiceRPCsAreGatedByScopeID(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentAgentsRead, authz.AgentAgentsDelete), "support.*")
	for _, tc := range []struct {
		method string
		req    any
	}{
		{agentpb.ScopeService_GetScope_FullMethodName, &agentpb.GetScopeRequest{ScopeId: "finance.ledger"}},
		{agentpb.ScopeService_DeleteScope_FullMethodName, &agentpb.DeleteScopeRequest{ScopeId: "finance.ledger"}},
	} {
		ran, err := invoke(t, member(), g, tc.method, tc.req)
		if ran || status.Code(err) != codes.NotFound {
			t.Errorf("%s: ran=%v err=%v, want NotFound", tc.method, ran, err)
		}
	}
}
