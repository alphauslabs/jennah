package subcmds

import (
	"context"
	"strings"
	"testing"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
)

// add-dataset-row-retention 4.1: the preview shows retention changes, using the
// server's own comparison, and says when existing rows will be removed.

func retentionTables(have, want *datastorepb.RowRetention) ([]*datastorepb.TableDeclaration, []*datastorepb.TableSchema) {
	catalog := []*datastorepb.TableSchema{{
		Name: "events",
		Columns: []*datastorepb.ColumnSchema{
			catalogCol("event_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			catalogCol("occurred_at", datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP, false),
		},
		PrimaryKey: []string{"event_id"},
		Retention:  have,
	}}
	declared := []*datastorepb.TableDeclaration{{
		Name: "events",
		Columns: []*datastorepb.ColumnDeclaration{
			declaredCol("event_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false),
			declaredCol("occurred_at", datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP, false),
		},
		PrimaryKey: []string{"event_id"},
		Retention:  want,
	}}
	return declared, catalog
}

func TestDiffSchemaRetention(t *testing.T) {
	ret := func(days int32) *datastorepb.RowRetention {
		return &datastorepb.RowRetention{Column: "occurred_at", Days: days}
	}
	for _, tc := range []struct {
		name       string
		have, want *datastorepb.RowRetention
		line       string // "" means no retention line
		removes    bool
		target     *dsstore.Retention
	}{
		{name: "added", have: nil, want: ret(30), line: "events: none -> occurred_at, 30 day(s)", removes: true,
			target: &dsstore.Retention{Column: "occurred_at", Days: 30}},
		{name: "lengthened", have: ret(30), want: ret(400), line: "events: occurred_at, 30 day(s) -> occurred_at, 400 day(s)",
			target: &dsstore.Retention{Column: "occurred_at", Days: 400}},
		{name: "shortened", have: ret(400), want: ret(30), line: "events: occurred_at, 400 day(s) -> occurred_at, 30 day(s)", removes: true,
			target: &dsstore.Retention{Column: "occurred_at", Days: 30}},
		{name: "removed", have: ret(30), want: ret(0), line: "events: occurred_at, 30 day(s) -> none"},
		{name: "unchanged", have: ret(30), want: ret(30)},
		{name: "omitted keeps", have: ret(30), want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := diffSchema(retentionTables(tc.have, tc.want))
			if tc.line == "" {
				if len(d.retention) != 0 || !d.empty() {
					t.Fatalf("retention = %v, want no change", d.retention)
				}
				return
			}
			if len(d.retention) != 1 || !strings.HasPrefix(d.retention[0], tc.line) {
				t.Fatalf("retention = %v, want a line starting %q", d.retention, tc.line)
			}
			if got := strings.Contains(d.retention[0], "will be removed"); got != tc.removes {
				t.Fatalf("line %q: says rows will be removed = %v, want %v", d.retention[0], got, tc.removes)
			}
			if d.empty() {
				t.Fatal("a retention-only change must not be an empty diff")
			}
			target, ok := d.wantRetention["events"]
			if !ok {
				t.Fatal("no retention target to wait for")
			}
			if (target == nil) != (tc.target == nil) || (target != nil && *target != *tc.target) {
				t.Fatalf("target = %+v, want %+v", target, tc.target)
			}
		})
	}
}

func TestDiffSchemaNewTableShowsRetention(t *testing.T) {
	declared, _ := retentionTables(nil, &datastorepb.RowRetention{Column: "occurred_at", Days: 30})
	d := diffSchema(declared, nil)
	if len(d.retention) != 1 || d.retention[0] != "events: occurred_at, 30 day(s)" {
		t.Fatalf("retention = %v", d.retention)
	}
	if len(d.wantRetention) != 0 {
		t.Fatalf("a new table is waited on through its status: %v", d.wantRetention)
	}
}

// A retention change leaves its table READY, so the poll waits for GetSchema to
// report the new retention (or its removal).
func TestWaitForSchemaWaitsForRetention(t *testing.T) {
	ready := func(r *datastorepb.RowRetention) *datastorepb.GetSchemaResponse {
		return &datastorepb.GetSchemaResponse{Tables: []*datastorepb.TableSchema{{
			Name: "events", Status: datastorepb.SchemaStatus_SCHEMA_STATUS_READY, Retention: r,
		}}}
	}
	r30 := &datastorepb.RowRetention{Column: "occurred_at", Days: 30}
	for _, tc := range []struct {
		name   string
		seq    []*datastorepb.GetSchemaResponse
		target *dsstore.Retention
	}{
		{name: "set", seq: []*datastorepb.GetSchemaResponse{ready(nil), ready(nil), ready(r30)},
			target: &dsstore.Retention{Column: "occurred_at", Days: 30}},
		{name: "removed", seq: []*datastorepb.GetSchemaResponse{ready(r30), ready(r30), ready(nil)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polls := 0
			fetch := func(context.Context) (*datastorepb.GetSchemaResponse, error) {
				r := tc.seq[min(polls, len(tc.seq)-1)]
				polls++
				return r, nil
			}
			err := waitForSchema(context.Background(), fetch, []string{"events"}, nil,
				map[string]*dsstore.Retention{"events": tc.target}, time.Minute, time.Millisecond)
			if err != nil {
				t.Fatalf("wait: %v", err)
			}
			if polls != 3 {
				t.Fatalf("returned after %d poll(s), want 3", polls)
			}
		})
	}

	fetch := func(context.Context) (*datastorepb.GetSchemaResponse, error) { return ready(nil), nil }
	err := waitForSchema(context.Background(), fetch, []string{"events"}, nil,
		map[string]*dsstore.Retention{"events": {Column: "occurred_at", Days: 30}}, 20*time.Millisecond, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "retention change(s) to apply") {
		t.Fatalf("err = %v, want a timeout naming the retention change", err)
	}
}

func TestPrintSchemaShowsRetention(t *testing.T) {
	out := captureStdout(t, func() {
		printSchema(&datastorepb.GetSchemaResponse{Tables: []*datastorepb.TableSchema{
			{
				Name:       "events",
				Status:     datastorepb.SchemaStatus_SCHEMA_STATUS_READY,
				Columns:    []*datastorepb.ColumnSchema{catalogCol("occurred_at", datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP, false)},
				PrimaryKey: []string{"occurred_at"},
				Retention:  &datastorepb.RowRetention{Column: "occurred_at", Days: 400},
			},
			{
				Name:       "notes",
				Status:     datastorepb.SchemaStatus_SCHEMA_STATUS_READY,
				Columns:    []*datastorepb.ColumnSchema{catalogCol("note_id", datastorepb.ColumnType_COLUMN_TYPE_STRING, false)},
				PrimaryKey: []string{"note_id"},
			},
		}})
	})
	if !strings.Contains(out, "RETENTION occurred_at, 400 day(s)") {
		t.Fatalf("output lacks the retention:\n%s", out)
	}
	if strings.Count(out, "RETENTION") != 1 {
		t.Fatalf("a table without retention must not show one:\n%s", out)
	}
}
