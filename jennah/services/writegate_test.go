package services

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/querygate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// add-free-cost-bounds: the memory write gate and the per-item size cap on the
// public write RPCs (design D3, D4).

// A commit weighs one item per chunk, node, edge, log step and supersession.
func TestCommitWeight(t *testing.T) {
	for _, c := range []struct {
		name string
		in   *agentpb.CommitMemoryRequest
		want int64
	}{
		{"empty", &agentpb.CommitMemoryRequest{}, 0},
		{"log only", &agentpb.CommitMemoryRequest{Log: &agentpb.ExecutionLogStep{StepId: "s"}}, 1},
		{"chunks", &agentpb.CommitMemoryRequest{Vectors: make([]*agentpb.VectorChunk, 3)}, 3},
		{"graph", &agentpb.CommitMemoryRequest{Graph: &agentpb.GraphWrite{
			Nodes: make([]*agentpb.GraphNode, 8), Edges: make([]*agentpb.GraphEdge, 2)}}, 10},
		{"supersessions", &agentpb.CommitMemoryRequest{Supersessions: &agentpb.SupersessionWrite{
			Edges: make([]*agentpb.EdgeSupersession, 1), Chunks: make([]*agentpb.ChunkSupersession, 2)}}, 3},
		{"everything", &agentpb.CommitMemoryRequest{
			Log:           &agentpb.ExecutionLogStep{StepId: "s"},
			Vectors:       make([]*agentpb.VectorChunk, 40),
			Graph:         &agentpb.GraphWrite{Nodes: make([]*agentpb.GraphNode, 8), Edges: make([]*agentpb.GraphEdge, 2)},
			Supersessions: &agentpb.SupersessionWrite{Chunks: make([]*agentpb.ChunkSupersession, 1)},
		}, 52},
	} {
		if got := commitWeight(c.in); got != c.want {
			t.Errorf("%s: weight = %d, want %d", c.name, got, c.want)
		}
	}
}

func tierCtx(tier entitlements.Tier) context.Context {
	return withTier(context.Background(), tier, time.Time{})
}

// Every item kind is measured and refused whole over Free's 8,192 bytes, naming the
// item, its size, the cap and the tier; a precomputed embedding does not count; a
// Pro caller is not capped.
func TestItemSizeCap(t *testing.T) {
	big := strings.Repeat("x", 12000)
	props, err := structpb.NewStruct(map[string]any{"notes": strings.Repeat("y", 9000)})
	if err != nil {
		t.Fatal(err)
	}
	refused := []struct {
		name, id string
		in       *agentpb.CommitMemoryRequest
	}{
		{"chunk", "c1", &agentpb.CommitMemoryRequest{Vectors: []*agentpb.VectorChunk{{ChunkId: "c1", RawContent: big}}}},
		{"node", "n1", &agentpb.CommitMemoryRequest{Graph: &agentpb.GraphWrite{Nodes: []*agentpb.GraphNode{{NodeId: "n1", Label: "x", Properties: props}}}}},
		{"edge", "e1", &agentpb.CommitMemoryRequest{Graph: &agentpb.GraphWrite{Edges: []*agentpb.GraphEdge{{EdgeId: "e1", RelationshipType: "R", Properties: props}}}}},
		{"metadata", "c2", &agentpb.CommitMemoryRequest{Vectors: []*agentpb.VectorChunk{{ChunkId: "c2", RawContent: "ok", Metadata: map[string]string{"k": big}}}}},
		{"superseding chunk", "c3", &agentpb.CommitMemoryRequest{Supersessions: &agentpb.SupersessionWrite{Chunks: []*agentpb.ChunkSupersession{{PriorChunkId: "c0", NewChunk: &agentpb.VectorChunk{ChunkId: "c3", RawContent: big}}}}}},
		{"superseding edge", "e3", &agentpb.CommitMemoryRequest{Supersessions: &agentpb.SupersessionWrite{Edges: []*agentpb.EdgeSupersession{{PriorEdgeId: "e0", NewEdge: &agentpb.GraphEdge{EdgeId: "e3", Properties: props}}}}}},
	}
	free := tierCtx(entitlements.TierFree)
	for _, c := range refused {
		err := checkItemSizes(free, c.in)
		st := status.Convert(err)
		if st.Code() != codes.InvalidArgument {
			t.Fatalf("%s: = %v, want InvalidArgument", c.name, err)
		}
		for _, want := range []string{fmt.Sprintf("%q", c.id), "8192", "free"} {
			if !strings.Contains(st.Message(), want) {
				t.Errorf("%s: refusal %q does not name %s", c.name, st.Message(), want)
			}
		}
		if err := checkItemSizes(tierCtx(entitlements.TierPro), c.in); err != nil {
			t.Errorf("%s: Pro was capped: %v", c.name, err)
		}
	}
	embedded := &agentpb.CommitMemoryRequest{Vectors: []*agentpb.VectorChunk{{
		ChunkId: "c4", RawContent: strings.Repeat("z", 2000), Embedding: make([]float32, 3072)}}}
	if err := checkItemSizes(free, embedded); err != nil {
		t.Fatalf("a precomputed embedding was counted: %v", err)
	}
	if err := checkItemSizes(free, &agentpb.CommitMemoryRequest{Vectors: []*agentpb.VectorChunk{{ChunkId: "c5", RawContent: strings.Repeat("z", 8192)}}}); err != nil {
		t.Fatalf("an item at exactly the cap was refused: %v", err)
	}
}

// A log step has its own, larger cap on Free (32,768 bytes over its thought
// process, tool fields and metadata): 30 KB of tool output passes, 40 KB is refused
// naming the step and the log-step cap, and Pro is not capped.
func TestLogStepSizeCap(t *testing.T) {
	step := func(id string, out int) *agentpb.CommitMemoryRequest {
		return &agentpb.CommitMemoryRequest{Log: &agentpb.ExecutionLogStep{
			StepId: id, ThoughtProcess: "look it up", ToolUsed: "search", ToolInput: "q", ToolOutput: strings.Repeat("o", out)}}
	}
	free := tierCtx(entitlements.TierFree)
	if err := checkItemSizes(free, step("s1", 30000)); err != nil {
		t.Fatalf("a 30 KB log step on Free was refused: %v", err)
	}
	err := checkItemSizes(free, step("s2", 40000))
	st := status.Convert(err)
	if st.Code() != codes.InvalidArgument {
		t.Fatalf("a 40 KB log step on Free = %v, want InvalidArgument", err)
	}
	for _, want := range []string{`log step "s2"`, "32768", "free", "tool input and output"} {
		if !strings.Contains(st.Message(), want) {
			t.Errorf("refusal %q does not name %s", st.Message(), want)
		}
	}
	if err := checkItemSizes(tierCtx(entitlements.TierPro), step("s3", 200000)); err != nil {
		t.Fatalf("Pro log step was capped: %v", err)
	}
}

// withEnterprisesTable applies the auth store's control-plane DDL to the fixture's
// database: a graph or vector commit reads lexical adoption from Enterprises, which
// the agent fixture does not create.
func (fx *tokenFixture) withEnterprisesTable(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if err := spannertest.ApplyDDL(ctx, admin, fx.sc.DatabaseName(), authstore.DDL); err != nil {
		t.Fatalf("apply auth store DDL: %v", err)
	}
}

// warmGate loads the fleet total into a cold gate node: one admitted unit, then a
// flush, with the store set so the total afterwards is want.
func warmGate(t *testing.T, ctx context.Context, gate *querygate.Gate, store *fakeCounts, ent string, want int64) {
	t.Helper()
	store.totals[ent] = want - 1
	if err := gate.Admit(ctx, 1); err != nil {
		t.Fatalf("warm the gate: %v", err)
	}
	gate.Flush(context.Background())
}

// graphNodes counts the enterprise's stored graph nodes.
func (fx *tokenFixture) graphNodes(t *testing.T) int64 {
	t.Helper()
	row, err := fx.sc.Single().Query(context.Background(), spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM GraphNodes WHERE EnterpriseId = @ent`,
		Params: map[string]any{"ent": fx.entID},
	}).Next()
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func nodesCommit(scope, prefix string, n int) *agentpb.CommitMemoryRequest {
	nodes := make([]*agentpb.GraphNode, n)
	for i := range nodes {
		nodes[i] = &agentpb.GraphNode{NodeId: fmt.Sprintf("%s-%d", prefix, i), Label: "x"}
	}
	return &agentpb.CommitMemoryRequest{ScopeId: scope, Graph: &agentpb.GraphWrite{Nodes: nodes}}
}

// A Free commit whose items would pass 1,000 for the day is refused whole before
// anything is written; one that fits is admitted and counted by item; an item over
// the cap is refused before the gate and spends nothing.
func TestWriteGateOnCommit(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	fx.withEnterprisesTable(t)
	store := &fakeCounts{totals: map[string]int64{}}
	gate := querygate.NewGate(querygate.WriteSpec, store, nil)
	fx.memory.appdata.WriteGate = gate
	free := withTier(fx.caller, entitlements.TierFree, time.Time{})
	warmGate(t, free, gate, store, fx.entID, 950)

	_, err := fx.memory.CommitMemory(free, nodesCommit(fx.scopeID, "a", 60))
	st := status.Convert(err)
	if st.Code() != codes.ResourceExhausted || !strings.Contains(st.Message(), "1010") {
		t.Fatalf("950 + 60 = %s %q, want ResourceExhausted reaching 1010", st.Code(), st.Message())
	}
	if n := fx.graphNodes(t); n != 0 {
		t.Fatalf("a refused commit wrote %d nodes", n)
	}

	big := nodesCommit(fx.scopeID, "big", 1)
	big.Graph.Nodes[0].Label = strings.Repeat("x", 9000)
	if _, err := fx.memory.CommitMemory(free, big); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("an oversized node = %v, want InvalidArgument", err)
	}

	if _, err := fx.memory.CommitMemory(free, nodesCommit(fx.scopeID, "b", 50)); err != nil {
		t.Fatalf("950 + 50: %v", err)
	}
	if n := fx.graphNodes(t); n != 50 {
		t.Fatalf("stored nodes = %d, want 50", n)
	}
	gate.Flush(context.Background())
	if got := store.totals[fx.entID]; got != 1000 {
		t.Fatalf("fleet count = %d, want 1000 (refused and oversized requests spend nothing)", got)
	}

	// SupersedeEdge goes through the same wrapper and is refused at the ceiling.
	_, err = fx.memory.SupersedeEdge(free, &agentpb.SupersedeEdgeRequest{
		ScopeId: fx.scopeID, PriorEdgeId: "e0", NewEdge: &agentpb.GraphEdge{EdgeId: "e1"}})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("SupersedeEdge at the ceiling = %v, want ResourceExhausted", err)
	}

	// A Pro caller is not limited by either.
	pro := withTier(fx.caller, entitlements.TierPro, time.Time{})
	if _, err := fx.memory.CommitMemory(pro, nodesCommit(fx.scopeID, "p", 60)); err != nil {
		t.Fatalf("Pro commit: %v", err)
	}
}

// Formation commits through commitMemory, never the public wrapper, so a Free
// enterprise at its write allowance can still have formation write, and the write
// count does not move (add-free-cost-bounds task 3.4). The emulator cannot carry a
// formation through recall to a commit, so this drives the commit function the
// formation is handed.
func TestFormationCommitIsNotGated(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	fx.withEnterprisesTable(t)
	store := &fakeCounts{totals: map[string]int64{}}
	gate := querygate.NewGate(querygate.WriteSpec, store, nil)
	fx.memory.appdata.WriteGate = gate
	free := withTier(fx.caller, entitlements.TierFree, time.Time{})
	warmGate(t, free, gate, store, fx.entID, 1000)
	if _, err := fx.memory.CommitMemory(free, nodesCommit(fx.scopeID, "pub", 1)); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("precondition: a public commit at the allowance = %v, want ResourceExhausted", err)
	}

	rs, err := fx.memory.resolveTarget(free, fx.scopeID)
	if err != nil {
		t.Fatal(err)
	}
	scopes, err := fx.memory.admitScopes(free, rs.ns, fx.scopeID)
	if err != nil {
		t.Fatal(err)
	}
	req := nodesCommit(fx.scopeID, "formed", 20)
	props, err := structpb.NewStruct(map[string]any{"notes": strings.Repeat("y", 9000)})
	if err != nil {
		t.Fatal(err)
	}
	req.Graph.Nodes[0].Properties = props // over the public item cap
	if _, err := fx.memory.formationCommit(rs, scopes, nil)(free, req, nil); err != nil {
		t.Fatalf("formation's commit at the write allowance: %v", err)
	}
	gate.Flush(context.Background())
	if got := store.totals[fx.entID]; got != 1000 {
		t.Fatalf("formation's commit moved the write count to %d, want 1000", got)
	}
}
