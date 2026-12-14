package agentstore

import (
	"strings"
	"testing"
	"time"
)

// A caller that does not select hybrid mode gets the VECTOR statement it would have
// got before hybrid retrieval existed, byte for byte (add-hybrid-retrieval task 7.1).
//
// The property is asserted as INDEPENDENCE rather than against a pinned copy of the
// SQL. A golden string would be a second declaration of the same statement, and the
// thing worth guaranteeing is not "the text equals this literal I wrote down" but
// "nothing about the retrieval mode reaches the vector statement". Those differ: the
// second survives a legitimate edit to the vector channel, and the first would fail
// on it while still permitting mode to leak in via a path the golden did not cover.
//
// Mode is deliberately NOT a parameter of semanticStmtFor. Hybrid runs the lexical
// statement ALONGSIDE the vector one rather than altering it, so a mode that changed
// the vector statement would mean the two channels were no longer independent and
// fusion would be combining a channel with a variant of itself.
func TestVectorStatementIsIndependentOfMode(t *testing.T) {
	sc := newScopeSet("agent-1")
	emb := vec(8, 0.25)
	filters := []MetadataFilter{{Key: "source", Value: "crm", Op: MetaOpEqual}}
	asOfValid := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	qc := queryClamp{}

	base := &SemanticQuery{Embedding: emb, QueryText: "words", Limit: 7, Filters: filters, AsOfValid: asOfValid}

	want, err := semanticStmtFor(testEnt, sc, base, qc, false, emb)
	if err != nil {
		t.Fatalf("build vector statement: %v", err)
	}
	for _, mode := range []RetrievalMode{RetrievalVectorOnly, RetrievalHybrid} {
		q := *base
		q.Mode = mode
		got, err := semanticStmtFor(testEnt, sc, &q, qc, false, emb)
		if err != nil {
			t.Fatalf("build vector statement with mode %v: %v", mode, err)
		}
		if got.SQL != want.SQL {
			t.Errorf("mode %v changed the VECTOR statement's SQL; the channels must be "+
				"independent:\n want:\n%s\n got:\n%s", mode, want.SQL, got.SQL)
		}
		if len(got.Params) != len(want.Params) {
			t.Errorf("mode %v changed the vector statement's parameter set: %d vs %d",
				mode, len(got.Params), len(want.Params))
		}
		for k, v := range want.Params {
			if _, ok := got.Params[k]; !ok {
				t.Errorf("mode %v dropped bound parameter %q", mode, k)
				continue
			}
			// Embeddings are slices and not comparable with ==; their identity is not
			// what this test is about, so only the scalar bindings are compared.
			if k == "q" || k == "filters" || k == "agentId" {
				continue
			}
			if got.Params[k] != v {
				t.Errorf("mode %v changed bound parameter %q: %v vs %v", mode, k, got.Params[k], v)
			}
		}
	}
}

// The vector statement names nothing belonging to the lexical channel. A caller in
// the default mode must not pay for, or be affected by, a feature they did not
// select, and a stray reference would also make the statement fail outright on a
// region whose migration has not yet added the columns.
func TestVectorStatementNamesNoLexicalObject(t *testing.T) {
	sc := newScopeSet("agent-1")
	emb := vec(8, 0.25)
	// TWO literals, not three: fix-query-embedding-per-row deleted the
	// managed-embedding search, so a query-text request now builds the same statement
	// a supplied-vector request does.
	for name, sql := range map[string]string{
		"single": semanticQueryStmt(testEnt, sc, emb, 10, nil, time.Time{}, time.Time{}, false).SQL,
		"multi":  semanticQueryMultiStmt(testEnt, sc, emb, 10, time.Time{}, time.Time{}, false).SQL,
	} {
		for _, forbidden := range []string{"Lexical", "SEARCH(", "SCORE(", LexicalIndexName} {
			if strings.Contains(sql, forbidden) {
				t.Errorf("the %s VECTOR statement names %q, which belongs to the lexical channel:\n%s",
					name, forbidden, sql)
			}
		}
	}
}

// The ANN decision is untouched (task 7.3).
//
// The lexical channel exists BECAUSE search indexes support PARTITION BY and vector
// indexes do not, so the one thing that must not quietly follow from adding it is an
// approximate vector index. This asserts the negative directly, over BOTH DDL
// sources, and pins that the only index this change adds is a SEARCH index over the
// tokenized column rather than anything over the embedding.
func TestNoApproximateVectorIndexAnywhere(t *testing.T) {
	all := append(DataPlaneSchemaDDL(DefaultEmbeddingDimensions), LexicalIndexDDL()...)
	for _, s := range all {
		if strings.Contains(s, "VECTOR INDEX") {
			t.Errorf("a vector index is provisioned; semantic search is exact COSINE KNN by "+
				"design, and an ANN index would post-filter the tenant clamp over a global "+
				"candidate set:\n%s", s)
		}
	}

	// The search index is over the TOKENLIST column, not the embedding. An index over
	// Embedding would be the ANN decision reversed by accident.
	idx := LexicalIndexDDL()[0]
	if !strings.Contains(idx, "ON AgentVectorContext(LexicalTokens)") {
		t.Errorf("the search index is not over the tokenized column:\n%s", idx)
	}
	if strings.Contains(idx, "Embedding") {
		t.Errorf("the search index references the embedding column:\n%s", idx)
	}
	// Exactly one index is added by this change.
	var indexes int
	for _, s := range all {
		if strings.Contains(s, "CREATE SEARCH INDEX") || strings.Contains(s, "CREATE INDEX") {
			indexes++
		}
	}
	if indexes != 1 {
		t.Errorf("the data-plane DDL creates %d indexes, want exactly the one lexical search index", indexes)
	}
}
