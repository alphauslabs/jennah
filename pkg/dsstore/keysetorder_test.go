package dsstore

import (
	"errors"
	"regexp"
	"strings"
	"testing"
)

// fix-keyset-order-agreement: the cursor and the ORDER BY are one value.

// clauses splits a compiled SELECT into its WHERE and ORDER BY clauses.
func clauses(t *testing.T, sql string) (where, order string) {
	t.Helper()
	w := strings.Index(sql, " WHERE ")
	o := strings.Index(sql, " ORDER BY ")
	if w < 0 || o < 0 || o < w {
		t.Fatalf("statement has no WHERE ... ORDER BY:\n%s", sql)
	}
	order = sql[o+len(" ORDER BY "):]
	if l := strings.Index(order, " LIMIT "); l >= 0 {
		order = order[:l]
	}
	return sql[w+len(" WHERE ") : o], order
}

// resumeTerm is the WHERE's cursor predicate: everything after the root clamp.
func resumeTerm(t *testing.T, sql string) string {
	t.Helper()
	where, _ := clauses(t, sql)
	const clamp = "r0.EnterpriseId = @p0 AND r0.DatasetId = @p1 AND "
	if !strings.HasPrefix(where, clamp) {
		t.Fatalf("WHERE does not lead with the root clamp:\n%s", where)
	}
	return strings.TrimPrefix(where, clamp)
}

func compile(t *testing.T, q *Query) string {
	t.Helper()
	stmt, err := CompileSelect(testCatalog(), "e1", "acme.prod", q)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return stmt.SQL
}

// §1.1: page 2 of an ordered walk resumes on the columns it is ordered by. Before
// the change it emitted `ORDER BY r0.`total` DESC, r0.`order_id` ... AND (r0.`order_id`) >
// (@p2)`: resuming on the key while sorting by the total dropped and repeated rows.
func TestResumeOnTheColumnsItOrdersBy(t *testing.T) {
	sql := compile(t, &Query{
		Table:   "orders",
		OrderBy: []OrderBy{{Column: "total", Descending: true}},
		After:   []any{int64(7), "o3"},
	})
	_, order := clauses(t, sql)
	if order != "r0.`total` DESC, r0.`order_id`" {
		t.Errorf("ORDER BY = %q, want %q", order, "r0.`total` DESC, r0.`order_id`")
	}
	// total is nullable, so the descending step admits the NULLs sorted after 7.
	want := "(((r0.`total` < @p2 OR r0.`total` IS NULL)) OR (r0.`total` = @p2 AND r0.`order_id` > @p3))"
	if got := resumeTerm(t, sql); got != want {
		t.Errorf("page 2 resumes on\n  %s\nwant\n  %s\nfull statement:\n%s", got, want, sql)
	}
}

// §3.2: the common walk (a one-column root key, no ordering) emits exactly the
// statement it did before, so its plan cannot have moved. Column identifiers are
// backtick-quoted since fix-reserved-column-names; a quoted identifier names the
// same column, so that changed the text and not the plan.
func TestSingleColumnKeyWalkIsByteIdentical(t *testing.T) {
	sql := compile(t, &Query{Table: "orders", After: []any{"o1"}})
	if got := resumeTerm(t, sql); got != "(r0.`order_id`) > (@p2)" {
		t.Errorf("resume predicate = %q, want the unchanged %q", got, "(r0.`order_id`) > (@p2)")
	}
	if _, order := clauses(t, sql); order != "r0.`order_id`" {
		t.Errorf("ORDER BY = %q, want the unchanged %q", order, "r0.`order_id`")
	}
}

// §3.2: a composite key unrolls, rather than emitting the row-value comparison
// Spanner refuses.
func TestCompositeKeyResumeUnrolls(t *testing.T) {
	sql := compile(t, &Query{Table: "line_items", After: []any{"o1", int64(2)}})
	want := "((r0.`order_id` > @p2) OR (r0.`order_id` = @p2 AND r0.`line_no` > @p3))"
	if got := resumeTerm(t, sql); got != want {
		t.Errorf("resume predicate =\n  %s\nwant\n  %s", got, want)
	}
}

// rowValueRe matches a parenthesized list of more than one term: `(a, b)`.
var rowValueRe = regexp.MustCompile(`\([^()]*,[^()]*\)`)

// §3.2: NO RESUME PREDICATE IS EVER A ROW-VALUE COMPARISON, in any shape.
func TestNoResumePredicateIsARowValue(t *testing.T) {
	for _, tc := range []struct {
		name string
		q    *Query
	}{
		{"one-column key", &Query{Table: "orders", After: []any{"o1"}}},
		{"composite key", &Query{Table: "line_items", After: []any{"o1", int64(2)}}},
		{"ordered", &Query{Table: "orders", OrderBy: []OrderBy{{Column: "total"}}, After: []any{int64(1), "o1"}}},
		{"ordered by a key column descending", &Query{Table: "line_items",
			OrderBy: []OrderBy{{Column: "line_no", Descending: true}}, After: []any{int64(2), "o1"}}},
		{"fan-out join", &Query{Table: "orders", Joins: []Join{mkJoin("line_items", "", "order_id", "order_id", false)},
			After: []any{"o1", "o1", int64(1)}}},
		{"at a NULL", &Query{Table: "orders", OrderBy: []OrderBy{{Column: "customer_id", Descending: true}},
			After: []any{nil, "o1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql := compile(t, tc.q)
			where, _ := clauses(t, sql)
			if m := rowValueRe.FindString(where); m != "" {
				t.Errorf("WHERE carries the row-value comparison %q, which GoogleSQL does not define:\n%s", m, where)
			}
		})
	}
}

// §3.3: NULL positions: first ascending, last descending.
func TestResumeAtANull(t *testing.T) {
	for _, tc := range []struct {
		name string
		desc bool
		want string
	}{
		// After a NULL ascending: any non-NULL value, or a later key inside the NULLs.
		{"ascending", false, "((r0.`total` IS NOT NULL) OR (r0.`total` IS NULL AND r0.`order_id` > @p2))"},
		// After a NULL descending: nothing sorts after the NULLs, so only a later key
		// inside them.
		{"descending", true, "((r0.`total` IS NULL AND r0.`order_id` > @p2))"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql := compile(t, &Query{Table: "orders",
				OrderBy: []OrderBy{{Column: "total", Descending: tc.desc}}, After: []any{nil, "o9"}})
			if got := resumeTerm(t, sql); got != tc.want {
				t.Errorf("resume predicate =\n  %s\nwant\n  %s", got, tc.want)
			}
		})
	}
	// A NULL for a term that cannot hold one is not a position this walk minted.
	if _, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{Table: "orders", After: []any{nil}}); !errors.Is(err, ErrInvalidQuery) {
		t.Errorf("a NULL cursor value for a NOT NULL key compiled: err = %v", err)
	}
}

// §3.3: a LEFT-joined table's columns may be absent, so its terms are nullable
// whatever their declaration.
func TestLeftJoinTermsAreNullable(t *testing.T) {
	ord, err := ResolveOrdering(testCatalog(), &Query{Table: "orders",
		Joins: []Join{mkJoin("line_items", "", "order_id", "order_id", true)}})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	for _, term := range ord.Terms {
		want := term.Table == "line_items"
		if term.Nullable != want {
			t.Errorf("term %s.%s nullable = %v, want %v", term.Table, term.Column.Name, term.Nullable, want)
		}
	}
}

// §2.1: the catalog proof that a join cannot fan out.
func TestJoinMatchesAtMostOne(t *testing.T) {
	single := &Table{PrimaryKey: []string{"customer_id"}}
	composite := &Table{PrimaryKey: []string{"order_id", "line_no"}}
	uniqueIx := &Table{PrimaryKey: []string{"id"}, Indexes: []IndexDecl{{Columns: []string{"email"}, Unique: true}}}
	plainIx := &Table{PrimaryKey: []string{"id"}, Indexes: []IndexDecl{{Columns: []string{"email"}}}}
	wideUniqueIx := &Table{PrimaryKey: []string{"id"}, Indexes: []IndexDecl{{Columns: []string{"email", "org"}, Unique: true}}}
	for _, tc := range []struct {
		name  string
		t     *Table
		right string
		want  bool
	}{
		{"single-column primary key", single, "customer_id", true},
		{"unique index over exactly the column", uniqueIx, "email", true},
		{"leading column of a composite primary key", composite, "order_id", false},
		{"non-unique index", plainIx, "email", false},
		{"unique index over more than the column", wideUniqueIx, "email", false},
		{"a non-key column", single, "email", false},
	} {
		if got := joinMatchesAtMostOne(tc.t, tc.right); got != tc.want {
			t.Errorf("%s: joinMatchesAtMostOne = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// §2.2: a many-to-one join's ORDER BY is byte-identical to before; a fan-out join's
// is widened by the joined table's key.
func TestFanOutJoinWidensTheOrdering(t *testing.T) {
	_, manyToOne := clauses(t, compile(t, &Query{Table: "orders",
		Joins: []Join{mkJoin("customers", "", "customer_id", "customer_id", false)}}))
	if manyToOne != "r0.`order_id`" {
		t.Errorf("many-to-one join ORDER BY = %q, want the unchanged %q", manyToOne, "r0.`order_id`")
	}
	_, fanOut := clauses(t, compile(t, &Query{Table: "orders",
		Joins: []Join{mkJoin("line_items", "", "order_id", "order_id", false)}}))
	if want := "r0.`order_id`, j0.`order_id`, j0.`line_no`"; fanOut != want {
		t.Errorf("fan-out join ORDER BY = %q, want %q", fanOut, want)
	}
}

// §3.1: every ordering term is projected under the managed aliases, contiguously,
// including a sort column the caller did not project; the caller's own columns are
// unchanged.
func TestEveryOrderingTermIsProjected(t *testing.T) {
	sql := compile(t, &Query{Table: "orders", Select: []string{"order_id"},
		OrderBy: []OrderBy{{Column: "total", Descending: true}}})
	sel := sql[len("SELECT "):strings.Index(sql, " FROM ")]
	want := "r0.`order_id`, r0.`total` AS " + KeysetColumn(0) + ", r0.`order_id` AS " + KeysetColumn(1)
	if sel != want {
		t.Errorf("SELECT list = %q, want %q", sel, want)
	}
}

// A column with no ordering in GoogleSQL is refused as the caller's request rather
// than reaching Spanner.
func TestUnorderableTermIsRefused(t *testing.T) {
	_, err := CompileSelect(testCatalog(), "e1", "acme.prod", &Query{Table: "orders",
		OrderBy: []OrderBy{{Column: "embedding"}}})
	if !errors.Is(err, ErrInvalidQuery) {
		t.Errorf("ordering by a VECTOR column: err = %v, want ErrInvalidQuery", err)
	}
}

// §4.2 support: the fingerprint moves with the ordering and the join list, and
// IsRootKey holds exactly for the root key ascending in declared order.
func TestOrderingFingerprintAndRootKey(t *testing.T) {
	res := testCatalog()
	resolve := func(q *Query) *Ordering {
		t.Helper()
		o, err := ResolveOrdering(res, q)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		return o
	}
	base := resolve(&Query{Table: "orders"})
	if base.Fingerprint() != resolve(&Query{Table: "orders", Where: []Predicate{{Column: "total", Op: OpEquals, Value: 1}}}).Fingerprint() {
		t.Error("a predicate moved the fingerprint; it binds the ordering and joins only")
	}
	for name, q := range map[string]*Query{
		"ordered":           {Table: "orders", OrderBy: []OrderBy{{Column: "total"}}},
		"ordered desc":      {Table: "orders", OrderBy: []OrderBy{{Column: "total", Descending: true}}},
		"many-to-one join":  {Table: "orders", Joins: []Join{mkJoin("customers", "", "customer_id", "customer_id", false)}},
		"left join instead": {Table: "orders", Joins: []Join{mkJoin("customers", "", "customer_id", "customer_id", true)}},
	} {
		if resolve(q).Fingerprint() == base.Fingerprint() {
			t.Errorf("%s: fingerprint equals the unordered query's", name)
		}
	}

	for _, tc := range []struct {
		name string
		q    *Query
		want bool
	}{
		{"no ordering", &Query{Table: "line_items"}, true},
		{"leading key column ascending", &Query{Table: "line_items", OrderBy: []OrderBy{{Column: "order_id"}}}, true},
		{"many-to-one join", &Query{Table: "orders", Joins: []Join{mkJoin("customers", "", "customer_id", "customer_id", false)}}, true},
		{"non-key ordering", &Query{Table: "orders", OrderBy: []OrderBy{{Column: "total"}}}, false},
		{"key descending", &Query{Table: "orders", OrderBy: []OrderBy{{Column: "order_id", Descending: true}}}, false},
		{"key out of declared order", &Query{Table: "line_items", OrderBy: []OrderBy{{Column: "line_no"}}}, false},
		{"fan-out join", &Query{Table: "orders", Joins: []Join{mkJoin("line_items", "", "order_id", "order_id", false)}}, false},
	} {
		if got := resolve(tc.q).IsRootKey(); got != tc.want {
			t.Errorf("%s: IsRootKey = %v, want %v", tc.name, got, tc.want)
		}
	}
}
