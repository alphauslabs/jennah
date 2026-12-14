package dsstore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
)

// testTombstoneTime is a fixed instant for hand-written tombstones; only its
// presence matters, never its value.
func testTombstoneTime() time.Time { return time.Unix(1_700_000_000, 0).UTC() }

// Teardown and reclamation (fix-dataset-teardown).
//
// These pin the two defects a live prod walk found on 2026-08-03: a deleted
// dataset's tables and rows survived the delete, and its id could never be used
// again. Both were reported as success, which is why neither showed up in any
// existing test — the surface answered correctly and did nothing.
//
// The physical-table assertions go through INFORMATION_SCHEMA rather than through
// this package's own reads, deliberately: asking the catalog whether a table is
// gone would only prove the catalog forgot it, which is the half of the bug that
// already worked.

// physicalTables returns the physical tables on the emulator database whose names
// begin with prefix, which for a dataset is its whole minted namespace.
func physicalTables(t *testing.T, s *Store, prefix string) []string {
	t.Helper()
	iter := s.sc.Single().Query(context.Background(), spanner.Statement{
		SQL: `SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES
		      WHERE TABLE_SCHEMA = '' AND STARTS_WITH(TABLE_NAME, @prefix)
		      ORDER BY TABLE_NAME`,
		Params: map[string]any{"prefix": prefix},
	})
	defer iter.Stop()
	var out []string
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return out
		}
		if err != nil {
			t.Fatalf("information_schema: %v", err)
		}
		var name string
		if err := row.Column(0, &name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		out = append(out, name)
	}
}

// datasetPrefix is the physical namespace a dataset owns: every table and index
// minted for it starts with this.
func datasetPrefix(ent, ds string) string { return physicalPrefix + discriminator(ent, ds) + "_" }

// teardownFixture creates a dataset with one indexed table holding rows, and
// returns the Dataset the delete path would pass to DropDatasetTables.
func teardownFixture(t *testing.T, s *Store, ent, ds string, rows int) *Dataset {
	t.Helper()
	mustInsert(t, s, ent, ds)
	return declareNotes(t, s, ent, ds, rows)
}

// declareNotes declares the fixture table on an ALREADY-REGISTERED dataset and
// commits rows into it. Split from teardownFixture so the reclaim cycle can
// re-declare over an id it just took back, which is the case that matters.
func declareNotes(t *testing.T, s *Store, ent, ds string, rows int) *Dataset {
	t.Helper()
	ctx := context.Background()

	decl := &TableDecl{
		Name: "notes",
		Columns: []ColumnDecl{
			{Name: "note_id", Type: TypeString},
			{Name: "body", Type: TypeString, Nullable: true},
		},
		PrimaryKey: []string{"note_id"},
		Indexes:    []IndexDecl{{Name: "by_body", Columns: []string{"body"}}},
	}
	if err := ValidateTableDecl(decl, 0); err != nil {
		t.Fatalf("validate: %v", err)
	}
	physical := MintTableName(ent, ds, decl.Name)
	ddl := []string{CreateTableDDL(physical, decl, nil)}
	for _, ix := range decl.Indexes {
		ddl = append(ddl, CreateIndexDDL(MintIndexName(ent, ds, decl.Name, ix.Name), physical, ix))
	}
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare notes", ddl); err != nil {
		t.Fatalf("declare: %v", err)
	}
	tbl := &Table{
		EnterpriseID: ent, DatasetID: ds, LogicalName: decl.Name, PhysicalName: physical,
		PrimaryKey: decl.PrimaryKey, Status: SchemaReady, Columns: decl.Columns, Indexes: decl.Indexes,
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record: %v", err)
	}
	ops := make([]RowOp, 0, rows)
	for i := 0; i < rows; i++ {
		ops = append(ops, RowOp{Table: "notes", Type: OpInsert, Row: map[string]any{
			"note_id": string(rune('a' + i)), "body": "b",
		}})
	}
	if len(ops) > 0 {
		if _, err := s.CommitData(ctx, emuDBPath(), ent, ds, NewResolver([]*Table{tbl}), ops, false, ""); err != nil {
			t.Fatalf("commit rows: %v", err)
		}
	}
	d, err := s.GetDataset(ctx, ent, ds)
	if err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	// The emulator store resolves every database path to one client, so the
	// directory's placeholder Database is replaced with the real one it issues DDL
	// against — the delete path reads the drop target from exactly this field.
	d.Database = emuDBPath()
	return d
}

// 1.3 — the defect with real data consequences: a deleted dataset's physical table
// must be GONE, not merely forgotten by the catalog.
func TestEmuTeardownDropsThePhysicalTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	d := teardownFixture(t, s, "e1", "acme.prod", 2)

	prefix := datasetPrefix("e1", "acme.prod")
	if got := physicalTables(t, s, prefix); len(got) != 1 {
		t.Fatalf("fixture did not create the physical table: %v", got)
	}
	if _, _, err := s.DropDatasetTables(ctx, d); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if got := physicalTables(t, s, prefix); len(got) != 0 {
		t.Fatalf("the dataset's physical tables survived the teardown: %v", got)
	}
	// The catalog must not describe a table that no longer exists.
	tables, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 0 {
		t.Fatalf("catalog still holds %d table(s) after teardown", len(tables))
	}
}

// A dataset holding a table with rows is really torn down: the catalog's table is
// counted as dropped, the database is reported as having held it, and the physical
// object is gone afterwards.
//
// This used to assert the erasure receipt's per-table row counts; drop-erasure-counts
// removed them, so it now asserts the two facts that outlived them.
func TestEmuTeardownRemovesATableHoldingRows(t *testing.T) {
	s := newEmuStore(t)
	d := teardownFixture(t, s, "e1", "acme.prod", 3)

	dropped, held, err := s.DropDatasetTables(context.Background(), d)
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if dropped != 1 {
		t.Errorf("tables dropped = %d, want 1", dropped)
	}
	if len(held) != 1 || held[0] != "notes" {
		t.Errorf("held = %v, want [notes]", held)
	}
	if got := physicalTables(t, s, datasetPrefix("e1", "acme.prod")); len(got) != 0 {
		t.Errorf("physical table survived the teardown: %v", got)
	}
}

// An empty dataset reports an empty teardown truthfully — the stub's only correct
// answer, which must survive the stub being replaced.
func TestEmuTeardownOfAnEmptyDatasetIsZero(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "empty.ds")
	d, err := s.GetDataset(ctx, "e1", "empty.ds")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	d.Database = emuDBPath()
	dropped, held, err := s.DropDatasetTables(ctx, d)
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if dropped != 0 || len(held) != 0 {
		t.Errorf("empty teardown reported %d table(s) and held %v, want 0 and none", dropped, held)
	}
}

// A teardown touches ONE dataset's objects. Another dataset packed onto the same
// database — including one with an identically-named table — must be untouched.
func TestEmuTeardownLeavesOtherDatasetsAlone(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mine := teardownFixture(t, s, "e1", "acme.prod", 2)
	teardownFixture(t, s, "e2", "other.ds", 2)

	if _, _, err := s.DropDatasetTables(ctx, mine); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if got := physicalTables(t, s, datasetPrefix("e2", "other.ds")); len(got) != 1 {
		t.Fatalf("the neighbouring dataset's tables are %v, want its 1 table intact", got)
	}
	tables, err := s.ListTables(ctx, "e2", "other.ds")
	if err != nil {
		t.Fatalf("list neighbour tables: %v", err)
	}
	if len(tables) != 1 {
		t.Fatalf("the neighbouring dataset's catalog holds %d table(s), want 1", len(tables))
	}
}

// A teardown that already ran must not wedge the dataset. Re-running it is the
// state a retry after a failed catalog purge lands in, and it has to converge
// rather than fail forever on an object that is already gone.
func TestEmuTeardownIsIdempotent(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	d := teardownFixture(t, s, "e1", "acme.prod", 2)

	if _, _, err := s.DropDatasetTables(ctx, d); err != nil {
		t.Fatalf("first drop: %v", err)
	}
	dropped, held, err := s.DropDatasetTables(ctx, d)
	if err != nil {
		t.Fatalf("second drop: %v", err)
	}
	if dropped != 0 || len(held) != 0 {
		t.Errorf("second teardown reported %d table(s) and held %v, want a no-op", dropped, held)
	}
}

// The physical objects are gone but the catalog still describes them — the state a
// teardown lands in if the catalog purge fails after the drop applied. The presence
// probe must not wedge the retry on a table the database no longer holds.
func TestEmuTeardownSurvivesAnAlreadyDroppedTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	d := teardownFixture(t, s, "e1", "acme.prod", 2)

	tables, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if err := s.ApplyDDL(ctx, emuDBPath(), "simulate a partial teardown", DropDatasetDDL(tables)); err != nil {
		t.Fatalf("pre-drop: %v", err)
	}
	dropped, held, err := s.DropDatasetTables(ctx, d)
	if err != nil {
		t.Fatalf("teardown over an already-dropped table: %v", err)
	}
	if dropped != 1 || len(held) != 0 {
		t.Errorf("dropped=%d held=%v, want the catalog's 1 table and nothing physically held", dropped, held)
	}
	if left, _ := s.ListTables(ctx, "e1", "acme.prod"); len(left) != 0 {
		t.Errorf("the catalog was not purged: %d table(s) remain", len(left))
	}
}

// 2.5 — the safety test the design asks for. This is a DESTRUCTIVE statement path,
// so it does not inherit confidence from the declare path's tests: the statement
// set must be EXACTLY the catalog's minted names for one dataset, and nothing that
// came from a caller.
func TestDropDatasetDDLIsExactlyTheMintedNames(t *testing.T) {
	const ent, ds = "e1", "acme.prod"
	tables := []*Table{
		{
			EnterpriseID: ent, DatasetID: ds, LogicalName: "notes",
			PhysicalName: MintTableName(ent, ds, "notes"),
			Status:       SchemaReady,
			Indexes:      []IndexDecl{{Name: "by_body"}, {Name: "by_author"}},
		},
		{
			EnterpriseID: ent, DatasetID: ds, LogicalName: "orders",
			PhysicalName: MintTableName(ent, ds, "orders"),
			Status:       SchemaReady,
		},
	}
	got := DropDatasetDDL(tables)

	want := []string{
		"DROP INDEX IF EXISTS " + MintIndexName(ent, ds, "notes", "by_body"),
		"DROP INDEX IF EXISTS " + MintIndexName(ent, ds, "notes", "by_author"),
		"DROP TABLE IF EXISTS " + MintTableName(ent, ds, "notes"),
		"DROP TABLE IF EXISTS " + MintTableName(ent, ds, "orders"),
	}
	if len(got) != len(want) {
		t.Fatalf("emitted %d statement(s), want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("statement %d = %q, want %q", i, got[i], want[i])
		}
	}
	// Every identifier reaching DDL belongs to THIS dataset's minted namespace.
	prefix := datasetPrefix(ent, ds)
	for _, stmt := range got {
		fields := strings.Fields(stmt)
		name := fields[len(fields)-1]
		if !strings.HasPrefix(name, prefix) {
			t.Errorf("statement %q names %q, which is outside this dataset's minted namespace %q", stmt, name, prefix)
		}
	}
	// An index is dropped BEFORE its table, always: the backend refuses to drop a
	// table that still carries one, and a teardown that got this wrong would report
	// a failure the caller cannot act on.
	for i, stmt := range got {
		if !strings.HasPrefix(stmt, "DROP TABLE") {
			continue
		}
		for j := i; j < len(got); j++ {
			if strings.HasPrefix(got[j], "DROP INDEX") && strings.Contains(got[j], "notes") && strings.Contains(stmt, "notes") {
				t.Errorf("statement %d drops table %q before index statement %d", i, stmt, j)
			}
		}
	}
}

// A caller string can never reach a drop. The guarantee has two halves and both
// are asserted, because either alone would leave the other assumed:
//
//   - a crafted name cannot BE in the catalog (ValidateLogicalName refuses it at
//     declare time, so nothing crafted is ever stored to be read back), and
//   - what the drop emits is the catalog's own stored PhysicalName, not a value
//     re-derived from whatever the Table's logical fields happen to hold.
func TestDropDatasetDDLTakesNoCallerString(t *testing.T) {
	crafted := "notes; DROP TABLE Enterprises --"
	for _, kind := range []string{"table", "index", "column"} {
		if err := ValidateLogicalName(kind, crafted); err == nil {
			t.Fatalf("a crafted %s name was accepted; it could reach the catalog", kind)
		}
	}

	// A catalog-shaped Table: physical identifiers already minted and stored.
	got := DropDatasetDDL([]*Table{{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "notes",
		PhysicalName: MintTableName("e1", "acme.prod", "notes"),
		Status:       SchemaReady,
		Indexes: []IndexDecl{{
			Name:         "by_body",
			PhysicalName: MintIndexName("e1", "acme.prod", "notes", "by_body"),
		}},
	}})
	want := []string{
		"DROP INDEX IF EXISTS " + MintIndexName("e1", "acme.prod", "notes", "by_body"),
		"DROP TABLE IF EXISTS " + MintTableName("e1", "acme.prod", "notes"),
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("statement %d = %q, want the catalog's stored identifier %q", i, got[i], want[i])
		}
	}

	// The stored PhysicalName WINS over anything re-derivable from the logical
	// fields. If a catalog row's logical name were ever corrupted, the drop still
	// names the object the catalog recorded rather than one built from the
	// corruption.
	poisoned := DropDatasetDDL([]*Table{{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: crafted,
		PhysicalName: MintTableName("e1", "acme.prod", "notes"),
		Status:       SchemaReady,
		Indexes: []IndexDecl{{
			Name:         crafted,
			PhysicalName: MintIndexName("e1", "acme.prod", "notes", "by_body"),
		}},
	}})
	for _, stmt := range poisoned {
		if strings.Contains(stmt, "DROP TABLE Enterprises") || strings.Contains(stmt, ";") {
			t.Errorf("a logical name reached DDL verbatim: %q", stmt)
		}
	}
}

// 1.1 — the burned id. Create, delete, create the same id: the second create must
// succeed. Today the tombstone the delete leaves behind collides.
func TestEmuDeletedIdIsCreatableAgain(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	if err := s.TombstoneDataset(ctx, "e1", "acme.prod"); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	if _, err := s.GetDataset(ctx, "e1", "acme.prod"); !errors.Is(err, ErrDatasetNotFound) {
		t.Fatalf("get after delete = %v, want ErrDatasetNotFound", err)
	}
	// The contradiction the requirement names: an id that reads as absent must not
	// be refused as present.
	err := s.InsertDataset(ctx, &Dataset{
		EnterpriseID: "e1", DatasetID: "acme.prod", DisplayName: "second",
		Location: "regional-us-west1", Database: "db0002", Status: StatusActive,
	})
	if err != nil {
		t.Fatalf("re-create of a deleted id: %v", err)
	}
	got, err := s.GetDataset(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("get after re-create: %v", err)
	}
	// The reclaimed row is the NEW dataset's, not a resurrection of the old one.
	if got.DisplayName != "second" || got.Database != "db0002" ||
		got.Location != "regional-us-west1" || got.Status != StatusActive {
		t.Fatalf("reclaimed row still carries the predecessor's state: %+v", got)
	}
	if got.CreatedAt.IsZero() {
		t.Error("reclaimed row has no CreatedAt")
	}
	// And it is a live dataset again, so a THIRD create must be refused.
	if err := s.InsertDataset(ctx, &Dataset{
		EnterpriseID: "e1", DatasetID: "acme.prod", Location: "c", Database: "db0001", Status: StatusActive,
	}); !errors.Is(err, ErrDatasetExists) {
		t.Fatalf("create over a live reclaimed id = %v, want ErrDatasetExists", err)
	}
}

// 3.3 — two concurrent creates of the same reclaimable id. Exactly one wins; the
// transaction is what makes that true, and it is not to be trusted by inspection.
func TestEmuConcurrentReclaimHasOneWinner(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "contended")
	if err := s.TombstoneDataset(ctx, "e1", "contended"); err != nil {
		t.Fatalf("tombstone: %v", err)
	}

	const racers = 4
	var wg sync.WaitGroup
	errs := make([]error, racers)
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = s.InsertDataset(ctx, &Dataset{
				EnterpriseID: "e1", DatasetID: "contended", DisplayName: "racer",
				Location: "regional-us-central1", Database: "db0001", Status: StatusActive,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	won, lost := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, ErrDatasetExists):
			lost++
		default:
			t.Errorf("racer %d failed with an unexpected error: %v", i, err)
		}
	}
	if won != 1 || lost != racers-1 {
		t.Fatalf("%d racer(s) won and %d lost, want exactly 1 and %d", won, lost, racers-1)
	}
}

// A LIVE id still conflicts — the half of the uniqueness check that must not have
// been loosened by teaching the create path about tombstones.
func TestEmuLiveIdStillConflicts(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	err := s.InsertDataset(context.Background(), &Dataset{
		EnterpriseID: "e1", DatasetID: "acme.prod", Location: "c", Database: "db0001", Status: StatusActive,
	})
	if !errors.Is(err, ErrDatasetExists) {
		t.Fatalf("duplicate create = %v, want ErrDatasetExists", err)
	}
}

// 4.3 — the full cycle. create → declare → commit → delete → create the same id →
// declare the same table → query. The table must exist, be empty, and share no row
// with its predecessor, because a re-created dataset inherits its predecessor's
// entire physical namespace.
func TestEmuReclaimedIdCarriesNothingForward(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	d := teardownFixture(t, s, "e1", "acme.prod", 3)

	if _, _, err := s.DropDatasetTables(ctx, d); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if err := s.TombstoneDataset(ctx, "e1", "acme.prod"); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	if err := s.InsertDataset(ctx, &Dataset{
		EnterpriseID: "e1", DatasetID: "acme.prod", DisplayName: "reborn",
		Location: "regional-us-central1", Database: "db0001", Status: StatusActive,
	}); err != nil {
		t.Fatalf("re-create: %v", err)
	}

	// Re-declaring the SAME logical table mints the SAME physical name. It must
	// create a new object rather than collide with the predecessor's.
	declareNotes(t, s, "e1", "acme.prod", 0)

	tables, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(tables) != 1 {
		t.Fatalf("the re-declared catalog holds %d table(s), want 1 — a tombstoned catalog row would hide it", len(tables))
	}
	rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", NewResolver(tables),
		&Query{Table: "notes"}, StrongRead())
	if err != nil {
		t.Fatalf("query the reclaimed table: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("the reclaimed dataset sees %d row(s) from before its deletion", len(rows))
	}
}

// teardownFixture re-declares over an existing dataset in the test above, which
// means RecordTable must overwrite rather than fail. This pins the narrower
// property 4.1 asks for: a catalog row that was tombstoned becomes visible again
// when it is re-declared, instead of staying filtered out by every catalog read.
func TestEmuRecordTableClearsATombstone(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	teardownFixture(t, s, "e1", "acme.prod", 0)

	tables, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil || len(tables) != 1 {
		t.Fatalf("list = %v, %v; want 1 table", tables, err)
	}
	tbl := tables[0]

	// Tombstone the catalog rows by hand — the state a soft-deleting teardown, or
	// any future per-table soft delete, would leave.
	if err := tombstoneCatalogRowsForTest(ctx, s, "e1", "acme.prod", tbl.LogicalName); err != nil {
		t.Fatalf("tombstone catalog: %v", err)
	}
	if left, _ := s.ListTables(ctx, "e1", "acme.prod"); len(left) != 0 {
		t.Fatalf("the hand-written tombstone did not hide the table")
	}

	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("re-record: %v", err)
	}
	back, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("list after re-record: %v", err)
	}
	if len(back) != 1 {
		t.Fatalf("a re-declared table is still hidden by its tombstone (%d visible)", len(back))
	}
	// 4.2 — the table row being visible while its columns stay tombstoned is the
	// same bug one level down.
	if len(back[0].Columns) != len(tbl.Columns) {
		t.Errorf("re-declared table has %d visible column(s), want %d — a column tombstone survived",
			len(back[0].Columns), len(tbl.Columns))
	}
	if len(back[0].Indexes) != len(tbl.Indexes) {
		t.Errorf("re-declared table has %d visible index(es), want %d — an index tombstone survived",
			len(back[0].Indexes), len(tbl.Indexes))
	}
}

// tombstoneCatalogRowsForTest soft-deletes a table's catalog rows across all three
// catalog tables, so the test can produce the state 4.1/4.2 are about without
// depending on a production path that (correctly) no longer creates it.
func tombstoneCatalogRowsForTest(ctx context.Context, s *Store, ent, ds, logical string) error {
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		for _, stmt := range []spanner.Statement{
			{
				SQL:    `UPDATE DatasetTables SET DeletedAt = @t WHERE EnterpriseId = @ent AND DatasetId = @ds AND LogicalName = @ln`,
				Params: map[string]any{"t": testTombstoneTime(), "ent": ent, "ds": ds, "ln": logical},
			},
			{
				SQL:    `UPDATE DatasetColumns SET DeletedAt = @t WHERE EnterpriseId = @ent AND DatasetId = @ds AND LogicalName = @ln`,
				Params: map[string]any{"t": testTombstoneTime(), "ent": ent, "ds": ds, "ln": logical},
			},
			{
				SQL:    `UPDATE DatasetIndexes SET DeletedAt = @t WHERE EnterpriseId = @ent AND DatasetId = @ds AND LogicalName = @ln`,
				Params: map[string]any{"t": testTombstoneTime(), "ent": ent, "ds": ds, "ln": logical},
			},
		} {
			if _, err := txn.Update(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

// The catalog purge removes a dataset's catalog rows outright, including the
// interleaved column and index rows that cascade with them.
//
// TWO tables, because "the whole catalog" is a claim about completeness and a
// single-table fixture cannot make it — the same blind spot that let a teardown
// which stopped after the first table reach production.
func TestEmuTeardownPurgesTheWholeCatalog(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	d := teardownFixture(t, s, "e1", "acme.prod", 1)
	declareExtraTable(t, s, "e1", "acme.prod", "tags", 1)

	if _, _, err := s.DropDatasetTables(ctx, d); err != nil {
		t.Fatalf("drop: %v", err)
	}
	for _, tbl := range []string{"DatasetTables", "DatasetColumns", "DatasetIndexes"} {
		if n := countCatalogRowsForTest(t, s, tbl, "e1", "acme.prod"); n != 0 {
			t.Errorf("%s still holds %d row(s) for the deleted dataset", tbl, n)
		}
	}
}

// countCatalogRowsForTest counts EVERY catalog row for a dataset, tombstoned or
// not — which is what "the reclaimed id inherits no catalog entry" means, and what
// ListTables cannot answer because it filters tombstones out.
func countCatalogRowsForTest(t *testing.T, s *Store, table, ent, ds string) int64 {
	t.Helper()
	// The table name is a test constant from a closed list, never caller input.
	iter := s.sc.Single().Query(context.Background(), spanner.Statement{
		SQL:    "SELECT COUNT(*) FROM " + table + " WHERE EnterpriseId = @ent AND DatasetId = @ds",
		Params: map[string]any{"ent": ent, "ds": ds},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		t.Fatalf("scan count: %v", err)
	}
	return n
}

// presentTables is exempt from the package's tenancy scan because it returns a
// SUBSET OF ITS OWN INPUT. That is the whole safety argument, so it is asserted
// rather than trusted: a neighbouring tenant's table exists on the same database
// and must not appear in an answer that did not ask for it.
func TestEmuPresentTablesAnswersOnlyWhatItWasAsked(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mine := teardownFixture(t, s, "e1", "acme.prod", 1)
	teardownFixture(t, s, "e2", "other.ds", 1)

	mineTables, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	client, err := s.dataPlane(ctx, mine.Database)
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	got, err := presentTables(ctx, client, mineTables)
	if err != nil {
		t.Fatalf("presentTables: %v", err)
	}
	if len(got) != 1 || !got[mineTables[0].PhysicalName] {
		t.Fatalf("presentTables = %v, want exactly the one table it was asked about", got)
	}
	// The neighbour's table exists and is NOT in the answer.
	neighbour := MintTableName("e2", "other.ds", "notes")
	if got[neighbour] {
		t.Errorf("presentTables enumerated a table it was not asked about: %q", neighbour)
	}

	// An absent object answers absent rather than erroring — the signal the count
	// path relies on to skip a table a prior teardown already dropped.
	ghost := []*Table{{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "gone",
		PhysicalName: MintTableName("e1", "acme.prod", "gone"),
		Status:       SchemaReady,
	}}
	absent, err := presentTables(ctx, client, ghost)
	if err != nil {
		t.Fatalf("presentTables over an absent table: %v", err)
	}
	if len(absent) != 0 {
		t.Errorf("an absent table was reported present: %v", absent)
	}
}

// fix-teardown-multi-table §1 — MULTIPLICITY OF TABLES, which every other fixture in
// this file holds at one.
//
// teardownFixture's int argument is a ROW count, so `teardownFixture(t, s, e, d, 3)`
// reads like a multiplicity test and is three rows in ONE table. countDatasetRows
// loops over TABLES, so a suite that never declares a second table never executes the
// loop's second iteration - which is exactly where it reused a closed transaction.

// declareExtraTable adds one more table to an existing dataset and fills it.
//
// It must genuinely CREATE the table, not merely record it in the catalog: countDatasetRows
// skips a catalog table the database does not hold (the `present[...]` guard `continue`s
// without reading), so a phantom second table would pass against the broken code and
// prove nothing.
func declareExtraTable(t *testing.T, s *Store, ent, ds, name string, rows int) *Table {
	t.Helper()
	ctx := context.Background()
	decl := &TableDecl{
		Name: name,
		Columns: []ColumnDecl{
			{Name: "id", Type: TypeString},
			{Name: "label", Type: TypeString, Nullable: true},
		},
		PrimaryKey: []string{"id"},
	}
	if err := ValidateTableDecl(decl, 0); err != nil {
		t.Fatalf("validate %s: %v", name, err)
	}
	physical := MintTableName(ent, ds, name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare "+name, []string{CreateTableDDL(physical, decl, nil)}); err != nil {
		t.Fatalf("declare %s: %v", name, err)
	}
	tbl := &Table{
		EnterpriseID: ent, DatasetID: ds, LogicalName: name, PhysicalName: physical,
		PrimaryKey: decl.PrimaryKey, Status: SchemaReady, Columns: decl.Columns,
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record %s: %v", name, err)
	}
	ops := make([]RowOp, 0, rows)
	for i := 0; i < rows; i++ {
		ops = append(ops, RowOp{Table: name, Type: OpInsert, Row: map[string]any{
			"id": string(rune('a' + i)), "label": "x",
		}})
	}
	if len(ops) > 0 {
		if _, err := s.CommitData(ctx, emuDBPath(), ent, ds, NewResolver([]*Table{tbl}), ops, false, ""); err != nil {
			t.Fatalf("commit rows into %s: %v", name, err)
		}
	}
	return tbl
}

// A dataset holding SEVERAL tables is torn down completely.
//
// Against the unfixed per-table read this failed on the second table with
// InvalidArgument "cannot use a closed transaction", before anything was dropped -
// which is how a two-table dataset became undeletable in production.
func TestEmuTeardownDropsEveryTableNotJustTheFirst(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	d := teardownFixture(t, s, "e1", "acme.prod", 3) // notes: 3 rows
	declareExtraTable(t, s, "e1", "acme.prod", "tags", 2)
	declareExtraTable(t, s, "e1", "acme.prod", "links", 1)

	prefix := datasetPrefix("e1", "acme.prod")
	if got := physicalTables(t, s, prefix); len(got) != 3 {
		t.Fatalf("fixture did not create three physical tables: %v", got)
	}

	dropped, held, err := s.DropDatasetTables(ctx, d)
	if err != nil {
		t.Fatalf("teardown of a multi-table dataset failed: %v", err)
	}
	if dropped != 3 {
		t.Errorf("tables dropped = %d, want 3", dropped)
	}
	// EVERY table, named individually, not merely that the delete stopped erroring:
	// the defect this pins dropped nothing at all past the first table.
	if len(held) != 3 {
		t.Errorf("held = %v, want all three tables", held)
	}
	for _, want := range []string{"notes", "tags", "links"} {
		if !slices.Contains(held, want) {
			t.Errorf("held = %v, missing %s", held, want)
		}
	}
	if got := physicalTables(t, s, prefix); len(got) != 0 {
		t.Fatalf("physical tables survived a multi-table teardown: %v", got)
	}
	tables, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 0 {
		t.Fatalf("catalog still holds %d table(s) after a multi-table teardown", len(tables))
	}
}
