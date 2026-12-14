package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// insertMeterUnits backdates one meter row per value, each carrying those units,
// standing in for formations made earlier today.
func (fx *tokenFixture) insertMeterUnits(t *testing.T, units ...int64) {
	t.Helper()
	at := time.Now().Add(-time.Minute)
	muts := make([]*spanner.Mutation, 0, len(units))
	for i, u := range units {
		muts = append(muts, spanner.Insert("AgentFormationUsage",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Units"},
			[]any{fx.entID, at.Add(time.Duration(i) * time.Microsecond), uuid.NewString(), fx.scopeID, "us-east-1", u}))
	}
	if _, err := fx.sc.Apply(context.Background(), muts); err != nil {
		t.Fatalf("insert meter rows: %v", err)
	}
}

// The ceiling counts units, not formations: large formations reach it sooner
// (add-formation-units, "Large formations reach the ceiling sooner").
func TestFormationCeilingCountsUnits(t *testing.T) {
	// 30,000 output tokens is 4 units.
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{100, 30000}}})
	fx.insertMeterUnits(t, 1, 1, 4)
	ctx := withTier(fx.caller, entitlements.TierFree, time.Time{})

	if _, err := fx.memory.FormMemory(ctx, fx.request()); err != nil {
		t.Fatalf("FormMemory with 6 of 10 units used: %v", err)
	}
	if u := fx.meterUnits(t); u != 10 {
		t.Fatalf("units after a 4-unit formation = %d, want 10", u)
	}

	_, err := fx.memory.FormMemory(ctx, fx.request())
	st := status.Convert(err)
	if st.Code() != codes.ResourceExhausted || !strings.Contains(st.Message(), "10 memory formation units today") {
		t.Fatalf("FormMemory at 10 units = %s %q, want the unit ceiling refusal", st.Code(), st.Message())
	}
	if n := fx.meterCount(t); n != 4 {
		t.Fatalf("meter rows = %d, want 4: the ceiling refused after 4 formations", n)
	}
}

// The formation that crosses the ceiling finishes and is metered with all its
// units; the next one is refused ("The crossing formation finishes").
func TestFormationCrossingTheCeilingFinishes(t *testing.T) {
	// 20,000 output tokens is 3 units.
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{100, 20000}}})
	pro, _ := entitlements.For(entitlements.TierPro)
	allowance := pro.MaxFormationUnits
	fx.insertMeterUnits(t, allowance-1)
	ctx := withTier(fx.caller, entitlements.TierPro, time.Time{})

	if _, err := fx.memory.FormMemory(ctx, fx.request()); err != nil {
		t.Fatalf("FormMemory with %d of %d units used: %v", allowance-1, allowance, err)
	}
	if u := fx.meterUnits(t); u != allowance+2 {
		t.Fatalf("units after the crossing formation = %d, want %d", u, allowance+2)
	}
	if _, err := fx.memory.FormMemory(ctx, fx.request()); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("FormMemory past the ceiling = %v, want ResourceExhausted", err)
	}
}

// The two places the unit appears in SQL, the fallbacks for rows written before
// units were stored, agree with cognition.Units: a legacy token row's units come
// from its own tokens, and a legacy meter row counts as the 1-unit floor
// (add-formation-units, design D2).
func TestLegacyUnitFallbacksMatchCognition(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	pairs := [][2]int64{
		{2700, 1700}, {2680, 16222}, {16552, 70000}, {0, 0},
		{cognition.UnitInputTokens, cognition.UnitOutputTokens},
		{cognition.UnitInputTokens + 1, 0}, {0, cognition.UnitOutputTokens + 1}, {100000, 1000},
	}
	at := time.Now().Add(-time.Minute)
	var muts []*spanner.Mutation
	var want int64
	for i, p := range pairs {
		// No Units column: exactly what a row from before this change looks like.
		muts = append(muts, spanner.Insert("AgentFormationTokens",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Model", "CallerKind", "CallerId", "InputTokens", "OutputTokens"},
			[]any{fx.entID, at.Add(time.Duration(i) * time.Microsecond), uuid.NewString(), fx.scopeID, "m", "user", "u", p[0], p[1]}))
		want += cognition.Units(cognition.Usage{InputTokens: p[0], OutputTokens: p[1]})
	}
	if _, err := fx.sc.Apply(context.Background(), muts); err != nil {
		t.Fatalf("insert legacy token rows: %v", err)
	}
	rows, err := fx.memory.appdata.AgentStore.FormationTokenUsage(context.Background(), fx.entID, agentstore.TokenUsageQuery{
		Start: at.Add(-time.Hour), End: time.Now().Add(time.Minute), TimeZone: "UTC", GroupBy: agentstore.TokenUsageByScope, RowCap: 10,
	})
	if err != nil {
		t.Fatalf("FormationTokenUsage: %v", err)
	}
	if len(rows) != 1 || rows[0].Units != want {
		t.Fatalf("legacy token rows report %+v, want one bucket of %d units (cognition.Units summed per row)", rows, want)
	}

	// The ceiling's fallback: a legacy meter row counts as what a formation with no
	// reported tokens consumes.
	fx.insertMeterRows(t, 1, at)
	if got, floor := fx.meterUnits(t), cognition.Units(cognition.Usage{}); got != floor {
		t.Fatalf("a legacy meter row counts %d units, want cognition's floor %d", got, floor)
	}
}

// A replayed formation key reports the original formation's units and consumes
// none (add-formation-units, "A replay reports the original units and consumes
// none").
func TestReplayReportsOriginalUnits(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	req := fx.request()
	req.FormationKey = "fk-replay-units"
	blob, err := proto.Marshal(&agentpb.FormMemoryResponse{CandidateCap: 1, FormationUnits: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{
		spanner.Insert("AgentFormationKeys",
			[]string{"EnterpriseId", "AgentInstanceId", "FormationKey", "Fingerprint", "Receipt", "CreatedAt"},
			[]any{fx.entID, fx.scopeID, req.FormationKey, cognition.Fingerprint(req), blob, spanner.CommitTimestamp}),
	}); err != nil {
		t.Fatal(err)
	}
	receipt, err := fx.memory.FormMemory(fx.caller, req)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if receipt.GetFormationUnits() != 2 {
		t.Errorf("replayed receipt units = %d, want the original formation's 2", receipt.GetFormationUnits())
	}
	if n, u := fx.meterCount(t), fx.meterUnits(t); n != 0 || u != 0 {
		t.Errorf("a replay metered %d row(s), %d unit(s); want none", n, u)
	}
}
