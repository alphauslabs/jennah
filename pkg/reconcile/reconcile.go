// Package reconcile finds lifecycle work that stopped part-way and drives it to a
// terminal state.
//
// WHY IT IS ITS OWN PACKAGE. It is the composition point, and it is the only place
// that can be. It needs the lifecycle journal (to read and claim intents) and the
// dataset store (to finish a teardown), and neither may depend on the other: putting
// the sweep in internal/lifecycle would make the subject-agnostic journal depend on
// one subject's store, and putting it in internal/dsstore would mean the agent plane's
// categories land in agentstore — two sweeps, which is exactly the split this whole
// change exists to avoid. add-cross-plane-reconciliation adds agentstore here.
//
// DETECTION IS ON PERSISTED STATE, NEVER ON LIVENESS. Every category below is defined
// over what the directory, the catalog and the data plane actually hold — not over
// evidence that a process died, not over a lease, and not over whether anyone retried.
// This is load-bearing and was learned the hard way: the production incident on
// 2026-08-08 was a teardown that failed CLEANLY, returned an error to its caller, and
// left the dataset in DELETING on purpose, because rolling back to ACTIVE would have
// presented possibly-half-dropped tables as healthy. No process died. A crash and a
// clean failure leave byte-identical state, and the clean failure is the more common of
// the two, so anything keyed on how the transition stopped would miss most of them.
//
// AN INTENT IS A SIGNAL, NOT A PRECONDITION. Categories are defined over the SUBJECT's
// state, and an overdue intent is an additional, more precise signal. That is what lets
// the sweep adopt drift created by a binary that wrote no intents at all, and it is why
// the deploy has no ordering hazard: there is no window in which the journal exists,
// older drift exists, and the sweep is blind to it.
//
// TENANCY. The statements here clamp the SCOPE — one data-plane database — and not an
// enterprise, because "what is stuck in this database" is inherently cross-tenant: an
// operator asking it cannot enumerate the owners in advance. That is the same rule
// internal/lifecycle's sweep read follows, and TestEveryStatementIsScopeClamped in this
// package enforces it. Nothing here is reachable from a tenant request path.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
)

// Drift categories. The strings appear in operator output and in counters, so they
// are stable names rather than prose.
const (
	// CatStrandedTeardown: a dataset in DELETING, not tombstoned, whose teardown has
	// not progressed within the budget. THE category this change exists for — before
	// it, such a dataset was undeletable by its tenant (every retry re-failed) and
	// invisible to the ds-reclaim command that preceded this sweep, whose scan was
	// `WHERE DeletedAt IS NOT NULL` while a failed teardown never tombstones.
	CatStrandedTeardown = "stranded_teardown"
	// CatTombstonedWithObjects: a tombstoned dataset whose physical objects were
	// never dropped. This was ds-reclaim's category, subsumed here so the platform has
	// ONE recovery path rather than two with different triggers.
	CatTombstonedWithObjects = "tombstoned_with_objects"
	// CatOrphanedDeclaration: a declaration whose DDL landed and whose catalog write
	// did not, leaving a physical table no catalog row names. REPORT ONLY — dropping
	// it would be a destructive schema change on a live tenant's dataset inferred
	// from the absence of a catalog row (see design D7a).
	CatOrphanedDeclaration = "orphaned_declaration"
	// CatOverdueIntent: an overdue intent whose subject is in a state the categories
	// above do not explain. Reported rather than acted on, because an intent the
	// sweep cannot attribute to a known drift shape is a signal that something new is
	// happening, and guessing a repair for it is how a reconciler corrupts things.
	CatOverdueIntent = "overdue_intent"
	// CatStalledDeclaration: a catalog entry left PENDING past its deadline. This is
	// the INVERSE of CatOrphanedDeclaration and the two must not be conflated — an
	// object no catalog row names is reported and never dropped, while a catalog row
	// naming an object the database does not have is resolved by removing the ROW.
	// Neither direction ever drops a physical object.
	//
	// It is the only repairable declaration category, and it is repairable because
	// the row itself says what the platform intended: confirm the objects and promote,
	// or confirm their absence and withdraw the entry.
	CatStalledDeclaration = "stalled_declaration"
	// CatInFlightDeclaration: a PENDING entry still WITHIN its deadline. Reported and
	// never touched — an online schema change that is legitimately still applying is
	// not drift, and a sweep that finished it early would be racing the declaration
	// rather than reconciling it. It appears in the report so an operator watching a
	// slow database can see the difference between "nothing is happening" and "three
	// declarations are in progress".
	CatInFlightDeclaration = "in_flight_declaration"
)

// Finding is one piece of drift.
type Finding struct {
	Category   string
	Enterprise string
	Subject    string // dataset id, or "<dataset>/<table>" for a schema subject
	Scope      string // the data-plane database
	Detail     string
	// Repaired is true when this run drove the finding to a terminal state. Always
	// false in report mode, and false for report-only categories in either mode.
	Repaired bool
	// RepairErr is set when repair was attempted and failed. The finding stays in the
	// report: a repair that failed is more interesting than one that was never tried.
	RepairErr string
}

// Report is one scope's sweep result.
type Report struct {
	Scope    string
	Findings []Finding
	// Totals counts findings per category, including categories with zero findings so
	// a clean report is explicit about what it looked for rather than silent.
	Totals map[string]int
	// Repaired and RepairFailed count outcomes across categories.
	Repaired, RepairFailed int
}

// Sweeper reconciles one or more scopes.
type Sweeper struct {
	journal *lifecycle.Store
	ds      *dsstore.Store
	sc      *spanner.Client
	dp      func(context.Context, string) (*spanner.Client, error)
	now     func() time.Time
}

// New returns a Sweeper over the control-plane client, the dataset store, and a
// resolver for data-plane clients (the app's cache, so the sweep does not open a
// session pool per database).
func New(sc *spanner.Client, ds *dsstore.Store, dp func(context.Context, string) (*spanner.Client, error)) *Sweeper {
	return &Sweeper{journal: lifecycle.New(sc), ds: ds, sc: sc, dp: dp, now: time.Now}
}

// maxPerCategory bounds how many findings one scope reports per category.
//
// A bound is necessary — an operator command must not print unboundedly — but a
// SILENT bound would be worse than none: a truncated report reads exactly like a
// complete one, so "we found 200 stranded datasets" would look like "we found 200,
// that's all of them". Truncation is therefore reported in the finding list itself.
const maxPerCategory = 200

// SweepScope reconciles one data-plane database.
//
// repair=false reports and changes nothing, which is the default everywhere: repair
// issues DDL against a database shared by several tenants. Every object it removes is
// an identifier the platform minted for the subject being reconciled.
func (s *Sweeper) SweepScope(ctx context.Context, scope string, repair bool) (*Report, error) {
	rep := &Report{Scope: scope, Totals: map[string]int{
		CatStrandedTeardown:      0,
		CatTombstonedWithObjects: 0,
		CatOrphanedDeclaration:   0,
		CatOverdueIntent:         0,
		CatStalledDeclaration:    0,
		CatInFlightDeclaration:   0,
	}}
	cutoff := s.now().Add(-lifecycle.DefaultBudget)

	stranded, err := s.strandedTeardowns(ctx, scope, cutoff)
	if err != nil {
		return nil, fmt.Errorf("scan stranded teardowns on %s: %w", scope, err)
	}
	for _, d := range stranded {
		s.add(rep, s.repairStranded(ctx, d, repair))
	}

	tombstoned, err := s.tombstonedWithObjects(ctx, scope)
	if err != nil {
		return nil, fmt.Errorf("scan tombstoned datasets on %s: %w", scope, err)
	}
	for _, d := range tombstoned {
		s.add(rep, s.repairTombstoned(ctx, d, repair))
	}

	pending, err := s.pendingDeclarations(ctx, scope)
	if err != nil {
		return nil, fmt.Errorf("scan pending declarations on %s: %w", scope, err)
	}
	for _, e := range pending {
		s.add(rep, s.repairPending(ctx, e, cutoff, repair))
	}

	pendingIx, err := s.pendingIndexes(ctx, scope)
	if err != nil {
		return nil, fmt.Errorf("scan pending indexes on %s: %w", scope, err)
	}
	for _, e := range pendingIx {
		s.add(rep, repairPendingIndex(ctx, s.ds, e, cutoff, repair))
	}

	// The journal pass runs LAST and only reports what the state-based passes did not
	// already explain, so a stranded teardown is one finding rather than two.
	explained := map[string]bool{}
	for _, f := range rep.Findings {
		explained[f.Enterprise+"/"+f.Subject] = true
	}
	intents, err := s.journal.OverdueInScope(ctx, scope, s.now(), maxPerCategory)
	if err != nil {
		return nil, fmt.Errorf("scan overdue intents on %s: %w", scope, err)
	}
	for _, in := range intents {
		if explained[in.Enterprise+"/"+in.Key] {
			continue
		}
		s.add(rep, s.reportIntent(in))
	}
	return rep, nil
}

// ScopeResult is one scope's outcome. Err is set when the scope could not be
// enumerated, in which case Report is nil.
type ScopeResult struct {
	Scope  string
	Report *Report
	Err    error
}

// SweepAll sweeps every scope and returns one result per scope.
//
// A SCOPE THAT COULD NOT BE READ IS AN ERROR FOR THAT SCOPE, NEVER ZERO DRIFT. This is
// the whole reason the return type is per-scope rather than one merged report: a
// database that was unreachable and a database that was clean produce the same empty
// finding list, and collapsing them would let a permissions problem or a dead replica
// print as "nothing is stuck anywhere". A caller must be able to say "3 scopes clean, 1
// could not be checked", which is a different operational fact from "4 scopes clean".
//
// One scope's failure does not stop the others: the remaining databases are still worth
// reconciling, and a partial sweep that says so is more useful than an aborted one.
func (s *Sweeper) SweepAll(ctx context.Context, scopes []string, repair bool) []ScopeResult {
	out := make([]ScopeResult, 0, len(scopes))
	for _, scope := range scopes {
		rep, err := s.SweepScope(ctx, scope, repair)
		if err != nil {
			glog.Errorf("reconcile: scope %s could NOT be checked: %v", scope, err)
			out = append(out, ScopeResult{Scope: scope, Err: err})
			continue
		}
		rep.Log(repair)
		out = append(out, ScopeResult{Scope: scope, Report: rep})
	}
	return out
}

// Log emits the sweep's structured signals for one scope.
//
// DRIFT IS REPORTED EVEN WHEN THE SWEEP CHANGES NOTHING, and even when it finds
// nothing. A clean scope logging its zero is what makes the absence of these lines
// meaningful: if the sweep silently said nothing on a clean run, "no drift lines" and
// "the sweep never ran" would be indistinguishable — and a reconciler that stopped
// running without anyone noticing is the same class of defect the reconciler exists to
// fix (see the package doc).
func (r *Report) Log(repair bool) {
	mode := "report"
	if repair {
		mode = "repair"
	}
	glog.Infof("reconcile: scope=%s mode=%s stranded_teardown=%d tombstoned_with_objects=%d "+
		"orphaned_declaration=%d stalled_declaration=%d in_flight_declaration=%d "+
		"overdue_intent=%d repaired=%d repair_failed=%d",
		r.Scope, mode,
		r.Totals[CatStrandedTeardown], r.Totals[CatTombstonedWithObjects],
		r.Totals[CatOrphanedDeclaration], r.Totals[CatStalledDeclaration],
		r.Totals[CatInFlightDeclaration], r.Totals[CatOverdueIntent],
		r.Repaired, r.RepairFailed)
	// Per-finding lines carry the identifiers an operator needs to act, which the
	// totals deliberately do not.
	for _, f := range r.Findings {
		switch {
		case f.RepairErr != "":
			glog.Errorf("reconcile: %s ent=%s subject=%s scope=%s REPAIR FAILED: %s",
				f.Category, f.Enterprise, f.Subject, f.Scope, f.RepairErr)
		case f.Repaired:
			glog.Infof("reconcile: %s ent=%s subject=%s scope=%s REPAIRED: %s",
				f.Category, f.Enterprise, f.Subject, f.Scope, f.Detail)
		default:
			glog.Infof("reconcile: %s ent=%s subject=%s scope=%s: %s",
				f.Category, f.Enterprise, f.Subject, f.Scope, f.Detail)
		}
	}
	if trunc := r.Truncated(); len(trunc) > 0 {
		glog.Warningf("reconcile: scope=%s report TRUNCATED at %d per category for %v; "+
			"there is more drift than shown", r.Scope, maxPerCategory, trunc)
	}
}

// add records a finding and updates the totals.
func (s *Sweeper) add(rep *Report, f Finding) {
	if rep.Totals[f.Category] >= maxPerCategory {
		return
	}
	rep.Totals[f.Category]++
	if f.Repaired {
		rep.Repaired++
	}
	if f.RepairErr != "" {
		rep.RepairFailed++
	}
	rep.Findings = append(rep.Findings, f)
}

// Truncated reports the categories whose findings hit the per-category bound, so a
// caller can say so rather than presenting a capped report as complete.
func (r *Report) Truncated() []string {
	var out []string
	for cat, n := range r.Totals {
		if n >= maxPerCategory {
			out = append(out, cat)
		}
	}
	sort.Strings(out)
	return out
}

// describeDrop phrases what a repair actually did, which is not always what the count
// suggests.
//
// FinishTeardown's first return is the number of tables the CATALOG named — the dataset
// no longer holds them. But a reconciled dataset frequently has no physical objects left
// at all: the common shape here is a teardown that dropped its tables and then failed
// before purging the catalog, so the surviving catalog rows are what the sweep detected
// and the drop itself is a no-op. Reporting "3 table(s) dropped" there tells an operator
// something destructive happened when nothing did.
//
// present names only the tables the database actually held, so it is the honest signal
// for whether anything was really removed. It is the reason presentDatasetTables outlived
// the erasure receipt's per-table counts: this distinction has no other source.
func describeDrop(dropped int64, present []string) string {
	switch {
	case dropped == 0:
		return "nothing left to drop; directory row finalized"
	case len(present) == 0:
		return fmt.Sprintf("%d catalog entr(ies) cleared; no physical objects remained (already dropped)", dropped)
	default:
		return fmt.Sprintf("%d table(s) dropped", len(present))
	}
}

// repairStranded drives a stranded teardown to completion through the SAME entry
// point the request handler uses, so there is one implementation of "finish this
// teardown" rather than two notions of when a teardown is done.
//
// The terminal state of a DELETING dataset is DELETED. It is never returned to ACTIVE:
// a teardown that got as far as dropping some tables cannot be presented as healthy,
// which is the reasoning the handler already encodes and the sweep must not contradict.
func (s *Sweeper) repairStranded(ctx context.Context, d *dsstore.Dataset, repair bool) Finding {
	f := Finding{
		Category: CatStrandedTeardown, Enterprise: d.EnterpriseID, Subject: d.DatasetID,
		Scope: d.Database, Detail: "in DELETING past the budget; teardown never completed",
	}
	if !repair {
		return f
	}
	// Claim only if an intent exists. A dataset stranded by a binary that wrote no
	// intents has none, and must still be repaired — the claim is contention control,
	// not permission.
	if claimed, err := s.claimIfPresent(ctx, d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID); err != nil {
		f.RepairErr = "claim: " + err.Error()
		return f
	} else if !claimed {
		f.Detail += "; already claimed by another sweep"
		return f
	}
	resolve := lifecycle.ResolveMutation(d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID)
	dropped, present, err := s.ds.FinishTeardown(ctx, d, resolve)
	if err != nil {
		f.RepairErr = err.Error()
		// Hand the intent back so the next sweep retries, recording why. The deadline
		// is deliberately NOT extended: a subject that can never be finished must not
		// drift below the threshold and out of every report.
		if rerr := s.journal.Release(ctx, d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID, err.Error()); rerr != nil {
			glog.Errorf("reconcile: release intent ent=%s dataset=%s: %v", d.EnterpriseID, d.DatasetID, rerr)
		}
		return f
	}
	f.Repaired = true
	f.Detail = "teardown completed; " + describeDrop(dropped, present)
	return f
}

// repairTombstoned drops the physical objects a tombstoned dataset left behind —
// ds-reclaim's former job, subsumed (design D6).
func (s *Sweeper) repairTombstoned(ctx context.Context, d *dsstore.Dataset, repair bool) Finding {
	f := Finding{
		Category: CatTombstonedWithObjects, Enterprise: d.EnterpriseID, Subject: d.DatasetID,
		Scope: d.Database, Detail: "tombstoned but physical objects remain",
	}
	if !repair {
		return f
	}
	// FinishTeardown re-enumerates the catalog, skips objects the database no longer
	// holds, and tombstones idempotently, so it converges on a dataset that is already
	// tombstoned rather than needing a separate drop path.
	dropped, present, err := s.ds.FinishTeardown(ctx, d)
	if err != nil {
		f.RepairErr = err.Error()
		return f
	}
	f.Repaired = true
	f.Detail = describeDrop(dropped, present)
	return f
}

// reportIntent reports an overdue intent the state-based passes did not explain.
//
// REPORT ONLY, for every kind. A declare intent means a physical table may exist that
// no catalog row names, and dropping it would be a destructive schema change inferred
// from an absence (design D7a). An intent of any other shape that the categories above
// did not account for is something the sweep does not understand, and a reconciler
// guessing a repair for a state it cannot classify is how it corrupts things.
func (s *Sweeper) reportIntent(in *lifecycle.Intent) Finding {
	cat := CatOverdueIntent
	detail := fmt.Sprintf("overdue %s intent in state %s (%d attempt(s))", in.Operation, in.State, in.Attempts)
	if in.Kind == lifecycle.SubjectSchema {
		cat = CatOrphanedDeclaration
		detail = "declaration did not complete; a physical table may exist that no catalog row names — " +
			"reported, not dropped: removal is an authorized operator action"
	}
	if in.LastError != "" {
		detail += "; last error: " + in.LastError
	}
	return Finding{
		Category: cat, Enterprise: in.Enterprise, Subject: in.Key,
		Scope: in.Scope, Detail: detail,
	}
}

// claimIfPresent claims a subject's intent when one exists, reporting true when the
// caller may proceed. A subject with NO intent returns true: detection does not
// require an intent (see the package doc), so its absence cannot block repair.
func (s *Sweeper) claimIfPresent(ctx context.Context, enterpriseID, kind, key string) (bool, error) {
	_, err := s.journal.Get(ctx, enterpriseID, kind, key)
	if errors.Is(err, lifecycle.ErrNoIntent) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return s.journal.Claim(ctx, enterpriseID, kind, key, lifecycle.StateCompleting)
}

// strandedTeardowns lists datasets on this scope stuck in DELETING past the cutoff.
//
// `UpdatedAt < @cutoff` is the state-based deadline: the directory row's own commit
// timestamp moved when the teardown began, so a row that has not been touched since is
// one whose teardown never progressed. It works whether or not an intent exists, which
// is what lets this find drift from before the journal shipped.
func (s *Sweeper) strandedTeardowns(ctx context.Context, scope string, cutoff time.Time) ([]*dsstore.Dataset, error) {
	stmt := spanner.Statement{
		SQL: `SELECT EnterpriseId, DatasetId, Location, Database
		      FROM DatasetDirectory
		      WHERE Database = @scope
		        AND Status = @deleting
		        AND DeletedAt IS NULL
		        AND UpdatedAt < @cutoff
		      ORDER BY EnterpriseId, DatasetId
		      LIMIT @limit`,
		Params: map[string]any{
			"scope": scope, "deleting": dsstore.StatusDeleting,
			"cutoff": cutoff, "limit": int64(maxPerCategory),
		},
	}
	return s.queryDatasets(ctx, stmt)
}

// tombstonedWithObjects lists tombstoned datasets on this scope that still hold
// catalog rows — the cheap control-plane proxy for "objects remain".
//
// Anchored on the CATALOG rather than on INFORMATION_SCHEMA because teardown purges
// the catalog only after the drop succeeds, so a surviving catalog row is evidence the
// drop did not complete. It is a proxy and not a proof: a teardown that dropped and
// then failed to purge leaves rows for objects that are already gone. FinishTeardown
// handles that exactly — it asks the database which objects are actually present and
// skips the rest — so the false positive costs a no-op repair, never a wrong drop.
func (s *Sweeper) tombstonedWithObjects(ctx context.Context, scope string) ([]*dsstore.Dataset, error) {
	stmt := spanner.Statement{
		SQL: `SELECT d.EnterpriseId, d.DatasetId, d.Location, d.Database
		      FROM DatasetDirectory AS d
		      WHERE d.Database = @scope
		        AND d.DeletedAt IS NOT NULL
		        AND EXISTS (
		          SELECT 1 FROM DatasetTables AS t
		          WHERE t.EnterpriseId = d.EnterpriseId
		            AND t.DatasetId = d.DatasetId
		            AND t.DeletedAt IS NULL
		        )
		      ORDER BY d.EnterpriseId, d.DatasetId
		      LIMIT @limit`,
		Params: map[string]any{"scope": scope, "limit": int64(maxPerCategory)},
	}
	return s.queryDatasets(ctx, stmt)
}

// queryDatasets runs a directory statement returning (EnterpriseId, DatasetId,
// Location, Database).
func (s *Sweeper) queryDatasets(ctx context.Context, stmt spanner.Statement) ([]*dsstore.Dataset, error) {
	// Strong, always. Every negative this sweep can produce is load-bearing — "nothing
	// is stuck here" is the sweep reporting itself clean — and it runs on a schedule
	// rather than a request path, so there is no latency to buy by weakening it.
	txn := s.sc.ReadOnlyTransaction()
	defer txn.Close()
	it := txn.Query(ctx, stmt)
	defer it.Stop()
	var out []*dsstore.Dataset
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		d := &dsstore.Dataset{}
		if err := row.Columns(&d.EnterpriseID, &d.DatasetID, &d.Location, &d.Database); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
}

// pendingEntry is one catalog entry left PENDING, with the dataset it belongs to.
type pendingEntry struct {
	enterprise string
	dataset    string
	logical    string
	database   string
	updatedAt  time.Time
}

// pendingDeclarations lists every catalog entry on this scope whose status is
// PENDING, whether or not it is overdue.
//
// It reads ALL of them rather than only the overdue ones because the two outcomes are
// different findings, not one finding filtered: an entry within its deadline is
// reported as in-flight and left alone, and an operator watching a slow database needs
// to see it. The deadline decides what happens to an entry, not whether it is seen.
//
// The scope clamp comes from the DIRECTORY, joined in, because DatasetTables carries
// no Database column of its own — a catalog row names a table, and which database it
// lives on is a property of its dataset.
func (s *Sweeper) pendingDeclarations(ctx context.Context, scope string) ([]pendingEntry, error) {
	stmt := spanner.Statement{
		SQL: `SELECT t.EnterpriseId, t.DatasetId, t.LogicalName, d.Database, t.UpdatedAt
		      FROM DatasetTables t
		      JOIN DatasetDirectory d
		        ON d.EnterpriseId = t.EnterpriseId AND d.DatasetId = t.DatasetId
		      WHERE d.Database = @scope
		        AND t.Status = @pending
		        AND t.DeletedAt IS NULL
		        AND d.DeletedAt IS NULL
		      ORDER BY t.EnterpriseId, t.DatasetId, t.LogicalName
		      LIMIT @limit`,
		Params: map[string]any{
			"scope": scope, "pending": dsstore.SchemaPending, "limit": int64(maxPerCategory),
		},
	}
	txn := s.sc.ReadOnlyTransaction()
	defer txn.Close()
	it := txn.Query(ctx, stmt)
	defer it.Stop()

	var out []pendingEntry
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var e pendingEntry
		var updated spanner.NullTime
		if err := row.Columns(&e.enterprise, &e.dataset, &e.logical, &e.database, &updated); err != nil {
			return nil, err
		}
		e.updatedAt = updated.Time
		out = append(out, e)
	}
}

// repairPending drives one PENDING catalog entry to a terminal state, or reports it
// as legitimately in flight.
//
// The three outcomes, and why each is what it is:
//
//   - WITHIN its deadline: reported as in-flight, untouched. An online schema change
//     that is still applying is not drift.
//   - OVERDUE, every declared object present: PROMOTED to READY and its intent
//     resolved. This is the backstop the contract requires for a caller that stopped
//     polling — reaching a terminal state must not depend on anyone still waiting.
//   - OVERDUE, objects absent: the catalog ENTRY is withdrawn. A row that keeps
//     advertising a table the data plane does not have is the one drift that makes
//     identifier resolution promise something the database cannot honor.
//
// The withdrawal is GATED ON THE OBJECT BEING CONFIRMED GONE, and the gate is the
// whole safety argument: this row is the last thing naming that object, so removing
// it while the object exists converts a recoverable declaration into an orphan nothing
// can attribute. A confirmation that ERRORS is not an absence — it is an unknown, and
// an unknown leaves the row alone.
func (s *Sweeper) repairPending(ctx context.Context, e pendingEntry, cutoff time.Time, repair bool) Finding {
	f := Finding{
		Enterprise: e.enterprise,
		Subject:    e.dataset + "/" + e.logical,
		Scope:      e.database,
	}
	// UpdatedAt is the state-based deadline, the same signal strandedTeardowns uses:
	// the row's own commit timestamp moved when the declaration recorded it, so a row
	// untouched since the cutoff is one whose declaration never settled.
	if e.updatedAt.After(cutoff) {
		f.Category = CatInFlightDeclaration
		f.Detail = "declaration is still being applied and is within its deadline; left alone"
		return f
	}

	f.Category = CatStalledDeclaration
	tbl, err := s.ds.GetTable(ctx, e.enterprise, e.dataset, e.logical)
	if err != nil {
		f.Detail = "declaration is overdue but its catalog entry could not be read"
		f.RepairErr = err.Error()
		return f
	}
	tablePresent, present, err := s.ds.DeclaredState(ctx, e.database, tbl)
	if err != nil {
		// UNKNOWN, not absent. Nothing is withdrawn on the strength of a read that
		// failed.
		f.Detail = "declaration is overdue and its objects could not be confirmed either way; left alone"
		f.RepairErr = err.Error()
		return f
	}
	if tablePresent && !present {
		// The table exists and an index it declared is not built yet (still
		// backfilling, or never created). This is NOT the absence the withdrawal is
		// gated on: removing the row would orphan a table that exists. Reported and
		// left alone; an index that never lands keeps the entry here for an operator.
		f.Detail = "declaration is overdue; its table exists but an index it declared is not built; left alone"
		return f
	}

	if present {
		f.Detail = "declaration landed but was never recorded READY; promoting"
		if !repair {
			return f
		}
		key, kerr := lifecycle.SubjectKey(e.dataset, e.logical)
		if kerr != nil {
			f.RepairErr = kerr.Error()
			return f
		}
		if err := s.ds.PromoteTable(ctx, e.enterprise, e.dataset, e.logical, tbl.PendingIndexes(),
			lifecycle.ResolveMutation(e.enterprise, lifecycle.SubjectSchema, key)); err != nil {
			f.RepairErr = err.Error()
			return f
		}
		f.Repaired = true
		f.Detail = "declaration landed; entry promoted to READY and its intent resolved"
		return f
	}

	f.Detail = "declaration never landed and the catalog still advertises it; withdrawing the entry"
	if !repair {
		return f
	}
	key, kerr := lifecycle.SubjectKey(e.dataset, e.logical)
	if kerr != nil {
		f.RepairErr = kerr.Error()
		return f
	}
	if err := s.ds.RemoveTableCatalogRow(ctx, e.enterprise, e.dataset, e.logical,
		lifecycle.ResolveMutation(e.enterprise, lifecycle.SubjectSchema, key)); err != nil {
		f.RepairErr = err.Error()
		return f
	}
	f.Repaired = true
	f.Detail = "declaration never landed; catalog entry withdrawn (no physical object was dropped)"
	return f
}

// pendingIndexEntry is one index row left PENDING on a READY table: an index added to
// an existing table whose build had not been confirmed when its declaration returned.
type pendingIndexEntry struct {
	enterprise string
	dataset    string
	logical    string
	index      string
	database   string
	createdAt  time.Time
}

// pendingIndexes lists every PENDING index row on a READY table in this scope, overdue
// or not, for pendingDeclarations' reason.
//
// Only READY tables: a PENDING table's index rows are part of that table's own
// declaration and are settled with it by repairPending. CreatedAt is the deadline
// anchor, because an index row has no UpdatedAt and is written once, PENDING, by the
// declaration that requested it (design D2).
func (s *Sweeper) pendingIndexes(ctx context.Context, scope string) ([]pendingIndexEntry, error) {
	stmt := spanner.Statement{
		SQL: `SELECT i.EnterpriseId, i.DatasetId, i.LogicalName, i.IndexName, d.Database, i.CreatedAt
		      FROM DatasetIndexes i
		      JOIN DatasetTables t
		        ON t.EnterpriseId = i.EnterpriseId AND t.DatasetId = i.DatasetId AND t.LogicalName = i.LogicalName
		      JOIN DatasetDirectory d
		        ON d.EnterpriseId = i.EnterpriseId AND d.DatasetId = i.DatasetId
		      WHERE d.Database = @scope
		        AND i.Status = @pending
		        AND t.Status = @ready
		        AND i.DeletedAt IS NULL
		        AND t.DeletedAt IS NULL
		        AND d.DeletedAt IS NULL
		      ORDER BY i.EnterpriseId, i.DatasetId, i.LogicalName, i.IndexName
		      LIMIT @limit`,
		Params: map[string]any{
			"scope": scope, "pending": dsstore.SchemaPending, "ready": dsstore.SchemaReady,
			"limit": int64(maxPerCategory),
		},
	}
	txn := s.sc.ReadOnlyTransaction()
	defer txn.Close()
	it := txn.Query(ctx, stmt)
	defer it.Stop()

	var out []pendingIndexEntry
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var e pendingIndexEntry
		if err := row.Columns(&e.enterprise, &e.dataset, &e.logical, &e.index, &e.database, &e.createdAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
}

// indexRepairer is what repairPendingIndex needs from the dataset store. An interface
// so the three outcomes can be driven by a fake: an index that is still building
// cannot be produced on demand against the emulator, which builds synchronously.
type indexRepairer interface {
	GetTable(ctx context.Context, enterpriseID, datasetID, logical string) (*dsstore.Table, error)
	IndexStates(ctx context.Context, dbPath string, t *dsstore.Table, names []string) (map[string]dsstore.IndexState, error)
	PromoteIndexes(ctx context.Context, enterpriseID, datasetID, logical string, indexes []string, extra ...*spanner.Mutation) error
	WithdrawIndex(ctx context.Context, enterpriseID, datasetID, logical, index string, extra ...*spanner.Mutation) error
}

var _ indexRepairer = (*dsstore.Store)(nil)

// repairPendingIndex drives one PENDING index row to a terminal state, or reports it
// as in flight (design D7).
//
//   - WITHIN its deadline: in flight, untouched.
//   - OVERDUE and BUILT: promoted to READY.
//   - OVERDUE and LISTED but not built: still building, and left alone. A backfill
//     over a large table can legitimately outlast the deadline, and the index is a
//     physical object: withdrawing its row would leave a table teardown cannot drop.
//   - OVERDUE and NOT LISTED: the catalog row is withdrawn. Nothing physical exists,
//     so nothing is dropped. A confirmation that ERRORS is an unknown, not an absence,
//     and leaves the row alone.
//
// The table's declare intent is resolved with the promotion or withdrawal that leaves
// the table no PENDING index.
func repairPendingIndex(ctx context.Context, ds indexRepairer, e pendingIndexEntry, cutoff time.Time, repair bool) Finding {
	f := Finding{
		Enterprise: e.enterprise,
		// The table's subject, so the journal pass counts this table's intent as
		// explained rather than reporting it a second time.
		Subject: e.dataset + "/" + e.logical,
		Scope:   e.database,
	}
	if e.createdAt.After(cutoff) {
		f.Category = CatInFlightDeclaration
		f.Detail = fmt.Sprintf("index %q is still being built and is within its deadline; left alone", e.index)
		return f
	}

	f.Category = CatStalledDeclaration
	tbl, err := ds.GetTable(ctx, e.enterprise, e.dataset, e.logical)
	if err != nil {
		f.Detail = fmt.Sprintf("index %q is overdue but its catalog entry could not be read", e.index)
		f.RepairErr = err.Error()
		return f
	}
	states, err := ds.IndexStates(ctx, e.database, tbl, []string{e.index})
	if err != nil {
		f.Detail = fmt.Sprintf("index %q is overdue and could not be confirmed either way; left alone", e.index)
		f.RepairErr = err.Error()
		return f
	}
	// Resolve the intent only when this was the table's last pending index.
	var resolve []*spanner.Mutation
	if others := tbl.PendingIndexes(); len(others) == 1 && others[0] == e.index {
		key, kerr := lifecycle.SubjectKey(e.dataset, e.logical)
		if kerr != nil {
			f.RepairErr = kerr.Error()
			return f
		}
		resolve = append(resolve, lifecycle.ResolveMutation(e.enterprise, lifecycle.SubjectSchema, key))
	}

	switch states[e.index] {
	case dsstore.IndexBuilt:
		f.Detail = fmt.Sprintf("index %q was built but never recorded READY; promoting", e.index)
		if !repair {
			return f
		}
		if err := ds.PromoteIndexes(ctx, e.enterprise, e.dataset, e.logical, []string{e.index}, resolve...); err != nil {
			f.RepairErr = err.Error()
			return f
		}
		f.Repaired = true
		f.Detail = fmt.Sprintf("index %q was built; promoted to READY", e.index)
	case dsstore.IndexBuilding:
		f.Category = CatInFlightDeclaration
		f.Detail = fmt.Sprintf("index %q is past its deadline but the database is still building it; left alone", e.index)
	default:
		f.Detail = fmt.Sprintf("index %q was never created and the catalog still names it; withdrawing the row", e.index)
		if !repair {
			return f
		}
		if err := ds.WithdrawIndex(ctx, e.enterprise, e.dataset, e.logical, e.index, resolve...); err != nil {
			f.RepairErr = err.Error()
			return f
		}
		f.Repaired = true
		f.Detail = fmt.Sprintf("index %q was never created; catalog row withdrawn (no physical object was dropped)", e.index)
	}
	return f
}
