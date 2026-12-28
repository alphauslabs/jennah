package entitlements

import "testing"

// The report-only switch is what makes it safe to ship a limit nothing was ever
// measured against, so both of its modes are pinned here — in-package, where the
// switch can be flipped directly instead of through an exported helper that
// production code would also be able to call.

// setEnforced flips one limit's mode for the duration of a test and restores it.
func setEnforced(t *testing.T, limit Limit, mode bool) {
	t.Helper()
	prev, listed := enforcing[limit]
	enforcing[limit] = mode
	t.Cleanup(func() {
		if listed {
			enforcing[limit] = prev
			return
		}
		delete(enforcing, limit)
	})
}

// A limit nobody chose to roll out gradually has no prior behavior to protect, so
// an unlisted limit enforces rather than silently admitting.
func TestEnforcedDefaultsToTrueForUnlistedLimit(t *testing.T) {
	if !Enforced(Limit("never-registered")) {
		t.Fatal("an unlisted limit should enforce, not silently admit")
	}
}

// TestEnforcementModesAreDeliberate pins every limit's mode. It duplicates the
// switch on purpose: a mode is a rollout decision, so changing one must fail here
// and force whoever changed it to update this expectation knowingly — with the
// justification in the commit — rather than flipping a limit as a side effect of
// unrelated work. This is the single place the intended state is declared; no other
// package asserts modes.
//
// Before flipping an entry to true, the rule is: measure first, and record the
// observed distribution (see the rollout notes in the change directory).
func TestEnforcementModesAreDeliberate(t *testing.T) {
	want := map[Limit]bool{
		// Never newly constraining: replaced an identical compile-time 200.
		LimitQueryResults: true,
		// Flipped 2026-07-28 on measured usage: busiest enterprise at 1 agent,
		// 1 active key, 2 seats, all against ceilings of 5.
		LimitAgents:  true,
		LimitAPIKeys: true,
		LimitSeats:   true,
		// gateway-in-trial: the pricing page's gateway count, a commercial limit.
		LimitGatewayTokens: true,
		// add-otlp-token-kind: separate ingest-only OTLP sink token allowance.
		LimitOTLPTokens: true,
		// enforce-gateway-event-limits: flipped 2026-12-20 after the v0.211.0
		// report-only soak verified EnterpriseGatewayEventCounts matched governed
		// ext_authz traffic (5 governed calls across AWS and GCP remote gateways),
		// excluded pre-governance 401 denials, fired no pause notices, and showed
		// no errors or latency regressions.
		LimitGatewayEvents: true,
		// The application-datastore limits (add-app-datastore) all ship report-only:
		// their tier values are placeholders standing in for a live-instance
		// measurement that has not been taken, so enforcing any of them would refuse a
		// tenant on the strength of a guess. Flip each on its own measured evidence.
		LimitDataQueryResults:  false,
		LimitDatasets:          false,
		LimitTablesPerDataset:  false,
		LimitColumnsPerTable:   false,
		LimitIndexesPerDataset: false,
		// The approval limits (add-human-approvals) ship report-only for the same
		// reason: brand-new surface, placeholder numbers, no observed usage.
		//
		// LimitApprovalNotifications should be the first of the two to flip. Its
		// prerequisite (counting approvals that require an authenticated decider,
		// which mint no token) was closed by add-free-tier's ApprovalSends.
		LimitPendingApprovals:      false,
		LimitApprovalNotifications: false,
		// The memory-scope limits (add-memory-scopes) ship report-only for the same
		// reason again: new surface, no observed usage.
		//
		// LimitScopesPerQuery is the one that must NOT be flipped on judgement alone.
		// It bounds exact-KNN scan work that scales with the scope count, and the
		// defensible number comes from measuring per-scope scan cost on the live
		// instance (task 10.4). Flipping it before that measurement would refuse a
		// request shape nobody has watched.
		//
		// LimitSubjectScopes flipped 2026-09-29 (add-free-tier task 4.3): the trial's
		// ceiling dropped to 25, and the prod directory showed one subject scope in
		// total (on a Pro enterprise) and none on any trial.
		LimitSubjectScopes:  true,
		LimitScopesPerQuery: false,
		// The memory-volume limits (add-scope-volume-bounds). Neither may enforce
		// while any scope is uncounted (`jennah scope-volume`), since an uncounted scope
		// contributes nothing to what either one measures. Each is flipped on its own
		// evidence, recorded in the enforcing map: the scan budget flipped 2026-09-29
		// on the re-measured cost model and a recorded distribution that it would
		// refuse nothing. The ceiling waits on working agents' volumes.
		LimitChunksPerScope:   false,
		LimitScanRowsPerQuery: true,
		// The formation limit flipped 2026-09-29 (add-free-tier task 5.5), with the
		// meter counting every formation that reaches the model. Evidence: one Pro
		// enterprise at 30 formations in two months against 1,000 a month, no trial
		// formations, and the benchmark enterprise outside every ceiling because its
		// in-process harnesses carry no entitlements state.
		LimitFormations: true,
		// The query admission limits (add-free-tier) ship report-only; Free enforces
		// them from introduction regardless.
		LimitQueriesPerDay: false,
		LimitQueryRate:     false,
		// The Free cost bounds (add-free-cost-bounds) ship report-only; Free enforces
		// them from introduction, and the trial's write limits wait on its own logs.
		LimitFormationOutputTokens: false,
		// Flipped by add-formation-units (design D6) with the trial and paid in-flight
		// limits, on a paid peak of 2 against a smallest limit of 8.
		LimitConcurrentFormations: true,
		LimitMemoryWritesPerDay:   false,
		LimitMemoryWriteRate:      false,
		LimitMemoryItemBytes:      false,
	}
	for lim, wantMode := range want {
		if got := Enforced(lim); got != wantMode {
			t.Errorf("limit %s enforced=%v, want %v — if this flip is intended, update this test and say why",
				lim, got, wantMode)
		}
	}
	// Every limit in the switch must be accounted for here, so adding a limit without
	// declaring its intended mode fails rather than passing silently.
	for lim := range enforcing {
		if _, listed := want[lim]; !listed {
			t.Errorf("limit %s has no declared expectation; add it to this test", lim)
		}
	}
}

func TestClampParam(t *testing.T) {
	setEnforced(t, LimitQueryResults, true)

	// Under or at the maximum: served as asked, either way.
	for _, requested := range []int64{1, 99, 100} {
		if got := ClampParam(LimitQueryResults, TierPro, requested, 100); got != requested {
			t.Errorf("requested %d (max 100) = %d, want it unchanged", requested, got)
		}
	}
	// Over the maximum: clamped to it.
	if got := ClampParam(LimitQueryResults, TierPro, 101, 100); got != 100 {
		t.Errorf("requested 101 (max 100) = %d, want 100", got)
	}
	// No bound declared: never clamped, whatever the request.
	for _, max := range []int64{Unlimited, 0} {
		if got := ClampParam(LimitQueryResults, TierPro, 1_000_000, max); got != 1_000_000 {
			t.Errorf("max %d should impose no bound, clamped to %d", max, got)
		}
	}
}

// Report-only serves the caller exactly what it asked for and records the
// would-be clamp; enforcing applies it. Same call, both modes.
func TestClampParamReportOnlyVersusEnforcing(t *testing.T) {
	setEnforced(t, LimitQueryResults, false)
	if got := ClampParam(LimitQueryResults, TierTrial, 120, 50); got != 120 {
		t.Errorf("report-only = %d, want the request unchanged (120)", got)
	}
	setEnforced(t, LimitQueryResults, true)
	if got := ClampParam(LimitQueryResults, TierTrial, 120, 50); got != 50 {
		t.Errorf("enforcing = %d, want the maximum (50)", got)
	}
}

func TestCeilingExceeded(t *testing.T) {
	setEnforced(t, LimitAgents, true)

	// Below the ceiling: the next create is allowed.
	for _, current := range []int64{0, 1, 4} {
		if CeilingExceeded(LimitAgents, TierPro, current, 5) {
			t.Errorf("current %d of 5 should still allow a create", current)
		}
	}
	// At or past it: refused.
	for _, current := range []int64{5, 6, 500} {
		if !CeilingExceeded(LimitAgents, TierPro, current, 5) {
			t.Errorf("current %d of 5 should be refused", current)
		}
	}
	// No ceiling declared: never refused.
	for _, max := range []int64{Unlimited, 0} {
		if CeilingExceeded(LimitAgents, TierPro, 1_000_000, max) {
			t.Errorf("max %d should impose no ceiling", max)
		}
	}
}

// Report-only admits the over-ceiling create and records the would-be refusal;
// enforcing refuses it.
func TestCeilingExceededReportOnlyVersusEnforcing(t *testing.T) {
	setEnforced(t, LimitAgents, false)
	if CeilingExceeded(LimitAgents, TierPro, 99, 5) {
		t.Error("report-only must admit the call")
	}
	setEnforced(t, LimitAgents, true)
	if !CeilingExceeded(LimitAgents, TierPro, 99, 5) {
		t.Error("enforcing must refuse the call")
	}
}

// Limits flip independently: switching one must not disturb any other. Asserted
// against each limit's own prior mode rather than against a hardcoded false, so this
// keeps holding as limits are flipped during rollout.
func TestLimitsFlipIndependently(t *testing.T) {
	all := []Limit{LimitQueryResults, LimitAgents, LimitAPIKeys, LimitSeats}
	for _, target := range all {
		t.Run(string(target), func(t *testing.T) {
			before := make(map[Limit]bool, len(all))
			for _, lim := range all {
				before[lim] = Enforced(lim)
			}
			// Flip the target to the opposite of whatever it is now.
			setEnforced(t, target, !before[target])
			if got := Enforced(target); got == before[target] {
				t.Fatalf("%s did not flip (still %v)", target, got)
			}
			for _, other := range all {
				if other == target {
					continue
				}
				if got := Enforced(other); got != before[other] {
					t.Errorf("flipping %s changed %s from %v to %v", target, other, before[other], got)
				}
			}
		})
	}
}

// A tier enforced from introduction (Free) enforces every limit whatever the
// switch says, and that changes the mode for no other tier (add-free-tier, design
// D2). Asserted with a limit that is report-only today.
func TestEnforcedFromIntroductionIsPerTier(t *testing.T) {
	setEnforced(t, LimitDatasets, false)
	if !EnforcedFor(LimitDatasets, TierFree) {
		t.Fatal("free must enforce a report-only limit")
	}
	for _, tier := range []Tier{TierTrial, TierPro, TierScale, TierTeam, TierEnterprise} {
		if EnforcedFor(LimitDatasets, tier) {
			t.Fatalf("%s must follow the report-only switch, not Free's override", tier)
		}
	}
	// Through the helpers: Free is refused, Pro over the same ceiling is admitted.
	if !CeilingExceeded(LimitDatasets, TierFree, 2, 2) {
		t.Fatal("free at its dataset ceiling must be refused by a report-only limit")
	}
	if CeilingExceeded(LimitDatasets, TierPro, 99, 25) {
		t.Fatal("pro over a report-only ceiling must be admitted (would-refuse)")
	}
	if !ParamExceeded(LimitScopesPerQuery, TierFree, 9, 8) {
		t.Fatal("free over a report-only parameter must be refused")
	}
	if got := ClampParam(LimitDataQueryResults, TierFree, 500, 200); got != 200 {
		t.Fatalf("free clamp under a report-only limit = %d, want 200", got)
	}
	// And an enforcing limit stays enforcing for everyone.
	setEnforced(t, LimitAgents, true)
	if !EnforcedFor(LimitAgents, TierPro) || !EnforcedFor(LimitAgents, TierFree) {
		t.Fatal("an enforcing limit must enforce on every tier")
	}
}
