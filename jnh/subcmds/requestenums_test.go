package subcmds

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"google.golang.org/protobuf/proto"
)

// fix-cli-request-enums: AN ENUM IN A REQUEST FILE ACCEPTS ITS SHORT NAME AND
// REFUSES AN UNKNOWN ONE.
//
// Request files were decoded with the response decoder, whose DiscardUnknown
// dropped an unrecognized enum NAME and sent the field unset. Found in prod: a
// commit file with `type: insert` came back "operation on "followups" names no
// type", a missing-value error for a value the caller had written.

func reqFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "req.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

func readReq(t *testing.T, body string, out proto.Message) error {
	t.Helper()
	return readRequestProto(reqFile(t, body), "dataset_id", nil, out)
}

func TestRequestEnumsCommitShortNames(t *testing.T) {
	var in datastorepb.CommitDataRequest
	err := readReq(t, `operations:
  - table: ledger
    type: insert
    row: {columns: {id: {string_value: a1}}}
  - table: ledger
    type: Update
    where: [{column: id, operator: equals, value: {string_value: a1}}]
    set_expressions:
      balance: {column: balance, operator: add, operand: {int64_value: 5}}
  - table: ledger
    type: OPERATION_TYPE_DELETE
    where: [{column: id, operator: greater_than_or_equal, value: {string_value: a9}}]
  - table: ledger
    type: operation_type_upsert
    row: {columns: {id: {string_value: a2}}}
`, &in)
	if err != nil {
		t.Fatalf("readRequestProto: %v", err)
	}
	ops := in.GetOperations()
	wantTypes := []datastorepb.OperationType{
		datastorepb.OperationType_OPERATION_TYPE_INSERT, datastorepb.OperationType_OPERATION_TYPE_UPDATE,
		datastorepb.OperationType_OPERATION_TYPE_DELETE, datastorepb.OperationType_OPERATION_TYPE_UPSERT,
	}
	for i, want := range wantTypes {
		if got := ops[i].GetType(); got != want {
			t.Errorf("operations[%d].type = %v, want %v", i, got, want)
		}
	}
	if got := ops[1].GetWhere()[0].GetOperator(); got != datastorepb.Predicate_OPERATOR_EQUALS {
		t.Errorf("where operator = %v, want OPERATOR_EQUALS", got)
	}
	if got := ops[1].GetSetExpressions()["balance"].GetOperator(); got != datastorepb.ColumnExpression_OPERATOR_ADD {
		t.Errorf("set_expressions operator = %v, want OPERATOR_ADD", got)
	}
	if got := ops[2].GetWhere()[0].GetOperator(); got != datastorepb.Predicate_OPERATOR_GREATER_THAN_OR_EQUAL {
		t.Errorf("delete where operator = %v, want OPERATOR_GREATER_THAN_OR_EQUAL", got)
	}
}

func TestRequestEnumsQueryJoinAndVectorPredicates(t *testing.T) {
	var in datastorepb.QueryDataRequest
	if err := readReq(t, `relational:
  table: orders
  where: [{column: total, operator: LESS_THAN, value: {int64_value: 9}}]
  joins: [{table: items, type: left, left_column: id, right_column: order_id}]
`, &in); err != nil {
		t.Fatalf("readRequestProto: %v", err)
	}
	if got := in.GetRelational().GetJoins()[0].GetType(); got != datastorepb.JoinType_JOIN_TYPE_LEFT {
		t.Errorf("join type = %v, want JOIN_TYPE_LEFT", got)
	}
	if got := in.GetRelational().GetWhere()[0].GetOperator(); got != datastorepb.Predicate_OPERATOR_LESS_THAN {
		t.Errorf("where operator = %v, want OPERATOR_LESS_THAN", got)
	}

	var v datastorepb.QueryDataRequest
	if err := readReq(t, `vector: {table: docs, column: emb, query_text: hi, where: [{column: lang, operator: equals, value: {string_value: fr}}]}`, &v); err != nil {
		t.Fatalf("readRequestProto: %v", err)
	}
	if got := v.GetVector().GetWhere()[0].GetOperator(); got != datastorepb.Predicate_OPERATOR_EQUALS {
		t.Errorf("vector where operator = %v, want OPERATOR_EQUALS", got)
	}
}

// The column-type shorthand `schema declare` documented keeps working now that it
// comes from the generic normalizer instead of its own walker.
func TestRequestEnumsColumnTypesStillShort(t *testing.T) {
	var in datastorepb.DeclareTablesRequest
	if err := readReq(t, `tables:
  - name: shifts
    columns: [{name: at, type: string}, {name: end, type: DATE}, {name: n, type: COLUMN_TYPE_INT64}]
    primary_key: [at]
`, &in); err != nil {
		t.Fatalf("readRequestProto: %v", err)
	}
	want := []datastorepb.ColumnType{datastorepb.ColumnType_COLUMN_TYPE_STRING, datastorepb.ColumnType_COLUMN_TYPE_DATE, datastorepb.ColumnType_COLUMN_TYPE_INT64}
	for i, w := range want {
		if got := in.GetTables()[0].GetColumns()[i].GetType(); got != w {
			t.Errorf("column %d type = %v, want %v", i, got, w)
		}
	}
}

func TestRequestEnumsFormationRole(t *testing.T) {
	path := reqFile(t, `turns:
  - {role: user, content: "I moved to Osaka"}
  - {role: Assistant, content: "Noted"}
`)
	in, _, err := readFormRequest(path, nil)
	if err != nil {
		t.Fatalf("readFormRequest: %v", err)
	}
	if got := in.GetTurns()[0].GetRole(); got != agentpb.TurnRole_TURN_ROLE_USER {
		t.Errorf("turn 0 role = %v, want TURN_ROLE_USER", got)
	}
	if got := in.GetTurns()[1].GetRole(); got != agentpb.TurnRole_TURN_ROLE_ASSISTANT {
		t.Errorf("turn 1 role = %v, want TURN_ROLE_ASSISTANT", got)
	}

	if _, _, err := readFormRequest(reqFile(t, `turns: [{role: robot, content: x}]`), nil); err == nil ||
		classify(err).Reason != ReasonUnknownEnumValue || !strings.Contains(err.Error(), "turns[0].role") {
		t.Errorf("role: robot = %v, want a %s refusal naming turns[0].role", err, ReasonUnknownEnumValue)
	}
}

// Numbers decode as they always have, and the zero value's FULL name passes
// through, so no file that decodes today is refused for spelling it out.
func TestRequestEnumsNumbersAndFullZeroValue(t *testing.T) {
	var in datastorepb.CommitDataRequest
	if err := readReq(t, `operations: [{table: t, type: 1}, {table: t, type: OPERATION_TYPE_UNSPECIFIED}]`, &in); err != nil {
		t.Fatalf("readRequestProto: %v", err)
	}
	if got := in.GetOperations()[0].GetType(); got != datastorepb.OperationType_OPERATION_TYPE_INSERT {
		t.Errorf("numeric type = %v, want OPERATION_TYPE_INSERT", got)
	}
	if got := in.GetOperations()[1].GetType(); got != datastorepb.OperationType_OPERATION_TYPE_UNSPECIFIED {
		t.Errorf("full zero name = %v, want it passed through", got)
	}
}

func TestRequestEnumsRefusals(t *testing.T) {
	cases := []struct {
		name, body, path, value, accepted string
	}{
		{"typo", `operations: [{table: t, type: insrt}]`, "operations[0].type", "insrt", "insert, upsert, update, delete"},
		// The zero value is not offered as a short name: "unspecified" is never
		// what a caller means to write.
		{"short zero value", `operations: [{table: t, type: unspecified}]`, "operations[0].type", "unspecified", "insert, upsert, update, delete"},
		{"nested map path", `operations: [{table: t, type: update, set_expressions: {balance: {column: balance, operator: multiply}}}]`,
			`operations[0].set_expressions["balance"].operator`, "multiply", "add, subtract"},
		{"predicate", `operations: [{table: t, type: delete, where: [{column: a, operator: "="}]}]`,
			"operations[0].where[0].operator", "=", "equals, less_than, less_than_or_equal, greater_than, greater_than_or_equal"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var in datastorepb.CommitDataRequest
			err := readReq(t, c.body, &in)
			if err == nil {
				t.Fatalf("accepted %q; want a local refusal", c.value)
			}
			body := classify(err)
			if body.Reason != ReasonUnknownEnumValue || body.Origin != originClient {
				t.Errorf("reason/origin = %s/%s, want %s/%s", body.Reason, body.Origin, ReasonUnknownEnumValue, originClient)
			}
			for _, want := range []string{"req.yaml", c.path, `"` + c.value + `"`, c.accepted} {
				if !strings.Contains(body.Message, want) {
					t.Errorf("message %q does not contain %q", body.Message, want)
				}
			}
		})
	}
}

// The walk follows the message definition, so a VALUE that looks like an enum name
// is only rewritten where the definition says the field is an enum: a row column
// named `type` holding "insert" is row data, and a memory property inside a
// Struct is free-form JSON.
func TestRequestEnumsLeaveDataAlone(t *testing.T) {
	var in datastorepb.CommitDataRequest
	if err := readReq(t, `operations:
  - table: t
    type: insert
    row: {columns: {type: {string_value: insert}, operator: {string_value: equals}}}
`, &in); err != nil {
		t.Fatalf("readRequestProto: %v", err)
	}
	cols := in.GetOperations()[0].GetRow().GetColumns()
	if got := cols["type"].GetStringValue(); got != "insert" {
		t.Errorf("row column `type` = %q, want the data value \"insert\" untouched", got)
	}
	if got := cols["operator"].GetStringValue(); got != "equals" {
		t.Errorf("row column `operator` = %q, want \"equals\" untouched", got)
	}

	var mem agentpb.CommitMemoryRequest
	path := reqFile(t, `graph: {nodes: [{node_id: n1, label: Task, properties: {type: insert, role: user}}]}`)
	if err := readRequestProto(path, "agent_instance_id", nil, &mem); err != nil {
		t.Fatalf("readRequestProto(memory): %v", err)
	}
	props := mem.GetGraph().GetNodes()[0].GetProperties().GetFields()
	if props["type"].GetStringValue() != "insert" || props["role"].GetStringValue() != "user" {
		t.Errorf("Struct properties = %v, want free-form values untouched", props)
	}
}

// An unknown FIELD next to a valid enum is refused too: the enum check does not
// make the rest of the operation trusted (fix-cli-request-unknown-fields).
func TestRequestEnumsUnknownFieldRefused(t *testing.T) {
	var in datastorepb.CommitDataRequest
	err := readReq(t, `operations: [{table: t, type: insert, someFutureField: {kind: whatever}}]`, &in)
	if err == nil {
		t.Fatal("an unknown field was accepted")
	}
	if got := classify(err); got.Reason != ReasonUnknownRequestField || !strings.Contains(got.Message, "operations[0].someFutureField") {
		t.Errorf("refusal = %s %q, want %s naming operations[0].someFutureField", got.Reason, got.Message, ReasonUnknownRequestField)
	}
}
