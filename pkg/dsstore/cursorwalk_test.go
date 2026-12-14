package dsstore

import (
	"context"
	"testing"
)

// add-commit-preconditions §7.5 — THE RESUMED COMPARISON, AGAINST A REAL BACKEND.
//
// The handler-level tests prove a cursor's INT64 key now decodes to int64. They
// cannot prove what that changes, because the failure is a COERCION the backend
// performs: GoogleSQL compares INT64 against FLOAT64 happily, so a float64 cursor
// produces a query that runs, returns rows, and reports nothing unusual — while
// resuming from a neighbouring key.
//
// This is the only place that is observable.

// bigKeyStart sits at 2^54, where consecutive float64 values are 4 apart, so
// three of every four int64 keys have no exact representation.
//
// 2^53 is where representability FIRST fails and is the obvious choice, but the
// rounding there is benign for a keyset walk: at 2^53 the spacing is 2, an
// unrepresentable key rounds DOWN to the row the caller was already served, and
// the walk continues correctly by accident. At 2^54 the spacing is 4 and a key
// rounds down PAST a row that has not been served, which silently drops it. The
// boundary that matters is where the enumeration loses a row, not where the
// encoding first loses a bit.
const bigKeyStart = int64(1) << 54

// declareEmuEvents declares a table keyed by an INT64, which every fixture and
// smoke table in the repo otherwise avoids — which is why the defect was latent.
func declareEmuEvents(t *testing.T, s *Store, ent, ds string) *Table {
	t.Helper()
	return declareEmuSimple(t, s, ent, ds, &TableDecl{
		Name: "events",
		Columns: []ColumnDecl{
			{Name: "event_id", Type: TypeInt64},
			{Name: "note", Type: TypeString, Nullable: true},
		},
		PrimaryKey: []string{"event_id"},
	}, 0)
}

// seedEvents plants ids bigKeyStart .. bigKeyStart+n-1, straddling the float64
// precision boundary so half of them are unrepresentable.
func seedEvents(t *testing.T, s *Store, res Resolver, n int) []int64 {
	t.Helper()
	var ops []RowOp
	var ids []int64
	for i := 0; i < n; i++ {
		id := bigKeyStart + int64(i)
		ids = append(ids, id)
		ops = append(ops, RowOp{Table: "events", Type: OpInsert,
			Row: map[string]any{"event_id": id, "note": "n"}})
	}
	if _, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res, ops, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return ids
}

func eventID(t *testing.T, row map[string]ColumnValue) int64 {
	t.Helper()
	cv, ok := row["event_id"]
	if !ok || cv.Null || cv.Type != TypeInt64 {
		t.Fatalf("row carries no event_id: %v", row)
	}
	return cv.Int64
}

// A walk over a large-INT64 keyspace, to exhaustion, serving every row exactly
// once — the property the whole cursor exists for.
func TestEmuLargeInt64KeyWalkServesEveryRowOnce(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareEmuEvents(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})
	ids := seedEvents(t, s, res, 7)

	seen := map[int64]int{}
	var after []any
	pages := 0
	for {
		const pageSize = 2
		rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res,
			&Query{Table: "events", Limit: pageSize + 1, After: after}, StrongRead())
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		more := len(rows) > pageSize
		if more {
			rows = rows[:pageSize]
		}
		for _, r := range rows {
			seen[eventID(t, r)]++
		}
		if !more {
			break
		}
		// The key type the fixed decodeCursor now yields: int64, not float64.
		after = []any{eventID(t, rows[len(rows)-1])}
		if pages > 20 {
			t.Fatal("the walk did not terminate — a resumed key repeated a row forever")
		}
	}
	if len(seen) != len(ids) {
		t.Fatalf("saw %d distinct rows over %d pages, want %d", len(seen), pages, len(ids))
	}
	for _, id := range ids {
		if seen[id] != 1 {
			t.Errorf("row %d served %d times, want exactly once", id, seen[id])
		}
	}
}

// THE COERCION IS REAL, AND IT LOSES A ROW. This is the assertion that makes the
// fix a correctness change rather than a tidying one.
//
// Both halves run the same query against the same data and differ ONLY in the Go
// type of the bound parameter, so nothing else can explain the divergence.
//
// The mechanism is worth stating exactly, because it is not the obvious one: the
// coercion rounds the COLUMN's value as well as the parameter's. Comparing an
// INT64 column against a FLOAT64 parameter converts both sides to FLOAT64, so a
// row whose key is unrepresentable is compared as its rounded neighbour — and a
// row that rounds down to the resumed-from value fails a strict `>` and is never
// served. Nothing in the response says so.
func TestEmuFloat64CursorSilentlyDropsARow(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareEmuEvents(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})
	seedEvents(t, s, res, 6) // 2^54 .. 2^54+5

	// Resume from a key that itself has no float64 representation, which is what a
	// page boundary lands on three times in four up here.
	resume := bigKeyStart + 1
	next := func(after any) int64 {
		rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res,
			&Query{Table: "events", Limit: 1, After: []any{after}}, StrongRead())
		if err != nil {
			t.Fatalf("resume after %v: %v", after, err)
		}
		if len(rows) == 0 {
			t.Fatalf("resume after %v returned nothing", after)
		}
		return eventID(t, rows[0])
	}

	// Typed from the catalog: the walk resumes at the very next row.
	if got := next(resume); got != resume+1 {
		t.Fatalf("an int64 cursor resumed at %d, want %d", got, resume+1)
	}
	// Untyped, as json.Unmarshal produced before the fix.
	got := next(float64(resume))
	if got == resume+1 {
		t.Skipf("a float64 cursor resumed correctly at %d; this backend did not coerce as expected, so the defect is not observable here", got)
	}
	if got <= resume {
		t.Fatalf("a float64 cursor resumed at %d, at or before the key it resumed from — a repeat rather than the expected skip", got)
	}
	t.Logf("confirmed: a float64 cursor resumed at %d, silently dropping row %d, which an int64 cursor serves", got, resume+1)
}
