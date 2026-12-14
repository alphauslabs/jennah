package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fix-reform-step-conflict: a formation that names a step an earlier formation of
// the same conversation already recorded keeps that step and commits the rest,
// while a caller's memory:commit reusing the id is still refused.
//
// Driven through formationCommit, the seam a formation commits through, because
// the emulator cannot carry a whole formation to its commit (see
// formationtokens_test.go). The model is never called. The concurrent case is
// verified on prod (tasks 3.1); the emulator serializes transactions.

// reformCommit is what a formation of the conversation commits: its step, under
// the id the conversation derives, and one node of formed memory.
func reformCommit(scopeID, nodeID string) *agentpb.CommitMemoryRequest {
	return &agentpb.CommitMemoryRequest{
		ScopeId: scopeID,
		Log: &agentpb.ExecutionLogStep{
			StepId:    "frm_reform",
			ToolUsed:  "memory:form",
			ToolInput: "[0] user: I moved to Osaka last spring.\n",
			Metadata:  map[string]string{"jennah.turn_offsets": "0"},
		},
		Graph: &agentpb.GraphWrite{Nodes: []*agentpb.GraphNode{{NodeId: nodeID, Label: "Osaka"}}},
	}
}

// keyRecord is the record a formation under key would hand its commit, rendering
// the counts into the stored receipt the way cognition does.
func keyRecord(key string) *cognition.IdempotencyRecord {
	return &cognition.IdempotencyRecord{
		Key:         key,
		Fingerprint: "fp-" + key,
		Render: func(c cognition.Counts) ([]byte, error) {
			return proto.Marshal(&agentpb.FormMemoryResponse{CandidateCap: 1, ExecutionLogRows: c.ExecutionLogRows})
		},
	}
}

// errorReason is the ErrorInfo reason a status carries, or "" without one.
func errorReason(st *status.Status) string {
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}

// Each conflict abort names its own reason (design D6), because over HTTP all three
// are a 409 and the reason is what a caller branches on. The code and the domain
// are the same for all three; only the reason tells them apart.
func TestFormationConflictsCarryTheirReason(t *testing.T) {
	cases := map[string]error{
		ReasonFormationKeyClaimed:      fmt.Errorf("commit: %w: %q", agentstore.ErrFormationKeyClaimed, "k1"),
		ReasonFormationSupersededFirst: fmt.Errorf("commit: %w: edge %q", agentstore.ErrSupersedeReplacementExists, "e1"),
		ReasonFormationWriteConflict:   status.Error(codes.AlreadyExists, "conflict"),
	}
	for want, in := range cases {
		st := status.Convert(formationError(in, "k1", time.Minute, cognition.DefaultMaxOutputTokens))
		if st.Code() != codes.Aborted {
			t.Errorf("%s: code = %s, want Aborted", want, st.Code())
		}
		if got := errorReason(st); got != want {
			t.Errorf("%s: reason = %q", want, got)
		}
		for _, d := range st.Details() {
			if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() != entitlements.Domain {
				t.Errorf("%s: domain = %q, want %q", want, info.GetDomain(), entitlements.Domain)
			}
		}
	}
	// An abort that is not a conflict keeps its own shape: the output bound has no
	// conflict reason.
	if got := errorReason(status.Convert(formationError(cognition.ErrOutputBound, "k1", time.Minute, cognition.DefaultMaxOutputTokens))); got != "" {
		t.Errorf("the output-bound abort carries reason %q, want none", got)
	}
}

// A conflict the commit handler classified is reported as one (design D3), not
// flattened into "Memory formation failed.", which is how the reused step reached
// callers before this change.
func TestFormationErrorReportsACommitConflict(t *testing.T) {
	conflict := status.Error(codes.AlreadyExists,
		"An execution-log step_id already exists for this agent: the log is append-only and step_id must be unique; re-committing an existing step_id is rejected.")
	st := status.Convert(formationError(fmt.Errorf("cognition: commit: %w", conflict), "", time.Minute, cognition.DefaultMaxOutputTokens))
	if st.Code() != codes.Aborted {
		t.Fatalf("code = %s, want Aborted; a conflict reported as Internal tells the caller not to resend", st.Code())
	}
	for _, want := range []string{"wrote nothing", "Resend"} {
		if !strings.Contains(st.Message(), want) {
			t.Errorf("message %q does not mention %q", st.Message(), want)
		}
	}
	if got := errorReason(st); got != ReasonFormationWriteConflict {
		t.Errorf("reason = %q, want %q", got, ReasonFormationWriteConflict)
	}
	// Another classified status is not swept into the conflict case.
	if got := status.Code(formationError(status.Error(codes.Unavailable, "x"), "", time.Minute, cognition.DefaultMaxOutputTokens)); got == codes.Aborted {
		t.Error("an Unavailable status was reported as a conflict")
	}
}

// Two formations under one key in flight at once (design D5): the one that commits
// second is told to resend for the first's receipt, not handed a 500. Sequential
// here, which is the same transaction outcome; the handler's pre-check that answers
// a resend from the stored receipt is bypassed by calling the seam directly.
func TestFormationClaimedKeyIsAResendNotAFault(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	fx.withEnterprisesTable(t)
	commit := fx.memory.formationCommit(nil, agentstore.ScopeSet{}, nil)

	if _, err := commit(fx.caller, reformCommit(fx.scopeID, "n-winner"), keyRecord("fk-same")); err != nil {
		t.Fatalf("winning commit: %v", err)
	}
	_, err := commit(fx.caller, reformCommit(fx.scopeID, "n-loser"), keyRecord("fk-same"))
	if !errors.Is(err, agentstore.ErrFormationKeyClaimed) {
		t.Fatalf("losing commit = %v, want ErrFormationKeyClaimed unrendered", err)
	}
	st := status.Convert(formationError(err, "fk-same", time.Minute, cognition.DefaultMaxOutputTokens))
	if st.Code() != codes.Aborted || !strings.Contains(st.Message(), `"fk-same"`) {
		t.Fatalf("formationError = %s %q, want Aborted naming the key", st.Code(), st.Message())
	}
	if got := errorReason(st); got != ReasonFormationKeyClaimed {
		t.Errorf("reason = %q, want %q", got, ReasonFormationKeyClaimed)
	}
	if _, err := fx.sc.Single().ReadRow(context.Background(), "GraphNodes", spanner.Key{fx.entID, fx.scopeID, "n-loser"}, []string{"NodeId"}); spanner.ErrCode(err) != codes.NotFound {
		t.Errorf("the losing formation wrote its node: %v", err)
	}
}

// A caller's supersession race keeps the public rendering: only the formation path
// receives the typed error.
func TestPublicSupersessionConflictStillRendered(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	fx.withEnterprisesTable(t)
	edge := func(id string) *agentpb.GraphEdge {
		return &agentpb.GraphEdge{EdgeId: id, SourceNodeId: "a", TargetNodeId: "b", RelationshipType: "R"}
	}
	if _, err := fx.memory.CommitMemory(fx.caller, &agentpb.CommitMemoryRequest{
		ScopeId: fx.scopeID,
		Graph:   &agentpb.GraphWrite{Edges: []*agentpb.GraphEdge{edge("e-prior"), edge("e-taken")}},
	}); err != nil {
		t.Fatalf("seed edges: %v", err)
	}
	_, err := fx.memory.CommitMemory(fx.caller, &agentpb.CommitMemoryRequest{
		ScopeId: fx.scopeID,
		Supersessions: &agentpb.SupersessionWrite{Edges: []*agentpb.EdgeSupersession{
			{PriorEdgeId: "e-prior", NewEdge: &agentpb.GraphEdge{
				EdgeId: "e-taken", SourceNodeId: "a", TargetNodeId: "b", RelationshipType: "R",
				ValidAt: timestamppb.Now(),
			}},
		}},
	})
	if status.Code(err) != codes.AlreadyExists || !strings.Contains(status.Convert(err).Message(), "supersession replacement") {
		t.Fatalf("public supersession conflict = %v, want the rendered AlreadyExists", err)
	}
	if errors.Is(err, agentstore.ErrSupersedeReplacementExists) {
		t.Error("the public RPC leaked the store's typed error")
	}
}

func TestFormationReformConvergesOnRecordedStep(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	fx.withEnterprisesTable(t)
	commit := fx.memory.formationCommit(nil, agentstore.ScopeSet{}, nil)
	ctx := fx.caller

	first, err := commit(ctx, reformCommit(fx.scopeID, "n-first"), keyRecord("fk-first"))
	if err != nil {
		t.Fatalf("first formation commit: %v", err)
	}
	if first.GetExecutionLogRows() != 1 {
		t.Fatalf("first formation wrote %d log rows, want 1", first.GetExecutionLogRows())
	}

	// The same conversation formed again, finding new memory: it commits, and the
	// step is the one already recorded.
	second, err := commit(ctx, reformCommit(fx.scopeID, "n-second"), keyRecord("fk-second"))
	if err != nil {
		t.Fatalf("re-formed commit = %v, want success on the recorded step", err)
	}
	if second.GetExecutionLogRows() != 0 || second.GetGraphNodeRows() != 1 {
		t.Fatalf("re-formed receipt = %+v, want 0 log rows and 1 node row", second)
	}

	// Without a key, too (the deliberate keyless re-form).
	if _, err := commit(ctx, reformCommit(fx.scopeID, "n-third"), nil); err != nil {
		t.Fatalf("keyless re-formed commit: %v", err)
	}

	// One step, and every node landed.
	var steps int64
	if err := fx.sc.Single().Query(context.Background(), spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM AgentExecutionLogs WHERE EnterpriseId = @e AND AgentInstanceId = @a`,
		Params: map[string]any{"e": fx.entID, "a": fx.scopeID},
	}).Do(func(r *spanner.Row) error { return r.Columns(&steps) }); err != nil {
		t.Fatalf("count steps: %v", err)
	}
	if steps != 1 {
		t.Errorf("scope holds %d steps, want 1", steps)
	}
	for _, id := range []string{"n-first", "n-second", "n-third"} {
		if _, err := fx.sc.Single().ReadRow(context.Background(), "GraphNodes", spanner.Key{fx.entID, fx.scopeID, id}, []string{"NodeId"}); err != nil {
			t.Errorf("node %s missing: %v", id, err)
		}
	}

	// Each key's stored receipt says which formation recorded the step (design D4):
	// a replay of the first reports 1 log row, of the second 0.
	for key, want := range map[string]int64{"fk-first": 1, "fk-second": 0} {
		row, err := fx.sc.Single().ReadRow(context.Background(), "AgentFormationKeys",
			spanner.Key{fx.entID, fx.scopeID, key}, []string{"Receipt"})
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		var blob []byte
		if err := row.Columns(&blob); err != nil {
			t.Fatal(err)
		}
		var stored agentpb.FormMemoryResponse
		if err := proto.Unmarshal(blob, &stored); err != nil {
			t.Fatal(err)
		}
		if stored.GetExecutionLogRows() != want {
			t.Errorf("%s stored receipt: %d log rows, want %d", key, stored.GetExecutionLogRows(), want)
		}
	}

	// A caller's commit reusing the formation-recorded id is still the append-only
	// conflict, and writes nothing.
	_, err = fx.memory.CommitMemory(ctx, reformCommit(fx.scopeID, "n-caller"))
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("caller re-commit of a recorded step = %v, want AlreadyExists", err)
	}
	if _, err := fx.sc.Single().ReadRow(context.Background(), "GraphNodes", spanner.Key{fx.entID, fx.scopeID, "n-caller"}, []string{"NodeId"}); spanner.ErrCode(err) != codes.NotFound {
		t.Errorf("refused caller commit wrote its node: %v", err)
	}
}
