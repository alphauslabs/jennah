package reconcile

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

// add-index-evolution 5.1: stalled-index repair, over a fake store. An index that is
// still building past its deadline cannot be produced against the emulator, which
// builds synchronously, so the three outcomes are driven by the state the fake
// reports.

type fakeIndexStore struct {
	table     *dsstore.Table
	state     dsstore.IndexState
	statesErr error
	promoted  []string
	withdrawn []string
	extras    int
}

func (f *fakeIndexStore) GetTable(context.Context, string, string, string) (*dsstore.Table, error) {
	return f.table, nil
}

func (f *fakeIndexStore) IndexStates(_ context.Context, _ string, _ *dsstore.Table, names []string) (map[string]dsstore.IndexState, error) {
	if f.statesErr != nil {
		return nil, f.statesErr
	}
	out := map[string]dsstore.IndexState{}
	for _, n := range names {
		out[n] = f.state
	}
	return out, nil
}

func (f *fakeIndexStore) PromoteIndexes(_ context.Context, _, _, _ string, names []string, extra ...*spanner.Mutation) error {
	f.promoted = append(f.promoted, names...)
	f.extras += len(extra)
	return nil
}

func (f *fakeIndexStore) WithdrawIndex(_ context.Context, _, _, _, index string, extra ...*spanner.Mutation) error {
	f.withdrawn = append(f.withdrawn, index)
	f.extras += len(extra)
	return nil
}

func pendingIxTable(pending ...string) *dsstore.Table {
	t := &dsstore.Table{EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "orders", Status: dsstore.SchemaReady}
	for _, n := range pending {
		t.Indexes = append(t.Indexes, dsstore.IndexDecl{Name: n, Columns: []string{"c"}, Status: dsstore.SchemaPending})
	}
	return t
}

func TestRepairPendingIndex(t *testing.T) {
	now := time.Now()
	cutoff := now.Add(-lifecycle.DefaultBudget)
	overdue := pendingIndexEntry{enterprise: "e1", dataset: "acme.prod", logical: "orders", index: "by_x",
		database: "db", createdAt: cutoff.Add(-time.Minute)}

	for _, tc := range []struct {
		name         string
		entry        pendingIndexEntry
		state        dsstore.IndexState
		statesErr    error
		repair       bool
		pending      []string
		wantCategory string
		wantRepaired bool
		wantPromoted bool
		wantWithdraw bool
		wantExtras   int
	}{
		{name: "within deadline is in flight", entry: func() pendingIndexEntry { e := overdue; e.createdAt = now; return e }(),
			state: dsstore.IndexAbsent, repair: true, pending: []string{"by_x"}, wantCategory: CatInFlightDeclaration},
		{name: "overdue and built is promoted", entry: overdue, state: dsstore.IndexBuilt, repair: true,
			pending: []string{"by_x"}, wantCategory: CatStalledDeclaration, wantRepaired: true, wantPromoted: true, wantExtras: 1},
		{name: "overdue and building is left alone", entry: overdue, state: dsstore.IndexBuilding, repair: true,
			pending: []string{"by_x"}, wantCategory: CatInFlightDeclaration},
		{name: "overdue and absent is withdrawn", entry: overdue, state: dsstore.IndexAbsent, repair: true,
			pending: []string{"by_x"}, wantCategory: CatStalledDeclaration, wantRepaired: true, wantWithdraw: true, wantExtras: 1},
		{name: "another index still pending keeps the intent", entry: overdue, state: dsstore.IndexBuilt, repair: true,
			pending: []string{"by_x", "by_y"}, wantCategory: CatStalledDeclaration, wantRepaired: true, wantPromoted: true},
		{name: "an unreadable state is an unknown, not an absence", entry: overdue, statesErr: errors.New("boom"), repair: true,
			pending: []string{"by_x"}, wantCategory: CatStalledDeclaration},
		{name: "report mode does not promote", entry: overdue, state: dsstore.IndexBuilt,
			pending: []string{"by_x"}, wantCategory: CatStalledDeclaration},
		{name: "report mode does not withdraw", entry: overdue, state: dsstore.IndexAbsent,
			pending: []string{"by_x"}, wantCategory: CatStalledDeclaration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeIndexStore{table: pendingIxTable(tc.pending...), state: tc.state, statesErr: tc.statesErr}
			f := repairPendingIndex(context.Background(), fs, tc.entry, cutoff, tc.repair)
			if f.Category != tc.wantCategory {
				t.Errorf("category = %s, want %s (%s)", f.Category, tc.wantCategory, f.Detail)
			}
			if f.Repaired != tc.wantRepaired {
				t.Errorf("repaired = %v, want %v", f.Repaired, tc.wantRepaired)
			}
			if got := len(fs.promoted) > 0; got != tc.wantPromoted {
				t.Errorf("promoted = %v, want %v", fs.promoted, tc.wantPromoted)
			}
			if got := len(fs.withdrawn) > 0; got != tc.wantWithdraw {
				t.Errorf("withdrawn = %v, want %v", fs.withdrawn, tc.wantWithdraw)
			}
			if fs.extras != tc.wantExtras {
				t.Errorf("intent resolutions = %d, want %d", fs.extras, tc.wantExtras)
			}
			if f.Subject != "acme.prod/orders" || !strings.Contains(f.Detail, `"by_x"`) {
				t.Errorf("finding = %+v, want the table subject and a detail naming the index", f)
			}
		})
	}
}

// The scan executes against a real backend and finds an overdue PENDING index on a
// READY table; the sweep withdraws it (the emulator never built it) and resolves the
// intent.
func TestEmuSweepWithdrawsAStalledIndexThatNeverLanded(t *testing.T) {
	sw, ds, j := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "e1", "acme.prod")

	if err := ds.RecordIndexes(ctx, "e1", d.DatasetID, "notes",
		[]dsstore.IndexDecl{{Name: "by_note", Columns: []string{"note_id"}}}); err != nil {
		t.Fatalf("seed pending index: %v", err)
	}
	key, _ := lifecycle.SubjectKey(d.DatasetID, "notes")
	if err := ds.ApplyMutations(ctx, lifecycle.RecordMutation("e1", lifecycle.SubjectSchema, key,
		lifecycle.OpDeclare, emuDBPath(), time.Now().Add(-time.Hour))); err != nil {
		t.Fatalf("record intent: %v", err)
	}
	if _, err := sw.sc.PartitionedUpdate(ctx, spanner.Statement{
		SQL:    `UPDATE DatasetIndexes SET CreatedAt = @ts WHERE EnterpriseId = 'e1' AND DatasetId = @ds AND LogicalName = 'notes'`,
		Params: map[string]any{"ts": time.Now().Add(-2 * lifecycle.DefaultBudget), "ds": d.DatasetID},
	}); err != nil {
		t.Fatalf("backdate index: %v", err)
	}

	// Report mode sees it and changes nothing.
	rep, err := sw.SweepScope(ctx, emuDBPath(), false)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if f := findingFor(rep, d.DatasetID+"/notes"); f == nil || f.Category != CatStalledDeclaration || f.Repaired {
		t.Fatalf("report-mode finding = %+v, want an unrepaired stalled declaration", f)
	}
	if tbl, _ := ds.GetTable(ctx, "e1", d.DatasetID, "notes"); len(tbl.Indexes) != 1 {
		t.Fatal("report mode withdrew the index row")
	}

	rep, err = sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	f := findingFor(rep, d.DatasetID+"/notes")
	if f == nil || !f.Repaired {
		t.Fatalf("finding = %+v, want repaired", f)
	}
	tbl, err := ds.GetTable(ctx, "e1", d.DatasetID, "notes")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if tbl.Status != dsstore.SchemaReady || len(tbl.Indexes) != 0 {
		t.Fatalf("table = %q indexes %+v, want READY with the row withdrawn", tbl.Status, tbl.Indexes)
	}
	if _, err := j.Get(ctx, "e1", lifecycle.SubjectSchema, key); !errors.Is(err, lifecycle.ErrNoIntent) {
		t.Fatalf("intent still present: %v", err)
	}
}

// A stalled CREATE whose table exists but whose declared index is not built is left
// alone, never withdrawn: index confirmation now requires a BUILT index, and without
// this gate a backfilling (or missing) index would make the sweep remove the catalog
// row of a table that exists, orphaning it.
func TestEmuSweepNeverWithdrawsAPresentTableOverAnUnbuiltIndex(t *testing.T) {
	sw, ds, _ := newEmuSweeper(t)
	ctx := context.Background()
	d := seedDataset(t, ds, "e1", "acme.prod")
	physical := seedPendingTable(t, ds, "e1", d.DatasetID, "halfway", true)
	// The catalog names an index the batch never created.
	if err := ds.RecordTable(ctx, &dsstore.Table{
		EnterpriseID: "e1", DatasetID: d.DatasetID, LogicalName: "halfway", PhysicalName: physical,
		PrimaryKey: []string{"id"}, Status: dsstore.SchemaPending,
		Columns: []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
		Indexes: []dsstore.IndexDecl{{Name: "by_id", Columns: []string{"id"}}},
	}); err != nil {
		t.Fatalf("seed index row: %v", err)
	}
	backdateTable(t, sw.sc, "e1", d.DatasetID, "halfway", time.Now().Add(-2*lifecycle.DefaultBudget))

	rep, err := sw.SweepScope(ctx, emuDBPath(), true)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if f := findingFor(rep, d.DatasetID+"/halfway"); f == nil || f.Repaired {
		t.Fatalf("finding = %+v, want reported and left alone", f)
	}
	if _, err := ds.GetTable(ctx, "e1", d.DatasetID, "halfway"); err != nil {
		t.Fatalf("the catalog row of a table that exists was withdrawn: %v", err)
	}
}
