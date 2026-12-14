package services

import (
	"context"
	"fmt"
	"strings"
	"testing"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// fix-keyset-order-agreement: THE WALKS, THROUGH THE HANDLER AND THE TOKEN.
//
// internal/dsstore's emulator walks resume from the paging aliases directly; these
// follow next_page_token exactly as a caller does, so the encode, the fingerprint,
// the decode, and the strip are all on the path.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./jennah/services/ -run KeysetOrder_E2E

func dqStr(s string) *datastorepb.Value {
	return &datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: s}}
}

func dqInt(n int64) *datastorepb.Value {
	return &datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: n}}
}

func dqInsert(t *testing.T, svc *dataService, ctx context.Context, table string, rows ...map[string]*datastorepb.Value) {
	t.Helper()
	var ops []*datastorepb.RowOperation
	for _, r := range rows {
		ops = append(ops, &datastorepb.RowOperation{
			Table: table, Type: datastorepb.OperationType_OPERATION_TYPE_INSERT,
			Row: &datastorepb.Row{Columns: r},
		})
	}
	if _, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: ops}); err != nil {
		t.Fatalf("seed %s: %v", table, err)
	}
}

// dqWalk follows next_page_token to exhaustion, returning each row's identity in the
// order served and failing if any row carries a column the caller did not project.
func dqWalk(t *testing.T, svc *dataService, ctx context.Context, rq *datastorepb.RelationalQuery, id func(*datastorepb.Row) string) []string {
	t.Helper()
	var served []string
	token := ""
	for page := 0; ; page++ {
		if page > 30 {
			t.Fatalf("the walk did not terminate; served so far %v", served)
		}
		q := proto.Clone(rq).(*datastorepb.RelationalQuery)
		q.PageToken = token
		resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset, Relational: q})
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for _, r := range resp.GetRelational().GetRows() {
			if len(rq.GetSelect()) > 0 && len(r.GetColumns()) != len(rq.GetSelect()) {
				t.Errorf("page %d row carries %v, want only the projected %v", page, colNames(r), rq.GetSelect())
			}
			served = append(served, id(r))
		}
		if token = resp.GetNextPageToken(); token == "" {
			return served
		}
	}
}

func cell(r *datastorepb.Row, name string) string {
	v, ok := r.GetColumns()[name]
	if !ok || v.GetNullValue() {
		return "-"
	}
	switch k := v.GetKind().(type) {
	case *datastorepb.Value_StringValue:
		return k.StringValue
	case *datastorepb.Value_Int64Value:
		return fmt.Sprint(k.Int64Value)
	}
	return fmt.Sprint(v)
}

// The walk the proposal opens with: ordered by a non-key column, descending, which
// the caller did not project, to exhaustion. §4.3: no page carries the sort column.
func TestKeysetOrder_E2E_OrderedWalkByAnUnprojectedColumn(t *testing.T) {
	svc, ctx := newDataService(t)
	dqDeclare(t, svc, dqOrdersDecl())
	totals := map[string]int64{"a": 30, "b": 10, "c": 50, "d": 20, "e": 50, "f": 40, "g": 10}
	var rows []map[string]*datastorepb.Value
	for id, total := range totals {
		rows = append(rows, map[string]*datastorepb.Value{"order_id": dqStr(id), "customer_id": dqStr("c1"), "total": dqInt(total)})
	}
	dqInsert(t, svc, ctx, "orders", rows...)

	served := dqWalk(t, svc, ctx, &datastorepb.RelationalQuery{
		Table:   "orders",
		Select:  []string{"order_id"},
		OrderBy: []*datastorepb.OrderBy{{Column: "total", Descending: true}},
		Limit:   2,
	}, func(r *datastorepb.Row) string { return cell(r, "order_id") })
	if got, want := strings.Join(served, " "), "c e f a d b g"; got != want {
		t.Fatalf("ordered walk served %q, want %q", got, want)
	}
}

// A composite-key walk and a fan-out join walk, both through the token.
func TestKeysetOrder_E2E_CompositeKeyAndFanOutJoin(t *testing.T) {
	svc, ctx := newDataService(t)
	dqDeclare(t, svc, dqOrdersDecl())
	dqDeclare(t, svc, &dsstore.TableDecl{
		Name: "line_items",
		Columns: []dsstore.ColumnDecl{
			{Name: "order_id", Type: dsstore.TypeString},
			{Name: "line_no", Type: dsstore.TypeInt64},
		},
		PrimaryKey: []string{"order_id", "line_no"},
	})
	dqInsert(t, svc, ctx, "orders",
		map[string]*datastorepb.Value{"order_id": dqStr("o1")},
		map[string]*datastorepb.Value{"order_id": dqStr("o2")})
	var lines []map[string]*datastorepb.Value
	for _, l := range [][2]any{{"o1", 1}, {"o1", 2}, {"o1", 3}, {"o2", 1}, {"o2", 2}} {
		lines = append(lines, map[string]*datastorepb.Value{"order_id": dqStr(l[0].(string)), "line_no": dqInt(int64(l[1].(int)))})
	}
	dqInsert(t, svc, ctx, "line_items", lines...)
	want := "o1/1 o1/2 o1/3 o2/1 o2/2"

	composite := dqWalk(t, svc, ctx, &datastorepb.RelationalQuery{Table: "line_items", Limit: 1},
		func(r *datastorepb.Row) string { return cell(r, "order_id") + "/" + cell(r, "line_no") })
	if got := strings.Join(composite, " "); got != want {
		t.Errorf("composite-key walk served %q, want %q", got, want)
	}
	fanOut := dqWalk(t, svc, ctx, &datastorepb.RelationalQuery{
		Table:  "orders",
		Select: []string{"order_id", "line_items.line_no"},
		Joins:  []*datastorepb.Join{{Table: "line_items", LeftColumn: "order_id", RightColumn: "order_id"}},
		Limit:  2,
	}, func(r *datastorepb.Row) string { return cell(r, "order_id") + "/" + cell(r, "line_no") })
	if got := strings.Join(fanOut, " "); got != want {
		t.Errorf("fan-out join walk served %q, want %q", got, want)
	}
}

// A token replayed under a different order_by is InvalidArgument, not a resumed walk.
func TestKeysetOrder_E2E_TokenReplayedUnderAnotherOrderingIsRefused(t *testing.T) {
	svc, ctx := newDataService(t)
	dqDeclare(t, svc, dqOrdersDecl())
	dqInsert(t, svc, ctx, "orders",
		map[string]*datastorepb.Value{"order_id": dqStr("a"), "total": dqInt(1)},
		map[string]*datastorepb.Value{"order_id": dqStr("b"), "total": dqInt(2)},
		map[string]*datastorepb.Value{"order_id": dqStr("c"), "total": dqInt(3)})
	rq := &datastorepb.RelationalQuery{Table: "orders", OrderBy: []*datastorepb.OrderBy{{Column: "total"}}, Limit: 1}
	resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset, Relational: rq})
	if err != nil || resp.GetNextPageToken() == "" {
		t.Fatalf("page 1: token %q, err %v", resp.GetNextPageToken(), err)
	}
	_, err = svc.QueryData(ctx, &datastorepb.QueryDataRequest{DatasetId: dqDataset, Relational: &datastorepb.RelationalQuery{
		Table: "orders", OrderBy: []*datastorepb.OrderBy{{Column: "total", Descending: true}}, Limit: 1,
		PageToken: resp.GetNextPageToken(),
	}})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("replay under a reversed order_by: %v, want InvalidArgument", err)
	}
	if strings.Contains(err.Error(), dsstore.MintTableName(dqEnt, dqDataset, "orders")) {
		t.Errorf("refusal discloses the physical table: %v", err)
	}
}
