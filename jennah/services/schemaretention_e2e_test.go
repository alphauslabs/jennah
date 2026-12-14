package services

import (
	"context"
	"errors"
	"testing"

	"cloud.google.com/go/spanner"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-dataset-row-retention, at the handler, on the emulator.

func retDecl(name string, r *datastorepb.RowRetention) *datastorepb.TableDeclaration {
	d := spDecl(name,
		&datastorepb.ColumnDeclaration{Name: "id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
		&datastorepb.ColumnDeclaration{Name: "occurred_at", Type: datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP, Nullable: true},
		&datastorepb.ColumnDeclaration{Name: "kind", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING, Nullable: true},
	)
	d.Retention = r
	return d
}

func ret(col string, days int32) *datastorepb.RowRetention {
	return &datastorepb.RowRetention{Column: col, Days: days}
}

func schemaRetention(t *testing.T, s *schemaService, ctx context.Context, table string) *datastorepb.RowRetention {
	t.Helper()
	ts, _ := schemaOf(t, s, ctx, table)
	return ts.GetRetention()
}

func sameRetention(a, b *datastorepb.RowRetention) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.GetColumn() == b.GetColumn() && a.GetDays() == b.GetDays()
}

func TestEmuRetentionOnCreate(t *testing.T) {
	s, ctx := newSchemaService(t)
	resp := spDeclare(t, s, ctx, retDecl("events", ret("occurred_at", 400)))
	st := resp.GetTables()[0]
	if st.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("status %v (%s)", st.GetStatus(), st.GetStatusDetail())
	}
	ch := st.GetRetentionChange()
	if ch == nil || ch.GetFrom() != nil || !sameRetention(ch.GetTo(), ret("occurred_at", 400)) || ch.GetRemovesRows() {
		t.Fatalf("retention_change %+v; a new table has no rows to remove", ch)
	}
	if got := schemaRetention(t, s, ctx, "events"); !sameRetention(got, ret("occurred_at", 400)) {
		t.Fatalf("GetSchema retention %+v", got)
	}
}

func TestEmuRetentionEvolution(t *testing.T) {
	s, ctx := newSchemaService(t)
	spDeclare(t, s, ctx, retDecl("events", nil))
	if got := schemaRetention(t, s, ctx, "events"); got != nil {
		t.Fatalf("no retention yet, got %+v", got)
	}

	step := func(name string, r *datastorepb.RowRetention, wantRemoves *bool, want *datastorepb.RowRetention) {
		t.Helper()
		resp := spDeclare(t, s, ctx, retDecl("events", r))
		st := resp.GetTables()[0]
		if st.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
			t.Fatalf("%s: status %v (%s)", name, st.GetStatus(), st.GetStatusDetail())
		}
		ch := st.GetRetentionChange()
		switch {
		case wantRemoves == nil && ch != nil:
			t.Fatalf("%s: want no retention change, got %+v", name, ch)
		case wantRemoves != nil && (ch == nil || ch.GetRemovesRows() != *wantRemoves):
			t.Fatalf("%s: retention_change %+v, want removes_rows=%v", name, ch, *wantRemoves)
		}
		if got := schemaRetention(t, s, ctx, "events"); !sameRetention(got, want) {
			t.Fatalf("%s: GetSchema retention %+v, want %+v", name, got, want)
		}
		// A retention-only change records no intent and leaves the catalog row
		// READY: nothing for reconciliation to settle.
		assertNoOpenIntent(t, s, "events")
		if tbl := spTable(t, s, "events"); tbl.Status != dsstore.SchemaReady {
			t.Fatalf("%s: catalog status %s", name, tbl.Status)
		}
	}
	yes, no := true, false
	step("add", ret("occurred_at", 30), &yes, ret("occurred_at", 30))
	step("lengthen", ret("occurred_at", 400), &no, ret("occurred_at", 400))
	step("same", ret("occurred_at", 400), nil, ret("occurred_at", 400))
	step("omitted keeps", nil, nil, ret("occurred_at", 400))
	step("remove", ret("", 0), &no, nil)
}

func TestEmuRetentionRefusals(t *testing.T) {
	s, ctx := newSchemaService(t)
	for name, d := range map[string]*datastorepb.TableDeclaration{
		"not a timestamp":     retDecl("a", ret("kind", 30)),
		"unknown column":      retDecl("b", ret("nope", 30)),
		"zero on a new table": retDecl("c", ret("", 0)),
		"out of range":        retDecl("d", ret("occurred_at", 4000)),
	} {
		_, err := s.DeclareTables(ctx, &datastorepb.DeclareTablesRequest{DatasetId: dqDataset, Tables: []*datastorepb.TableDeclaration{d}})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: want InvalidArgument, got %v", name, err)
		}
	}
}

func TestEmuGetSchemaOmitsRetentionWhenDataPlaneUnreachable(t *testing.T) {
	s, ctx := newSchemaService(t)
	spDeclare(t, s, ctx, retDecl("events", ret("occurred_at", 30)))
	good := s.appdata.DatasetStore
	t.Cleanup(func() { s.appdata.DatasetStore = good })
	s.appdata.DatasetStore = dsstore.New(spannerClientFor(t), nil, func(context.Context, string) (*spanner.Client, error) {
		return nil, errors.New("data plane unreachable")
	})
	ts, _ := schemaOf(t, s, ctx, "events")
	if ts.GetRetention() != nil || ts.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("schema %+v: want the table READY with retention omitted", ts)
	}
}
