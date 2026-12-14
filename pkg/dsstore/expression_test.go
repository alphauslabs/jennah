package dsstore

import (
	"errors"
	"strings"
	"testing"
)

// Column expressions open a SECOND door into the SET clause, so these tests are
// the adversarial pair to TestUpdateRefusesClampColumns: every refusal the literal
// path applies must apply here, and it must be asserted by attempting the write
// rather than by reading the code.

// exprTable is a dedicated fixture rather than an addition to testCatalog(),
// because expressions need a NOT NULL INT64 column and a managed column, and
// adding either to the shared fixture would move the projection tests' goalposts.
func exprTable() *Table {
	return &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "totals",
		PhysicalName: MintTableName("e1", "acme.prod", "totals"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"account_id"},
		Columns: []ColumnDecl{
			{Name: "account_id", Type: TypeString},
			{Name: "total", Type: TypeInt64}, // NOT NULL: the valid target
			{Name: "maybe_total", Type: TypeInt64, Nullable: true},
			{Name: "label", Type: TypeString},
			{Name: "note", Type: TypeVector, Nullable: true, VectorDims: 4},
			{Name: ManagedTokenCountColumn("note"), Type: TypeInt64, Nullable: true, Managed: true},
		},
	}
}

func exprCatalog() Resolver { return NewResolver([]*Table{exprTable()}) }

func addExpr(col string, n int64) map[string]ColumnExpression {
	return map[string]ColumnExpression{col: {Column: col, Operator: ExprAdd, Operand: n}}
}

// The whole point: the column appears on BOTH sides, the operand binds, and the
// clamp is untouched by the new assignment shape.
func TestExpressionCompilesToSelfReference(t *testing.T) {
	res := exprCatalog()
	stmt, err := CompileUpdate(res, "e1", "acme.prod", "totals", nil, addExpr("total", 1200),
		[]Predicate{{Column: "account_id", Op: OpEquals, Value: "a-1"}})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	assertClamped(t, stmt.SQL, stmt.Params)
	assertNoCallerStrings(t, stmt.SQL, "a-1")
	// The literal 1200 must be bound, never rendered.
	if strings.Contains(stmt.SQL, "1200") {
		t.Errorf("operand reached query text; it must bind:\n%s", stmt.SQL)
	}
	set := stmt.SQL[strings.Index(stmt.SQL, " SET ")+5 : strings.Index(stmt.SQL, " WHERE ")]
	if !strings.Contains(set, "`total` = `total` + @") {
		t.Errorf("SET clause is not a self-reference: %q\nfull: %s", set, stmt.SQL)
	}
	var found bool
	for _, v := range stmt.Params {
		if n, ok := v.(int64); ok && n == 1200 {
			found = true
		}
	}
	if !found {
		t.Errorf("operand 1200 is not among the bound params: %v", stmt.Params)
	}
}

func TestExpressionSubtractEmitsMinus(t *testing.T) {
	res := exprCatalog()
	stmt, err := CompileUpdate(res, "e1", "acme.prod", "totals",
		nil, map[string]ColumnExpression{"total": {Column: "total", Operator: ExprSubtract, Operand: int64(5)}}, nil)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.Contains(stmt.SQL, "`total` = `total` - @") {
		t.Errorf("SUBTRACT did not emit a minus:\n%s", stmt.SQL)
	}
}

// 3.6 - the adversarial case. An expression must not reach a tenancy column or a
// platform-managed one, and the refusal must be independent of the literal path.
func TestExpressionCannotReachClampOrManagedColumns(t *testing.T) {
	tbl := exprTable()
	res := exprCatalog()
	managed := ManagedTokenCountColumn("note")

	for _, col := range []string{"EnterpriseId", "DatasetId", "enterpriseid", "datasetid", managed} {
		op := RowOp{Table: "totals", Type: OpUpdate, SetExpressions: addExpr(col, 1)}
		if err := validateRowOp(tbl, op); err == nil {
			t.Errorf("validateRowOp accepted an expression on protected column %q", col)
		}
		// And again at the compiler, which must refuse on its own rather than trusting
		// that validation ran first. A clamp column is not in the catalog, so it fails
		// there too - the assertion is that it FAILS, by whichever guard fires first.
		if _, err := CompileUpdate(res, "e1", "acme.prod", "totals", nil, addExpr(col, 1), nil); err == nil {
			t.Errorf("CompileUpdate accepted an expression on protected column %q", col)
		}
	}
}

// Nothing from the expression map may reach query text except a catalog-resolved
// identifier, a switch constant, and a bound parameter. An attacker-shaped column
// name is refused, not interpolated.
func TestExpressionInputNeverReachesQueryText(t *testing.T) {
	res := exprCatalog()
	for _, col := range []string{
		"total, EnterpriseId = 'x'",
		"total = 0 --",
		"total) WHERE TRUE; DROP TABLE t; --",
	} {
		stmt, err := CompileUpdate(res, "e1", "acme.prod", "totals", nil, addExpr(col, 1), nil)
		if err == nil {
			t.Errorf("compiler accepted injected column %q:\n%s", col, stmt.SQL)
			continue
		}
		if !errors.Is(err, ErrColumnNotFound) && !errors.Is(err, ErrInvalidQuery) {
			t.Errorf("column %q: unexpected error type %v", col, err)
		}
	}
}

// D2: one column takes one assignment. Spanner would refuse this too, but only
// after a transaction opened and while quoting the generated SQL back.
func TestLiteralAndExpressionOnSameColumnRefused(t *testing.T) {
	tbl := exprTable()
	op := RowOp{
		Table: "totals", Type: OpUpdate,
		Row:            map[string]any{"total": int64(7)},
		SetExpressions: addExpr("total", 1),
	}
	err := validateRowOp(tbl, op)
	if err == nil {
		t.Fatal("an operation assigning one column twice was accepted")
	}
	if !strings.Contains(err.Error(), "one assignment") {
		t.Errorf("message does not explain the rule: %v", err)
	}
	// The compiler refuses it independently.
	if _, err := CompileUpdate(exprCatalog(), "e1", "acme.prod", "totals",
		map[string]any{"total": int64(7)}, addExpr("total", 1), nil); err == nil {
		t.Error("CompileUpdate accepted a column assigned both a literal and an expression")
	}
}

// D2: the union of both maps sorts as ONE list, so the statement is deterministic
// regardless of which map a column arrived in.
func TestMergedAssignmentsAreDeterministicallyOrdered(t *testing.T) {
	res := exprCatalog()
	var first string
	for i := 0; i < 12; i++ {
		stmt, err := CompileUpdate(res, "e1", "acme.prod", "totals",
			map[string]any{"label": "x", "account_id": "a"},
			addExpr("total", 1), nil)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		if i == 0 {
			first = stmt.SQL
			continue
		}
		if stmt.SQL != first {
			t.Fatalf("statement is not deterministic across runs:\n%s\n%s", first, stmt.SQL)
		}
	}
	// AccountId < Label < Total: sorted as one list, not literals-then-expressions.
	set := first[strings.Index(first, " SET ")+5:]
	if a, l, tot := strings.Index(set, "account_id"), strings.Index(set, "label"), strings.Index(set, "total"); !(a < l && l < tot) {
		t.Errorf("merged assignments are not in one sorted order: %q", set)
	}
}

// 4.1 - a nullable target is refused at validation time, naming the reason, and no
// statement is issued. NULL + 1 is NULL and the backend reports success, so this is
// the only place the erase can be caught.
func TestExpressionRefusedOnNullableColumn(t *testing.T) {
	tbl := exprTable()
	op := RowOp{Table: "totals", Type: OpUpdate, SetExpressions: addExpr("maybe_total", 1)}
	err := validateRowOp(tbl, op)
	if err == nil {
		t.Fatal("an expression on a nullable column was accepted")
	}
	if !strings.Contains(err.Error(), "nullable") {
		t.Errorf("message does not name the nullability: %v", err)
	}
	if !errors.Is(err, ErrInvalidQuery) {
		t.Errorf("want ErrInvalidQuery, got %v", err)
	}
}

// 4.2 - a non-INT64 target is refused.
func TestExpressionRefusedOnNonInt64Column(t *testing.T) {
	tbl := exprTable()
	for _, col := range []string{"label", "account_id"} {
		err := validateRowOp(tbl, RowOp{Table: "totals", Type: OpUpdate, SetExpressions: addExpr(col, 1)})
		if err == nil {
			t.Errorf("an expression on %s column %q was accepted", "non-INT64", col)
			continue
		}
		if !strings.Contains(err.Error(), TypeInt64) {
			t.Errorf("message does not name the required type: %v", err)
		}
	}
}

// 3.4 - UPDATE only, refused before a transaction opens.
func TestExpressionOnlyValidOnUpdate(t *testing.T) {
	tbl := exprTable()
	for _, ty := range []OpType{OpInsert, OpUpsert, OpDelete} {
		op := RowOp{Table: "totals", Type: ty, SetExpressions: addExpr("total", 1)}
		if ty != OpDelete {
			op.Row = map[string]any{"account_id": "a-1"}
		}
		err := validateRowOp(tbl, op)
		if err == nil {
			t.Errorf("%s accepted a column expression", ty)
			continue
		}
		if !strings.Contains(err.Error(), "only on UPDATE") {
			t.Errorf("%s: message does not state the rule: %v", ty, err)
		}
	}
}

// An UPDATE whose only assignment is an expression is valid - that is the shape the
// capability exists for, and the "sets no columns" guard must not reject it.
func TestExpressionOnlyUpdateIsValid(t *testing.T) {
	tbl := exprTable()
	// Addressed by key: a where-less update is refused on its own account since
	// require-explicit-all-rows, which is not what this test is about.
	op := RowOp{Table: "totals", Type: OpUpdate, SetExpressions: addExpr("total", 1200),
		Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a-1"}}}
	if err := validateRowOp(tbl, op); err != nil {
		t.Fatalf("an expression-only update was refused: %v", err)
	}
}

// The wire carries the column name twice; a disagreement is a typed error rather
// than a silent write to whichever one the server read.
func TestExpressionKeyAndColumnMustMatch(t *testing.T) {
	tbl := exprTable()
	op := RowOp{Table: "totals", Type: OpUpdate, SetExpressions: map[string]ColumnExpression{
		"total": {Column: "maybe_total", Operator: ExprAdd, Operand: int64(1)},
	}}
	if err := validateRowOp(tbl, op); err == nil {
		t.Fatal("an expression whose column disagrees with its map key was accepted")
	}
}

// An unspecified operator is refused, NOT defaulted to ADD: guessing would store a
// number the caller cannot re-derive from what they sent.
func TestExpressionOperatorIsNotDefaulted(t *testing.T) {
	tbl := exprTable()
	op := RowOp{Table: "totals", Type: OpUpdate, SetExpressions: map[string]ColumnExpression{
		"total": {Column: "total", Operand: int64(1)},
	}}
	err := validateRowOp(tbl, op)
	if err == nil {
		t.Fatal("an expression with no operator was accepted")
	}
	if !strings.Contains(err.Error(), "no operator") {
		t.Errorf("message does not name the missing operator: %v", err)
	}
	// The compiler refuses it independently of validation.
	if _, err := CompileUpdate(exprCatalog(), "e1", "acme.prod", "totals", nil,
		map[string]ColumnExpression{"total": {Column: "total", Operand: int64(1)}}, nil); err == nil {
		t.Error("CompileUpdate accepted an expression with no operator")
	}
}

// A non-int64 operand is refused rather than coerced.
func TestExpressionOperandMustBeInt64(t *testing.T) {
	tbl := exprTable()
	for _, v := range []any{"5", 5.0, int32(5), nil} {
		op := RowOp{Table: "totals", Type: OpUpdate, SetExpressions: map[string]ColumnExpression{
			"total": {Column: "total", Operator: ExprAdd, Operand: v},
		}}
		if err := validateRowOp(tbl, op); err == nil {
			t.Errorf("operand %#v (%T) was accepted", v, v)
		}
	}
}

// The fingerprint must cover the expression, or a key spent on `total + 50` would
// answer a later `total + 999` from the first commit's receipt - reporting success
// while adding nothing. That is the silent double-application hazard inverted, and
// it is caused by the key rather than prevented by it.
func TestFingerprintDistinguishesExpressions(t *testing.T) {
	mk := func(n int64) []RowOp {
		return []RowOp{{
			Table: "totals", Type: OpUpdate,
			SetExpressions: map[string]ColumnExpression{
				"total": {Column: "total", Operator: ExprAdd, Operand: n},
			},
			Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a-1"}},
		}}
	}
	if commitFingerprint(mk(50), false) == commitFingerprint(mk(999), false) {
		t.Error("two different operands fingerprint identically; a resend check could not tell them apart")
	}
	// The operator is part of the identity too: +50 and -50 are not the same commit.
	sub := mk(50)
	sub[0].SetExpressions["total"] = ColumnExpression{Column: "total", Operator: ExprSubtract, Operand: int64(50)}
	if commitFingerprint(mk(50), false) == commitFingerprint(sub, false) {
		t.Error("ADD and SUBTRACT of the same operand fingerprint identically")
	}
	// And an expression is distinct from the literal assignment of the same column.
	lit := []RowOp{{
		Table: "totals", Type: OpUpdate,
		Row:   map[string]any{"total": int64(50)},
		Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a-1"}},
	}}
	if commitFingerprint(mk(50), false) == commitFingerprint(lit, false) {
		t.Error("an expression and a literal assignment fingerprint identically")
	}
}

// A commit carrying NO expression must encode exactly as it did before this
// capability existed, so every idempotency key already recorded keeps its
// fingerprint and no in-flight resend is invalidated by the upgrade.
func TestFingerprintUnchangedForExpressionlessCommits(t *testing.T) {
	ops := []RowOp{{
		Table: "totals", Type: OpUpdate,
		Row:    map[string]any{"total": int64(50)},
		Where:  []Predicate{{Column: "account_id", Op: OpEquals, Value: "a-1"}},
		Expect: &RowExpectation{Kind: ExpectExactly, Count: 1},
	}}
	got := canonicalCommitEncoding(ops, false)
	want := "v1\nreject_on_truncation=false\nops=1\n" +
		"op[0] table=totals type=UPDATE\n" +
		"  set total=i64(50)\n" +
		"  where[0] account_id = str(\"a-1\")\n" +
		"  expect=EXACTLY:1\n"
	if got != want {
		t.Errorf("encoding of an expressionless commit changed:\ngot:\n%q\nwant:\n%q", got, want)
	}
}
