package wiresmoke

// The data category's row side: CommitData and QueryData through the gateway.
//
// The wire is where these differ most from the store-level checks. A row
// expectation is a proto ONEOF, an int64 column is serialized as a JSON STRING,
// and the refusal of an unmet precondition is a status with a typed detail
// attached: all three are transcoded on the way through, and none of it is
// exercised by a caller that speaks gRPC in-process.

import (
	"context"
	"fmt"
	"net/http"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/authz"
)

// The rows the category writes. Named under nothing in particular: they live in a
// table inside a dataset this run created and drops, so the run id is already on
// the container.
const (
	rowKept    = "row-kept"
	rowUpdated = "row-updated"
	rowNote    = "note-1"
)

// startQty is the counter the column-expression case increments. Large enough that
// the value does not survive a 32-bit round trip, so an int64 transcoded as a JSON
// number rather than a JSON string fails here rather than silently much later.
const startQty int64 = 9007199254740993

func caseCommitRows(ctx context.Context, e *Env) error {
	ds, err := dataTables(ctx, e)
	if err != nil {
		return err
	}

	var wrote datastorepb.CommitDataResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, DataPath(ds.id, "commit"), &datastorepb.CommitDataRequest{
		DatasetId: ds.id,
		Operations: []*datastorepb.RowOperation{
			insert(tableItems, map[string]*datastorepb.Value{
				"id": str(rowKept), "label": str("kept"), "qty": i64(startQty),
			}),
			insert(tableItems, map[string]*datastorepb.Value{
				"id": str(rowUpdated), "label": str("before"), "qty": i64(1),
			}),
			insert(tableNotes, map[string]*datastorepb.Value{
				"id": str(rowNote), "body": str("written by wire-smoke " + e.RunID),
			}),
		},
	}, &wrote); err != nil {
		return Fail("CommitData(insert)", err)
	}
	if wrote.GetCommitTimestamp() == nil {
		return fmt.Errorf("FAIL: CommitData returned no commit timestamp")
	}
	// One transaction across two tables, and the receipt says so per table.
	if got := wrote.GetRowsByTable()[tableItems]; got != 2 {
		return fmt.Errorf("FAIL: the receipt reports %d rows written to %q, want 2", got, tableItems)
	}
	if got := wrote.GetRowsByTable()[tableNotes]; got != 1 {
		return fmt.Errorf("FAIL: the receipt reports %d rows written to %q, want 1", got, tableNotes)
	}
	OK(fmt.Sprintf("3 rows across 2 tables committed in one transaction (ts=%s)", tsfmt(wrote.GetCommitTimestamp())))

	// AN EXPECTATION THAT MUST BE HONORED. `exactly: 1` on a predicate naming one
	// row by primary key is the compare-and-set: the write applies and the receipt
	// reports the count the caller required.
	var honored datastorepb.CommitDataResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, DataPath(ds.id, "commit"), &datastorepb.CommitDataRequest{
		DatasetId: ds.id,
		Operations: []*datastorepb.RowOperation{{
			Table: tableItems,
			Type:  datastorepb.OperationType_OPERATION_TYPE_UPDATE,
			Row:   &datastorepb.Row{Columns: map[string]*datastorepb.Value{"label": str("after")}},
			Where: []*datastorepb.Predicate{eq("id", str(rowUpdated))},
			// An expectation is valid on UPDATE and DELETE, where the affected count
			// is OBSERVED. An insert reports a predicted count and cannot be checked
			// against one.
			Expect: &datastorepb.RowExpectation{
				Kind: &datastorepb.RowExpectation_Exactly{Exactly: 1},
			},
		}},
	}, &honored); err != nil {
		return Fail("CommitData(update with a met expectation)", err)
	}
	if got := honored.GetRowsByTable()[tableItems]; got != 1 {
		return fmt.Errorf("FAIL: the honored update affected %d rows, want 1", got)
	}
	OK("an update whose row expectation is met applies, and the receipt reports the count")

	// AN EXPECTATION THAT MUST BE REFUSED, and the status is the substance. An
	// unmet precondition is FailedPrecondition (HTTP 400) rather than Aborted:
	// ABORTED means "the transaction conflicted, replay it", and a compare-and-set
	// loop that replayed an unmet precondition would overwrite a state it never
	// evaluated. A case that accepted any error here would pass on exactly that bug.
	code, cerr := e.Client.Do(ctx, http.MethodPost, DataPath(ds.id, "commit"), &datastorepb.CommitDataRequest{
		DatasetId: ds.id,
		Operations: []*datastorepb.RowOperation{{
			Table: tableItems,
			Type:  datastorepb.OperationType_OPERATION_TYPE_UPDATE,
			Row:   &datastorepb.Row{Columns: map[string]*datastorepb.Value{"label": str("must not land")}},
			// A predicate naming a row that does not exist: the update affects none.
			Where: []*datastorepb.Predicate{eq("id", str("row-that-does-not-exist"))},
			Expect: &datastorepb.RowExpectation{
				Kind: &datastorepb.RowExpectation_Exactly{Exactly: 1},
			},
		}},
	}, nil)
	if cerr == nil {
		return fmt.Errorf("FAIL: an update requiring exactly 1 affected row succeeded against a predicate that " +
			"matches none")
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: an unmet row expectation returned HTTP %d, want 400 (FailedPrecondition). "+
			"A 409/Aborted here would tell a compare-and-set loop to replay a condition that must never be "+
			"replayed: %v", code, cerr)
	}
	OK("an unmet row expectation is refused with 400 FailedPrecondition")

	// AND NOTHING WAS WRITTEN. The refusal above is only worth having if the commit
	// it refused left no trace, which is a separate claim from the status.
	rows, err := selectItems(ctx, e.Client, ds.id)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.GetColumns()["label"].GetStringValue() == "must not land" {
			return fmt.Errorf("FAIL: the refused commit wrote row %q anyway",
				r.GetColumns()["id"].GetStringValue())
		}
	}
	OK("the refused commit wrote nothing")
	return nil
}

// caseQueryRows reads back what the commit case wrote.
func caseQueryRows(ctx context.Context, e *Env) error {
	ds, err := dataTables(ctx, e)
	if err != nil {
		return err
	}
	rows, err := selectItems(ctx, e.Client, ds.id)
	if err != nil {
		return err
	}
	byID := map[string]*datastorepb.Row{}
	for _, r := range rows {
		byID[r.GetColumns()["id"].GetStringValue()] = r
	}
	kept, updated := byID[rowKept], byID[rowUpdated]
	if kept == nil || updated == nil {
		return fmt.Errorf("FAIL: the read did not return the rows the commit case wrote (it returned %d rows)", len(rows))
	}
	if got := updated.GetColumns()["label"].GetStringValue(); got != "after" {
		return fmt.Errorf("FAIL: row %q reads label %q, want the value the honored update wrote", rowUpdated, got)
	}
	// THE 64-BIT ROUND TRIP. An int64 crosses the gateway as a JSON string; a
	// value beyond 2^53 read back intact is what proves it was not turned into a
	// JSON number somewhere in the middle.
	if got := kept.GetColumns()["qty"].GetInt64Value(); got != startQty {
		return fmt.Errorf("FAIL: row %q reads qty=%d, want %d; a 64-bit integer that does not survive the "+
			"round trip has been transcoded as a JSON number", rowKept, got, startQty)
	}
	OK(fmt.Sprintf("the rows read back as written, including a %d-valued int64", startQty))

	// A predicate narrows, and a query against the second table proves the read is
	// not answering from one table whatever it was asked for.
	var notes datastorepb.QueryDataResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, DataPath(ds.id, "query"), &datastorepb.QueryDataRequest{
		DatasetId: ds.id,
		Relational: &datastorepb.RelationalQuery{
			Table:  tableNotes,
			Select: []string{"id", "body"},
			Where:  []*datastorepb.Predicate{eq("id", str(rowNote))},
			Limit:  10,
		},
	}, &notes); err != nil {
		return Fail("QueryData(notes)", err)
	}
	got := notes.GetRelational().GetRows()
	if len(got) != 1 || got[0].GetColumns()["id"].GetStringValue() != rowNote {
		return fmt.Errorf("FAIL: the narrowed read of %q returned %d rows, want exactly the one committed",
			tableNotes, len(got))
	}
	if notes.GetReadTimestamp() == nil {
		return fmt.Errorf("FAIL: QueryData returned no read timestamp")
	}
	OK("a predicate narrows the read, and the second table answers for itself")
	return nil
}

// caseQueryOutOfReach asserts the data plane is closed to a credential whose
// dataset selectors do not cover the dataset, on BOTH verbs.
//
// The memory category already asserts the existence contract on GetDataset. This
// is not that case repeated: the catalog surface and the data surface are separate
// enforcement points, and a probe closed on one is worth nothing if the other
// answers. Reading rows out of a dataset is also the disclosure that actually
// matters, since the id is only a name for it.
func caseQueryOutOfReach(ctx context.Context, e *Env) error {
	ds, err := dataTables(ctx, e)
	if err != nil {
		return err
	}
	minted, err := e.MintKey(ctx, &authpb.CreateApiKeyRequest{
		Label: "dataset-out-of-reach",
		// The permissions are granted so the PERMISSION layer passes and the SELECTOR
		// layer is what refuses. Without them the case would pass on a permission
		// denial and prove nothing about reach.
		Scopes: []string{
			string(authz.DatastoreDataRead),
			string(authz.DatastoreDataWrite),
		},
		// A selector matching no dataset in the enterprise.
		DatasetSelectors: []string{e.Name("no-such-dataset")},
	})
	if err != nil {
		return err
	}
	scoped := minted.Client

	readCode, readErr := scoped.Do(ctx, http.MethodPost, DataPath(ds.id, "query"), &datastorepb.QueryDataRequest{
		DatasetId:  ds.id,
		Relational: &datastorepb.RelationalQuery{Table: tableItems, Select: []string{"id"}, Limit: 1},
	}, nil)
	if readErr == nil {
		return fmt.Errorf("FAIL: a key whose dataset selectors match nothing read rows out of dataset %s", ds.id)
	}
	if readCode != http.StatusNotFound {
		return fmt.Errorf("FAIL: querying an unreachable dataset returned HTTP %d, want 404: a 403 here tells a "+
			"caller holding no dataset reach that %s exists: %v", readCode, ds.id, readErr)
	}

	// The same answer for an id that names nothing, so the pair does not enumerate.
	absentID := e.Name("absent-dataset-query")
	absentCode, absentErr := scoped.Do(ctx, http.MethodPost, DataPath(absentID, "query"), &datastorepb.QueryDataRequest{
		DatasetId:  absentID,
		Relational: &datastorepb.RelationalQuery{Table: tableItems, Select: []string{"id"}, Limit: 1},
	}, nil)
	if absentErr == nil {
		return fmt.Errorf("FAIL: querying a dataset that does not exist succeeded")
	}
	if absentCode != readCode || RefusalMessage(absentErr) != RefusalMessage(readErr) {
		return fmt.Errorf("FAIL: an unreachable dataset (HTTP %d %q) differs from an absent one (HTTP %d %q), "+
			"so dataset ids are enumerable through the data plane",
			readCode, RefusalMessage(readErr), absentCode, RefusalMessage(absentErr))
	}
	OK("reading an unreachable dataset is indistinguishable from reading one that does not exist")

	// THE WRITE VERB, because closing the read alone would not be closing the
	// dataset: a caller who can commit to a dataset they cannot read still reaches
	// it.
	writeCode, writeErr := scoped.Do(ctx, http.MethodPost, DataPath(ds.id, "commit"), &datastorepb.CommitDataRequest{
		DatasetId: ds.id,
		Operations: []*datastorepb.RowOperation{
			insert(tableItems, map[string]*datastorepb.Value{"id": str("written-by-an-unreachable-key")}),
		},
	}, nil)
	if writeErr == nil {
		return fmt.Errorf("FAIL: a key whose dataset selectors match nothing wrote a row into dataset %s", ds.id)
	}
	if writeCode != readCode {
		return fmt.Errorf("FAIL: committing to an unreachable dataset answered HTTP %d while reading it answered "+
			"HTTP %d; a prober needs only the verb that answers differently", writeCode, readCode)
	}
	OK("the write verb is closed the same way, so the probe cannot be moved to it")

	// And the row it tried to write is not there. The refusal is only meaningful if
	// nothing landed, and the run's own credential is the one that can check.
	rows, err := selectItems(ctx, e.Client, ds.id)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.GetColumns()["id"].GetStringValue() == "written-by-an-unreachable-key" {
			return fmt.Errorf("FAIL: the refused commit wrote its row anyway")
		}
	}
	OK("the refused commit left no row behind")
	return nil
}

// caseColumnExpressions drives a write-side counter through the gateway.
//
// A column expression is computed SERVER-SIDE from the row's stored value, so it
// is the one write whose result the caller cannot predict from its own request.
// That is exactly why it is worth driving over the wire: the operand is bound as a
// query parameter, and the request carries the column name twice (as the map key
// and inside the expression) precisely so a mismatch is a typed error rather than
// a silent write to whichever the server happened to read.
func caseColumnExpressions(ctx context.Context, e *Env) error {
	ds, err := dataTables(ctx, e)
	if err != nil {
		return err
	}
	before, err := itemQty(ctx, e, ds.id, rowKept)
	if err != nil {
		return err
	}

	const delta int64 = 7
	var bumped datastorepb.CommitDataResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, DataPath(ds.id, "commit"), &datastorepb.CommitDataRequest{
		DatasetId: ds.id,
		// REQUIRED for an expression, not decoration. An expression computes from the
		// column's current value, so applying it twice does not leave the state
		// applying it once leaves; the platform refuses such a write unkeyed rather
		// than letting a resend after an unknown outcome double the counter.
		IdempotencyKey: e.Name("expr-bump"),
		Operations: []*datastorepb.RowOperation{{
			Table: tableItems,
			Type:  datastorepb.OperationType_OPERATION_TYPE_UPDATE,
			Where: []*datastorepb.Predicate{eq("id", str(rowKept))},
			SetExpressions: map[string]*datastorepb.ColumnExpression{
				"qty": {
					Column:   "qty",
					Operator: datastorepb.ColumnExpression_OPERATOR_ADD,
					Operand:  i64(delta),
				},
			},
		}},
	}, &bumped); err != nil {
		return Fail("CommitData(column expression)", err)
	}
	if got := bumped.GetRowsByTable()[tableItems]; got != 1 {
		return fmt.Errorf("FAIL: the expression update affected %d rows, want 1", got)
	}
	after, err := itemQty(ctx, e, ds.id, rowKept)
	if err != nil {
		return err
	}
	if after != before+delta {
		return fmt.Errorf("FAIL: qty went from %d to %d, want %d: the increment is computed from the STORED "+
			"value, so a server that read the operand as the new value would land on %d",
			before, after, before+delta, delta)
	}
	OK(fmt.Sprintf("a column expression incremented the stored counter %d -> %d server-side", before, after))

	// UNKEYED. The refusal above is a commitment about resends, and a case that only
	// ever sent the keyed form would not notice it lapsing: the increment would keep
	// working, and the first sign would be a counter doubled by a retry nobody saw.
	if err := refusedExpression(ctx, e, ds.id, after,
		"an expression committed without an idempotency key",
		&datastorepb.CommitDataRequest{
			DatasetId: ds.id,
			Operations: []*datastorepb.RowOperation{{
				Table: tableItems,
				Type:  datastorepb.OperationType_OPERATION_TYPE_UPDATE,
				Where: []*datastorepb.Predicate{eq("id", str(rowKept))},
				SetExpressions: map[string]*datastorepb.ColumnExpression{
					"qty": {Column: "qty", Operator: datastorepb.ColumnExpression_OPERATOR_ADD, Operand: i64(delta)},
				},
			}},
		}); err != nil {
		return err
	}
	OK("an expression committed without an idempotency key is refused, and changes nothing")

	// A COLUMN THAT MAY HOLD NO VALUE. `qty_optional` differs from the target in
	// exactly one property, which is what makes this assert the rule rather than
	// some other reason the write might fail: arithmetic over an absent value yields
	// an absent value, and the platform will not coerce the absence to a zero to
	// avoid it, because that would make "absent" and "zero" indistinguishable.
	if err := refusedExpression(ctx, e, ds.id, after,
		"an expression over a nullable column",
		&datastorepb.CommitDataRequest{
			DatasetId:      ds.id,
			IdempotencyKey: e.Name("expr-nullable"),
			Operations: []*datastorepb.RowOperation{{
				Table: tableItems,
				Type:  datastorepb.OperationType_OPERATION_TYPE_UPDATE,
				Where: []*datastorepb.Predicate{eq("id", str(rowKept))},
				SetExpressions: map[string]*datastorepb.ColumnExpression{
					"qty_optional": {
						Column:   "qty_optional",
						Operator: datastorepb.ColumnExpression_OPERATOR_ADD,
						Operand:  i64(1),
					},
				},
			}},
		}); err != nil {
		return err
	}
	OK("an expression over a column that may hold no value is refused, rather than silently emptying it")

	// The redundancy is checked, not ignored: a map key and an expression naming
	// different columns is a request that has not said which column it means.
	code, err := e.Client.Do(ctx, http.MethodPost, DataPath(ds.id, "commit"), &datastorepb.CommitDataRequest{
		DatasetId: ds.id,
		Operations: []*datastorepb.RowOperation{{
			Table: tableItems,
			Type:  datastorepb.OperationType_OPERATION_TYPE_UPDATE,
			Where: []*datastorepb.Predicate{eq("id", str(rowKept))},
			SetExpressions: map[string]*datastorepb.ColumnExpression{
				"qty": {Column: "label", Operator: datastorepb.ColumnExpression_OPERATOR_ADD, Operand: i64(1)},
			},
		}},
	}, nil)
	if err == nil {
		return fmt.Errorf("FAIL: an expression whose column disagrees with its map key was accepted, so the " +
			"write landed on whichever of the two the server read")
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: a mismatched expression column returned HTTP %d, want 400 InvalidArgument: %v", code, err)
	}
	stillThere, err := itemQty(ctx, e, ds.id, rowKept)
	if err != nil {
		return err
	}
	if stillThere != after {
		return fmt.Errorf("FAIL: the refused expression changed qty from %d to %d", after, stillThere)
	}
	OK("an expression naming a column other than its map key is refused, and changes nothing")
	return nil
}

// refusedExpression drives one expression commit that must be refused, and
// asserts both halves of the refusal: the status the platform commits to, and
// that the counter is where it was. The second is not implied by the first: a
// write refused after it landed reports the same status as one refused before.
func refusedExpression(ctx context.Context, e *Env, dsID string, want int64, what string, req *datastorepb.CommitDataRequest) error {
	code, err := e.Client.Do(ctx, http.MethodPost, DataPath(dsID, "commit"), req, nil)
	if err == nil {
		return fmt.Errorf("FAIL: %s was accepted", what)
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: %s returned HTTP %d, want 400 InvalidArgument: %v", what, code, err)
	}
	got, qerr := itemQty(ctx, e, dsID, rowKept)
	if qerr != nil {
		return qerr
	}
	if got != want {
		return fmt.Errorf("FAIL: %s was refused but changed qty from %d to %d", what, want, got)
	}
	return nil
}

// -- shared request shapes and helpers --------------------------------------

// selectItems reads the items table through the given client.
func selectItems(ctx context.Context, c *Client, dsID string) ([]*datastorepb.Row, error) {
	var resp datastorepb.QueryDataResponse
	if _, err := c.Do(ctx, http.MethodPost, DataPath(dsID, "query"), &datastorepb.QueryDataRequest{
		DatasetId: dsID,
		Relational: &datastorepb.RelationalQuery{
			Table:   tableItems,
			Select:  []string{"id", "label", "qty"},
			OrderBy: []*datastorepb.OrderBy{{Column: "id"}},
			Limit:   50,
		},
	}, &resp); err != nil {
		return nil, Fail("QueryData("+tableItems+")", err)
	}
	return resp.GetRelational().GetRows(), nil
}

// itemQty is one row's counter, for the before/after of an expression update.
func itemQty(ctx context.Context, e *Env, dsID, id string) (int64, error) {
	rows, err := selectItems(ctx, e.Client, dsID)
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		if r.GetColumns()["id"].GetStringValue() == id {
			return r.GetColumns()["qty"].GetInt64Value(), nil
		}
	}
	return 0, fmt.Errorf("FAIL: row %q is not in %q, so the case has no counter to read", id, tableItems)
}

// insert is an INSERT operation on one table.
func insert(table string, cols map[string]*datastorepb.Value) *datastorepb.RowOperation {
	return &datastorepb.RowOperation{
		Table: table,
		Type:  datastorepb.OperationType_OPERATION_TYPE_INSERT,
		Row:   &datastorepb.Row{Columns: cols},
	}
}

// eq is an equality predicate on one column.
func eq(column string, v *datastorepb.Value) *datastorepb.Predicate {
	return &datastorepb.Predicate{
		Column:   column,
		Operator: datastorepb.Predicate_OPERATOR_EQUALS,
		Value:    v,
	}
}

func str(s string) *datastorepb.Value {
	return &datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: s}}
}

func i64(n int64) *datastorepb.Value {
	return &datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: n}}
}
