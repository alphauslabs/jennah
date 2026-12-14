package wiresmoke

// The data category: DatasetService, SchemaService and DataService over the wire.
//
// None of these had ever been driven through the gateway. The store-level
// `ds-smoke` proves the storage semantics of all three in-process, which is a
// different question from whether a caller can reach them: the transcoding of a
// 64-bit integer, of a oneof precondition, and of an opaque page token are all
// invisible to it, and so is a missing route.
//
// The category runs against ONE dataset, created on first use and named under the
// run. Its lifecycle is deliberately split across the first and the last case
// rather than kept inside one:
//
//   - The first case asserts the dataset it caused to be created resolves and is
//     listed. Claiming CreateDataset from there follows `memory-agent-spawn`,
//     which claims CreateAgent for the fixture it triggers.
//   - The last case is the teardown, and it is the reason the dataset holds TWO
//     tables. Multi-table datasets were once undeletable, and a single-table
//     teardown case would pass against the broken version.
//
// Nothing here is a global assertion. The enterprise this runs against holds other
// datasets, some of them another operator's, so every check is about the one this
// run created.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
)

// The fixture keys the data cases memoize under.
const (
	fixtureDataset = "data.dataset"
	fixtureTables  = "data.tables"
)

// schemaReadyBudget bounds the wait for a declaration to become READY, measured
// from the START of the declaration rather than from the first poll: the platform
// spends its own declare budget inside DeclareTables before answering PENDING, and
// a budget started after that would be waiting for the second half of something
// already most of the way done.
const schemaReadyBudget = 4 * time.Minute

// schemaPollInterval is how often a PENDING declaration is re-read.
const schemaPollInterval = 5 * time.Second

// The two tables the category declares. Two, because the teardown case exists to
// exercise the multi-table drop.
const (
	tableItems = "items"
	tableNotes = "notes"
)

func init() {
	Register(
		Case{
			ID:       "data-dataset-create",
			Category: CategoryData,
			Title:    "CreateDataset, resolved by id and present in the listing",
			Covers: []string{
				datastorepb.DatasetService_CreateDataset_FullMethodName,
				datastorepb.DatasetService_GetDataset_FullMethodName,
				datastorepb.DatasetService_ListDatasets_FullMethodName,
			},
			Run: caseDatasetCreate,
		},
		Case{
			ID:       "data-schema-declare",
			Category: CategoryData,
			Title:    "DeclareTables settles to READY, and GetSchema reports what was declared",
			Covers: []string{
				datastorepb.SchemaService_DeclareTables_FullMethodName,
				datastorepb.SchemaService_GetSchema_FullMethodName,
			},
			Run: caseSchemaDeclare,
		},
		Case{
			ID:       "data-commit-rows",
			Category: CategoryData,
			Title:    "CommitData: rows land, an expectation is honored, an unmet one is refused",
			Covers:   []string{datastorepb.DataService_CommitData_FullMethodName},
			Run:      caseCommitRows,
		},
		Case{
			ID:       "data-query-rows",
			Category: CategoryData,
			Title:    "QueryData reads back what was committed",
			Covers:   []string{datastorepb.DataService_QueryData_FullMethodName},
			Run:      caseQueryRows,
		},
		Case{
			ID:       "data-query-out-of-reach",
			Category: CategoryData,
			Title:    "QueryData is refused for a dataset outside the caller's reach",
			Covers: []string{
				datastorepb.DataService_QueryData_FullMethodName,
				datastorepb.DataService_CommitData_FullMethodName,
			},
			Precondition: preCanMintKey,
			Run:          caseQueryOutOfReach,
		},
		Case{
			ID:       "data-column-expressions",
			Category: CategoryData,
			Title:    "CommitData with a column expression increments a counter server-side",
			Covers:   []string{datastorepb.DataService_CommitData_FullMethodName},
			Run:      caseColumnExpressions,
		},
		Case{
			ID:       "data-dataset-teardown",
			Category: CategoryData,
			Title:    "DeleteDataset drops a dataset holding two tables, and it stops resolving",
			Covers:   []string{datastorepb.DatasetService_DeleteDataset_FullMethodName},
			Run:      caseDatasetTeardown,
		},
	)
}

// -- fixtures ---------------------------------------------------------------

// dataFixture is the run's dataset. It is mutable because the teardown case
// deletes it and the run's cleanup must then not try again: a second delete of a
// dataset that is already gone would report a leftover that does not exist.
type dataFixture struct {
	id      string
	created *datastorepb.Dataset
	deleted bool
}

// dataDataset is the run's dataset, created on first use.
//
// No location is requested, deliberately. A dataset LOCATION and an agent REGION
// are separate namespaces (a location may be multi-region and is validated against
// its own allowlist), so passing --region here would refuse the create on every
// deployment whose two lists are not spelled identically. The category takes the
// platform's default and reports which one it got.
func dataDataset(ctx context.Context, e *Env) (*dataFixture, error) {
	v, err := e.Once(ctx, fixtureDataset, func(ctx context.Context) (any, error) {
		id := e.Name("ds")
		var resp datastorepb.CreateDatasetResponse
		st, err := e.Client.Do(ctx, http.MethodPost, DatasetsPath, &datastorepb.CreateDatasetRequest{
			DatasetId:   id,
			DisplayName: "wire-smoke " + e.RunID,
		}, &resp)
		if st == http.StatusForbidden {
			return nil, fmt.Errorf("FAIL: creating dataset %s was refused (HTTP 403).\n\n"+
				"    Creating a dataset needs a DATASET selector that already covers the id,\n"+
				"    and creation grants nothing. The run's id is random per run, so only a\n"+
				"    blanket \"*\" in the dataset namespace can cover it. A root or admin JWT\n"+
				"    has that; an API key needs dataset_selectors set explicitly.", id)
		}
		if err != nil {
			return nil, Fail("CreateDataset", err)
		}
		f := &dataFixture{id: id, created: resp.GetDataset()}
		e.DeferRun("dataset "+id, func(ctx context.Context) error {
			// The teardown case may already have deleted it, which is the whole point
			// of that case.
			if f.deleted {
				return ErrAlreadyGone
			}
			var r datastorepb.DeleteDatasetResponse
			_, err := e.Client.DoWithin(ctx, SchemaTimeout, http.MethodDelete, DatasetPath(id), nil, &r)
			return err
		})
		return f, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*dataFixture), nil
}

// dataTables declares the category's two tables and waits for them to be READY.
//
// The wait is a fixture rather than a step inside each case because a declaration
// is expensive and asynchronous: the cases that write rows need the tables to
// exist, and re-declaring per case would spend a schema change to learn what the
// first one already established.
func dataTables(ctx context.Context, e *Env) (*dataFixture, error) {
	ds, err := dataDataset(ctx, e)
	if err != nil {
		return nil, err
	}
	if _, err := e.Once(ctx, fixtureTables, func(ctx context.Context) (any, error) {
		return nil, declareAndWait(ctx, e, ds.id)
	}); err != nil {
		return nil, err
	}
	return ds, nil
}

// declareAndWait issues the declaration and polls until every table is READY.
//
// The budget runs from the declaration's START. DeclareTables answers READY when
// the schema change settles inside the platform's own declare budget and PENDING
// when it does not; both are correct answers, and the case must accept either,
// because which one comes back depends on how busy Spanner's DDL queue is rather
// than on anything the platform commits to. What it must NOT accept is PENDING
// forever: a declaration that never becomes ready is exactly the defect worth
// catching, so a timeout FAILS rather than skips.
func declareAndWait(ctx context.Context, e *Env, dsID string) error {
	start := time.Now()
	var declared datastorepb.DeclareTablesResponse
	if _, err := e.Client.DoWithin(ctx, SchemaTimeout, http.MethodPost, SchemaDeclarePath(dsID),
		&datastorepb.DeclareTablesRequest{DatasetId: dsID, Tables: declaredTables()}, &declared); err != nil {
		return Fail("DeclareTables", err)
	}
	if len(declared.GetTables()) != len(declaredTables()) {
		return fmt.Errorf("FAIL: DeclareTables reported %d tables, want %d",
			len(declared.GetTables()), len(declaredTables()))
	}
	pending := false
	for _, t := range declared.GetTables() {
		switch t.GetStatus() {
		case datastorepb.SchemaStatus_SCHEMA_STATUS_READY:
		case datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING:
			pending = true
		default:
			return fmt.Errorf("FAIL: table %q was declared %s (%s); a declaration answers READY or PENDING",
				t.GetName(), t.GetStatus(), t.GetStatusDetail())
		}
	}
	if pending {
		Note(fmt.Sprintf("the declaration is still applying after %s; polling %s to READY",
			time.Since(start).Round(time.Millisecond), SchemaPath(dsID)))
	}

	for {
		schema, err := getSchema(ctx, e, dsID)
		if err != nil {
			return err
		}
		ready, notReady := 0, ""
		for _, t := range schema.GetTables() {
			switch t.GetStatus() {
			case datastorepb.SchemaStatus_SCHEMA_STATUS_READY:
				ready++
			case datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED:
				// A failed schema change is a conclusion, not something to keep waiting
				// on, and it is the answer the case wants reported.
				return fmt.Errorf("FAIL: table %q reports FAILED (%s)", t.GetName(), t.GetStatusDetail())
			default:
				notReady = t.GetName()
			}
		}
		if ready == len(declaredTables()) {
			Note(fmt.Sprintf("the declaration settled in %s", time.Since(start).Round(time.Millisecond)))
			return nil
		}
		if elapsed := time.Since(start); elapsed > schemaReadyBudget {
			return fmt.Errorf("FAIL: table %q was still not READY %s after the declaration started; a declaration "+
				"that never settles is the defect this case exists to catch, so this is a failure and not a skip",
				notReady, elapsed.Round(time.Second))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(schemaPollInterval):
		}
	}
}

// getSchema reads a dataset's declared schema.
func getSchema(ctx context.Context, e *Env, dsID string) (*datastorepb.GetSchemaResponse, error) {
	var schema datastorepb.GetSchemaResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, SchemaPath(dsID), nil, &schema); err != nil {
		return nil, Fail("GetSchema", err)
	}
	return &schema, nil
}

// declaredTables is the category's schema. Rebuilt per call rather than shared,
// for the reason parisGraph is: a proto message handed to two requests is a value
// two calls could mutate.
func declaredTables() []*datastorepb.TableDeclaration {
	return []*datastorepb.TableDeclaration{
		{
			Name: tableItems,
			Columns: []*datastorepb.ColumnDeclaration{
				{Name: "id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
				{Name: "label", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING, Nullable: true},
				// INT64, because a 64-bit integer is serialized as a JSON STRING over
				// the gateway. A column that only ever held small numbers would let a
				// transcoding defect through.
				//
				// NOT NULL, because it is the column-expression case's target and the
				// platform refuses an expression over a column that may hold no value:
				// arithmetic over an absent value yields an absent value, which would
				// silently erase the column, and absence is never coerced to zero.
				{Name: "qty", Type: datastorepb.ColumnType_COLUMN_TYPE_INT64},
				// The same type, left nullable, so the case can assert that refusal
				// against a column that differs from the target in exactly that.
				{Name: "qty_optional", Type: datastorepb.ColumnType_COLUMN_TYPE_INT64, Nullable: true},
			},
			PrimaryKey: []string{"id"},
		},
		{
			Name: tableNotes,
			Columns: []*datastorepb.ColumnDeclaration{
				{Name: "id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
				{Name: "body", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING, Nullable: true},
			},
			PrimaryKey: []string{"id"},
		},
	}
}

// -- cases ------------------------------------------------------------------

func caseDatasetCreate(ctx context.Context, e *Env) error {
	ds, err := dataDataset(ctx, e)
	if err != nil {
		return err
	}
	created := ds.created
	if got := created.GetStatus(); got != datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE {
		return fmt.Errorf("FAIL: the created dataset reports status %s (%s), want ACTIVE: placement chooses an "+
			"already-provisioned database, so there is nothing in flight", got, created.GetStatusDetail())
	}
	OK(fmt.Sprintf("dataset created: id=%s location=%s status=%s",
		created.GetDatasetId(), created.GetLocation(), created.GetStatus()))

	var got datastorepb.GetDatasetResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, DatasetPath(ds.id), nil, &got); err != nil {
		return Fail("GetDataset", err)
	}
	if got.GetDataset().GetDatasetId() != ds.id {
		return fmt.Errorf("FAIL: GetDataset(%s) answered with dataset %q", ds.id, got.GetDataset().GetDatasetId())
	}
	// The location decides which database the dataset's rows live in, so a read that
	// resolved the right id while reporting another location would route later
	// requests at the wrong data plane.
	if l, want := got.GetDataset().GetLocation(), created.GetLocation(); l != want {
		return fmt.Errorf("FAIL: GetDataset reports location %q, but the create response said %q", l, want)
	}
	OK("GetDataset resolves the dataset, and the location round-trips")

	ids, err := listDatasetIDs(ctx, e.Client)
	if err != nil {
		return err
	}
	if !contains(ids, ds.id) {
		return fmt.Errorf("FAIL: the run's own dataset %s is absent from /v1/datasets (the walk saw %d datasets, "+
			"%d of them this run's)", ds.id, len(ids), len(withPrefix(ids, e.RunID)))
	}
	OK(fmt.Sprintf("ListDatasets lists the run's dataset (%d of the %d listed datasets are this run's)",
		len(withPrefix(ids, e.RunID)), len(ids)))
	return nil
}

// caseSchemaDeclare drives the declaration and asserts GetSchema reports back what
// was declared, column types included.
func caseSchemaDeclare(ctx context.Context, e *Env) error {
	ds, err := dataTables(ctx, e)
	if err != nil {
		return err
	}
	schema, err := getSchema(ctx, e, ds.id)
	if err != nil {
		return err
	}
	byName := map[string]*datastorepb.TableSchema{}
	for _, t := range schema.GetTables() {
		byName[t.GetName()] = t
	}
	for _, want := range declaredTables() {
		got := byName[want.GetName()]
		if got == nil {
			return fmt.Errorf("FAIL: GetSchema does not report table %q, which this run declared", want.GetName())
		}
		if got.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
			return fmt.Errorf("FAIL: table %q reports %s after the declaration settled", want.GetName(), got.GetStatus())
		}
		if len(got.GetPrimaryKey()) != 1 || got.GetPrimaryKey()[0] != want.GetPrimaryKey()[0] {
			return fmt.Errorf("FAIL: table %q reports primary key %v, want %v",
				want.GetName(), got.GetPrimaryKey(), want.GetPrimaryKey())
		}
		types := map[string]datastorepb.ColumnType{}
		for _, c := range got.GetColumns() {
			types[c.GetName()] = c.GetType()
		}
		for _, c := range want.GetColumns() {
			if types[c.GetName()] != c.GetType() {
				return fmt.Errorf("FAIL: table %q column %q reports type %s, want %s",
					want.GetName(), c.GetName(), types[c.GetName()], c.GetType())
			}
		}
	}
	OK(fmt.Sprintf("GetSchema reports both declared tables READY with their columns and keys (usage: %d/%d tables)",
		schema.GetUsage().GetTables(), schema.GetUsage().GetMaxTables()))

	// A re-declaration of an unchanged table is the documented idempotent contract,
	// and it must not report the tables as newly pending.
	var again datastorepb.DeclareTablesResponse
	if _, err := e.Client.DoWithin(ctx, SchemaTimeout, http.MethodPost, SchemaDeclarePath(ds.id),
		&datastorepb.DeclareTablesRequest{DatasetId: ds.id, Tables: declaredTables()}, &again); err != nil {
		return Fail("DeclareTables(re-declare, unchanged)", err)
	}
	for _, t := range again.GetTables() {
		if t.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
			return fmt.Errorf("FAIL: re-declaring the unchanged table %q reports %s (%s), want READY: an unchanged "+
				"re-declaration issues no schema change", t.GetName(), t.GetStatus(), t.GetStatusDetail())
		}
	}
	OK("re-declaring the unchanged tables is READY without issuing a schema change")
	return nil
}

// caseDatasetTeardown drops the dataset and asserts it stops resolving.
//
// The dataset holds TWO tables, which is the point. A dataset holding more than
// one table was once undeletable, and that regression is only visible to a
// teardown of a multi-table dataset; a single-table case would pass against the
// broken version.
func caseDatasetTeardown(ctx context.Context, e *Env) error {
	ds, err := dataTables(ctx, e)
	if err != nil {
		return err
	}
	// Assert the premise rather than assuming it: a teardown case that ran against a
	// dataset holding one table would be a green run of the wrong test.
	schema, err := getSchema(ctx, e, ds.id)
	if err != nil {
		return err
	}
	if len(schema.GetTables()) < 2 {
		return fmt.Errorf("FAIL: the dataset holds %d table(s); this case exists to exercise the MULTI-table "+
			"teardown, so a run against fewer proves nothing", len(schema.GetTables()))
	}

	var deleted datastorepb.DeleteDatasetResponse
	if _, err := e.Client.DoWithin(ctx, SchemaTimeout, http.MethodDelete, DatasetPath(ds.id), nil, &deleted); err != nil {
		return Fail(fmt.Sprintf("DeleteDataset(%s, %d tables)", ds.id, len(schema.GetTables())), err)
	}
	// Recorded before the assertions below: whatever they conclude, the dataset is
	// gone and the run's cleanup must not try again.
	ds.deleted = true
	if deleted.GetDeletedAt() == nil {
		return fmt.Errorf("FAIL: DeleteDataset returned no teardown timestamp")
	}
	OK(fmt.Sprintf("dataset %s dropped with its %d tables at %s",
		ds.id, len(schema.GetTables()), tsfmt(deleted.GetDeletedAt())))

	// The catalog row is hard-deleted rather than tombstoned, so the dataset stops
	// resolving rather than resolving as deleted.
	code, err := e.Client.Do(ctx, http.MethodGet, DatasetPath(ds.id), nil, nil)
	if err == nil {
		return fmt.Errorf("FAIL: the dataset still resolves after DeleteDataset")
	}
	if code != http.StatusNotFound {
		return fmt.Errorf("FAIL: reading the dropped dataset returned HTTP %d, want 404: %v", code, err)
	}
	ids, err := listDatasetIDs(ctx, e.Client)
	if err != nil {
		return err
	}
	if contains(ids, ds.id) {
		return fmt.Errorf("FAIL: the dropped dataset %s is still listed in /v1/datasets", ds.id)
	}
	OK("the dropped dataset neither resolves nor is listed")
	return nil
}

// listDatasetIDs walks /v1/datasets to exhaustion and returns the ids it saw.
func listDatasetIDs(ctx context.Context, c *Client) ([]string, error) {
	var out []string
	token := ""
	for i := 0; ; i++ {
		q := url.Values{}
		q.Set("page_size", "50")
		if token != "" {
			q.Set("page_token", token)
		}
		var page datastorepb.ListDatasetsResponse
		if _, err := c.Do(ctx, http.MethodGet, DatasetsPath+"?"+q.Encode(), nil, &page); err != nil {
			return nil, Fail("ListDatasets", err)
		}
		for _, d := range page.GetDatasets() {
			out = append(out, d.GetDatasetId())
		}
		token = page.GetNextPageToken()
		if token == "" {
			return out, nil
		}
		if i > 200 {
			return nil, fmt.Errorf("FAIL: ListDatasets pagination did not terminate after %d pages", i)
		}
	}
}
