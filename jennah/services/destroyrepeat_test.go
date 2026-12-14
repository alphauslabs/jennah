package services

import (
	"context"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-repeat-destroy-receipt: a receipt attests one erasure, so destroying a scope
// that is already gone is NOT_FOUND on either surface, worded exactly as a scope
// that never existed.
//
// The store runs with a cache, because that is what let a repeat through on prod:
// the first delete's lookup populates the entry, the destroy does not evict it (the
// poller does, later), and the repeat's lookup is answered from it. Without a cache
// the lookup reads the tombstone and the repeat is refused before it reaches the
// destroy, which is not the path under test.

func TestDeleteAgentRepeatedIsNotFound(t *testing.T) {
	ctx := context.Background()
	svc, _ := newAgentServiceForKind(t, ctx)
	svc.appdata.AgentStore.(*agentstore.Store).UseCache(cpcache.New())
	caller := callerCtx(t, uuid.NewString())

	if _, err := svc.CreateAgent(caller, &agentpb.CreateAgentRequest{AgentInstanceId: "bot-twice"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	first, err := svc.DeleteAgent(caller, &agentpb.DeleteAgentRequest{AgentInstanceId: "bot-twice"})
	if err != nil {
		t.Fatalf("first DeleteAgent: %v", err)
	}
	if first.GetDeletedAt() == nil {
		t.Fatal("the first delete returned no receipt")
	}

	for i := range 2 {
		resp, err := svc.DeleteAgent(caller, &agentpb.DeleteAgentRequest{AgentInstanceId: "bot-twice"})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("repeat %d: DeleteAgent = (%v, %v), want NotFound", i+1, resp, err)
		}
		if got, want := status.Convert(err).Message(), authz.NotFoundMessage(authz.FamilyAgent); got != want {
			t.Errorf("repeat %d: message %q, want the agent family's not-found message %q", i+1, got, want)
		}
	}
}

func TestDeleteScopeRepeatedIsNotFound(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newScopeServiceForKind(t, ctx)
	svc.appdata.AgentStore.(*agentstore.Store).UseCache(cpcache.New())
	caller := callerCtx(t, uuid.NewString())

	for _, kind := range []agentpb.ScopeKind{agentpb.ScopeKind_SCOPE_KIND_SUBJECT, agentpb.ScopeKind_SCOPE_KIND_AGENT} {
		id := "twice-" + uuid.NewString()[:8]
		if _, err := svc.CreateScope(caller, &agentpb.CreateScopeRequest{ScopeId: id, Kind: kind}); err != nil {
			t.Fatalf("CreateScope(%v): %v", kind, err)
		}
		first, err := svc.DeleteScope(caller, &agentpb.DeleteScopeRequest{ScopeId: id})
		if err != nil {
			t.Fatalf("first DeleteScope(%v): %v", kind, err)
		}
		if first.GetDeletedAt() == nil {
			t.Fatalf("the first delete of a %v scope returned no receipt", kind)
		}

		resp, err := svc.DeleteScope(caller, &agentpb.DeleteScopeRequest{ScopeId: id})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("repeat DeleteScope(%v) = (%v, %v), want NotFound and no second receipt", kind, resp, err)
		}
		if got, want := status.Convert(err).Message(), authz.NotFoundMessage(authz.FamilyScope); got != want {
			t.Errorf("repeat DeleteScope(%v): message %q, want the scope family's not-found message %q", kind, got, want)
		}
	}
}
