// Package dsquery turns the textual form of a relational dataset query
// (`col<op>value` predicates, `col[:asc|:desc]` ordering, projected column names)
// into typed requests against a table's declared columns. It is the ONE
// implementation of that grammar: `jnh datasets query` and the MCP surface's
// `query_rows` both use it (rebuild-mcp-surface), so a predicate means the same
// thing wherever a person or a model writes it.
//
// Every binding is checked against the catalog the caller fetched, so an unknown
// column or an unbindable value is refused before a request is sent.
package dsquery

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Kind classifies a refusal a caller may want to report distinctly.
type Kind int

const (
	// KindInvalid is any other malformed input.
	KindInvalid Kind = iota
	// KindUnknownColumn is a column the table's catalog doesn't hold.
	KindUnknownColumn
	// KindUnsupportedOperator is a construct the platform's filter grammar
	// leaves out (inequality, disjunction, pattern matching).
	KindUnsupportedOperator
)

// Error is a refused query part.
type Error struct {
	Kind Kind
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func refuse(k Kind, format string, a ...any) error {
	return &Error{Kind: k, Msg: fmt.Sprintf(format, a...)}
}

// UnsupportedOperatorText is the platform's own explanation of what its filter
// grammar leaves out.
const UnsupportedOperatorText = "the platform's filter grammar has no inequality operator and no disjunction between predicates; both were considered and cut. Predicates combine conjunctively, so give one predicate for each condition"

// Operators are the predicate operators, longest token first so `<=` is not
// read as `<`.
var Operators = []struct {
	Token string
	Op    datastorepb.Predicate_Operator
}{
	{"<=", datastorepb.Predicate_OPERATOR_LESS_THAN_OR_EQUAL},
	{">=", datastorepb.Predicate_OPERATOR_GREATER_THAN_OR_EQUAL},
	{"=", datastorepb.Predicate_OPERATOR_EQUALS},
	{"<", datastorepb.Predicate_OPERATOR_LESS_THAN},
	{">", datastorepb.Predicate_OPERATOR_GREATER_THAN},
}

// Predicates parses each `col<op>value` predicate.
func Predicates(where []string, cols []*datastorepb.ColumnSchema) ([]*datastorepb.Predicate, error) {
	out := make([]*datastorepb.Predicate, 0, len(where))
	for _, raw := range where {
		p, err := Predicate(raw, cols)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// Predicate parses one `col<op>value` predicate.
func Predicate(raw string, cols []*datastorepb.ColumnSchema) (*datastorepb.Predicate, error) {
	if err := rejectUnsupportedGrammar(raw); err != nil {
		return nil, err
	}
	idx, token := -1, ""
	var op datastorepb.Predicate_Operator
	for i := 0; i < len(raw) && idx < 0; i++ {
		for _, cand := range Operators {
			if strings.HasPrefix(raw[i:], cand.Token) {
				idx, token, op = i, cand.Token, cand.Op
				break
			}
		}
	}
	if idx < 0 {
		return nil, refuse(KindInvalid, "predicate %q has no operator; write it as col=value (ops: =, <, <=, >, >=)", raw)
	}
	name := strings.TrimSpace(raw[:idx])
	literal := strings.TrimSpace(raw[idx+len(token):])
	if name == "" {
		return nil, refuse(KindInvalid, "predicate %q names no column", raw)
	}
	col, ok := FindColumn(cols, name)
	if !ok {
		return nil, refuse(KindUnknownColumn, "no column %q; this table has: %s", name, strings.Join(ColumnNames(cols), ", "))
	}
	value, err := BindValue(col, literal)
	if err != nil {
		return nil, err
	}
	return &datastorepb.Predicate{Column: name, Operator: op, Value: value}, nil
}

// rejectUnsupportedGrammar refuses the constructs the platform's filter grammar
// leaves out, with the API's own explanation. They are caught before parsing so
// `a!=b` reports the missing inequality operator rather than a stray `=`.
func rejectUnsupportedGrammar(raw string) error {
	if strings.Contains(raw, "!=") || strings.Contains(raw, "<>") {
		return refuse(KindUnsupportedOperator, "predicate %q uses inequality: %s", raw, UnsupportedOperatorText)
	}
	if strings.Contains(raw, "==") {
		return refuse(KindInvalid, "predicate %q: write equality as a single '=' (the operator set is =, <, <=, >, >=)", raw)
	}
	upper := strings.ToUpper(raw)
	if strings.Contains(raw, "||") || strings.Contains(upper, " OR ") {
		return refuse(KindUnsupportedOperator, "predicate %q uses disjunction: %s", raw, UnsupportedOperatorText)
	}
	if strings.Contains(raw, "&&") || strings.Contains(upper, " AND ") {
		return refuse(KindUnsupportedOperator, "predicate %q combines conjuncts in one predicate: %s", raw, UnsupportedOperatorText)
	}
	if strings.ContainsAny(raw, "~%") {
		return refuse(KindUnsupportedOperator, "predicate %q uses pattern matching: %s", raw, UnsupportedOperatorText)
	}
	return nil
}

// BindValue renders a literal as a typed Value for the column's declared type.
//
// The type comes from the catalog, so an INT64 column is bound as
// Value_Int64Value, not Value_StringValue, which would compare
// lexicographically and order 10 before 9.
func BindValue(col *datastorepb.ColumnSchema, literal string) (*datastorepb.Value, error) {
	name := col.GetName()
	if literal == "null" {
		return nil, refuse(KindInvalid, "column %q cannot be filtered against null: a row whose column is NULL matches no operator, including equality", name)
	}
	switch col.GetType() {
	case datastorepb.ColumnType_COLUMN_TYPE_STRING:
		return &datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: literal}}, nil
	case datastorepb.ColumnType_COLUMN_TYPE_INT64:
		n, err := strconv.ParseInt(literal, 10, 64)
		if err != nil {
			return nil, refuse(KindInvalid, "column %q is int64; %q is not a whole number", name, literal)
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: n}}, nil
	case datastorepb.ColumnType_COLUMN_TYPE_FLOAT64:
		f, err := strconv.ParseFloat(literal, 64)
		if err != nil {
			return nil, refuse(KindInvalid, "column %q is float64; %q is not a number", name, literal)
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_Float64Value{Float64Value: f}}, nil
	case datastorepb.ColumnType_COLUMN_TYPE_BOOL:
		b, err := strconv.ParseBool(literal)
		if err != nil {
			return nil, refuse(KindInvalid, "column %q is bool; %q is not true or false", name, literal)
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_BoolValue{BoolValue: b}}, nil
	case datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP:
		t, err := time.Parse(time.RFC3339, literal)
		if err != nil {
			return nil, refuse(KindInvalid, "column %q is a timestamp; %q is not RFC3339 (e.g. 2026-08-04T09:00:00Z)", name, literal)
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_TimestampValue{TimestampValue: timestamppb.New(t)}}, nil
	case datastorepb.ColumnType_COLUMN_TYPE_DATE:
		if _, err := time.Parse("2006-01-02", literal); err != nil {
			return nil, refuse(KindInvalid, "column %q is a date; %q is not YYYY-MM-DD", name, literal)
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_DateValue{DateValue: literal}}, nil
	case datastorepb.ColumnType_COLUMN_TYPE_BYTES:
		b, err := base64.StdEncoding.DecodeString(literal)
		if err != nil {
			return nil, refuse(KindInvalid, "column %q is bytes; %q is not standard base64", name, literal)
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_BytesValue{BytesValue: b}}, nil
	case datastorepb.ColumnType_COLUMN_TYPE_JSON:
		if !json.Valid([]byte(literal)) {
			return nil, refuse(KindInvalid, "column %q is json; %q is not a valid JSON document", name, literal)
		}
		return &datastorepb.Value{Kind: &datastorepb.Value_JsonValue{JsonValue: literal}}, nil
	case datastorepb.ColumnType_COLUMN_TYPE_VECTOR:
		return nil, refuse(KindInvalid, "column %q is a vector column and cannot be compared with a predicate; rank by similarity instead", name)
	default:
		return nil, refuse(KindInvalid, "column %q has type %s, which cannot be bound from text", name, TypeLabel(col.GetType()))
	}
}

// OrderBy parses each `col[:asc|:desc]`, refusing a column the catalog doesn't
// hold.
func OrderBy(specs []string, cols []*datastorepb.ColumnSchema, table string) ([]*datastorepb.OrderBy, error) {
	out := make([]*datastorepb.OrderBy, 0, len(specs))
	for _, spec := range specs {
		name, dir, _ := strings.Cut(spec, ":")
		name = strings.TrimSpace(name)
		if _, ok := FindColumn(cols, name); !ok {
			return nil, refuse(KindUnknownColumn, "cannot order by %q: table %q has no such column; it has: %s", name, table, strings.Join(ColumnNames(cols), ", "))
		}
		entry := &datastorepb.OrderBy{Column: name}
		switch strings.ToLower(strings.TrimSpace(dir)) {
		case "", "asc":
		case "desc":
			entry.Descending = true
		default:
			return nil, refuse(KindInvalid, "order direction %q in %q is not asc or desc", dir, spec)
		}
		out = append(out, entry)
	}
	return out, nil
}

// CheckColumns refuses a projected column the catalog doesn't hold.
func CheckColumns(names []string, cols []*datastorepb.ColumnSchema, table string) error {
	for _, n := range names {
		if _, ok := FindColumn(cols, n); !ok {
			return refuse(KindUnknownColumn, "cannot select %q: table %q has no such column; it has: %s", n, table, strings.Join(ColumnNames(cols), ", "))
		}
	}
	return nil
}

// TableColumns returns one table's columns from a fetched catalog, or an error
// naming the tables the dataset does have.
func TableColumns(schema *datastorepb.GetSchemaResponse, table string) ([]*datastorepb.ColumnSchema, error) {
	names := make([]string, 0, len(schema.GetTables()))
	for _, t := range schema.GetTables() {
		if t.GetName() == table {
			return t.GetColumns(), nil
		}
		names = append(names, t.GetName())
	}
	if len(names) == 0 {
		return nil, refuse(KindInvalid, "no table %q: this dataset has no declared tables", table)
	}
	return nil, refuse(KindInvalid, "no table %q; this dataset has: %s", table, strings.Join(names, ", "))
}

// FindColumn finds a column by name.
func FindColumn(cols []*datastorepb.ColumnSchema, name string) (*datastorepb.ColumnSchema, bool) {
	for _, c := range cols {
		if c.GetName() == name {
			return c, true
		}
	}
	return nil, false
}

// ColumnNames lists the columns' names in order.
func ColumnNames(cols []*datastorepb.ColumnSchema) []string {
	out := make([]string, 0, len(cols))
	for _, c := range cols {
		out = append(out, c.GetName())
	}
	return out
}

// TypeLabel names a column type for people: "string", "int64", "timestamp".
func TypeLabel(t datastorepb.ColumnType) string {
	if t == datastorepb.ColumnType_COLUMN_TYPE_UNSPECIFIED {
		return "unknown"
	}
	return strings.ToLower(strings.TrimPrefix(t.String(), "COLUMN_TYPE_"))
}
