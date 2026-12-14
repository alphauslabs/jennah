package services

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fix-formation-duplicate-supersession: a direct commit whose supersession section
// names one prior twice is refused as an invalid argument, writes nothing, and the
// refusal names the duplicate rather than the write-and-supersede conflict (whose
// "send them as separate commits" advice does not apply here).
func TestDirectCommitSupersedingOneEdgeTwiceIsRefused(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	fx.withEnterprisesTable(t)
	edge := func(id, target string) *agentpb.GraphEdge {
		return &agentpb.GraphEdge{EdgeId: id, SourceNodeId: "a", TargetNodeId: target, RelationshipType: "R"}
	}
	if _, err := fx.memory.CommitMemory(fx.caller, &agentpb.CommitMemoryRequest{
		ScopeId: fx.scopeID,
		Graph:   &agentpb.GraphWrite{Edges: []*agentpb.GraphEdge{edge("e-prior", "b")}},
	}); err != nil {
		t.Fatalf("seed edge: %v", err)
	}

	at := timestamppb.Now()
	replacement := func(id, target string) *agentpb.GraphEdge {
		e := edge(id, target)
		e.ValidAt = at
		return e
	}
	_, err := fx.memory.CommitMemory(fx.caller, &agentpb.CommitMemoryRequest{
		ScopeId: fx.scopeID,
		Supersessions: &agentpb.SupersessionWrite{Edges: []*agentpb.EdgeSupersession{
			{PriorEdgeId: "e-prior", NewEdge: replacement("e-new1", "c")},
			{PriorEdgeId: "e-prior", NewEdge: replacement("e-new2", "d")},
		}},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("superseding one edge twice = %v, want InvalidArgument", err)
	}
	msg := status.Convert(err).Message()
	if !strings.Contains(msg, "superseded twice") {
		t.Errorf("message %q does not say the edge was superseded twice", msg)
	}
	if strings.Contains(msg, "both a write section") || strings.Contains(msg, "separate commits") {
		t.Errorf("message %q gives the write-and-supersede explanation for a duplicate", msg)
	}

	// Nothing written: neither replacement exists, and the prior is still current.
	for _, id := range []string{"e-new1", "e-new2"} {
		if _, err := fx.sc.Single().ReadRow(context.Background(), "GraphEdges",
			spanner.Key{fx.entID, fx.scopeID, id}, []string{"EdgeId"}); spanner.ErrCode(err) != codes.NotFound {
			t.Errorf("refused commit wrote replacement %s: %v", id, err)
		}
	}
	row, err := fx.sc.Single().ReadRow(context.Background(), "GraphEdges",
		spanner.Key{fx.entID, fx.scopeID, "e-prior"}, []string{"InvalidAt"})
	if err != nil {
		t.Fatalf("read prior edge: %v", err)
	}
	var invalidAt spanner.NullTime
	if err := row.Columns(&invalidAt); err != nil {
		t.Fatal(err)
	}
	if invalidAt.Valid {
		t.Errorf("refused commit closed the prior edge's window at %v", invalidAt.Time)
	}
}
