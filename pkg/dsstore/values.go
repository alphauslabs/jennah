package dsstore

import (
	"encoding/json"
	"fmt"
	"time"

	"cloud.google.com/go/civil"
	"cloud.google.com/go/spanner"
	spannerpb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// JSONValue carries a raw JSON document string for a COLUMN_TYPE_JSON column.
// Each storage backend converts it into its native parameter type (for example,
// spanner.NullJSON on Spanner or jsonb on PostgreSQL).
type JSONValue string

// StalenessMode selects how a dataset read chooses its snapshot instant.
type StalenessMode uint8

const (
	// StalenessStrong performs an externally consistent read at the latest commit.
	StalenessStrong StalenessMode = iota
	// StalenessMax allows reading from a replica within Duration of now.
	StalenessMax
	// StalenessExact reads at an exact offset Duration in the past.
	StalenessExact
	// StalenessReadTimestamp pins the read to an exact historical Timestamp.
	StalenessReadTimestamp
)

// ReadStaleness is a backend-neutral read snapshot bound. Zero is a strong read.
type ReadStaleness struct {
	Mode      StalenessMode
	Duration  time.Duration
	Timestamp time.Time
}

// StrongRead returns a strong (latest) read bound.
func StrongRead() ReadStaleness { return ReadStaleness{} }

// MaxStaleness returns a bounded-staleness read bound.
func MaxStaleness(d time.Duration) ReadStaleness {
	return ReadStaleness{Mode: StalenessMax, Duration: d}
}

// ExactStaleness returns an exact-staleness read bound.
func ExactStaleness(d time.Duration) ReadStaleness {
	return ReadStaleness{Mode: StalenessExact, Duration: d}
}

// ReadTimestamp returns a read bound pinned to t.
func ReadTimestamp(t time.Time) ReadStaleness {
	return ReadStaleness{Mode: StalenessReadTimestamp, Timestamp: t}
}

// IsStrong reports whether s requests the default strong read.
func (s ReadStaleness) IsStrong() bool { return s.Mode == StalenessStrong }

func (s ReadStaleness) toTimestampBound() (spanner.TimestampBound, bool) {
	switch s.Mode {
	case StalenessMax:
		return spanner.MaxStaleness(s.Duration), true
	case StalenessExact:
		return spanner.ExactStaleness(s.Duration), true
	case StalenessReadTimestamp:
		return spanner.ReadTimestamp(s.Timestamp), true
	default:
		return spanner.TimestampBound{}, false
	}
}

// ColumnValue is one backend-neutral decoded dataset result value. Type holds
// one of the Type* constants (TypeString, TypeInt64, TypeFloat64, TypeBool,
// TypeTimestamp, TypeDate, TypeBytes, TypeJSON, or TypeVector).
type ColumnValue struct {
	Type      string
	Null      bool
	String    string
	Int64     int64
	Float64   float64
	Bool      bool
	Timestamp time.Time
	Date      string // ISO-8601 "YYYY-MM-DD"
	Bytes     []byte
	JSON      string
	Vector    []float32
}

// Native returns the Go value used by cursor encoding and tests (nil when Null).
func (v ColumnValue) Native() any {
	if v.Null {
		return nil
	}
	switch v.Type {
	case TypeString:
		return v.String
	case TypeInt64:
		return v.Int64
	case TypeFloat64:
		return v.Float64
	case TypeBool:
		return v.Bool
	case TypeTimestamp:
		return v.Timestamp
	case TypeDate:
		return v.Date
	case TypeBytes:
		return v.Bytes
	case TypeJSON:
		return JSONValue(v.JSON)
	case TypeVector:
		return v.Vector
	default:
		return nil
	}
}

// spannerParamValue converts domain-typed write/predicate parameters into
// Spanner-bindable values. A JSON document's numbers are first put in the form
// Spanner accepts (see spannerJSON).
func spannerParamValue(v any) any {
	if j, ok := v.(JSONValue); ok {
		return spanner.NullJSON{Value: json.RawMessage(spannerJSON(string(j))), Valid: true}
	}
	return v
}

// DecodeGenericValue decodes one Spanner result value into a backend-neutral
// ColumnValue using the value's declared Spanner type code.
func DecodeGenericValue(g spanner.GenericColumnValue) (ColumnValue, error) {
	if g.Type == nil {
		return ColumnValue{}, fmt.Errorf("result value carries no type")
	}
	if _, isNull := g.Value.GetKind().(*structpb.Value_NullValue); isNull || g.Value == nil {
		typ, ok := spannerResultType(g.Type)
		if !ok {
			return ColumnValue{}, fmt.Errorf("unsupported result type %s", g.Type.Code)
		}
		return ColumnValue{Type: typ, Null: true}, nil
	}
	switch g.Type.Code {
	case spannerpb.TypeCode_STRING:
		var s string
		if err := g.Decode(&s); err != nil {
			return ColumnValue{}, err
		}
		return ColumnValue{Type: TypeString, String: s}, nil
	case spannerpb.TypeCode_INT64:
		var i int64
		if err := g.Decode(&i); err != nil {
			return ColumnValue{}, err
		}
		return ColumnValue{Type: TypeInt64, Int64: i}, nil
	case spannerpb.TypeCode_FLOAT64:
		var f float64
		if err := g.Decode(&f); err != nil {
			return ColumnValue{}, err
		}
		return ColumnValue{Type: TypeFloat64, Float64: f}, nil
	case spannerpb.TypeCode_BOOL:
		var b bool
		if err := g.Decode(&b); err != nil {
			return ColumnValue{}, err
		}
		return ColumnValue{Type: TypeBool, Bool: b}, nil
	case spannerpb.TypeCode_TIMESTAMP:
		var ts time.Time
		if err := g.Decode(&ts); err != nil {
			return ColumnValue{}, err
		}
		return ColumnValue{Type: TypeTimestamp, Timestamp: ts}, nil
	case spannerpb.TypeCode_DATE:
		var d civil.Date
		if err := g.Decode(&d); err != nil {
			return ColumnValue{}, err
		}
		return ColumnValue{Type: TypeDate, Date: d.String()}, nil
	case spannerpb.TypeCode_BYTES:
		var by []byte
		if err := g.Decode(&by); err != nil {
			return ColumnValue{}, err
		}
		return ColumnValue{Type: TypeBytes, Bytes: by}, nil
	case spannerpb.TypeCode_JSON:
		s, ok := g.Value.GetKind().(*structpb.Value_StringValue)
		if !ok {
			return ColumnValue{}, fmt.Errorf("JSON result value is not encoded as text")
		}
		return ColumnValue{Type: TypeJSON, JSON: s.StringValue}, nil
	case spannerpb.TypeCode_ARRAY:
		if g.Type.GetArrayElementType().GetCode() != spannerpb.TypeCode_FLOAT32 {
			return ColumnValue{}, fmt.Errorf("unsupported result type ARRAY<%s>", g.Type.GetArrayElementType().GetCode())
		}
		var elems []spanner.NullFloat32
		if err := g.Decode(&elems); err != nil {
			return ColumnValue{}, err
		}
		vals := make([]float32, len(elems))
		for i, e := range elems {
			if !e.Valid {
				return ColumnValue{}, fmt.Errorf("vector result holds a NULL element at %d", i)
			}
			vals[i] = e.Float32
		}
		return ColumnValue{Type: TypeVector, Vector: vals}, nil
	default:
		return ColumnValue{}, fmt.Errorf("unsupported result type %s", g.Type.Code)
	}
}

func spannerResultType(t *spannerpb.Type) (string, bool) {
	switch t.GetCode() {
	case spannerpb.TypeCode_STRING:
		return TypeString, true
	case spannerpb.TypeCode_INT64:
		return TypeInt64, true
	case spannerpb.TypeCode_FLOAT64:
		return TypeFloat64, true
	case spannerpb.TypeCode_BOOL:
		return TypeBool, true
	case spannerpb.TypeCode_TIMESTAMP:
		return TypeTimestamp, true
	case spannerpb.TypeCode_DATE:
		return TypeDate, true
	case spannerpb.TypeCode_BYTES:
		return TypeBytes, true
	case spannerpb.TypeCode_JSON:
		return TypeJSON, true
	case spannerpb.TypeCode_ARRAY:
		if t.GetArrayElementType().GetCode() == spannerpb.TypeCode_FLOAT32 {
			return TypeVector, true
		}
	}
	return "", false
}
