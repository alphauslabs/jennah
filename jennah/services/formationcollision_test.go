package services

import (
	"context"
	"testing"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/redact"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/structpb"
)

// fix-formation-duplicate-supersession: the observed failure, reconciliation
// revising one existing edge twice, formed through the REAL commit seam, so the
// substrate itself confirms the built commit is accepted.
//
// Recall is stubbed because the emulator cannot run it (formationtokens_test.go);
// everything from the model's decisions to the stored rows is the production path.
// Metering is the handler's own recordFormationUsage over the formation's usage.
func TestFormationRevisingOneEdgeTwiceCommits(t *testing.T) {
	model := &scriptedModel{
		answers: []string{
			`{"facts":[],"relationships":[
				{"source":"A","type":"OWNS","target":"T","text":"A owns T"},
				{"source":"B","type":"REPORTS_TO","target":"A","text":"B reports to A"}]}`,
			`{"decisions":[
				{"candidate":"c0","decision":"revised","matches":"m0"},
				{"candidate":"c1","decision":"revised","matches":"m1"}]}`,
		},
		tokens: [][2]int{{1200, 300}, {900, 200}},
	}
	fx := newTokenFixture(t, model)
	fx.withEnterprisesTable(t)
	ctx := fx.caller

	// The existing assertion both candidates revise.
	if _, err := fx.memory.CommitMemory(ctx, &agentpb.CommitMemoryRequest{
		ScopeId: fx.scopeID,
		Graph: &agentpb.GraphWrite{
			Nodes: []*agentpb.GraphNode{{NodeId: "ent-b", Label: "B"}, {NodeId: "ent-t", Label: "T"}},
			Edges: []*agentpb.GraphEdge{{EdgeId: "edge-b-owns-t", SourceNodeId: "ent-b", TargetNodeId: "ent-t", RelationshipType: "OWNS"}},
		},
	}); err != nil {
		t.Fatalf("seed edge: %v", err)
	}
	row, _ := structpb.NewStruct(map[string]any{
		"n0_id": "ent-b", "n0_label": "B",
		"e0_id": "edge-b-owns-t", "e0_type": "OWNS",
		"n1_id": "ent-t", "n1_label": "T",
	})

	f, err := cognition.New(cognition.Params{
		Model:    model,
		Endpoint: cognition.Endpoint{Project: "p", Location: "global", Model: "gemini-3.8-flash"},
		Scrubber: redact.None{},
		Commit:   fx.memory.formationCommit(nil, agentstore.ScopeSet{}, nil),
		Query: func(context.Context, *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
			return &agentpb.QueryMemoryResponse{Graph: &agentpb.GraphResult{Rows: []*structpb.Struct{row}}}, nil
		},
	})
	if err != nil {
		t.Fatalf("cognition.New: %v", err)
	}
	receipt, err := f.Form(ctx, fx.scopeID, fx.request())
	if err != nil {
		t.Fatalf("Form = %v, want a receipt (this shape failed Internal before the fix)", err)
	}
	if receipt.GetCommitTimestamp() == nil {
		t.Fatal("the receipt carries no commit timestamp")
	}
	if got := receipt.GetEdgeSupersessions(); got != 1 {
		t.Errorf("receipt edge supersessions = %d, want 1", got)
	}
	var repls []string
	for _, c := range receipt.GetCandidates() {
		if c.GetDecision() != agentpb.MemoryDecision_MEMORY_DECISION_REVISED || c.GetMatchedId() != "edge-b-owns-t" {
			t.Errorf("candidate %q = %v against %q (%q), want REVISED against edge-b-owns-t",
				c.GetText(), c.GetDecision(), c.GetMatchedId(), c.GetRejectionReason())
		}
		repls = append(repls, c.GetCandidateId())
	}

	readEdge := func(id string) (validAt, invalidAt spanner.NullTime) {
		t.Helper()
		r, err := fx.sc.Single().ReadRow(context.Background(), "GraphEdges",
			spanner.Key{fx.entID, fx.scopeID, id}, []string{"ValidAt", "InvalidAt"})
		if err != nil {
			t.Fatalf("read edge %s: %v", id, err)
		}
		if err := r.Columns(&validAt, &invalidAt); err != nil {
			t.Fatal(err)
		}
		return validAt, invalidAt
	}
	// The prior's window is closed, once, at the boundary.
	_, closed := readEdge("edge-b-owns-t")
	if !closed.Valid {
		t.Fatal("the prior edge's window was not closed")
	}
	// Both replacements are current, valid from that same boundary.
	for _, id := range repls {
		from, until := readEdge(id)
		if until.Valid {
			t.Errorf("replacement %s is not current (invalid at %v)", id, until.Time)
		}
		if !from.Valid || !from.Time.Equal(closed.Time) {
			t.Errorf("replacement %s valid from %v, want the boundary %v", id, from, closed.Time)
		}
	}

	// Metered as usual: one usage row carrying the formation's units.
	rs := &scopeTarget{entID: fx.entID, region: "us-east-1"}
	fx.memory.recordFormationUsage(ctx, rs, fx.scopeID, uuid.NewString(), f.Usage(), receipt, false)
	var units int64
	err = fx.sc.Single().Query(context.Background(), spanner.Statement{
		SQL:    `SELECT Units FROM AgentFormationUsage WHERE EnterpriseId = @e AND ScopeId = @s`,
		Params: map[string]any{"e": fx.entID, "s": fx.scopeID},
	}).Do(func(r *spanner.Row) error { return r.Columns(&units) })
	if err != nil {
		t.Fatalf("read usage: %v", err)
	}
	if want := cognition.Units(f.Usage()); units != want || units < 1 {
		t.Errorf("metered %d units, want %d", units, want)
	}
	if receipt.GetFormationUnits() != units {
		t.Errorf("receipt formation_units = %d, metered %d", receipt.GetFormationUnits(), units)
	}
}
