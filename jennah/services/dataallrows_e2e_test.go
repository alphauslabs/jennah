package services

import (
	"fmt"
	"testing"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// require-explicit-all-rows: A WHOLE-TABLE UPDATE OR DELETE HAPPENS ONLY WHEN ASKED
// FOR EXPLICITLY, through the handler and against the emulator.
//
// A DELETE or UPDATE with no `where` used to compile to a statement over every row
// of the table in the dataset. It is now refused, writing nothing, unless the
// operation sets all_rows.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./jennah/services/ -run AllRows_E2E

func arInsert(table, id string) *datastorepb.RowOperation {
	return &datastorepb.RowOperation{
		Table: table, Type: datastorepb.OperationType_OPERATION_TYPE_INSERT,
		Row: &datastorepb.Row{Columns: map[string]*datastorepb.Value{
			"order_id":    {Kind: &datastorepb.Value_StringValue{StringValue: id}},
			"customer_id": {Kind: &datastorepb.Value_StringValue{StringValue: "c1"}},
			"total":       {Kind: &datastorepb.Value_Int64Value{Int64Value: 10}},
		}},
	}
}

func TestAllRows_E2E_WherelessIsRefusedAndExplicitIsHonored(t *testing.T) {
	svc, ctx := newDataService(t)
	orders := dqOrdersDecl()
	dqDeclare(t, svc, orders)
	// A second table in the same dataset: a whole-table delete of orders must not
	// reach it.
	archive := dqOrdersDecl()
	archive.Name = "archive"
	dqDeclare(t, svc, archive)

	var seed []*datastorepb.RowOperation
	for i := 0; i < 3; i++ {
		seed = append(seed, arInsert("orders", fmt.Sprintf("o%d", i)), arInsert("archive", fmt.Sprintf("a%d", i)))
	}
	if _, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: seed}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	count := func(table string) int {
		t.Helper()
		resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset,
			Relational: &datastorepb.RelationalQuery{Table: table, Select: []string{"order_id"}, Limit: 100}})
		if err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return len(resp.GetRelational().GetRows())
	}
	refused := func(name string, ops ...*datastorepb.RowOperation) {
		t.Helper()
		_, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: ops})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: err = %v, want InvalidArgument", name, err)
		}
	}

	// A where-less DELETE is refused, and the WHOLE commit writes nothing: the
	// insert beside it does not land either.
	refused("where-less delete",
		arInsert("archive", "a-extra"),
		&datastorepb.RowOperation{Table: "orders", Type: datastorepb.OperationType_OPERATION_TYPE_DELETE})
	if n := count("orders"); n != 3 {
		t.Fatalf("orders has %d rows after a refused delete, want 3", n)
	}
	if n := count("archive"); n != 3 {
		t.Fatalf("archive has %d rows after a refused commit, want 3 (the insert beside the refused delete landed)", n)
	}

	// A where-less UPDATE is refused, and nothing changes.
	refused("where-less update", &datastorepb.RowOperation{Table: "orders", Type: datastorepb.OperationType_OPERATION_TYPE_UPDATE,
		Row: &datastorepb.Row{Columns: map[string]*datastorepb.Value{"total": {Kind: &datastorepb.Value_Int64Value{Int64Value: 0}}}}})
	resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset,
		Relational: &datastorepb.RelationalQuery{Table: "orders", Select: []string{"total"}, Limit: 100}})
	if err != nil {
		t.Fatalf("query totals: %v", err)
	}
	for _, r := range resp.GetRelational().GetRows() {
		if got := r.GetColumns()["total"].GetInt64Value(); got != 10 {
			t.Fatalf("a refused update changed total to %d", got)
		}
	}

	// all_rows with a predicate is contradictory and refused.
	refused("all_rows with where", &datastorepb.RowOperation{Table: "orders", Type: datastorepb.OperationType_OPERATION_TYPE_DELETE, AllRows: true,
		Where: []*datastorepb.Predicate{{Column: "order_id", Operator: datastorepb.Predicate_OPERATOR_EQUALS,
			Value: &datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: "o1"}}}}})

	// The explicit whole-table delete clears orders and only orders.
	rec, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: []*datastorepb.RowOperation{
		{Table: "orders", Type: datastorepb.OperationType_OPERATION_TYPE_DELETE, AllRows: true},
	}})
	if err != nil {
		t.Fatalf("explicit whole-table delete: %v", err)
	}
	if got := rec.GetRowsByTable()["orders"]; got != 3 {
		t.Errorf("receipt reports %d rows for orders, want 3", got)
	}
	if n := count("orders"); n != 0 {
		t.Errorf("orders has %d rows after an explicit whole-table delete, want 0", n)
	}
	if n := count("archive"); n != 3 {
		t.Errorf("archive has %d rows, want 3 untouched", n)
	}
}
