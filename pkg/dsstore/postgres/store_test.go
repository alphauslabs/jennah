package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/dsstore/conformance"
	lifecyclepg "github.com/alphauslabs/jennah/pkg/lifecycle/postgres"
)

func allTestDDL() []string {
	var ddl []string
	ddl = append(ddl, ControlPlaneDDL...)
	ddl = append(ddl, lifecyclepg.ControlPlaneDDL...)
	ddl = append(ddl, DataPlaneDDL...)
	return ddl
}

func TestConformancePostgres(t *testing.T) {
	conformance.Run(t, conformance.Factory{
		Open: func(t *testing.T) (dsstore.Backend, string) {
			pool := pgtest.Open(t, allTestDDL()...)
			return New(pool, nil), "pg-default"
		},
	})
}

type fakeEmbedder struct {
	truncate bool
	tokens   int64
}

func (f fakeEmbedder) EmbedDocument(_ context.Context, _, _ string) (dsstore.EmbedResult, error) {
	return dsstore.EmbedResult{
		Values:     []float32{1, 0, 0, 0},
		Truncated:  f.truncate,
		TokenCount: f.tokens,
	}, nil
}

func (f fakeEmbedder) EmbedQuery(_ context.Context, _, _ string) ([]float32, error) {
	return []float32{1, 0, 0, 0}, nil
}

func TestPostgresManagedEmbeddingAndSweeps(t *testing.T) {
	pool := pgtest.Open(t, allTestDDL()...)
	s := New(pool, nil)
	ctx := context.Background()

	if err := s.InsertDataset(ctx, &dsstore.Dataset{
		EnterpriseID: "ent-p", DatasetID: "ds-p", Location: "local", Database: "pg-default", Status: dsstore.StatusActive,
	}); err != nil {
		t.Fatalf("InsertDataset: %v", err)
	}

	decl := &dsstore.TableDecl{
		Name:       "articles",
		PrimaryKey: []string{"id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "body", Type: dsstore.TypeString},
			{Name: "created_at", Type: dsstore.TypeTimestamp},
			{Name: "emb", Type: dsstore.TypeVector, VectorDims: 4, SourceColumn: "body", Nullable: true},
		},
		Retention: &dsstore.Retention{Column: "created_at", Days: 7},
	}
	if err := dsstore.ValidateTableDecl(decl, 4); err != nil {
		t.Fatalf("ValidateTableDecl: %v", err)
	}
	phys := dsstore.MintTableName("ent-p", "ds-p", decl.Name)
	managed := dsstore.ManagedColumnsFor(decl.Columns)
	if _, err := s.IssueTableChange(ctx, "pg-default", "create articles", dsstore.TableSchemaChange{
		EnterpriseID: "ent-p", DatasetID: "ds-p", LogicalName: decl.Name, PhysicalName: phys,
		Creating: true, Decl: decl, Managed: managed,
	}); err != nil {
		t.Fatalf("IssueTableChange: %v", err)
	}
	tbl := &dsstore.Table{
		EnterpriseID: "ent-p", DatasetID: "ds-p", LogicalName: decl.Name, PhysicalName: phys,
		PrimaryKey: decl.PrimaryKey, Status: dsstore.SchemaReady,
		Columns: append(append([]dsstore.ColumnDecl{}, decl.Columns...), managed...),
	}
	if err := s.RecordTableCatalog(ctx, tbl); err != nil {
		t.Fatalf("RecordTableCatalog: %v", err)
	}
	res := dsstore.NewResolver([]*dsstore.Table{tbl})

	// 1. Managed embedding + RejectOnTruncation rollback.
	s.SetEmbedder(fakeEmbedder{truncate: true, tokens: 4096})
	oldTS := time.Now().UTC().Add(-10 * 24 * time.Hour)
	if _, err := s.CommitData(ctx, "pg-default", "ent-p", "ds-p", res, []dsstore.RowOp{
		{Table: "articles", Type: dsstore.OpInsert, Row: map[string]any{"id": "a1", "body": "long body", "created_at": oldTS}},
	}, true, ""); !errors.Is(err, dsstore.ErrTruncated) {
		t.Fatalf("RejectOnTruncation = %v, want ErrTruncated", err)
	}

	// Allow truncation: records managed truncation columns + receipt truncation.
	rec, err := s.CommitData(ctx, "pg-default", "ent-p", "ds-p", res, []dsstore.RowOp{
		{Table: "articles", Type: dsstore.OpInsert, Row: map[string]any{"id": "a1", "body": "long body", "created_at": oldTS}},
		{Table: "articles", Type: dsstore.OpInsert, Row: map[string]any{"id": "a2", "body": "fresh body", "created_at": time.Now().UTC()}},
	}, false, "k-sweep-1")
	if err != nil {
		t.Fatalf("CommitData(managed): %v", err)
	}
	if len(rec.Truncations) != 2 || rec.Truncations[0].TokenCount != 4096 {
		t.Fatalf("Truncations = %+v, want 2 with TokenCount=4096", rec.Truncations)
	}

	// Text-only VectorSearch embeds query via EmbedQuery.
	hits, _, err := s.VectorSearch(ctx, "pg-default", "ent-p", "ds-p", res, &dsstore.VectorQuery{
		Table:     "articles",
		Column:    "emb",
		QueryText: "search body",
		Limit:     5,
	}, 4, dsstore.StrongRead())
	if err != nil || len(hits) != 2 {
		t.Fatalf("VectorSearch(QueryText) = %+v, %v; want 2 hits", hits, err)
	}

	// 2. SweepExpiredTableRows removes a1 (10 days old > 7 days retention) and keeps a2.
	sweptRows, err := s.SweepExpiredTableRows(ctx, "pg-default")
	if err != nil || sweptRows != 1 {
		t.Fatalf("SweepExpiredTableRows = %d, %v; want 1", sweptRows, err)
	}
	remaining, _, err := s.QueryData(ctx, "pg-default", "ent-p", "ds-p", res, &dsstore.Query{Table: "articles"}, dsstore.StrongRead())
	if err != nil || len(remaining) != 1 || remaining[0]["id"].String != "a2" {
		t.Fatalf("remaining rows after retention sweep = %+v, %v; want [a2]", remaining, err)
	}

	// 3. SweepExpiredCommitKeys removes backdated commit key.
	if _, err := pool.Exec(ctx,
		`UPDATE dataset_commit_keys SET commit_timestamp = now() - interval '2 days'
		 WHERE enterprise_id = 'ent-p' AND dataset_id = 'ds-p' AND idempotency_key = 'k-sweep-1'`,
	); err != nil {
		t.Fatalf("backdate commit key: %v", err)
	}
	sweptKeys, err := s.SweepExpiredCommitKeys(ctx, "pg-default", 24*time.Hour)
	if err != nil || sweptKeys != 1 {
		t.Fatalf("SweepExpiredCommitKeys = %d, %v; want 1", sweptKeys, err)
	}
}
