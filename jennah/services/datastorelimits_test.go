package services

import (
	"context"
	"testing"

	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-app-datastore §7.5 — the per-dataset schema ceilings.
//
// The property that matters is not "a ceiling exists" but that exhaustion is
// reported as RESOURCE_EXHAUSTED with NO DDL ISSUED. A raw backend failure from a
// declaration that half-applied is the outcome these checks exist to prevent, and
// it is why every ceiling is evaluated before any statement is rendered.

// datastoreLimits are the ceilings this change added, with their accessors, so a
// new one cannot be added without appearing here.
var datastoreLimits = []struct {
	name  string
	lim   entitlements.Limit
	maxOf func(entitlements.Entitlements) int64
}{
	{"datasets", entitlements.LimitDatasets, func(e entitlements.Entitlements) int64 { return e.MaxDatasets }},
	{"tables per dataset", entitlements.LimitTablesPerDataset, func(e entitlements.Entitlements) int64 { return e.MaxTablesPerDataset }},
	{"columns per table", entitlements.LimitColumnsPerTable, func(e entitlements.Entitlements) int64 { return e.MaxColumnsPerTable }},
	{"indexes per dataset", entitlements.LimitIndexesPerDataset, func(e entitlements.Entitlements) int64 { return e.MaxIndexesPerDataset }},
}

// Every datastore ceiling refuses with ResourceExhausted once enforcing, and the
// count function is the ONLY thing consulted — so a refusal happens before any
// caller-visible side effect.
func TestDatastoreCeilingsRefuseWhenEnforcing(t *testing.T) {
	setCeilingEnforced(t, true)
	ctx := trialTierCtx(t)
	for _, l := range datastoreLimits {
		t.Run(l.name, func(t *testing.T) {
			max := l.maxOf(entitlementsOf(t, ctx))
			if max <= 0 {
				t.Skipf("tier declares no %s ceiling", l.name)
			}
			// Already at the ceiling: one more must be refused.
			err := checkCeilingN(ctx, l.lim, l.maxOf,
				func(context.Context) (int64, error) { return max, nil }, 1, l.name)
			if status.Code(err) != codes.ResourceExhausted {
				t.Fatalf("at the ceiling: got %v, want ResourceExhausted", err)
			}
			// Under the ceiling by exactly one: admitted.
			if err := checkCeilingN(ctx, l.lim, l.maxOf,
				func(context.Context) (int64, error) { return max - 1, nil }, 1, l.name); err != nil {
				t.Fatalf("one below the ceiling was refused: %v", err)
			}
		})
	}
}

// A BATCH is checked as a whole. Five declarations each passing a
// one-at-a-time check can still take a dataset five tables over its ceiling, which
// is the bug checkCeilingN exists to close.
func TestDatastoreCeilingsCheckTheWholeBatch(t *testing.T) {
	setCeilingEnforced(t, true)
	ctx := trialTierCtx(t)
	max := entitlementsOf(t, ctx).MaxTablesPerDataset
	if max <= 1 {
		t.Skip("tier declares no usable table ceiling")
	}
	count := func(context.Context) (int64, error) { return 0, nil }

	// A batch that exactly fills the ceiling is admitted.
	if err := checkCeilingN(ctx, entitlements.LimitTablesPerDataset,
		func(e entitlements.Entitlements) int64 { return e.MaxTablesPerDataset },
		count, max, "tables"); err != nil {
		t.Fatalf("a batch filling the ceiling exactly was refused: %v", err)
	}
	// One more than the ceiling is refused, even though the dataset is empty and
	// every individual table would have fitted.
	if err := checkCeilingN(ctx, entitlements.LimitTablesPerDataset,
		func(e entitlements.Entitlements) int64 { return e.MaxTablesPerDataset },
		count, max+1, "tables"); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a batch exceeding the ceiling was admitted: %v", err)
	}
}

// While REPORT-ONLY, a ceiling records the overage and admits the call. That is how
// a limit that never constrained anyone is rolled out without breaking anyone — and
// every datastore ceiling ships this way, because their values are placeholders
// pending measurement.
func TestDatastoreCeilingsAreReportOnlyToday(t *testing.T) {
	setCeilingEnforced(t, false)
	ctx := trialTierCtx(t)
	for _, l := range datastoreLimits {
		t.Run(l.name, func(t *testing.T) {
			max := l.maxOf(entitlementsOf(t, ctx))
			if max <= 0 {
				t.Skipf("tier declares no %s ceiling", l.name)
			}
			// Far past the ceiling, and still admitted.
			if err := checkCeilingN(ctx, l.lim, l.maxOf,
				func(context.Context) (int64, error) { return max * 10, nil }, 1, l.name); err != nil {
				t.Fatalf("a report-only ceiling refused a call: %v", err)
			}
		})
	}
	// The real switch agrees: none of these is enforcing yet.
	for _, l := range datastoreLimits {
		if entitlements.Enforced(l.lim) {
			t.Errorf("limit %s is enforcing, but its tier values are unmeasured placeholders", l.lim)
		}
	}
}

// A request adding nothing cannot breach a ceiling, and must not cost a count read
// to discover that.
func TestDatastoreCeilingsSkipEmptyRequests(t *testing.T) {
	setCeilingEnforced(t, true)
	ctx := trialTierCtx(t)
	counted := false
	err := checkCeilingN(ctx, entitlements.LimitTablesPerDataset,
		func(e entitlements.Entitlements) int64 { return 1 },
		func(context.Context) (int64, error) { counted = true; return 999, nil }, 0, "tables")
	if err != nil {
		t.Fatalf("a no-op request was refused: %v", err)
	}
	if counted {
		t.Error("a no-op request still paid for a count read")
	}
}

// entitlementsOf reads the resolved entitlements off a test context, so these
// tests assert against what a real tier declares rather than invented numbers.
func entitlementsOf(t *testing.T, ctx context.Context) entitlements.Entitlements {
	t.Helper()
	st, ok := entitlements.From(ctx)
	if !ok {
		t.Fatal("test context carries no entitlement state")
	}
	return st.Ent()
}
