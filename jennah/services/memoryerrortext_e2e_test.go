package services

import (
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fix-agent-auth-error-text: A MEMORY REFUSAL NAMES NOTHING INTERNAL TO THE
// PLATFORM, as a caller receives it from CommitMemory.
//
// These refusals forward the store's error text, so a caller used to see
// `agentstore: invalid supersede request: PriorEdgeID is required`: a package name
// and the server's spelling of a field the caller wrote as prior_edge_id.

func TestMemoryErrorText_E2E_SupersessionRefusals(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	fx.withEnterprisesTable(t)
	edge := func(id, target string) *agentpb.GraphEdge {
		return &agentpb.GraphEdge{EdgeId: id, SourceNodeId: "a", TargetNodeId: target, RelationshipType: "R"}
	}
	if _, err := fx.memory.CommitMemory(fx.caller, &agentpb.CommitMemoryRequest{
		ScopeId: fx.scopeID,
		Graph:   &agentpb.GraphWrite{Edges: []*agentpb.GraphEdge{edge("e-prior", "b"), edge("e-taken", "c")}},
	}); err != nil {
		t.Fatalf("seed edges: %v", err)
	}
	at := timestamppb.Now()
	replacement := func(id, target string) *agentpb.GraphEdge {
		e := edge(id, target)
		e.ValidAt = at
		return e
	}
	supersede := func(sup ...*agentpb.EdgeSupersession) *agentpb.CommitMemoryRequest {
		return &agentpb.CommitMemoryRequest{ScopeId: fx.scopeID, Supersessions: &agentpb.SupersessionWrite{Edges: sup}}
	}
	conflict := supersede(&agentpb.EdgeSupersession{PriorEdgeId: "e-prior", NewEdge: replacement("e-new", "d")})
	conflict.Graph = &agentpb.GraphWrite{Edges: []*agentpb.GraphEdge{edge("e-prior", "z")}}

	cases := []struct {
		name string
		req  *agentpb.CommitMemoryRequest
		code codes.Code
		want string
	}{
		// The handler checks a missing prior_edge_id, edge_id or valid_at itself, in
		// API terms; a replacement reusing the prior's id is the store's check, and
		// the one whose detail reaches the caller.
		{"replacement reuses the prior id", supersede(&agentpb.EdgeSupersession{PriorEdgeId: "e-prior", NewEdge: replacement("e-prior", "d")}), codes.InvalidArgument, "new_edge.edge_id"},
		{"id in a write section and the supersession section", conflict, codes.InvalidArgument, ""},
		{"prior superseded twice", supersede(
			&agentpb.EdgeSupersession{PriorEdgeId: "e-prior", NewEdge: replacement("e-new1", "c")},
			&agentpb.EdgeSupersession{PriorEdgeId: "e-prior", NewEdge: replacement("e-new2", "d")}), codes.InvalidArgument, "superseded twice"},
		{"replacement id already exists", supersede(&agentpb.EdgeSupersession{PriorEdgeId: "e-prior", NewEdge: replacement("e-taken", "d")}), codes.AlreadyExists, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := fx.memory.CommitMemory(fx.caller, c.req)
			if status.Code(err) != c.code {
				t.Fatalf("code = %v (%v), want %v", status.Code(err), err, c.code)
			}
			msg := status.Convert(err).Message()
			for _, bad := range []string{"agentstore", "PriorEdgeID", "NewEdge.", "PriorChunkID", "NewChunk."} {
				if strings.Contains(msg, bad) {
					t.Errorf("message %q contains %q", msg, bad)
				}
			}
			if c.want != "" && !strings.Contains(msg, c.want) {
				t.Errorf("message %q does not mention %q", msg, c.want)
			}
		})
	}
}
