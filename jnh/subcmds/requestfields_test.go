package subcmds

import (
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"google.golang.org/protobuf/proto"
)

// fix-cli-request-unknown-fields: A REQUEST FILE NAMING A FIELD ITS REQUEST DOES
// NOT HAVE IS REFUSED.
//
// The key was dropped by the decoder and the request sent without it. For a
// delete, a misspelled `where` compiles to a delete of every row of the table, so
// that is the case these tests lead with.

func wantUnknownField(t *testing.T, err error, path, hint string) {
	t.Helper()
	if err == nil {
		t.Fatalf("accepted; want a %s refusal naming %s", ReasonUnknownRequestField, path)
	}
	got := classify(err)
	if got.Reason != ReasonUnknownRequestField || got.Origin != originClient {
		t.Errorf("reason/origin = %s/%s, want %s/%s", got.Reason, got.Origin, ReasonUnknownRequestField, originClient)
	}
	if !strings.Contains(got.Message, path+" is not a field of") {
		t.Errorf("message %q does not name %s", got.Message, path)
	}
	if hint == "" {
		if got.Hint != "" {
			t.Errorf("hint = %q, want none", got.Hint)
		}
	} else if !strings.Contains(got.Hint, `"`+hint+`"`) {
		t.Errorf("hint = %q, want it to suggest %q", got.Hint, hint)
	}
}

func TestRequestFieldsMisspelledWhereStopsADelete(t *testing.T) {
	var in datastorepb.CommitDataRequest
	err := readReq(t, `operations:
  - table: ledger
    type: delete
    wher: [{column: at, operator: equals, value: {string_value: a4}}]
`, &in)
	wantUnknownField(t, err, "operations[0].wher", "where")
	if !strings.Contains(classify(err).Message, "where") {
		t.Errorf("message %q does not list the valid fields", classify(err).Message)
	}
	if len(in.GetOperations()) != 0 {
		t.Errorf("the request was decoded anyway: %v", in.GetOperations())
	}
}

func TestRequestFieldsNestedInAMapValue(t *testing.T) {
	var in datastorepb.CommitDataRequest
	err := readReq(t, `operations:
  - table: ledger
    type: update
    where: [{column: at, operator: equals, value: {string_value: a1}}]
    set_expressions: {balance: {column: balance, opertor: add, operand: {int64_value: 5}}}
`, &in)
	wantUnknownField(t, err, `operations[0].set_expressions["balance"].opertor`, "operator")
}

// Every request message the CLI reads a file into refuses an unknown key, at the
// top level and nested.
func TestRequestFieldsEveryRequestMessage(t *testing.T) {
	cases := []struct {
		name, route, body, path string
		out                     proto.Message
	}{
		{"commit", "dataset_id", `operations: [{table: t, type: insert, rwo: {}}]`, "operations[0].rwo", &datastorepb.CommitDataRequest{}},
		{"query", "dataset_id", `relational: {table: t, limt: 5}`, "relational.limt", &datastorepb.QueryDataRequest{}},
		{"declare tables", "dataset_id", `tables: [{name: t, columns: [{name: a, type: string, nulable: true}]}]`, "tables[0].columns[0].nulable", &datastorepb.DeclareTablesRequest{}},
		{"memory commit", "agent_instance_id", `graph: {nodez: []}`, "graph.nodez", &agentpb.CommitMemoryRequest{}},
		{"vocabulary", "scope_id", `vocabulary: {entity_classes: [{name: Person, descripton: x}]}`, "vocabulary.entity_classes[0].descripton", &agentpb.DeclareMemoryVocabularyRequest{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := readRequestProto(reqFile(t, c.body), c.route, nil, c.out)
			if err == nil || classify(err).Reason != ReasonUnknownRequestField || !strings.Contains(err.Error(), c.path) {
				t.Errorf("err = %v, want a %s refusal naming %s", err, ReasonUnknownRequestField, c.path)
			}
		})
	}
	t.Run("formation", func(t *testing.T) {
		_, _, err := readFormRequest(reqFile(t, `turns: [{role: user, content: hi, contnet: x}]`), nil)
		wantUnknownField(t, err, "turns[0].contnet", "content")
	})
}

// protojson accepts a field under its proto name or its JSON name, and so does the
// check.
func TestRequestFieldsBothSpellingsAccepted(t *testing.T) {
	for _, body := range []string{
		`operations: [{table: t, type: delete, where: [{column: a, operator: equals, value: {string_value: x}}]}]
reject_on_truncation: true
idempotency_key: k1`,
		`operations: [{table: t, type: delete, where: [{column: a, operator: equals, value: {stringValue: x}}]}]
rejectOnTruncation: true
idempotencyKey: k1`,
	} {
		var in datastorepb.CommitDataRequest
		if err := readReq(t, body, &in); err != nil {
			t.Fatalf("readRequestProto: %v", err)
		}
		if !in.GetRejectOnTruncation() || in.GetIdempotencyKey() != "k1" || in.GetOperations()[0].GetWhere()[0].GetValue().GetStringValue() != "x" {
			t.Errorf("decoded %v, want both spellings honored", &in)
		}
	}
}

// Column names and Struct property keys are data: any name is accepted, including
// ones that look like misspelled fields.
func TestRequestFieldsDataKeysAreNotChecked(t *testing.T) {
	var in datastorepb.CommitDataRequest
	if err := readReq(t, `operations:
  - table: t
    type: insert
    row: {columns: {wher: {string_value: a}, zzz_anything: {int64_value: 1}}}
`, &in); err != nil {
		t.Fatalf("a row column name was checked as a field: %v", err)
	}
	if got := in.GetOperations()[0].GetRow().GetColumns()["wher"].GetStringValue(); got != "a" {
		t.Errorf("column wher = %q, want \"a\"", got)
	}

	var mem agentpb.CommitMemoryRequest
	if err := readRequestProto(reqFile(t, `graph: {nodes: [{node_id: n1, label: Task, properties: {wher: x, nested: {limt: 1}}}]}`),
		"agent_instance_id", nil, &mem); err != nil {
		t.Fatalf("a Struct property key was checked as a field: %v", err)
	}
}

// Route parameters are carried by the command line and still dropped from the
// body silently, not refused: a file reused across commands may name one.
func TestRequestFieldsRouteParametersStillDropped(t *testing.T) {
	var q datastorepb.QueryDataRequest
	if err := readReq(t, `dataset_id: other
relational: {table: notes}`, &q); err != nil {
		t.Fatalf("dataset_id in the body was refused: %v", err)
	}
	if q.GetDatasetId() != "" {
		t.Error("dataset_id from the file survived into the request")
	}
	if _, err := readVocabularyFile(reqFile(t, `scope_id: other
entityClasses: [{name: Person}]`)); err != nil {
		t.Fatalf("scope_id in a vocabulary file was refused: %v", err)
	}
	if _, _, err := readFormRequest(reqFile(t, `scopeId: other
turns: [{role: user, content: hi}]`), nil); err != nil {
		t.Fatalf("scopeId in a formation file was refused: %v", err)
	}
}

// The hint is only offered when exactly one field is a likely match.
func TestRequestFieldsHintOnlyWhenUnambiguous(t *testing.T) {
	if got := closestField("wher", []string{"table", "type", "row", "where", "expect", "set_expressions"}); got != "where" {
		t.Errorf("closestField(wher) = %q, want where", got)
	}
	if got := closestField("setExpresions", []string{"table", "set_expressions"}); got != "set_expressions" {
		t.Errorf("closestField(setExpresions) = %q, want set_expressions (camelCase compared as snake_case)", got)
	}
	if got := closestField("set", []string{"set_expressions", "setting"}); got != "" {
		t.Errorf("closestField(set) = %q, want none: two fields share the prefix", got)
	}
	if got := closestField("zzzz", []string{"table", "type"}); got != "" {
		t.Errorf("closestField(zzzz) = %q, want none", got)
	}
}

// The backstop: request files decode strictly while responses stay lenient. A body
// carrying a key the message does not define is refused by requestUnmarshal and
// accepted by protojsonUnmarshal, so anything normalizeRequest does not enter still
// cannot be dropped silently, and a newer platform's response still decodes.
func TestRequestFieldsStrictDecodeIsTheBackstop(t *testing.T) {
	body := []byte(`{"relational":{"table":"notes"},"someFutureSection":{}}`)
	if err := requestUnmarshal.Unmarshal(body, &datastorepb.QueryDataRequest{}); err == nil {
		t.Error("requestUnmarshal accepted an unknown field")
	}
	if err := protojsonUnmarshal.Unmarshal(body, &datastorepb.QueryDataRequest{}); err != nil {
		t.Errorf("protojsonUnmarshal refused an unknown field; responses must stay lenient: %v", err)
	}
}

// require-explicit-all-rows: all_rows is a field of RowOperation, so a request file
// may set it in either spelling. The CLI does not judge its combination with
// `where`; that refusal is the platform's, and the decoded request carries both so
// the platform can make it.
func TestRequestFieldsAllRowsIsAField(t *testing.T) {
	for _, body := range []string{
		`operations: [{table: notes, type: delete, all_rows: true}]`,
		`operations: [{table: notes, type: delete, allRows: true}]`,
	} {
		var in datastorepb.CommitDataRequest
		if err := readReq(t, body, &in); err != nil {
			t.Fatalf("readRequestProto(%q): %v", body, err)
		}
		if !in.GetOperations()[0].GetAllRows() {
			t.Errorf("%q decoded without all_rows", body)
		}
	}
	var both datastorepb.CommitDataRequest
	if err := readReq(t, `operations: [{table: notes, type: delete, all_rows: true, where: [{column: note_id, operator: equals, value: {string_value: n-1}}]}]`, &both); err != nil {
		t.Fatalf("readRequestProto: %v", err)
	}
	if op := both.GetOperations()[0]; !op.GetAllRows() || len(op.GetWhere()) != 1 {
		t.Errorf("decoded %v, want all_rows and the predicate both carried to the platform", op)
	}
}
