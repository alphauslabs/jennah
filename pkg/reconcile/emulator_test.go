package reconcile

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"google.golang.org/api/iterator"
)

// Emulator-backed tests for the sweep.
//
// Run with a Docker emulator:
//
//	docker run -d --rm -p 9010:9010 -p 9020:9020 gcr.io/cloud-spanner-emulator/emulator
//	curl -s -X POST http://localhost:9020/v1/projects/test-project/instances \
//	  -H 'Content-Type: application/json' \
//	  -d '{"instanceId":"test-instance","instance":{"config":"emulator-config","displayName":"t","nodeCount":1}}'
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/reconcile/
const (
	emuProject  = "test-project"
	emuInstance = "test-instance"
	emuDB       = "reconcile_db"
)

func emuDBPath() string {
	return "projects/" + emuProject + "/instances/" + emuInstance + "/databases/" + emuDB
}

// newEmuSweeper builds a Sweeper over a fresh database holding the control-plane
// schema, the catalog, and the journal. The SAME database stands in for the data plane,
// which is what dsstore's own emulator tests do: the sweep's scope is a database path,
// and here that path is this one.
func newEmuSweeper(t *testing.T) (*Sweeper, *dsstore.Store, *lifecycle.Store) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping reconcile emulator test")
	}
	ctx := context.Background()
	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })

	parent := "projects/" + emuProject + "/instances/" + emuInstance
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: emuDBPath()})
	ddl := append([]string{}, dsstore.ControlPlaneDDL...)
	ddl = append(ddl, dsstore.CatalogDDL...)
	ddl = append(ddl, lifecycle.ControlPlaneDDL...)
	op, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE " + emuDB,
		ExtraStatements: ddl,
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}
	sc, err := spanner.NewClient(ctx, emuDBPath())
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	dp := func(context.Context, string) (*spanner.Client, error) { return sc, nil }
	ds := dsstore.New(sc, dac, dp)
	return New(sc, ds, dp), ds, lifecycle.New(sc)
}

// seedDataset registers a dataset with one table holding rows, and returns the Dataset
// the teardown path would act on.
func seedDataset(t *testing.T, ds *dsstore.Store, ent, name string) *dsstore.Dataset {
	t.Helper()
	ctx := context.Background()
	d := &dsstore.Dataset{
		EnterpriseID: ent, DatasetID: name, DisplayName: name,
		Location: "us-central1", Database: emuDBPath(), Status: dsstore.StatusActive,
	}
	if err := ds.InsertDataset(ctx, d); err != nil {
		t.Fatalf("insert dataset: %v", err)
	}
	decl := &dsstore.TableDecl{
		Name:       "notes",
		Columns:    []dsstore.ColumnDecl{{Name: "note_id", Type: dsstore.TypeString}},
		PrimaryKey: []string{"note_id"},
	}
	physical := dsstore.MintTableName(ent, name, decl.Name)
	if err := ds.ApplyDDL(ctx, emuDBPath(), "declare notes", []string{dsstore.CreateTableDDL(physical, decl, nil)}); err != nil {
		t.Fatalf("declare: %v", err)
	}
	if err := ds.RecordTable(ctx, &dsstore.Table{
		EnterpriseID: ent, DatasetID: name, LogicalName: decl.Name, PhysicalName: physical,
		PrimaryKey: decl.PrimaryKey, Status: dsstore.SchemaReady, Columns: decl.Columns,
	}); err != nil {
		t.Fatalf("record table: %v", err)
	}
	return d
}

// backdate moves a directory row's UpdatedAt into the past. UpdatedAt is a
// commit-timestamp column, so it cannot be written to an arbitrary value through the
// ordinary path; the sweep's cutoff is compared against it, so a test that wants an
// OVERDUE row has to set it directly.
func backdate(t *testing.T, sc *spanner.Client, ent, ds string, when time.Time) {
	t.Helper()
	_, err := sc.PartitionedUpdate(context.Background(), spanner.Statement{
		SQL: `UPDATE DatasetDirectory SET UpdatedAt = @ts
		      WHERE EnterpriseId = @ent AND DatasetId = @ds`,
		Params: map[string]any{"ts": when, "ent": ent, "ds": ds},
	})
	if err != nil {
		t.Fatalf("backdate: %v", err)
	}
}

// 5.3 — THE regression guard, named for what it protects.
//
// The production incident on 2026-08-08 was a teardown that failed CLEANLY: it returned
// a handled error to its caller, dropped nothing, and left the dataset in DELETING on
// purpose, because rolling back to ACTIVE would have presented possibly-half-dropped
// tables as healthy. No process died and nobody retried. This test reproduces exactly
// that — no fault injection, no killed goroutine — so a future change that narrows
// detection to crashes or liveness fails here rather than in production.
func TestEmuSweepFindsACleanlyFailedTeardownNobodyRetried(t *testing.T) {
	sw, ds, j := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-clean", "sales")

	// The handler's first step, with an intent, and then nothing further: the error
	// return path. No process died.
	intent := lifecycle.RecordMutation(d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID,
		lifecycle.OpDelete, d.Database, time.Now().Add(-time.Hour))
	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress", intent); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))

	rep, err := sw.SweepScope(ctx, emuDBPath(), false)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.Totals[CatStrandedTeardown] != 1 {
		t.Fatalf("stranded_teardown = %d, want 1; a clean failure must be detected exactly like a crash: %+v",
			rep.Totals[CatStrandedTeardown], rep.Findings)
	}
	// Report mode changed nothing.
	if rep.Repaired != 0 {
		t.Errorf("report mode repaired %d finding(s)", rep.Repaired)
	}
	if _, err := j.Get(ctx, d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID); err != nil {
		t.Errorf("report mode resolved the intent: %v", err)
	}

	// And repair finishes it, without anyone having retried the delete.
	rep, err = sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep repair: %v", err)
	}
	if rep.Repaired != 1 {
		t.Fatalf("repaired = %d, want 1: %+v", rep.Repaired, rep.Findings)
	}
	if _, err := ds.GetDataset(ctx, d.EnterpriseID, d.DatasetID); !errors.Is(err, dsstore.ErrDatasetNotFound) {
		t.Errorf("dataset after repair = %v, want ErrDatasetNotFound", err)
	}
	if _, err := j.Get(ctx, d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID); !errors.Is(err, lifecycle.ErrNoIntent) {
		t.Errorf("intent after repair = %v, want ErrNoIntent", err)
	}
	// Idempotent: a second run finds nothing left.
	rep, err = sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if len(rep.Findings) != 0 {
		t.Errorf("second sweep found %d finding(s), want 0: %+v", len(rep.Findings), rep.Findings)
	}
}

// 5.2 — detection must NOT require an intent row. This is what lets the sweep adopt
// drift written by the current, intent-less binary, and it is why the deploy has no
// ordering hazard.
func TestEmuSweepFindsAStrandedTeardownWithNoIntentRow(t *testing.T) {
	sw, ds, j := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-nointent", "sales")

	// Exactly what the OLD binary left behind: DELETING, no intent anywhere.
	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress"); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))
	if _, err := j.Get(ctx, d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID); !errors.Is(err, lifecycle.ErrNoIntent) {
		t.Fatalf("fixture should have no intent: %v", err)
	}

	rep, err := sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.Repaired != 1 {
		t.Fatalf("repaired = %d, want 1 — an intentless stranding must still be finished: %+v",
			rep.Repaired, rep.Findings)
	}
	if _, err := ds.GetDataset(ctx, d.EnterpriseID, d.DatasetID); !errors.Is(err, dsstore.ErrDatasetNotFound) {
		t.Errorf("dataset after repair = %v, want ErrDatasetNotFound", err)
	}
}

// 5.5 — a DELETING dataset is never returned to ACTIVE, on any path. Its terminal state
// is deleted, because a teardown that dropped some tables must not be presented as
// healthy.
func TestEmuSweepNeverReturnsADatasetToActive(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-noactive", "sales")
	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress"); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))

	if _, err := sw.SweepScope(ctx, emuDBPath(), true); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	// GetDataset filters tombstones, so read the row directly to see its status.
	row, err := sw.sc.Single().ReadRow(ctx, "DatasetDirectory",
		spanner.Key{d.EnterpriseID, d.DatasetID}, []string{"Status", "DeletedAt"})
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	var (
		st        string
		deletedAt spanner.NullTime
	)
	if err := row.Columns(&st, &deletedAt); err != nil {
		t.Fatalf("columns: %v", err)
	}
	if st == dsstore.StatusActive {
		t.Error("the sweep returned a DELETING dataset to ACTIVE")
	}
	if !deletedAt.Valid {
		t.Error("repair did not tombstone the dataset")
	}
}

// 5.1 — a legitimately in-flight teardown, inside its budget, is left alone. A sweep
// that repaired those would be racing the request that is already doing the work.
func TestEmuSweepLeavesAnInFlightTeardownAlone(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-inflight", "sales")
	intent := lifecycle.RecordMutation(d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID,
		lifecycle.OpDelete, d.Database, lifecycle.Deadline(time.Now()))
	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress", intent); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	// UpdatedAt is fresh and the deadline is in the future: nothing is overdue.

	rep, err := sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(rep.Findings) != 0 {
		t.Errorf("an in-flight teardown was reported: %+v", rep.Findings)
	}
	if _, err := ds.GetDataset(ctx, d.EnterpriseID, d.DatasetID); err != nil {
		// Still present (in DELETING) — the sweep must not have finished it.
		if errors.Is(err, dsstore.ErrDatasetNotFound) {
			t.Error("the sweep tore down a dataset that was still within its budget")
		}
	}
}

// 5.9 — the scope filter is real in both directions: another database's drift is not
// reported here, and is reported when that scope is swept.
func TestEmuSweepIsScopedToItsDatabase(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-scope", "sales")
	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress"); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))

	other, err := sw.SweepScope(ctx, "projects/p/instances/i/databases/somewhere-else", false)
	if err != nil {
		t.Fatalf("sweep other scope: %v", err)
	}
	if len(other.Findings) != 0 {
		t.Errorf("another scope reported this database's drift: %+v", other.Findings)
	}
	mine, err := sw.SweepScope(ctx, emuDBPath(), false)
	if err != nil {
		t.Fatalf("sweep own scope: %v", err)
	}
	if mine.Totals[CatStrandedTeardown] != 1 {
		t.Errorf("own scope did not report its drift: %+v", mine.Findings)
	}
}

// 5.9 — the sweep spans TENANTS within a scope. An operator asking what is stuck in a
// database cannot enumerate the owners first, so a clamp that leaked an enterprise
// boundary here would silently hide other tenants' stranded work.
func TestEmuSweepSpansTenantsWithinAScope(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	for _, ent := range []string{"ent-a", "ent-b"} {
		d := seedDataset(t, ds, ent, "sales")
		if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
			dsstore.StatusDeleting, "teardown in progress"); err != nil {
			t.Fatalf("mark deleting %s: %v", ent, err)
		}
		backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))
	}
	rep, err := sw.SweepScope(ctx, emuDBPath(), false)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.Totals[CatStrandedTeardown] != 2 {
		t.Fatalf("stranded_teardown = %d, want 2 (one per tenant): %+v", rep.Totals[CatStrandedTeardown], rep.Findings)
	}
	seen := map[string]bool{}
	for _, f := range rep.Findings {
		seen[f.Enterprise] = true
	}
	if !seen["ent-a"] || !seen["ent-b"] {
		t.Errorf("sweep did not span both tenants: %+v", rep.Findings)
	}
}

// 5.9 / 4.2a — an orphaned declaration is REPORTED and its table is left in place.
func TestEmuSweepReportsAnOrphanedDeclarationWithoutDropping(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	const ent, name, logical = "ent-orphan", "sales", "ledger"
	d := seedDataset(t, ds, ent, name)

	key, err := lifecycle.SubjectKey(name, logical)
	if err != nil {
		t.Fatalf("subject key: %v", err)
	}
	if err := ds.ApplyMutations(ctx, lifecycle.RecordMutation(
		ent, lifecycle.SubjectSchema, key, lifecycle.OpDeclare, d.Database,
		time.Now().Add(-time.Hour),
	)); err != nil {
		t.Fatalf("record intent: %v", err)
	}
	physical := dsstore.MintTableName(ent, name, logical)
	decl := &dsstore.TableDecl{
		Name:       logical,
		Columns:    []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
		PrimaryKey: []string{"id"},
	}
	if err := ds.ApplyDDL(ctx, emuDBPath(), "declare "+logical, []string{dsstore.CreateTableDDL(physical, decl, nil)}); err != nil {
		t.Fatalf("apply ddl: %v", err)
	}

	rep, err := sw.SweepScope(ctx, emuDBPath(), true) // repair mode on purpose
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.Totals[CatOrphanedDeclaration] != 1 {
		t.Fatalf("orphaned_declaration = %d, want 1: %+v", rep.Totals[CatOrphanedDeclaration], rep.Findings)
	}
	for _, f := range rep.Findings {
		if f.Category == CatOrphanedDeclaration && f.Repaired {
			t.Error("an orphaned declaration was marked repaired; this category is report-only")
		}
	}
	// The table is still there, even in repair mode. This is the assertion.
	names, err := physicalTables(ctx, sw.sc, physical)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if !names {
		t.Error("repair mode dropped an orphaned table; removal is an authorized operator action, not reconciliation's")
	}
}

// 5.9 — a tombstoned dataset whose objects were never dropped was ds-reclaim's category,
// subsumed here so there is one recovery path rather than two.
func TestEmuSweepReclaimsATombstonedDatasetsObjects(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-tomb", "sales")
	physical := dsstore.MintTableName(d.EnterpriseID, d.DatasetID, "notes")

	// Tombstone WITHOUT dropping — the pre-fix teardown's exact failure.
	if err := ds.TombstoneDataset(ctx, d.EnterpriseID, d.DatasetID); err != nil {
		t.Fatalf("tombstone: %v", err)
	}

	rep, err := sw.SweepScope(ctx, emuDBPath(), false)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.Totals[CatTombstonedWithObjects] != 1 {
		t.Fatalf("tombstoned_with_objects = %d, want 1: %+v", rep.Totals[CatTombstonedWithObjects], rep.Findings)
	}
	present, err := physicalTables(ctx, sw.sc, physical)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if !present {
		t.Fatal("report mode dropped the table")
	}

	rep, err = sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep repair: %v", err)
	}
	if rep.Repaired != 1 {
		t.Fatalf("repaired = %d, want 1: %+v", rep.Repaired, rep.Findings)
	}
	present, err = physicalTables(ctx, sw.sc, physical)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if present {
		t.Error("repair did not drop the tombstoned dataset's table")
	}
}

// physicalTables reports whether a physical table exists on the database.
func physicalTables(ctx context.Context, sc *spanner.Client, name string) (bool, error) {
	it := sc.Single().Query(ctx, spanner.Statement{
		SQL:    `SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = '' AND TABLE_NAME = @n`,
		Params: map[string]any{"n": name},
	})
	defer it.Stop()
	_, err := it.Next()
	if err != nil {
		if errors.Is(err, iterator.Done) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// backdateTable moves a catalog row's UpdatedAt into the past, the same way backdate
// does for a directory row and for the same reason: UpdatedAt is a commit-timestamp
// column, so an OVERDUE entry cannot be produced through the ordinary write path.
func backdateTable(t *testing.T, sc *spanner.Client, ent, ds, logical string, when time.Time) {
	t.Helper()
	_, err := sc.PartitionedUpdate(context.Background(), spanner.Statement{
		SQL: `UPDATE DatasetTables SET UpdatedAt = @ts
		      WHERE EnterpriseId = @ent AND DatasetId = @ds AND LogicalName = @tbl`,
		Params: map[string]any{"ts": when, "ent": ent, "ds": ds, "tbl": logical},
	})
	if err != nil {
		t.Fatalf("backdate table: %v", err)
	}
}

// seedPendingTable records a PENDING catalog entry. withObject controls whether the
// physical table is actually created, which is the whole variable these tests turn:
// the same catalog row means "promote me" or "withdraw me" depending on it.
func seedPendingTable(t *testing.T, ds *dsstore.Store, ent, dsName, logical string, withObject bool) string {
	t.Helper()
	ctx := context.Background()
	decl := &dsstore.TableDecl{
		Name:       logical,
		Columns:    []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
		PrimaryKey: []string{"id"},
	}
	physical := dsstore.MintTableName(ent, dsName, logical)
	if withObject {
		if err := ds.ApplyDDL(ctx, emuDBPath(), "declare "+logical,
			[]string{dsstore.CreateTableDDL(physical, decl, nil)}); err != nil {
			t.Fatalf("declare %s: %v", logical, err)
		}
	}
	if err := ds.RecordTable(ctx, &dsstore.Table{
		EnterpriseID: ent, DatasetID: dsName, LogicalName: logical, PhysicalName: physical,
		PrimaryKey: decl.PrimaryKey, Status: dsstore.SchemaPending,
		StatusDetail: "the schema change is being applied", Columns: decl.Columns,
	}); err != nil {
		t.Fatalf("record %s: %v", logical, err)
	}
	// The intent the declaration would have left unresolved.
	key, err := lifecycle.SubjectKey(dsName, logical)
	if err != nil {
		t.Fatalf("subject key: %v", err)
	}
	if err := ds.ApplyMutations(ctx, lifecycle.RecordMutation(
		ent, lifecycle.SubjectSchema, key, lifecycle.OpDeclare, emuDBPath(),
		time.Now().Add(-time.Hour),
	)); err != nil {
		t.Fatalf("record intent: %v", err)
	}
	return physical
}

func findingFor(rep *Report, subject string) *Finding {
	for i := range rep.Findings {
		if rep.Findings[i].Subject == subject {
			return &rep.Findings[i]
		}
	}
	return nil
}

// 5.5 — A CALLER THAT STOPPED POLLING STILL REACHES A TERMINAL STATE: the promote
// direction.
//
// The declaration landed; nobody recorded it READY because the caller went away. The
// sweep confirms the objects and finishes the job, which is the backstop the contract
// requires — reaching a terminal state must not depend on anyone still waiting.
func TestEmuSweepPromotesAStalledDeclarationWhoseObjectsLanded(t *testing.T) {
	sw, ds, j := newEmuSweeper(t)
	ctx := context.Background()

	d := seedDataset(t, ds, "e1", "acme.prod")
	seedPendingTable(t, ds, "e1", d.DatasetID, "landed", true)
	backdateTable(t, sw.sc, "e1", d.DatasetID, "landed", time.Now().Add(-2*lifecycle.DefaultBudget))

	rep, err := sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	f := findingFor(rep, d.DatasetID+"/landed")
	if f == nil {
		t.Fatalf("no finding for the stalled declaration; totals=%v", rep.Totals)
	}
	if f.Category != CatStalledDeclaration {
		t.Fatalf("category = %s, want %s", f.Category, CatStalledDeclaration)
	}
	if !f.Repaired || f.RepairErr != "" {
		t.Fatalf("want repaired, got repaired=%v err=%q", f.Repaired, f.RepairErr)
	}
	tbl, err := ds.GetTable(ctx, "e1", d.DatasetID, "landed")
	if err != nil {
		t.Fatalf("get table: %v", err)
	}
	if tbl.Status != dsstore.SchemaReady {
		t.Fatalf("status = %q, want READY after promotion", tbl.Status)
	}
	// The intent is resolved, so a later sweep finds nothing.
	key, _ := lifecycle.SubjectKey(d.DatasetID, "landed")
	if _, err := j.Get(ctx, "e1", lifecycle.SubjectSchema, key); !errors.Is(err, lifecycle.ErrNoIntent) {
		t.Fatalf("intent still present after promotion: %v", err)
	}
}

// 5.5 — the WITHDRAW direction. The declaration never landed, so the catalog must
// stop advertising a table the data plane does not have.
func TestEmuSweepWithdrawsAStalledDeclarationThatNeverLanded(t *testing.T) {
	sw, ds, j := newEmuSweeper(t)
	ctx := context.Background()

	d := seedDataset(t, ds, "e1", "acme.prod")
	seedPendingTable(t, ds, "e1", d.DatasetID, "neverlanded", false)
	backdateTable(t, sw.sc, "e1", d.DatasetID, "neverlanded", time.Now().Add(-2*lifecycle.DefaultBudget))

	rep, err := sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	f := findingFor(rep, d.DatasetID+"/neverlanded")
	if f == nil {
		t.Fatalf("no finding; totals=%v", rep.Totals)
	}
	if f.Category != CatStalledDeclaration || !f.Repaired {
		t.Fatalf("category=%s repaired=%v, want a repaired stalled_declaration", f.Category, f.Repaired)
	}
	if _, err := ds.GetTable(ctx, "e1", d.DatasetID, "neverlanded"); !errors.Is(err, dsstore.ErrTableNotFound) {
		t.Fatalf("the catalog entry survived the withdrawal: %v", err)
	}
	key, _ := lifecycle.SubjectKey(d.DatasetID, "neverlanded")
	if _, err := j.Get(ctx, "e1", lifecycle.SubjectSchema, key); !errors.Is(err, lifecycle.ErrNoIntent) {
		t.Fatalf("intent still present after withdrawal: %v", err)
	}
}

// 5.4 — A declaration still WITHIN its deadline is reported and left completely
// alone. A sweep that finished it early would be racing the declaration rather than
// reconciling it.
func TestEmuSweepLeavesAnInFlightDeclarationAlone(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()

	d := seedDataset(t, ds, "e1", "acme.prod")
	// Not backdated: its UpdatedAt is now, so it is inside the budget.
	seedPendingTable(t, ds, "e1", d.DatasetID, "applying", false)

	rep, err := sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	f := findingFor(rep, d.DatasetID+"/applying")
	if f == nil {
		t.Fatalf("an in-flight declaration must still be REPORTED; totals=%v", rep.Totals)
	}
	if f.Category != CatInFlightDeclaration {
		t.Fatalf("category = %s, want %s", f.Category, CatInFlightDeclaration)
	}
	if f.Repaired {
		t.Fatal("an in-flight declaration was repaired; it must be left alone")
	}
	tbl, err := ds.GetTable(ctx, "e1", d.DatasetID, "applying")
	if err != nil {
		t.Fatalf("the entry was removed: %v", err)
	}
	if tbl.Status != dsstore.SchemaPending {
		t.Fatalf("status = %q, want it left PENDING", tbl.Status)
	}
}

// REPORT MODE CHANGES NOTHING, in either direction. repair=false is the default
// everywhere, and a reconciler that acted in report mode would be acting on databases
// an operator only asked about.
func TestEmuSweepReportModeLeavesStalledDeclarationsUntouched(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()

	d := seedDataset(t, ds, "e1", "acme.prod")
	seedPendingTable(t, ds, "e1", d.DatasetID, "landed", true)
	seedPendingTable(t, ds, "e1", d.DatasetID, "neverlanded", false)
	backdateTable(t, sw.sc, "e1", d.DatasetID, "landed", time.Now().Add(-2*lifecycle.DefaultBudget))
	backdateTable(t, sw.sc, "e1", d.DatasetID, "neverlanded", time.Now().Add(-2*lifecycle.DefaultBudget))

	rep, err := sw.SweepScope(ctx, emuDBPath(), false)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.Totals[CatStalledDeclaration] != 2 {
		t.Fatalf("stalled_declaration = %d, want 2", rep.Totals[CatStalledDeclaration])
	}
	if rep.Repaired != 0 {
		t.Fatalf("report mode repaired %d finding(s)", rep.Repaired)
	}
	for _, name := range []string{"landed", "neverlanded"} {
		tbl, err := ds.GetTable(ctx, "e1", d.DatasetID, name)
		if err != nil {
			t.Fatalf("%s: entry changed in report mode: %v", name, err)
		}
		if tbl.Status != dsstore.SchemaPending {
			t.Fatalf("%s: status = %q, want it left PENDING", name, tbl.Status)
		}
	}
}

// 5.3 — THE TWO DIRECTIONS MUST NOT BE CONFLATED.
//
// A stalled declaration is one finding, not two: its intent is also overdue, and the
// journal pass would otherwise report the same subject again as an orphaned
// declaration. More importantly the two categories mean opposite things — this one
// withdraws a catalog ROW, the other reports an OBJECT and never drops it.
func TestEmuStalledDeclarationIsNotAlsoReportedAsOrphaned(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)

	d := seedDataset(t, ds, "e1", "acme.prod")
	seedPendingTable(t, ds, "e1", d.DatasetID, "stalled", false)
	backdateTable(t, sw.sc, "e1", d.DatasetID, "stalled", time.Now().Add(-2*lifecycle.DefaultBudget))

	rep, err := sw.SweepScope(context.Background(), emuDBPath(), false)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	var n int
	for _, f := range rep.Findings {
		if f.Subject == d.DatasetID+"/stalled" {
			n++
			if f.Category != CatStalledDeclaration {
				t.Fatalf("category = %s, want %s", f.Category, CatStalledDeclaration)
			}
		}
	}
	if n != 1 {
		t.Fatalf("the same subject produced %d findings, want exactly 1", n)
	}
	// The orphaned-declaration category stays empty: nothing here is an object no
	// catalog row names, which is the condition that category reports.
	if got := rep.Totals[CatOrphanedDeclaration]; got != 0 {
		t.Fatalf("orphaned_declaration = %d, want 0: a stalled row is not an orphaned object", got)
	}
}

// drop-erasure-counts 5.5 — the sweep's operator output must keep telling a REAL drop
// apart from a catalog-only repair.
//
// describeDrop has two inputs and they mean different things. FinishTeardown's first
// return counts what the CATALOG named; its second names the tables the DATABASE
// actually held. Only the second answers "did anything really get removed", because the
// common shape the sweep meets is a teardown that dropped its tables and then failed
// before purging the catalog — surviving catalog rows, no physical objects, a repair
// that destroys nothing.
//
// This pair exists because that second input used to be the erasure receipt's per-table
// row-count map, and drop-erasure-counts replaced it with a present-table set. The
// branch survived the swap; nothing was asserting that it had. A regression to counting
// the catalog instead would tell an operator that three tables were dropped during an
// incident in which nothing was.
func TestEmuSweepReportsARealDropAsDropped(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-realdrop", "sales")

	// Stranded with its physical table still present: the repair genuinely drops it.
	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress"); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))

	rep, err := sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep repair: %v", err)
	}
	f := findingFor(rep, d.DatasetID)
	if f == nil {
		t.Fatalf("no finding for %s: %+v", d.DatasetID, rep.Findings)
	}
	if !f.Repaired {
		t.Fatalf("finding not repaired: %+v", f)
	}
	if !strings.Contains(f.Detail, "1 table(s) dropped") {
		t.Errorf("detail = %q, want it to report a real drop of 1 table", f.Detail)
	}
	if strings.Contains(f.Detail, "no physical objects remained") {
		t.Errorf("detail = %q, want a real drop, not a catalog-only repair", f.Detail)
	}
}

// The other half: the physical objects are already gone and only catalog rows survive.
// The repair must NOT claim it dropped a table.
func TestEmuSweepReportsACatalogOnlyRepairAsDroppingNothing(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "ent-catonly", "sales")

	// The state a teardown lands in when the DDL applied and the catalog purge did
	// not: drop the physical table by hand, leave its catalog row naming it.
	physical := dsstore.MintTableName(d.EnterpriseID, d.DatasetID, "notes")
	if err := ds.ApplyDDL(ctx, emuDBPath(), "simulate a partial teardown",
		dsstore.DropTableAndIndexesDDL(&dsstore.Table{
			EnterpriseID: d.EnterpriseID, DatasetID: d.DatasetID,
			LogicalName: "notes", PhysicalName: physical, Status: dsstore.SchemaReady,
		})); err != nil {
		t.Fatalf("pre-drop: %v", err)
	}
	tables, err := ds.ListTablesStrong(ctx, d.EnterpriseID, d.DatasetID)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 1 {
		t.Fatalf("fixture holds %d catalog row(s), want the 1 that outlived its object", len(tables))
	}

	if err := ds.SetDatasetStatus(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress"); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	backdate(t, sw.sc, d.EnterpriseID, d.DatasetID, time.Now().Add(-time.Hour))

	rep, err := sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep repair: %v", err)
	}
	f := findingFor(rep, d.DatasetID)
	if f == nil {
		t.Fatalf("no finding for %s: %+v", d.DatasetID, rep.Findings)
	}
	if !f.Repaired {
		t.Fatalf("finding not repaired: %+v", f)
	}
	// THE assertion. The catalog named one table, so a count-based branch would say
	// "1 table(s) dropped" here and tell an operator something destructive happened.
	if strings.Contains(f.Detail, "table(s) dropped") {
		t.Errorf("detail = %q: the repair claimed a drop, but no physical object remained", f.Detail)
	}
	if !strings.Contains(f.Detail, "no physical objects remained") {
		t.Errorf("detail = %q, want it to say no physical objects remained", f.Detail)
	}
	// And it really did finish the teardown, so the distinction is about the WORDING
	// of a completed repair rather than about a repair that did less.
	if _, err := ds.GetDataset(ctx, d.EnterpriseID, d.DatasetID); !errors.Is(err, dsstore.ErrDatasetNotFound) {
		t.Errorf("dataset after repair = %v, want ErrDatasetNotFound", err)
	}
}
