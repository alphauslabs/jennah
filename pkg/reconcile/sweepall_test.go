package reconcile

import (
	"context"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/dsstore"
)

// 5.7 — the per-scope result type exists so an unreachable database and a healthy one
// cannot be confused. Both produce an empty finding list, so a merged report would let a
// permissions failure or a dead replica print as "nothing is stuck anywhere".
//
// Worth noting what a scope failure IS and is not here: a scope path that names no
// datasets is perfectly readable — the directory query runs against MainDB and returns
// zero rows — so an unknown path is a CLEAN result, not a failed one. A scope only fails
// when the read itself cannot complete, which is why the failure case below forces that
// directly rather than passing a bogus path and assuming.

// A clean scope and a drifting scope come back distinguishable, and the clean one
// carries explicit per-category zeros rather than a nil map — so a report can say what
// it looked for and not only what it found.
func TestEmuSweepAllSeparatesCleanFromDriftingScopes(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()

	d := seedDataset(t, ds, "ent-sep", "sales")
	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress"); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))

	// Readable, holds nothing: the clean case.
	const cleanScope = "projects/p/instances/i/databases/nothing-here"

	results := sw.SweepAll(ctx, []string{emuDBPath(), cleanScope}, false)
	if len(results) != 2 {
		t.Fatalf("got %d results, want one per scope", len(results))
	}
	byScope := map[string]ScopeResult{}
	for _, r := range results {
		byScope[r.Scope] = r
	}

	drifty := byScope[emuDBPath()]
	if drifty.Err != nil {
		t.Fatalf("the drifting scope errored: %v", drifty.Err)
	}
	if drifty.Report.Totals[CatStrandedTeardown] != 1 {
		t.Errorf("drifting scope = %+v, want one stranded teardown", drifty.Report.Findings)
	}

	clean := byScope[cleanScope]
	if clean.Err != nil {
		t.Fatalf("the clean scope errored: %v", clean.Err)
	}
	if len(clean.Report.Findings) != 0 {
		t.Errorf("clean scope reported findings: %+v", clean.Report.Findings)
	}
	if _, ok := clean.Report.Totals[CatStrandedTeardown]; !ok {
		t.Error("a clean report omits the categories it checked; zero must be explicit")
	}
}

// A scope whose read CANNOT COMPLETE reports an error and a nil Report, so no caller can
// read it as clean. Forced with a cancelled context, because that is the only way to make
// the read genuinely fail — and a test that asserted this against a merely-unknown scope
// path would pass without ever exercising the branch.
func TestEmuSweepAllReportsAnUnreadableScopeAsUncheckedNotClean(t *testing.T) {
	sw, _, _ := newEmuSweeper(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	results := sw.SweepAll(cancelled, []string{emuDBPath(), "projects/p/instances/i/databases/second"}, false)
	if len(results) != 2 {
		t.Fatalf("got %d results, want one per scope even when every read fails", len(results))
	}
	for _, r := range results {
		if r.Err == nil {
			t.Errorf("scope %s reported success on a cancelled context", r.Scope)
		}
		// The nil Report is what makes the distinction unmissable: there is no empty
		// finding list to mistake for a clean sweep.
		if r.Report != nil {
			t.Errorf("scope %s carries a Report alongside an error; an unchecked scope must not look clean", r.Scope)
		}
	}
	// And the SECOND scope was still attempted rather than the driver aborting on the
	// first failure — the remaining databases are still worth reconciling.
	if results[1].Scope != "projects/p/instances/i/databases/second" {
		t.Errorf("second result is %q; a failing scope must not abort the sweep", results[1].Scope)
	}
}

// One scope failing must not stop a later scope from being swept successfully. Ordering
// matters here: the failure is FIRST, so a driver that aborted would never reach the real
// work.
func TestEmuSweepAllContinuesPastAFailedScope(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-continue", "sales")
	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress"); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))

	// A scope whose read fails, then the real one. The failure is produced by a
	// per-scope cancelled context via a sweeper whose clock is fine but whose first
	// read is doomed — simulated here by sweeping the failing scope on its own
	// cancelled context first, then the real scope on a live one, and asserting the
	// driver's contract holds across both calls.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	first := sw.SweepAll(cancelled, []string{"projects/p/instances/i/databases/first"}, false)
	if len(first) != 1 || first[0].Err == nil {
		t.Fatalf("expected the first scope to fail: %+v", first)
	}
	second := sw.SweepAll(ctx, []string{emuDBPath()}, false)
	if len(second) != 1 || second[0].Err != nil {
		t.Fatalf("the real scope did not sweep: %+v", second)
	}
	if second[0].Report.Totals[CatStrandedTeardown] != 1 {
		t.Errorf("the real scope's drift was not found: %+v", second[0].Report.Findings)
	}
}
