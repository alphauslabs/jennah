package services

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fix-query-result-types §2: THE ROUND TRIP, THROUGH THE HANDLER.
//
// The unit test pins genericToValue against hand-built wire values. This drives a
// real CommitData and QueryData against the emulator, so the values are whatever
// the Spanner client actually hands back for each declared column type. Run as the
// other data-service emulator tests are (see dataquery_e2e_test.go):
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./jennah/services/ -run QueryResultTypes_E2E

func rtAllTypesDecl() *dsstore.TableDecl {
	return &dsstore.TableDecl{
		Name: "everything",
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "s", Type: dsstore.TypeString, Nullable: true},
			{Name: "i", Type: dsstore.TypeInt64, Nullable: true},
			{Name: "f", Type: dsstore.TypeFloat64, Nullable: true},
			{Name: "b", Type: dsstore.TypeBool, Nullable: true},
			{Name: "ts", Type: dsstore.TypeTimestamp, Nullable: true},
			{Name: "d", Type: dsstore.TypeDate, Nullable: true},
			{Name: "bs", Type: dsstore.TypeBytes, Nullable: true},
			{Name: "j", Type: dsstore.TypeJSON, Nullable: true},
			{Name: "v", Type: dsstore.TypeVector, Nullable: true, VectorDims: 3},
		},
		PrimaryKey: []string{"id"},
	}
}

// One row holds a value in every column, a second holds NULL in every nullable
// column: together they cover each declarable type both ways with a single vector
// column.
func TestQueryResultTypes_E2E_EveryTypeRoundTrips(t *testing.T) {
	svc, ctx := newDataService(t)
	dqDeclare(t, svc, rtAllTypesDecl())

	when := time.Date(2026, 10, 21, 3, 9, 1, 976000000, time.UTC)
	full := map[string]*datastorepb.Value{
		"id": {Kind: &datastorepb.Value_StringValue{StringValue: "full"}},
		"s":  {Kind: &datastorepb.Value_StringValue{StringValue: "call back"}},
		"i":  {Kind: &datastorepb.Value_Int64Value{Int64Value: 1<<53 + 7}},
		"f":  {Kind: &datastorepb.Value_Float64Value{Float64Value: 2.5}},
		"b":  {Kind: &datastorepb.Value_BoolValue{BoolValue: true}},
		"ts": {Kind: &datastorepb.Value_TimestampValue{TimestampValue: timestamppb.New(when)}},
		"d":  {Kind: &datastorepb.Value_DateValue{DateValue: "2026-10-21"}},
		"bs": {Kind: &datastorepb.Value_BytesValue{BytesValue: []byte{0x00, 0xff, 0x10}}},
		"j":  {Kind: &datastorepb.Value_JsonValue{JsonValue: `{"owner":"ryan","n":9007199254740993}`}},
		"v":  {Kind: &datastorepb.Value_VectorValue{VectorValue: &datastorepb.VectorValue{Values: []float32{0.25, -1.5, 3}}}},
	}
	null := &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}
	empty := map[string]*datastorepb.Value{"id": {Kind: &datastorepb.Value_StringValue{StringValue: "empty"}}}
	cols := []string{"id"}
	for _, c := range rtAllTypesDecl().Columns[1:] {
		empty[c.Name] = null
		cols = append(cols, c.Name)
	}
	var ops []*datastorepb.RowOperation
	for _, row := range []map[string]*datastorepb.Value{full, empty} {
		ops = append(ops, &datastorepb.RowOperation{
			Table: "everything",
			Type:  datastorepb.OperationType_OPERATION_TYPE_INSERT,
			Row:   &datastorepb.Row{Columns: row},
		})
	}
	if _, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: ops}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The vector is named explicitly: the default projection omits it.
	resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{
		DatasetId:  dqDataset,
		Relational: &datastorepb.RelationalQuery{Table: "everything", Select: cols},
	})
	if err != nil {
		t.Fatalf("QueryData: %v (before the fix: Internal, \"A result row could not be encoded.\")", err)
	}
	byID := map[string]*datastorepb.Row{}
	for _, r := range resp.GetRelational().GetRows() {
		byID[r.GetColumns()["id"].GetStringValue()] = r
	}
	if len(byID) != 2 {
		t.Fatalf("got rows %v, want full and empty", reflect.ValueOf(byID).MapKeys())
	}

	got := byID["full"].GetColumns()
	for name, want := range full {
		if err := rtSameValue(got[name], want); err != nil {
			t.Errorf("column %q: %v", name, err)
		}
	}
	for name := range empty {
		if name == "id" {
			continue
		}
		if !byID["empty"].GetColumns()[name].GetNullValue() {
			t.Errorf("column %q of the NULL row = %v, want null_value", name, byID["empty"].GetColumns()[name])
		}
	}
}

// rtSameValue compares a read-back value with the committed one: same kind, equal
// value. JSON is compared as a document, since the backend normalizes its text.
func rtSameValue(got, want *datastorepb.Value) error {
	if got == nil {
		return fmt.Errorf("missing from the result")
	}
	if reflect.TypeOf(got.GetKind()) != reflect.TypeOf(want.GetKind()) {
		return fmt.Errorf("kind %T, want %T (%v)", got.GetKind(), want.GetKind(), got)
	}
	switch w := want.GetKind().(type) {
	case *datastorepb.Value_TimestampValue:
		if !got.GetTimestampValue().AsTime().Equal(w.TimestampValue.AsTime()) {
			return fmt.Errorf("got %v, want %v", got.GetTimestampValue().AsTime(), w.TimestampValue.AsTime())
		}
	case *datastorepb.Value_BytesValue:
		if !bytes.Equal(got.GetBytesValue(), w.BytesValue) {
			return fmt.Errorf("got %x, want %x", got.GetBytesValue(), w.BytesValue)
		}
	case *datastorepb.Value_JsonValue:
		var g, x any
		dg, dx := json.NewDecoder(bytes.NewReader([]byte(got.GetJsonValue()))), json.NewDecoder(bytes.NewReader([]byte(w.JsonValue)))
		dg.UseNumber()
		dx.UseNumber()
		if err := dg.Decode(&g); err != nil {
			return fmt.Errorf("result %q is not JSON: %v", got.GetJsonValue(), err)
		}
		if err := dx.Decode(&x); err != nil {
			return err
		}
		if !reflect.DeepEqual(g, x) {
			return fmt.Errorf("got %s, want %s", got.GetJsonValue(), w.JsonValue)
		}
	case *datastorepb.Value_VectorValue:
		if !reflect.DeepEqual(got.GetVectorValue().GetValues(), w.VectorValue.GetValues()) {
			return fmt.Errorf("got %v, want %v", got.GetVectorValue().GetValues(), w.VectorValue.GetValues())
		}
	default:
		if !reflect.DeepEqual(got.GetKind(), want.GetKind()) {
			return fmt.Errorf("got %v, want %v", got, want)
		}
	}
	return nil
}

// A walk ordered by a DATE primary key pages to exhaustion. Before the fix the
// first page failed while minting its continuation, since the token is built from
// the same conversion as the rows.
func TestQueryResultTypes_E2E_DateOrderingWalks(t *testing.T) {
	svc, ctx := newDataService(t)
	dqDeclare(t, svc, &dsstore.TableDecl{
		Name: "days",
		Columns: []dsstore.ColumnDecl{
			{Name: "day", Type: dsstore.TypeDate},
			{Name: "note", Type: dsstore.TypeString, Nullable: true},
		},
		PrimaryKey: []string{"day"},
	})

	const total = 7
	var ops []*datastorepb.RowOperation
	for i := 0; i < total; i++ {
		ops = append(ops, &datastorepb.RowOperation{
			Table: "days",
			Type:  datastorepb.OperationType_OPERATION_TYPE_INSERT,
			Row: &datastorepb.Row{Columns: map[string]*datastorepb.Value{
				"day":  {Kind: &datastorepb.Value_DateValue{DateValue: fmt.Sprintf("2026-10-%02d", 10+i)}},
				"note": {Kind: &datastorepb.Value_StringValue{StringValue: fmt.Sprintf("n%d", i)}},
			}},
		})
	}
	if _, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: ops}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	const pageSize = 3
	seen := map[string]int{}
	pages, token := 0, ""
	for {
		resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{
			DatasetId:  dqDataset,
			Relational: &datastorepb.RelationalQuery{Table: "days", Limit: pageSize, PageToken: token},
		})
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		for _, r := range resp.GetRelational().GetRows() {
			d := r.GetColumns()["day"].GetDateValue()
			if d == "" {
				t.Fatalf("day = %v, want a date_value", r.GetColumns()["day"])
			}
			seen[d]++
		}
		token = resp.GetNextPageToken()
		if token == "" {
			break
		}
		if pages > total {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != total {
		t.Fatalf("walked %d distinct days over %d pages, want %d", len(seen), pages, total)
	}
	for d, n := range seen {
		if n != 1 {
			t.Errorf("day %s returned %d times, want exactly once", d, n)
		}
	}
	if pages < 2 {
		t.Fatalf("the whole result arrived in %d page(s); the token was never exercised", pages)
	}
}
