package dsstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// These are the tests for fix-catalog-read-your-writes: a catalog read served at
// bounded staleness may be missing a table or column the caller declared moments
// ago, and the refusal that produces must be confirmed against an authoritative
// read before it is returned.
//
// The lagging read is modelled rather than provoked. A real backend cannot be asked
// to lag on demand, and the behavior under test is not Spanner's — it is what this
// package does WHEN a read lags, which is exactly what the refresh seam expresses:
// the view starts as the stale one and the confirming read returns the fresh one.

// staleCatalog returns a Catalog holding `stale` whose confirming read returns
// `fresh`, plus a counter of how many confirming reads were issued.
func staleCatalog(stale, fresh []*Table) (*Catalog, *int) {
	reads := 0
	c := &Catalog{enterpriseID: "e1", datasetID: "acme.prod"}
	c.set(stale)
	c.refresh = func(context.Context) ([]*Table, error) {
		reads++
		return fresh, nil
	}
	return c, &reads
}

// ordersTable is the table the caller declared; freshTables is the catalog after
// that declaration landed, staleTables the view before it.
func ordersTable(withColumns ...ColumnDecl) *Table {
	cols := []ColumnDecl{{Name: "order_id", Type: TypeString}}
	cols = append(cols, withColumns...)
	return &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "orders",
		PhysicalName: MintTableName("e1", "acme.prod", "orders"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"order_id"},
		Columns:      cols,
	}
}

// 7.1 — a table declared after the stale instant resolves, at the cost of exactly
// one confirming read.
func TestConfirmResolvesTableDeclaredAfterStaleRead(t *testing.T) {
	fresh := []*Table{ordersTable()}
	cat, reads := staleCatalog(nil, fresh)

	_, err := cat.Table("orders")
	if !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("stale view should not hold the table yet, got %v", err)
	}
	if !ConfirmMiss(context.Background(), cat, err) {
		t.Fatal("a table miss should be worth confirming")
	}
	if _, err := cat.Table("orders"); err != nil {
		t.Fatalf("after confirmation the table must resolve, got %v", err)
	}
	if *reads != 1 {
		t.Fatalf("confirming reads = %d, want exactly 1", *reads)
	}
}

// 7.1 — several misses in one operation still cost one confirming read. Without
// this the bound is per-miss rather than per-operation, and a commit naming N
// uncataloged tables would issue N cross-region reads.
func TestConfirmIsBoundedAtOneReadPerOperation(t *testing.T) {
	cat, reads := staleCatalog(nil, []*Table{ordersTable()})
	for i := 0; i < 5; i++ {
		_, err := cat.Table("never_declared")
		ConfirmMiss(context.Background(), cat, err)
	}
	if *reads != 1 {
		t.Fatalf("confirming reads = %d, want exactly 1 across repeated misses", *reads)
	}
}

// 7.2 — a column added after the stale instant, reached through the query compiler.
// This is the path a SELECT takes, and it is the one the store retries around.
func TestConfirmResolvesColumnDeclaredAfterStaleRead_Compile(t *testing.T) {
	stale := []*Table{ordersTable()}
	fresh := []*Table{ordersTable(ColumnDecl{Name: "customer_id", Type: TypeString, Nullable: true})}
	cat, reads := staleCatalog(stale, fresh)

	q := &Query{Table: "orders", Select: []string{"order_id", "customer_id"}, Limit: 10}
	_, err := CompileSelect(cat, "e1", "acme.prod", q)
	if !errors.Is(err, ErrColumnNotFound) {
		t.Fatalf("stale view should not hold the column yet, got %v", err)
	}
	if !ConfirmMiss(context.Background(), cat, err) {
		t.Fatal("a column miss should be worth confirming")
	}
	if _, err := CompileSelect(cat, "e1", "acme.prod", q); err != nil {
		t.Fatalf("after confirmation the query must compile, got %v", err)
	}
	if *reads != 1 {
		t.Fatalf("confirming reads = %d, want exactly 1", *reads)
	}
}

// 7.2 — the same column, reached through the commit path's row validation.
func TestConfirmResolvesColumnDeclaredAfterStaleRead_Commit(t *testing.T) {
	stale := []*Table{ordersTable()}
	fresh := []*Table{ordersTable(ColumnDecl{Name: "customer_id", Type: TypeString, Nullable: true})}
	cat, reads := staleCatalog(stale, fresh)

	op := RowOp{Type: OpUpsert, Table: "orders", Row: map[string]any{"order_id": "o1", "customer_id": "c1"}}

	tbl, err := cat.Table("orders")
	if err != nil {
		t.Fatalf("the table itself is in the stale view: %v", err)
	}
	err = validateRowOp(tbl, op)
	if !errors.Is(err, ErrColumnNotFound) {
		t.Fatalf("stale view should not hold the column yet, got %v", err)
	}
	if !ConfirmMiss(context.Background(), cat, err) {
		t.Fatal("a column miss on the commit path should be worth confirming")
	}
	tbl, _ = cat.Table("orders")
	if err := validateRowOp(tbl, op); err != nil {
		t.Fatalf("after confirmation the row must validate, got %v", err)
	}
	if *reads != 1 {
		t.Fatalf("confirming reads = %d, want exactly 1", *reads)
	}
}

// 7.3 — a name that was never declared is still refused, with the SAME error, after
// exactly one confirming read. Confirming a negative must not narrow any boundary:
// this is what keeps a foreign or invented identifier not-found.
func TestConfirmCannotInventATableThatWasNeverDeclared(t *testing.T) {
	fresh := []*Table{ordersTable()}
	cat, reads := staleCatalog(fresh, fresh)

	_, err := cat.Table("orders; DROP TABLE x")
	if !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("want ErrTableNotFound, got %v", err)
	}
	if ConfirmMiss(context.Background(), cat, err) {
		// The view is already the fresh one here only because the fixture says so;
		// what matters is the retry below yields the identical refusal.
		if _, again := cat.Table("orders; DROP TABLE x"); !errors.Is(again, ErrTableNotFound) {
			t.Fatalf("the confirmed refusal must be the same error, got %v", again)
		}
	}
	if *reads > 1 {
		t.Fatalf("confirming reads = %d, want at most 1", *reads)
	}
}

// 7.4 — a deployment configured with no staleness bound already read
// authoritatively, so no confirming read is issued at all.
//
// This is the LIVE-READ case (fromCache=false). Its companion,
// TestConfirmingReadStillIssuedForACachedViewOnAStrongDeployment, covers the same
// deployment served from the catalog cache — where the opposite must happen.
func TestNoConfirmingReadWhenReadsAreAlreadyStrong(t *testing.T) {
	strong := &Store{} // readMaxStaleness == 0 → strongByDefault
	if !strong.strongByDefault() {
		t.Fatal("a store with no staleness bound must be strong by default")
	}
	cat := NewCatalog(strong, "e1", "acme.prod", nil, time.Time{}, false)
	reads := 0
	cat.refresh = func(context.Context) ([]*Table, error) {
		reads++
		return []*Table{ordersTable()}, nil
	}

	_, err := cat.Table("orders")
	ConfirmMiss(context.Background(), cat, err)
	if reads != 0 {
		t.Fatalf("confirming reads = %d, want 0 on a strong-by-default deployment", reads)
	}
	if _, err := cat.Table("orders"); !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("the refusal must stand unchanged, got %v", err)
	}
}

// 7.5 — a refusal a re-read cannot change must not spend a confirming read. These
// are caller errors at every freshness; confirming one buys a cross-region round
// trip to return the identical answer.
func TestNonCatalogRefusalsIssueNoConfirmingRead(t *testing.T) {
	managed := ordersTable(ColumnDecl{Name: "embedding_truncated", Type: TypeBool, Nullable: true, Managed: true})
	tbl := managed

	cases := []struct {
		name string
		err  error
	}{
		{"managed column write", validateRowOp(tbl, RowOp{Type: OpUpsert, Table: "orders",
			Row: map[string]any{"order_id": "o1", "embedding_truncated": true}})},
		{"tenancy column write", validateRowOp(tbl, RowOp{Type: OpUpsert, Table: "orders",
			Row: map[string]any{"order_id": "o1", "EnterpriseId": "e2"}})},
		{"update setting no columns", validateRowOp(tbl, RowOp{Type: OpUpdate, Table: "orders"})},
		{"backend failure", fmt.Errorf("spanner: session pool exhausted")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				t.Fatal("fixture produced no error")
			}
			if IsCatalogMiss(tc.err) {
				t.Fatalf("%v must not be classified as a catalog miss", tc.err)
			}
			cat, reads := staleCatalog(nil, []*Table{ordersTable()})
			if ConfirmMiss(context.Background(), cat, tc.err) {
				t.Fatal("this refusal must not be retried")
			}
			if *reads != 0 {
				t.Fatalf("confirming reads = %d, want 0", *reads)
			}
		})
	}
}

// 7.5 — the trigger set is exactly the three refusals an additive catalog can be
// wrong about, and nothing else.
func TestCatalogMissClassification(t *testing.T) {
	for _, err := range []error{ErrTableNotFound, ErrColumnNotFound, ErrUncatalogedTable} {
		if !IsCatalogMiss(fmt.Errorf("wrapped: %w", err)) {
			t.Fatalf("%v must be a catalog miss, including when wrapped", err)
		}
	}
	for _, err := range []error{ErrInvalidQuery, ErrDatasetNotFound, ErrNoPlacement, ErrInvalidIdempotencyKey} {
		if IsCatalogMiss(err) {
			t.Fatalf("%v must not be a catalog miss", err)
		}
	}
}

// 4.3 — a Resolver built over a caller-supplied table set has nothing to confirm and
// must NOT satisfy ConfirmingResolver. This is what keeps the existing test fakes and
// the e2e harness working unchanged: they take the no-confirmation path by not
// implementing the method, rather than by implementing a meaningless one.
//
// The check is a runtime assertion because Go cannot express "does not implement" at
// compile time; it fails the build's test stage, which is the same gate.
func TestPlainResolverDoesNotConfirm(t *testing.T) {
	plain := NewResolver([]*Table{ordersTable()})
	if _, ok := plain.(ConfirmingResolver); ok {
		t.Fatal("NewResolver must not return a confirming resolver")
	}
	_, err := plain.Table("never_declared")
	if ConfirmMiss(context.Background(), plain, err) {
		t.Fatal("a plain resolver must report nothing to retry")
	}
}

// D5 — A CACHED VIEW IS CONFIRMED EVEN WHERE READS ARE STRONG BY DEFAULT.
//
// This is the companion to TestNoConfirmingReadWhenReadsAreAlreadyStrong, and the two
// together are the whole point of NewCatalog's fromCache parameter: the SAME store, the
// SAME strong-by-default deployment, and opposite required behavior depending only on
// where the view came from.
//
// The failure it guards is silent and lands on the deployment least likely to be
// suspected. A leader-local MIG sets readMaxStaleness to "0s" precisely to get
// authoritative reads; if `confirmed` were still derived from the read mode alone, a
// cached view on that node would skip the confirming read and refuse a table that
// exists. Nothing logs an error — the caller just gets not-found for a table it
// declared.
func TestConfirmingReadStillIssuedForACachedViewOnAStrongDeployment(t *testing.T) {
	strong := &Store{} // readMaxStaleness == 0 → strongByDefault
	if !strong.strongByDefault() {
		t.Fatal("a store with no staleness bound must be strong by default")
	}
	// Same construction as the live-read test, except the view came from the cache.
	cat := NewCatalog(strong, "e1", "acme.prod", nil, time.Time{}, true)
	reads := 0
	cat.refresh = func(context.Context) ([]*Table, error) {
		reads++
		return []*Table{ordersTable()}, nil
	}

	_, err := cat.Table("orders")
	if !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("the stale cached view should miss, got %v", err)
	}
	if !ConfirmMiss(context.Background(), cat, err) {
		t.Fatal("a cached view's miss MUST be confirmed; it does not reflect completed writes")
	}
	if reads != 1 {
		t.Fatalf("confirming reads = %d, want exactly 1 — a cached view is never pre-confirmed", reads)
	}
	// And the retry now resolves, which is the behavior the caller actually observes.
	if _, err := cat.Table("orders"); err != nil {
		t.Fatalf("after confirmation the table must resolve, got %v", err)
	}
	// Still bounded at one authoritative read per operation.
	_, err = cat.Table("missing")
	ConfirmMiss(context.Background(), cat, err)
	if reads != 1 {
		t.Fatalf("confirming reads = %d after a second miss, want it to stay at 1", reads)
	}
}
