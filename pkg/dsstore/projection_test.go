package dsstore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
)

// fix-query-projection — THE PAGING KEY IS INDEPENDENT OF THE CALLER'S PROJECTION.
//
// The compiled SELECT must carry the root table's primary key for every projection a
// caller can write, because the continuation token is minted from a result row. A
// projection that omitted a key column could not mint one, and an absent token means
// EXHAUSTED on this surface — so the defect served a bounded page while reporting it
// was the last, with no error anywhere.
//
// This is the layer where that was invisible: ORDER BY already appended the key from
// the catalog, the walk resumed correctly, and the only missing piece was in the
// SELECT list. Nothing about the emitted statement's behaviour reveals it, which is
// why the assertion has to be made against the statement itself.

// selectList returns the projection clause of a compiled statement.
func selectList(t *testing.T, sql string) string {
	t.Helper()
	const from = " FROM "
	i := strings.Index(sql, from)
	if !strings.HasPrefix(sql, "SELECT ") || i < 0 {
		t.Fatalf("compiled statement has no SELECT list:\n%s", sql)
	}
	return sql[len("SELECT "):i]
}

func TestProjectionAlwaysCarriesThePagingKey(t *testing.T) {
	res := testCatalog()
	for _, tc := range []struct {
		name string
		q    *Query
		// keys are the root primary-key columns, in key order, that must appear
		// aliased into the paging-key namespace.
		keys []string
	}{
		// The one shape that worked before this change, kept so a regression in the
		// other direction is caught too.
		{"empty select", &Query{Table: "orders"}, []string{"order_id"}},
		{"projection naming none of the key", &Query{Table: "orders", Select: []string{"total"}}, []string{"order_id"}},
		{"projection naming part of a composite key",
			&Query{Table: "line_items", Select: []string{"order_id"}}, []string{"order_id", "line_no"}},
		{"projection over a join, root key not projected", &Query{
			Table:  "orders",
			Select: []string{"line_items.total"},
			Joins:  []Join{mkJoin("line_items", "", "order_id", "order_id", false)},
		}, []string{"order_id"}},
		// A keyset walk mid-enumeration must keep minting tokens, or it ends one page
		// after it started.
		{"resumed page", &Query{Table: "orders", Select: []string{"total"}, After: []any{"o1"}}, []string{"order_id"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := CompileSelect(res, "e1", "acme.prod", tc.q)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			cols := selectList(t, stmt.SQL)
			for i, k := range tc.keys {
				want := QuoteColumn(PhysicalColumnName(k)) + " AS " + KeysetColumn(i)
				if !strings.Contains(cols, want) {
					t.Errorf("projection is missing the paging key %q; a token could not be minted from this result, and an empty token means EXHAUSTED:\n%s", want, cols)
				}
			}
			// The key is projected under the ALIAS and never left to be read under its
			// own name, or the handler could not tell it apart from a column the caller
			// projected.
			if n := strings.Count(cols, KeysetColumn(len(tc.keys)-1)); n != 1 {
				t.Errorf("paging key alias %s appears %d times, want exactly 1:\n%s", KeysetColumn(len(tc.keys)-1), n, cols)
			}
		})
	}
}

// The caller's own result columns are exactly what it asked for: the paging key is
// added under an alias, so no projected name changes and none is added.
func TestProjectionDoesNotWidenTheCallersColumns(t *testing.T) {
	stmt, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{
		Table: "orders", Select: []string{"total"},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	cols := strings.Split(selectList(t, stmt.SQL), ", ")
	if len(cols) != 2 {
		t.Fatalf("projected %d columns, want the caller's 1 plus 1 paging key: %v", len(cols), cols)
	}
	// Everything beyond the caller's own columns must be in the managed namespace, so
	// the handler can strip it and the caller can never receive it.
	for _, c := range cols[1:] {
		if !strings.Contains(c, managedColumnPrefix) {
			t.Errorf("projected %q, which is neither the caller's column nor a managed one; it would reach the caller as extra data", c)
		}
	}
}

// D3 — A RESULT THE RESPONSE SHAPE CANNOT REPRESENT IS REFUSED.
//
// A result row is a map keyed by result-column name, so two projected columns sharing
// a name cannot both survive: one is dropped and nothing in the response says which.
// The caller asked for both, so the request is invalid rather than the result partial.
func TestCollidingProjectionIsRefused(t *testing.T) {
	res := testCatalog()
	_, err := CompileSelect(res, "e1", "acme.prod", &Query{
		Table:  "orders",
		Select: []string{"orders.total", "line_items.total"},
		Joins:  []Join{mkJoin("line_items", "", "order_id", "order_id", false)},
	})
	if err == nil {
		t.Fatal("a projection naming the same column on two tables compiled; one of the two would be silently absent from every row")
	}
	if !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("err = %v, want ErrInvalidQuery", err)
	}
	// The refusal must name the ambiguity, or a caller cannot resolve it.
	for _, want := range []string{"orders.total", "line_items.total", `"total"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not name %s, so the caller cannot tell what collided: %v", want, err)
		}
	}
	// And it must leak nothing: no minted physical identifier, and no table outside
	// the caller's own dataset.
	if strings.Contains(err.Error(), physicalPrefix) {
		t.Errorf("refusal leaks a minted physical identifier: %v", err)
	}
	for _, leak := range []string{
		MintTableName("e1", "acme.prod", "orders"),
		MintTableName("e1", "acme.prod", "line_items"),
		MintTableName("e2", "other.ds", "orders"),
	} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("refusal leaks %q: %v", leak, err)
		}
	}

	// An unqualified name colliding with a qualified one is the same ambiguity and is
	// refused identically — the caller wrote `total`, meaning the root's.
	if _, err := CompileSelect(res, "e1", "acme.prod", &Query{
		Table:  "orders",
		Select: []string{"total", "line_items.total"},
		Joins:  []Join{mkJoin("line_items", "", "order_id", "order_id", false)},
	}); !errors.Is(err, ErrInvalidQuery) {
		t.Errorf("an unqualified/qualified collision was accepted: %v", err)
	}
}

// THE SAME column named twice is not a collision: both entries produce one result
// column holding one value, so nothing is dropped and nothing is ambiguous.
func TestRepeatedColumnIsNotACollision(t *testing.T) {
	for _, sel := range [][]string{
		{"total", "total"},
		{"total", "orders.total"},
	} {
		if _, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{Table: "orders", Select: sel}); err != nil {
			t.Errorf("Select %v was refused, but both entries name one column and lose nothing: %v", sel, err)
		}
	}
}

// D3, the half that must NOT be reported as the caller's error: the platform's own
// added column can never collide with a projected one.
//
// This is the shape the design singles out — a root keyed `order_id` joined to a
// table that also has `order_id`, projecting only the JOINED one. The caller's
// projection is unambiguous, and injecting the root key must not turn it into an
// error. The managed-namespace alias is what makes that structural rather than a
// comparison someone has to remember.
func TestInjectedKeyNeverCollidesWithTheCallersColumn(t *testing.T) {
	stmt, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{
		Table:  "orders",
		Select: []string{"line_items.order_id"},
		Joins:  []Join{mkJoin("line_items", "", "order_id", "order_id", false)},
	})
	if err != nil {
		t.Fatalf("an unambiguous projection was refused because the platform added a column of its own: %v", err)
	}
	cols := selectList(t, stmt.SQL)
	// The caller's column, under its own name, from the JOINED table.
	if !strings.Contains(cols, "j0.`order_id`,") && !strings.HasSuffix(cols, "j0.`order_id`") {
		t.Errorf("the caller's projected column is not in the result unqualified-aliased form:\n%s", cols)
	}
	// The root's key, under the alias — same underlying name, no ambiguity.
	if !strings.Contains(cols, "r0.`order_id` AS "+KeysetColumn(0)) {
		t.Errorf("the root paging key is missing or unaliased:\n%s", cols)
	}
}

// §1.4 — WHY the collision is refused rather than served, observed rather than
// assumed.
//
// D3 rests on a claim about the backend and the row representation: two result columns
// sharing a name cannot both survive, because a row is a map keyed by result name.
// This is that claim measured on a real Spanner, using a statement the compiler will
// no longer emit — the only way to see what the refusal is protecting against, since
// the compiler now refuses the request before it reaches the backend.
//
// The finding: Spanner returns BOTH columns, under one name, and rowToMap keeps the
// LAST. So the loss is the platform's, not the backend's, and it is silent — which is
// what makes InvalidArgument the right answer rather than a documented "last one
// wins".
func TestEmuDuplicateResultNameKeepsOnlyOneColumn(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	orders := declareOrders(t, s, "e1", "acme.prod")

	items := &TableDecl{
		Name: "line_items",
		Columns: []ColumnDecl{
			{Name: "order_id", Type: TypeString},
			{Name: "line_no", Type: TypeInt64},
			{Name: "total", Type: TypeInt64, Nullable: true},
		},
		PrimaryKey: []string{"order_id", "line_no"},
	}
	if err := ValidateTableDecl(items, 0); err != nil {
		t.Fatalf("validate: %v", err)
	}
	itemsPhysical := MintTableName("e1", "acme.prod", items.Name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare line_items", []string{CreateTableDDL(itemsPhysical, items, nil)}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	itemsTable := &Table{EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: items.Name,
		PhysicalName: itemsPhysical, PrimaryKey: items.PrimaryKey, Status: SchemaReady, Columns: items.Columns}
	if err := s.RecordTable(ctx, itemsTable); err != nil {
		t.Fatalf("record: %v", err)
	}
	res := NewResolver([]*Table{orders, itemsTable})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o1", "customer_id": "c1", "total": int64(100)}},
		{Table: "line_items", Type: OpInsert, Row: map[string]any{"order_id": "o1", "line_no": int64(1), "total": int64(7)}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The statement the compiler used to emit for Select ["orders.total",
	// "line_items.total"]. Hand-built because CompileSelect now refuses it; still
	// clamped, since the point is the result shape and not a way around the clamp.
	stmt := spanner.Statement{
		SQL: "SELECT r0.total, j0.total FROM " + orders.PhysicalName + " AS r0" +
			" JOIN " + itemsPhysical + " AS j0 ON r0.order_id = j0.order_id" +
			" AND j0.EnterpriseId = @e AND j0.DatasetId = @d" +
			" WHERE r0.EnterpriseId = @e AND r0.DatasetId = @d",
		Params: map[string]any{"e": "e1", "d": "acme.prod"},
	}
	iter := s.sc.Single().Query(ctx, stmt)
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("duplicate-name query: %v", err)
	}
	// Spanner itself is fine with it: two result columns, both named "total".
	names := row.ColumnNames()
	if len(names) != 2 || names[0] != "total" || names[1] != "total" {
		t.Fatalf("result column names = %v, want two columns both called total", names)
	}
	m, err := rowToMap(row)
	if err != nil {
		t.Fatalf("rowToMap: %v", err)
	}
	// And here is the loss: one key, so one of the two values is gone.
	if len(m) != 1 {
		t.Fatalf("rowToMap produced %d keys from 2 result columns, want 1 — if this is no longer true, D3's refusal can be replaced by returning both", len(m))
	}
	got := m["total"]
	if got.Null || got.Type != TypeInt64 {
		t.Fatalf("unexpected total value: %+v", got)
	}
	// Which one survives is the documented observation. 7 is line_items.total, the
	// SECOND projected column: the last one wins. Nothing in the response would have
	// told a caller that orders.total (100) was discarded.
	if got.Int64 != 7 {
		t.Errorf("the surviving value is %d; this test records the observed behaviour, so update the comment (and D3) rather than the platform if Spanner's ordering changed", got.Int64)
	}
}

// A logical column can never be named into the paging-key namespace, which is what
// lets the handler strip by name without risk of removing a caller's column.
func TestPagingKeyNamespaceIsClosedToCallers(t *testing.T) {
	for i := 0; i < 3; i++ {
		if err := ValidateLogicalName("column", KeysetColumn(i)); err == nil {
			t.Errorf("a caller may declare a column named %q, which the handler would strip from every result", KeysetColumn(i))
		}
	}
}
