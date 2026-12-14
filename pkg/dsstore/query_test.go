package dsstore

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
)

// TestCompilerAlwaysClamps and its neighbours are the ADVERSARIAL TEST that pays
// for query.go's exemption from the static tenancy scan (see exemptFiles).
//
// The scan can verify a literal statement carries the clamp. It cannot verify a
// compiler, so these assert what it would have: that no reachable combination of
// caller input produces a statement missing a clamp on any table pattern, and that
// nothing but catalog-minted identifiers reaches query text.

func testCatalog() Resolver {
	orders := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "orders",
		PhysicalName: MintTableName("e1", "acme.prod", "orders"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"order_id"},
		Columns: []ColumnDecl{
			{Name: "order_id", Type: TypeString},
			{Name: "customer_id", Type: TypeString, Nullable: true},
			{Name: "total", Type: TypeInt64, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 8},
		},
	}
	customers := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "customers",
		PhysicalName: MintTableName("e1", "acme.prod", "customers"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"customer_id"},
		Columns: []ColumnDecl{
			{Name: "customer_id", Type: TypeString},
			{Name: "email", Type: TypeString, Nullable: true},
		},
	}
	// line_items exists for the projection cases (fix-query-projection). It is shaped
	// to carry all three at once: a COMPOSITE primary key, a column named like the
	// root table's own key (order_id), and a column named like an ordinary root column
	// (total). The last two are the collision fixtures — one that must be refused as
	// the caller's ambiguity, one that must never be reported as one.
	lineItems := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "line_items",
		PhysicalName: MintTableName("e1", "acme.prod", "line_items"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"order_id", "line_no"},
		Columns: []ColumnDecl{
			{Name: "order_id", Type: TypeString},
			{Name: "line_no", Type: TypeInt64},
			{Name: "total", Type: TypeInt64, Nullable: true},
		},
	}
	return NewResolver([]*Table{orders, customers, lineItems})
}

// aliasRe finds every table pattern the compiler emitted: "<physical> AS <alias>".
var aliasRe = regexp.MustCompile(`\b(t_[a-z0-9_]+) AS ([a-z]\d+)\b`)

// assertClamped is the core assertion: EVERY table pattern in the statement
// carries both clamps against BOUND parameters.
func assertClamped(t *testing.T, sql string, params map[string]any) {
	t.Helper()
	patterns := aliasRe.FindAllStringSubmatch(sql, -1)
	if len(patterns) == 0 {
		t.Fatalf("no table pattern found in emitted SQL; the guard verified nothing:\n%s", sql)
	}
	for _, m := range patterns {
		alias := m[2]
		for _, key := range []string{"EnterpriseId", "DatasetId"} {
			re := regexp.MustCompile(regexp.QuoteMeta(alias+"."+key) + `\s*=\s*@(\w+)`)
			cm := re.FindStringSubmatch(sql)
			if cm == nil {
				t.Errorf("table pattern %q (alias %s) is not clamped on %s:\n%s", m[1], alias, key, sql)
				continue
			}
			if _, bound := params[cm[1]]; !bound {
				t.Errorf("clamp %s.%s binds @%s, which is not in Params:\n%s", alias, key, cm[1], sql)
			}
		}
	}
}

// assertNoCallerStrings asserts that no caller-supplied VALUE appears in query
// text — every one must have bound as a parameter instead.
func assertNoCallerStrings(t *testing.T, sql string, values ...string) {
	t.Helper()
	for _, v := range values {
		if strings.Contains(sql, v) {
			t.Errorf("caller value %q reached query text; it must bind as a parameter:\n%s", v, sql)
		}
	}
}

func TestCompilerAlwaysClamps(t *testing.T) {
	res := testCatalog()
	for _, tc := range []struct {
		name string
		q    *Query
	}{
		{"bare select", &Query{Table: "orders"}},
		{"projection", &Query{Table: "orders", Select: []string{"order_id", "total"}}},
		{"predicates", &Query{Table: "orders", Where: []Predicate{
			{Column: "customer_id", Op: OpEquals, Value: "c1"},
			{Column: "total", Op: OpGreaterThanOrEqual, Value: int64(100)},
		}}},
		{"ordering and limit", &Query{Table: "orders", OrderBy: []OrderBy{{Column: "total", Descending: true}}, Limit: 25}},
		{"keyset cursor", &Query{Table: "orders", After: []any{"order-9"}}},
		// The join cases matter most: the root's clamp LOOKS like it covers the
		// statement and does not.
		{"inner join", &Query{Table: "orders", Joins: []Join{mkJoin("customers", "", "customer_id", "customer_id", false)}}},
		{"left join", &Query{Table: "orders", Joins: []Join{mkJoin("customers", "", "customer_id", "customer_id", true)}}},
		{"join with predicate on the joined table", &Query{
			Table: "orders",
			Joins: []Join{mkJoin("customers", "", "customer_id", "customer_id", false)},
			Where: []Predicate{{Table: "customers", Column: "email", Op: OpEquals, Value: "a@b.c"}},
		}},
		{"everything at once", &Query{
			Table:   "orders",
			Select:  []string{"order_id", "customers.email"},
			Joins:   []Join{mkJoin("customers", "", "customer_id", "customer_id", true)},
			Where:   []Predicate{{Column: "total", Op: OpLessThan, Value: int64(50)}},
			OrderBy: []OrderBy{{Column: "total"}},
			Limit:   10,
			// One value per ordering term: total, then the root key.
			After: []any{int64(40), "order-1"},
		}},
		// The resume forms fix-keyset-order-agreement added: the unrolled disjunction,
		// its NULL-aware steps, and a fan-out join's key in the cursor.
		{"ordered cursor", &Query{Table: "orders", OrderBy: []OrderBy{{Column: "total", Descending: true}},
			After: []any{int64(7), "order-9"}}},
		{"ordered cursor at a NULL", &Query{Table: "orders", OrderBy: []OrderBy{{Column: "total"}},
			After: []any{nil, "order-9"}}},
		{"fan-out join cursor", &Query{Table: "orders",
			Joins: []Join{mkJoin("line_items", "", "order_id", "order_id", true)},
			After: []any{"order-9", "order-1", int64(3)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := CompileSelect(res, "e1", "acme.prod", tc.q)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			assertClamped(t, stmt.SQL, stmt.Params)
			assertNoCallerStrings(t, stmt.SQL, "c1", "a@b.c", "order-9", "order-1")
		})
	}
}

// A LEFT JOIN's clamp must sit in the ON clause. In the WHERE it would discard
// unmatched left rows and silently turn the outer join into an inner one.
func TestLeftJoinClampIsInTheOnClause(t *testing.T) {
	stmt, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{
		Table: "orders",
		Joins: []Join{mkJoin("customers", "", "customer_id", "customer_id", true)},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	on := stmt.SQL[strings.Index(stmt.SQL, " ON "):]
	if i := strings.Index(on, " WHERE "); i >= 0 {
		on = on[:i]
	}
	if !strings.Contains(on, "j0.EnterpriseId") || !strings.Contains(on, "j0.DatasetId") {
		t.Errorf("the joined table's clamp is not in the ON clause; a LEFT JOIN would become an INNER JOIN:\n%s", stmt.SQL)
	}
}

// The compiler mutates and delete paths are clamped too. A DELETE that lost its
// clamp would be the single most destructive bug the surface can have.
func TestMutatingStatementsAreClamped(t *testing.T) {
	res := testCatalog()

	del, err := CompileDelete(res, "e1", "acme.prod", "orders", []Predicate{{Column: "customer_id", Op: OpEquals, Value: "c1"}})
	if err != nil {
		t.Fatalf("compile delete: %v", err)
	}
	assertClamped(t, del.SQL, del.Params)
	assertNoCallerStrings(t, del.SQL, "c1")

	// Even a DELETE with NO predicate stays inside the slice.
	bare, err := CompileDelete(res, "e1", "acme.prod", "orders", nil)
	if err != nil {
		t.Fatalf("compile bare delete: %v", err)
	}
	assertClamped(t, bare.SQL, bare.Params)

	upd, err := CompileUpdate(res, "e1", "acme.prod", "orders",
		map[string]any{"total": int64(5)}, nil, []Predicate{{Column: "order_id", Op: OpEquals, Value: "o1"}})
	if err != nil {
		t.Fatalf("compile update: %v", err)
	}
	assertClamped(t, upd.SQL, upd.Params)
	assertNoCallerStrings(t, upd.SQL, "o1")
}

// A caller must not be able to write a clamp column: that is the one write the
// clamp cannot catch, because the statement's WHERE is satisfied before the SET
// moves the row out of its own slice.
func TestUpdateRefusesClampColumns(t *testing.T) {
	res := testCatalog()
	for _, col := range []string{"EnterpriseId", "DatasetId", "enterpriseid", "datasetid"} {
		if _, err := CompileUpdate(res, "e1", "acme.prod", "orders", map[string]any{col: "x"}, nil, nil); err == nil {
			t.Errorf("update accepted an assignment to clamp column %q", col)
		}
	}
}

// An uncataloged identifier is a typed refusal, never a fallthrough that would let
// the caller's string reach query text. This is the injection surface, closed.
func TestUncatalogedIdentifiersAreRefused(t *testing.T) {
	res := testCatalog()
	crafted := "orders WHERE 1=1 OR ''='"
	for _, tc := range []struct {
		name string
		q    *Query
		want error
	}{
		{"crafted table", &Query{Table: crafted}, ErrTableNotFound},
		{"unknown table", &Query{Table: "secrets"}, ErrTableNotFound},
		{"crafted column in projection", &Query{Table: "orders", Select: []string{"total, (SELECT 1)"}}, ErrColumnNotFound},
		{"unknown column in projection", &Query{Table: "orders", Select: []string{"password"}}, ErrColumnNotFound},
		{"unknown column in predicate", &Query{Table: "orders", Where: []Predicate{{Column: "password", Op: OpEquals, Value: 1}}}, ErrColumnNotFound},
		{"unknown column in order by", &Query{Table: "orders", OrderBy: []OrderBy{{Column: "password"}}}, ErrColumnNotFound},
		{"predicate on a table not in the query", &Query{Table: "orders", Where: []Predicate{{Table: "customers", Column: "email", Op: OpEquals, Value: "x"}}}, ErrInvalidQuery},
		{"join to an unknown table", &Query{Table: "orders", Joins: []Join{mkJoin("secrets", "", "customer_id", "id", false)}}, ErrTableNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := CompileSelect(res, "e1", "acme.prod", tc.q)
			if err == nil {
				t.Fatalf("compiled a query naming an uncataloged identifier:\n%s", stmt.SQL)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// An operator outside the closed set is refused rather than defaulted to equality:
// a filter that quietly means something else returns a plausible result that is
// wrong.
func TestUnsupportedOperatorsAreRefused(t *testing.T) {
	res := testCatalog()
	for _, op := range []Operator{"!=", "<>", "LIKE", "IN", "OR 1=1 --", ""} {
		if _, err := CompileSelect(res, "e1", "acme.prod", &Query{
			Table: "orders", Where: []Predicate{{Column: "total", Op: op, Value: 1}},
		}); err == nil {
			t.Errorf("compiler accepted operator %q", op)
		}
	}
}

// The keyset cursor NARROWS within the clamp and never replaces it.
func TestCursorCannotReplaceTheClamp(t *testing.T) {
	res := testCatalog()
	stmt, err := CompileSelect(res, "e1", "acme.prod", &Query{Table: "orders", After: []any{"o1"}})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	assertClamped(t, stmt.SQL, stmt.Params)
	// A cursor of the wrong arity is refused rather than partially applied.
	if _, err := CompileSelect(res, "e1", "acme.prod", &Query{Table: "orders", After: []any{"o1", "extra"}}); err == nil {
		t.Error("accepted a cursor whose arity does not match the primary key")
	}
}

// Ordering always ends with the primary key, or a keyset walk could skip or repeat
// rows across pages when two rows tie on the caller's sort column.
func TestOrderingIsTotal(t *testing.T) {
	stmt, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{
		Table: "orders", OrderBy: []OrderBy{{Column: "total", Descending: true}},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	order := stmt.SQL[strings.Index(stmt.SQL, " ORDER BY "):]
	if !strings.Contains(order, "order_id") {
		t.Errorf("ORDER BY does not end with the primary key; a keyset walk would not be total:\n%s", order)
	}
}

// The default projection omits vector columns: they are large and almost never
// wanted, so including them by default would make the common read expensive.
func TestDefaultProjectionOmitsVectors(t *testing.T) {
	stmt, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{Table: "orders"})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if strings.Contains(stmt.SQL, "embedding") {
		t.Errorf("default projection includes the vector column:\n%s", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "order_id") {
		t.Errorf("default projection is missing an ordinary column:\n%s", stmt.SQL)
	}
}

// Two datasets sharing one database compile to DIFFERENT physical tables, so the
// packing model cannot alias one tenant's table onto another's.
func TestDifferentDatasetsCompileToDifferentTables(t *testing.T) {
	a, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{Table: "orders"})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	// A second dataset's catalog holds its own minted physical name.
	other := NewResolver([]*Table{{
		EnterpriseID: "e2", DatasetID: "other.ds", LogicalName: "orders",
		PhysicalName: MintTableName("e2", "other.ds", "orders"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"order_id"},
		Columns:      []ColumnDecl{{Name: "order_id", Type: TypeString}},
	}})
	b, err := CompileSelect(other, "e2", "other.ds", &Query{Table: "orders"})
	if err != nil {
		t.Fatalf("compile other: %v", err)
	}
	if strings.Contains(a.SQL, "FROM ") && strings.Contains(b.SQL, "FROM ") {
		fa := a.SQL[strings.Index(a.SQL, "FROM "):]
		fb := b.SQL[strings.Index(b.SQL, "FROM "):]
		if fa == fb {
			t.Errorf("two datasets' \"orders\" compiled to the same physical table:\n%s", fa)
		}
	}
}

func mkJoin(table, leftTable, leftCol, rightCol string, outer bool) Join {
	j := Join{Table: table, RightColumn: rightCol, LeftOuter: outer}
	j.Left.Table = leftTable
	j.Left.Column = leftCol
	return j
}

// §7.3 — NO PER-ROW PREDICATE IS EVER INJECTED.
//
// The owner-column predicate was removed rather than deferred (design D7), so this
// asserts the removal held: for a query naming no predicates, the WHERE is EXACTLY
// the tenancy clamp and nothing else. Asserting the whole clause rather than
// scanning for a forbidden substring is what makes it a real guard — it catches any
// injected term, not only one that happens to be named "owner".
func TestNoPerRowPredicateIsInjected(t *testing.T) {
	res := testCatalog()
	for _, tc := range []struct {
		name string
		sql  func() (spanner.Statement, error)
	}{
		{"select", func() (spanner.Statement, error) {
			return CompileSelect(res, "e1", "acme.prod", &Query{Table: "orders"})
		}},
		{"delete", func() (spanner.Statement, error) {
			return CompileDelete(res, "e1", "acme.prod", "orders", nil)
		}},
		{"update", func() (spanner.Statement, error) {
			return CompileUpdate(res, "e1", "acme.prod", "orders", map[string]any{"total": int64(1)}, nil, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := tc.sql()
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			where := stmt.SQL[strings.Index(stmt.SQL, " WHERE ")+len(" WHERE "):]
			for _, cut := range []string{" ORDER BY ", " LIMIT "} {
				if i := strings.Index(where, cut); i >= 0 {
					where = where[:i]
				}
			}
			// Exactly the two clamp terms, joined by AND. Any per-row predicate — an
			// owner comparison, a policy term, anything — would add a third.
			terms := strings.Split(where, " AND ")
			if len(terms) != 2 {
				t.Fatalf("a predicate-free query emitted %d WHERE terms, want exactly the 2 clamp terms:\n%s", len(terms), where)
			}
			for _, want := range []string{"EnterpriseId", "DatasetId"} {
				if !strings.Contains(where, want) {
					t.Errorf("the clamp term for %s is missing:\n%s", want, where)
				}
			}
		})
	}
}
