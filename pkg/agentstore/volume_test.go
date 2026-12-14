package agentstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// Unit tests for the volume bounds' decisions, through the REAL decision function
// (no seam): the real tier values and the real report-only switch.

func baseState(t *testing.T) (context.Context, entitlements.Entitlements) {
	t.Helper()
	st, known := entitlements.NewState(entitlements.TierTrial, time.Time{})
	if !known {
		t.Fatalf("tier %q must be defined", entitlements.TierTrial)
	}
	return entitlements.With(context.Background(), &st), st.Ent()
}

func TestNewChunkCount(t *testing.T) {
	present := map[string]struct{}{"held": {}}
	c := &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "held"}, {ChunkID: "new"}, {ChunkID: "new"}, {ChunkID: "other"}},
		ChunkSupersessions: []ChunkSupersession{
			{PriorChunkID: "held", NewChunk: VectorUpsert{ChunkID: "replacement"}},
		},
	}
	// "new" once, "other", and the replacement: the held id and the duplicate add nothing.
	if got := newChunkCount(c, present); got != 3 {
		t.Fatalf("newChunkCount = %d, want 3", got)
	}
}

// Over the real budget while the limit is report-only is a would-refuse, not a
// refusal and not an admission. This is the verdict production records today.
func TestDecideAdmissionReportOnly(t *testing.T) {
	ctx, ent := baseState(t)
	if entitlements.Enforced(entitlements.LimitScanRowsPerQuery) {
		t.Skip("the scan budget is enforcing; this test pins report-only behaviour")
	}
	a := decideAdmission(ctx, []string{"a", "b"}, map[string]int64{"a": ent.MaxScanRowsPerQuery, "b": 1})
	if a.Verdict != VerdictWouldRefuse || a.Total != ent.MaxScanRowsPerQuery+1 || a.Budget != ent.MaxScanRowsPerQuery {
		t.Fatalf("over budget while report-only: %+v", a)
	}
	if d := a.Dominant(); d.ScopeID != "a" {
		t.Errorf("dominant scope = %q, want a", d.ScopeID)
	}
	within := decideAdmission(ctx, []string{"a"}, map[string]int64{"a": ent.MaxScanRowsPerQuery})
	if within.Verdict != VerdictAdmitted {
		t.Errorf("exactly at the budget must be admitted: %+v", within)
	}
}

// One scope is admitted in every mode, however far past the budget, and the
// estimate still carries the budget it was measured against.
func TestDecideAdmissionOneScopeAlwaysAdmitted(t *testing.T) {
	ctx, ent := baseState(t)
	a := decideAdmission(ctx, []string{"a"}, map[string]int64{"a": ent.MaxScanRowsPerQuery * 10})
	if a.Verdict != VerdictAdmitted || a.Total != ent.MaxScanRowsPerQuery*10 || a.Budget != ent.MaxScanRowsPerQuery {
		t.Fatalf("one scope over budget: %+v, want admitted with total and budget reported", a)
	}
}

// An uncounted scope is reported as such and contributes nothing, which is why no
// bound may enforce while one exists.
func TestDecideAdmissionUncountedScope(t *testing.T) {
	ctx, _ := baseState(t)
	a := decideAdmission(ctx, []string{"counted", "uncounted"}, map[string]int64{"counted": 7})
	if a.Total != 7 || len(a.PerScope) != 2 || a.PerScope[1].Counted {
		t.Fatalf("uncounted scope misreported: %+v", a)
	}
}

// With no entitlement state there is no tier to measure against: admitted, with an
// unlimited budget, but the estimate is still reported.
func TestDecideAdmissionWithoutTier(t *testing.T) {
	a := decideAdmission(context.Background(), []string{"a"}, map[string]int64{"a": 1 << 40})
	if a.Verdict != VerdictAdmitted || a.Budget != entitlements.Unlimited || a.Total != 1<<40 {
		t.Fatalf("no tier: %+v", a)
	}
}

func TestCheckVolumeCeilingReportOnly(t *testing.T) {
	ctx, ent := baseState(t)
	if entitlements.Enforced(entitlements.LimitChunksPerScope) {
		t.Skip("the ceiling is enforcing; this test pins report-only behaviour")
	}
	if err := checkVolumeCeiling(ctx, "s", ent.MaxChunksPerScope, 1); err != nil {
		t.Fatalf("report-only ceiling refused: %v", err)
	}
	if err := checkVolumeCeiling(ctx, "s", ent.MaxChunksPerScope, 0); err != nil {
		t.Fatalf("a commit adding nothing was refused: %v", err)
	}
}

func TestScanBudgetErrorIs(t *testing.T) {
	var err error = &ScanBudgetError{Admission: Admission{Total: 2, Budget: 1, PerScope: []ScopeEstimate{{ScopeID: "a", Rows: 2}}}}
	if !errors.Is(err, ErrScanBudgetExceeded) || errors.Is(err, ErrScopeVolumeExceeded) {
		t.Fatal("ScanBudgetError matches the wrong sentinel")
	}
}
