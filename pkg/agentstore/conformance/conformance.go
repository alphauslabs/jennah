// Package conformance defines a backend-neutral conformance test suite for
// agentstore.Backend implementations (Spanner and PostgreSQL).
package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authz"
)

// Factory provisions an isolated Backend instance for a single conformance test.
type Factory struct {
	// Open returns a fresh, empty agentstore.Backend and the data-plane dbPath
	// to pass to data-plane methods.
	Open func(t *testing.T) (store agentstore.Backend, dbPath string)
	// SetLexicalAdoption configures the enterprise's lexical channel adoption
	// and readiness flags in the control plane. Optional; if nil, hybrid
	// retrieval subtests are skipped.
	SetLexicalAdoption func(t *testing.T, entID string, adopted, ready bool)
	// VectorDims is the embedding width provisioned in the test database (e.g. 4).
	VectorDims int
	// SupportsGraphQuery reports whether the backend executes QueryMemory.Graph
	// end-to-end (true for PostgreSQL 16; false for the Spanner emulator which
	// lacks property graph support).
	SupportsGraphQuery bool
}

func admitScopes(t *testing.T, ns authz.Namespace, ids ...string) agentstore.ScopeSet {
	t.Helper()
	ctx := authz.WithSelectors(context.Background(), authz.BlanketGrants())
	adm, err := authz.Admit(ctx, ns, ids...)
	if err != nil {
		t.Fatalf("authz.Admit(%s, %v): %v", ns, ids, err)
	}
	sc, err := agentstore.AdmittedScopes(adm)
	if err != nil {
		t.Fatalf("AdmittedScopes: %v", err)
	}
	return sc
}

func makeVec(dims int, values ...float32) []float32 {
	out := make([]float32, dims)
	copy(out, values)
	return out
}

func mustSpawn(t *testing.T, s agentstore.Backend, dbPath, entID, id, kind string) *agentstore.Agent {
	t.Helper()
	a := &agentstore.Agent{
		EnterpriseID:    entID,
		AgentInstanceID: id,
		AgentName:       "name-" + id,
		Region:          "us-central1",
		Status:          agentstore.StatusActive,
		Kind:            kind,
	}
	if err := s.InsertAgent(context.Background(), dbPath, a); err != nil {
		t.Fatalf("InsertAgent(%s/%s): %v", entID, id, err)
	}
	return a
}

type fakeReranker struct {
	scores map[string]float64
}

func (f fakeReranker) Rerank(_ context.Context, _, _ string, recs []agentstore.RerankRecord) ([]agentstore.RerankScore, error) {
	out := make([]agentstore.RerankScore, 0, len(recs))
	for _, r := range recs {
		out = append(out, agentstore.RerankScore{ID: r.ID, Score: f.scores[r.ID]})
	}
	return out, nil
}

// Run executes the full agentstore.Backend conformance suite against f.
func Run(t *testing.T, f Factory) {
	if f.VectorDims <= 0 {
		f.VectorDims = 4
	}
	t.Run("DirectoryAndLifecycle", func(t *testing.T) { testDirectoryAndLifecycle(t, f) })
	t.Run("CommitAndQueryUnified", func(t *testing.T) { testCommitAndQueryUnified(t, f) })
	t.Run("SupersessionAndBiTemporal", func(t *testing.T) { testSupersessionAndBiTemporal(t, f) })
	t.Run("MultiScopeAndRerank", func(t *testing.T) { testMultiScopeAndRerank(t, f) })
	t.Run("InspectPagination", func(t *testing.T) { testInspectPagination(t, f) })
	t.Run("ScopeVolumes", func(t *testing.T) { testScopeVolumes(t, f) })
	t.Run("FormationsAndKeys", func(t *testing.T) { testFormationsAndKeys(t, f) })
	t.Run("FormationUsageMetering", func(t *testing.T) { testFormationUsageMetering(t, f) })
	t.Run("CrossEnterpriseIsolation", func(t *testing.T) { testCrossEnterpriseIsolation(t, f) })
	if f.SetLexicalAdoption != nil {
		t.Run("HybridLexicalRetrieval", func(t *testing.T) { testHybridLexicalRetrieval(t, f) })
	}
	if f.SupportsGraphQuery {
		t.Run("GraphTraversal", func(t *testing.T) { testGraphTraversal(t, f) })
	}
}

func testDirectoryAndLifecycle(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	a1 := mustSpawn(t, s, dbPath, "ent-a", "agent.alpha", "")
	if a1.Kind != agentstore.ScopeKindAgent {
		t.Fatalf("default kind = %q, want %q", a1.Kind, agentstore.ScopeKindAgent)
	}
	if a1.CreatedAt.IsZero() {
		t.Fatal("CreatedAt is zero after InsertAgent")
	}

	// Duplicate ID must return ErrAgentExists.
	if err := s.InsertAgent(ctx, dbPath, &agentstore.Agent{
		EnterpriseID: "ent-a", AgentInstanceID: "agent.alpha", Region: "us-central1", Status: agentstore.StatusActive,
	}); !errors.Is(err, agentstore.ErrAgentExists) {
		t.Fatalf("duplicate InsertAgent = %v, want ErrAgentExists", err)
	}

	mustSpawn(t, s, dbPath, "ent-a", "agent.beta", agentstore.ScopeKindAgent)
	mustSpawn(t, s, dbPath, "ent-a", "subj.user1", agentstore.ScopeKindSubject)

	got, err := s.GetAgent(ctx, "ent-a", "subj.user1")
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if got.Kind != agentstore.ScopeKindSubject {
		t.Errorf("GetAgent kind = %q, want subject", got.Kind)
	}

	ns, err := s.ScopeNamespace(ctx, "ent-a", "agent.alpha")
	if err != nil || ns != authz.NamespaceAgent {
		t.Errorf("ScopeNamespace(agent) = %q, %v; want agent, nil", ns, err)
	}
	ns, err = s.ScopeNamespace(ctx, "ent-a", "subj.user1")
	if err != nil || ns != authz.NamespaceSubject {
		t.Errorf("ScopeNamespace(subject) = %q, %v; want subject, nil", ns, err)
	}

	// Counts.
	if n, err := s.CountAgents(ctx, "ent-a"); err != nil || n != 3 {
		t.Errorf("CountAgents = %d, %v; want 3", n, err)
	}
	if n, err := s.CountScopes(ctx, "ent-a", agentstore.ScopeKindAgent); err != nil || n != 2 {
		t.Errorf("CountScopes(agent) = %d, %v; want 2", n, err)
	}
	if n, err := s.CountScopes(ctx, "ent-a", agentstore.ScopeKindSubject); err != nil || n != 1 {
		t.Errorf("CountScopes(subject) = %d, %v; want 1", n, err)
	}

	// ListAgents with selector grants, kind filter, and pagination.
	allGrants := authz.BlanketGrants()
	page1, tok, err := s.ListAgents(ctx, "ent-a", 2, "", allGrants, "")
	if err != nil {
		t.Fatalf("ListAgents page1: %v", err)
	}
	if len(page1) != 2 || tok == "" {
		t.Fatalf("page1 len=%d tok=%q, want 2 and non-empty", len(page1), tok)
	}
	page2, tok2, err := s.ListAgents(ctx, "ent-a", 2, tok, allGrants, "")
	if err != nil {
		t.Fatalf("ListAgents page2: %v", err)
	}
	if len(page2) != 1 || tok2 != "" {
		t.Fatalf("page2 len=%d tok=%q, want 1 and empty", len(page2), tok2)
	}

	// Invalid page token returns ErrInvalidPageToken.
	if _, _, err := s.ListAgents(ctx, "ent-a", 10, "!!!not-base64!!!", allGrants, ""); !errors.Is(err, agentstore.ErrInvalidPageToken) {
		t.Errorf("invalid page token = %v, want ErrInvalidPageToken", err)
	}

	// Subject-only grants see only subjects; agent-only kind filter returns only agents.
	subjOnly := authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
		authz.NamespaceSubject: authz.SelectorSetFromStrings([]string{"subj.*"}),
	})
	listed, _, err := s.ListAgents(ctx, "ent-a", 10, "", subjOnly, "")
	if err != nil || len(listed) != 1 || listed[0].AgentInstanceID != "subj.user1" {
		t.Fatalf("subject-only ListAgents = %v, %v; want [subj.user1]", listed, err)
	}
	if empty, _, err := s.ListAgents(ctx, "ent-a", 10, "", authz.SelectorGrants{}, ""); err != nil || len(empty) != 0 {
		t.Fatalf("empty grants ListAgents = %v, %v; want empty", empty, err)
	}

	// ListEnterpriseScopes.
	scopes, err := s.ListEnterpriseScopes(ctx, "ent-a")
	if err != nil || len(scopes) != 3 {
		t.Fatalf("ListEnterpriseScopes = %d, %v; want 3", len(scopes), err)
	}

	// DestroyAgent cascades and tombstones; second destroy returns ErrAgentNotFound.
	rec, err := s.DestroyAgent(ctx, dbPath, "ent-a", "agent.alpha")
	if err != nil || rec.DeletedAt.IsZero() {
		t.Fatalf("DestroyAgent = %v, %v; want valid receipt", rec, err)
	}
	if _, err := s.DestroyAgent(ctx, dbPath, "ent-a", "agent.alpha"); !errors.Is(err, agentstore.ErrAgentNotFound) {
		t.Fatalf("second DestroyAgent = %v, want ErrAgentNotFound", err)
	}
	if _, err := s.GetAgent(ctx, "ent-a", "agent.alpha"); !errors.Is(err, agentstore.ErrAgentNotFound) {
		t.Fatalf("GetAgent after destroy = %v, want ErrAgentNotFound", err)
	}

	// Reclaim destroyed ID with a different ScopeKind (agent -> subject).
	mustSpawn(t, s, dbPath, "ent-a", "agent.alpha", agentstore.ScopeKindSubject)
	reclaimed, err := s.GetAgent(ctx, "ent-a", "agent.alpha")
	if err != nil || reclaimed.Kind != agentstore.ScopeKindSubject {
		t.Fatalf("reclaimed scope = %+v, %v; want kind=subject", reclaimed, err)
	}
}

func testCommitAndQueryUnified(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-a", "scope-1", agentstore.ScopeKindAgent)
	sc := admitScopes(t, authz.NamespaceAgent, "scope-1")

	// Commit against non-existent scope returns ErrAgentNotFound.
	missingSc := admitScopes(t, authz.NamespaceAgent, "does-not-exist")
	if _, err := s.CommitMemory(ctx, dbPath, "ent-a", missingSc, &agentstore.MemoryCommit{
		Log: &agentstore.LogStep{StepID: "s0", ThoughtProcess: "nope"},
	}); !errors.Is(err, agentstore.ErrAgentNotFound) {
		t.Fatalf("commit missing scope = %v, want ErrAgentNotFound", err)
	}

	// Atomic multi-section commit with uniform metadata on all 4 kinds.
	c1 := &agentstore.MemoryCommit{
		Log: &agentstore.LogStep{
			StepID:         "step-1",
			ThoughtProcess: "checking invoice",
			ToolUsed:       "lookup",
			ToolInput:      "{}",
			ToolOutput:     "ok",
			Metadata:       map[string]string{"session": "s1", "seq": "01"},
		},
		Vectors: []agentstore.VectorUpsert{
			{
				ChunkID:      "c1",
				RawContent:   "alpha billing policy",
				Embedding:    makeVec(f.VectorDims, 1, 0, 0, 0),
				ModelVersion: "test-v1",
				Metadata:     map[string]string{"source": "docs", "date": "2026-05-01"},
			},
			{
				ChunkID:      "c2",
				RawContent:   "beta security handbook",
				Embedding:    makeVec(f.VectorDims, 0, 1, 0, 0),
				ModelVersion: "test-v1",
				Metadata:     map[string]string{"source": "wiki", "date": "2026-06-15"},
			},
		},
		Nodes: []agentstore.GraphNodeWrite{
			{
				NodeID:     "n1",
				Label:      "Alice",
				NodeType:   "Person",
				Properties: map[string]any{"role": "engineer"},
				Metadata:   map[string]string{"team": "core"},
			},
			{
				NodeID:   "n2",
				Label:    "Acme",
				NodeType: "Org",
				Metadata: map[string]string{"tier": "enterprise"},
			},
		},
		Edges: []agentstore.GraphEdgeWrite{
			{
				EdgeID:           "e1",
				SourceNodeID:     "n1",
				TargetNodeID:     "n2",
				RelationshipType: "WORKS_AT",
				Properties:       map[string]any{"since": float64(2024)},
				Metadata:         map[string]string{"confidence": "high"},
			},
		},
	}
	rec1, err := s.CommitMemory(ctx, dbPath, "ent-a", sc, c1)
	if err != nil {
		t.Fatalf("CommitMemory c1: %v", err)
	}
	if rec1.ExecutionLogRows != 1 || rec1.VectorRows != 2 || rec1.GraphNodeRows != 2 || rec1.GraphEdgeRows != 1 {
		t.Fatalf("unexpected receipt counts: %+v", rec1)
	}

	// Append-only log conflict returns ErrAlreadyExists.
	if _, err := s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		Log: &agentstore.LogStep{StepID: "step-1", ThoughtProcess: "dup"},
	}); !errors.Is(err, agentstore.ErrAlreadyExists) {
		t.Fatalf("duplicate step_id = %v, want ErrAlreadyExists", err)
	}

	// LogIfAbsent skips existing step without failing and leaves its text untouched.
	recSkip, err := s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		Log:         &agentstore.LogStep{StepID: "step-1", ThoughtProcess: "overwritten?"},
		LogIfAbsent: true,
	})
	if err != nil {
		t.Fatalf("LogIfAbsent commit: %v", err)
	}
	if recSkip.ExecutionLogRows != 0 {
		t.Errorf("LogIfAbsent ExecutionLogRows = %d, want 0", recSkip.ExecutionLogRows)
	}

	// LogStepsByID returns existing steps with metadata and omits missing IDs.
	byID, err := s.LogStepsByID(ctx, dbPath, "ent-a", sc, []string{"step-1", "missing-step"})
	if err != nil {
		t.Fatalf("LogStepsByID: %v", err)
	}
	if len(byID) != 1 || byID["step-1"].ThoughtProcess != "checking invoice" || byID["step-1"].Metadata["session"] != "s1" {
		t.Fatalf("LogStepsByID = %+v, want step-1 intact with metadata", byID)
	}

	// Assign-once guarantees: re-commit node n1 with different NodeType, re-commit edge e1 with different RelationshipType.
	beforeAssert, err := s.EdgeAssertions(ctx, dbPath, "ent-a", sc, []string{"e1"})
	if err != nil || len(beforeAssert) != 1 {
		t.Fatalf("EdgeAssertions(before): %+v, %v", beforeAssert, err)
	}
	time.Sleep(15 * time.Millisecond)
	_, err = s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		Nodes: []agentstore.GraphNodeWrite{
			{NodeID: "n1", Label: "Alice Updated", NodeType: "Robot"},
		},
		Edges: []agentstore.GraphEdgeWrite{
			{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n2", RelationshipType: "LEADS"},
		},
		Vectors: []agentstore.VectorUpsert{
			// Replace metadata on c1 (drop "source", set "env") and leave c2 alone.
			{ChunkID: "c1", RawContent: "alpha billing policy v2", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Metadata: map[string]string{"env": "prod", "date": "2026-05-01"}},
		},
	})
	if err != nil {
		t.Fatalf("re-commit: %v", err)
	}
	afterAssert, err := s.EdgeAssertions(ctx, dbPath, "ent-a", sc, []string{"e1"})
	if err != nil {
		t.Fatalf("EdgeAssertions(after): %v", err)
	}
	if !afterAssert["e1"].CreatedAt.Equal(beforeAssert["e1"].CreatedAt) {
		t.Errorf("edge CreatedAt moved on re-commit: before=%v after=%v", beforeAssert["e1"].CreatedAt, afterAssert["e1"].CreatedAt)
	}
	if afterAssert["e1"].RelationshipType != "LEADS" {
		t.Errorf("edge RelationshipType = %q, want LEADS", afterAssert["e1"].RelationshipType)
	}

	insp, err := s.InspectMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryInspect{
		Graph: &agentstore.InspectGraphSpec{NodeLimit: 10, EdgeLimit: 10},
	})
	if err != nil {
		t.Fatalf("InspectMemory: %v", err)
	}
	for _, n := range insp.Nodes {
		if n.NodeID == "n1" && n.NodeType != "Person" {
			t.Errorf("assign-once NodeType overwritten: got %q, want Person", n.NodeType)
		}
	}

	// Unified QueryMemory: exact cosine KNN + metadata filter operators + log metadata filter.
	qRes, err := s.QueryMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{
			Embedding: makeVec(f.VectorDims, 1, 0, 0, 0),
			Limit:     5,
			Filters: []agentstore.MetadataFilter{
				{Key: "date", Value: "2026-06-01", Op: agentstore.MetaOpLess},
				{Key: "env", Value: "prod", Op: agentstore.MetaOpEqual},
			},
		},
		Log: &agentstore.LogQuerySpec{
			Limit:   5,
			Filters: []agentstore.MetadataFilter{{Key: "session", Value: "s1"}},
		},
	})
	if err != nil {
		t.Fatalf("QueryMemory: %v", err)
	}
	if len(qRes.Semantic) != 1 || qRes.Semantic[0].ChunkID != "c1" || qRes.Semantic[0].Metadata["env"] != "prod" {
		t.Fatalf("semantic filtered result = %+v, want only c1 with env=prod", qRes.Semantic)
	}
	if _, hasOldKey := qRes.Semantic[0].Metadata["source"]; hasOldKey {
		t.Errorf("dropped metadata key 'source' survived replace")
	}
	if len(qRes.Log) != 1 || qRes.Log[0].StepID != "step-1" || qRes.Log[0].ScopeID != "scope-1" {
		t.Fatalf("log filtered result = %+v, want [step-1]", qRes.Log)
	}
}

func testSupersessionAndBiTemporal(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-a", "scope-temp", agentstore.ScopeKindAgent)
	sc := admitScopes(t, authz.NamespaceAgent, "scope-temp")

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tMid := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	_, err := s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{
			{ChunkID: "ch-old", RawContent: "lives in Tokyo", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), ValidAt: &t1},
		},
		Nodes: []agentstore.GraphNodeWrite{
			{NodeID: "u1", Label: "User"},
			{NodeID: "tokyo", Label: "Tokyo"},
			{NodeID: "osaka", Label: "Osaka"},
		},
		Edges: []agentstore.GraphEdgeWrite{
			{EdgeID: "e-old", SourceNodeID: "u1", TargetNodeID: "tokyo", RelationshipType: "LIVES_IN", ValidAt: &t1},
		},
	})
	if err != nil {
		t.Fatalf("seed commit: %v", err)
	}

	// SupersedeChunk and SupersedeEdge.
	if _, _, err := s.SupersedeChunk(ctx, dbPath, "ent-a", sc, "ch-old", agentstore.VectorUpsert{
		ChunkID: "ch-new", RawContent: "lives in Osaka", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), ValidAt: &t2,
	}); err != nil {
		t.Fatalf("SupersedeChunk: %v", err)
	}
	if _, err := s.SupersedeEdge(ctx, dbPath, "ent-a", sc, "e-old", agentstore.GraphEdgeWrite{
		EdgeID: "e-new", SourceNodeID: "u1", TargetNodeID: "osaka", RelationshipType: "LIVES_IN", ValidAt: &t2,
	}); err != nil {
		t.Fatalf("SupersedeEdge: %v", err)
	}

	// Default semantic query returns only current chunk (ch-new).
	cur, err := s.QueryMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Limit: 10},
	})
	if err != nil {
		t.Fatalf("default QueryMemory: %v", err)
	}
	if len(cur.Semantic) != 1 || cur.Semantic[0].ChunkID != "ch-new" {
		t.Fatalf("default semantic = %+v, want [ch-new]", cur.Semantic)
	}

	// Valid-time AsOfValid at tMid returns ch-old.
	hist, err := s.QueryMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Limit: 10, AsOfValid: tMid},
	})
	if err != nil {
		t.Fatalf("AsOfValid QueryMemory: %v", err)
	}
	if len(hist.Semantic) != 1 || hist.Semantic[0].ChunkID != "ch-old" {
		t.Fatalf("AsOfValid semantic = %+v, want [ch-old]", hist.Semantic)
	}

	// Superseded: true returns only ch-old (closed valid window).
	sup, err := s.QueryMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Limit: 10, Superseded: true},
	})
	if err != nil {
		t.Fatalf("Superseded QueryMemory: %v", err)
	}
	if len(sup.Semantic) != 1 || sup.Semantic[0].ChunkID != "ch-old" || sup.Semantic[0].InvalidAt == nil {
		t.Fatalf("Superseded semantic = %+v, want [ch-old] with InvalidAt set", sup.Semantic)
	}

	// Superseded + AsOfValid refused.
	if _, err := s.QueryMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Limit: 5, Superseded: true, AsOfValid: tMid},
	}); !errors.Is(err, agentstore.ErrSupersededWithAsOf) {
		t.Errorf("Superseded+AsOfValid = %v, want ErrSupersededWithAsOf", err)
	}

	// Missing prior and duplicate replacement errors.
	if _, _, err := s.SupersedeChunk(ctx, dbPath, "ent-a", sc, "no-such-chunk", agentstore.VectorUpsert{
		ChunkID: "ch-x", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), ValidAt: &t2,
	}); !errors.Is(err, agentstore.ErrChunkNotFound) {
		t.Errorf("missing prior chunk = %v, want ErrChunkNotFound", err)
	}
	if _, err := s.SupersedeEdge(ctx, dbPath, "ent-a", sc, "no-such-edge", agentstore.GraphEdgeWrite{
		EdgeID: "e-x", SourceNodeID: "u1", TargetNodeID: "osaka", ValidAt: &t2,
	}); !errors.Is(err, agentstore.ErrEdgeNotFound) {
		t.Errorf("missing prior edge = %v, want ErrEdgeNotFound", err)
	}
	if _, _, err := s.SupersedeChunk(ctx, dbPath, "ent-a", sc, "ch-new", agentstore.VectorUpsert{
		ChunkID: "ch-old", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), ValidAt: &t2,
	}); !errors.Is(err, agentstore.ErrSupersedeReplacementExists) {
		t.Errorf("existing replacement chunk = %v, want ErrSupersedeReplacementExists", err)
	}
}

func testMultiScopeAndRerank(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-a", "sc-1", agentstore.ScopeKindAgent)
	mustSpawn(t, s, dbPath, "ent-a", "sc-2", agentstore.ScopeKindAgent)
	sc1 := admitScopes(t, authz.NamespaceAgent, "sc-1")
	sc2 := admitScopes(t, authz.NamespaceAgent, "sc-2")
	both := admitScopes(t, authz.NamespaceAgent, "sc-1", "sc-2")

	_, err := s.CommitMemory(ctx, dbPath, "ent-a", sc1, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{
			{ChunkID: "shared", RawContent: "from sc-1", Embedding: makeVec(f.VectorDims, 0.6, 0.8, 0, 0), Metadata: map[string]string{"owner": "1"}},
		},
	})
	if err != nil {
		t.Fatalf("commit sc-1: %v", err)
	}
	_, err = s.CommitMemory(ctx, dbPath, "ent-a", sc2, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{
			{ChunkID: "shared", RawContent: "from sc-2", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Metadata: map[string]string{"owner": "2"}},
		},
	})
	if err != nil {
		t.Fatalf("commit sc-2: %v", err)
	}

	// Global ranking across both scopes with scope-qualified metadata attachment.
	res, err := s.QueryMemory(ctx, dbPath, "ent-a", both, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Limit: 5},
	})
	if err != nil {
		t.Fatalf("multi-scope query: %v", err)
	}
	if len(res.Semantic) != 2 || res.Semantic[0].ScopeID != "sc-2" || res.Semantic[0].Metadata["owner"] != "2" || res.Semantic[1].ScopeID != "sc-1" || res.Semantic[1].Metadata["owner"] != "1" {
		t.Fatalf("multi-scope result = %+v", res.Semantic)
	}

	// Multi-scope metadata filters are refused.
	if _, err := s.QueryMemory(ctx, dbPath, "ent-a", both, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{
			Embedding: makeVec(f.VectorDims, 1, 0, 0, 0),
			Filters:   []agentstore.MetadataFilter{{Key: "owner", Value: "1"}},
		},
	}); !errors.Is(err, agentstore.ErrMultiScopeFilters) {
		t.Errorf("multi-scope filters = %v, want ErrMultiScopeFilters", err)
	}

	// Reranker refusals and reordering.
	if _, err := s.QueryMemory(ctx, dbPath, "ent-a", sc1, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Rerank: true},
	}); !errors.Is(err, agentstore.ErrRerankNeedsQueryText) {
		t.Errorf("rerank without query_text = %v, want ErrRerankNeedsQueryText", err)
	}
	if _, err := s.QueryMemory(ctx, dbPath, "ent-a", sc1, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), QueryText: "hello", Rerank: true},
	}); !errors.Is(err, agentstore.ErrRerankUnavailable) {
		t.Errorf("rerank without reranker = %v, want ErrRerankUnavailable", err)
	}

	s.SetReranker(fakeReranker{scores: map[string]float64{
		"sc-1\x00shared": 0.95,
		"sc-2\x00shared": 0.10,
	}})
	rrRes, err := s.QueryMemory(ctx, dbPath, "ent-a", both, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), QueryText: "prefer sc-1", Limit: 2, Rerank: true},
	})
	if err != nil {
		t.Fatalf("reranked query: %v", err)
	}
	if len(rrRes.Semantic) != 2 || rrRes.Semantic[0].ScopeID != "sc-1" || rrRes.Semantic[0].RerankScore != 0.95 {
		t.Fatalf("reranked result = %+v, want sc-1 promoted first", rrRes.Semantic)
	}
}

func testInspectPagination(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-a", "sc-insp", agentstore.ScopeKindAgent)
	sc := admitScopes(t, authz.NamespaceAgent, "sc-insp")

	for i, id := range []string{"a", "b", "c"} {
		_, err := s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
			Log:     &agentstore.LogStep{StepID: "step-" + id, ThoughtProcess: id, Metadata: map[string]string{"k": id}},
			Vectors: []agentstore.VectorUpsert{{ChunkID: "chunk-" + id, RawContent: id, Embedding: makeVec(f.VectorDims, 1, float32(i), 0, 0), Metadata: map[string]string{"k": id}}},
			Nodes:   []agentstore.GraphNodeWrite{{NodeID: "node-" + id, Label: id, Metadata: map[string]string{"k": id}}},
			Edges:   []agentstore.GraphEdgeWrite{{EdgeID: "edge-" + id, SourceNodeID: "node-a", TargetNodeID: "node-" + id, RelationshipType: "REL", Metadata: map[string]string{"k": id}}},
		})
		if err != nil {
			t.Fatalf("commit %s: %v", id, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Paginate chunks 2 at a time.
	p1, err := s.InspectMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryInspect{
		Vectors: &agentstore.InspectVectorsSpec{Limit: 2},
		Graph:   &agentstore.InspectGraphSpec{NodeLimit: 2, EdgeLimit: 2},
		Log:     &agentstore.LogQuerySpec{Limit: 2},
	})
	if err != nil {
		t.Fatalf("InspectMemory p1: %v", err)
	}
	if len(p1.Chunks) != 2 || p1.NextChunkToken == "" || len(p1.Nodes) != 2 || p1.NextNodeToken == "" || len(p1.Edges) != 2 || p1.NextEdgeToken == "" || len(p1.Log) != 2 || p1.NextLogToken == "" {
		t.Fatalf("unexpected p1 pagination: chunks=%d(%q) nodes=%d(%q) edges=%d(%q) log=%d(%q)",
			len(p1.Chunks), p1.NextChunkToken, len(p1.Nodes), p1.NextNodeToken, len(p1.Edges), p1.NextEdgeToken, len(p1.Log), p1.NextLogToken)
	}
	p2, err := s.InspectMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryInspect{
		Vectors: &agentstore.InspectVectorsSpec{Limit: 2, PageToken: p1.NextChunkToken},
		Graph:   &agentstore.InspectGraphSpec{NodeLimit: 2, NodePageToken: p1.NextNodeToken, EdgeLimit: 2, EdgePageToken: p1.NextEdgeToken},
		Log:     &agentstore.LogQuerySpec{Limit: 2, PageToken: p1.NextLogToken},
	})
	if err != nil {
		t.Fatalf("InspectMemory p2: %v", err)
	}
	if len(p2.Chunks) != 1 || p2.NextChunkToken != "" || len(p2.Nodes) != 1 || p2.NextNodeToken != "" || len(p2.Edges) != 1 || p2.NextEdgeToken != "" || len(p2.Log) != 1 || p2.NextLogToken != "" {
		t.Fatalf("unexpected p2 pagination: chunks=%d(%q) nodes=%d(%q) edges=%d(%q) log=%d(%q)",
			len(p2.Chunks), p2.NextChunkToken, len(p2.Nodes), p2.NextNodeToken, len(p2.Edges), p2.NextEdgeToken, len(p2.Log), p2.NextLogToken)
	}
	if p2.Chunks[0].Metadata["k"] != "a" || p2.Nodes[0].Metadata["k"] != "a" || p2.Edges[0].Metadata["k"] != "a" || p2.Log[0].Metadata["k"] != "a" {
		t.Errorf("metadata missing on page 2 items")
	}
	if _, err := s.InspectMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryInspect{
		Vectors: &agentstore.InspectVectorsSpec{Limit: 1, PageToken: "bad-token"},
	}); !errors.Is(err, agentstore.ErrInvalidPageToken) {
		t.Errorf("bad inspect token = %v, want ErrInvalidPageToken", err)
	}
}

func testScopeVolumes(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-a", "vol-1", agentstore.ScopeKindAgent)
	sc := admitScopes(t, authz.NamespaceAgent, "vol-1")

	vols, err := s.ReadScopeVolumes(ctx, dbPath, "ent-a", []string{"vol-1"})
	if err != nil || !vols["vol-1"].Counted || vols["vol-1"].Count != 0 {
		t.Fatalf("initial ReadScopeVolumes = %+v, %v; want Counted=true Count=0", vols, err)
	}

	// Adding 2 chunks increments to 2; re-committing one keeps it at 2.
	_, err = s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{
			{ChunkID: "c1", RawContent: "one", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0)},
			{ChunkID: "c2", RawContent: "two", Embedding: makeVec(f.VectorDims, 0, 1, 0, 0)},
		},
	})
	if err != nil {
		t.Fatalf("commit 2 chunks: %v", err)
	}
	_, err = s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{
			{ChunkID: "c1", RawContent: "one-updated", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0)},
		},
	})
	if err != nil {
		t.Fatalf("re-commit c1: %v", err)
	}

	// Superseding c1 adds 1 new chunk -> 3.
	ts := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := s.SupersedeChunk(ctx, dbPath, "ent-a", sc, "c1", agentstore.VectorUpsert{
		ChunkID: "c3", RawContent: "three", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), ValidAt: &ts,
	}); err != nil {
		t.Fatalf("SupersedeChunk: %v", err)
	}

	vc, err := s.VerifyScopeVolume(ctx, dbPath, "ent-a", "vol-1")
	if err != nil || !vc.Counted || vc.Count != 3 || vc.Actual != 3 || vc.Drift() {
		t.Fatalf("VerifyScopeVolume = %+v, %v; want Count=3 Actual=3 Drift=false", vc, err)
	}

	allVols, err := s.ScopeVolumes(ctx, dbPath, "ent-a")
	if err != nil || len(allVols) != 1 || allVols[0].Count != 3 {
		t.Fatalf("ScopeVolumes = %+v, %v", allVols, err)
	}
	checks, err := s.VerifyScopeVolumes(ctx, dbPath, "ent-a")
	if err != nil || len(checks) != 1 || checks[0].Drift() {
		t.Fatalf("VerifyScopeVolumes = %+v, %v", checks, err)
	}
	est, n, err := s.EstablishScopeVolume(ctx, dbPath, "ent-a", "vol-1")
	if err != nil || est || n != 3 {
		t.Fatalf("EstablishScopeVolume(already counted) = (%v, %d, %v), want (false, 3, nil)", est, n, err)
	}
}

func testFormationsAndKeys(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-a", "form-1", agentstore.ScopeKindAgent)
	sc := admitScopes(t, authz.NamespaceAgent, "form-1")

	// 1. Synchronous FormationKeyWrite + LookupFormationReceipt.
	if _, _, err := s.LookupFormationReceipt(ctx, dbPath, "ent-a", sc, "k1", "fp1"); !errors.Is(err, agentstore.ErrFormationKeyNotFound) {
		t.Fatalf("LookupFormationReceipt(missing) = %v, want ErrFormationKeyNotFound", err)
	}
	rec, err := s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{{ChunkID: "fc1", RawContent: "formed", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0)}},
		FormationKey: &agentstore.FormationKeyWrite{
			Key:         "k1",
			Fingerprint: "fp1",
			Render: func(r *agentstore.CommitReceipt) ([]byte, error) {
				if !r.CommitTimestamp.IsZero() {
					t.Errorf("Render saw non-zero CommitTimestamp: %v", r.CommitTimestamp)
				}
				return []byte("receipt-bytes-1"), nil
			},
		},
	})
	if err != nil {
		t.Fatalf("commit with FormationKey: %v", err)
	}
	blob, ts, err := s.LookupFormationReceipt(ctx, dbPath, "ent-a", sc, "k1", "fp1")
	if err != nil || string(blob) != "receipt-bytes-1" || !ts.Equal(rec.CommitTimestamp) {
		t.Fatalf("LookupFormationReceipt = (%q, %v, %v), want (receipt-bytes-1, %v, nil)", blob, ts, err, rec.CommitTimestamp)
	}
	if _, _, err := s.LookupFormationReceipt(ctx, dbPath, "ent-a", sc, "k1", "fp-wrong"); !errors.Is(err, agentstore.ErrFormationKeyReused) {
		t.Errorf("wrong fingerprint = %v, want ErrFormationKeyReused", err)
	}
	if _, err := s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		FormationKey: &agentstore.FormationKeyWrite{Key: "k1", Fingerprint: "fp1", Render: func(*agentstore.CommitReceipt) ([]byte, error) { return []byte("x"), nil }},
	}); !errors.Is(err, agentstore.ErrFormationKeyClaimed) {
		t.Errorf("duplicate FormationKeyWrite = %v, want ErrFormationKeyClaimed", err)
	}

	// 2. AcceptFormation adopts synchronous key k1.
	adopted, created, err := s.AcceptFormation(ctx, dbPath, "ent-a", sc, agentstore.FormationSubmission{
		Key:         "k1",
		Fingerprint: "fp1",
		Request:     []byte("req"),
		Principal:   agentstore.FormationPrincipal{Kind: agentstore.CallerKindUser, ID: "u1"},
	})
	if err != nil || created || adopted.State != agentstore.FormationFinished || string(adopted.Receipt) != "receipt-bytes-1" {
		t.Fatalf("AcceptFormation(adopt) = (%+v, %v, %v)", adopted, created, err)
	}

	// 3. Full async lifecycle: Accept -> ListOwed -> Claim -> Extend -> Requeue -> Claim -> CommitMemory(FormationFinish).
	sub := agentstore.FormationSubmission{
		Key:         "k2",
		Fingerprint: "fp2",
		Request:     []byte("payload-2"),
		Principal:   agentstore.FormationPrincipal{Kind: agentstore.CallerKindAPIKey, ID: "u1", APIKeyID: "ak1"},
	}
	f1, created, err := s.AcceptFormation(ctx, dbPath, "ent-a", sc, sub)
	if err != nil || !created || f1.State != agentstore.FormationAccepted {
		t.Fatalf("AcceptFormation(new) = (%+v, %v, %v)", f1, created, err)
	}
	// Duplicate accept returns same formation with created=false.
	f1Dup, createdDup, err := s.AcceptFormation(ctx, dbPath, "ent-a", sc, sub)
	if err != nil || createdDup || f1Dup.Ref.FormationID() != f1.Ref.FormationID() {
		t.Fatalf("AcceptFormation(dup) = (%+v, %v, %v)", f1Dup, createdDup, err)
	}

	owed, err := s.ListOwedFormations(ctx, dbPath, 10)
	if err != nil || len(owed) != 1 || owed[0].FormationID() != f1.Ref.FormationID() {
		t.Fatalf("ListOwedFormations = %+v, %v", owed, err)
	}

	claimed, err := s.ClaimFormation(ctx, dbPath, f1.Ref, time.Minute)
	if err != nil || claimed.State != agentstore.FormationRunning || claimed.Attempts != 1 {
		t.Fatalf("ClaimFormation = (%+v, %v)", claimed, err)
	}
	// Second claim while leased fails with ErrFormationNotClaimable.
	if _, err := s.ClaimFormation(ctx, dbPath, f1.Ref, time.Minute); !errors.Is(err, agentstore.ErrFormationNotClaimable) {
		t.Errorf("second ClaimFormation = %v, want ErrFormationNotClaimable", err)
	}
	if err := s.ExtendFormationLease(ctx, dbPath, f1.Ref, 1, 2*time.Minute); err != nil {
		t.Fatalf("ExtendFormationLease: %v", err)
	}
	// Stale attempt fence fails.
	if err := s.ExtendFormationLease(ctx, dbPath, f1.Ref, 99, time.Minute); !errors.Is(err, agentstore.ErrFormationFenced) {
		t.Errorf("fenced ExtendFormationLease = %v, want ErrFormationFenced", err)
	}
	// Requeue immediately (0 delay) and re-claim as attempt 2.
	if err := s.RequeueFormation(ctx, dbPath, f1.Ref, 1, 0); err != nil {
		t.Fatalf("RequeueFormation: %v", err)
	}
	claimed2, err := s.ClaimFormation(ctx, dbPath, f1.Ref, time.Minute)
	if err != nil || claimed2.Attempts != 2 {
		t.Fatalf("second claim after requeue = (%+v, %v)", claimed2, err)
	}
	// Finish atomically with CommitMemory.
	finRec, err := s.CommitMemory(ctx, dbPath, "ent-a", sc, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{{ChunkID: "fc2", RawContent: "async formed", Embedding: makeVec(f.VectorDims, 0, 1, 0, 0)}},
		FormationFinish: &agentstore.FormationFinishWrite{
			Ref:     f1.Ref,
			Attempt: 2,
			Render:  func(*agentstore.CommitReceipt) ([]byte, error) { return []byte("async-receipt"), nil },
		},
	})
	if err != nil {
		t.Fatalf("CommitMemory(FormationFinish): %v", err)
	}
	gotF, err := s.GetFormation(ctx, dbPath, "ent-a", sc, f1.Ref.FormationID())
	if err != nil || gotF.State != agentstore.FormationFinished || string(gotF.Receipt) != "async-receipt" || !gotF.CommittedAt.Equal(finRec.CommitTimestamp) || len(gotF.Request) != 0 {
		t.Fatalf("GetFormation(finished) = %+v, %v", gotF, err)
	}

	// 4. FailFormation + resend under same key replaces failed row.
	f3, _, err := s.AcceptFormation(ctx, dbPath, "ent-a", sc, agentstore.FormationSubmission{
		Key: "k3", Fingerprint: "fp3", Request: []byte("r3"),
		Principal: agentstore.FormationPrincipal{Kind: agentstore.CallerKindUser, ID: "u1"},
	})
	if err != nil {
		t.Fatalf("AcceptFormation(k3): %v", err)
	}
	if _, err := s.ClaimFormation(ctx, dbPath, f3.Ref, time.Minute); err != nil {
		t.Fatalf("ClaimFormation(k3): %v", err)
	}
	if err := s.FailFormation(ctx, dbPath, f3.Ref, 1, "model_error", "boom"); err != nil {
		t.Fatalf("FailFormation: %v", err)
	}
	f3Retry, created3, err := s.AcceptFormation(ctx, dbPath, "ent-a", sc, agentstore.FormationSubmission{
		Key: "k3", Fingerprint: "fp3", Request: []byte("r3"),
		Principal: agentstore.FormationPrincipal{Kind: agentstore.CallerKindUser, ID: "u1"},
	})
	if err != nil || !created3 || f3Retry.Ref.FormationID() == f3.Ref.FormationID() {
		t.Fatalf("retry after FAILED = (%+v, %v, %v)", f3Retry, created3, err)
	}
	if _, err := s.ClaimFormation(ctx, dbPath, f3Retry.Ref, time.Minute); err != nil {
		t.Fatalf("ClaimFormation(k3 retry): %v", err)
	}
	if err := s.FinishFormationWithoutCommit(ctx, dbPath, f3Retry.Ref, 1, []byte("empty-receipt")); err != nil {
		t.Fatalf("FinishFormationWithoutCommit: %v", err)
	}
	gotF3, err := s.GetFormation(ctx, dbPath, "ent-a", sc, f3Retry.Ref.FormationID())
	if err != nil || gotF3.State != agentstore.FormationFinished || !gotF3.CommittedAt.IsZero() {
		t.Fatalf("GetFormation(no-commit) = %+v, %v", gotF3, err)
	}
}

func testFormationUsageMetering(t *testing.T, f Factory) {
	s, _ := f.Open(t)
	ctx := context.Background()

	before := time.Now().UTC().Add(-time.Minute)
	if err := s.RecordFormation(ctx, "ent-m", "sc-1", "us-central1", "f-1", 3); err != nil {
		t.Fatalf("RecordFormation: %v", err)
	}
	if err := s.RecordBYOFormation(ctx, "ent-m", "sc-1", "us-central1", "f-byo"); err != nil {
		t.Fatalf("RecordBYOFormation: %v", err)
	}
	if err := s.RecordFormationTokens(ctx, agentstore.FormationTokens{
		EnterpriseID: "ent-m",
		FormationID:  "f-1",
		ScopeID:      "sc-1",
		Region:       "us-central1",
		Model:        "gemini-2.5-flash",
		CallerKind:   agentstore.CallerKindUser,
		CallerID:     "u-1",
		InputTokens:  1000,
		OutputTokens: 500,
		Units:        3,
		CommittedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatalf("RecordFormationTokens(platform): %v", err)
	}
	if err := s.RecordFormationTokens(ctx, agentstore.FormationTokens{
		EnterpriseID: "ent-m",
		FormationID:  "f-byo",
		ScopeID:      "sc-1",
		Region:       "us-central1",
		Model:        "openai/gpt-4o",
		CallerKind:   agentstore.CallerKindAPIKey,
		CallerID:     "ak-1",
		InputTokens:  200,
		OutputTokens: 100,
		Units:        0,
		Byo:          true,
	}); err != nil {
		t.Fatalf("RecordFormationTokens(byo): %v", err)
	}
	after := time.Now().UTC().Add(time.Minute)

	win, err := s.FormationWindowUsage(ctx, "ent-m", before, true, nil)
	if err != nil {
		t.Fatalf("FormationWindowUsage: %v", err)
	}
	if win.Units != 3 || win.Output != 500 {
		t.Fatalf("FormationWindowUsage = %+v, want Units=3 Output=500 (BYO excluded)", win)
	}
	byo, err := s.BYOFormationsSince(ctx, "ent-m", before)
	if err != nil || byo != 1 {
		t.Fatalf("BYOFormationsSince = %d, %v; want 1", byo, err)
	}
	between, err := s.FormationUnitsBetween(ctx, "ent-m", before, after)
	if err != nil || between != 3 {
		t.Fatalf("FormationUnitsBetween = %d, %v; want 3", between, err)
	}

	rows, err := s.FormationTokenUsage(ctx, "ent-m", agentstore.TokenUsageQuery{
		Start:    before,
		End:      after,
		TimeZone: "UTC",
		GroupBy:  agentstore.TokenUsageByModel,
		RowCap:   10,
	})
	if err != nil || len(rows) != 2 {
		t.Fatalf("FormationTokenUsage(by model) = %+v, %v; want 2 rows", rows, err)
	}

	if _, err := s.FormationTokenUsage(ctx, "ent-m", agentstore.TokenUsageQuery{
		Start:    before,
		End:      after,
		TimeZone: "UTC",
		GroupBy:  agentstore.TokenUsageByModel,
		RowCap:   1,
	}); !errors.Is(err, agentstore.ErrTokenUsageTooLarge) {
		t.Errorf("RowCap exceeded = %v, want ErrTokenUsageTooLarge", err)
	}
}

func testCrossEnterpriseIsolation(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-1", "shared-id", agentstore.ScopeKindAgent)
	mustSpawn(t, s, dbPath, "ent-2", "shared-id", agentstore.ScopeKindAgent)
	sc := admitScopes(t, authz.NamespaceAgent, "shared-id")

	_, err := s.CommitMemory(ctx, dbPath, "ent-1", sc, &agentstore.MemoryCommit{
		Log:     &agentstore.LogStep{StepID: "s1", ThoughtProcess: "ent-1 secret"},
		Vectors: []agentstore.VectorUpsert{{ChunkID: "c1", RawContent: "ent-1 secret", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0)}},
	})
	if err != nil {
		t.Fatalf("commit ent-1: %v", err)
	}

	// ent-2 querying the same scope ID must see zero rows.
	res, err := s.QueryMemory(ctx, dbPath, "ent-2", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{Embedding: makeVec(f.VectorDims, 1, 0, 0, 0), Limit: 10},
		Log:      &agentstore.LogQuerySpec{Limit: 10},
	})
	if err != nil {
		t.Fatalf("QueryMemory ent-2: %v", err)
	}
	if len(res.Semantic) != 0 || len(res.Log) != 0 {
		t.Fatalf("cross-enterprise leak: ent-2 saw %+v", res)
	}
}

func testHybridLexicalRetrieval(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-lex", "sc-lex", agentstore.ScopeKindAgent)
	sc := admitScopes(t, authz.NamespaceAgent, "sc-lex")

	// Commit BEFORE adoption: chunk starts unmarked.
	_, err := s.CommitMemory(ctx, dbPath, "ent-lex", sc, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{
			{ChunkID: "pre-1", RawContent: "encountered ERR_QUOTA_EXHAUSTED_88213 in billing", Embedding: makeVec(f.VectorDims, 0, 1, 0, 0)},
		},
	})
	if err != nil {
		t.Fatalf("commit pre-adoption: %v", err)
	}
	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, "ent-lex"); err != nil || n != 1 {
		t.Fatalf("LexicalUnmarkedChunks(before backfill) = %d, %v; want 1", n, err)
	}

	// Hybrid before readiness returns ErrLexicalNotReady.
	if _, err := s.QueryMemory(ctx, dbPath, "ent-lex", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{
			Embedding: makeVec(f.VectorDims, 1, 0, 0, 0),
			QueryText: "ERR_QUOTA_EXHAUSTED_88213",
			Mode:      agentstore.RetrievalHybrid,
			Limit:     5,
		},
	}); !errors.Is(err, agentstore.ErrLexicalNotReady) {
		t.Fatalf("hybrid before ready = %v, want ErrLexicalNotReady", err)
	}

	// Hybrid without QueryText returns ErrHybridNeedsQueryText.
	if _, err := s.QueryMemory(ctx, dbPath, "ent-lex", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{
			Embedding: makeVec(f.VectorDims, 1, 0, 0, 0),
			Mode:      agentstore.RetrievalHybrid,
			Limit:     5,
		},
	}); !errors.Is(err, agentstore.ErrHybridNeedsQueryText) {
		t.Fatalf("hybrid without query text = %v, want ErrHybridNeedsQueryText", err)
	}

	// Enable adoption + backfill + mark ready.
	f.SetLexicalAdoption(t, "ent-lex", true, true)
	if n, err := s.BackfillLexicalMarker(ctx, dbPath, "ent-lex"); err != nil || n != 1 {
		t.Fatalf("BackfillLexicalMarker = %d, %v; want 1", n, err)
	}
	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, "ent-lex"); err != nil || n != 0 {
		t.Fatalf("LexicalUnmarkedChunks(after backfill) = %d, %v; want 0", n, err)
	}

	// Commit a second chunk AFTER adoption (orthogonal vector, no rare term).
	_, err = s.CommitMemory(ctx, dbPath, "ent-lex", sc, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{
			{ChunkID: "post-1", RawContent: "general architecture notes", Embedding: makeVec(f.VectorDims, 1, 0, 0, 0)},
		},
	})
	if err != nil {
		t.Fatalf("commit post-adoption: %v", err)
	}

	res, err := s.QueryMemory(ctx, dbPath, "ent-lex", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{
			Embedding: makeVec(f.VectorDims, 1, 0, 0, 0),
			QueryText: "ERR_QUOTA_EXHAUSTED_88213",
			Mode:      agentstore.RetrievalHybrid,
			Limit:     5,
		},
	})
	if err != nil {
		t.Fatalf("hybrid query: %v", err)
	}
	foundBothChannels := false
	for _, m := range res.Semantic {
		if m.ChunkID == "pre-1" && m.Channels.Has(agentstore.ChannelLexical) && m.Channels.Has(agentstore.ChannelVector) {
			foundBothChannels = true
		}
	}
	if !foundBothChannels {
		t.Fatalf("expected pre-1 to be recalled by vector+lexical, got %+v", res.Semantic)
	}

	// Purge clears markers.
	f.SetLexicalAdoption(t, "ent-lex", false, false)
	if n, err := s.PurgeLexicalMarker(ctx, dbPath, "ent-lex"); err != nil || n != 2 {
		t.Fatalf("PurgeLexicalMarker = %d, %v; want 2", n, err)
	}
	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, "ent-lex"); err != nil || n != 2 {
		t.Fatalf("LexicalUnmarkedChunks(after purge) = %d, %v; want 2", n, err)
	}
}

func testGraphTraversal(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustSpawn(t, s, dbPath, "ent-g", "g-1", agentstore.ScopeKindAgent)
	mustSpawn(t, s, dbPath, "ent-g", "g-2", agentstore.ScopeKindAgent)
	sc1 := admitScopes(t, authz.NamespaceAgent, "g-1")
	sc2 := admitScopes(t, authz.NamespaceAgent, "g-2")
	both := admitScopes(t, authz.NamespaceAgent, "g-1", "g-2")

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	_, err := s.CommitMemory(ctx, dbPath, "ent-g", sc1, &agentstore.MemoryCommit{
		Nodes: []agentstore.GraphNodeWrite{
			{NodeID: "alice", Label: "Alice", NodeType: "Person", Metadata: map[string]string{"dept": "eng"}},
			{NodeID: "acme", Label: "Acme", NodeType: "Org", Metadata: map[string]string{"size": "large"}},
			{NodeID: "beta", Label: "Beta", NodeType: "Org", Metadata: map[string]string{"size": "small"}},
			{NodeID: "tokyo", Label: "Tokyo", NodeType: "City"},
		},
		Edges: []agentstore.GraphEdgeWrite{
			{EdgeID: "e-work-old", SourceNodeID: "alice", TargetNodeID: "acme", RelationshipType: "WORKS_AT", ValidAt: &t1, Metadata: map[string]string{"src": "hr"}},
			{EdgeID: "e-hq", SourceNodeID: "beta", TargetNodeID: "tokyo", RelationshipType: "HQ_IN", ValidAt: &t2},
		},
	})
	if err != nil {
		t.Fatalf("seed graph g-1: %v", err)
	}
	// Supersede e-work-old -> e-work-new (alice works at beta from t2).
	if _, err := s.SupersedeEdge(ctx, dbPath, "ent-g", sc1, "e-work-old", agentstore.GraphEdgeWrite{
		EdgeID: "e-work-new", SourceNodeID: "alice", TargetNodeID: "beta", RelationshipType: "WORKS_AT", ValidAt: &t2, Metadata: map[string]string{"src": "linkedin"},
	}); err != nil {
		t.Fatalf("SupersedeEdge: %v", err)
	}
	// Seed g-2 with same node IDs to verify multi-scope isolation and provenance.
	_, err = s.CommitMemory(ctx, dbPath, "ent-g", sc2, &agentstore.MemoryCommit{
		Nodes: []agentstore.GraphNodeWrite{
			{NodeID: "alice", Label: "Alice-G2", NodeType: "Person"},
			{NodeID: "gamma", Label: "Gamma", NodeType: "Org"},
		},
		Edges: []agentstore.GraphEdgeWrite{
			{EdgeID: "e-g2", SourceNodeID: "alice", TargetNodeID: "gamma", RelationshipType: "WORKS_AT", ValidAt: &t2},
		},
	})
	if err != nil {
		t.Fatalf("seed graph g-2: %v", err)
	}

	// 1. Two-hop outgoing traversal (current only: alice -> beta -> tokyo) with metadata filters and attachment.
	res, err := s.QueryMemory(ctx, dbPath, "ent-g", sc1, &agentstore.MemoryQuery{
		Graph: &agentstore.GraphQuery{
			Start: agentstore.GraphNodePattern{
				Filters:  []agentstore.GraphPropFilter{{Key: "NodeType", Value: "Person"}},
				Metadata: []agentstore.MetadataFilter{{Key: "dept", Value: "eng"}},
			},
			Steps: []agentstore.GraphStepPattern{
				{
					RelationshipType: "WORKS_AT",
					Direction:        agentstore.GraphDirOutgoing,
					Metadata:         []agentstore.MetadataFilter{{Key: "src", Value: "linkedin"}},
					Node:             agentstore.GraphNodePattern{Filters: []agentstore.GraphPropFilter{{Key: "NodeType", Value: "Org"}}},
				},
				{
					RelationshipType: "HQ_IN",
					Direction:        agentstore.GraphDirOutgoing,
					Node:             agentstore.GraphNodePattern{Label: "Tokyo"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("2-hop graph query: %v", err)
	}
	if len(res.Graph) != 1 {
		t.Fatalf("2-hop graph rows = %+v, want 1 row", res.Graph)
	}
	row := res.Graph[0]
	if row["n0_id"] != "alice" || row["n1_id"] != "beta" || row["n2_id"] != "tokyo" || row["e0_id"] != "e-work-new" {
		t.Fatalf("unexpected 2-hop row: %+v", row)
	}
	if n0m, ok := row["n0_metadata"].(map[string]any); !ok || n0m["dept"] != "eng" {
		t.Errorf("n0_metadata = %#v, want dept=eng", row["n0_metadata"])
	}
	if e0m, ok := row["e0_metadata"].(map[string]any); !ok || e0m["src"] != "linkedin" {
		t.Errorf("e0_metadata = %#v, want src=linkedin", row["e0_metadata"])
	}

	// 2. Incoming and Any directions.
	inRes, err := s.QueryMemory(ctx, dbPath, "ent-g", sc1, &agentstore.MemoryQuery{
		Graph: &agentstore.GraphQuery{
			Start: agentstore.GraphNodePattern{Label: "Tokyo"},
			Steps: []agentstore.GraphStepPattern{
				{RelationshipType: "HQ_IN", Direction: agentstore.GraphDirIncoming, Node: agentstore.GraphNodePattern{}},
			},
		},
	})
	if err != nil || len(inRes.Graph) != 1 || inRes.Graph[0]["n1_id"] != "beta" {
		t.Fatalf("incoming traversal = %+v, %v; want beta", inRes, err)
	}

	anyRes, err := s.QueryMemory(ctx, dbPath, "ent-g", sc1, &agentstore.MemoryQuery{
		Graph: &agentstore.GraphQuery{
			Start: agentstore.GraphNodePattern{Label: "Beta"},
			Steps: []agentstore.GraphStepPattern{
				{Direction: agentstore.GraphDirAny, Node: agentstore.GraphNodePattern{}},
			},
		},
	})
	if err != nil || len(anyRes.Graph) != 2 {
		t.Fatalf("any-direction traversal from Beta = %+v, %v; want 2 neighbors (alice, tokyo)", anyRes, err)
	}

	// 3. Bi-temporal AsOfValid recovers superseded edge alice -> acme.
	histRes, err := s.QueryMemory(ctx, dbPath, "ent-g", sc1, &agentstore.MemoryQuery{
		Graph: &agentstore.GraphQuery{
			Start:     agentstore.GraphNodePattern{Label: "Alice"},
			Steps:     []agentstore.GraphStepPattern{{RelationshipType: "WORKS_AT", Direction: agentstore.GraphDirOutgoing, Node: agentstore.GraphNodePattern{}}},
			AsOfValid: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		},
	})
	if err != nil || len(histRes.Graph) != 1 || histRes.Graph[0]["n1_id"] != "acme" || histRes.Graph[0]["e0_id"] != "e-work-old" {
		t.Fatalf("AsOfValid graph traversal = %+v, %v; want acme via e-work-old", histRes, err)
	}

	// 4. Multi-scope graph traversal returns paths from both scopes without crossing scopes.
	multiRes, err := s.QueryMemory(ctx, dbPath, "ent-g", both, &agentstore.MemoryQuery{
		Graph: &agentstore.GraphQuery{
			Start: agentstore.GraphNodePattern{Filters: []agentstore.GraphPropFilter{{Key: "NodeId", Value: "alice"}}},
			Steps: []agentstore.GraphStepPattern{{RelationshipType: "WORKS_AT", Direction: agentstore.GraphDirOutgoing, Node: agentstore.GraphNodePattern{}}},
		},
	})
	if err != nil || len(multiRes.Graph) != 2 {
		t.Fatalf("multi-scope graph traversal = %+v, %v; want 2 rows", multiRes, err)
	}
	for _, r := range multiRes.Graph {
		if r["n0_scope"] != r["n1_scope"] {
			t.Errorf("multi-scope path crossed scopes: %+v", r)
		}
	}
}
