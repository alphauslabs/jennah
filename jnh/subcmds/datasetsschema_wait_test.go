package subcmds

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
)

// add-index-evolution 6.1: an index added to an existing table is built while that
// table is already READY, so the poll must wait for the index to be listed, not just
// for the table's status.
func TestWaitForSchemaWaitsForAddedIndexes(t *testing.T) {
	ready := func(indexes ...string) *datastorepb.GetSchemaResponse {
		ts := &datastorepb.TableSchema{Name: "orders", Status: datastorepb.SchemaStatus_SCHEMA_STATUS_READY}
		for _, ix := range indexes {
			ts.Indexes = append(ts.Indexes, &datastorepb.IndexDeclaration{Name: ix})
		}
		return &datastorepb.GetSchemaResponse{Tables: []*datastorepb.TableSchema{ts}}
	}
	// The table is READY from the first poll; the index is listed two polls later.
	seq := []*datastorepb.GetSchemaResponse{ready(), ready(), ready("by_customer")}
	polls := 0
	fetch := func(context.Context) (*datastorepb.GetSchemaResponse, error) {
		r := seq[min(polls, len(seq)-1)]
		polls++
		return r, nil
	}
	err := waitForSchema(context.Background(), fetch, []string{"orders"},
		map[string][]string{"orders": {"by_customer"}}, nil, time.Minute, time.Millisecond)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if polls != 3 {
		t.Fatalf("returned after %d poll(s), want 3: it must not return while the index is unlisted", polls)
	}

	// Without an index to wait on, a READY table ends the poll at once.
	polls = 0
	if err := waitForSchema(context.Background(), fetch, []string{"orders"}, nil, nil, time.Minute, time.Millisecond); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if polls != 1 {
		t.Fatalf("returned after %d poll(s), want 1", polls)
	}
}

// The poll stays bounded by --wait-timeout when the index never appears, and says
// what it was waiting for.
func TestWaitForSchemaIndexTimeout(t *testing.T) {
	fetch := func(context.Context) (*datastorepb.GetSchemaResponse, error) {
		return &datastorepb.GetSchemaResponse{Tables: []*datastorepb.TableSchema{
			{Name: "orders", Status: datastorepb.SchemaStatus_SCHEMA_STATUS_READY},
		}}, nil
	}
	err := waitForSchema(context.Background(), fetch, []string{"orders"},
		map[string][]string{"orders": {"by_customer"}}, nil, 20*time.Millisecond, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "index(es) to be built") {
		t.Fatalf("err = %v, want a timeout naming the unbuilt index", err)
	}
}

// A declaration response reporting FAILED is returned at once: a failed evolution
// leaves its table READY, so a poll would never see the failure.
func TestFailedTablesFromTheDeclareResponse(t *testing.T) {
	if err := failedTables([]*datastorepb.TableStatus{
		{Name: "orders", Status: datastorepb.SchemaStatus_SCHEMA_STATUS_READY},
		{Name: "people", Status: datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED, StatusDetail: `index "by_email" was not created`},
	}); err == nil || !strings.Contains(err.Error(), `"people"`) || !strings.Contains(err.Error(), "by_email") {
		t.Fatalf("err = %v, want the failed table and its detail", err)
	}
	if err := failedTables([]*datastorepb.TableStatus{
		{Name: "orders", Status: datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING},
	}); err != nil {
		t.Fatalf("a PENDING table was reported failed: %v", err)
	}
}

// The `+ index` lines are what the poll waits on: indexes added to an existing table,
// not the indexes of a table being created (which is not READY until they are built).
func TestDiffSchemaTracksAddedIndexes(t *testing.T) {
	catalog := []*datastorepb.TableSchema{{
		Name:       "notes",
		Columns:    []*datastorepb.ColumnSchema{catalogCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false)},
		PrimaryKey: []string{"note_id"},
		Indexes:    []*datastorepb.IndexDeclaration{{Name: "by_id", Columns: []string{"note_id"}}},
	}}
	declared := []*datastorepb.TableDeclaration{
		{
			Name:       "notes",
			Columns:    []*datastorepb.ColumnDeclaration{declaredCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false)},
			PrimaryKey: []string{"note_id"},
			Indexes: []*datastorepb.IndexDeclaration{
				{Name: "by_id", Columns: []string{"note_id"}},
				{Name: "by_id_too", Columns: []string{"note_id"}},
			},
		},
		{
			Name:       "tags",
			Columns:    []*datastorepb.ColumnDeclaration{declaredCol("tag", datastorepb.ColumnType_COLUMN_TYPE_STRING, false)},
			PrimaryKey: []string{"tag"},
			Indexes:    []*datastorepb.IndexDeclaration{{Name: "by_tag", Columns: []string{"tag"}}},
		},
	}
	d := diffSchema(declared, catalog)
	if got := d.addedIndexes["notes"]; len(got) != 1 || got[0] != "by_id_too" {
		t.Fatalf("addedIndexes[notes] = %v, want [by_id_too]", got)
	}
	if _, ok := d.addedIndexes["tags"]; ok {
		t.Fatalf("a new table's indexes are waited on through its status, not as added indexes: %v", d.addedIndexes)
	}
}

// A declaration's client timeout must outlast the server's declaration budget, or a
// slow but healthy declaration is abandoned while the platform carries on. Observed
// live on 2026-10-08 with the general 30-second bound against the 50-second budget.
func TestDeclareTimeoutOutlastsTheServerBudget(t *testing.T) {
	const serverBudget = 50 * time.Second // dsstore.DeclareWaitBudget
	cl := &apiClient{http: &http.Client{Timeout: generalTimeout}}
	if got := cl.declareClient().Timeout; got <= serverBudget {
		t.Fatalf("declare timeout = %v, want more than the server's %v budget", got, serverBudget)
	}
}
