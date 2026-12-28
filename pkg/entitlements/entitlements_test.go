package entitlements

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestStateActive(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		state State
		want  bool
	}{
		{"trial before deadline", State{Tier: TierTrial, TrialEndsAt: now.Add(time.Hour)}, true},
		// A lapsed trial transitions to Free, which is active (add-free-tier).
		{"trial exactly at deadline is free", State{Tier: TierTrial, TrialEndsAt: now}, true},
		{"trial after deadline is free", State{Tier: TierTrial, TrialEndsAt: now.Add(-time.Hour)}, true},
		{"free always active", State{Tier: TierFree, TrialEndsAt: now.Add(-time.Hour)}, true},
		{"trial zero deadline is fail-open", State{Tier: TierTrial}, true},
		{"paid tier always active", State{Tier: TierPro, TrialEndsAt: now.Add(-time.Hour)}, true},
		{"unknown non-trial tier active", State{Tier: Tier("mystery")}, true},
		// A terminal tier is unusable on the strength of its class alone: neither a
		// future deadline nor a zero one (the trial fail-open) rescues it.
		{"cancelled with future deadline", State{Tier: TierCancelled, TrialEndsAt: now.Add(time.Hour)}, false},
		{"cancelled with zero deadline", State{Tier: TierCancelled}, false},
		{"cancelled with past deadline", State{Tier: TierCancelled, TrialEndsAt: now.Add(-time.Hour)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.state.Active(now); got != tc.want {
				t.Fatalf("Active(%v) = %v, want %v", now, got, tc.want)
			}
		})
	}
}

// A time-bounded tier's deadline decides which tier the caller is treated as, not
// whether they are blocked (add-free-tier): before it the trial, at or after it the
// declared transition tier. A time-bounded tier that declares NO transition still
// lapses into inactivity with TRIAL_EXPIRED, which is the class's other half.
func TestTimeBoundedTransitionsAtItsDeadline(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		deadline time.Time
		want     Tier
	}{
		{"zero deadline stays trial (unknown is not lapsed)", time.Time{}, TierTrial},
		{"before the deadline", now.Add(time.Hour), TierTrial},
		{"at the deadline", now, TierFree},
		{"after the deadline", now.Add(-time.Hour), TierFree},
	}
	for _, tc := range cases {
		st := State{Tier: TierTrial, TrialEndsAt: tc.deadline}
		if got := st.EffectiveTier(now); got != tc.want {
			t.Errorf("%s: EffectiveTier = %q, want %q", tc.name, got, tc.want)
		}
		if !st.Active(now) {
			t.Errorf("%s: a trial is never blocked by its deadline", tc.name)
		}
	}

	// A synthetic time-bounded tier with no transition lapses as the trial used to.
	lapsing := Tier("lapsing")
	catalog[lapsing] = tierDef{lifecycle: LifecycleTimeBounded, ent: Entitlements{MaxQueryResults: 1}}
	defer delete(catalog, lapsing)
	st := State{Tier: lapsing, TrialEndsAt: now.Add(-time.Hour)}
	if st.Active(now) {
		t.Fatal("a lapsed time-bounded tier with no transition must be inactive")
	}
	if got := st.InactiveReason(); got != ReasonTrialExpired {
		t.Fatalf("InactiveReason = %q, want %q", got, ReasonTrialExpired)
	}
	if got := (State{Tier: TierCancelled}).InactiveReason(); got != ReasonSubscriptionCancelled {
		t.Fatalf("cancelled InactiveReason = %q, want %q", got, ReasonSubscriptionCancelled)
	}
}

// NewState resolves the transition once, at the current time: an expired trial's
// state carries Free as its Tier (so every reader uses the effective tier), Free's
// entitlements, and the recorded trial tier for display.
func TestNewStateResolvesAnExpiredTrialToFree(t *testing.T) {
	st, known := NewState(TierTrial, time.Now().Add(-time.Hour))
	if !known {
		t.Fatal("trial must be known")
	}
	if st.Tier != TierFree || st.Recorded != TierTrial || st.RecordedTier() != TierTrial {
		t.Fatalf("state = Tier %q Recorded %q, want free/trial", st.Tier, st.Recorded)
	}
	free, _ := For(TierFree)
	if st.Ent() != free {
		t.Fatal("an expired trial must be served Free's entitlements")
	}
	live, _ := NewState(TierTrial, time.Now().Add(time.Hour))
	if live.Tier != TierTrial || live.Recorded != "" || live.RecordedTier() != TierTrial {
		t.Fatalf("live trial = Tier %q Recorded %q, want trial with no recorded override", live.Tier, live.Recorded)
	}
}

// Adding a tier must not require editing Active(): a tier registered with each
// lifecycle class gets the right answer from the existing switch.
func TestAddingATierNeedsNoActiveChange(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		class Lifecycle
		want  bool
	}{
		{LifecycleActive, true},
		{LifecycleTerminal, false},
	}
	for _, tc := range cases {
		newTier := Tier("brand-new")
		catalog[newTier] = tierDef{lifecycle: tc.class, ent: Entitlements{MaxQueryResults: 1}}
		got := State{Tier: newTier}.Active(now)
		delete(catalog, newTier)
		if got != tc.want {
			t.Fatalf("new tier with class %v: Active = %v, want %v", tc.class, got, tc.want)
		}
	}
}

func TestContextRoundTrip(t *testing.T) {
	if _, ok := From(context.Background()); ok {
		t.Fatal("empty context should carry no state")
	}
	want := &State{Tier: TierTrial, TrialEndsAt: time.Unix(1000, 0)}
	got, ok := From(With(context.Background(), want))
	if !ok || got != want {
		t.Fatalf("From after With = (%v, %v), want (%v, true)", got, ok, want)
	}
}

func TestForKnownTiers(t *testing.T) {
	for _, tier := range []Tier{TierFree, TierTrial, TierPro, TierScale, TierTeam, TierEnterprise, TierCancelled} {
		ent, ok := For(tier)
		if !ok {
			t.Fatalf("For(%q) reported the tier as unknown", tier)
		}
		// A terminal tier is legitimately all-deny (its values are never read, since
		// no non-exempt handler runs for such a caller); every usable tier must grant
		// something.
		if classOf(tier) == LifecycleTerminal {
			continue
		}
		if ent == (Entitlements{}) {
			t.Fatalf("For(%q) resolved to the zero Entitlements", tier)
		}
	}
}

// An unknown tier must never be handed the zero Entitlements: it is reported as
// unknown and served the fallback tier's real, non-zero limits.
func TestForUnknownTierIsNonZeroAndReported(t *testing.T) {
	ent, ok := For(Tier("nope"))
	if ok {
		t.Fatal("For on an unknown tier reported it as known")
	}
	if ent == (Entitlements{}) {
		t.Fatal("unknown tier yielded the zero Entitlements")
	}
	if ent.MaxQueryResults <= 0 {
		t.Fatalf("unknown tier MaxQueryResults = %d, want > 0", ent.MaxQueryResults)
	}
	if want, _ := For(fallbackTier); ent != want {
		t.Fatalf("unknown tier = %+v, want the fallback tier's %+v", ent, want)
	}
}

// The D6/D8 interaction: TierCancelled denies everything, so it is the most
// restrictive tier in the catalog outright — but the unknown-tier fallback must
// skip it, or a merely misspelled tier string would produce a blocked account.
func TestUnknownTierNeverFallsBackToATerminalTier(t *testing.T) {
	// Precondition: cancelled really is the most restrictive tier overall, which is
	// what makes this interaction a live hazard rather than a hypothetical one.
	cancelled, _ := For(TierCancelled)
	if cancelled.MaxAgents != 0 || cancelled.MaxQueryResults != 0 || cancelled.CustomRoles {
		t.Fatalf("TierCancelled is expected to deny everything, got %+v", cancelled)
	}

	if classOf(fallbackTier) == LifecycleTerminal {
		t.Fatalf("fallbackTier %q is terminal", fallbackTier)
	}
	ent, _ := For(Tier("typo-tier"))
	if ent == cancelled {
		t.Fatal("unknown tier fell back to the terminal tier's entitlements")
	}
	// And the caller is not blocked, which is the outcome the rule protects.
	if !(State{Tier: Tier("typo-tier")}).Active(time.Now()) {
		t.Fatal("unknown tier produced a blocked account")
	}
}

// fallbackTier must actually be the most restrictive non-terminal tier, so a new
// tier cheaper than Free cannot quietly invalidate the comment on the constant.
func TestFallbackTierIsMostRestrictive(t *testing.T) {
	fb := catalog[fallbackTier].ent
	// atMost compares a ceiling where Unlimited (-1) means +infinity.
	atMost := func(a, b int64) bool {
		switch {
		case a == Unlimited:
			return b == Unlimited
		case b == Unlimited:
			return true
		default:
			return a <= b
		}
	}
	for tier, def := range catalog {
		if tier == fallbackTier || def.lifecycle == LifecycleTerminal {
			continue
		}
		e := def.ent
		for _, c := range []struct {
			field string
			ok    bool
		}{
			{"MaxQueryResults", atMost(fb.MaxQueryResults, e.MaxQueryResults)},
			{"MaxDataQueryResults", atMost(fb.MaxDataQueryResults, e.MaxDataQueryResults)},
			{"MaxAgents", atMost(fb.MaxAgents, e.MaxAgents)},
			{"MaxAPIKeys", atMost(fb.MaxAPIKeys, e.MaxAPIKeys)},
			{"MaxSeats", atMost(fb.MaxSeats, e.MaxSeats)},
			{"MaxGatewayTokens", atMost(fb.MaxGatewayTokens, e.MaxGatewayTokens)},
			{"MaxOTLPTokens", atMost(fb.MaxOTLPTokens, e.MaxOTLPTokens)},
			{"MaxGatewayEventsPerMonth", atMost(fb.MaxGatewayEventsPerMonth, e.MaxGatewayEventsPerMonth)},
			{"MaxDatasets", atMost(fb.MaxDatasets, e.MaxDatasets)},
			{"MaxTablesPerDataset", atMost(fb.MaxTablesPerDataset, e.MaxTablesPerDataset)},
			{"MaxColumnsPerTable", atMost(fb.MaxColumnsPerTable, e.MaxColumnsPerTable)},
			{"MaxIndexesPerDataset", atMost(fb.MaxIndexesPerDataset, e.MaxIndexesPerDataset)},
			{"MaxSubjectScopes", atMost(fb.MaxSubjectScopes, e.MaxSubjectScopes)},
			{"MaxScanRowsPerQuery", atMost(fb.MaxScanRowsPerQuery, e.MaxScanRowsPerQuery)},
			{"MaxChunksPerScope", atMost(fb.MaxChunksPerScope, e.MaxChunksPerScope)},
			{"MaxFormationUnits", atMost(fb.MaxFormationUnits, e.MaxFormationUnits)},
			{"MaxFormationInputTokens", atMost(fb.MaxFormationInputTokens, e.MaxFormationInputTokens)},
			{"MaxQueriesPerDay", atMost(fb.MaxQueriesPerDay, e.MaxQueriesPerDay)},
			{"FormationMaxOutputTokens", atMost(fb.FormationMaxOutputTokens, e.FormationMaxOutputTokens)},
			{"MaxFormationOutputTokens", atMost(fb.MaxFormationOutputTokens, e.MaxFormationOutputTokens)},
			{"MaxConcurrentFormations", atMost(fb.MaxConcurrentFormations, e.MaxConcurrentFormations)},
			{"MaxMemoryWritesPerDay", atMost(fb.MaxMemoryWritesPerDay, e.MaxMemoryWritesPerDay)},
			{"MemoryWriteRatePerSecond", atMost(fb.MemoryWriteRatePerSecond, e.MemoryWriteRatePerSecond)},
			{"MaxMemoryItemBytes", atMost(fb.MaxMemoryItemBytes, e.MaxMemoryItemBytes)},
			{"MaxLogStepBytes", atMost(fb.MaxLogStepBytes, e.MaxLogStepBytes)},
			{"MaxPendingApprovals", atMost(fb.MaxPendingApprovals, e.MaxPendingApprovals)},
			{"MaxApprovalNotificationsPerMonth", atMost(fb.MaxApprovalNotificationsPerMonth, e.MaxApprovalNotificationsPerMonth)},
			// A capability the fallback grants must be granted by every tier above it,
			// or the "most restrictive" claim fails on the capability group.
			{"CustomRoles", !fb.CustomRoles || e.CustomRoles},
			{"ExternalApprovers", !fb.ExternalApprovers || e.ExternalApprovers},
			{"Datasets", !fb.Datasets || e.Datasets},
			{"FormationThinkingRegionDefault", !fb.FormationThinkingRegionDefault || e.FormationThinkingRegionDefault},
		} {
			if !c.ok {
				t.Fatalf("fallback tier %q is less restrictive than %q on %s", fallbackTier, tier, c.field)
			}
		}
	}
}

// Every catalog entry must declare a lifecycle class; the zero value is a bug,
// not a default.
func TestEveryTierDeclaresALifecycle(t *testing.T) {
	for tier, def := range catalog {
		if def.lifecycle == lifecycleUnset {
			t.Fatalf("tier %q declares no lifecycle class", tier)
		}
	}
}

// Enabling the catalog must alter no existing caller. The invariant that actually
// guarantees that is per-limit, not per-field: every ENFORCED limit must equal what
// was in effect before this change, while a report-only limit may already carry the
// value it will enforce later, because report-only evaluates and records without
// applying.
//
// Asserting "no field changed" instead would be a proxy for the real rule, and a
// misleading one — it would forbid declaring a tier's ceilings ahead of the flip,
// which is exactly how trial and base are kept in step.
func TestTrialPreservesPriorBehaviorForEnforcedLimits(t *testing.T) {
	got, ok := For(TierTrial)
	if !ok {
		t.Fatal("trial must be a defined tier")
	}

	// Enforced today: the query-result clamp (the builders capped every query at
	// 200) and the custom-roles capability (callable by everyone before gating).
	if !Enforced(LimitQueryResults) {
		t.Error("the query-result clamp is expected to be enforced; if that changed, this test must too")
	}
	if got.MaxQueryResults != 200 {
		t.Errorf("trial MaxQueryResults = %d, want the pre-change literal 200", got.MaxQueryResults)
	}
	if !got.CustomRoles {
		t.Error("trial must grant CustomRoles; every tier could manage custom roles before gating")
	}

	// The counted ceilings are NOT asserted here. Nothing constrained them before this
	// change, so their prior "value" was unlimited and there is nothing for trial to
	// preserve; whether each one is enforcing yet is a rollout decision owned by
	// TestEnforcementModesAreDeliberate, not a behavior-preservation question.
}

// Free is the floor, fallback and permanent tier of the catalog (add-free-tier,
// design D5). Its numbers are the product and it enforces from introduction, so
// each one is pinned here: a change must be a deliberate edit to this test.
func TestFreeTierGrants(t *testing.T) {
	if fallbackTier != TierFree {
		t.Fatalf("fallbackTier = %q, want free", fallbackTier)
	}
	def, ok := catalog[TierFree]
	if !ok {
		t.Fatal("free must be a defined tier")
	}
	if def.lifecycle != LifecycleActive {
		t.Fatalf("free lifecycle = %v, want active (it has no deadline)", def.lifecycle)
	}
	if !def.enforcedFromIntroduction {
		t.Fatal("free must be enforced from introduction")
	}
	e := def.ent
	for _, c := range []struct {
		field     string
		got, want int64
	}{
		{"MaxFormationUnits", e.MaxFormationUnits, 10},
		{"MaxFormationInputTokens", e.MaxFormationInputTokens, 8192},
		{"MaxAgents", e.MaxAgents, 5},
		{"MaxSubjectScopes", e.MaxSubjectScopes, 5},
		{"MaxAPIKeys", e.MaxAPIKeys, 5},
		{"MaxSeats", e.MaxSeats, 5},
		{"MaxGatewayTokens", e.MaxGatewayTokens, 2},
		{"MaxOTLPTokens", e.MaxOTLPTokens, 5},
		{"MaxGatewayEventsPerMonth", e.MaxGatewayEventsPerMonth, 500000},
		{"MaxChunksPerScope", e.MaxChunksPerScope, 25000},
		{"MaxScanRowsPerQuery", e.MaxScanRowsPerQuery, 25000},
		{"MaxScopesPerQuery", e.MaxScopesPerQuery, 8},
		{"MaxQueryResults", e.MaxQueryResults, 200},
		{"MaxDataQueryResults", e.MaxDataQueryResults, 200},
		{"MaxQueriesPerDay", e.MaxQueriesPerDay, 1000},
		{"QueryRatePerSecond", e.QueryRatePerSecond, 5},
		{"QueryBurst", e.QueryBurst, 20},
		{"MaxPendingApprovals", e.MaxPendingApprovals, 10},
		{"MaxApprovalNotificationsPerMonth", e.MaxApprovalNotificationsPerMonth, 50},
		// add-free-cost-bounds, design D5.
		{"FormationMaxOutputTokens", e.FormationMaxOutputTokens, 32768},
		{"MaxFormationOutputTokens", e.MaxFormationOutputTokens, 50000},
		{"MaxConcurrentFormations", e.MaxConcurrentFormations, 1},
		{"MaxMemoryWritesPerDay", e.MaxMemoryWritesPerDay, 1000},
		{"MemoryWriteRatePerSecond", e.MemoryWriteRatePerSecond, 2},
		{"MemoryWriteBurst", e.MemoryWriteBurst, 10},
		{"MaxMemoryItemBytes", e.MaxMemoryItemBytes, 8192},
		{"MaxLogStepBytes", e.MaxLogStepBytes, 32768},
	} {
		if c.got != c.want {
			t.Errorf("free %s = %d, want %d", c.field, c.got, c.want)
		}
	}
	if e.FormationWindow != WindowDay {
		t.Errorf("free FormationWindow = %v, want WindowDay", e.FormationWindow)
	}
	if e.ExternalApprovers || e.Datasets || e.FormationThinkingRegionDefault {
		t.Errorf("free grants ExternalApprovers=%v Datasets=%v FormationThinkingRegionDefault=%v, want all false",
			e.ExternalApprovers, e.Datasets, e.FormationThinkingRegionDefault)
	}
	if !e.CustomRoles {
		t.Error("free must grant CustomRoles")
	}
}

// A stored "base" (retired with add-free-tier) is an unknown tier: reported as
// such and served Free, never a blocked account.
func TestRetiredBaseResolvesToFree(t *testing.T) {
	ent, ok := For(Tier("base"))
	if ok {
		t.Fatal(`For("base") reported base as known; it was retired`)
	}
	if free, _ := For(TierFree); ent != free {
		t.Fatal(`For("base") must return Free's entitlements`)
	}
	if !(State{Tier: Tier("base")}).Active(time.Now()) {
		t.Fatal(`a stored "base" must stay usable`)
	}
}

// The trial is an evaluation of Pro: its cost-bearing allowances are Pro's, so an
// evaluator sees the product they would buy (add-free-tier, design D5). Its
// guardrail fields are deliberately NOT compared: they stay bounded, because what
// a trial holds is what it carries into Free.
func TestTrialGrantsProAllowances(t *testing.T) {
	trial, _ := For(TierTrial)
	pro, _ := For(TierPro)
	for _, c := range []struct {
		field     string
		got, want int64
	}{
		{"MaxFormationUnits", trial.MaxFormationUnits, pro.MaxFormationUnits},
		{"MaxFormationInputTokens", trial.MaxFormationInputTokens, pro.MaxFormationInputTokens},
		{"MaxConcurrentFormations", trial.MaxConcurrentFormations, pro.MaxConcurrentFormations},
		{"MaxScanRowsPerQuery", trial.MaxScanRowsPerQuery, pro.MaxScanRowsPerQuery},
		{"MaxChunksPerScope", trial.MaxChunksPerScope, pro.MaxChunksPerScope},
		// gateway-in-trial, design D1: the trial evaluates Pro's gateway.
		{"MaxGatewayTokens", trial.MaxGatewayTokens, pro.MaxGatewayTokens},
		// add-otlp-token-kind: the trial evaluates Pro's OTLP sink allowance.
		{"MaxOTLPTokens", trial.MaxOTLPTokens, pro.MaxOTLPTokens},
		// enforce-gateway-event-limits: the trial evaluates Pro's event allowance.
		{"MaxGatewayEventsPerMonth", trial.MaxGatewayEventsPerMonth, pro.MaxGatewayEventsPerMonth},
	} {
		if c.got != c.want {
			t.Errorf("trial %s = %d, Pro grants %d", c.field, c.got, c.want)
		}
	}
	if trial.FormationThinkingRegionDefault != pro.FormationThinkingRegionDefault {
		t.Error("trial must form at Pro's thinking level")
	}
	if trial.FormationWindow != WindowTrial {
		t.Errorf("trial FormationWindow = %v, want WindowTrial (granted once, not per month)", trial.FormationWindow)
	}
	if trial.MaxSubjectScopes != 25 || trial.MaxAgents != 25 {
		t.Errorf("trial scopes = %d agents / %d subjects, want 25 / 25 (design D6c)", trial.MaxAgents, trial.MaxSubjectScopes)
	}
	if !trial.Datasets {
		t.Error("trial must grant the datastore")
	}
	if trial.GatewayGovernance != pro.GatewayGovernance {
		t.Error("trial must grant the gateway as Pro does")
	}
}

// Every transition tier must be usable, so no deadline can move an account onto a
// tier that blocks it; trial must transition to Free.
func TestTransitionTiersAreActive(t *testing.T) {
	if got := catalog[TierTrial].transitionTo; got != TierFree {
		t.Fatalf("trial transitionTo = %q, want free", got)
	}
	if err := checkTransitions(); err != nil {
		t.Fatal(err)
	}
	// The check itself must catch a bad target.
	def := catalog[TierTrial]
	def.transitionTo = TierCancelled
	catalog[TierTrial] = def
	defer func() { def.transitionTo = TierFree; catalog[TierTrial] = def }()
	if err := checkTransitions(); err == nil {
		t.Fatal("a transition to a terminal tier must be rejected")
	}
}

// checkTransitions is the catalog rule TestTransitionTiersAreActive pins: every
// declared transition targets a known, active-class tier.
func checkTransitions() error {
	for tier, def := range catalog {
		if def.transitionTo == "" {
			continue
		}
		target, ok := catalog[def.transitionTo]
		if !ok || target.lifecycle != LifecycleActive {
			return fmt.Errorf("tier %q transitions to %q, which is not a known active tier", tier, def.transitionTo)
		}
	}
	return nil
}

// Every tier with a finite formation ceiling declares the window it is counted
// over; the zero value would silently count everything retained.
func TestFormationWindowDeclared(t *testing.T) {
	for tier, def := range catalog {
		if def.lifecycle == LifecycleTerminal || def.ent.MaxFormationUnits == Unlimited {
			continue
		}
		if def.ent.FormationWindow == windowUnset {
			t.Errorf("tier %q has MaxFormationUnits %d but no FormationWindow", tier, def.ent.MaxFormationUnits)
		}
	}
	now := time.Date(2026, 9, 29, 15, 4, 5, 0, time.UTC)
	if got := WindowDay.Since(now); !got.Equal(time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("WindowDay.Since = %v", got)
	}
	if got := WindowMonth.Since(now); !got.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("WindowMonth.Since = %v", got)
	}
	if got := WindowTrial.Since(now); !got.IsZero() {
		t.Errorf("WindowTrial.Since = %v, want the zero time", got)
	}
}

// Terminal tiers are not something anyone buys, but stay assignable by the
// tier-change path (that is how a cancellation lands). Free is not bought either:
// a trial reaches it by transition. And "base" is retired.
func TestPurchasableTiersExcludeTerminalFreeAndBase(t *testing.T) {
	for _, tier := range PurchasableTiers() {
		if classOf(tier) == LifecycleTerminal || tier == TierFree || tier == Tier("base") {
			t.Fatalf("tier %q offered as purchasable", tier)
		}
	}
	// Every other catalog tier is offered: the list is not silently short.
	if got, want := len(PurchasableTiers()), len(catalog)-2; got != want {
		t.Fatalf("PurchasableTiers returned %d tiers, want %d (all but cancelled and free)", got, want)
	}
}

// The catalog is a ladder: a customer paying for a higher tier must never receive
// a lower ceiling than one paying less. Nothing enforced that until this test.
//
// It was written after `scale` was added at 500 agents while `team` still sat at
// 100 — a $999 tier with a fifth of the agents of a $299 one. Every existing test
// passed, because they compare each tier against the FALLBACK rather than against
// the tier below it. An inversion between two paid tiers is invisible to that.
//
// Non-decreasing rather than strictly increasing: trial and Pro deliberately tie
// on the cost-bearing allowances, and two adjacent tiers may legitimately share a
// ceiling and differentiate on something else.
func TestTierLadderIsMonotonic(t *testing.T) {
	limits := []struct {
		name string
		of   func(Entitlements) int64
	}{
		{"MaxAgents", func(e Entitlements) int64 { return e.MaxAgents }},
		{"MaxAPIKeys", func(e Entitlements) int64 { return e.MaxAPIKeys }},
		{"MaxSeats", func(e Entitlements) int64 { return e.MaxSeats }},
		{"MaxGatewayTokens", func(e Entitlements) int64 { return e.MaxGatewayTokens }},
		{"MaxOTLPTokens", func(e Entitlements) int64 { return e.MaxOTLPTokens }},
		{"MaxGatewayEventsPerMonth", func(e Entitlements) int64 { return e.MaxGatewayEventsPerMonth }},
		{"MaxQueryResults", func(e Entitlements) int64 { return e.MaxQueryResults }},
		{"MaxDataQueryResults", func(e Entitlements) int64 { return e.MaxDataQueryResults }},
		{"MaxDatasets", func(e Entitlements) int64 { return e.MaxDatasets }},
		{"MaxTablesPerDataset", func(e Entitlements) int64 { return e.MaxTablesPerDataset }},
		{"MaxColumnsPerTable", func(e Entitlements) int64 { return e.MaxColumnsPerTable }},
		{"MaxIndexesPerDataset", func(e Entitlements) int64 { return e.MaxIndexesPerDataset }},
		{"MaxScanRowsPerQuery", func(e Entitlements) int64 { return e.MaxScanRowsPerQuery }},
		{"MaxChunksPerScope", func(e Entitlements) int64 { return e.MaxChunksPerScope }},
		{"MaxSubjectScopes", func(e Entitlements) int64 { return e.MaxSubjectScopes }},
		{"MaxFormationUnits", func(e Entitlements) int64 { return e.MaxFormationUnits }},
		{"MaxFormationInputTokens", func(e Entitlements) int64 { return e.MaxFormationInputTokens }},
		{"MaxQueriesPerDay", func(e Entitlements) int64 { return e.MaxQueriesPerDay }},
		{"QueryRatePerSecond", func(e Entitlements) int64 { return e.QueryRatePerSecond }},
		{"FormationMaxOutputTokens", func(e Entitlements) int64 { return e.FormationMaxOutputTokens }},
		{"MaxFormationOutputTokens", func(e Entitlements) int64 { return e.MaxFormationOutputTokens }},
		{"MaxConcurrentFormations", func(e Entitlements) int64 { return e.MaxConcurrentFormations }},
		{"MaxMemoryWritesPerDay", func(e Entitlements) int64 { return e.MaxMemoryWritesPerDay }},
		{"MemoryWriteRatePerSecond", func(e Entitlements) int64 { return e.MemoryWriteRatePerSecond }},
		{"MaxMemoryItemBytes", func(e Entitlements) int64 { return e.MaxMemoryItemBytes }},
		{"MaxLogStepBytes", func(e Entitlements) int64 { return e.MaxLogStepBytes }},
	}
	// Unlimited is a sentinel (-1) that must sort ABOVE every finite bound, not below.
	rank := func(v int64) int64 {
		if v == Unlimited {
			return int64(^uint64(0) >> 1)
		}
		return v
	}

	ladder := PurchasableTiers() // cheapest first, terminal tiers excluded
	if len(ladder) < 2 {
		t.Fatal("fewer than two purchasable tiers; the ladder guarantee would be vacuous")
	}
	for i := 1; i < len(ladder); i++ {
		lower, upper := ladder[i-1], ladder[i]
		le, _ := For(lower)
		ue, _ := For(upper)
		for _, lim := range limits {
			l, u := rank(lim.of(le)), rank(lim.of(ue))
			if u < l {
				t.Errorf("%s inverts between %q and %q: %d then %d — a customer paying more receives less",
					lim.name, lower, upper, lim.of(le), lim.of(ue))
			}
		}
	}
	t.Logf("ladder verified across %d purchasable tiers: %v", len(ladder), ladder)
}

// The per-scope volume ceiling must not sit above the scan budget on any tier
// (add-scope-volume-bounds task 4.4). The budget never refuses a query naming one
// scope, so the ceiling is what bounds a single-scope scan; at or below the budget,
// a single-scope query costs no more than the budget allows a multi-scope one.
func TestChunkCeilingNotAboveScanBudget(t *testing.T) {
	for tier := range catalog {
		e, ok := For(tier)
		if !ok {
			t.Fatalf("For(%q) found no entitlements for a catalog tier", tier)
		}
		if e.MaxScanRowsPerQuery == Unlimited {
			continue
		}
		if e.MaxChunksPerScope == Unlimited || e.MaxChunksPerScope > e.MaxScanRowsPerQuery {
			t.Errorf("tier %q: MaxChunksPerScope %d is above MaxScanRowsPerQuery %d; a scope could grow past what one query may scan",
				tier, e.MaxChunksPerScope, e.MaxScanRowsPerQuery)
		}
	}
}

// TestOverageUnitBandMatchesFees pins each tier's overage unit band to its fee
// divided by the overage unit price, rounded down (add-marketplace-overage-
// metering, design D2). The prices live in the AWS Marketplace listing, not in
// code; they are written here only to record the arithmetic, so a price change
// that forgets the band fails this test rather than silently billing a band worth
// some other number of months.
func TestOverageUnitBandMatchesFees(t *testing.T) {
	const unitCents = 30    // $0.30 per formation unit of overage
	fees := map[Tier]int64{ // monthly fee, in cents
		TierPro:   14900,
		TierScale: 44900,
		TierTeam:  149900,
	}
	for tier := range catalog {
		e, _ := For(tier)
		fee, billable := fees[tier]
		want := int64(0)
		if billable {
			want = fee / unitCents
		}
		if e.OverageUnitBand != want {
			t.Errorf("tier %q: OverageUnitBand = %d, want %d", tier, e.OverageUnitBand, want)
		}
	}
}

// The spec's numbers: allowances from the 2027 sheet, the default 0x band on each
// tier, explicit 2x bands, a multiple that keeps its meaning across a tier change,
// and zero.
func TestOverageBand(t *testing.T) {
	pro, _ := For(TierPro)
	scale, _ := For(TierScale)
	team, _ := For(TierTeam)
	for _, c := range []struct {
		name      string
		got, want int64
	}{
		{"Pro allowance", pro.MaxFormationUnits, 550},
		{"Scale allowance", scale.MaxFormationUnits, 1800},
		{"Team allowance", team.MaxFormationUnits, 6500},
		{"Pro default band", pro.OverageBand(DefaultOverageMultipleHalves), 0},
		{"Scale default band", scale.OverageBand(DefaultOverageMultipleHalves), 0},
		{"Team default band", team.OverageBand(DefaultOverageMultipleHalves), 0},
		{"Pro default ceiling", pro.MaxFormationUnits + pro.OverageBand(DefaultOverageMultipleHalves), 550},
		{"Pro 2x band", pro.OverageBand(4), 992},
		{"Scale 2x band", scale.OverageBand(4), 2992},
		{"Team 2x band", team.OverageBand(4), 9992},
		{"Pro 2x hard ceiling", pro.MaxFormationUnits + pro.OverageBand(4), 1542},
		{"a 3x multiple on Scale", scale.OverageBand(6), 4488},
		{"a zero multiple", pro.OverageBand(0), 0},
		{"the 10x maximum on Pro", pro.OverageBand(MaxOverageMultipleHalves), 4960},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	for _, tier := range []Tier{TierFree, TierTrial, TierEnterprise, TierCancelled} {
		if e, _ := For(tier); e.OverageBand(4) != 0 {
			t.Errorf("tier %q has an overage band; only Pro, Scale and Team offer overage", tier)
		}
	}
}

// TestByoFormationModelPaidTiersOnly: the paid tiers grant a BYO formation model,
// and the trial and Free do not (add-byo-formation-model, design D10).
func TestByoFormationModelPaidTiersOnly(t *testing.T) {
	for tier, want := range map[Tier]bool{
		TierPro: true, TierScale: true, TierTeam: true, TierEnterprise: true,
		TierTrial: false, TierFree: false, TierCancelled: false,
	} {
		e, _ := For(tier)
		if e.ByoFormationModel != want {
			t.Errorf("%s grants ByoFormationModel=%v, want %v", tier, e.ByoFormationModel, want)
		}
	}
}

// TestGatewayGovernanceTrialAndPaidTiers: the trial and the paid tiers grant
// gateway governance, and Free and Cancelled do not (gateway-in-trial, design D1).
func TestGatewayGovernanceTrialAndPaidTiers(t *testing.T) {
	for tier, want := range map[Tier]bool{
		TierTrial: true, TierPro: true, TierScale: true, TierTeam: true, TierEnterprise: true,
		TierFree: false, TierCancelled: false,
	} {
		e, _ := For(tier)
		if e.GatewayGovernance != want {
			t.Errorf("%s grants GatewayGovernance=%v, want %v", tier, e.GatewayGovernance, want)
		}
	}
}

// TestGatewayTokenLimits pins the per-plan gateway counts the pricing page sells
// (gateway-in-trial, design D4).
func TestGatewayTokenLimits(t *testing.T) {
	for tier, want := range map[Tier]int64{
		TierTrial: 2, TierPro: 2, TierScale: 6, TierTeam: 20, TierEnterprise: 100,
	} {
		if e, _ := For(tier); e.MaxGatewayTokens != want {
			t.Errorf("%s MaxGatewayTokens = %d, want %d", tier, e.MaxGatewayTokens, want)
		}
	}
	for tier, want := range map[Tier]int64{
		TierFree: 5, TierTrial: 5, TierPro: 5, TierScale: 15, TierTeam: 50, TierEnterprise: 200,
	} {
		if e, _ := For(tier); e.MaxOTLPTokens != want {
			t.Errorf("%s MaxOTLPTokens = %d, want %d", tier, e.MaxOTLPTokens, want)
		}
	}
}

// TestGatewayEventLimits pins the per-plan monthly governed event allowances
// (enforce-gateway-event-limits).
func TestGatewayEventLimits(t *testing.T) {
	for tier, want := range map[Tier]int64{
		TierFree: 500000, TierTrial: 500000, TierPro: 500000,
		TierScale: 2500000, TierTeam: 10000000, TierEnterprise: Unlimited,
	} {
		if e, _ := For(tier); e.MaxGatewayEventsPerMonth != want {
			t.Errorf("%s MaxGatewayEventsPerMonth = %d, want %d", tier, e.MaxGatewayEventsPerMonth, want)
		}
	}
}
