package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/agentstore/conformance"
	authpg "github.com/alphauslabs/jennah/pkg/authstore/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func allTestDDL(dims int) []string {
	var ddl []string
	ddl = append(ddl, authpg.ControlPlaneDDL...)
	ddl = append(ddl, ControlPlaneDDL...)
	ddl = append(ddl, DataPlaneDDL(dims)...)
	return ddl
}

func TestConformancePostgres(t *testing.T) {
	var curPool *pgxpool.Pool
	conformance.Run(t, conformance.Factory{
		VectorDims:         4,
		SupportsGraphQuery: true,
		Open: func(t *testing.T) (agentstore.Backend, string) {
			pool := pgtest.Open(t, allTestDDL(4)...)
			curPool = pool
			return New(pool, nil), "pg-default"
		},
		SetLexicalAdoption: func(t *testing.T, entID string, adopted, ready bool) {
			t.Helper()
			var enabledAt, readyAt *time.Time
			now := time.Now().UTC()
			if adopted {
				enabledAt = &now
			}
			if ready {
				readyAt = &now
			}
			if _, err := curPool.Exec(context.Background(),
				`INSERT INTO enterprises (enterprise_id, root_user_id, lexical_enabled_at, lexical_ready_at)
				 VALUES ($1, 'root-user', $2, $3)
				 ON CONFLICT (enterprise_id) DO UPDATE
				 SET lexical_enabled_at = EXCLUDED.lexical_enabled_at,
				     lexical_ready_at   = EXCLUDED.lexical_ready_at`,
				entID, enabledAt, readyAt,
			); err != nil {
				t.Fatalf("set lexical adoption on postgres: %v", err)
			}
		},
	})
}

type fakeEmbedder struct {
	truncate bool
	tokens   int64
}

func (f fakeEmbedder) EmbedDocument(_ context.Context, _, _ string) (agentstore.EmbedResult, error) {
	return agentstore.EmbedResult{
		Values:     []float32{1, 0, 0, 0},
		Truncated:  f.truncate,
		TokenCount: f.tokens,
	}, nil
}

func (f fakeEmbedder) EmbedQuery(_ context.Context, _, _ string) ([]float32, error) {
	return []float32{1, 0, 0, 0}, nil
}

func TestPostgresEmbedderAndTruncation(t *testing.T) {
	pool := pgtest.Open(t, allTestDDL(4)...)
	s := New(pool, nil)
	ctx := context.Background()

	if err := s.InsertAgent(ctx, "pg-default", &agentstore.Agent{
		EnterpriseID: "ent-emb", AgentInstanceID: "sc-emb", Region: "local", Status: agentstore.StatusActive,
	}); err != nil {
		t.Fatalf("InsertAgent: %v", err)
	}
	sc := mustAdmitScope(t, "sc-emb")

	// RejectOnTruncation aborts atomically when the embedder reports truncation.
	s.SetEmbedder(fakeEmbedder{truncate: true, tokens: 9001})
	if _, err := s.CommitMemory(ctx, "pg-default", "ent-emb", sc, &agentstore.MemoryCommit{
		Log:                &agentstore.LogStep{StepID: "s-abort", ThoughtProcess: "must not persist"},
		Vectors:            []agentstore.VectorUpsert{{ChunkID: "c-trunc", RawContent: "very long text", Generate: true}},
		RejectOnTruncation: true,
	}); !errors.Is(err, agentstore.ErrEmbeddingTruncated) {
		t.Fatalf("RejectOnTruncation commit = %v, want ErrEmbeddingTruncated", err)
	}

	// Verify rollback left zero rows.
	insp, err := s.InspectMemory(ctx, "pg-default", "ent-emb", sc, &agentstore.MemoryInspect{
		Vectors: &agentstore.InspectVectorsSpec{Limit: 10},
		Log:     &agentstore.LogQuerySpec{Limit: 10},
	})
	if err != nil || len(insp.Chunks) != 0 || len(insp.Log) != 0 {
		t.Fatalf("expected rollback to leave 0 chunks and 0 logs, got %+v, %v", insp, err)
	}

	// Without RejectOnTruncation, truncation is recorded and reported in the receipt.
	rec, err := s.CommitMemory(ctx, "pg-default", "ent-emb", sc, &agentstore.MemoryCommit{
		Vectors: []agentstore.VectorUpsert{{ChunkID: "c-trunc", RawContent: "very long text", Generate: true}},
	})
	if err != nil {
		t.Fatalf("CommitMemory(allow truncation): %v", err)
	}
	if len(rec.TruncatedChunkIDs) != 1 || rec.TruncatedChunkIDs[0] != "c-trunc" {
		t.Fatalf("TruncatedChunkIDs = %v, want [c-trunc]", rec.TruncatedChunkIDs)
	}

	insp2, err := s.InspectMemory(ctx, "pg-default", "ent-emb", sc, &agentstore.MemoryInspect{
		Vectors: &agentstore.InspectVectorsSpec{Limit: 10},
	})
	if err != nil || len(insp2.Chunks) != 1 || insp2.Chunks[0].Truncated == nil || !*insp2.Chunks[0].Truncated || insp2.Chunks[0].TokenCount == nil || *insp2.Chunks[0].TokenCount != 9001 {
		t.Fatalf("InspectMemory truncation state = %+v, %v", insp2, err)
	}

	// QueryMemory with QueryText embeds via EmbedQuery.
	qRes, err := s.QueryMemory(ctx, "pg-default", "ent-emb", sc, &agentstore.MemoryQuery{
		Semantic: &agentstore.SemanticQuery{QueryText: "find long text", Limit: 5},
	})
	if err != nil || len(qRes.Semantic) != 1 || qRes.Semantic[0].ChunkID != "c-trunc" {
		t.Fatalf("QueryMemory(QueryText) = %+v, %v", qRes, err)
	}
}

func TestPostgresSweepExpiredFormationsAndUsage(t *testing.T) {
	pool := pgtest.Open(t, allTestDDL(4)...)
	s := New(pool, nil)
	ctx := context.Background()

	if err := s.InsertAgent(ctx, "pg-default", &agentstore.Agent{
		EnterpriseID: "ent-sw", AgentInstanceID: "sc-sw", Region: "local", Status: agentstore.StatusActive,
	}); err != nil {
		t.Fatalf("InsertAgent: %v", err)
	}
	sc := mustAdmitScope(t, "sc-sw")

	fOld, _, err := s.AcceptFormation(ctx, "pg-default", "ent-sw", sc, agentstore.FormationSubmission{
		Key: "old-k", Fingerprint: "fp1", Request: []byte("r"),
		Principal: agentstore.FormationPrincipal{Kind: agentstore.CallerKindUser, ID: "u1"},
	})
	if err != nil {
		t.Fatalf("AcceptFormation(old): %v", err)
	}
	if _, err := s.ClaimFormation(ctx, "pg-default", fOld.Ref, time.Minute); err != nil {
		t.Fatalf("ClaimFormation: %v", err)
	}
	if err := s.FinishFormationWithoutCommit(ctx, "pg-default", fOld.Ref, 1, []byte("ok")); err != nil {
		t.Fatalf("FinishFormationWithoutCommit: %v", err)
	}
	// Backdate finished_at by 10 days.
	if _, err := pool.Exec(ctx,
		`UPDATE agent_formations SET finished_at = now() - interval '10 days'
		 WHERE enterprise_id = 'ent-sw' AND formation_id = $1`,
		fOld.Ref.FormationID(),
	); err != nil {
		t.Fatalf("backdate formation: %v", err)
	}

	// Keep an active (un-finished) formation to ensure it is not swept.
	fLive, _, err := s.AcceptFormation(ctx, "pg-default", "ent-sw", sc, agentstore.FormationSubmission{
		Key: "live-k", Fingerprint: "fp2", Request: []byte("r"),
		Principal: agentstore.FormationPrincipal{Kind: agentstore.CallerKindUser, ID: "u1"},
	})
	if err != nil {
		t.Fatalf("AcceptFormation(live): %v", err)
	}

	swept, err := s.SweepExpiredFormations(ctx, "pg-default", 7*24*time.Hour)
	if err != nil || swept != 1 {
		t.Fatalf("SweepExpiredFormations = %d, %v; want 1", swept, err)
	}
	if _, err := s.GetFormation(ctx, "pg-default", "ent-sw", sc, fOld.Ref.FormationID()); !errors.Is(err, agentstore.ErrFormationNotFound) {
		t.Errorf("swept formation still readable: %v", err)
	}
	if _, err := s.GetFormation(ctx, "pg-default", "ent-sw", sc, fLive.Ref.FormationID()); err != nil {
		t.Errorf("live formation was swept: %v", err)
	}

	// Formation usage + token TTL sweep.
	if err := s.RecordFormation(ctx, "ent-sw", "sc-sw", "local", "old-u", 1); err != nil {
		t.Fatalf("RecordFormation: %v", err)
	}
	if err := s.RecordFormationTokens(ctx, agentstore.FormationTokens{
		EnterpriseID: "ent-sw", FormationID: "old-u", ScopeID: "sc-sw", Model: "m",
		CallerKind: agentstore.CallerKindUser, CallerID: "u1", InputTokens: 10, OutputTokens: 5, Units: 1,
	}); err != nil {
		t.Fatalf("RecordFormationTokens: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_formation_usage SET created_at = now() - interval '410 days' WHERE enterprise_id = 'ent-sw'`); err != nil {
		t.Fatalf("backdate usage: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_formation_tokens SET created_at = now() - interval '410 days' WHERE enterprise_id = 'ent-sw'`); err != nil {
		t.Fatalf("backdate tokens: %v", err)
	}
	sweptUsage, err := s.SweepExpiredFormationUsage(ctx, 400*24*time.Hour)
	if err != nil || sweptUsage != 2 {
		t.Fatalf("SweepExpiredFormationUsage = %d, %v; want 2", sweptUsage, err)
	}
}
