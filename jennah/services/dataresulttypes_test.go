package services

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	spannerpb "cloud.google.com/go/spanner/apiv1/spannerpb"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fix-query-result-types §1: EVERY DECLARABLE TYPE READS BACK.
//
// genericToValue used to try six Go types in turn, so a DATE, JSON or VECTOR
// result matched none of them and failed the whole query Internal. Found in prod:
// a trial enterprise's first query over a DATE column `due` failed this way three
// times. These values are built by hand in the wire encoding Spanner returns, so
// the test pins the conversion without an emulator; the e2e test covers the real
// client path.

func rtType(code spannerpb.TypeCode) *spannerpb.Type { return &spannerpb.Type{Code: code} }

func rtVectorType() *spannerpb.Type {
	return &spannerpb.Type{Code: spannerpb.TypeCode_ARRAY, ArrayElementType: rtType(spannerpb.TypeCode_FLOAT32)}
}

func rtGCV(t *spannerpb.Type, v *structpb.Value) spanner.GenericColumnValue {
	return spanner.GenericColumnValue{Type: t, Value: v}
}

func rtNull(t *spannerpb.Type) spanner.GenericColumnValue {
	return rtGCV(t, structpb.NewNullValue())
}

func genericToValue(g spanner.GenericColumnValue) (*datastorepb.Value, error) {
	cv, err := dsstore.DecodeGenericValue(g)
	if err != nil {
		return nil, err
	}
	return columnValueToProto(cv)
}

func TestResultTypes_EveryDeclarableTypeConverts(t *testing.T) {
	when := time.Date(2026, 10, 21, 3, 9, 1, 976000000, time.UTC)
	raw := []byte{0x00, 0xff, 0x10}
	vec := structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{
		structpb.NewNumberValue(0.25), structpb.NewNumberValue(-1.5), structpb.NewNumberValue(3),
	}})
	cases := []struct {
		name string
		in   spanner.GenericColumnValue
		want *datastorepb.Value
	}{
		{"STRING", rtGCV(rtType(spannerpb.TypeCode_STRING), structpb.NewStringValue("follow up")),
			&datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: "follow up"}}},
		// INT64 travels as a decimal string so the full 64-bit range survives.
		{"INT64", rtGCV(rtType(spannerpb.TypeCode_INT64), structpb.NewStringValue("9007199254740999")),
			&datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: 9007199254740999}}},
		{"FLOAT64", rtGCV(rtType(spannerpb.TypeCode_FLOAT64), structpb.NewNumberValue(2.5)),
			&datastorepb.Value{Kind: &datastorepb.Value_Float64Value{Float64Value: 2.5}}},
		{"BOOL", rtGCV(rtType(spannerpb.TypeCode_BOOL), structpb.NewBoolValue(true)),
			&datastorepb.Value{Kind: &datastorepb.Value_BoolValue{BoolValue: true}}},
		{"TIMESTAMP", rtGCV(rtType(spannerpb.TypeCode_TIMESTAMP), structpb.NewStringValue(when.Format(time.RFC3339Nano))),
			&datastorepb.Value{Kind: &datastorepb.Value_TimestampValue{TimestampValue: timestamppb.New(when)}}},
		{"DATE", rtGCV(rtType(spannerpb.TypeCode_DATE), structpb.NewStringValue("2026-10-21")),
			&datastorepb.Value{Kind: &datastorepb.Value_DateValue{DateValue: "2026-10-21"}}},
		{"BYTES", rtGCV(rtType(spannerpb.TypeCode_BYTES), structpb.NewStringValue(base64.StdEncoding.EncodeToString(raw))),
			&datastorepb.Value{Kind: &datastorepb.Value_BytesValue{BytesValue: raw}}},
		// The stored text exactly: a re-marshal would turn the 2^53+1 integer into a
		// float64 and could reorder the keys.
		{"JSON", rtGCV(rtType(spannerpb.TypeCode_JSON), structpb.NewStringValue(`{"z":9007199254740993,"a":[1,"x"]}`)),
			&datastorepb.Value{Kind: &datastorepb.Value_JsonValue{JsonValue: `{"z":9007199254740993,"a":[1,"x"]}`}}},
		{"VECTOR", rtGCV(rtVectorType(), vec),
			&datastorepb.Value{Kind: &datastorepb.Value_VectorValue{VectorValue: &datastorepb.VectorValue{Values: []float32{0.25, -1.5, 3}}}}},
	}
	null := &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := genericToValue(c.in)
			if err != nil {
				t.Fatalf("genericToValue: %v", err)
			}
			if !proto.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
		t.Run(c.name+"/NULL", func(t *testing.T) {
			got, err := genericToValue(rtNull(c.in.Type))
			if err != nil {
				t.Fatalf("genericToValue: %v", err)
			}
			if !proto.Equal(got, null) {
				t.Errorf("got %v, want null_value", got)
			}
		})
	}
}

// A result row that holds one of the newly covered types converts as a whole,
// which is the layer the prod failure surfaced at ("encode row").
func TestResultTypes_RowWithDateConverts(t *testing.T) {
	title, err := dsstore.DecodeGenericValue(rtGCV(rtType(spannerpb.TypeCode_STRING), structpb.NewStringValue("call back")))
	if err != nil {
		t.Fatalf("decode title: %v", err)
	}
	due, err := dsstore.DecodeGenericValue(rtGCV(rtType(spannerpb.TypeCode_DATE), structpb.NewStringValue("2026-10-21")))
	if err != nil {
		t.Fatalf("decode due: %v", err)
	}
	row, err := toProtoRow(map[string]dsstore.ColumnValue{
		"title": title,
		"due":   due,
	})
	if err != nil {
		t.Fatalf("toProtoRow: %v", err)
	}
	if got := row.Columns["due"].GetDateValue(); got != "2026-10-21" {
		t.Errorf("due = %v, want date_value 2026-10-21", row.Columns["due"])
	}
}

func TestResultTypes_RefusalsNameTheProblem(t *testing.T) {
	cases := []struct {
		name string
		in   spanner.GenericColumnValue
		want string
	}{
		// D3: a NULL element is not silently a zero.
		{"vector NULL element", rtGCV(rtVectorType(), structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{
			structpb.NewNumberValue(1), structpb.NewNullValue(),
		}})), "NULL element at 1"},
		{"NUMERIC", rtGCV(rtType(spannerpb.TypeCode_NUMERIC), structpb.NewStringValue("1.5")), "unsupported result type NUMERIC"},
		{"NUMERIC NULL", rtNull(rtType(spannerpb.TypeCode_NUMERIC)), "unsupported result type NUMERIC"},
		{"ARRAY<STRING>", rtGCV(&spannerpb.Type{Code: spannerpb.TypeCode_ARRAY, ArrayElementType: rtType(spannerpb.TypeCode_STRING)},
			structpb.NewListValue(&structpb.ListValue{})), "unsupported result type ARRAY<STRING>"},
		{"no type", spanner.GenericColumnValue{Value: structpb.NewStringValue("x")}, "carries no type"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := genericToValue(c.in)
			if err == nil {
				t.Fatalf("got %v, want an error containing %q", got, c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q, want it to contain %q", err, c.want)
			}
		})
	}
}

// D1's no-change claim: the six types the trial decoder handled come back exactly
// as they did, value and NULL alike, with one deliberate exception. legacy is the
// pre-fix function verbatim, kept here only as the oracle.
func TestResultTypes_PreviouslySupportedTypesUnchanged(t *testing.T) {
	when := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	inputs := []spanner.GenericColumnValue{
		rtGCV(rtType(spannerpb.TypeCode_STRING), structpb.NewStringValue("")),
		rtGCV(rtType(spannerpb.TypeCode_STRING), structpb.NewStringValue("héllo")),
		rtGCV(rtType(spannerpb.TypeCode_INT64), structpb.NewStringValue("-9223372036854775808")),
		rtGCV(rtType(spannerpb.TypeCode_INT64), structpb.NewStringValue("0")),
		rtGCV(rtType(spannerpb.TypeCode_FLOAT64), structpb.NewNumberValue(-0.125)),
		rtGCV(rtType(spannerpb.TypeCode_FLOAT64), structpb.NewStringValue("NaN")),
		rtGCV(rtType(spannerpb.TypeCode_FLOAT64), structpb.NewStringValue("Infinity")),
		rtGCV(rtType(spannerpb.TypeCode_BOOL), structpb.NewBoolValue(false)),
		rtGCV(rtType(spannerpb.TypeCode_TIMESTAMP), structpb.NewStringValue(when.Format(time.RFC3339Nano))),
		rtGCV(rtType(spannerpb.TypeCode_BYTES), structpb.NewStringValue("")),
		rtGCV(rtType(spannerpb.TypeCode_BYTES), structpb.NewStringValue(base64.StdEncoding.EncodeToString([]byte("abc")))),
		rtNull(rtType(spannerpb.TypeCode_STRING)),
		rtNull(rtType(spannerpb.TypeCode_INT64)),
		rtNull(rtType(spannerpb.TypeCode_FLOAT64)),
		rtNull(rtType(spannerpb.TypeCode_BOOL)),
		rtNull(rtType(spannerpb.TypeCode_TIMESTAMP)),
	}
	for i, in := range inputs {
		t.Run(fmt.Sprintf("%d_%s", i, in.Type.Code), func(t *testing.T) {
			want, werr := legacyGenericToValue(in)
			got, gerr := genericToValue(in)
			if (werr != nil) != (gerr != nil) {
				t.Fatalf("error mismatch: legacy %v, new %v", werr, gerr)
			}
			if !proto.Equal(got, want) {
				t.Errorf("new %v, legacy %v", got, want)
			}
		})
	}

	// The exception: the legacy decoder read a NULL BYTES as an EMPTY bytes value,
	// because decoding NULL into []byte succeeds with a nil slice. A NULL and an
	// empty value are different facts, and the spec requires NULL in every type to
	// read back as null.
	in := rtNull(rtType(spannerpb.TypeCode_BYTES))
	legacy, err := legacyGenericToValue(in)
	if err != nil {
		t.Fatalf("legacy NULL BYTES: %v", err)
	}
	if _, isBytes := legacy.GetKind().(*datastorepb.Value_BytesValue); !isBytes {
		t.Fatalf("legacy NULL BYTES = %v; the documented exception no longer holds, update this test", legacy)
	}
	got, err := genericToValue(in)
	if err != nil {
		t.Fatalf("NULL BYTES: %v", err)
	}
	if !got.GetNullValue() {
		t.Errorf("NULL BYTES = %v, want null_value", got)
	}
}

// legacyGenericToValue is genericToValue as it was before fix-query-result-types.
func legacyGenericToValue(g spanner.GenericColumnValue) (*datastorepb.Value, error) {
	var s spanner.NullString
	if err := g.Decode(&s); err == nil {
		if !s.Valid {
			return &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}, nil
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: s.StringVal}}, nil
	}
	var i spanner.NullInt64
	if err := g.Decode(&i); err == nil {
		if !i.Valid {
			return &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}, nil
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: i.Int64}}, nil
	}
	var f spanner.NullFloat64
	if err := g.Decode(&f); err == nil {
		if !f.Valid {
			return &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}, nil
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_Float64Value{Float64Value: f.Float64}}, nil
	}
	var b spanner.NullBool
	if err := g.Decode(&b); err == nil {
		if !b.Valid {
			return &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}, nil
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_BoolValue{BoolValue: b.Bool}}, nil
	}
	var ts spanner.NullTime
	if err := g.Decode(&ts); err == nil {
		if !ts.Valid {
			return &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}, nil
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_TimestampValue{TimestampValue: timestamppb.New(ts.Time)}}, nil
	}
	var by []byte
	if err := g.Decode(&by); err == nil {
		return &datastorepb.Value{Kind: &datastorepb.Value_BytesValue{BytesValue: by}}, nil
	}
	return nil, fmt.Errorf("unsupported result type")
}
