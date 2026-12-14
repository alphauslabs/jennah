package dsstore

import (
	"errors"
	"strings"
	"testing"
)

// require-explicit-all-rows: A WHOLE-TABLE UPDATE OR DELETE HAPPENS ONLY WHEN ASKED
// FOR EXPLICITLY.
//
// An UPDATE or DELETE with no predicates used to be accepted and compiled to a
// statement over every row of the table in the dataset, so one lost predicate list
// (a filter that emptied it, an agent that left it off) cleared or rewrote a table.

func TestAllRowsWherelessWritesAreRefused(t *testing.T) {
	tbl := allRowsTable()
	cases := []struct {
		name string
		op   RowOp
	}{
		{"delete", RowOp{Type: OpDelete, Table: "orders"}},
		{"update", RowOp{Type: OpUpdate, Table: "orders", Row: map[string]any{"status": "shipped"}}},
		{"update by expression", RowOp{Type: OpUpdate, Table: "orders",
			SetExpressions: map[string]ColumnExpression{"total": {Column: "total", Operator: ExprAdd, Operand: int64(1)}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateRowOp(tbl, c.op)
			if !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("err = %v, want ErrInvalidQuery", err)
			}
			for _, want := range []string{`"orders"`, "every row", `"where"`, `"all_rows"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("message %q does not mention %s", err, want)
				}
			}
		})
	}
}

func TestAllRowsWithPredicatesIsRefused(t *testing.T) {
	where := []Predicate{{Column: "order_id", Op: OpEquals, Value: "o1"}}
	for _, typ := range []OpType{OpDelete, OpUpdate} {
		op := RowOp{Type: typ, Table: "orders", Where: where, AllRows: true}
		if typ == OpUpdate {
			op.Row = map[string]any{"status": "shipped"}
		}
		err := validateRowOp(allRowsTable(), op)
		if !errors.Is(err, ErrInvalidQuery) || !strings.Contains(err.Error(), "all_rows") {
			t.Errorf("%s with all_rows and predicates: err = %v, want an ErrInvalidQuery naming all_rows", typ, err)
		}
	}
}

func TestAllRowsOnInsertOrUpsertIsRefused(t *testing.T) {
	for _, typ := range []OpType{OpInsert, OpUpsert} {
		op := RowOp{Type: typ, Table: "orders", Row: map[string]any{"order_id": "o1"}, AllRows: true}
		err := validateRowOp(allRowsTable(), op)
		if !errors.Is(err, ErrInvalidQuery) || !strings.Contains(err.Error(), "all_rows") {
			t.Errorf("%s with all_rows: err = %v, want an ErrInvalidQuery naming all_rows", typ, err)
		}
	}
}

func TestAllRowsExplicitWholeTableIsAccepted(t *testing.T) {
	for _, op := range []RowOp{
		{Type: OpDelete, Table: "orders", AllRows: true},
		{Type: OpUpdate, Table: "orders", Row: map[string]any{"status": "shipped"}, AllRows: true},
	} {
		if err := validateRowOp(allRowsTable(), op); err != nil {
			t.Errorf("%s with all_rows and no predicates: %v, want accepted", op.Type, err)
		}
	}
}

func TestAllRowsPredicatedWritesUnchanged(t *testing.T) {
	where := []Predicate{{Column: "order_id", Op: OpEquals, Value: "o1"}}
	for _, op := range []RowOp{
		{Type: OpDelete, Table: "orders", Where: where},
		{Type: OpUpdate, Table: "orders", Row: map[string]any{"status": "shipped"}, Where: where},
	} {
		if err := validateRowOp(allRowsTable(), op); err != nil {
			t.Errorf("%s with predicates: %v, want accepted as before", op.Type, err)
		}
	}
}

// all_rows changes nothing about what an accepted commit does once validated (it
// is implied by an empty where), so the idempotency fingerprint must not move: a
// key recorded before this change still identifies the same commit.
func TestAllRowsFingerprintUnchanged(t *testing.T) {
	where := []Predicate{{Column: "order_id", Op: OpEquals, Value: "o1"}}
	ops := []RowOp{{Type: OpDelete, Table: "orders", Where: where}}
	before := commitFingerprint(ops, false)
	whole := []RowOp{{Type: OpDelete, Table: "orders", AllRows: true}}
	wholeWithout := []RowOp{{Type: OpDelete, Table: "orders"}}
	if commitFingerprint(whole, false) != commitFingerprint(wholeWithout, false) {
		t.Error("all_rows changed the fingerprint of a where-less delete")
	}
	if commitFingerprint(ops, false) != before {
		t.Error("fingerprint is not deterministic")
	}
}

func allRowsTable() *Table {
	return ordersTable(ColumnDecl{Name: "status", Type: TypeString, Nullable: true}, ColumnDecl{Name: "total", Type: TypeInt64})
}
