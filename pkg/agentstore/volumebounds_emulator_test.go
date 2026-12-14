package agentstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// Emulator verification for the two volume bounds (add-scope-volume-bounds,
// Phase 2): the per-scope ceiling on the commit path and the scan budget on the
// query path.
//
// Tier values are production placeholders in the hundreds of thousands, so each
// test drives the decision through the boundDecision seam with a small threshold of
// its own, in the mode (enforcing or report-only) it is testing. What is under test
// is the WIRING: what is counted, when the decision is taken, and what a refusal
// leaves behind.

// tierCtx is a request context carrying a real tier's entitlement state, which is
// what makes the bounds consult a tier at all.
func tierCtx(t *testing.T) context.Context {
	t.Helper()
	st, known := entitlements.NewState(entitlements.TierTrial, time.Time{})
	if !known {
		t.Fatalf("tier %q must be defined", entitlements.TierTrial)
	}
	return entitlements.With(context.Background(), &st)
}

// driveBound replaces the report-only decision for one limit for the duration of a
// test: over is true past threshold, and it refuses only when enforced.
// Every other limit keeps the real decision.
func driveBound(t *testing.T, limit entitlements.Limit, threshold int64, enforced bool) {
	t.Helper()
	prev := boundDecision
	boundDecision = func(l entitlements.Limit, tier entitlements.Tier, requested, max int64) (bool, bool) {
		if l != limit {
			return prev(l, tier, requested, max)
		}
		over := requested > threshold
		return over, enforced && over
	}
	t.Cleanup(func() { boundDecision = prev })
}

// fillScope commits n chunks into a scope through the ordinary commit path, so the
// scope is counted.
func fillScope(t *testing.T, s *Store, dbPath, entID, scopeID string, n int) {
	t.Helper()
	var vs []VectorUpsert
	for i := 0; i < n; i++ {
		vs = append(vs, chunk(fmt.Sprintf("%s-c%d", scopeID, i), 0.1+float32(i)*0.01))
	}
	if _, err := s.CommitMemory(context.Background(), dbPath, entID, newScopeSet(scopeID), &MemoryCommit{Vectors: vs}); err != nil {
		t.Fatalf("fill %s: %v", scopeID, err)
	}
}

// Task 2.3: a commit past the ceiling is refused whole, writing nothing in ANY
// section, and the refusal names the scope, its volume, what it would have added
// and the limit.
func TestEmulatorVolumeCeilingRefusesWholeCommit(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	mustSpawn(t, s, dbPath, entA, "agent-1")
	fillScope(t, s, dbPath, entA, "agent-1", 3)
	driveBound(t, entitlements.LimitChunksPerScope, 4, true)
	ctx := tierCtx(t)

	_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:     &LogStep{StepID: "s1"},
		Nodes:   []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
		Vectors: []VectorUpsert{chunk("new-1", 0.5), chunk("new-2", 0.6)},
	})
	var ve *ScopeVolumeError
	if !errors.As(err, &ve) || !errors.Is(err, ErrScopeVolumeExceeded) {
		t.Fatalf("want a ScopeVolumeError, got %v", err)
	}
	if ve.ScopeID != "agent-1" || ve.Count != 3 || ve.Adding != 2 {
		t.Errorf("refusal does not describe the commit: %+v", ve)
	}
	bg := context.Background()
	for _, tbl := range []string{"AgentExecutionLogs", "GraphNodes"} {
		if n := countRows(t, s, bg, tbl, entA, "agent-1"); n != 0 {
			t.Errorf("refused commit wrote %d row(s) to %s", n, tbl)
		}
	}
	mustVolume(t, s, bg, entA, "agent-1", 3)

	// Re-committing chunks the scope already holds is not growth, so a scope at or
	// past the ceiling can still correct its own content.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{chunk("agent-1-c0", 0.9)},
	}); err != nil {
		t.Fatalf("re-commit of a held chunk was refused: %v", err)
	}
}

// Task 2.9 for the ceiling: report-only admits the commit it would have refused.
func TestEmulatorVolumeCeilingReportOnlyAdmits(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	mustSpawn(t, s, dbPath, entA, "agent-1")
	fillScope(t, s, dbPath, entA, "agent-1", 3)
	driveBound(t, entitlements.LimitChunksPerScope, 4, false)

	if _, err := s.CommitMemory(tierCtx(t), dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{chunk("new-1", 0.5), chunk("new-2", 0.6)},
	}); err != nil {
		t.Fatalf("report-only ceiling refused a commit: %v", err)
	}
	mustVolume(t, s, context.Background(), entA, "agent-1", 5)
}

// Tasks 2.4, 2.4a, 2.7 and 2.11: the budget is over the SUM of the named scopes,
// read in ONE counter read, decided before the semantic statement runs, and the
// refusal carries the decision it was made on.
func TestEmulatorScanBudgetIsOverTheSum(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	for _, id := range []string{"a", "b"} {
		mustSpawn(t, s, dbPath, entA, id)
		fillScope(t, s, dbPath, entA, id, 3)
	}
	var volumeReads []int
	semanticRan := false
	s.onVolumeRead = func(n int) { volumeReads = append(volumeReads, n) }
	s.onSemanticRead = func() { semanticRan = true }
	// Each scope (3) fits a budget of 5; together (6) they do not.
	driveBound(t, entitlements.LimitScanRowsPerQuery, 5, true)
	ctx := tierCtx(t)

	_, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("a", "b"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.2), Limit: 10},
	})
	var be *ScanBudgetError
	if !errors.As(err, &be) || !errors.Is(err, ErrScanBudgetExceeded) {
		t.Fatalf("want a ScanBudgetError for the sum, got %v", err)
	}
	if be.Admission.Total != 6 || len(be.Admission.PerScope) != 2 || be.Admission.Verdict != VerdictRefused {
		t.Errorf("refusal does not carry the decision: %+v", be.Admission)
	}
	if semanticRan {
		t.Error("the semantic statement ran for a refused query")
	}
	if len(volumeReads) != 1 || volumeReads[0] != 2 {
		t.Errorf("counter reads = %v, want exactly one read covering both scopes", volumeReads)
	}

	// Each scope alone is admitted, and the decision rides back on the result.
	volumeReads, semanticRan = nil, false
	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("a"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.2), Limit: 10},
	})
	if err != nil {
		t.Fatalf("single scope within budget: %v", err)
	}
	if res.Admission == nil || res.Admission.Total != 3 || res.Admission.Verdict != VerdictAdmitted {
		t.Errorf("admitted query does not report its estimate: %+v", res.Admission)
	}
	if !semanticRan || len(res.Semantic) != 3 {
		t.Errorf("admitted query did not run in full: ran=%v results=%d", semanticRan, len(res.Semantic))
	}
	if len(volumeReads) != 1 {
		t.Errorf("counter reads = %v, want one; the estimate must not be read twice", volumeReads)
	}
}

// Task 2.4a: eight named scopes are still ONE counter read.
func TestEmulatorScanBudgetReadsEightScopesOnce(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	var ids []string
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("s%d", i)
		ids = append(ids, id)
		mustSpawn(t, s, dbPath, entA, id)
		fillScope(t, s, dbPath, entA, id, 1)
	}
	var volumeReads []int
	s.onVolumeRead = func(n int) { volumeReads = append(volumeReads, n) }

	res, err := s.QueryMemory(tierCtx(t), dbPath, entA, newScopeSet(ids...), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.2), Limit: 10},
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(volumeReads) != 1 || volumeReads[0] != 8 {
		t.Errorf("counter reads = %v, want exactly one read covering 8 scopes", volumeReads)
	}
	if res.Admission == nil || res.Admission.Total != 8 {
		t.Errorf("estimate = %+v, want 8", res.Admission)
	}
}

// Task 2.8: filters do not narrow the estimate, so a filtered query whose scopes
// together are past the budget is refused on the same terms.
func TestEmulatorScanBudgetIgnoresFilters(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	for _, id := range []string{"a", "b"} {
		mustSpawn(t, s, dbPath, entA, id)
		fillScope(t, s, dbPath, entA, id, 2)
	}
	driveBound(t, entitlements.LimitScanRowsPerQuery, 3, true)

	_, err := s.QueryMemory(tierCtx(t), dbPath, entA, newScopeSet("a", "b"), &MemoryQuery{
		Semantic: &SemanticQuery{
			Embedding: vec(embWidth, 0.2), Limit: 10,
			Filters: []MetadataFilter{{Key: "session", Value: "matches-nothing"}},
		},
	})
	if !errors.Is(err, ErrScanBudgetExceeded) {
		t.Fatalf("a filtered query over budget was not refused: %v", err)
	}
}

// Tasks 2.5 and 2.9: report-only serves the over-budget query IN FULL, never short,
// and records the would-refuse on the result.
func TestEmulatorScanBudgetReportOnlyServesInFull(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	for _, id := range []string{"a", "b"} {
		mustSpawn(t, s, dbPath, entA, id)
		fillScope(t, s, dbPath, entA, id, 3)
	}
	driveBound(t, entitlements.LimitScanRowsPerQuery, 4, false)

	res, err := s.QueryMemory(tierCtx(t), dbPath, entA, newScopeSet("a", "b"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.2), Limit: 10},
	})
	if err != nil {
		t.Fatalf("report-only budget refused a query: %v", err)
	}
	if len(res.Semantic) != 6 {
		t.Errorf("report-only query served %d of 6 chunks; it must never be served short", len(res.Semantic))
	}
	if res.Admission == nil || res.Admission.Verdict != VerdictWouldRefuse {
		t.Errorf("report-only would-refuse not recorded: %+v", res.Admission)
	}
}

// A query naming ONE scope is never refused by the budget, however far past it the
// scope is and with the budget enforcing: the scope is served in full, and the
// estimate still reports the rows scanned against the budget.
func TestEmulatorScanBudgetNeverRefusesOneScope(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	mustSpawn(t, s, dbPath, entA, "agent-1")
	fillScope(t, s, dbPath, entA, "agent-1", 3)
	driveBound(t, entitlements.LimitScanRowsPerQuery, 2, true)

	res, err := s.QueryMemory(tierCtx(t), dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.2), Limit: 10},
	})
	if err != nil {
		t.Fatalf("a one-scope query was refused by the budget: %v", err)
	}
	if len(res.Semantic) != 3 {
		t.Errorf("one-scope query served %d of 3 chunks", len(res.Semantic))
	}
	if res.Admission == nil || res.Admission.Verdict != VerdictAdmitted || res.Admission.Total != 3 {
		t.Errorf("one-scope admission = %+v, want admitted with its estimate of 3", res.Admission)
	}
}

// A query with no semantic section reads no counts and carries no admission: the
// budget bounds the semantic scan only.
func TestEmulatorScanBudgetSkipsNonSemanticQueries(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	mustSpawn(t, s, dbPath, entA, "agent-1")
	reads := 0
	s.onVolumeRead = func(int) { reads++ }

	res, err := s.QueryMemory(tierCtx(t), dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{Log: &LogQuerySpec{Limit: 5}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if reads != 0 || res.Admission != nil {
		t.Errorf("a log-only query read counts (%d) or carried an admission (%+v)", reads, res.Admission)
	}
}
