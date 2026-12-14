package services

import (
	"context"
	"fmt"
	"sort"
	"testing"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
)

// fix-reserved-column-names: A COLUMN NAME THE GRAMMAR ACCEPTS IS USABLE EVERYWHERE.
//
// Physical column names are the logical names unprefixed, so a GoogleSQL reserved
// keyword that is not on the platform's own denylist (`end`, `at`, `range`, `by`,
// ...) passed validation and then broke whatever statement wrote it bare: the
// declaration's CREATE TABLE failed with a syntax error, and the table came back
// FAILED with nothing naming the column. Every name used below is such a keyword.
//
// Two tests, so a regression points at its layer. The first drives declaration
// through the DeclareTables handler (CREATE TABLE, primary key, index, ADD COLUMN).
// The second creates its tables with hand-quoted DDL, so every commit and query
// path is exercised even when declaration is broken. Run as the other emulator
// tests are:
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./jennah/services/ -run ReservedColumns_E2E

func rcCol(name string, typ datastorepb.ColumnType, nullable bool) *datastorepb.ColumnDeclaration {
	return &datastorepb.ColumnDeclaration{Name: name, Type: typ, Nullable: nullable}
}

func TestReservedColumns_E2E_DeclarationThroughTheHandler(t *testing.T) {
	s, ctx := newSchemaService(t)
	ledger := &datastorepb.TableDeclaration{
		Name: "ledger",
		Columns: []*datastorepb.ColumnDeclaration{
			rcCol("at", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			rcCol("by", datastorepb.ColumnType_COLUMN_TYPE_STRING, true),
			rcCol("range", datastorepb.ColumnType_COLUMN_TYPE_INT64, true),
			rcCol("end", datastorepb.ColumnType_COLUMN_TYPE_DATE, true),
		},
		PrimaryKey: []string{"at"},
		Indexes:    []*datastorepb.IndexDeclaration{{Name: "by_end", Columns: []string{"by", "end"}}},
	}
	resp := spDeclare(t, s, ctx, ledger)
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("declare: status = %v (%s), want READY", got, resp.GetTables()[0].GetStatusDetail())
	}
	if physicalIndexState(t, s, "ledger", "by_end") != dsstore.IndexBuilt {
		t.Fatal("the catalog lists by_end but the data plane does not hold it")
	}

	// An evolution adding another keyword column, and an index over it.
	ledger.Columns = append(ledger.Columns, rcCol("window", datastorepb.ColumnType_COLUMN_TYPE_INT64, true))
	ledger.Indexes = append(ledger.Indexes, &datastorepb.IndexDeclaration{Name: "by_window", Columns: []string{"window"}})
	resp = spDeclare(t, s, ctx, ledger)
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("add column: status = %v (%s), want READY", got, resp.GetTables()[0].GetStatusDetail())
	}
	if n := len(spTable(t, s, "ledger").Columns); n != 5 {
		t.Fatalf("columns = %d, want the added `window` recorded", n)
	}

	// The declared table is usable by those names through the data handler.
	d := &dataService{ctx: s.ctx, appdata: s.appdata}
	if _, err := d.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: []*datastorepb.RowOperation{
		rcInsert("ledger", map[string]*datastorepb.Value{"at": rcStr("a1"), "by": rcStr("x"), "end": rcDate("2026-10-21"), "window": rcInt(1)}),
	}}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	q, err := d.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset, Relational: &datastorepb.RelationalQuery{
		Table: "ledger", OrderBy: []*datastorepb.OrderBy{{Column: "end"}},
	}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if rows := q.GetRelational().GetRows(); len(rows) != 1 || rows[0].GetColumns()["by"].GetStringValue() != "x" {
		t.Fatalf("query rows = %v, want the committed row", rows)
	}

	// The platform's own reserved names are still refused, before any DDL.
	for _, name := range []string{"select", "order"} {
		_, err := s.DeclareTables(ctx, &datastorepb.DeclareTablesRequest{DatasetId: dqDataset, Tables: []*datastorepb.TableDeclaration{{
			Name:       "refused_" + name,
			Columns:    []*datastorepb.ColumnDeclaration{rcCol("id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false), rcCol(name, datastorepb.ColumnType_COLUMN_TYPE_STRING, true)},
			PrimaryKey: []string{"id"},
		}}})
		if err == nil {
			t.Errorf("a column named %q was accepted; the platform denylist must still refuse it", name)
		}
	}
}

// rcDeclareQuoted creates a table with hand-quoted DDL and records it in the catalog,
// so the data paths can be tested independently of the declaration path.
func rcDeclareQuoted(t *testing.T, s *dataService, d *dsstore.TableDecl, extraDDL ...string) {
	t.Helper()
	if err := dsstore.ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("validate %s: %v", d.Name, err)
	}
	physical := dsstore.MintTableName(dqEnt, dqDataset, d.Name)
	ddl := "CREATE TABLE " + physical + " (EnterpriseId STRING(64) NOT NULL, DatasetId STRING(128) NOT NULL"
	for _, c := range d.Columns {
		typ := map[string]string{
			dsstore.TypeString: "STRING(MAX)", dsstore.TypeInt64: "INT64", dsstore.TypeDate: "DATE",
			dsstore.TypeVector: fmt.Sprintf("ARRAY<FLOAT32>(vector_length=>%d)", c.VectorDims),
		}[c.Type]
		null := ""
		if !c.Nullable {
			null = " NOT NULL"
		}
		ddl += fmt.Sprintf(", `%s` %s%s", c.Name, typ, null)
	}
	ddl += ") PRIMARY KEY (EnterpriseId, DatasetId"
	for _, k := range d.PrimaryKey {
		ddl += ", `" + k + "`"
	}
	ddl += ")"
	if err := spannerDS(t, s.appdata).ApplyDDL(context.Background(), dqDBPath(), "declare "+d.Name, append([]string{ddl}, extraDDL...)); err != nil {
		t.Fatalf("apply %s: %v", d.Name, err)
	}
	if err := s.appdata.DatasetStore.RecordTableCatalog(context.Background(), &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: dsstore.SchemaReady, Columns: d.Columns,
	}); err != nil {
		t.Fatalf("record %s: %v", d.Name, err)
	}
}

func rcStr(s string) *datastorepb.Value {
	return &datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: s}}
}
func rcInt(i int64) *datastorepb.Value {
	return &datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: i}}
}
func rcDate(d string) *datastorepb.Value {
	return &datastorepb.Value{Kind: &datastorepb.Value_DateValue{DateValue: d}}
}
func rcVec(v ...float32) *datastorepb.Value {
	return &datastorepb.Value{Kind: &datastorepb.Value_VectorValue{VectorValue: &datastorepb.VectorValue{Values: v}}}
}
func rcInsert(table string, cols map[string]*datastorepb.Value) *datastorepb.RowOperation {
	return &datastorepb.RowOperation{Table: table, Type: datastorepb.OperationType_OPERATION_TYPE_INSERT, Row: &datastorepb.Row{Columns: cols}}
}
func rcEq(col string, v *datastorepb.Value) *datastorepb.Predicate {
	return &datastorepb.Predicate{Column: col, Operator: datastorepb.Predicate_OPERATOR_EQUALS, Value: v}
}

func TestReservedColumns_E2E_EveryDataPath(t *testing.T) {
	svc, ctx := newDataService(t)
	// The expression write must carry an idempotency key, whose record lives in the
	// data plane's commit-key table; the shared harness does not create it.
	if err := spannerDS(t, svc.appdata).ApplyDDL(ctx, dqDBPath(), "commit keys", dsstore.DataPlaneDDL(7)); err != nil {
		t.Fatalf("commit-key table: %v", err)
	}
	rcDeclareQuoted(t, svc, &dsstore.TableDecl{
		Name: "ledger",
		Columns: []dsstore.ColumnDecl{
			{Name: "at", Type: dsstore.TypeString},
			{Name: "by", Type: dsstore.TypeString, Nullable: true},
			{Name: "range", Type: dsstore.TypeInt64},
			{Name: "end", Type: dsstore.TypeDate, Nullable: true},
		},
		PrimaryKey: []string{"at"},
	})
	rcDeclareQuoted(t, svc, &dsstore.TableDecl{
		Name: "parts",
		Columns: []dsstore.ColumnDecl{
			{Name: "of", Type: dsstore.TypeString},
			{Name: "at", Type: dsstore.TypeString, Nullable: true},
		},
		PrimaryKey: []string{"of"},
	})
	rcDeclareQuoted(t, svc, &dsstore.TableDecl{
		Name: "vecs",
		Columns: []dsstore.ColumnDecl{
			{Name: "proto", Type: dsstore.TypeString},
			{Name: "within", Type: dsstore.TypeString, Nullable: true},
			{Name: "lookup", Type: dsstore.TypeVector, Nullable: true, VectorDims: 3},
		},
		PrimaryKey: []string{"proto"},
	})

	commit := func(step, key string, ops ...*datastorepb.RowOperation) {
		t.Helper()
		if _, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, IdempotencyKey: key, Operations: ops}); err != nil {
			t.Errorf("%s: %v", step, err)
		}
	}
	query := func(step string, rq *datastorepb.RelationalQuery) []*datastorepb.Row {
		t.Helper()
		resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset, Relational: rq})
		if err != nil {
			t.Errorf("%s: %v", step, err)
			return nil
		}
		return resp.GetRelational().GetRows()
	}

	// Writes: insert, upsert, update, an expression write, a delete.
	var ins []*datastorepb.RowOperation
	for i := 0; i < 5; i++ {
		ins = append(ins, rcInsert("ledger", map[string]*datastorepb.Value{
			"at": rcStr(fmt.Sprintf("a%d", i)), "by": rcStr("x"), "range": rcInt(int64(10 * i)), "end": rcDate(fmt.Sprintf("2026-10-%02d", 20+i)),
		}))
	}
	commit("insert", "", ins...)
	commit("upsert", "", &datastorepb.RowOperation{Table: "ledger", Type: datastorepb.OperationType_OPERATION_TYPE_UPSERT,
		Row: &datastorepb.Row{Columns: map[string]*datastorepb.Value{"at": rcStr("a5"), "by": rcStr("y"), "range": rcInt(50), "end": rcDate("2026-10-25")}}})
	commit("update", "", &datastorepb.RowOperation{Table: "ledger", Type: datastorepb.OperationType_OPERATION_TYPE_UPDATE,
		Where: []*datastorepb.Predicate{rcEq("at", rcStr("a0"))},
		Row:   &datastorepb.Row{Columns: map[string]*datastorepb.Value{"by": rcStr("z")}}})
	commit("expression write", "rc-expr-1", &datastorepb.RowOperation{Table: "ledger", Type: datastorepb.OperationType_OPERATION_TYPE_UPDATE,
		Where: []*datastorepb.Predicate{rcEq("at", rcStr("a1"))},
		SetExpressions: map[string]*datastorepb.ColumnExpression{
			"range": {Column: "range", Operator: datastorepb.ColumnExpression_OPERATOR_ADD, Operand: rcInt(5)},
		}})
	commit("delete", "", &datastorepb.RowOperation{Table: "ledger", Type: datastorepb.OperationType_OPERATION_TYPE_DELETE,
		Where: []*datastorepb.Predicate{rcEq("at", rcStr("a4"))}})
	commit("join rows", "", rcInsert("parts", map[string]*datastorepb.Value{"of": rcStr("p1"), "at": rcStr("a1")}),
		rcInsert("parts", map[string]*datastorepb.Value{"of": rcStr("p2"), "at": rcStr("a2")}))
	commit("vector rows", "", rcInsert("vecs", map[string]*datastorepb.Value{"proto": rcStr("v1"), "within": rcStr("near"), "lookup": rcVec(1, 0, 0)}),
		rcInsert("vecs", map[string]*datastorepb.Value{"proto": rcStr("v2"), "within": rcStr("far"), "lookup": rcVec(0, 1, 0)}))

	// Reads: default projection, explicit projection with a filter.
	if rows := query("default projection", &datastorepb.RelationalQuery{Table: "ledger"}); rows != nil && len(rows) != 5 {
		t.Errorf("default projection: %d rows, want 5 (a0..a3, a5)", len(rows))
	}
	rows := query("explicit projection + filter", &datastorepb.RelationalQuery{Table: "ledger",
		Select: []string{"at", "range", "end"}, Where: []*datastorepb.Predicate{rcEq("at", rcStr("a1"))}})
	if rows != nil {
		if len(rows) != 1 || rows[0].GetColumns()["range"].GetInt64Value() != 15 {
			t.Errorf("explicit projection + filter: %v, want a1 with range 10+5", rows)
		}
		if _, leaked := rows[0].GetColumns()["by"]; leaked {
			t.Errorf("explicit projection returned an unprojected column: %v", rows[0])
		}
	}

	// An ordering on a keyword column, paged to exhaustion.
	var walked []string
	token, pages := "", 0
	for {
		resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset, Relational: &datastorepb.RelationalQuery{
			Table: "ledger", OrderBy: []*datastorepb.OrderBy{{Column: "end", Descending: true}}, Limit: 2, PageToken: token,
		}})
		if err != nil {
			t.Errorf("ordered walk page %d: %v", pages, err)
			break
		}
		pages++
		for _, r := range resp.GetRelational().GetRows() {
			walked = append(walked, r.GetColumns()["at"].GetStringValue())
		}
		if token = resp.GetNextPageToken(); token == "" || pages > 5 {
			break
		}
	}
	if want := []string{"a5", "a3", "a2", "a1", "a0"}; fmt.Sprint(walked) != fmt.Sprint(want) && pages > 0 {
		t.Errorf("ordered walk = %v over %d pages, want %v", walked, pages, want)
	}

	// A join on a keyword column, projecting keyword columns from both tables.
	rows = query("join", &datastorepb.RelationalQuery{Table: "ledger",
		Select: []string{"ledger.at", "parts.of"},
		Joins:  []*datastorepb.Join{{Table: "parts", Type: datastorepb.JoinType_JOIN_TYPE_INNER, LeftColumn: "at", RightColumn: "at"}}})
	if rows != nil {
		var got []string
		for _, r := range rows {
			got = append(got, r.GetColumns()["at"].GetStringValue()+"/"+r.GetColumns()["of"].GetStringValue())
		}
		sort.Strings(got)
		if fmt.Sprint(got) != "[a1/p1 a2/p2]" {
			t.Errorf("join = %v, want [a1/p1 a2/p2]", got)
		}
	}

	// A vector search over a keyword-named vector column, filtered on another.
	resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset, Vector: &datastorepb.VectorQuery{
		Table: "vecs", Column: "lookup", Embedding: &datastorepb.VectorValue{Values: []float32{1, 0, 0}},
		Where: []*datastorepb.Predicate{rcEq("within", rcStr("near"))}, Limit: 5,
	}})
	if err != nil {
		t.Errorf("vector search: %v", err)
	} else if m := resp.GetVector().GetMatches(); len(m) != 1 || m[0].GetRow().GetColumns()["proto"].GetStringValue() != "v1" {
		t.Errorf("vector search = %v, want only v1", m)
	}
}
