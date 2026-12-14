package agentstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
)

// This file holds the MANAGED-EMBEDDING SQL for the vector-memory sections
// (add-agent-platform task 6.3). When a caller omits the embedding, the gateway
// generates it server-side by invoking the shared Vertex text-embedding model
// (EmbeddingModelName, registered once per data-plane database by
// DataPlaneBaseDDL) inline with ML.PREDICT — in the SAME statement as the write
// or search, so there is no generate-then-write round trip (per the vector-memory
// spec). task_type is normative: RETRIEVAL_DOCUMENT for a stored chunk,
// RETRIEVAL_QUERY for a search query.
//
// GUARD EXEMPTION: like graphquery.go, this file is deliberately SKIPPED by the
// static literal scan in tenancy_guard_test.go (by filename). Two reasons it
// cannot satisfy that scan directly:
//   - the managed-embedding UPSERT is a DML `INSERT OR UPDATE ... VALUES (...)`;
//     its tenant keys (EnterpriseId, AgentInstanceId) are bound as INSERT *values*,
//     not a `WHERE EnterpriseId = @p` clamp, so the scan's clamp regexp does not
//     match even though the write can only ever land in the caller's own slice; and
//   - the model identifier is spliced from the EmbeddingModelName constant (never
//     caller data), which the scan forbids for guarded literals.
//
// The equivalent guarantee — the tenant/agent keys are always the bound
// @entId/@agentId, the model is always the Jennah-owned constant, and no caller
// value is ever interpolated (every caller value binds as a parameter) — is
// enforced adversarially by TestEmbeddingStmtsAlwaysClamped. Keep that test the
// source of truth for this file's tenancy safety.
//
// SCOPE CLAMP (add-memory-scopes): the SEARCH statement takes the resolved scope
// set and binds it exactly as its bring-your-own-vector twin in memory.go does,
// so both search paths narrow identically. The two INSERT statements take a
// single scope id instead, because they KEY a write rather than clamp a read:
// a commit writes exactly one scope, resolved once via ScopeSet.writeTarget.

const (
	// taskTypeDocument / taskTypeQuery are the normative Vertex embedding task
	// types (asymmetric retrieval): a stored chunk is embedded as a document, a
	// search string as a query. They are gateway-owned constants, never caller
	// data, and are spliced into the (guard-exempt) SQL text below.
	taskTypeDocument = "RETRIEVAL_DOCUMENT"
	taskTypeQuery    = "RETRIEVAL_QUERY"
)

// embeddingUpsertStmt builds the managed-embedding vector UPSERT: it generates
// the embedding for RawContent via ML.PREDICT and writes-or-replaces the chunk in
// ONE statement, capturing the model's TRUNCATION STATISTICS alongside the vector.
// The tenant/agent keys and every caller value bind as parameters; only the model
// identifier and task type (gateway constants) sit in the text. RawContent is both
// embedded and stored, so @rawContent is bound once and referenced twice.
//
// ML.PREDICT sits in the FROM as an uncorrelated single-row table, so it is
// invoked ONCE and the projection reads embeddings.values AND
// embeddings.statistics from that same row. This is why the statement is an
// INSERT..SELECT rather than the INSERT..VALUES it used to be: referencing the
// model from two scalar subqueries (one for the vector, one for the statistics)
// would invoke — and bill — the embedding model twice per chunk
// (add-vector-chunk-fidelity, design decision 1).
//
// CreatedAt is seeded with CURRENT_TIMESTAMP() here and re-stamped to the real
// commit timestamp by createdAtStampStmt in the SAME transaction, because
// PENDING_COMMIT_TIMESTAMP() may not appear inside a SELECT while the column is
// NOT NULL (so the INSERT cannot omit it). CURRENT_TIMESTAMP() is evaluated during
// the transaction and is therefore in the past relative to commit, which a
// commit-timestamp column permits; the re-stamp then makes it exact.
func embeddingUpsertStmt(entID, agentID string, v VectorUpsert, lexMark spanner.NullBool) spanner.Statement {
	sql := fmt.Sprintf(`INSERT OR UPDATE INTO AgentVectorContext
		(EnterpriseId, AgentInstanceId, ChunkId, RawContent, Embedding, Truncated, TokenCount, ModelVersion, CreatedAt, LexicalEnabled)
	SELECT @entId, @agentId, @chunkId, @rawContent,
		p.embeddings.values,
		p.embeddings.statistics.truncated,
		CAST(p.embeddings.statistics.token_count AS INT64),
		@modelVersion, CURRENT_TIMESTAMP(), @lexicalEnabled
	FROM ML.PREDICT(MODEL %s, (SELECT @rawContent AS content, '%s' AS task_type)) AS p`,
		EmbeddingModelName, taskTypeDocument)
	return spanner.Statement{
		SQL: sql,
		Params: map[string]any{
			"entId":          entID,
			"agentId":        agentID,
			"chunkId":        v.ChunkID,
			"rawContent":     v.RawContent,
			"modelVersion":   EmbeddingModelName,
			"lexicalEnabled": lexMark,
		},
	}
}

// embeddingInsertStmt is embeddingUpsertStmt's INSERT-only sibling, used by
// SupersedeChunk to write a replacement passage whose embedding the platform
// generates (add-temporal-vectors).
//
// The difference is the whole reason it exists: a plain INSERT makes a reused chunk
// id fail with AlreadyExists, which is the contract supersession owes its caller.
// INSERT OR UPDATE would silently overwrite the very passage the caller is trying to
// preserve, and it would do so on the managed path only, so whether history survived
// would depend on who computed the vector.
//
// ValidAt is bound: it is the supersession boundary, a concrete timestamp the caller
// supplied, so unlike CreatedAt it needs no commit-timestamp stamping. AssertedAt is
// NOT named here and is stamped by the caller's follow-up statement, for the same
// SELECT restriction that forces CreatedAt's re-stamp.
func embeddingInsertStmt(entID, agentID string, v VectorUpsert, validAt time.Time, lexMark spanner.NullBool) spanner.Statement {
	sql := fmt.Sprintf(`INSERT INTO AgentVectorContext
		(EnterpriseId, AgentInstanceId, ChunkId, RawContent, Embedding, Truncated, TokenCount, ModelVersion, CreatedAt, ValidAt, InvalidAt, ExpiredAt, LexicalEnabled)
	SELECT @entId, @agentId, @chunkId, @rawContent,
		p.embeddings.values,
		p.embeddings.statistics.truncated,
		CAST(p.embeddings.statistics.token_count AS INT64),
		@modelVersion, CURRENT_TIMESTAMP(), @validAt, @invalidAt, NULL, @lexicalEnabled
	FROM ML.PREDICT(MODEL %s, (SELECT @rawContent AS content, '%s' AS task_type)) AS p`,
		EmbeddingModelName, taskTypeDocument)
	return spanner.Statement{
		SQL: sql,
		Params: map[string]any{
			"entId":          entID,
			"agentId":        agentID,
			"chunkId":        v.ChunkID,
			"rawContent":     v.RawContent,
			"modelVersion":   EmbeddingModelName,
			"validAt":        validAt,
			"invalidAt":      v.InvalidAt,
			"lexicalEnabled": lexMark,
		},
	}
}

// queryEmbeddingStmt embeds a search's query text and returns the resulting vector.
// One statement, one model invocation, no table scanned.
//
// IT IS A SEPARATE STATEMENT ON PURPOSE, and this is the whole content of
// fix-query-embedding-per-row. Its predecessor, semanticGenerateQueryStmt, put the
// model reference in the FROM clause of the search itself:
//
//	FROM AgentVectorContext AS c, ML.PREDICT(...) AS p
//
// which reads as an uncorrelated single-row cross join and is not planned as one.
// Spanner evaluates the model PER SCANNED ROW, so one search cost one embedding call
// per chunk in the caller's slice. Measured on live db0001 (2026-09-02): 1,518 rows
// scanned took 39.7s and 5,183 took 132s, linear at ~26ms per row, and PROFILE named
// it outright as "Name: ML.Predict, execution_method: Row".
//
// DO NOT FOLD THIS BACK INTO THE SEARCH. Reshaping was measured too: expressing the
// query vector as a single uncorrelated scalar subquery inside the search took 127s
// on the same workspace, because inside ORDER BY it is evaluated per row like
// anything else. There is no hint that forces materialization, so there is nothing to
// aim at. Any shape that leaves the model reference inside a statement that scans the
// slice is exposed to the same planning decision, and the planner's choice is not
// part of the contract. TestSearchStatementsNameNoModel enforces that.
//
// This statement costs one round trip, measured at 313ms server-side with 0 rows
// scanned, against the linear scan of model invocations it replaces.
//
// task_type is RETRIEVAL_QUERY: a search string is embedded as a query, a stored
// chunk as a document (asymmetric retrieval). Both are gateway-owned constants.
func queryEmbeddingStmt(queryText string) spanner.Statement {
	return spanner.Statement{
		SQL: fmt.Sprintf(`SELECT p.embeddings.values AS vec
			FROM ML.PREDICT(MODEL %s, (SELECT @queryText AS content, '%s' AS task_type)) AS p`,
			EmbeddingModelName, taskTypeQuery),
		Params: map[string]any{"queryText": queryText},
	}
}

// queryVector runs queryEmbeddingStmt and returns the embedded query.
//
// It runs on the CALLER'S read-only transaction rather than a single-use read, so a
// query that embeds its text still holds exactly one transaction. The embedding query
// therefore establishes the read timestamp, which is harmless: it scans no table, so
// there is no data whose snapshot could matter, and the ranking that follows observes
// the same timestamp as every other section.
func queryVector(ctx context.Context, txn *spanner.ReadOnlyTransaction, queryText string) ([]float32, error) {
	iter := txn.Query(ctx, queryEmbeddingStmt(queryText))
	defer iter.Stop()
	row, err := iter.Next()
	if errors.Is(err, iterator.Done) {
		// The model returned no row. An error rather than an empty vector, because an
		// empty vector would rank every chunk identically and return an arbitrary
		// top-k that looked like a real answer.
		return nil, fmt.Errorf("%w: the embedding model returned no vector", ErrNoQueryVector)
	}
	if err != nil {
		return nil, fmt.Errorf("embed query text: %w", err)
	}
	var vec []float32
	if err := row.Columns(&vec); err != nil {
		return nil, fmt.Errorf("scan query vector: %w", err)
	}
	if len(vec) == 0 {
		return nil, fmt.Errorf("%w: the embedding model returned an empty vector", ErrNoQueryVector)
	}
	return vec, nil
}
