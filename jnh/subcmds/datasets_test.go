package subcmds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// testColumns is a small catalog covering the types the predicate parser binds
// differently, plus a vector column and a platform-managed one.
var testColumns = []*datastorepb.ColumnSchema{
	{Name: "note_id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
	{Name: "status", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
	{Name: "priority", Type: datastorepb.ColumnType_COLUMN_TYPE_INT64},
	{Name: "score", Type: datastorepb.ColumnType_COLUMN_TYPE_FLOAT64},
	{Name: "archived", Type: datastorepb.ColumnType_COLUMN_TYPE_BOOL},
	{Name: "created_at", Type: datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP},
	{Name: "due_on", Type: datastorepb.ColumnType_COLUMN_TYPE_DATE},
	{Name: "embedding", Type: datastorepb.ColumnType_COLUMN_TYPE_VECTOR, Vector: &datastorepb.VectorOptions{Dimensions: 768, SourceColumn: "body"}},
	{Name: "embedding_truncated", Type: datastorepb.ColumnType_COLUMN_TYPE_BOOL, Managed: true},
}

// TestParsePredicateAcceptsPublishedOperators verifies the mini-syntax accepts
// exactly the operator set the API publishes, and maps each to its enum. The
// two-character operators must win over their prefixes: `>=` is not `>` followed
// by a literal starting with `=`.
func TestParsePredicateAcceptsPublishedOperators(t *testing.T) {
	cases := map[string]datastorepb.Predicate_Operator{
		"priority=2":  datastorepb.Predicate_OPERATOR_EQUALS,
		"priority<2":  datastorepb.Predicate_OPERATOR_LESS_THAN,
		"priority<=2": datastorepb.Predicate_OPERATOR_LESS_THAN_OR_EQUAL,
		"priority>2":  datastorepb.Predicate_OPERATOR_GREATER_THAN,
		"priority>=2": datastorepb.Predicate_OPERATOR_GREATER_THAN_OR_EQUAL,
	}
	for input, want := range cases {
		got, err := parsePredicate(input, testColumns)
		if err != nil {
			t.Fatalf("parsePredicate(%q) = error %v, want it accepted", input, err)
		}
		if got.GetOperator() != want {
			t.Errorf("parsePredicate(%q) operator = %v, want %v", input, got.GetOperator(), want)
		}
		if got.GetColumn() != "priority" {
			t.Errorf("parsePredicate(%q) column = %v, want priority", input, got.GetColumn())
		}
	}
}

// TestParsePredicateRejectsUnsupportedGrammar verifies the parser refuses
// everything the platform's filter grammar leaves out — inequality and
// disjunction above all — locally, with the API's own explanation, rather than
// sending a request the server would reject.
func TestParsePredicateRejectsUnsupportedGrammar(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"status!=open", "inequality"},
		{"status<>open", "inequality"},
		{"status=open || status=closed", "disjunction"},
		{"status=open OR status=closed", "disjunction"},
		{"status=open AND priority=2", "conjuncts in one predicate"},
		{"status=open && priority=2", "conjuncts in one predicate"},
		{"status~open", "pattern matching"},
		{"status=%open%", "pattern matching"},
		{"status==open", "single '='"},
		{"status", "no operator"},
		{"=open", "names no column"},
	}
	for _, c := range cases {
		_, err := parsePredicate(c.input, testColumns)
		if err == nil {
			t.Errorf("parsePredicate(%q) was accepted; want it refused locally", c.input)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("parsePredicate(%q) error = %q, want it to mention %q", c.input, err.Error(), c.want)
		}
	}
}

// TestParsePredicateBindsDeclaredType verifies a predicate binds the value as
// the column's DECLARED type rather than as a string.
//
// This is the whole point of reading the catalog before building the request: an
// INT64 bound as a string would compare lexicographically and order 10 before 9.
// The assertion is on the oneof ARM the value took, which is what decides the
// comparison the server performs.
func TestParsePredicateBindsDeclaredType(t *testing.T) {
	t.Run("int64", func(t *testing.T) {
		p := mustParse(t, "priority>=2")
		k, ok := p.GetValue().GetKind().(*datastorepb.Value_Int64Value)
		if !ok {
			t.Fatalf("value = %T, want *Value_Int64Value (a string arm would compare lexicographically)", p.GetValue().GetKind())
		}
		if k.Int64Value != 2 {
			t.Errorf("int64Value = %d, want 2", k.Int64Value)
		}
	})
	t.Run("string", func(t *testing.T) {
		p := mustParse(t, "status=open")
		k, ok := p.GetValue().GetKind().(*datastorepb.Value_StringValue)
		if !ok {
			t.Fatalf("value = %T, want *Value_StringValue", p.GetValue().GetKind())
		}
		if k.StringValue != "open" {
			t.Errorf("stringValue = %q, want open", k.StringValue)
		}
	})
	t.Run("float64", func(t *testing.T) {
		p := mustParse(t, "score>=0.5")
		k, ok := p.GetValue().GetKind().(*datastorepb.Value_Float64Value)
		if !ok {
			t.Fatalf("value = %T, want *Value_Float64Value", p.GetValue().GetKind())
		}
		if k.Float64Value != 0.5 {
			t.Errorf("float64Value = %v, want 0.5", k.Float64Value)
		}
	})
	t.Run("bool", func(t *testing.T) {
		p := mustParse(t, "archived=true")
		k, ok := p.GetValue().GetKind().(*datastorepb.Value_BoolValue)
		if !ok || !k.BoolValue {
			t.Fatalf("value = %T, want *Value_BoolValue(true)", p.GetValue().GetKind())
		}
	})
	t.Run("timestamp", func(t *testing.T) {
		p := mustParse(t, "created_at>=2026-08-04T09:00:00Z")
		k, ok := p.GetValue().GetKind().(*datastorepb.Value_TimestampValue)
		if !ok {
			t.Fatalf("value = %T, want *Value_TimestampValue", p.GetValue().GetKind())
		}
		if got := k.TimestampValue.AsTime().Format("2006-01-02T15:04:05Z"); got != "2026-08-04T09:00:00Z" {
			t.Errorf("timestampValue = %s, want the parsed instant", got)
		}
	})
	t.Run("date", func(t *testing.T) {
		p := mustParse(t, "due_on<=2026-08-04")
		k, ok := p.GetValue().GetKind().(*datastorepb.Value_DateValue)
		if !ok {
			t.Fatalf("value = %T, want *Value_DateValue", p.GetValue().GetKind())
		}
		if k.DateValue != "2026-08-04" {
			t.Errorf("dateValue = %q, want 2026-08-04", k.DateValue)
		}
	})
}

func mustParse(t *testing.T, input string) *datastorepb.Predicate {
	t.Helper()
	p, err := parsePredicate(input, testColumns)
	if err != nil {
		t.Fatalf("parsePredicate(%q) = error %v", input, err)
	}
	return p
}

// TestParsePredicateTypeMismatch verifies a literal that is not a value of the
// column's declared type is refused locally, naming the type it needed.
func TestParsePredicateTypeMismatch(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"priority>=high", "not a whole number"},
		{"score>=high", "not a number"},
		{"archived=maybe", "not true or false"},
		{"created_at>=yesterday", "not RFC3339"},
		{"due_on<=08/04/2026", "not YYYY-MM-DD"},
		{"embedding=x", "cannot be compared with a predicate"},
		{"status=null", "matches no operator"},
	}
	for _, c := range cases {
		_, err := parsePredicate(c.input, testColumns)
		if err == nil {
			t.Errorf("parsePredicate(%q) was accepted; want it refused", c.input)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("parsePredicate(%q) error = %q, want it to mention %q", c.input, err.Error(), c.want)
		}
	}
}

// TestParsePredicateUnknownColumn verifies an unknown column is caught locally
// and the error lists the columns the table does have — a better message than
// the server's not-found, and the reason the catalog read is worth its round
// trip.
func TestParsePredicateUnknownColumn(t *testing.T) {
	_, err := parsePredicate("priorty=2", testColumns)
	if err == nil {
		t.Fatal("an unknown column was accepted; want it refused before any request")
	}
	if !strings.Contains(err.Error(), `no column "priorty"`) {
		t.Errorf("error = %q, want it to name the unknown column", err.Error())
	}
	for _, name := range []string{"note_id", "priority", "status"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error = %q, want it to list the actual column %q", err.Error(), name)
		}
	}
}

// TestBuildOrderByAndSelectRejectUnknownColumns verifies ordering and projection
// are checked against the catalog too, not only predicates.
func TestBuildOrderByAndSelectRejectUnknownColumns(t *testing.T) {
	if _, err := buildOrderBy([]string{"nope:desc"}, testColumns, "notes"); err == nil {
		t.Error("order by an unknown column was accepted")
	} else if !strings.Contains(err.Error(), "priority") {
		t.Errorf("error = %q, want it to list the actual columns", err.Error())
	}
	if err := checkColumns([]string{"nope"}, testColumns, "notes"); err == nil {
		t.Error("selecting an unknown column was accepted")
	}

	order, err := buildOrderBy([]string{"priority:desc", "status"}, testColumns, "notes")
	if err != nil {
		t.Fatalf("buildOrderBy = error %v", err)
	}
	if order[0].GetColumn() != "priority" || !order[0].GetDescending() {
		t.Errorf("order[0] = %v, want priority descending", order[0])
	}
	if order[1].GetDescending() {
		t.Errorf("order[1] = %v, want ascending (the default)", order[1])
	}
	if _, err := buildOrderBy([]string{"priority:sideways"}, testColumns, "notes"); err == nil {
		t.Error("an unknown sort direction was accepted")
	}
}

// declaredNotes is the declaration side of the diff; catalogNotes is the catalog
// side. They are different messages — a declaration cannot carry output-only
// fields like `managed` — which is itself part of what the diff has to reconcile.
func declaredCol(name string, typ datastorepb.ColumnType, nullable bool) *datastorepb.ColumnDeclaration {
	return &datastorepb.ColumnDeclaration{Name: name, Type: typ, Nullable: nullable}
}

func catalogCol(name string, typ datastorepb.ColumnType, nullable bool) *datastorepb.ColumnSchema {
	return &datastorepb.ColumnSchema{Name: name, Type: typ, Nullable: nullable}
}

// TestDiffSchemaNoOp verifies a declaration the catalog already satisfies
// reports no change, so a caller learns that without waiting for DDL.
func TestDiffSchemaNoOp(t *testing.T) {
	catalog := []*datastorepb.TableSchema{{
		Name: "notes",
		Columns: []*datastorepb.ColumnSchema{
			catalogCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			catalogCol("body", datastorepb.ColumnType_COLUMN_TYPE_STRING, true),
		},
		PrimaryKey: []string{"note_id"},
	}}
	declared := []*datastorepb.TableDeclaration{{
		Name: "notes",
		Columns: []*datastorepb.ColumnDeclaration{
			declaredCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			declaredCol("body", datastorepb.ColumnType_COLUMN_TYPE_STRING, true),
		},
		PrimaryKey: []string{"note_id"},
	}}
	d := diffSchema(declared, catalog)
	if !d.empty() {
		t.Errorf("diff = %+v, want no change for an identical declaration", d)
	}
	if len(d.destructive) != 0 {
		t.Errorf("destructive = %v, want none", d.destructive)
	}
}

// TestDiffSchemaAdditive verifies new tables, new columns, and new indexes are
// reported, and that a catalog column the declaration omits is NOT treated as a
// drop — this surface is additive, and the server leaves an unnamed column
// alone.
func TestDiffSchemaAdditive(t *testing.T) {
	catalog := []*datastorepb.TableSchema{{
		Name: "notes",
		Columns: []*datastorepb.ColumnSchema{
			catalogCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			catalogCol("body", datastorepb.ColumnType_COLUMN_TYPE_STRING, true),
		},
		PrimaryKey: []string{"note_id"},
	}}
	declared := []*datastorepb.TableDeclaration{
		{
			Name: "notes",
			// `body` is omitted on purpose: an omitted column is not a drop.
			Columns: []*datastorepb.ColumnDeclaration{
				declaredCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
				declaredCol("priority", datastorepb.ColumnType_COLUMN_TYPE_INT64, true),
			},
			Indexes: []*datastorepb.IndexDeclaration{{Name: "by_priority", Columns: []string{"priority"}}},
		},
		{Name: "tags", Columns: []*datastorepb.ColumnDeclaration{declaredCol("tag", datastorepb.ColumnType_COLUMN_TYPE_STRING, false)}},
	}
	d := diffSchema(declared, catalog)
	if len(d.destructive) != 0 {
		t.Fatalf("destructive = %v, want none: omitting a column is not a drop", d.destructive)
	}
	if len(d.newTables) != 1 || !strings.Contains(d.newTables[0], "tags") {
		t.Errorf("newTables = %v, want the added table", d.newTables)
	}
	if len(d.newColumns) != 1 || !strings.Contains(d.newColumns[0], "notes.priority") {
		t.Errorf("newColumns = %v, want the added column", d.newColumns)
	}
	if len(d.newIndexes) != 1 || !strings.Contains(d.newIndexes[0], "notes.by_priority") {
		t.Errorf("newIndexes = %v, want the added index", d.newIndexes)
	}
	if d.empty() {
		t.Error("diff reports empty despite additions")
	}
}

// TestDiffSchemaAdditiveNotNullRefused verifies a new NOT NULL column on an
// existing table is refused locally: the server refuses it whatever the table's
// row count, so it must not be sent.
func TestDiffSchemaAdditiveNotNullRefused(t *testing.T) {
	catalog := []*datastorepb.TableSchema{{
		Name:    "notes",
		Columns: []*datastorepb.ColumnSchema{catalogCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false)},
	}}
	declared := []*datastorepb.TableDeclaration{{
		Name: "notes",
		Columns: []*datastorepb.ColumnDeclaration{
			declaredCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			declaredCol("priority", datastorepb.ColumnType_COLUMN_TYPE_INT64, false), // NOT NULL
		},
	}}
	d := diffSchema(declared, catalog)
	if len(d.destructive) != 1 || !strings.Contains(d.destructive[0], "NOT NULL") {
		t.Errorf("destructive = %v, want the NOT NULL refusal", d.destructive)
	}
	if len(d.newColumns) != 0 {
		t.Errorf("newColumns = %v, want none: a refused column is not a change", d.newColumns)
	}
}

// TestDiffSchemaDestructive verifies every change the server refuses is caught
// before any request is sent, and that they are collected rather than reported
// one at a time.
// TestSchemaDeclareDryRunIsTheSharedOne verifies a declaration under the shared
// dry run sends no DDL and is stopped by the shared interception, which is what
// `declare` now relies on instead of its own flag.
//
// The command used to declare a private --dry-run, which shadowed the shared one:
// on that command the shared flag's variable could never be set, so this
// interception was unreachable and one binary held two dry-run mechanisms. With
// the private flag gone, the declare call is what stops, and it stops here.
func TestSchemaDeclareDryRunIsTheSharedOne(t *testing.T) {
	resetPresentation(t)
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Method+" "+r.URL.Path)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	params.DryRun = true
	t.Cleanup(func() { params.DryRun = false })

	cl := newClient(srv.URL)
	in := &datastorepb.DeclareTablesRequest{Tables: []*datastorepb.TableDeclaration{{
		Name:       "notes",
		Columns:    []*datastorepb.ColumnDeclaration{{Name: "note_id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING}},
		PrimaryKey: []string{"note_id"},
	}}}
	var out datastorepb.DeclareTablesResponse
	printed := captureStdout(t, func() {
		_, err := cl.declareTables(context.Background(), "at_test", "ds1", in, &out)
		if !errors.Is(err, ErrDryRun) {
			t.Fatalf("err = %v, want the dry-run sentinel", err)
		}
	})
	if len(sent) != 0 {
		t.Fatalf("a dry run issued %v, want no DDL", sent)
	}
	if !strings.Contains(printed, "POST /v1/datasets/ds1/schema:declare") {
		t.Errorf("stdout = %q, want the request it would have sent", printed)
	}
	if !strings.Contains(printed, "notes") {
		t.Errorf("stdout = %q, want the table it would have declared", printed)
	}

	// A read is not a mutation: the catalog fetch the diff is computed from still
	// happens, which is why the diff prints on a dry run at all.
	var schema datastorepb.GetSchemaResponse
	if _, err := cl.getSchema(context.Background(), "at_test", "ds1", &schema); err != nil {
		t.Fatalf("the catalog read was blocked by --dry-run: %v", err)
	}
	if len(sent) != 1 || !strings.HasPrefix(sent[0], http.MethodGet) {
		t.Fatalf("requests = %v, want exactly one GET", sent)
	}
}

// TestSchemaDeclareHasNoPrivateDryRun pins the removal itself: the flag must be
// gone, not hidden, so the shared one is what a caller reaches.
func TestSchemaDeclareHasNoPrivateDryRun(t *testing.T) {
	cmd := datasetSchemaDeclareCmd()
	if f := cmd.LocalNonPersistentFlags().Lookup("dry-run"); f != nil {
		t.Error("declare still declares its own --dry-run, which shadows the shared one")
	}
}

func TestDiffSchemaDestructive(t *testing.T) {
	catalog := []*datastorepb.TableSchema{{
		Name: "notes",
		Columns: []*datastorepb.ColumnSchema{
			catalogCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			catalogCol("priority", datastorepb.ColumnType_COLUMN_TYPE_INT64, true),
			{Name: "embedding", Type: datastorepb.ColumnType_COLUMN_TYPE_VECTOR, Vector: &datastorepb.VectorOptions{Dimensions: 768, SourceColumn: "body"}},
			{Name: "embedding_truncated", Type: datastorepb.ColumnType_COLUMN_TYPE_BOOL, Managed: true},
		},
		PrimaryKey: []string{"note_id"},
		Indexes:    []*datastorepb.IndexDeclaration{{Name: "by_priority", Columns: []string{"priority"}}},
	}}
	declared := []*datastorepb.TableDeclaration{{
		Name: "notes",
		Columns: []*datastorepb.ColumnDeclaration{
			declaredCol("priority", datastorepb.ColumnType_COLUMN_TYPE_STRING, true),                                                   // retype
			{Name: "embedding", Type: datastorepb.ColumnType_COLUMN_TYPE_VECTOR, Vector: &datastorepb.VectorOptions{Dimensions: 1536}}, // width + source change
			declaredCol("embedding_truncated", datastorepb.ColumnType_COLUMN_TYPE_BOOL, false),                                         // platform-managed
			declaredCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, true),                                                    // nullability
		},
		PrimaryKey: []string{"note_id", "priority"},                                                      // key change
		Indexes:    []*datastorepb.IndexDeclaration{{Name: "by_priority", Columns: []string{"note_id"}}}, // index redefined
	}}
	d := diffSchema(declared, catalog)
	want := []string{"retyped", "vector width", "embedding source", "platform-managed", "nullability", "primary key", "redefined"}
	joined := strings.Join(d.destructive, "\n")
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Errorf("destructive = %v, want it to catch %q", d.destructive, w)
		}
	}
}

// TestReadDeclarationNormalizes verifies a hand-written file may use snake_case
// field names and short column types, and that a dataset_id in the file is
// dropped — it is a route path parameter, and honoring one from the body would
// let a file silently target another dataset.
func TestReadDeclarationNormalizes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "decl.yaml")
	body := `dataset_id: some-other-dataset
tables:
  - name: notes
    primary_key: [note_id]
    columns:
      - name: note_id
        type: string
      - name: body
        type: STRING
        nullable: true
      - name: embedding
        type: vector
        vector:
          dimensions: 768
          source_column: body
    indexes:
      - name: by_body
        columns: [body]
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	decl, err := readDeclaration(path)
	if err != nil {
		t.Fatalf("readDeclaration = error %v", err)
	}
	if decl.GetDatasetId() != "" {
		t.Errorf("datasetId = %q, want it dropped: the route carries it", decl.GetDatasetId())
	}
	if len(decl.GetTables()) != 1 {
		t.Fatalf("tables = %d, want 1", len(decl.GetTables()))
	}
	tbl := decl.GetTables()[0]
	if len(tbl.GetPrimaryKey()) != 1 || tbl.GetPrimaryKey()[0] != "note_id" {
		t.Errorf("primaryKey = %v, want snake_case primary_key to have been read", tbl.GetPrimaryKey())
	}
	for _, c := range tbl.GetColumns() {
		if c.GetType() == datastorepb.ColumnType_COLUMN_TYPE_UNSPECIFIED {
			t.Errorf("column %q type is unspecified; the shorthand was not expanded", c.GetName())
		}
	}
	vec := tbl.GetColumns()[2]
	if vec.GetVector().GetSourceColumn() != "body" || vec.GetVector().GetDimensions() != 768 {
		t.Errorf("vector options = %+v, want dimensions and source_column read", vec.GetVector())
	}
	if len(tbl.GetIndexes()) != 1 || tbl.GetIndexes()[0].GetName() != "by_body" {
		t.Errorf("indexes = %v, want the declared index", tbl.GetIndexes())
	}
}

// TestReadRequestProtoDropsDatasetID verifies the dataset a request acts on comes
// from the command line, never from the file.
func TestReadRequestProtoDropsDatasetID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.json")
	if err := os.WriteFile(path, []byte(`{"dataset_id":"other","relational":{"table":"notes"}}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	var in datastorepb.QueryDataRequest
	if err := readRequestProto(path, "dataset_id", nil, &in); err != nil {
		t.Fatalf("readRequestProto = error %v", err)
	}
	if in.GetDatasetId() != "" {
		t.Error("dataset_id from the file survived into the request")
	}
	if in.GetRelational().GetTable() != "notes" {
		t.Error("relational section was dropped")
	}
}

// TestReadRequestProtoRefusesUnknownFields verifies a key the request does not
// define is refused rather than dropped. It used to be tolerated, on the reasoning
// that a file might be written against a newer API; but an unknown field is never
// sent, so tolerating it only ever sent a different request than the file
// described (fix-cli-request-unknown-fields).
func TestReadRequestProtoRefusesUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.json")
	if err := os.WriteFile(path, []byte(`{"relational":{"table":"notes"},"someFutureSection":{"x":1}}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	var in datastorepb.QueryDataRequest
	err := readRequestProto(path, "dataset_id", nil, &in)
	if err == nil {
		t.Fatal("readRequestProto accepted a field the request does not define")
	}
	if got := classify(err); got.Reason != ReasonUnknownRequestField || !strings.Contains(got.Message, "someFutureSection") {
		t.Errorf("refusal = %s %q, want %s naming someFutureSection", got.Reason, got.Message, ReasonUnknownRequestField)
	}
}

// TestReadRequestProtoPreservesColumnNames pins a regression: `Row.columns` is a
// proto MAP keyed by the tenant's own column names, so nothing in the read path
// may rewrite its keys.
//
// An earlier version normalized every object key in the file to lowerCamelCase
// so the CLI's own edits could target one spelling. That silently renamed the
// column `note_id` to `noteId`, and the commit came back "insert omits
// primary-key column note_id" — a corruption of tenant data by a cosmetic
// rewrite. Field-name spelling is protojson's job; the CLI touches neither.
func TestReadRequestProtoPreservesColumnNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "commit.yaml")
	body := `operations:
  - table: notes
    type: OPERATION_TYPE_INSERT
    row:
      columns:
        note_id:  { string_value: "n-1" }
        total_cents: { int64_value: "1999" }
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	var in datastorepb.CommitDataRequest
	if err := readRequestProto(path, "dataset_id", nil, &in); err != nil {
		t.Fatalf("readRequestProto = error %v", err)
	}
	cols := in.GetOperations()[0].GetRow().GetColumns()
	if _, ok := cols["note_id"]; !ok {
		t.Fatalf("columns = %v, want the key %q verbatim (a rewritten key drops the primary key)", keysOf(cols), "note_id")
	}
	if _, bad := cols["noteId"]; bad {
		t.Error("a column key was camelCased; tenant column names must survive verbatim")
	}
	// The snake_case VALUE field names inside a Value are protojson's to resolve,
	// and it accepts them without help.
	if got := cols["total_cents"].GetInt64Value(); got != 1999 {
		t.Errorf("total_cents = %d, want 1999 bound as int64", got)
	}
}

func keysOf(m map[string]*datastorepb.Value) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestBuildPrimaryKeyPredicatesBoundsToOneRow verifies delete-row refuses
// anything that would not identify exactly one row: a partial key (which deletes
// every row sharing the named prefix) or a non-key column.
func TestBuildPrimaryKeyPredicatesBoundsToOneRow(t *testing.T) {
	schema := &datastorepb.GetSchemaResponse{Tables: []*datastorepb.TableSchema{{
		Name: "notes",
		Columns: []*datastorepb.ColumnSchema{
			catalogCol("tenant", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			catalogCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			catalogCol("priority", datastorepb.ColumnType_COLUMN_TYPE_INT64, false),
		},
		PrimaryKey: []string{"tenant", "note_id"},
	}}}

	if _, err := buildPrimaryKeyPredicates(schema, "notes", []string{"tenant=t1"}); err == nil {
		t.Error("a partial primary key was accepted; want it refused")
	} else if !strings.Contains(err.Error(), "note_id") {
		t.Errorf("error = %q, want it to name the missing key column", err.Error())
	}

	if _, err := buildPrimaryKeyPredicates(schema, "notes", []string{"tenant=t1", "note_id=n1", "priority=2"}); err == nil {
		t.Error("a non-key column was accepted; want it refused")
	} else if !strings.Contains(err.Error(), "priority") {
		t.Errorf("error = %q, want it to name the non-key column", err.Error())
	}

	preds, err := buildPrimaryKeyPredicates(schema, "notes", []string{"note_id=n1", "tenant=t1"})
	if err != nil {
		t.Fatalf("a full primary key was refused: %v", err)
	}
	if len(preds) != 2 {
		t.Fatalf("predicates = %d, want one per key column", len(preds))
	}
	// Predicates follow key order, not flag order.
	if preds[0].GetColumn() != "tenant" {
		t.Errorf("predicates[0] = %v, want the first primary-key column", preds[0])
	}
	for _, p := range preds {
		if p.GetOperator() != datastorepb.Predicate_OPERATOR_EQUALS {
			t.Errorf("operator = %v, want equality for every key column", p.GetOperator())
		}
	}
}

// TestTableColumnsUnknownTable verifies an unknown table is refused with the
// dataset's actual tables named.
func TestTableColumnsUnknownTable(t *testing.T) {
	schema := &datastorepb.GetSchemaResponse{Tables: []*datastorepb.TableSchema{{Name: "notes"}, {Name: "tags"}}}
	if _, err := tableColumns(schema, "note"); err == nil {
		t.Fatal("an unknown table was accepted")
	} else if !strings.Contains(err.Error(), "notes") || !strings.Contains(err.Error(), "tags") {
		t.Errorf("error = %q, want it to list the dataset's tables", err.Error())
	}

	empty := &datastorepb.GetSchemaResponse{}
	if _, err := tableColumns(empty, "notes"); err == nil {
		t.Fatal("a table lookup against an empty catalog was accepted")
	} else if !strings.Contains(err.Error(), "no declared tables") {
		t.Errorf("error = %q, want it to say the dataset has no tables yet", err.Error())
	}
}

// TestRunVectorQueryRefusesInexpressibleFlags verifies the flags that only make
// sense for an enumerable listing are refused for the vector section rather than
// silently dropped: it is a top-N ranking with neither an ordering to choose nor
// a continuation to walk.
func TestRunVectorQueryRefusesInexpressibleFlags(t *testing.T) {
	cases := []struct {
		spec vectorQuerySpec
		want string
	}{
		{vectorQuerySpec{table: "notes", queryText: "hi"}, "--vector-column"},
		{vectorQuerySpec{table: "notes", column: "embedding", queryText: "hi", orderBy: []string{"priority:desc"}}, "--order-by is not expressible"},
		{vectorQuerySpec{table: "notes", column: "embedding", queryText: "hi", all: true}, "--all is not expressible"},
		{vectorQuerySpec{table: "notes", column: "status", queryText: "hi"}, "not a vector column"},
		{vectorQuerySpec{table: "notes", column: "nope", queryText: "hi"}, "has no column"},
	}
	for _, c := range cases {
		// Every guard runs before any network work, so a nil client is never used.
		err := runVectorQuery(t.Context(), nil, nil, "ds1", c.spec, testColumns)
		if err == nil {
			t.Errorf("spec %+v was accepted; want it refused", c.spec)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("error = %q, want it to mention %q", err.Error(), c.want)
		}
	}
}

// TestVectorQueryRefusesCallerSuppliedColumn verifies --near is refused for a
// vector column that declares no embedding source: the platform will not guess
// which model to embed a query with for vectors it did not produce.
func TestVectorQueryRefusesCallerSuppliedColumn(t *testing.T) {
	cols := []*datastorepb.ColumnSchema{{
		Name:   "embedding",
		Type:   datastorepb.ColumnType_COLUMN_TYPE_VECTOR,
		Vector: &datastorepb.VectorOptions{Dimensions: 768},
	}}
	err := runVectorQuery(t.Context(), nil, nil, "ds1", vectorQuerySpec{table: "notes", column: "embedding", queryText: "hi"}, cols)
	if err == nil {
		t.Fatal("--near against a caller-supplied-only column was accepted")
	}
	if !strings.Contains(err.Error(), "caller-supplied only") || !strings.Contains(err.Error(), "--from-file") {
		t.Errorf("error = %q, want it to explain why and point at the escape hatch", err.Error())
	}
}

// TestCheckQueryFlags verifies a flag combination the request shape cannot carry
// is named rather than silently dropped, and that the check runs on flags alone
// — no credential, no catalog read.
func TestCheckQueryFlags(t *testing.T) {
	if err := checkQueryFlags("q.json", "notes", "", "", "", nil, nil, nil, 0, false); err == nil {
		t.Error("--from-file with --table was accepted; want the conflict named")
	} else if !strings.Contains(err.Error(), "carries the whole request") {
		t.Errorf("error = %q, want it to say the file carries the whole request", err.Error())
	}
	if err := checkQueryFlags("q.json", "", "", "", "", nil, nil, nil, 10, false); err == nil {
		t.Error("--from-file with --limit was accepted")
	}
	if err := checkQueryFlags("", "", "", "", "", nil, nil, nil, 0, false); err == nil {
		t.Error("a query naming no table and no file was accepted")
	} else if !strings.Contains(err.Error(), "--table is required") {
		t.Errorf("error = %q, want it to require --table", err.Error())
	}
	if err := checkQueryFlags("", "notes", "", "embedding", "", nil, nil, nil, 0, false); err == nil {
		t.Error("--vector-column without --near was accepted")
	}
	if err := checkQueryFlags("q.json", "", "", "", "", nil, nil, nil, 0, false); err != nil {
		t.Errorf("--from-file alone = error %v, want it accepted", err)
	}
	if err := checkQueryFlags("", "notes", "", "", "", []string{"a=1"}, nil, nil, 20, false); err != nil {
		t.Errorf("a plain relational read = error %v, want it accepted", err)
	}
	if err := checkQueryFlags("q.json", "", "", "", "tok", nil, nil, nil, 0, false); err == nil {
		t.Error("--from-file with --page-token was accepted; the file carries relational.page_token")
	}
	if err := checkQueryFlags("", "docs", "fast animal", "embedding", "tok", nil, nil, nil, 0, false); err == nil {
		t.Error("--page-token with --near was accepted; a vector ranking has no next page")
	}
	if err := checkQueryFlags("", "notes", "", "", "tok", nil, nil, nil, 0, true); err == nil {
		t.Error("--page-token with --all was accepted; the walk would print a partial listing as complete")
	}
	if err := checkQueryFlags("", "notes", "", "", "tok", []string{"a=1"}, nil, nil, 20, false); err != nil {
		t.Errorf("a continued relational read = error %v, want it accepted", err)
	}
}

// TestRelationalRequestCarriesPageToken verifies --page-token lands in the
// relational section, where the server reads it.
func TestRelationalRequestCarriesPageToken(t *testing.T) {
	rel := relationalQuerySpec{table: "notes", limit: 3, pageToken: "tok"}.request().GetRelational()
	if rel.GetPageToken() != "tok" || rel.GetLimit() != 3 {
		t.Errorf("relational = %v, want page_token tok and limit 3", rel)
	}
}

// TestRelationalRequestOmitsEmptySections verifies the request carries only what
// was asked for. The walk's pinning is covered by TestWalkQueryFromFile*.
func TestRelationalRequestOmitsEmptySections(t *testing.T) {
	in := relationalQuerySpec{table: "notes"}.request()
	rel := in.GetRelational()
	if rel == nil {
		t.Fatal("relational section missing")
	}
	if len(rel.GetSelect()) != 0 || len(rel.GetWhere()) != 0 || len(rel.GetOrderBy()) != 0 {
		t.Errorf("relational = %v, want no projection/predicates/ordering when none was requested", rel)
	}
	if rel.GetLimit() != 0 || rel.GetPageToken() != "" {
		t.Errorf("relational = %v, want no limit or page token", rel)
	}
	if in.GetStaleness() != nil {
		t.Error("request carries staleness for an unpinned read")
	}
	if got := (relationalQuerySpec{table: "notes", limit: 20}).request().GetRelational().GetLimit(); got != 20 {
		t.Errorf("limit = %d, want 20 carried", got)
	}
}

// fix-keyset-order-agreement §5.2: the staleness rule for an --all walk over a
// file-carried request: pin when the file carries none, walk unchanged when it carries
// an exact read timestamp, refuse naming the conflict for any other mode.
func TestWalkPin(t *testing.T) {
	ts := timestamppb.New(mustTime(t, "2026-10-07T09:00:00Z"))
	for _, tc := range []struct {
		name      string
		staleness *datastorepb.ReadStaleness
		pin       bool
		refuse    string
	}{
		{"none", nil, true, ""},
		{"read timestamp", &datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ReadTimestamp{ReadTimestamp: ts}}, false, ""},
		{"max staleness", &datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_MaxStaleness{MaxStaleness: durationpb.New(time.Second)}}, false, "max_staleness"},
		{"exact staleness", &datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ExactStaleness{ExactStaleness: durationpb.New(time.Second)}}, false, "exact_staleness"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pin, err := walkPin(&datastorepb.QueryDataRequest{Staleness: tc.staleness})
			if tc.refuse != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refuse) {
					t.Fatalf("err = %v, want a refusal naming %s", err, tc.refuse)
				}
				return
			}
			if err != nil || pin != tc.pin {
				t.Fatalf("walkPin = %v, %v; want %v, nil", pin, err, tc.pin)
			}
		})
	}
}

// queryServer is a fake data:query endpoint that pages rows two at a time and
// records every request it was sent.
func queryServer(t *testing.T, rows []string, readTS *timestamppb.Timestamp) (*httptest.Server, *[]*datastorepb.QueryDataRequest) {
	t.Helper()
	var seen []*datastorepb.QueryDataRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/data:query") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var in datastorepb.QueryDataRequest
		if err := protojson.Unmarshal(body, &in); err != nil {
			t.Errorf("request body is not a QueryDataRequest: %v", err)
		}
		seen = append(seen, &in)
		start := 0
		if tok := in.GetRelational().GetPageToken(); tok != "" {
			start, _ = strconv.Atoi(tok)
		}
		end := start + 2
		if end > len(rows) {
			end = len(rows)
		}
		resp := &datastorepb.QueryDataResponse{Relational: &datastorepb.RelationalResult{}, ReadTimestamp: readTS}
		for _, id := range rows[start:end] {
			resp.Relational.Rows = append(resp.Relational.Rows, &datastorepb.Row{Columns: map[string]*datastorepb.Value{
				"id": {Kind: &datastorepb.Value_StringValue{StringValue: id}},
			}})
		}
		if end < len(rows) {
			resp.NextPageToken = strconv.Itoa(end)
		}
		b, _ := protojson.Marshal(resp)
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

// §5.1: --all walks a file-carried request to exhaustion, rewriting only the page
// token, pinned to the first page, and sending the vector section once.
func TestWalkQueryFromFileFollowsPagesToExhaustion(t *testing.T) {
	readTS := timestamppb.New(mustTime(t, "2026-10-07T09:00:00Z"))
	srv, seen := queryServer(t, []string{"a", "b", "c", "d", "e"}, readTS)
	in := &datastorepb.QueryDataRequest{
		Relational: &datastorepb.RelationalQuery{Table: "orders", Limit: 2,
			Joins: []*datastorepb.Join{{Table: "line_items", LeftColumn: "order_id", RightColumn: "order_id"}}},
		Vector: &datastorepb.VectorQuery{Table: "docs", Column: "embedding", QueryText: "x"},
	}
	out, err := walkQuery(context.Background(), newClient(srv.URL), testSession(srv.URL), "ds1", in, true)
	if err != nil {
		t.Fatalf("walkQuery: %v", err)
	}
	var got []string
	for _, r := range out.GetRelational().GetRows() {
		got = append(got, r.GetColumns()["id"].GetStringValue())
	}
	if strings.Join(got, "") != "abcde" {
		t.Fatalf("walked rows = %v, want all five in order", got)
	}
	if out.GetNextPageToken() != "" {
		t.Errorf("an exhaustive walk returned token %q", out.GetNextPageToken())
	}
	if len(*seen) != 3 {
		t.Fatalf("sent %d requests, want 3 pages", len(*seen))
	}
	first := (*seen)[0]
	if first.GetVector() == nil || first.GetStaleness() != nil {
		t.Errorf("first request = %v, want the file's request as written", first)
	}
	for i, req := range (*seen)[1:] {
		if req.GetVector() != nil {
			t.Errorf("page %d re-sent the vector section", i+2)
		}
		if got := req.GetStaleness().GetReadTimestamp(); got == nil || !got.AsTime().Equal(readTS.AsTime()) {
			t.Errorf("page %d staleness = %v, want pinned to the first page's read timestamp", i+2, req.GetStaleness())
		}
		if len(req.GetRelational().GetJoins()) != 1 || req.GetRelational().GetTable() != "orders" {
			t.Errorf("page %d changed the relational section: %v", i+2, req.GetRelational())
		}
	}
}

// §5.2: a file pinned to its own read timestamp walks with it unchanged; any other
// staleness is refused before a request is sent; a file with no relational section
// has nothing to page.
func TestWalkQueryFromFileStaleness(t *testing.T) {
	own := timestamppb.New(mustTime(t, "2026-10-07T08:00:00Z"))
	srv, seen := queryServer(t, []string{"a", "b", "c"}, timestamppb.New(mustTime(t, "2026-10-07T09:00:00Z")))
	cl, creds := newClient(srv.URL), testSession(srv.URL)

	in := &datastorepb.QueryDataRequest{
		Relational: &datastorepb.RelationalQuery{Table: "orders"},
		Staleness:  &datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ReadTimestamp{ReadTimestamp: own}},
	}
	if _, err := walkQuery(context.Background(), cl, creds, "ds1", in, true); err != nil {
		t.Fatalf("walk pinned by the file: %v", err)
	}
	for i, req := range *seen {
		if got := req.GetStaleness().GetReadTimestamp(); got == nil || !got.AsTime().Equal(own.AsTime()) {
			t.Errorf("request %d staleness = %v, want the file's own read timestamp", i+1, req.GetStaleness())
		}
	}

	*seen = nil
	bounded := &datastorepb.QueryDataRequest{
		Relational: &datastorepb.RelationalQuery{Table: "orders"},
		Staleness:  &datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_MaxStaleness{MaxStaleness: durationpb.New(time.Second)}},
	}
	if _, err := walkQuery(context.Background(), cl, creds, "ds1", bounded, true); err == nil || !strings.Contains(err.Error(), "max_staleness") {
		t.Errorf("bounded-staleness --all: err = %v, want a refusal naming max_staleness", err)
	}
	vectorOnly := &datastorepb.QueryDataRequest{Vector: &datastorepb.VectorQuery{Table: "docs", Column: "embedding", QueryText: "x"}}
	if _, err := walkQuery(context.Background(), cl, creds, "ds1", vectorOnly, true); err == nil {
		t.Error("--all over a request with no relational section was accepted")
	}
	if len(*seen) != 0 {
		t.Errorf("a refused walk sent %d requests, want none", len(*seen))
	}
	// Without --all the bounded request is sent as written.
	if _, err := walkQuery(context.Background(), cl, creds, "ds1", bounded, false); err != nil {
		t.Errorf("a single page under max_staleness: %v", err)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return ts
}

// TestDisplayValueRendersEachKind verifies every Value arm renders for a table
// cell, and that a vector is summarized rather than printed.
func TestDisplayValueRendersEachKind(t *testing.T) {
	cases := []struct {
		value *datastorepb.Value
		want  string
	}{
		{&datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: "open"}}, "open"},
		{&datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: 9007199254740993}}, "9007199254740993"},
		{&datastorepb.Value{Kind: &datastorepb.Value_BoolValue{BoolValue: true}}, "true"},
		{&datastorepb.Value{Kind: &datastorepb.Value_DateValue{DateValue: "2026-08-04"}}, "2026-08-04"},
		{&datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}, "NULL"},
		{&datastorepb.Value{Kind: &datastorepb.Value_VectorValue{VectorValue: &datastorepb.VectorValue{Values: []float32{1, 2, 3}}}}, "[3 dims]"},
		{nil, ""},
	}
	for _, c := range cases {
		if got := displayValue(c.value); got != c.want {
			t.Errorf("displayValue(%v) = %q, want %q", c.value, got, c.want)
		}
	}
}

// TestCeilingLabel verifies an unlimited ceiling reads as such rather than as
// -1, which a caller would otherwise have to know to interpret.
func TestCeilingLabel(t *testing.T) {
	if got := ceilingLabel(-1); got != "unlimited" {
		t.Errorf("ceilingLabel(-1) = %q, want unlimited", got)
	}
	if got := ceilingLabel(25); got != "25" {
		t.Errorf("ceilingLabel(25) = %q, want 25", got)
	}
}

func TestDatasetCreateWait(t *testing.T) {
	savedInterval := datasetPollInterval
	datasetPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { datasetPollInterval = savedInterval })

	runCreate := func(t *testing.T, srvURL string, format Format, args ...string) (string, error) {
		t.Helper()
		resetPresentation(t)
		pres.format = format
		t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
		restore := setEndpoint(t, srvURL)
		defer restore()
		var err error
		out := captureStdout(t, func() {
			cmd := datasetCreateCmd()
			cmd.SetArgs(args)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		return out, err
	}

	t.Run("already ACTIVE skips polling", func(t *testing.T) {
		var gets int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/v1/datasets" {
				writeProto(w, &datastorepb.CreateDatasetResponse{
					Dataset: &datastorepb.Dataset{
						DatasetId: "ds1",
						Status:    datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE,
						Location:  "us-central1",
					},
				})
				return
			}
			gets++
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		out, err := runCreate(t, srv.URL, FormatTable, "ds1", "--wait")
		if err != nil {
			t.Fatalf("create --wait: %v", err)
		}
		if gets != 0 {
			t.Errorf("GetDataset called %d times, want 0 for an immediately active dataset", gets)
		}
		if !strings.Contains(out, "ds1") || !strings.Contains(out, "active") {
			t.Errorf("output = %q, want active dataset", out)
		}
	})

	t.Run("PROVISIONING to ACTIVE with transient 404", func(t *testing.T) {
		var gets int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/datasets":
				writeProto(w, &datastorepb.CreateDatasetResponse{
					Dataset: &datastorepb.Dataset{
						DatasetId: "ds2",
						Status:    datastorepb.DatasetStatus_DATASET_STATUS_PROVISIONING,
						Location:  "us-central1",
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/datasets/ds2":
				gets++
				switch gets {
				case 1:
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"code":5,"message":"provisioning row not visible"}`)
				default:
					writeProto(w, &datastorepb.GetDatasetResponse{
						Dataset: &datastorepb.Dataset{
							DatasetId: "ds2",
							Status:    datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE,
							Location:  "us-central1",
						},
					})
				}
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
		}))
		defer srv.Close()

		out, err := runCreate(t, srv.URL, FormatTable, "ds2", "--wait", "--wait-timeout", "2s")
		if err != nil {
			t.Fatalf("create --wait: %v", err)
		}
		if gets < 2 {
			t.Errorf("gets = %d, want at least 2 (404 then ACTIVE)", gets)
		}
		if !strings.Contains(out, "ds2") || !strings.Contains(out, "active") {
			t.Errorf("output = %q, want active dataset", out)
		}
	})

	t.Run("FAILED carries status detail", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				writeProto(w, &datastorepb.CreateDatasetResponse{
					Dataset: &datastorepb.Dataset{
						DatasetId: "ds3",
						Status:    datastorepb.DatasetStatus_DATASET_STATUS_PROVISIONING,
					},
				})
				return
			}
			writeProto(w, &datastorepb.GetDatasetResponse{
				Dataset: &datastorepb.Dataset{
					DatasetId:    "ds3",
					Status:       datastorepb.DatasetStatus_DATASET_STATUS_FAILED,
					StatusDetail: "database quota exceeded",
				},
			})
		}))
		defer srv.Close()

		_, err := runCreate(t, srv.URL, FormatTable, "ds3", "--wait", "--wait-timeout", "2s")
		if err == nil || !strings.Contains(err.Error(), "database quota exceeded") {
			t.Fatalf("err = %v, want failure carrying status detail", err)
		}
	})

	t.Run("with-key preserves secret on wait success, failure, and timeout", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			format      Format
			finalStatus datastorepb.DatasetStatus
			waitTimeout string
			wantErr     string
		}{
			{"table active", FormatTable, datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE, "2s", ""},
			{"json active", FormatJSON, datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE, "2s", ""},
			{"ndjson active", FormatNDJSON, datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE, "2s", ""},
			{"table failed", FormatTable, datastorepb.DatasetStatus_DATASET_STATUS_FAILED, "2s", "quota exceeded"},
			{"table timeout", FormatTable, datastorepb.DatasetStatus_DATASET_STATUS_PROVISIONING, "30ms", "timed out"},
			{"json failed", FormatJSON, datastorepb.DatasetStatus_DATASET_STATUS_FAILED, "2s", "quota exceeded"},
			{"json timeout", FormatJSON, datastorepb.DatasetStatus_DATASET_STATUS_PROVISIONING, "30ms", "timed out"},
			{"ndjson failed", FormatNDJSON, datastorepb.DatasetStatus_DATASET_STATUS_FAILED, "2s", "quota exceeded"},
			{"ndjson timeout", FormatNDJSON, datastorepb.DatasetStatus_DATASET_STATUS_PROVISIONING, "30ms", "timed out"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						writeProto(w, &datastorepb.CreateDatasetResponse{
							Dataset: &datastorepb.Dataset{
								DatasetId: "ds4",
								Status:    datastorepb.DatasetStatus_DATASET_STATUS_PROVISIONING,
							},
							ApiKeyId:     "key-99",
							ApiKeySecret: "jennah_sk_once",
						})
						return
					}
					ds := &datastorepb.Dataset{
						DatasetId: "ds4",
						Status:    tc.finalStatus,
					}
					if tc.finalStatus == datastorepb.DatasetStatus_DATASET_STATUS_FAILED {
						ds.StatusDetail = "quota exceeded"
					}
					writeProto(w, &datastorepb.GetDatasetResponse{Dataset: ds})
				}))
				defer srv.Close()

				out, err := runCreate(t, srv.URL, tc.format, "ds4", "--with-key", "--wait", "--wait-timeout", tc.waitTimeout)
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("err = %v, want nil", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				for _, want := range []string{"key-99", "jennah_sk_once"} {
					if !strings.Contains(out, want) {
						t.Errorf("output missing %q despite --with-key:\n%s", want, out)
					}
				}
				if tc.format.structured() {
					trimmed := strings.TrimSuffix(out, "\n")
					if tc.format == FormatNDJSON && strings.Contains(trimmed, "\n") {
						t.Fatalf("ndjson output should be a single line:\n%s", out)
					}
					var doc datastorepb.CreateDatasetResponse
					if uerr := protojson.Unmarshal([]byte(trimmed), &doc); uerr != nil {
						t.Fatalf("%s output did not parse: %v\n%s", tc.format, uerr, out)
					}
					if doc.GetApiKeySecret() != "jennah_sk_once" {
						t.Errorf("apiKeySecret = %q", doc.GetApiKeySecret())
					}
					if tc.finalStatus == datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE && doc.GetDataset().GetStatus() != datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE {
						t.Errorf("dataset status = %v, want ACTIVE", doc.GetDataset().GetStatus())
					}
				}
			})
		}
	})
}
