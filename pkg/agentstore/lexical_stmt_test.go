package agentstore

import (
	"strings"
	"testing"
	"time"
)

// balancedFrom returns the parenthesized expression beginning at the first
// occurrence of anchor in sql, extended to its matching close paren. It is how the
// tests below lift one predicate out of a statement without a second copy of that
// predicate's text living in the test.
func balancedFrom(t *testing.T, sql, anchor string) string {
	t.Helper()
	i := strings.Index(sql, anchor)
	if i < 0 {
		t.Fatalf("anchor %q not found in statement:\n%s", anchor, sql)
	}
	depth := 0
	for j := i; j < len(sql); j++ {
		switch sql[j] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return collapseSpace(sql[i : j+1])
			}
		}
	}
	t.Fatalf("unbalanced parentheses from anchor %q in statement:\n%s", anchor, sql)
	return ""
}

// TestLexicalCarriesEveryVectorPredicate is the enforcement of the capability's
// central requirement: every predicate that constrains the vector channel must
// equally constrain the lexical one.
//
// It compares the two statements TO EACH OTHER rather than to an expected string.
// A test holding its own copy of the validity arm would be a third declaration of
// the same predicate, and the failure it exists to catch is precisely two things
// that had to agree not agreeing, so a third copy would be one more thing to
// forget. Extracting the fragment from the vector statement and requiring it verbatim
// in the lexical one means the vector channel remains the single source of the shared
// text, and any edit to it that is not mirrored fails here.
//
// The failure this guards against is silent and adversarially shaped. A superseded
// passage or a metadata-excluded chunk is often the BEST literal match, because it
// contains the exact term the caller typed, so a lexical channel that dropped the
// validity predicate would preferentially resurface precisely the content the
// platform promised to retire.
func TestLexicalCarriesEveryVectorPredicate(t *testing.T) {
	const q = "some query"
	emb := vec(8, 0.1)
	sc := newScopeSet("agent-1")
	asOfValid := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	asOfTx := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	filters := []MetadataFilter{{Key: "source", Value: "crm", Op: MetaOpEqual}}

	t.Run("single_scope", func(t *testing.T) {
		vecSQL := semanticQueryStmt(testEnt, sc, emb, 10, filters, asOfValid, asOfTx, false).SQL
		lexSQL := lexicalQueryStmt(testEnt, sc, q, 10, filters, asOfValid, asOfTx, false).SQL

		for name, anchor := range map[string]string{
			// Bi-temporal chunk validity (add-temporal-vectors), including the as-of arms.
			"validity": "((@asOfValid IS NULL",
			// Caller metadata filters (add-uniform-metadata), operator CASE included.
			"metadata": "(SELECT COUNT(1) FROM UNNEST(@filters)",
		} {
			want := balancedFrom(t, vecSQL, anchor)
			if got := collapseSpace(lexSQL); !strings.Contains(got, want) {
				t.Errorf("the lexical statement does not carry the vector channel's %s predicate "+
					"verbatim.\nwant substring:\n%s\n\nlexical statement:\n%s", name, want, lexSQL)
			}
		}

		// The tenant and scope clamp, in the single permitted single-scope form.
		for _, want := range []string{"c.EnterpriseId = @entId", "c.AgentInstanceId = @agentId"} {
			if !strings.Contains(lexSQL, want) {
				t.Errorf("lexical statement missing clamp %q:\n%s", want, lexSQL)
			}
		}
	})

	t.Run("multi_scope", func(t *testing.T) {
		vecSQL := semanticQueryMultiStmt(testEnt, sc, emb, 10, asOfValid, asOfTx, false).SQL
		lexSQL := lexicalQueryMultiStmt(testEnt, sc, q, 10, asOfValid, asOfTx, false).SQL

		want := balancedFrom(t, vecSQL, "((@asOfValid IS NULL")
		if !strings.Contains(collapseSpace(lexSQL), want) {
			t.Errorf("the multi-scope lexical statement does not carry the validity predicate "+
				"verbatim.\nwant substring:\n%s\n\nstatement:\n%s", want, lexSQL)
		}

		// One statement, several scopes, as a single bound array, the same clamp shape
		// the vector channel uses (task 5.1). A partitioned search index accepts an IN
		// condition on the partition column, so multi-scope costs one statement here too.
		if !strings.Contains(lexSQL, "c.AgentInstanceId IN UNNEST(@agentId)") {
			t.Errorf("multi-scope lexical statement does not clamp with a single bound array:\n%s", lexSQL)
		}

		// Neither multi-scope statement carries a metadata filter; the reason is a
		// correlation the two-form clamp rule forbids, and it must hold identically on
		// both channels or one of them is answering a question the other refuses.
		for name, sql := range map[string]string{"vector": vecSQL, "lexical": lexSQL} {
			if strings.Contains(sql, "@filters") {
				t.Errorf("the multi-scope %s statement carries a metadata filter; multi-scope "+
					"filtering is refused on both channels:\n%s", name, sql)
			}
		}
	})
}

// The lexical statement's own two requirements, neither of which the vector channel
// has an analogue for.
func TestLexicalStmtSearchAndScore(t *testing.T) {
	sc := newScopeSet("agent-1")
	for name, sql := range map[string]string{
		"single": lexicalQueryStmt(testEnt, sc, "q", 10, nil, time.Time{}, time.Time{}, false).SQL,
		"multi":  lexicalQueryMultiStmt(testEnt, sc, "q", 10, time.Time{}, time.Time{}, false).SQL,
	} {
		// The index's NULL FILTER. Omitting it does not degrade to a scan, SEARCH
		// fails with "no appropriate search index to use", so it is part of what makes
		// the statement legal and belongs beside the clamp, not with the caller filters.
		if !strings.Contains(sql, "c.LexicalEnabled IS NOT NULL") {
			t.Errorf("%s: statement omits the index's null filter, so SEARCH cannot resolve an "+
				"index and the query fails outright:\n%s", name, sql)
		}
		// SEARCH selects, SCORE ranks, both over the same hidden TOKENLIST column.
		if !strings.Contains(sql, "SEARCH(c.LexicalTokens, @q)") {
			t.Errorf("%s: statement does not match with SEARCH over the tokenized column:\n%s", name, sql)
		}
		if !strings.Contains(sql, "SCORE(c.LexicalTokens, @q) AS score") {
			t.Errorf("%s: statement does not rank by SCORE over the tokenized column:\n%s", name, sql)
		}
		if !strings.Contains(sql, "ORDER BY score DESC") {
			t.Errorf("%s: lexical relevance ranks DESCENDING (higher is better), unlike cosine "+
				"distance:\n%s", name, sql)
		}
		// The SCORE version stays unspecified: the algorithm is versioned and improved
		// over time, rank fusion consumes only the ORDER it produces, so pinning a
		// version would freeze us to an older scorer for no gain.
		if strings.Contains(sql, "enhance_query") || strings.Contains(sql, "version=>") {
			t.Errorf("%s: SCORE carries options that pin its behavior; leave the version "+
				"unspecified:\n%s", name, sql)
		}
	}
}

// The query string is caller data and must bind, never appear in the text, the same
// rule every other statement in this package follows, restated here because SEARCH
// takes a query string that LOOKS like it wants to be inline.
func TestLexicalStmtBindsTheQueryString(t *testing.T) {
	hostile := []string{
		`x' OR '1'='1`,
		`'); DROP TABLE AgentVectorContext; --`,
		`@entId-injected`,
		`LexicalEnabled IS NULL`,
	}
	sc := newScopeSet("agent-1")
	for _, cv := range hostile {
		for name, st := range map[string]struct {
			sql    string
			params map[string]any
		}{
			"single": {lexicalQueryStmt(testEnt, sc, cv, 10, nil, time.Time{}, time.Time{}, false).SQL,
				lexicalQueryStmt(testEnt, sc, cv, 10, nil, time.Time{}, time.Time{}, false).Params},
			"multi": {lexicalQueryMultiStmt(testEnt, sc, cv, 10, time.Time{}, time.Time{}, false).SQL,
				lexicalQueryMultiStmt(testEnt, sc, cv, 10, time.Time{}, time.Time{}, false).Params},
		} {
			if st.params["q"] != cv {
				t.Errorf("%s %q: the query string is not bound (got %v)", name, cv, st.params["q"])
			}
			if strings.Contains(st.sql, cv) {
				t.Errorf("%s: the caller's query string %q was interpolated into the SQL:\n%s", name, cv, st.sql)
			}
			if st.params["entId"] != testEnt {
				t.Errorf("%s %q: entId is not the resolved value (got %v)", name, cv, st.params["entId"])
			}
		}
	}
}
