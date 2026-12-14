package services

import (
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/dsstore"
)

// fix-query-projection §3 / §5 — THE HANDLER HALF.
//
// The compiler now projects the paging key from the catalog (see the dsstore
// projection tests); these are the two things the handler owes on top of that: it
// mints the token from the key the compiler projected, and it removes that key from
// every row so a caller receives exactly the columns it asked for.
//
// The failure these pin used to be swallowed. `encodeCursor` returned an error, the
// caller of it discarded the error, and `next_page_token` stayed empty — which is the
// wire signal for EXHAUSTED. A test at this layer is what the change was missing:
// the store-level pagination test hand-rolls the trim-and-resume logic and never
// calls encodeCursor at all.

// strVal builds a result value the way Spanner hands one back, so a row assembled in
// a test decodes through exactly the path a real one does.
func strVal(s string) dsstore.ColumnValue {
	return dsstore.ColumnValue{Type: dsstore.TypeString, String: s}
}

func intVal(n int64) dsstore.ColumnValue {
	return dsstore.ColumnValue{Type: dsstore.TypeInt64, Int64: n}
}

// ordersTable is a single-key table; lineItemsTable is composite, so the positional
// paging key is exercised at both arities.
func ordersTable() *dsstore.Table {
	return &dsstore.Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "orders",
		Status:     dsstore.SchemaReady,
		PrimaryKey: []string{"order_id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "order_id", Type: dsstore.TypeString},
			{Name: "total", Type: dsstore.TypeInt64, Nullable: true},
		},
	}
}

func lineItemsTable() *dsstore.Table {
	return &dsstore.Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "line_items",
		Status:     dsstore.SchemaReady,
		PrimaryKey: []string{"order_id", "line_no"},
		Columns: []dsstore.ColumnDecl{
			{Name: "order_id", Type: dsstore.TypeString},
			{Name: "line_no", Type: dsstore.TypeInt64},
		},
	}
}

// rootOrdering resolves the ordering of an unordered, unjoined query over tbl: the
// root primary key, ascending, which is what every walk carried before
// fix-keyset-order-agreement and what most still do.
func rootOrdering(t *testing.T, tbl *dsstore.Table, joined ...*dsstore.Table) *dsstore.Ordering {
	t.Helper()
	return orderingOf(t, &dsstore.Query{Table: tbl.LogicalName}, append([]*dsstore.Table{tbl}, joined...)...)
}

// orderingOf resolves q's ordering over the given tables, as the handler does.
func orderingOf(t *testing.T, q *dsstore.Query, tables ...*dsstore.Table) *dsstore.Ordering {
	t.Helper()
	ord, err := dsstore.ResolveOrdering(dsstore.NewResolver(tables), q)
	if err != nil {
		t.Fatalf("resolve ordering: %v", err)
	}
	return ord
}

// The token is minted from the paging key the compiler projected, NOT from whatever
// the caller happened to select. A row carrying only a non-key column still mints.
func TestEncodeCursorUsesThePagingKey(t *testing.T) {
	row := map[string]dsstore.ColumnValue{
		"total":                 intVal(340),
		dsstore.KeysetColumn(0): strVal("o7"),
	}
	tok, err := encodeCursor(row, rootOrdering(t, ordersTable()))
	if err != nil {
		t.Fatalf("a row projecting no key column could not mint a token: %v", err)
	}
	if tok == "" {
		t.Fatal("minted an empty token, which is the wire signal for EXHAUSTED")
	}
	key, err := decodeCursor(tok, rootOrdering(t, ordersTable()))
	if err != nil {
		t.Fatalf("the minted token does not decode: %v", err)
	}
	if len(key) != 1 || key[0] != "o7" {
		t.Fatalf("token carries %v, want the last row's key [o7]", key)
	}
}

// A composite key is minted in KEY ORDER, which is what the cursor's row-value
// comparison requires: reversed, the walk would resume at the wrong place.
func TestEncodeCursorPreservesCompositeKeyOrder(t *testing.T) {
	row := map[string]dsstore.ColumnValue{
		dsstore.KeysetColumn(0): strVal("o7"),
		dsstore.KeysetColumn(1): intVal(3),
	}
	tok, err := encodeCursor(row, rootOrdering(t, lineItemsTable()))
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	key, err := decodeCursor(tok, rootOrdering(t, lineItemsTable()))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(key) != 2 {
		t.Fatalf("token carries %d values, want 2", len(key))
	}
	if key[0] != "o7" {
		t.Errorf("first key value = %v, want o7 (primary-key order)", key[0])
	}
	// The VALUE and its TYPE both round-trip. This assertion used to accept either
	// float64 or int64, because the key was decoded as whatever json.Unmarshal
	// produced; add-commit-preconditions §7 decodes it against the column's declared
	// type instead, so an INT64 key is int64 and is bound against an INT64 column
	// without coercion. See datacursor_test.go for why the loose form was lossy.
	n, ok := key[1].(int64)
	if !ok {
		t.Fatalf("second key value = %#v (%T), want an int64", key[1], key[1])
	}
	if n != 3 {
		t.Errorf("second key value = %d, want 3", n)
	}
}

// §3.3 — an unmintable token is an ERROR, pinned here so the swallow cannot come
// back. A row missing the paging key is a platform defect, and the handler's job is
// to say so rather than emit an empty token the caller reads as exhaustion.
func TestEncodeCursorErrorsWhenThePagingKeyIsAbsent(t *testing.T) {
	// Present under its OWN name but not the alias: exactly what a result looked like
	// before the compiler projected the key, and it must not be accepted, or the two
	// mechanisms would silently disagree about where the key comes from.
	row := map[string]dsstore.ColumnValue{"order_id": strVal("o7"), "total": intVal(340)}
	if _, err := encodeCursor(row, rootOrdering(t, ordersTable())); err == nil {
		t.Fatal("minted a token from a row carrying no paging key; the walk would resume from a value the compiler never projected")
	}
	// A partially-present composite key is equally unusable.
	partial := map[string]dsstore.ColumnValue{dsstore.KeysetColumn(0): strVal("o7")}
	if _, err := encodeCursor(partial, rootOrdering(t, lineItemsTable())); err == nil {
		t.Fatal("minted a token from half a composite key")
	}
}

// §5.2 — the response carries EXACTLY the caller's columns. A future change cannot
// start leaking the paging key back to callers without this failing.
func TestStripKeysetColumnsLeavesOnlyTheCallersColumns(t *testing.T) {
	rows := []map[string]dsstore.ColumnValue{
		{"total": intVal(340), dsstore.KeysetColumn(0): strVal("o1")},
		{"total": intVal(50), dsstore.KeysetColumn(0): strVal("o2")},
	}
	stripKeysetColumns(rows)
	for i, r := range rows {
		if len(r) != 1 {
			t.Errorf("row %d has %d columns after stripping, want only the caller's 1: %v", i, len(r), keysOf(r))
		}
		if _, ok := r["total"]; !ok {
			t.Errorf("row %d lost the caller's own column: %v", i, keysOf(r))
		}
		for k := range r {
			if strings.HasPrefix(k, "jennah_") {
				t.Errorf("row %d still carries the platform column %q; the enumeration mechanism is visible as data", i, k)
			}
		}
	}
}

// A caller's column that merely SHARES a name with the root's key survives stripping,
// because what is removed is the alias and never the name. This is the join shape
// from D3 seen from the handler's side.
func TestStripKeysetColumnsKeepsACallerColumnNamedLikeTheKey(t *testing.T) {
	rows := []map[string]dsstore.ColumnValue{{
		"order_id":              strVal("li-owned"), // the JOINED table's column
		dsstore.KeysetColumn(0): strVal("o1"),       // the root's key
	}}
	stripKeysetColumns(rows)
	if len(rows[0]) != 1 {
		t.Fatalf("row has %d columns, want 1: %v", len(rows[0]), keysOf(rows[0]))
	}
	got, ok := rows[0]["order_id"]
	if !ok {
		t.Fatal("the caller's own order_id was stripped along with the paging key")
	}
	if got.String != "li-owned" {
		t.Errorf("order_id = %q, want the joined table's value; the paging key overwrote the caller's column",
			got.String)
	}
}

func keysOf(m map[string]dsstore.ColumnValue) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
