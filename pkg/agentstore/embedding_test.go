package agentstore

import (
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
)

// TestEmbeddingStmtsAlwaysClamped is the security source of truth for
// embedding.go (see the EXEMPTION note in tenancy_guard_test.go). The managed-
// embedding statements are exempt from the static literal scan because the upsert
// binds the tenant keys as INSERT values (not a WHERE clamp) and both statements
// splice the model identifier from a constant. This test proves the equivalent
// guarantees dynamically over hostile inputs: the tenant/agent keys are always
// the bound @entId/@agentId, the model is always the Jennah-owned constant, the
// task_type is the gateway constant, and NO caller value is ever interpolated
// into the SQL text (every caller value binds as a parameter).
func TestEmbeddingStmtsAlwaysClamped(t *testing.T) {
	// Adversarial caller values: injection attempts, cross-tenant markers, and
	// strings SHAPED like SQL/template fragments (but never exactly equal to a
	// token the template legitimately contains — that would false-positive the
	// leak check below without indicating a real leak). None may appear literally
	// in the SQL; all must bind as parameters.
	hostile := []string{
		`z'); DROP TABLE AgentVectorContext; --`,
		`other-tenant-chunk`,
		`@entId-injected`,
		`') OR (1=1`,
		`RETRIEVAL_QUERY injected`, // keyword-shaped, must still be bound not inlined
		`EnterpriseId = 'attacker'`,
		`p.embeddings.values-x`,
	}

	t.Run("upsert", func(t *testing.T) {
		for _, cv := range hostile {
			v := VectorUpsert{ChunkID: cv, RawContent: cv, Generate: true}
			stmt := embeddingUpsertStmt(testEnt, testAgent, v, spanner.NullBool{})
			sql := stmt.SQL

			// Tenant/agent keys are bound to the resolved values (not caller data).
			if stmt.Params["entId"] != testEnt {
				t.Fatalf("upsert %q: entId param = %v, want %q", cv, stmt.Params["entId"], testEnt)
			}
			if stmt.Params["agentId"] != testAgent {
				t.Fatalf("upsert %q: agentId param = %v, want %q", cv, stmt.Params["agentId"], testAgent)
			}
			// The INSERT must write the tenant/agent key columns from the bound params.
			for _, want := range []string{"EnterpriseId", "AgentInstanceId", "@entId", "@agentId"} {
				if !strings.Contains(sql, want) {
					t.Fatalf("upsert %q: SQL missing %q:\n%s", cv, want, sql)
				}
			}
			// Model + task_type come from constants, never caller data.
			if !strings.Contains(sql, "MODEL "+EmbeddingModelName) {
				t.Fatalf("upsert %q: SQL does not reference MODEL %s:\n%s", cv, EmbeddingModelName, sql)
			}
			if !strings.Contains(sql, "'"+taskTypeDocument+"'") {
				t.Fatalf("upsert %q: SQL missing task_type %q", cv, taskTypeDocument)
			}
			// Caller values are bound, never interpolated.
			if stmt.Params["chunkId"] != cv || stmt.Params["rawContent"] != cv {
				t.Fatalf("upsert %q: caller values not bound (chunkId=%v rawContent=%v)", cv, stmt.Params["chunkId"], stmt.Params["rawContent"])
			}
			if strings.Contains(sql, cv) {
				t.Fatalf("upsert: caller value %q leaked into SQL text:\n%s", cv, sql)
			}
			// ModelVersion is stamped with the Jennah-owned constant.
			if stmt.Params["modelVersion"] != EmbeddingModelName {
				t.Fatalf("upsert %q: modelVersion = %v, want %q", cv, stmt.Params["modelVersion"], EmbeddingModelName)
			}
		}
	})

	// COST GUARD (add-vector-chunk-fidelity): the upsert reads the vector AND the
	// truncation statistics, and both MUST come from ONE ML.PREDICT invocation.
	// Referencing the model twice (e.g. reverting to a scalar subquery per field)
	// would silently double the embedding spend on every managed-embedding write —
	// a regression with no functional symptom, which is exactly why it needs a test.
	t.Run("upsert_invokes_the_model_once", func(t *testing.T) {
		stmt := embeddingUpsertStmt(testEnt, testAgent, VectorUpsert{ChunkID: "c1", RawContent: "hello", Generate: true}, spanner.NullBool{})
		if n := strings.Count(stmt.SQL, "ML.PREDICT"); n != 1 {
			t.Fatalf("upsert invokes ML.PREDICT %d times, want exactly 1 (each reference is a separate billed call):\n%s", n, stmt.SQL)
		}
		// Both projections must read from that single prediction's row alias.
		for _, want := range []string{"p.embeddings.values", "p.embeddings.statistics.truncated", "p.embeddings.statistics.token_count"} {
			if !strings.Contains(stmt.SQL, want) {
				t.Fatalf("upsert does not project %q from the single prediction:\n%s", want, stmt.SQL)
			}
		}
		// PENDING_COMMIT_TIMESTAMP() may not appear in a SELECT; CreatedAt is seeded
		// here and re-stamped by createdAtStampStmt. If this ever regresses to the
		// pending form the statement fails at execution, which the emulator cannot
		// catch (no ML.PREDICT), so assert the shape statically.
		if strings.Contains(stmt.SQL, "PENDING_COMMIT_TIMESTAMP") {
			t.Fatalf("upsert uses PENDING_COMMIT_TIMESTAMP() inside a SELECT, which Spanner rejects:\n%s", stmt.SQL)
		}
		if !strings.Contains(stmt.SQL, "CURRENT_TIMESTAMP()") {
			t.Fatalf("upsert does not seed CreatedAt, but the column is NOT NULL:\n%s", stmt.SQL)
		}
	})

	// The QUERY-EMBEDDING statement (fix-query-embedding-per-row), which replaced the
	// managed-embedding search.
	//
	// IT CARRIES NO TENANT CLAMP, AND THAT IS CORRECT. Its predecessor did, because it
	// ranked the caller's chunks in the same statement that embedded their text. This
	// one touches NO TABLE: it embeds a string and returns a vector. There is no row
	// for a clamp to select, so requiring one would be requiring a predicate over
	// nothing.
	//
	// What has to hold instead is that it reads no tenant data at all, which is
	// asserted directly below by requiring it to name no table. That is a stronger
	// property than a clamp, and it is the reason this statement is safe without one.
	t.Run("query_embedding", func(t *testing.T) {
		for _, cv := range hostile {
			stmt := queryEmbeddingStmt(cv)
			sql := stmt.SQL

			// The caller's text binds and never reaches the SQL.
			if stmt.Params["queryText"] != cv {
				t.Fatalf("query text %q is not bound (got %v)", cv, stmt.Params["queryText"])
			}
			if strings.Contains(sql, cv) {
				t.Fatalf("query text %q was interpolated into the SQL:\n%s", cv, sql)
			}
			// It reads no table. This is what makes the absent clamp correct rather
			// than missing: there is no tenant data in reach to clamp.
			for _, table := range []string{
				"AgentVectorContext", "AgentVectorMeta", "AgentInstances",
				"AgentExecutionLogs", "GraphNodes", "GraphEdges", "Enterprises",
			} {
				if strings.Contains(sql, table) {
					t.Fatalf("the query-embedding statement names table %s; it must read no tenant data:\n%s", table, sql)
				}
			}
			// The model is the Jennah-owned constant and the task type is the query
			// one, never the document one (asymmetric retrieval).
			if !strings.Contains(sql, "MODEL "+EmbeddingModelName) {
				t.Fatalf("query embedding does not invoke the platform's model:\n%s", sql)
			}
			if !strings.Contains(sql, taskTypeQuery) {
				t.Fatalf("query embedding does not pass task_type %s:\n%s", taskTypeQuery, sql)
			}
			if strings.Contains(sql, taskTypeDocument) {
				t.Fatalf("query embedding passes the DOCUMENT task type; a search string is embedded as a query:\n%s", sql)
			}
			// One model invocation. The whole point of the statement.
			if n := strings.Count(sql, "ML.PREDICT"); n != 1 {
				t.Fatalf("query embedding invokes ML.PREDICT %d times, want 1:\n%s", n, sql)
			}
			// It binds exactly the query text and nothing else.
			if n := len(stmt.Params); n != 1 {
				t.Fatalf("query embedding binds %d parameters, want exactly the query text: %v", n, stmt.Params)
			}
		}
	})

	// THE REGRESSION THIS CHANGE EXISTS TO PREVENT (fix-query-embedding-per-row task
	// 3.1): no SEARCH statement may reference the embedding model.
	//
	// A statement that scans the caller's slice and names the model is exposed to
	// per-row evaluation of that model, whatever plan it happens to get today.
	// Measured on live db0001: 1,518 rows scanned took 39.7s and 5,183 took 132s,
	// linear at ~26ms per row, with PROFILE reporting execution_method: Row. Reshaping
	// it as a single uncorrelated scalar subquery measured 127s, so there is no safe
	// way to write it either.
	//
	// This is deliberately a STRUCTURAL assertion and not a latency one. A latency
	// test would need a large workspace, real model calls, and a threshold that turns
	// into a flake on a slow day. The absence of the model reference is what the fix
	// consists of, it is checkable offline, and a statement that cannot name the model
	// cannot be planned per row.
	t.Run("no_search_statement_names_the_model", func(t *testing.T) {
		sc := newScopeSet(testAgent)
		for name, sql := range map[string]string{
			"semanticQueryStmt":      semanticQueryStmt(testEnt, sc, vec(8, 0.1), 10, nil, time.Time{}, time.Time{}, false).SQL,
			"semanticQueryMultiStmt": semanticQueryMultiStmt(testEnt, sc, vec(8, 0.1), 10, time.Time{}, time.Time{}, false).SQL,
			"lexicalQueryStmt":       lexicalQueryStmt(testEnt, sc, "q", 10, nil, time.Time{}, time.Time{}, false).SQL,
			"lexicalQueryMultiStmt":  lexicalQueryMultiStmt(testEnt, sc, "q", 10, time.Time{}, time.Time{}, false).SQL,
		} {
			for _, forbidden := range []string{"ML.PREDICT", EmbeddingModelName} {
				if strings.Contains(sql, forbidden) {
					t.Errorf("%s names %q. A search statement that references the embedding "+
						"model is evaluated per scanned row (measured: ~26ms x rows). Resolve "+
						"the query vector in queryEmbeddingStmt and bind it instead.:\n%s",
						name, forbidden, sql)
				}
			}
		}
	})

	// The WRITE statements still reference the model inline, so this change cannot be
	// misread as "remove ML.PREDICT from everything" (task 3.3). There the model sits
	// in an INSERT..SELECT that scans no table, so it is invoked once per row written,
	// which is both correct and what add-vector-chunk-fidelity decision 1 established.
	t.Run("write_statements_still_embed_inline", func(t *testing.T) {
		for name, sql := range map[string]string{
			"embeddingUpsertStmt": embeddingUpsertStmt(testEnt, testAgent,
				VectorUpsert{ChunkID: "c1", RawContent: "x", Generate: true}, spanner.NullBool{}).SQL,
			"embeddingInsertStmt": embeddingInsertStmt(testEnt, testAgent,
				VectorUpsert{ChunkID: "c1", RawContent: "x", Generate: true}, time.Time{}, spanner.NullBool{}).SQL,
		} {
			if !strings.Contains(sql, "ML.PREDICT") {
				t.Errorf("%s no longer embeds inline; a chunk and its embedding must be written "+
					"in one statement:\n%s", name, sql)
			}
			if n := strings.Count(sql, "ML.PREDICT"); n != 1 {
				t.Errorf("%s invokes ML.PREDICT %d times, want 1 (each reference is a separate "+
					"billed call):\n%s", name, n, sql)
			}
		}
	})
}
