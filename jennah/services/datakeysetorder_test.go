package services

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/dsstore"
)

// fix-keyset-order-agreement §4: THE TOKEN CARRIES THE ORDERING, AND IS BOUND TO IT.

func nullVal(typ string) dsstore.ColumnValue {
	return dsstore.ColumnValue{Type: typ, Null: true}
}

// legacyToken builds a token in the pre-binding format, by hand, so it is the old
// wire bytes and not a re-derivation of what the code now emits.
func legacyToken(t *testing.T, key ...any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"k": key})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// customersTable is keyed by customer_id alone, so joining it on customer_id is
// many-to-one and contributes nothing to the ordering.
func customersTable() *dsstore.Table {
	return &dsstore.Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "customers",
		Status:     dsstore.SchemaReady,
		PrimaryKey: []string{"customer_id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "customer_id", Type: dsstore.TypeString},
			{Name: "email", Type: dsstore.TypeString, Nullable: true},
		},
	}
}

// ordersWithCustomer is ordersTable plus the column the customers join reads.
func ordersWithCustomer() *dsstore.Table {
	o := ordersTable()
	o.Columns = append(o.Columns, dsstore.ColumnDecl{Name: "customer_id", Type: dsstore.TypeString, Nullable: true})
	return o
}

// claimsTable is the prod `claims` shape: a three-column key of mixed type.
func claimsTable() *dsstore.Table {
	return &dsstore.Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "claims",
		Status:     dsstore.SchemaReady,
		PrimaryKey: []string{"repo_id", "pr", "head_sha"},
		Columns: []dsstore.ColumnDecl{
			{Name: "repo_id", Type: dsstore.TypeInt64},
			{Name: "pr", Type: dsstore.TypeInt64},
			{Name: "head_sha", Type: dsstore.TypeString},
		},
	}
}

func join(table, left, right string) dsstore.Join {
	j := dsstore.Join{Table: table, RightColumn: right}
	j.Left.Column = left
	return j
}

// §4.1: one value per ordering term, each typed against its own column, NULL
// included.
func TestCursorRoundTripsAWideOrderingWithNulls(t *testing.T) {
	tbl := &dsstore.Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "tasks",
		Status:     dsstore.SchemaReady,
		PrimaryKey: []string{"task_id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "task_id", Type: dsstore.TypeInt64},
			{Name: "owner", Type: dsstore.TypeString, Nullable: true},
			{Name: "score", Type: dsstore.TypeFloat64, Nullable: true},
		},
	}
	ord := orderingOf(t, &dsstore.Query{Table: "tasks", OrderBy: []dsstore.OrderBy{
		{Column: "owner", Descending: true}, {Column: "score"},
	}}, tbl)
	row := map[string]dsstore.ColumnValue{
		dsstore.KeysetColumn(0): nullVal(dsstore.TypeString),
		dsstore.KeysetColumn(1): floatVal(0.5),
		dsstore.KeysetColumn(2): intVal(1<<53 + 1),
	}
	tok, err := encodeCursor(row, ord)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	key, err := decodeCursor(tok, ord)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(key) != 3 || key[0] != nil || key[1] != 0.5 || key[2] != int64(1<<53+1) {
		t.Fatalf("round trip = %#v, want [nil 0.5 %d]", key, int64(1<<53+1))
	}
	// A NULL for a term that cannot hold one is not a position this walk minted.
	raw, _ := base64.RawURLEncoding.DecodeString(tok)
	forged := bytes.Replace(raw, []byte(`9007199254740993`), []byte(`null`), 1)
	if _, err := decodeCursor(base64.RawURLEncoding.EncodeToString(forged), ord); err == nil {
		t.Error("decoded a NULL for the NOT NULL key term")
	}
}

// §4.2: a token replayed under a different ordering or join list is refused, in
// terms that name nothing the caller did not supply.
func TestCursorReplayedUnderAnotherShapeIsRefused(t *testing.T) {
	orders, lines := ordersTable(), lineItemsTable()
	ordered := &dsstore.Query{Table: "orders", OrderBy: []dsstore.OrderBy{{Column: "total"}}}
	tok, err := encodeCursor(map[string]dsstore.ColumnValue{
		dsstore.KeysetColumn(0): intVal(5),
		dsstore.KeysetColumn(1): strVal("o3"),
	}, orderingOf(t, ordered, orders))
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if _, err := decodeCursor(tok, orderingOf(t, ordered, orders)); err != nil {
		t.Fatalf("the token does not resume the query that minted it: %v", err)
	}
	for name, q := range map[string]*dsstore.Query{
		"order_by reversed": {Table: "orders", OrderBy: []dsstore.OrderBy{{Column: "total", Descending: true}}},
		"order_by dropped":  {Table: "orders"},
		"join added": {Table: "orders", OrderBy: []dsstore.OrderBy{{Column: "total"}},
			Joins: []dsstore.Join{join("line_items", "order_id", "order_id")}},
	} {
		t.Run(name, func(t *testing.T) {
			ord := orderingOf(t, q, orders, lines)
			_, err := decodeCursor(tok, ord)
			if !errors.Is(err, errCursorShape) {
				t.Fatalf("decode under %s: err = %v, want errCursorShape", name, err)
			}
			msg := resumeAt(q, tok, ord).Error()
			for _, leak := range []string{dsstore.MintTableName("e1", "acme.prod", "orders"), "jennah_", "t_"} {
				if strings.Contains(msg, leak) {
					t.Errorf("refusal %q discloses %q", msg, leak)
				}
			}
		})
	}
}

// §4.2a: a pre-binding token is accepted exactly where its values are the ordering
// tuple, and refused everywhere else.
func TestLegacyCursorAcceptedOnlyUnderTheRootKey(t *testing.T) {
	orders, lines, customers := ordersWithCustomer(), lineItemsTable(), customersTable()
	for _, tc := range []struct {
		name   string
		q      *dsstore.Query
		key    []any
		accept bool
	}{
		{"no order_by", &dsstore.Query{Table: "orders"}, []any{"o7"}, true},
		{"order_by the leading key column ascending",
			&dsstore.Query{Table: "line_items", OrderBy: []dsstore.OrderBy{{Column: "order_id"}}}, []any{"o7", 3}, true},
		{"many-to-one join",
			&dsstore.Query{Table: "orders", Joins: []dsstore.Join{join("customers", "customer_id", "customer_id")}}, []any{"o7"}, true},
		{"composite key, the prod claims shape", &dsstore.Query{Table: "claims"}, []any{12, 7, "abc"}, true},
		{"non-key order_by",
			&dsstore.Query{Table: "orders", OrderBy: []dsstore.OrderBy{{Column: "total"}}}, []any{"o7"}, false},
		{"root key descending",
			&dsstore.Query{Table: "orders", OrderBy: []dsstore.OrderBy{{Column: "order_id", Descending: true}}}, []any{"o7"}, false},
		{"fan-out join",
			&dsstore.Query{Table: "orders", Joins: []dsstore.Join{join("line_items", "order_id", "order_id")}}, []any{"o7"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ord := orderingOf(t, tc.q, orders, lines, customers, claimsTable())
			key, err := decodeCursor(legacyToken(t, tc.key...), ord)
			if !tc.accept {
				if !errors.Is(err, errCursorLegacyShape) {
					t.Fatalf("legacy token: err = %v, want errCursorLegacyShape", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("legacy token refused where its values are the ordering: %v", err)
			}
			// It resumes: the decoded key compiles into the query's resume predicate.
			q := *tc.q
			q.After = key
			if _, err := dsstore.CompileSelect(dsstore.NewResolver([]*dsstore.Table{orders, lines, customers, claimsTable()}),
				"e1", "acme.prod", &q); err != nil {
				t.Fatalf("decoded legacy key does not compile into a resume: %v", err)
			}
		})
	}
	// The composite key decodes against its declared types, not as JSON produced it.
	key, err := decodeCursor(legacyToken(t, 12, 7, "abc"), rootOrdering(t, claimsTable()))
	if err != nil || key[0] != int64(12) || key[1] != int64(7) || key[2] != "abc" {
		t.Fatalf("claims legacy token = %#v, %v; want [12 7 abc] typed int64, int64, string", key, err)
	}
}

// preBindingDecode is decodeCursor as it stood before the shape binding: the "k"
// array, read with UseNumber, checked against the primary key's arity. It is what a
// rollback runs a new token through.
func preBindingDecode(t *testing.T, tok string, pkLen int) ([]any, bool) {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	var c struct {
		Key []any `json:"k"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&c); err != nil {
		t.Fatalf("the pre-binding decoder cannot parse a new token: %v", err)
	}
	return c.Key, len(c.Key) == pkLen
}

// §4.2b: rollback safety: the build before reads a new root-key token as it would
// its own, and refuses a new token minted under a non-key ordering on arity.
func TestRollbackDecoderResumesARootKeyToken(t *testing.T) {
	lines := lineItemsTable()
	tok, err := encodeCursor(map[string]dsstore.ColumnValue{
		dsstore.KeysetColumn(0): strVal("o7"),
		dsstore.KeysetColumn(1): intVal(3),
	}, rootOrdering(t, lines))
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	key, ok := preBindingDecode(t, tok, len(lines.PrimaryKey))
	if !ok || key[0] != "o7" || key[1] != json.Number("3") {
		t.Fatalf("pre-binding decode of a new root-key token = %#v (arity ok %v), want [o7 3]", key, ok)
	}

	orders := ordersTable()
	ordered, err := encodeCursor(map[string]dsstore.ColumnValue{
		dsstore.KeysetColumn(0): intVal(5),
		dsstore.KeysetColumn(1): strVal("o3"),
	}, orderingOf(t, &dsstore.Query{Table: "orders", OrderBy: []dsstore.OrderBy{{Column: "total", Descending: true}}}, orders))
	if err != nil {
		t.Fatalf("mint ordered: %v", err)
	}
	if _, ok := preBindingDecode(t, ordered, len(orders.PrimaryKey)); ok {
		t.Fatal("the pre-binding decoder's arity check accepts a token minted under a non-key ordering")
	}
}

// §4.3: the strip follows the row, so a wider ordering is stripped whole.
func TestStripKeysetColumnsRemovesAWideOrdering(t *testing.T) {
	rows := []map[string]dsstore.ColumnValue{{
		"order_id":              strVal("o1"),
		dsstore.KeysetColumn(0): intVal(40), // total, ordered by and not projected
		dsstore.KeysetColumn(1): strVal("o1"),
		dsstore.KeysetColumn(2): intVal(2), // a fan-out join's key
	}}
	stripKeysetColumns(rows)
	if len(rows[0]) != 1 {
		t.Fatalf("row has %v after stripping, want only order_id", keysOf(rows[0]))
	}
}
