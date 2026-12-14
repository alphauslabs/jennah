package agentstore

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// The semantic query must read the shared AgentVectorContext table, clamp both
// tenant and agent in the WHERE, and pass every caller value (query vector, agent,
// limit) as a bound parameter — never interpolated into SQL text. The (Enterprise,
// Agent) clamp is the sole tenant boundary, so it is security-critical.
func TestSemanticQueryStmt_ClampAndBinding(t *testing.T) {
	stmt := semanticQueryStmt("ent-1", newScopeSet("agent-1"), []float32{0.1, 0.2}, 5, nil, time.Time{}, time.Time{}, false)

	if !strings.Contains(stmt.SQL, "FROM AgentVectorContext") {
		t.Errorf("query does not read AgentVectorContext: %q", stmt.SQL)
	}
	// The chunk table is aliased (c) since add-vector-chunk-fidelity, so the clamp
	// reads `c.EnterpriseId = @entId ...`. Match on the clamp regexps the tenancy
	// guard itself uses rather than a literal substring, so an alias change cannot
	// make this assertion silently vacuous.
	if em := entClampRe.FindStringSubmatch(stmt.SQL); em == nil || stmt.Params[em[1]] != "ent-1" {
		t.Errorf("query missing bound EnterpriseId clamp: %q", stmt.SQL)
	}
	if am := agentClampRe.FindStringSubmatch(stmt.SQL); am == nil || stmt.Params[am[1]] != "agent-1" {
		t.Errorf("query missing bound AgentInstanceId clamp: %q", stmt.SQL)
	}
	// Caller values are bound, and must not appear literally in the SQL.
	for _, p := range []string{"q", "entId", "agentId", "lim", "filters"} {
		if _, ok := stmt.Params[p]; !ok {
			t.Errorf("missing bound param %q", p)
		}
	}
	if strings.Contains(stmt.SQL, "ent-1") || strings.Contains(stmt.SQL, "agent-1") {
		t.Errorf("caller identity interpolated into SQL text: %q", stmt.SQL)
	}
}

// Metadata filters must never reach the SQL TEXT (add-vector-chunk-fidelity). The
// whole filter list travels as one bound ARRAY<STRUCT<Key,Value>> parameter, which
// is what keeps the semantic statement a fixed literal for any filter count — and
// therefore keeps it inside the STATIC tenancy guard instead of needing an
// exemption. This asserts the property that decision rests on: for zero, one, and
// cap-many filters the SQL is byte-identical, and no key or value appears in it.
func TestSemanticFilters_NeverEnterSQLText(t *testing.T) {
	hostile := []MetadataFilter{
		{Key: "src", Value: `x'); DROP TABLE AgentVectorMeta; --`},
		{Key: "kind", Value: `') OR (1=1`},
		{Key: "a.b-c_d", Value: `EnterpriseId = 'attacker'`},
		{Key: "tenant", Value: `other-tenant`},
	}

	base := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, time.Time{}, false).SQL
	for n := 0; n <= len(hostile); n++ {
		stmt := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, hostile[:n], time.Time{}, time.Time{}, false)

		// A fixed template: the SQL cannot vary with the filter count, or it would
		// no longer be a literal and would fall out of the static guard.
		if stmt.SQL != base {
			t.Fatalf("SQL changed with %d filter(s); the statement must be a fixed template:\n%s", n, stmt.SQL)
		}
		// Filters are bound as one array parameter of exactly the right length.
		fp, ok := stmt.Params["filters"].([]metaFilterParam)
		if !ok {
			t.Fatalf("%d filter(s): filters param is %T, want []metaFilterParam", n, stmt.Params["filters"])
		}
		if len(fp) != n {
			t.Fatalf("%d filter(s): bound %d rows", n, len(fp))
		}
		// Non-nil even at zero, because ARRAY_LENGTH(NULL) is NULL and would make
		// the predicate NULL — dropping every row instead of matching all of them.
		if fp == nil {
			t.Fatal("filters param is nil; ARRAY_LENGTH(NULL) would drop every row")
		}
		for _, f := range hostile[:n] {
			if strings.Contains(stmt.SQL, f.Key) || strings.Contains(stmt.SQL, f.Value) {
				t.Fatalf("filter %q=%q leaked into SQL text:\n%s", f.Key, f.Value, stmt.SQL)
			}
		}
	}

	// There is no separate managed-embedding search to check any more
	// (fix-query-embedding-per-row): a query-text request resolves its vector first
	// and then builds THIS statement, so the property above covers both paths.
}

// The filter predicate must sit in the WHERE, ahead of ORDER BY / LIMIT. If it ever
// moved after them it would become a post-filter over an already-limited set, which
// is precisely what the spec forbids — and the failure would be invisible except as
// mysteriously short result sets.
func TestSemanticFilters_ApplyBeforeRanking(t *testing.T) {
	sql := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, time.Time{}, false).SQL
	whereIdx := strings.Index(sql, "WHERE")
	filterIdx := strings.Index(sql, "UNNEST(@filters)")
	orderIdx := strings.Index(sql, "ORDER BY")
	limitIdx := strings.Index(sql, "LIMIT")
	if whereIdx < 0 || filterIdx < 0 || orderIdx < 0 || limitIdx < 0 {
		t.Fatalf("statement is missing an expected clause:\n%s", sql)
	}
	if !(whereIdx < filterIdx && filterIdx < orderIdx && orderIdx < limitIdx) {
		t.Fatalf("filter predicate is not inside the WHERE ahead of ORDER BY/LIMIT (where=%d filter=%d order=%d limit=%d):\n%s",
			whereIdx, filterIdx, orderIdx, limitIdx, sql)
	}
	// It must also be conjoined to the clamp, not OR-ed with it.
	if !strings.Contains(sql, "AND (SELECT COUNT(1) FROM UNNEST(@filters)") {
		t.Fatalf("filter predicate is not AND-ed onto the clamp:\n%s", sql)
	}
}

// filterCaseArms extracts the operator CASE from a semantic statement — from
// `CASE f.Op` through its matching `END` — so a test can assert on the comparator
// arms without matching the whole statement.
func filterCaseArms(t *testing.T, sql string) string {
	t.Helper()
	start := strings.Index(sql, "CASE f.Op")
	if start < 0 {
		t.Fatalf("statement has no operator CASE:\n%s", sql)
	}
	end := strings.Index(sql[start:], "END")
	if end < 0 {
		t.Fatalf("operator CASE is unterminated:\n%s", sql)
	}
	return sql[start : start+end]
}

// Operators must not change the statement's SHAPE — only which comparison the one
// EXISTS subquery performs (add-metadata-filter-operators). That is what lets the
// SQL stay a plain literal and therefore stay inside the STATIC tenancy guard
// rather than needing a graphquery.go-style exemption. This asserts the property
// that decision rests on: for every operator, and for a mix of them, the SQL is
// byte-identical to the equality-only statement, and the operator travels as bound
// data rather than as text.
func TestSemanticFilters_OperatorMixKeepsFixedTemplate(t *testing.T) {
	base := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, time.Time{}, false).SQL

	// Each operator alone, then all of them together.
	var mixed []MetadataFilter
	for _, op := range metadataOpTokens {
		f := MetadataFilter{Key: "date", Value: "2026-07-01", Op: op}
		mixed = append(mixed, f)

		if got := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, []MetadataFilter{f}, time.Time{}, time.Time{}, false).SQL; got != base {
			t.Fatalf("operator %v changed the SQL; the statement must be a fixed template:\n%s", op, got)
		}
	}

	stmt := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, mixed, time.Time{}, time.Time{}, false)
	if stmt.SQL != base {
		t.Fatalf("a mix of %d operators changed the SQL:\n%s", len(mixed), stmt.SQL)
	}

	// The operator arrives as bound data on every row, alongside key and value.
	fp, ok := stmt.Params["filters"].([]metaFilterParam)
	if !ok {
		t.Fatalf("filters param is %T, want []metaFilterParam", stmt.Params["filters"])
	}
	if len(fp) != len(mixed) {
		t.Fatalf("bound %d filter rows, want %d", len(fp), len(mixed))
	}
	for i, row := range fp {
		want := mixed[i].Op.token()
		if row.Op != want {
			t.Errorf("filter %d bound Op %q, want %q", i, row.Op, want)
		}
		if row.Op == "" {
			t.Errorf("filter %d bound an empty operator token; it would match no CASE arm", i)
		}
	}
}

// Every operator the store declares MUST have a matching arm in the statements'
// CASE. The predicate has no ELSE, so an operator added to metadataOpTokens without
// its arm silently matches NOTHING — its filter excludes every chunk. That is the
// deliberate fail-CLOSED direction (an ELSE would fail open, answering a comparison
// with an equality), but it is still a bug, and this is what catches it at build
// time rather than as a mysteriously empty result set in production.
func TestMetadataOpTokensAreHandled(t *testing.T) {
	stmts := map[string]string{
		"semanticQueryStmt": semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, time.Time{}, false).SQL,
	}

	for _, op := range metadataOpTokens {
		tok := op.token()
		if tok == "" {
			t.Errorf("operator %v maps to an empty token", op)
			continue
		}
		for name, sql := range stmts {
			if arm := "WHEN '" + tok + "'"; !strings.Contains(filterCaseArms(t, sql), arm) {
				t.Errorf("%s has no %q arm for operator %v", name, arm, op)
			}
		}
	}

	// Fail closed: an operator outside the declared set has no token, so it matches
	// no arm. If this ever returns a real token, an unimplemented operator would be
	// silently answered as something else.
	if tok := MetadataOp(200).token(); tok != "" {
		t.Errorf("unknown operator mapped to token %q, want empty", tok)
	}

	// No ELSE arm, in either statement — that is what makes the above fail closed.
	for name, sql := range stmts {
		if strings.Contains(filterCaseArms(t, sql), "ELSE") {
			t.Errorf("%s's operator CASE has an ELSE arm; an unknown operator would silently degrade rather than match nothing", name)
		}
	}
}

// The metadata predicate no longer has a second copy inside the vector channel to
// disagree with: fix-query-embedding-per-row deleted the managed-embedding search,
// so a query-text request builds the same statement a supplied-vector request does.
//
// The concern this test guarded has NOT gone away, it MOVED. The predicate now has to
// agree between the VECTOR and LEXICAL channels, which is exactly what
// TestLexicalCarriesEveryVectorPredicate asserts, and it does so by extracting the
// fragment from the vector statement rather than holding its own copy. Deleting this
// test rather than leaving it comparing a statement to itself keeps the coverage
// honest about what it checks.

// No semantic search may reach execution without BOTH the tenant/agent clamp and
// the currently-held predicate (add-temporal-vectors). The two are checked together
// on purpose: they are emitted from the same place for the same reason, and the
// failure they prevent is the same shape: a caller obtaining rows the platform
// undertook not to return. Every combination of caller-supplied search values,
// filters, and limits is exercised, because the predicate must be a property of the
// BUILDER and not of any particular input.
func TestSemanticSearch_ValidityPredicateAlwaysEmitted(t *testing.T) {
	filters := []MetadataFilter{
		{Key: "session", Value: "s-991", Op: MetaOpEqual},
		{Key: `k' OR '1'='1`, Value: "v", Op: MetaOpGreater},
	}
	for _, tc := range []struct {
		name string
		stmt spanner.Statement
	}{
		{"byov", semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, time.Time{}, false)},
		{"byov+filters", semanticQueryStmt(testEnt, testScope, []float32{0.1}, 1, filters, time.Time{}, time.Time{}, false)},
	} {
		// The clamp, exactly as every other data-plane statement is held to it.
		if em := entClampRe.FindStringSubmatch(tc.stmt.SQL); em == nil || tc.stmt.Params[em[1]] != testEnt {
			t.Fatalf("%s: EnterpriseId clamp lost or unbound:\n%s", tc.name, tc.stmt.SQL)
		}
		if am := agentClampRe.FindStringSubmatch(tc.stmt.SQL); am == nil || tc.stmt.Params[am[1]] != testAgent {
			t.Fatalf("%s: AgentInstanceId clamp lost or unbound:\n%s", tc.name, tc.stmt.SQL)
		}
		// The validity predicate, in the same WHERE, AND-ed on. An OR would let a
		// superseded chunk back into the ranked set rather than exclude it.
		//
		// The default arm also carries NOT @superseded (add-superseded-memory-context):
		// the history arm is a third branch of this same OR, and without the guard a
		// request that set the selector would match this arm too and get current and
		// retired chunks in one ranking.
		if !strings.Contains(tc.stmt.SQL, "AND ((@asOfValid IS NULL AND NOT @superseded AND c.InvalidAt IS NULL AND c.ExpiredAt IS NULL)") {
			t.Fatalf("%s: validity predicate missing or not AND-ed onto the clamp:\n%s", tc.name, tc.stmt.SQL)
		}
		// The DEFAULT arm must test the two ENDS only. Reading ValidAt there would
		// exclude every chunk written before this change (all NULL validity), which
		// is exactly how the default stops being the no-op it is required to be.
		if strings.Contains(defaultValidityArm(t, tc.stmt.SQL), "c.ValidAt") {
			t.Fatalf("%s: default arm reads ValidAt; a null-validity chunk would stop being returned:\n%s", tc.name, tc.stmt.SQL)
		}
	}
}

// defaultValidityArm isolates the currently-held arm of the validity predicate so a
// test can assert what it does NOT mention. Kept deliberately literal: it matches
// the clause the builders emit, so a rewrite that changes the clause's shape fails
// here loudly rather than silently passing a check that no longer looks at anything.
func defaultValidityArm(t *testing.T, sql string) string {
	t.Helper()
	const start = "(@asOfValid IS NULL"
	i := strings.Index(sql, start)
	if i < 0 {
		t.Fatalf("no default validity arm in:\n%s", sql)
	}
	rest := sql[i:]
	if j := strings.Index(rest, "\n"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// Time travel must not change the STATEMENT, only the bound data, exactly as the
// pagination cursor does. That is what keeps one semantic statement (per path)
// inside the static tenancy guard instead of two assembled variants that could
// drift apart, and it is why the as-of bounds cannot leak into SQL text.
func TestSemanticSearch_TemporalBoundsAreBoundNotAssembled(t *testing.T) {
	valid := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	tx := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)

	for _, tc := range []struct{ name, base, travelled string }{
		{
			"byov",
			semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, time.Time{}, false).SQL,
			semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, valid, tx, false).SQL,
		},
	} {
		if tc.base != tc.travelled {
			t.Fatalf("%s: SQL varies with the temporal bounds; it must be a fixed template:\n%s", tc.name, tc.travelled)
		}
		for _, ts := range []time.Time{valid, tx} {
			for _, form := range []string{ts.Format(time.RFC3339), ts.Format("2006-01-02")} {
				if strings.Contains(tc.travelled, form) {
					t.Fatalf("%s: temporal bound %q reached SQL text:\n%s", tc.name, form, tc.travelled)
				}
			}
		}
	}

	// The bounds bind as nullable parameters, and a zero instant binds as NULL,
	// which is what selects the default arm.
	stmt := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, valid, tx, false)
	if got, ok := stmt.Params["asOfValid"].(spanner.NullTime); !ok || !got.Valid || !got.Time.Equal(valid) {
		t.Errorf("asOfValid bound as %v, want %v", stmt.Params["asOfValid"], valid)
	}
	if got, ok := stmt.Params["asOfTx"].(spanner.NullTime); !ok || !got.Valid || !got.Time.Equal(tx) {
		t.Errorf("asOfTx bound as %v, want %v", stmt.Params["asOfTx"], tx)
	}
	plain := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, time.Time{}, false)
	if got := plain.Params["asOfValid"].(spanner.NullTime); got.Valid {
		t.Errorf("a zero asOfValid bound as %v, want NULL so the default arm is selected", got)
	}
}

// Transaction-time without valid-time is inert by construction: the predicate nests
// @asOfTx inside the as-of arm, and the binding refuses to carry a value that arm
// would never reach. The graph section resolves the same rule the same way, and the
// two must not diverge, since they share one vocabulary.
func TestSemanticSearch_AsOfTxRequiresAsOfValid(t *testing.T) {
	tx := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	stmt := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, tx, false)
	if got := stmt.Params["asOfTx"].(spanner.NullTime); got.Valid {
		t.Errorf("asOfTx bound as %v without asOfValid; it must bind NULL rather than a value the predicate ignores", got)
	}
	// And it is nested, not a sibling conjunct: a sibling would filter the DEFAULT
	// arm too, silently narrowing an ordinary search that supplied no valid-time.
	arm := defaultValidityArm(t, stmt.SQL)
	if strings.Contains(arm, "asOfTx") {
		t.Errorf("asOfTx appears in the default arm; it must apply only under asOfValid:\n%s", arm)
	}
}

// TestSemanticValidityPredicatesMatch and its validityClause helper were DELETED by
// fix-query-embedding-per-row, along with the statement they compared against.
//
// They asserted that the bring-your-own-vector and managed-embedding searches applied
// validity identically. There is no managed-embedding search any more: a query-text
// request resolves its vector first and then builds the same statement a
// supplied-vector request does, so there is nothing left in the vector channel for
// validity to disagree with.
//
// The concern MOVED rather than disappearing. Validity now has to agree between the
// VECTOR and LEXICAL channels, which TestLexicalCarriesEveryVectorPredicate asserts
// by extracting the fragment from the vector statement rather than keeping its own
// copy. Recorded here rather than silently dropped, because a deleted test is worth
// a sentence saying where its guarantee went.

// A page token is the first caller-supplied value ever to influence these
// statements' WHERE clauses beyond a limit (add-inspect-pagination), so it must
// bind as a parameter and never reach the SQL text — and the clamps must survive
// alongside it, since a predicate that REPLACED them would be a tenant escape
// rather than a paging bug.
func TestInspectPagination_CursorIsBoundAndClampsSurvive(t *testing.T) {
	hostile := &pageCursor{
		TS: time.Unix(1_700_000_000, 0).UTC(),
		ID: `x' OR '1'='1`,
	}

	for name, mk := range map[string]func(cur *pageCursor) spanner.Statement{
		"vectors": func(c *pageCursor) spanner.Statement {
			return inspectVectorsStmt(testEnt, testScope, 10, c)
		},
		"nodes": func(c *pageCursor) spanner.Statement {
			return inspectNodesStmt(testEnt, testScope, 10, c)
		},
		"edges": func(c *pageCursor) spanner.Statement {
			return inspectEdgesStmt(testEnt, testScope, 10, c)
		},
		"log": func(c *pageCursor) spanner.Statement {
			return logQueryStmt(testEnt, testScope, 10, time.Time{}, nil, c)
		},
	} {
		first, paged := mk(nil), mk(hostile)

		// Same fixed template with and without a cursor — the predicate is always
		// present and switched by bound data, never assembled.
		if first.SQL != paged.SQL {
			t.Fatalf("%s: SQL varies with the cursor; it must be a fixed template:\n%s", name, paged.SQL)
		}
		if strings.Contains(paged.SQL, hostile.ID) {
			t.Fatalf("%s: cursor id leaked into SQL text:\n%s", name, paged.SQL)
		}
		// Both clamps still bound, cursor present or not.
		for _, st := range []spanner.Statement{first, paged} {
			if em := entClampRe.FindStringSubmatch(st.SQL); em == nil || st.Params[em[1]] != testEnt {
				t.Fatalf("%s: EnterpriseId clamp lost or unbound:\n%s", name, st.SQL)
			}
			if am := agentClampRe.FindStringSubmatch(st.SQL); am == nil || st.Params[am[1]] != testAgent {
				t.Fatalf("%s: AgentInstanceId clamp lost or unbound:\n%s", name, st.SQL)
			}
		}
		// The cursor is AND-ed onto the clamp, never OR-ed with it — an OR here would
		// let a token widen the slice instead of narrowing within it.
		if !strings.Contains(paged.SQL, "AND (NOT @hasCursor") {
			t.Fatalf("%s: cursor predicate is not AND-ed onto the clamp:\n%s", name, paged.SQL)
		}
		if paged.Params["hasCursor"] != true || paged.Params["afterId"] != hostile.ID {
			t.Fatalf("%s: cursor not bound: %+v", name, paged.Params)
		}
		if first.Params["hasCursor"] != false {
			t.Fatalf("%s: first page should bind hasCursor=false, got %v", name, first.Params["hasCursor"])
		}
	}
}

// Every paginated listing must order by a TOTAL key — a timestamp alone is not
// one, because rows sharing it have an arbitrary relative order and a keyset walk
// can then skip a tied row or return it twice. Each ORDER BY therefore ends with
// the row id, which is the last component of its table's primary key.
//
// The log listing did NOT have a tiebreaker before add-inspect-pagination; this is
// what keeps it from regressing.
func TestInspectPagination_OrderingIsTotal(t *testing.T) {
	for name, want := range map[string]string{
		"ORDER BY CreatedAt DESC, ChunkId": inspectVectorsStmt(testEnt, testScope, 10, nil).SQL,
		"ORDER BY UpdatedAt DESC, NodeId":  inspectNodesStmt(testEnt, testScope, 10, nil).SQL,
		"ORDER BY UpdatedAt DESC, EdgeId":  inspectEdgesStmt(testEnt, testScope, 10, nil).SQL,
		"ORDER BY Timestamp DESC, StepId":  logQueryStmt(testEnt, testScope, 10, time.Time{}, nil, nil).SQL,
	} {
		if !strings.Contains(want, name) {
			t.Errorf("listing is not ordered by a total key; want %q in:\n%s", name, want)
		}
	}
}

// The edge listing projects the valid-time window (fix-inspect-edge-validity).
// Without it every inspected edge reads as current, superseded ones included,
// and no client can recover the distinction because the response never held it.
// Checked in the projection only, so a predicate mentioning the columns cannot
// satisfy it.
func TestInspectEdgesStmt_ProjectsValidity(t *testing.T) {
	sql := inspectEdgesStmt(testEnt, testScope, 10, nil).SQL
	projection, _, ok := strings.Cut(sql, "FROM GraphEdges")
	if !ok {
		t.Fatalf("edge listing does not read GraphEdges:\n%s", sql)
	}
	// Compared as whole column names: "ValidAt" is a substring of "InvalidAt".
	cols := map[string]bool{}
	for _, c := range strings.Split(strings.TrimPrefix(strings.TrimSpace(projection), "SELECT"), ",") {
		cols[strings.TrimSpace(c)] = true
	}
	for _, col := range []string{"ValidAt", "InvalidAt"} {
		if !cols[col] {
			t.Errorf("edge listing does not project %s:\n%s", col, sql)
		}
	}
}

// The token round-trips exactly. Nanosecond fidelity matters more than it looks:
// the cursor's timestamp is compared for EQUALITY against a stored TIMESTAMP to
// resume within a tied group, so an encoding that rounded would skip precisely the
// rows the cursor exists to resume from.
func TestPageCursor_RoundTrip(t *testing.T) {
	for _, tc := range []pageCursor{
		{TS: time.Unix(1_700_000_000, 123456789).UTC(), ID: "chunk-1"},
		{TS: time.Unix(0, 0).UTC(), ID: ""},
		{TS: time.Unix(1_700_000_000, 0).UTC(), ID: "id with spaces/and+slashes=and-nul-adjacent"},
	} {
		got, err := decodePageCursor(encodePageCursor(tc.TS, tc.ID))
		if err != nil {
			t.Fatalf("round-trip %+v: %v", tc, err)
		}
		if !got.TS.Equal(tc.TS) || got.ID != tc.ID {
			t.Fatalf("round-trip changed the cursor: got %+v want %+v", got, tc)
		}
	}
}

// A token the store cannot read is REFUSED. Falling back to the first page would
// hand a caller walking to exhaustion a partial enumeration that looks complete —
// the exact failure pagination exists to remove, reintroduced via the error path.
func TestPageCursor_MalformedIsRefused(t *testing.T) {
	for _, bad := range []string{
		"!!!not base64!!!",
		base64.RawURLEncoding.EncodeToString([]byte("no-separator")),
		base64.RawURLEncoding.EncodeToString([]byte("notanumber\x00id")),
		base64.RawURLEncoding.EncodeToString([]byte("")),
	} {
		if _, err := decodePageCursor(bad); !errors.Is(err, ErrInvalidPageToken) {
			t.Errorf("token %q: got %v, want ErrInvalidPageToken", bad, err)
		}
	}

	// Empty means "first page", which is not an error.
	c, err := optionalPageCursor("")
	if err != nil || c != nil {
		t.Fatalf("empty token should mean first page, got (%v, %v)", c, err)
	}
}

// The two managed-embedding follow-up statements (add-vector-chunk-fidelity) are
// plain string literals living here rather than in embedding.go precisely so the
// STATIC tenancy guard covers their clamps. What the static scan cannot check is
// that the caller-controlled CHUNK ID LIST binds as a parameter instead of being
// spliced into an IN (...) list, so that is what this asserts — over ids shaped
// like injection attempts.
func TestTruncationFollowUpStmts_BindChunkIDs(t *testing.T) {
	hostile := []string{
		`c1'); DROP TABLE AgentVectorContext; --`,
		`') OR (1=1`,
		`other-tenant-chunk`,
	}

	for _, build := range []struct {
		name string
		fn   func(string, ScopeSet, []string) spanner.Statement
	}{
		{"createdAtStamp", createdAtStampStmt},
		{"truncatedChunks", truncatedChunksStmt},
	} {
		stmt := build.fn(testEnt, testScope, hostile)

		if !strings.Contains(stmt.SQL, "EnterpriseId = @entId AND AgentInstanceId = @agentId") {
			t.Errorf("%s: missing tenant+agent clamp: %q", build.name, stmt.SQL)
		}
		if !strings.Contains(stmt.SQL, "ChunkId IN UNNEST(@chunkIds)") {
			t.Errorf("%s: chunk ids are not bound via UNNEST: %q", build.name, stmt.SQL)
		}
		ids, ok := stmt.Params["chunkIds"].([]string)
		if !ok || len(ids) != len(hostile) {
			t.Fatalf("%s: chunkIds not bound as the full id slice (got %v)", build.name, stmt.Params["chunkIds"])
		}
		for _, cv := range hostile {
			if strings.Contains(stmt.SQL, cv) {
				t.Fatalf("%s: chunk id %q leaked into SQL text:\n%s", build.name, cv, stmt.SQL)
			}
		}
		if stmt.Params["entId"] != testEnt || stmt.Params["agentId"] != testAgent {
			t.Errorf("%s: clamp params not bound to the resolved tenant/agent", build.name)
		}
	}
}

// The re-stamp must write the real commit timestamp and the read-back must select
// only the truncated rows — if it ever selected every chunk in the commit, the
// receipt would name untruncated chunks as truncated.
func TestTruncationFollowUpStmts_Semantics(t *testing.T) {
	stamp := createdAtStampStmt(testEnt, testScope, []string{"c1"})
	if !strings.Contains(stamp.SQL, "SET CreatedAt = PENDING_COMMIT_TIMESTAMP()") {
		t.Errorf("re-stamp does not set the commit timestamp: %q", stamp.SQL)
	}
	read := truncatedChunksStmt(testEnt, testScope, []string{"c1"})
	if !strings.Contains(read.SQL, "Truncated = TRUE") {
		t.Errorf("read-back does not filter to truncated chunks only: %q", read.SQL)
	}
}

// The assign-once partition (fix-edge-assertion-start): an edge id the
// in-transaction read found keeps the assertion start it already has, and an id it
// did not find is stamped with this commit's timestamp. This is the whole rule the
// write path applies, and it needs no Spanner — the emulator/dp-smoke cases prove
// the read supplies the right map, this proves what is done with it.
func TestEdgeAssertionStart_PartitionsExistingFromNew(t *testing.T) {
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	existing := map[string]time.Time{"edge-old": first}

	if got := assertionStart(existing, "edge-old"); got != any(first) {
		t.Errorf("existing edge got CreatedAt %v, want its original assertion start %v", got, first)
	}
	if got := assertionStart(existing, "edge-new"); got != any(spanner.CommitTimestamp) {
		t.Errorf("new edge got CreatedAt %v, want the commit timestamp sentinel", got)
	}
	// A commit whose edges are all new reads nothing back, so the map is nil — every
	// id must still be stamped rather than getting a zero time.
	if got := assertionStart(nil, "edge-new"); got != any(spanner.CommitTimestamp) {
		t.Errorf("nil map: got CreatedAt %v, want the commit timestamp sentinel", got)
	}
}

// commitEdgeIDs feeds the batched read, and its empty result is what makes the
// read skippable: a commit with no edges must produce no ids at all, so no
// statement is issued for it.
func TestCommitEdgeIDs_EmptyForEdgelessCommit(t *testing.T) {
	if ids := commitEdgeIDs(nil); len(ids) != 0 {
		t.Errorf("edgeless commit produced ids %v; the read must be skipped entirely", ids)
	}
	got := commitEdgeIDs([]GraphEdgeWrite{{EdgeID: "e1"}, {EdgeID: "e2"}})
	if len(got) != 2 || got[0] != "e1" || got[1] != "e2" {
		t.Errorf("commitEdgeIDs = %v, want [e1 e2]", got)
	}
}

// The assertion-start read is a per-agent data-plane statement like any other: it
// must clamp both keys and bind the edge ids rather than interpolate them. (The
// package-wide guard asserts this statically too; this pins the specific shape —
// the batched UNNEST — that makes the cost one read per commit.)
func TestEdgeAssertionStartStmt_ClampAndBinding(t *testing.T) {
	hostile := []string{`e1'); DROP TABLE GraphEdges; --`, "other-tenant-edge"}
	stmt := edgeAssertionStartStmt(testEnt, testScope, hostile)

	if !strings.Contains(stmt.SQL, "FROM GraphEdges") {
		t.Errorf("assertion-start read does not read GraphEdges: %q", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "EnterpriseId = @entId AND AgentInstanceId = @agentId") {
		t.Errorf("missing tenant+agent clamp: %q", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "EdgeId IN UNNEST(@edgeIds)") {
		t.Errorf("edge ids are not bound via UNNEST (the read must be batched): %q", stmt.SQL)
	}
	for _, ev := range hostile {
		if strings.Contains(stmt.SQL, ev) {
			t.Fatalf("edge id %q leaked into SQL text:\n%s", ev, stmt.SQL)
		}
	}
	if stmt.Params["entId"] != testEnt || stmt.Params["agentId"] != testAgent {
		t.Errorf("clamp params not bound to the resolved tenant/agent")
	}
}

// The chunk assertion-start read (add-temporal-vectors) is the same shape as the
// edge one and is held to the same bar: both clamps present, ids bound via UNNEST
// so the read stays one statement per commit, and nothing caller-supplied in the
// SQL text. It reads AssertedAt and NOT CreatedAt: on this table CreatedAt is the
// last-written value, so reading it here would preserve a timestamp that every
// re-upsert moves and the assign-once guarantee would be vacuous.
func TestChunkAssertionStartStmt_ClampAndBinding(t *testing.T) {
	hostile := []string{`c1'); DROP TABLE AgentVectorContext; --`, "other-tenant-chunk"}
	stmt := chunkAssertionStartStmt(testEnt, testScope, hostile)

	if !strings.Contains(stmt.SQL, "SELECT ChunkId, AssertedAt") {
		t.Errorf("assertion-start read does not read AssertedAt (CreatedAt is last-written here): %q", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "FROM AgentVectorContext") {
		t.Errorf("assertion-start read does not read AgentVectorContext: %q", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "EnterpriseId = @entId AND AgentInstanceId = @agentId") {
		t.Errorf("missing tenant+agent clamp: %q", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "ChunkId IN UNNEST(@chunkIds)") {
		t.Errorf("chunk ids are not bound via UNNEST (the read must be batched): %q", stmt.SQL)
	}
	for _, ev := range hostile {
		if strings.Contains(stmt.SQL, ev) {
			t.Fatalf("chunk id %q leaked into SQL text:\n%s", ev, stmt.SQL)
		}
	}
	if stmt.Params["entId"] != testEnt || stmt.Params["agentId"] != testAgent {
		t.Errorf("clamp params not bound to the resolved tenant/agent")
	}
}

// The managed-embedding path stamps AssertedAt with a second statement because
// PENDING_COMMIT_TIMESTAMP() cannot appear inside the SELECT its upsert is built
// from. The distinction that matters against createdAtStampStmt: this one is fed
// only the ids the commit CREATED, so it must set AssertedAt alone. If it ever
// grew a CreatedAt-style unconditional re-stamp over every generated id, an
// idempotent re-commit would move an existing chunk's assertion start.
func TestAssertedAtStampStmt_StampsOnlyAssertedAt(t *testing.T) {
	stmt := assertedAtStampStmt(testEnt, testScope, []string{"c1"})

	if !strings.Contains(stmt.SQL, "SET AssertedAt = PENDING_COMMIT_TIMESTAMP()") {
		t.Errorf("stamp does not set AssertedAt to the commit timestamp: %q", stmt.SQL)
	}
	if strings.Contains(stmt.SQL, "CreatedAt") {
		t.Errorf("the assertion-start stamp must not touch CreatedAt: %q", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "EnterpriseId = @entId AND AgentInstanceId = @agentId") {
		t.Errorf("missing tenant+agent clamp: %q", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "ChunkId IN UNNEST(@chunkIds)") {
		t.Errorf("chunk ids are not bound via UNNEST: %q", stmt.SQL)
	}
}

// Every chunk a commit carries feeds the assertion-start read, on BOTH write
// paths. A caller that supplies its own vectors and never supersedes anything must
// still get a usable assertion start, or asOfTx would answer only from that
// workspace's first managed embedding onward (tasks 2.5/2.6).
func TestCommitChunkIDs_CoversEveryWritePath(t *testing.T) {
	if ids := commitChunkIDs(nil); len(ids) != 0 {
		t.Errorf("chunkless commit produced ids %v; the read must be skipped entirely", ids)
	}
	got := commitChunkIDs([]VectorUpsert{
		{ChunkID: "byo", Embedding: []float32{1}},
		{ChunkID: "gen", Generate: true},
	})
	if len(got) != 2 || got[0] != "byo" || got[1] != "gen" {
		t.Errorf("commitChunkIDs = %v, want [byo gen]; the stamp is universal, not per-path", got)
	}
}

// The result-count clamp now lives at queryClamp.limit — the tier's
// MaxQueryResults replaced the compile-time literal the builders used to carry —
// so that is where it is tested. The builders take an already-resolved limit and
// bind it verbatim.
func TestQueryClampLimit(t *testing.T) {
	trial, _ := entitlements.For(entitlements.TierTrial)
	qc := queryClamp{tier: entitlements.TierTrial, max: trial.MaxQueryResults}
	cases := []struct{ in, want int64 }{
		{0, 10},                      // unset -> the section default
		{-3, 10},                     // negative -> the section default
		{5, 5},                       // under the tier maximum -> served as asked
		{999, trial.MaxQueryResults}, // over the tier maximum -> served at the maximum
	}
	for _, tc := range cases {
		if got := qc.limit(int32(tc.in), semanticDefaultLimit); got != tc.want {
			t.Errorf("limit %d resolved to %d, want %d", tc.in, got, tc.want)
		}
	}
	// The trial tier's maximum must equal the literal the builders used before this
	// change, so threading the tier through altered no existing caller.
	if trial.MaxQueryResults != 200 {
		t.Fatalf("trial MaxQueryResults = %d, want the pre-change literal 200", trial.MaxQueryResults)
	}
	// And the bound value reaches the statement verbatim.
	stmt := semanticQueryStmt("e", newScopeSet("a"), nil, qc.limit(999, semanticDefaultLimit), nil, time.Time{}, time.Time{}, false)
	if got := stmt.Params["lim"].(int64); got != trial.MaxQueryResults {
		t.Errorf("bound lim = %v, want %d", got, trial.MaxQueryResults)
	}
}

// A higher tier gets its larger maximum: the ceiling is the plan's, not a
// compile-time constant. The absolute backstop still bounds a tier that declared
// no usable maximum, so no query can be built unbounded.
func TestQueryClampHonorsTierAndBackstop(t *testing.T) {
	ent, _ := entitlements.For(entitlements.TierEnterprise)
	qc := queryClamp{tier: entitlements.TierEnterprise, max: ent.MaxQueryResults}
	if got := qc.limit(1000, semanticDefaultLimit); got != 1000 {
		t.Errorf("enterprise tier limit 1000 resolved to %d, want 1000", got)
	}
	if ent.MaxQueryResults <= 200 {
		t.Fatalf("enterprise MaxQueryResults = %d; the test needs a tier above the old literal", ent.MaxQueryResults)
	}

	// Unlimited (or a missing) tier maximum must still be bounded by the backstop.
	unbounded := queryClamp{tier: "weird", max: entitlements.Unlimited}
	if got := unbounded.limit(1_000_000, semanticDefaultLimit); got != queryHardMaxLimit {
		t.Errorf("Unlimited tier max resolved to %d, want the backstop %d", got, queryHardMaxLimit)
	}
}

// The clamp is delegated: queryClamp.limit resolves the default and the backstop,
// then hands the value to entitlements.ClampParam, which owns the report-only
// switch. Both of that switch's modes are pinned where the switch lives
// (entitlements.TestClampParamReportOnlyVersusEnforcing); what belongs here is that
// the delegation happens at all, so the plan bound is not silently skipped.
func TestQueryClampDelegatesToTheEntitlementLimit(t *testing.T) {
	if !entitlements.Enforced(entitlements.LimitQueryResults) {
		t.Skip("query-result clamp is report-only; the enforced outcome below does not apply")
	}
	// A maximum far below the section default proves the tier bound is applied last:
	// the default (10) would otherwise win.
	qc := queryClamp{tier: entitlements.TierTrial, max: 3}
	if got := qc.limit(0, semanticDefaultLimit); got != 3 {
		t.Errorf("unset limit under a tier max of 3 resolved to %d, want 3", got)
	}
	if got := qc.limit(120, semanticDefaultLimit); got != 3 {
		t.Errorf("over-max limit resolved to %d, want the tier maximum 3", got)
	}
}

// The log query must clamp to the slice, order newest-first, and bind `since` as
// a nullable so an unset lower bound is a real SQL NULL (not a zero timestamp).
// The result count arrives already resolved (see queryClamp.limit), so this passes
// the resolved default rather than an unset caller value.
func TestLogQueryStmt_ClampAndNullableSince(t *testing.T) {
	unbounded := logQueryStmt("ent-1", newScopeSet("agent-1"), logDefaultLimit, time.Time{}, nil, nil)
	if !strings.Contains(unbounded.SQL, "FROM AgentExecutionLogs") {
		t.Errorf("query does not read AgentExecutionLogs: %q", unbounded.SQL)
	}
	if !strings.Contains(unbounded.SQL, "EnterpriseId = @entId AND AgentInstanceId = @agentId") {
		t.Errorf("query missing tenant+agent clamp: %q", unbounded.SQL)
	}
	if !strings.Contains(unbounded.SQL, "ORDER BY Timestamp DESC") {
		t.Errorf("query not ordered newest-first: %q", unbounded.SQL)
	}
	if nt := unbounded.Params["since"].(spanner.NullTime); nt.Valid {
		t.Errorf("unset since should bind an invalid (NULL) time, got valid=%v", nt.Valid)
	}
	if unbounded.Params["lim"].(int64) != 50 {
		t.Errorf("default log limit want 50, got %v", unbounded.Params["lim"])
	}

	since := time.Unix(1_700_000_000, 0).UTC()
	bounded := logQueryStmt("e", newScopeSet("a"), 10, since, nil, nil)
	if nt := bounded.Params["since"].(spanner.NullTime); !nt.Valid || !nt.Time.Equal(since) {
		t.Errorf("since not bound as a valid time: %+v", nt)
	}
}

// TestRetrievalRowDecode holds a positional decode to the projection list it has to
// agree with. The four retrieval statements select their columns in a fixed order and
// scanSemanticRow / scanLexicalRow read them back by position, in another function,
// so the two can drift silently: adding a column to the SELECT without adding it to
// the scan shifts every field after it, and the result is not an error but a match
// whose distance is a timestamp.
//
// It is deliberately built from the statements' OWN projection lists rather than from
// a hand-written column list, so a projection edit that is not mirrored in the scan
// fails here.
func TestRetrievalRowDecode(t *testing.T) {
	validAt := time.Date(2023, 5, 10, 2, 21, 0, 0, time.UTC)
	invalidAt := time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)

	// projection lifts the SELECT list out of a statement, so the column names the row
	// is built with are the ones the statement actually asks for.
	projection := func(sql string) []string {
		i := strings.Index(sql, "SELECT ")
		j := strings.Index(sql, "FROM ")
		if i < 0 || j < 0 {
			t.Fatalf("no SELECT ... FROM in statement:\n%s", sql)
		}
		// Split on commas at paren depth ZERO. A plain strings.Split would cut
		// "COSINE_DISTANCE(c.Embedding, @q) AS distance" in half and invent a column.
		list := sql[i+len("SELECT ") : j]
		var items []string
		depth, start := 0, 0
		for k := 0; k < len(list); k++ {
			switch list[k] {
			case '(':
				depth++
			case ')':
				depth--
			case ',':
				if depth == 0 {
					items = append(items, list[start:k])
					start = k + 1
				}
			}
		}
		items = append(items, list[start:])

		var cols []string
		for _, raw := range items {
			f := strings.Fields(strings.TrimSpace(raw))
			if len(f) == 0 {
				continue
			}
			// "COSINE_DISTANCE(...) AS distance" and "SCORE(...) AS score" name
			// themselves with AS; a bare "c.ChunkId" is named by its column.
			name := f[len(f)-1]
			if k := strings.LastIndex(name, "."); k >= 0 {
				name = name[k+1:]
			}
			cols = append(cols, name)
		}
		return cols
	}

	sc := newScopeSet("agent-1")
	multiSC := newScopeSet("agent-1", "agent-2")
	for _, tc := range []struct {
		name  string
		sql   string
		multi bool
		lex   bool
	}{
		{"vector_single", semanticQueryStmt(testEnt, sc, vec(8, 0.1), 10, nil, time.Time{}, time.Time{}, true).SQL, false, false},
		{"vector_multi", semanticQueryMultiStmt(testEnt, multiSC, vec(8, 0.1), 10, time.Time{}, time.Time{}, true).SQL, true, false},
		{"lexical_single", lexicalQueryStmt(testEnt, sc, "q", 10, nil, time.Time{}, time.Time{}, true).SQL, false, true},
		{"lexical_multi", lexicalQueryMultiStmt(testEnt, multiSC, "q", 10, time.Time{}, time.Time{}, true).SQL, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cols := projection(tc.sql)
			// The score column differs by channel and the scope column by cardinality;
			// the validity pair is the same two columns last, on all four.
			if n := len(cols); cols[n-2] != "ValidAt" || cols[n-1] != "InvalidAt" {
				t.Fatalf("projection does not end with the validity pair: %v", cols)
			}
			vals := make([]any, len(cols))
			for i, c := range cols {
				switch c {
				case "AgentInstanceId":
					vals[i] = "agent-1"
				case "ChunkId":
					vals[i] = "c1"
				case "RawContent":
					vals[i] = spanner.NullString{StringVal: "the user leads a team of 4 engineers", Valid: true}
				case "distance":
					vals[i] = 0.25
				case "score":
					vals[i] = 3.5
				case "ValidAt":
					vals[i] = spanner.NullTime{Time: validAt, Valid: true}
				case "InvalidAt":
					vals[i] = spanner.NullTime{Time: invalidAt, Valid: true}
				default:
					t.Fatalf("projection has a column the decode test does not know: %q in %v", c, cols)
				}
			}
			row, err := spanner.NewRow(cols, vals)
			if err != nil {
				t.Fatalf("NewRow(%v): %v", cols, err)
			}

			var m SemanticMatch
			if tc.lex {
				m, err = scanLexicalRow(row, tc.multi)
			} else {
				m, err = scanSemanticRow(row, tc.multi)
			}
			if err != nil {
				t.Fatalf("decode: %v", err)
			}

			if m.ChunkID != "c1" || m.RawContent != "the user leads a team of 4 engineers" {
				t.Errorf("identity decoded wrong: %+v", m)
			}
			// The field this change adds, and the reason the test exists: a superseded
			// match must carry the instant its window closed, or the period it held
			// cannot be rendered from the match alone.
			if m.InvalidAt == nil || !m.InvalidAt.Equal(invalidAt) {
				t.Errorf("InvalidAt not decoded: got %+v, want %v", m.InvalidAt, invalidAt)
			}
			if m.ValidAt == nil || !m.ValidAt.Equal(validAt) {
				t.Errorf("ValidAt not decoded: got %+v, want %v", m.ValidAt, validAt)
			}
			// The score column each channel ranks by lands in ITS OWN field, which is
			// what a positional shift would break first.
			if tc.lex {
				if m.LexicalScore != 3.5 || m.Distance != 0 {
					t.Errorf("lexical score decoded into the wrong field: %+v", m)
				}
				if !m.Channels.Has(ChannelLexical) {
					t.Errorf("lexical row not stamped with its channel: %+v", m.Channels)
				}
			} else {
				if m.Distance != 0.25 || m.LexicalScore != 0 {
					t.Errorf("distance decoded into the wrong field: %+v", m)
				}
				if !m.Channels.Has(ChannelVector) {
					t.Errorf("vector row not stamped with its channel: %+v", m.Channels)
				}
			}
			if tc.multi && m.ScopeID != "agent-1" {
				t.Errorf("multi-scope row did not carry its scope: %q", m.ScopeID)
			}
		})
	}
}

// A chunk whose window is still open decodes to an ABSENT end rather than a zero
// instant, which is what every default-arm match looks like and what the renderer
// above the platform keys on to tell a current passage from a retired one.
func TestRetrievalRowDecodeOpenWindow(t *testing.T) {
	cols := []string{"ChunkId", "RawContent", "distance", "ValidAt", "InvalidAt"}
	row, err := spanner.NewRow(cols, []any{
		"c1", spanner.NullString{StringVal: "current", Valid: true}, 0.1,
		spanner.NullTime{Time: time.Date(2023, 5, 10, 2, 21, 0, 0, time.UTC), Valid: true},
		spanner.NullTime{},
	})
	if err != nil {
		t.Fatalf("NewRow: %v", err)
	}
	m, err := scanSemanticRow(row, false)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if m.InvalidAt != nil {
		t.Errorf("an open window decoded as a value: %+v", m.InvalidAt)
	}
}

// The superseded selector and a valid-time instant are refused TOGETHER, before any
// statement exists. The two questions overlap in their answers (an as-of search
// legitimately returns passages that are retired now), so serving one for the other
// would look correct and mean something else.
//
// It asserts the refusal happens at SECTION VALIDATION rather than at statement
// build, because the check's whole value is being ahead of the embedding call a
// query-text section would otherwise spend before failing.
func TestSupersededAndAsOfValidAreRefused(t *testing.T) {
	valid := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)

	if err := validateSemanticSection(&SemanticQuery{Superseded: true, AsOfValid: valid}); !errors.Is(err, ErrSupersededWithAsOf) {
		t.Errorf("both set: got %v, want ErrSupersededWithAsOf", err)
	}
	// Each alone is a legitimate request and must survive validation.
	for name, q := range map[string]*SemanticQuery{
		"superseded only": {Superseded: true},
		"as-of only":      {AsOfValid: valid},
		"neither":         {},
		// AsOfTx is inert without AsOfValid, so it cannot conflict on its own.
		"superseded + asOfTx": {Superseded: true, AsOfTx: valid},
	} {
		if err := validateSemanticSection(q); err != nil {
			t.Errorf("%s: refused a valid section: %v", name, err)
		}
	}

	// And the statement builder is never reached: a conflicting section that slipped
	// past validation would still build a statement, so the refusal is the only thing
	// standing between the caller and a result that answers the wrong question.
	// Proven by the arms being mutually exclusive in SQL: with @superseded true and
	// @asOfValid bound, no arm matches and the search returns nothing rather than
	// something misleading.
	stmt := semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, valid, time.Time{}, true)
	if stmt.Params["superseded"] != true {
		t.Errorf("superseded not bound: %v", stmt.Params["superseded"])
	}
	if !strings.Contains(stmt.SQL, "OR (@superseded AND c.InvalidAt IS NOT NULL AND c.ExpiredAt IS NULL))") {
		t.Errorf("the superseded arm is not the last arm of the validity predicate:\n%s", stmt.SQL)
	}
	// The other two arms must exclude it explicitly, or a selector-set request would
	// also match them and rank current chunks beside retired ones.
	if n := strings.Count(stmt.SQL, "NOT @superseded"); n != 2 {
		t.Errorf("the default and as-of arms carry %d NOT @superseded guards, want 2:\n%s", n, stmt.SQL)
	}
}

// A retracted chunk is not history. Asserted on the SQL because the emulator test
// that proves the behaviour needs Docker, and this property is a single predicate
// that must not be edited away: both the default and superseded arms require
// ExpiredAt IS NULL, so an ended assertion is unreachable from either.
func TestSupersededArmExcludesRetractions(t *testing.T) {
	for name, sql := range map[string]string{
		"vector_single":  semanticQueryStmt(testEnt, testScope, []float32{0.1}, 10, nil, time.Time{}, time.Time{}, true).SQL,
		"vector_multi":   semanticQueryMultiStmt(testEnt, newScopeSet("a", "b"), []float32{0.1}, 10, time.Time{}, time.Time{}, true).SQL,
		"lexical_single": lexicalQueryStmt(testEnt, testScope, "q", 10, nil, time.Time{}, time.Time{}, true).SQL,
		"lexical_multi":  lexicalQueryMultiStmt(testEnt, newScopeSet("a", "b"), "q", 10, time.Time{}, time.Time{}, true).SQL,
	} {
		if !strings.Contains(sql, "@superseded AND c.InvalidAt IS NOT NULL AND c.ExpiredAt IS NULL") {
			t.Errorf("%s: the superseded arm does not exclude retracted chunks:\n%s", name, sql)
		}
	}
}

// The by-id step read is a LOOKUP, and the properties that matter are that every
// caller value is bound and that it carries no recency apparatus: an ORDER BY or a
// LIMIT on a lookup by id could silently drop a step the caller named.
func TestLogStepsByIDStmt(t *testing.T) {
	ids := []string{"frm_one", "frm_two"}
	stmt := logStepsByIDStmt(testEnt, testScope, ids)

	if em := entClampRe.FindStringSubmatch(stmt.SQL); em == nil || stmt.Params[em[1]] != testEnt {
		t.Fatalf("EnterpriseId clamp lost or unbound:\n%s", stmt.SQL)
	}
	if am := agentClampRe.FindStringSubmatch(stmt.SQL); am == nil || stmt.Params[am[1]] != testAgent {
		t.Fatalf("AgentInstanceId clamp lost or unbound:\n%s", stmt.SQL)
	}
	got, ok := stmt.Params["stepIds"].([]string)
	if !ok || len(got) != 2 || got[0] != "frm_one" {
		t.Errorf("stepIds param = %#v, want the bound id slice", stmt.Params["stepIds"])
	}
	// The ids travel as one bound array and never as text.
	for _, id := range ids {
		if strings.Contains(stmt.SQL, id) {
			t.Errorf("step id %q was interpolated into SQL text:\n%s", id, stmt.SQL)
		}
	}
	if strings.Contains(stmt.SQL, "ORDER BY") || strings.Contains(stmt.SQL, "LIMIT") {
		t.Errorf("a lookup by id carries recency apparatus; a limit could drop a named step:\n%s", stmt.SQL)
	}
	// Its column list matches the single-scope log statement's, because readLog
	// decodes both and a divergence would be a positional shift.
	listing := logQueryStmt(testEnt, testScope, 10, time.Time{}, nil, nil).SQL
	sel := func(s string) string {
		i, j := strings.Index(s, "SELECT "), strings.Index(s, "FROM ")
		return collapseSpace(s[i:j])
	}
	if sel(stmt.SQL) != sel(listing) {
		t.Errorf("column list diverges from the log listing's:\n%q\nvs\n%q", sel(stmt.SQL), sel(listing))
	}
}
