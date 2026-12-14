package dsstore

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// fix-keyset-order-agreement §1: WALKS THE CURSOR HAS TO SURVIVE, AGAINST A REAL
// BACKEND.
//
// Every walk below pages the way the handler does: it fetches one row beyond the
// page, trims it, and resumes from the PAGING ALIASES the compiler projected on the
// last row served (KeysetColumn 0, 1, ... for as many as the row carries). That is
// exactly the value set encodeCursor mints a token from, so a walk that passes here
// passes through the token too, and one that fails here fails for every caller.
//
// Before this change the aliases carried the root primary key alone, whatever the
// result was ordered by, and each of these walks either dropped rows, repeated them,
// or failed outright on page 2.

// keysetWalk pages q to exhaustion at pageSize rows per page and returns each row's
// identity, in the order served.
func keysetWalk(t *testing.T, s *Store, res Resolver, q Query, pageSize int, id func(map[string]ColumnValue) string) []string {
	t.Helper()
	ctx := context.Background()
	var served []string
	var after []any
	for page := 0; ; page++ {
		if page > 50 {
			t.Fatalf("the walk did not terminate after %d pages; served so far: %v", page, served)
		}
		pq := q
		pq.Limit = int64(pageSize) + 1
		pq.After = after
		rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, &pq, StrongRead())
		if err != nil {
			t.Fatalf("page %d (after %v): %v", page, after, err)
		}
		more := len(rows) > pageSize
		if more {
			rows = rows[:pageSize]
		}
		for _, r := range rows {
			served = append(served, id(r))
		}
		if !more {
			return served
		}
		after = pagingValues(t, rows[len(rows)-1])
	}
}

// pagingValues reads the managed paging aliases off a result row, in position
// order, as the Go values the compiler binds.
func pagingValues(t *testing.T, row map[string]ColumnValue) []any {
	t.Helper()
	var out []any
	for i := 0; ; i++ {
		cv, ok := row[KeysetColumn(i)]
		if !ok {
			break
		}
		out = append(out, cv.Native())
	}
	if len(out) == 0 {
		t.Fatalf("the last row served carries no paging alias: %v", row)
	}
	return out
}

// colString renders one result column for a row identity; NULL renders as "-".
func colString(t *testing.T, row map[string]ColumnValue, name string) string {
	t.Helper()
	cv, ok := row[name]
	if !ok {
		t.Fatalf("row carries no column %q: %v", name, row)
	}
	v := cv.Native()
	if v == nil {
		return "-"
	}
	return fmt.Sprint(v)
}

// assertExactlyOnce fails unless served holds every id in want exactly once and in
// want's order.
func assertExactlyOnce(t *testing.T, served, want []string) {
	t.Helper()
	count := map[string]int{}
	for _, s := range served {
		count[s]++
	}
	for _, w := range want {
		if count[w] != 1 {
			t.Errorf("row %s served %d times, want exactly once", w, count[w])
		}
	}
	if len(served) != len(want) {
		t.Errorf("served %d rows, want %d", len(served), len(want))
	}
	if strings.Join(served, " ") != strings.Join(want, " ") {
		t.Errorf("walk served\n  %v\nwant\n  %v", served, want)
	}
}

func declareEmuNotes(t *testing.T, s *Store, nullablePriority bool) *Table {
	t.Helper()
	return declareEmuSimple(t, s, "e1", "acme.prod", &TableDecl{
		Name: "notes",
		Columns: []ColumnDecl{
			{Name: "note_id", Type: TypeString},
			{Name: "priority", Type: TypeInt64, Nullable: nullablePriority},
		},
		PrimaryKey: []string{"note_id"},
	}, 0)
}

func seed(t *testing.T, s *Store, res Resolver, ops []RowOp) {
	t.Helper()
	if _, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res, ops, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// §1.2: an ordered walk whose sort column disagrees with key order.
func TestEmuOrderedWalkServesEveryRowOnce(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareEmuNotes(t, s, false)
	res := NewResolver([]*Table{tbl})
	// Key order n1..n7; priority order disagrees with it, and n3/n6 tie so the key
	// tiebreak is exercised inside the caller's ordering.
	prio := map[string]int64{"n1": 1, "n2": 5, "n3": 3, "n4": 7, "n5": 2, "n6": 3, "n7": 4}
	var ops []RowOp
	for id, p := range prio {
		ops = append(ops, RowOp{Table: "notes", Type: OpInsert, Row: map[string]any{"note_id": id, "priority": p}})
	}
	seed(t, s, res, ops)

	id := func(r map[string]ColumnValue) string { return colString(t, r, "note_id") }
	desc := keysetWalk(t, s, res, Query{Table: "notes", OrderBy: []OrderBy{{Column: "priority", Descending: true}}}, 1, id)
	assertExactlyOnce(t, desc, []string{"n4", "n2", "n7", "n3", "n6", "n5", "n1"})
	asc := keysetWalk(t, s, res, Query{Table: "notes", OrderBy: []OrderBy{{Column: "priority"}}}, 2, id)
	assertExactlyOnce(t, asc, []string{"n1", "n5", "n3", "n6", "n7", "n2", "n4"})
}

// declareEmuOrdersLines declares orders(order_id) and line_items(order_id, line_no):
// joining line_items onto orders by order_id alone fans out.
func declareEmuOrdersLines(t *testing.T, s *Store) Resolver {
	t.Helper()
	orders := declareOrders(t, s, "e1", "acme.prod")
	lines := declareEmuSimple(t, s, "e1", "acme.prod", &TableDecl{
		Name: "line_items",
		Columns: []ColumnDecl{
			{Name: "order_id", Type: TypeString},
			{Name: "line_no", Type: TypeInt64},
			{Name: "qty", Type: TypeInt64, Nullable: true},
		},
		PrimaryKey: []string{"order_id", "line_no"},
	}, 0)
	return NewResolver([]*Table{orders, lines})
}

func orderRow(id string) RowOp {
	return RowOp{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": id, "customer_id": "c1", "total": int64(1)}}
}

func lineRow(order string, n int64) RowOp {
	return RowOp{Table: "line_items", Type: OpInsert, Row: map[string]any{"order_id": order, "line_no": n, "qty": int64(1)}}
}

func orderLineID(t *testing.T) func(map[string]ColumnValue) string {
	return func(r map[string]ColumnValue) string {
		return colString(t, r, "order_id") + "/" + colString(t, r, "line_no")
	}
}

// §1.3: a one-to-many join whose page boundary falls inside a group.
func TestEmuFanOutJoinWalkLosesNoRowOfAGroup(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	res := declareEmuOrdersLines(t, s)
	seed(t, s, res, []RowOp{
		orderRow("o1"), orderRow("o2"),
		lineRow("o1", 1), lineRow("o1", 2), lineRow("o1", 3),
		lineRow("o2", 1), lineRow("o2", 2),
	})
	q := Query{
		Table:  "orders",
		Select: []string{"order_id", "line_items.line_no"},
		Joins:  []Join{mkJoin("line_items", "", "order_id", "order_id", false)},
	}
	served := keysetWalk(t, s, res, q, 2, orderLineID(t))
	assertExactlyOnce(t, served, []string{"o1/1", "o1/2", "o1/3", "o2/1", "o2/2"})
}

// §1.4: a nullable sort column with more NULL-valued rows than one page holds.
func TestEmuWalkCrossesARunOfNulls(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareEmuNotes(t, s, true)
	res := NewResolver([]*Table{tbl})
	var ops []RowOp
	for _, id := range []string{"n1", "n3", "n4", "n6", "n7"} {
		ops = append(ops, RowOp{Table: "notes", Type: OpInsert, Row: map[string]any{"note_id": id, "priority": nil}})
	}
	ops = append(ops,
		RowOp{Table: "notes", Type: OpInsert, Row: map[string]any{"note_id": "n2", "priority": int64(9)}},
		RowOp{Table: "notes", Type: OpInsert, Row: map[string]any{"note_id": "n5", "priority": int64(1)}},
	)
	seed(t, s, res, ops)
	id := func(r map[string]ColumnValue) string { return colString(t, r, "note_id") }
	// Spanner sorts NULL first ascending and last descending, so each direction puts
	// the run of NULLs on the other side of the non-NULL rows.
	asc := keysetWalk(t, s, res, Query{Table: "notes", OrderBy: []OrderBy{{Column: "priority"}}}, 2, id)
	assertExactlyOnce(t, asc, []string{"n1", "n3", "n4", "n6", "n7", "n5", "n2"})
	desc := keysetWalk(t, s, res, Query{Table: "notes", OrderBy: []OrderBy{{Column: "priority", Descending: true}}}, 2, id)
	assertExactlyOnce(t, desc, []string{"n2", "n5", "n1", "n3", "n4", "n6", "n7"})
}

// §1.4: a LEFT JOIN with unmatched rows, whose joined columns are absent.
func TestEmuLeftJoinWalkServesUnmatchedRows(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	res := declareEmuOrdersLines(t, s)
	seed(t, s, res, []RowOp{
		orderRow("o1"), orderRow("o2"), orderRow("o3"), orderRow("o4"),
		lineRow("o1", 1), lineRow("o1", 2), lineRow("o3", 1),
	})
	q := Query{
		Table:  "orders",
		Select: []string{"order_id", "line_items.line_no"},
		Joins:  []Join{mkJoin("line_items", "", "order_id", "order_id", true)},
	}
	want := []string{"o1/1", "o1/2", "o2/-", "o3/1", "o4/-"}
	assertExactlyOnce(t, keysetWalk(t, s, res, q, 1, orderLineID(t)), want)
	// Ordered by a joined column, so the unmatched rows' NULLs lead the walk.
	q.OrderBy = []OrderBy{{Table: "line_items", Column: "line_no"}}
	assertExactlyOnce(t, keysetWalk(t, s, res, q, 1, orderLineID(t)),
		[]string{"o2/-", "o4/-", "o1/1", "o3/1", "o1/2"})
}

// §1.5: a three-column primary key of mixed type (the prod `claims` shape), with no
// ordering and no join. Before the change page 2 was refused by Spanner: the resume
// predicate was a row-value comparison, and GoogleSQL has no `>` over a STRUCT.
func TestEmuCompositeKeyWalkServesEveryRowOnce(t *testing.T) {
	s := newEmuStore(t)
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareEmuSimple(t, s, "e1", "acme.prod", &TableDecl{
		Name: "claims",
		Columns: []ColumnDecl{
			{Name: "repo_id", Type: TypeInt64},
			{Name: "pr", Type: TypeInt64},
			{Name: "head_sha", Type: TypeString},
			{Name: "owner", Type: TypeString, Nullable: true},
		},
		PrimaryKey: []string{"repo_id", "pr", "head_sha"},
	}, 0)
	res := NewResolver([]*Table{tbl})
	type k struct {
		repo, pr int64
		sha      string
	}
	keys := []k{{1, 1, "a"}, {1, 1, "b"}, {1, 2, "a"}, {2, 1, "a"}, {2, 1, "c"}, {2, 3, "b"}}
	var ops []RowOp
	var want []string
	for _, key := range keys {
		ops = append(ops, RowOp{Table: "claims", Type: OpInsert,
			Row: map[string]any{"repo_id": key.repo, "pr": key.pr, "head_sha": key.sha, "owner": "x"}})
		want = append(want, fmt.Sprintf("%d/%d/%s", key.repo, key.pr, key.sha))
	}
	seed(t, s, res, ops)
	id := func(r map[string]ColumnValue) string {
		return colString(t, r, "repo_id") + "/" + colString(t, r, "pr") + "/" + colString(t, r, "head_sha")
	}
	assertExactlyOnce(t, keysetWalk(t, s, res, Query{Table: "claims"}, 1, id), want)
}
