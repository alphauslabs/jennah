package services

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// add-scope-volume-bounds: the scan budget never refuses a query naming one scope,
// and a formation only ever names one, so no scope is ever too large to be formed
// into by the budget. Its size is the per-scope ceiling's to bound, at commit.
//
// Emulator-backed (the tokenFixture). The recall that follows cannot run on the
// emulator (it needs ML.PREDICT or the property graph), so what is under test is
// that nothing between the request and the first model call consults the budget;
// recall's own single-scope admission is the store's query path, covered by
// internal/agentstore's TestEmulatorScanBudgetNeverRefusesOneScope.

func baseTierCaller(t *testing.T, caller context.Context) context.Context {
	t.Helper()
	st, _ := entitlements.NewState(entitlements.TierTrial, time.Time{})
	return entitlements.With(caller, &st)
}

// Through the REAL store and the real mode: a scope counted far past the tier's
// budget (as it is after a downgrade to a smaller budget) still forms.
func TestFormationOverBudgetScopeStillForms(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}})
	ent, _ := entitlements.For(entitlements.TierTrial)
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{
		spanner.InsertOrUpdate("AgentVectorVolume",
			[]string{"EnterpriseId", "AgentInstanceId", "ChunkCount", "UpdatedAt"},
			[]any{fx.entID, fx.scopeID, ent.MaxScanRowsPerQuery * 10, spanner.CommitTimestamp}),
	}); err != nil {
		t.Fatalf("seed an over-budget count: %v", err)
	}

	if _, err := fx.memory.FormMemory(baseTierCaller(t, fx.caller), fx.request()); err != nil {
		t.Fatalf("a formation into one over-budget scope was refused: %v", err)
	}
	if n := fx.model.calls.Load(); n == 0 {
		t.Fatal("the formation stopped before the model")
	}
}
