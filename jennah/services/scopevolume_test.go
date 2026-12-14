package services

import (
	"context"
	"testing"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/google/uuid"
)

// add-scope-volume-bounds task 3.3: GetScope, ListScopes, GetAgent and ListAgents
// report a scope's counted volume, and report an uncounted scope as uncounted
// rather than as zero. Emulator-backed, on the kind fixture.
func TestScopeReadSurfacesReportVolume(t *testing.T) {
	ctx := context.Background()
	scopes, agents, db := newScopeServiceForKind(t, ctx)
	entID := uuid.NewString()
	caller := callerCtx(t, entID)
	st := agents.appdata.AgentStore

	for _, id := range []string{"vol-full", "vol-empty", "vol-legacy"} {
		if _, err := agents.CreateAgent(caller, &agentpb.CreateAgentRequest{AgentInstanceId: id}); err != nil {
			t.Fatalf("CreateAgent(%s): %v", id, err)
		}
	}
	vec := func(seed float32) []float32 {
		v := make([]float32, 8)
		for i := range v {
			v[i] = seed + float32(i)*0.01
		}
		return v
	}
	if _, err := st.CommitMemory(ctx, db, entID, agentstore.TrustedScope("vol-full"), &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{
			{ChunkID: "c1", RawContent: "one", Embedding: vec(0.1), ModelVersion: agentstore.EmbeddingModelName},
			{ChunkID: "c2", RawContent: "two", Embedding: vec(0.2), ModelVersion: agentstore.EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	// A scope as it looked before the counter existed: its zero row removed.
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)
	if _, err := sc.Apply(ctx, []*spanner.Mutation{spanner.Delete("AgentVectorVolume", spanner.Key{entID, "vol-legacy"})}); err != nil {
		t.Fatalf("strip volume row: %v", err)
	}

	want := map[string]*agentpb.ScopeVolume{
		"vol-full":   {Counted: true, ChunkCount: 2},
		"vol-empty":  {Counted: true, ChunkCount: 0},
		"vol-legacy": {Counted: false},
	}
	check := func(surface, id string, got *agentpb.ScopeVolume) {
		t.Helper()
		w := want[id]
		if got == nil {
			t.Errorf("%s(%s): no volume reported", surface, id)
			return
		}
		if got.GetCounted() != w.GetCounted() || got.GetChunkCount() != w.GetChunkCount() {
			t.Errorf("%s(%s): volume = {counted:%v count:%d}, want {counted:%v count:%d}",
				surface, id, got.GetCounted(), got.GetChunkCount(), w.GetCounted(), w.GetChunkCount())
		}
	}

	for id := range want {
		gs, err := scopes.GetScope(caller, &agentpb.GetScopeRequest{ScopeId: id})
		if err != nil {
			t.Fatalf("GetScope(%s): %v", id, err)
		}
		check("GetScope", id, gs.GetScope().GetVolume())
		ga, err := agents.GetAgent(caller, &agentpb.GetAgentRequest{AgentInstanceId: id})
		if err != nil {
			t.Fatalf("GetAgent(%s): %v", id, err)
		}
		check("GetAgent", id, ga.GetAgent().GetVolume())
	}
	ls, err := scopes.ListScopes(caller, &agentpb.ListScopesRequest{})
	if err != nil {
		t.Fatalf("ListScopes: %v", err)
	}
	if len(ls.GetScopes()) != len(want) {
		t.Fatalf("ListScopes returned %d scopes, want %d", len(ls.GetScopes()), len(want))
	}
	for _, s := range ls.GetScopes() {
		check("ListScopes", s.GetScopeId(), s.GetVolume())
	}
	la, err := agents.ListAgents(caller, &agentpb.ListAgentsRequest{})
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	for _, a := range la.GetAgents() {
		check("ListAgents", a.GetAgentInstanceId(), a.GetVolume())
	}
}
