package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ceilingCase describes one counted ceiling: which limit it is and how to read its
// maximum off the resolved entitlements. All three share checkCeiling, so testing
// them as a table is what proves each is wired to the right field rather than
// accidentally to the same one.
var ceilingCases = []struct {
	name  string
	lim   entitlements.Limit
	maxOf func(entitlements.Entitlements) int64
}{
	{"agents", entitlements.LimitAgents, func(e entitlements.Entitlements) int64 { return e.MaxAgents }},
	{"api keys", entitlements.LimitAPIKeys, func(e entitlements.Entitlements) int64 { return e.MaxAPIKeys }},
	{"seats", entitlements.LimitSeats, func(e entitlements.Entitlements) int64 { return e.MaxSeats }},
}

// trialTierCtx returns a context carrying the entitlement state the interceptor
// would inject for a trial caller (no deadline, so it stays trial), resolved from
// the real catalog, so these tests exercise the ceilings an actual plan declares,
// not invented numbers. It stood in for the retired base tier, which granted the
// same guardrail values.
func trialTierCtx(t *testing.T) context.Context {
	t.Helper()
	st, known := entitlements.NewState(entitlements.TierTrial, time.Time{})
	if !known {
		t.Fatalf("tier %q must be defined in the catalog", entitlements.TierTrial)
	}
	return entitlements.With(context.Background(), &st)
}

// setCeilingEnforced drives the report-only seam for the duration of a test. It
// swaps this package's decision function rather than the entitlements package's
// global switch, so the two modes are reachable without an exported setter that
// production code could also call.
func setCeilingEnforced(t *testing.T, enforced bool) {
	t.Helper()
	prev := ceilingExceeded
	ceilingExceeded = func(_ entitlements.Limit, _ entitlements.Tier, current, max int64) bool {
		return enforced && current >= max
	}
	t.Cleanup(func() { ceilingExceeded = prev })
}

func countStub(n int64) func(context.Context) (int64, error) {
	return func(context.Context) (int64, error) { return n, nil }
}

// Under the ceiling the create proceeds; at or past it the create is refused with
// ResourceExhausted once the limit is enforcing.
func TestCheckCeilingEnforcing(t *testing.T) {
	setCeilingEnforced(t, true)
	ctx := trialTierCtx(t)
	ent, _ := entitlements.For(entitlements.TierTrial)

	for _, tc := range ceilingCases {
		t.Run(tc.name, func(t *testing.T) {
			max := tc.maxOf(ent)
			if max <= 0 {
				t.Fatalf("the base tier declares no %s ceiling (%d); this test needs a finite one", tc.name, max)
			}
			// One slot free: the create is allowed.
			if err := checkCeiling(ctx, tc.lim, tc.maxOf, countStub(max-1), tc.name); err != nil {
				t.Fatalf("under the ceiling should be admitted, got %v", err)
			}
			// Full, and past full: refused.
			for _, current := range []int64{max, max + 1, max + 100} {
				err := checkCeiling(ctx, tc.lim, tc.maxOf, countStub(current), tc.name)
				if got := status.Code(err); got != codes.ResourceExhausted {
					t.Fatalf("count %d of %d: want ResourceExhausted, got %v (err=%v)", current, max, got, err)
				}
			}
		})
	}
}

// While a limit is report-only the same over-ceiling create is admitted: the
// would-be refusal is recorded, not applied. This is the property that makes it safe
// to ship a ceiling nothing was ever measured against.
func TestCheckCeilingReportOnlyAdmits(t *testing.T) {
	setCeilingEnforced(t, false)
	ctx := trialTierCtx(t)
	ent, _ := entitlements.For(entitlements.TierTrial)

	for _, tc := range ceilingCases {
		t.Run(tc.name, func(t *testing.T) {
			max := tc.maxOf(ent)
			for _, current := range []int64{max, max + 1, max + 1000} {
				if err := checkCeiling(ctx, tc.lim, tc.maxOf, countStub(current), tc.name); err != nil {
					t.Fatalf("report-only must admit (count=%d of %d), got %v", current, max, err)
				}
			}
		})
	}
}

// Note: which limits are enforcing is asserted once, in
// entitlements.TestEnforcementModesAreDeliberate. Duplicating that expectation here
// would mean two places to update per flip, and the second one would be the one
// someone forgets. What this package owns is the behavior on either side of the
// switch, which the two tests above cover via the local seam.

// An unlimited ceiling takes no count at all — an enterprise-tier caller must not
// pay for a read that cannot change the answer.
func TestCheckCeilingUnlimitedTakesNoCount(t *testing.T) {
	setCeilingEnforced(t, true)
	maxOf := func(e entitlements.Entitlements) int64 { return e.MaxAgents }

	// The enterprise tier declares no agent ceiling, so the count must not be taken.
	st, _ := entitlements.NewState(entitlements.TierEnterprise, time.Time{})
	if maxOf(st.Ent()) != entitlements.Unlimited {
		t.Fatalf("this test needs a tier with an unlimited agent ceiling; enterprise declares %d", maxOf(st.Ent()))
	}
	ctx := entitlements.With(context.Background(), &st)

	called := false
	count := func(context.Context) (int64, error) { called = true; return 99, nil }
	if err := checkCeiling(ctx, entitlements.LimitAgents, maxOf, count, "agents"); err != nil {
		t.Fatalf("an unlimited ceiling should refuse nothing, got %v", err)
	}
	if called {
		t.Fatal("took a count it did not need")
	}
}

// The two fail-open paths: no caller state to limit, and a count that failed.
// Refusing a legitimate create because a count read failed would be worse than
// admitting one object over a soft ceiling.
func TestCheckCeilingFailsOpen(t *testing.T) {
	setCeilingEnforced(t, true)
	maxOf := func(e entitlements.Entitlements) int64 { return e.MaxAgents }

	// No entitlement state on the context (auth disabled, or an internal caller).
	if err := checkCeiling(context.Background(), entitlements.LimitAgents, maxOf, countStub(999), "agents"); err != nil {
		t.Fatalf("no caller state should impose no ceiling, got %v", err)
	}

	// Count failure.
	failing := func(context.Context) (int64, error) { return 0, errors.New("spanner unavailable") }
	if err := checkCeiling(trialTierCtx(t), entitlements.LimitAgents, maxOf, failing, "agents"); err != nil {
		t.Fatalf("a failed count should admit the call, got %v", err)
	}
}

// A windowed ceiling (formations, approval notifications) counts events, so its
// refusal says the allowance resets and never asks the caller to remove anything;
// an object ceiling (agents, keys) keeps "remove one first".
func TestCeilingRefusalWordingByKind(t *testing.T) {
	msg := func(err error) string { return status.Convert(err).Message() }
	formations := msg(ceilingRefusal(entitlements.LimitFormations, 10, "memory formation units today (resets at the next UTC midnight)", 10, 0))
	if want := "Your plan allows 10 memory formation units today (resets at the next UTC midnight) and you have used 10. Upgrade your plan, or wait until the allowance resets."; formations != want {
		t.Errorf("formations refusal = %q\nwant %q", formations, want)
	}
	notices := msg(ceilingRefusal(entitlements.LimitApprovalNotifications, 50, "approval notifications this month", 48, 51))
	if !strings.Contains(notices, "would bring you to 51") || !strings.Contains(notices, "wait until the allowance resets") || strings.Contains(notices, "remove") {
		t.Errorf("notifications refusal = %q", notices)
	}
	agents := msg(ceilingRefusal(entitlements.LimitAgents, 5, "agents", 5, 0))
	if !strings.HasSuffix(agents, "Upgrade your plan or remove one first.") {
		t.Errorf("agents refusal = %q, want the remove-one remedy", agents)
	}
	tables := msg(ceilingRefusal(entitlements.LimitTablesPerDataset, 10, "tables", 9, 12))
	if !strings.HasSuffix(tables, "Upgrade your plan or remove some first.") {
		t.Errorf("tables refusal = %q, want the remove-some remedy", tables)
	}
	if status.Code(ceilingRefusal(entitlements.LimitFormations, 10, "x", 10, 0)) != codes.ResourceExhausted {
		t.Error("a ceiling refusal must be ResourceExhausted")
	}
}
