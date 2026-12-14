package agentstore

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// entClampRe matches an `EnterpriseId = @param` clamp in a SQL/GQL string and
// captures the bound parameter name.
var entClampRe = regexp.MustCompile(`EnterpriseId\s*=\s*@(\w+)`)

// agentClampRe matches an `AgentInstanceId = @param` clamp (the per-scope
// boundary in its single-scope form) in a SQL/GQL string and captures the bound
// parameter name.
var agentClampRe = regexp.MustCompile(`AgentInstanceId\s*=\s*@(\w+)`)

// scopeColRe finds every mention of the scope-clamp column, and scopeClampRe
// matches the EXACTLY TWO permitted clamp forms anchored at such a mention:
// equality against a single bound parameter, or membership in a single bound
// array (add-memory-scopes). The column is named AgentInstanceId and holds a
// SCOPE id; the naming debt is documented at scope.go and in the specs.
var (
	scopeColRe   = regexp.MustCompile(`\bAgentInstanceId\b`)
	scopeClampRe = regexp.MustCompile(`^AgentInstanceId\s*(?:=\s*@(\w+)|IN\s+UNNEST\(\s*@(\w+)\s*\))`)
	// fromRe locates the end of a statement's top-level projection; selectRe detects
	// a nested SELECT inside that projection, which disables the exemption.
	fromRe   = regexp.MustCompile(`(?i)\bFROM\b`)
	selectRe = regexp.MustCompile(`(?i)\bSELECT\b`)
	// returnRe locates the start of a GQL statement's projection.
	returnRe = regexp.MustCompile(`(?i)\bRETURN\b`)
)

// scopeClampParams returns the bound parameter name of every scope clamp in sql.
// bad is the text at the first mention of the scope column that is NOT one of the
// two permitted forms, and is empty when every mention is a permitted clamp.
//
// Checking EVERY mention rather than merely finding one good clamp is the point:
// a statement that clamps one element correctly and reaches a second by a
// subquery, a join, or an interpolated list would otherwise pass on the strength
// of the first. There is no third form, and this is where a third one dies.
//
// The ONE exemption is the top-level PROJECTION: a mention before the statement's
// first FROM is a selected column, and selecting a column reads it rather than
// choosing which rows are returned. The multi-scope statements select the scope so
// each returned row can name where it came from, and a projection cannot widen what
// the WHERE clause admits. It is deliberately anchored to the FIRST From, so a
// nested SELECT inside a predicate keeps every mention checked: that is where a
// smuggled second reach would live, and it is not a projection of the answer.
func scopeClampParams(sql string) (params []string, bad string) {
	// The projection region is the span between a LEADING SELECT and the first FROM,
	// and only when that span contains no nested SELECT of its own. Three ways this
	// stays narrow: a fragment that does not begin with SELECT has no projection at
	// all (which is the shape most of the pinning test's rejected cases take), a
	// predicate's nested SELECT sits after the top-level FROM and is therefore still
	// checked, and a scalar subquery inside the projection disables the exemption
	// outright rather than inheriting it.
	projectionEnd := 0
	if head := strings.TrimLeft(sql, " \t\n\r"); strings.HasPrefix(strings.ToUpper(head), "SELECT") {
		if i := fromRe.FindStringIndex(sql); i != nil {
			if !selectRe.MatchString(sql[len(sql)-len(head)+len("SELECT") : i[0]]) {
				projectionEnd = i[0]
			}
		}
	}
	// GQL's projection is its RETURN clause, which runs to the end of the statement
	// (a generated query's LIMIT is the only thing after it). The reasoning is the
	// SQL one unchanged: a returned element property is read, not matched, and it
	// cannot widen which paths MATCH admitted. Every clamp in a generated graph
	// statement lives in the MATCH pattern, ahead of RETURN, so this exempts nothing
	// that selects rows.
	projectionStart := len(sql)
	if i := returnRe.FindStringIndex(sql); i != nil && strings.HasPrefix(strings.ToUpper(strings.TrimLeft(sql, " \t\n\r")), "GRAPH") {
		projectionStart = i[1]
	}
	for _, loc := range scopeColRe.FindAllStringIndex(sql, -1) {
		if loc[0] < projectionEnd || loc[0] >= projectionStart {
			continue // projected, not clamped; see the notes above
		}
		rest := sql[loc[0]:]
		m := scopeClampRe.FindStringSubmatch(rest)
		if m == nil {
			return params, firstLine(rest)
		}
		p := m[1]
		if p == "" {
			p = m[2]
		}
		params = append(params, p)
	}
	return params, ""
}

// enterpriseScopedTables are the tables whose statements are enterprise-scoped by
// design — a keyset range/list over an enterprise's agents (e.g. ListAgents over
// the control-plane directory) — so they clamp only EnterpriseId, not a single
// AgentInstanceId. A statement touching any OTHER table is a per-agent data-plane
// access over the shared memory tables and MUST additionally clamp
// `AgentInstanceId = @param` with a bound parameter. Adding a table here is a
// deliberate, security-reviewed decision: it exempts that table's statements from
// the agent-scope clamp.
// AgentFormationUsage is the second entry, and it earns it the same way: the
// formation ceiling is declared PER ENTERPRISE, so counting it means counting
// across every scope the enterprise owns. Clamping to one scope would answer a
// different question from the one the entitlement asks, and would bound each scope
// separately rather than the enterprise. The rows carry a ScopeId column, but as
// data rather than as a boundary.
// AgentFormationTokens is the third, on the same terms (add-formation-token-usage-
// cli): token usage is an enterprise's spend, read as totals across every scope it
// owns. A per-scope breakdown is a GROUP BY over ScopeId as data, and whether a
// caller may see one is decided by the handler (blanket reach in both scope
// namespaces) before the statement runs, not by a clamp in it.
var enterpriseScopedTables = []string{"AgentDirectory", "AgentFormationUsage", "AgentFormationTokens"}

// TestEveryStatementClampsEnterprise is the row-level-tenancy guard and the
// automated form of the parameterized-query guardrail (add-agent-platform task
// 2.4). Because the (EnterpriseId, AgentInstanceId) key clamp is the ONLY tenant
// and agent boundary (there is no per-enterprise named schema), every Spanner
// query in this package MUST filter by those keys with BOUND parameters — an
// unclamped query would read across tenants or agents.
//
// This statically scans the package's non-test source (SQL and GQL alike — both
// ride in spanner.Statement.SQL) for every `spanner.Statement{...}` literal and
// asserts that:
//   - its SQL/GQL is a plain string literal, so no identifier or value is ever
//     interpolated in — do NOT build query text with fmt.Sprintf/concatenation;
//     every object is referenced by its bare unqualified name and every value
//     binds as a parameter (this is what makes the clamps statically verifiable);
//   - it clamps `EnterpriseId = @p` for some param p that the statement binds; and
//   - unless it touches only an enterpriseScopedTables table (a by-design
//     enterprise-wide list), it ALSO clamps the scope key in one of EXACTLY TWO
//     forms, `AgentInstanceId = @a` (a single resolved scope) or
//     `AgentInstanceId IN UNNEST(@a)` (a resolved scope set), for a bound a, at
//     EVERY mention of the column. A third form (a subquery, a join, an
//     interpolated list) fails, which is what makes the set-valued clamp of
//     add-memory-scopes a reviewable edit rather than an open-ended one.
//
// A new query builder that forgets a clamp, or that assembles query text instead
// of using a literal, fails this test — no per-statement enumeration to keep in
// sync. (Writes go through spanner mutations keyed by (EnterpriseId, AgentInstanceId,
// ...), not spanner.Statement, so they are addressed by key rather than a WHERE
// clause.)
//
// EXEMPTIONS — two files are deliberately outside this static scan (skipped by
// filename below), each with an adversarial test as its source of truth:
//
//   - graphquery.go: a GQL builder with a variable number of hops CANNOT be a
//     single string literal. Its guarantee — every emitted node/edge element
//     carries the (EnterpriseId, AgentInstanceId) clamp and no caller value is
//     interpolated — is enforced by TestGraphStmtAlwaysClamped.
//   - formationkey.go: the formation-key CLAIM is a DML `INSERT ... VALUES (...)`,
//     which binds the tenant keys as INSERT values rather than a `WHERE
//     EnterpriseId = @p` clamp, exactly as embedding.go's upsert does and for the
//     same reason. The file's other two statements DO carry the ordinary clamp; they
//     are covered by the same adversarial test rather than split across two guards,
//     since a reader looking for this file's guarantee should find all of it in one
//     place. See TestFormationKeyStmtsAlwaysClamped.
//   - lexical.go: the lexical channel's ADOPTION statements are enterprise-wide by
//     design, because adoption is a property of the enterprise and not of any one
//     scope. Two of them (the marker backfill and the readiness count) sweep every
//     chunk the enterprise owns, and a third reads the enterprise's own
//     control-plane row, which has no scope dimension at all. None can carry a scope
//     clamp without answering a different question from the one being asked. Its
//     guarantee, every statement clamps EnterpriseId to a bound parameter, every
//     statement text is a fixed literal, and no statement reaches a memory table
//     without that clamp, is enforced by TestLexicalStmtsAlwaysClamped.
//   - embedding.go: the managed-embedding UPSERT is a DML `INSERT OR UPDATE ...
//     VALUES (...)`, which binds the tenant keys as INSERT *values* rather than a
//     `WHERE EnterpriseId = @p` clamp (the scan's regexp cannot recognize that
//     even though the write can only land in the caller's own slice), and it
//     splices the model identifier from a constant. Its guarantee — the tenant/
//     agent keys are always the bound @entId/@agentId, the model is always the
//     Jennah-owned constant, and no caller value is interpolated — is enforced by
//     TestEmbeddingStmtsAlwaysClamped.
//
// These are deliberate, security-reviewed exemptions, mirroring
// enterpriseScopedTables above.
func TestEveryStatementClampsEnterprise(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob package files: %v", err)
	}
	fset := token.NewFileSet()
	found := 0
	agentScoped := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		// graphquery.go, embedding.go, formationkey.go, formations.go and lexical.go are the
		// documented EXEMPTIONS (see the doc comment above): graphquery.go is a GQL
		// builder (no string-literal statement possible), embedding.go and
		// formationkey.go each issue a DML INSERT that binds the tenant keys as INSERT
		// values rather than a WHERE clamp, and lexical.go is enterprise-wide by
		// design. formations.go has both shapes: DML INSERTs, and the recovery
		// listing, which is enterprise-wide by design. Each has its equivalent
		// guarantee enforced adversarially instead (TestGraphStmtAlwaysClamped,
		// TestEmbeddingStmtsAlwaysClamped, TestFormationKeyStmtsAlwaysClamped,
		// TestFormationStmtsAlwaysClamped, TestLexicalStmtsAlwaysClamped).
		if f == "graphquery.go" || f == "embedding.go" || f == "formationkey.go" || f == "formations.go" || f == "lexical.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isSpannerStatement(lit.Type) {
				return true
			}
			// A `spanner.Statement{}` with NO fields is the zero value returned
			// alongside an error, never a query. It carries no text, binds nothing,
			// and cannot be executed — there is no clamp for it to be missing. This is
			// not an exemption: an empty literal is the absence of a statement, and
			// failing it would push authors toward returning a fabricated one.
			//
			// Deliberately keyed on having NO elements at all, so a literal that names
			// Params, or SQL by anything other than a plain string, is still caught.
			if len(lit.Elts) == 0 {
				return true
			}
			found++
			pos := fset.Position(lit.Pos())
			where := pos.String()

			sql, sqlOK := literalField(lit, "SQL")
			if !sqlOK {
				t.Errorf("%s: spanner.Statement.SQL is not a static string literal; keep query text a literal so the tenant clamp is verifiable", where)
				return true
			}
			m := entClampRe.FindStringSubmatch(sql)
			if m == nil {
				t.Errorf("%s: statement does not clamp EnterpriseId = @param (row-level tenancy requires it): %q", where, firstLine(sql))
				return true
			}
			param := m[1]
			if !bindsParam(lit, param) {
				t.Errorf("%s: SQL clamps EnterpriseId = @%s but the statement does not bind @%s in Params", where, param, param)
			}

			// Per-scope statements (everything except a by-design enterprise-wide
			// list over an enterpriseScopedTables table) MUST also clamp the scope
			// boundary with a bound parameter, in one of exactly two forms.
			if referencesEnterpriseScopedTable(sql) {
				return true
			}
			agentScoped++
			aparams, bad := scopeClampParams(sql)
			if bad != "" {
				t.Errorf("%s: statement clamps AgentInstanceId by an unrecognized form (only `= @param` and `IN UNNEST(@param)` are permitted; a subquery, a join or an interpolated list is not): %q", where, bad)
				return true
			}
			if len(aparams) == 0 {
				t.Errorf("%s: statement does not clamp AgentInstanceId (per-scope access requires `= @param` or `IN UNNEST(@param)`; add the table to enterpriseScopedTables only if it is enterprise-scoped by design): %q", where, firstLine(sql))
				return true
			}
			for _, aparam := range aparams {
				if !bindsParam(lit, aparam) {
					t.Errorf("%s: SQL clamps AgentInstanceId against @%s but the statement does not bind @%s in Params", where, aparam, aparam)
				}
			}
			return true
		})
	}
	if found == 0 {
		t.Fatal("no spanner.Statement literals found; the guard scanned nothing (did the package layout change?)")
	}
	if agentScoped == 0 {
		t.Fatal("no per-agent (AgentInstanceId-clamped) statements found; the agent-scope guard verified nothing (did the package layout change or every statement become enterprise-scoped?)")
	}
}

// referencesEnterpriseScopedTable reports whether the SQL/GQL text references a
// table that is enterprise-scoped by design (see enterpriseScopedTables), matched
// on a word boundary so a table name is not caught as a substring of another.
func referencesEnterpriseScopedTable(sql string) bool {
	for _, tbl := range enterpriseScopedTables {
		if regexp.MustCompile(`\b` + regexp.QuoteMeta(tbl) + `\b`).MatchString(sql) {
			return true
		}
	}
	return false
}

// isSpannerStatement reports whether a composite-literal type is spanner.Statement.
func isSpannerStatement(t ast.Expr) bool {
	sel, ok := t.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Statement" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "spanner"
}

// literalField returns the string value of the named field when it is a plain
// string literal (interpreted or raw). ok is false if the field is absent or is
// not a static string literal (e.g. a fmt.Sprintf call or concatenation).
func literalField(lit *ast.CompositeLit, name string) (string, bool) {
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != name {
			continue
		}
		bl, ok := kv.Value.(*ast.BasicLit)
		if !ok || bl.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(bl.Value)
		if err != nil {
			return "", false
		}
		return s, true
	}
	return "", false
}

// bindsParam reports whether the statement's Params map literal contains the given
// key. A missing Params field, or a non-literal one, counts as not binding it.
func bindsParam(lit *ast.CompositeLit, param string) bool {
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "Params" {
			continue
		}
		params, ok := kv.Value.(*ast.CompositeLit)
		if !ok {
			return false
		}
		for _, pe := range params.Elts {
			pkv, ok := pe.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			bl, ok := pkv.Key.(*ast.BasicLit)
			if !ok || bl.Kind != token.STRING {
				continue
			}
			if s, err := strconv.Unquote(bl.Value); err == nil && s == param {
				return true
			}
		}
	}
	return false
}

// TestScopeClampFormsAcceptedAndRejected pins the "exactly two forms" rule the
// scan above enforces (add-memory-scopes). The static scan can only fail on the
// statements that exist today; this fails on the ones somebody might write.
// The scan skips a bare `spanner.Statement{}` — the zero value returned beside an
// error — and must skip NOTHING ELSE. This pins the narrowness of that skip, because
// widening it by accident would silently stop checking real statements.
//
// It re-implements the scan's own predicate rather than calling it, which is the
// point: the check under test is two lines inside an ast.Inspect closure, and the
// alternative to duplicating them here is not testing them at all.
func TestGuardSkipsOnlyTheEmptyStatement(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		skip bool
	}{
		{"zero value beside an error", `spanner.Statement{}`, true},
		{"SQL as a literal", "spanner.Statement{SQL: `SELECT 1`}", false},
		{"Params only, no SQL", `spanner.Statement{Params: map[string]any{"a": 1}}`, false},
		{"SQL from a variable", `spanner.Statement{SQL: sql}`, false},
		{"SQL from concatenation", `spanner.Statement{SQL: "SELECT " + cols}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expr, err := parser.ParseExpr(tc.src)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.src, err)
			}
			lit, ok := expr.(*ast.CompositeLit)
			if !ok || !isSpannerStatement(lit.Type) {
				t.Fatalf("%q did not parse as a spanner.Statement literal", tc.src)
			}
			if got := len(lit.Elts) == 0; got != tc.skip {
				t.Errorf("%q: skipped=%v, want %v", tc.src, got, tc.skip)
			}
			// Everything not skipped must go on to be judged on its SQL, and only a
			// plain string literal may pass that.
			if !tc.skip {
				_, sqlOK := literalField(lit, "SQL")
				wantOK := strings.Contains(tc.name, "literal")
				if sqlOK != wantOK {
					t.Errorf("%q: SQL accepted as a static literal=%v, want %v", tc.src, sqlOK, wantOK)
				}
			}
		})
	}
}

func TestScopeClampFormsAcceptedAndRejected(t *testing.T) {
	accepted := []struct {
		name, sql, want string
	}{
		{"equality", `WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId`, "agentId"},
		{"equality, aliased", `WHERE c.EnterpriseId = @entId AND c.AgentInstanceId = @agentId`, "agentId"},
		{"equality, no spaces", `AgentInstanceId=@agentId`, "agentId"},
		{"array membership", `WHERE EnterpriseId = @entId AND AgentInstanceId IN UNNEST(@agentId)`, "agentId"},
		{"array membership, spaced", `AgentInstanceId IN UNNEST( @scopeIds )`, "scopeIds"},
	}
	for _, tc := range accepted {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			params, bad := scopeClampParams(tc.sql)
			if bad != "" {
				t.Fatalf("rejected a permitted clamp form: %q", bad)
			}
			if len(params) != 1 || params[0] != tc.want {
				t.Fatalf("bound params = %v, want [%s]", params, tc.want)
			}
		})
	}

	// Every one of these reaches rows by the scope key WITHOUT a bound clamp of one
	// of the two permitted shapes. Each would read across scopes, or would make the
	// clamp unverifiable statically, which comes to the same thing.
	rejected := []struct{ name, sql string }{
		{"subquery", `WHERE AgentInstanceId IN (SELECT AgentInstanceId FROM AgentInstances)`},
		{"interpolated list", `WHERE AgentInstanceId IN ('a', 'b')`},
		{"unnest of a literal array", `WHERE AgentInstanceId IN UNNEST(['a','b'])`},
		{"join", `JOIN AgentInstances a ON a.AgentInstanceId = c.AgentInstanceId`},
		{"inequality", `WHERE AgentInstanceId > @after`},
		{"literal equality", `WHERE AgentInstanceId = 'agent-1'`},
		{"clamped once, reached twice", `WHERE AgentInstanceId = @agentId AND ChunkId IN (
			SELECT ChunkId FROM AgentVectorMeta WHERE AgentInstanceId IN (SELECT x FROM y))`},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if _, bad := scopeClampParams(tc.sql); bad == "" {
				t.Fatalf("accepted a third clamp form (only `= @param` and `IN UNNEST(@param)` are permitted):\n%s", tc.sql)
			}
		})
	}

	// THE PROJECTION EXEMPTION, pinned from both sides. Selecting the scope column
	// is how a multi-scope result names where each row came from, and it cannot
	// widen what the WHERE clause admits, so it is not a clamp form and is not
	// checked as one. What must NOT follow is that selecting it excuses clamping:
	// a statement that only projects the column yields NO clamp param, which is what
	// the static scan refuses ("does not clamp AgentInstanceId").
	t.Run("projection is exempt but is not a clamp", func(t *testing.T) {
		bare := `SELECT AgentInstanceId FROM AgentVectorContext WHERE EnterpriseId = @entId`
		params, bad := scopeClampParams(bare)
		if bad != "" {
			t.Fatalf("a selected column was checked as a clamp form: %q", bad)
		}
		if len(params) != 0 {
			t.Fatalf("a projection produced clamp params %v; it must produce none, so the scan still requires a clamp", params)
		}

		// Projected AND clamped is the real multi-scope shape: exactly one clamp,
		// from the predicate.
		both := `SELECT c.AgentInstanceId, c.ChunkId FROM AgentVectorContext AS c
			WHERE c.EnterpriseId = @entId AND c.AgentInstanceId IN UNNEST(@agentId)`
		params, bad = scopeClampParams(both)
		if bad != "" {
			t.Fatalf("rejected the multi-scope shape: %q", bad)
		}
		if len(params) != 1 || params[0] != "agentId" {
			t.Fatalf("bound params = %v, want [agentId]", params)
		}

		// A nested SELECT inside a predicate is NOT a projection of the answer, so
		// every mention inside it stays checked. This is the smuggling route the
		// exemption must not open.
		nested := `SELECT ChunkId FROM AgentVectorContext
			WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId
			  AND ChunkId IN (SELECT AgentInstanceId FROM AgentVectorMeta)`
		if _, bad := scopeClampParams(nested); bad == "" {
			t.Fatal("a nested SELECT of the scope column inside a predicate was exempted as a projection")
		}
	})
}

// TestScopeSetIsUnforgeable is the type-level half of the boundary this package
// relies on (add-memory-scopes task 1.1): the resolved scope set the store clamps
// to cannot be assembled outside the authorization path.
//
// The compile-time half is not expressible as a test and is stated here instead:
// ScopeSet's only field is unexported, so no package outside agentstore can build
// one from a []string, from a request message, or by conversion. The two ways in
// are AdmittedScopes (which takes an authz.Admission, obtainable only by passing
// the selector match) and TrustedScope (whose call sites are enumerated by
// TestTrustedScopeCallers). What this test covers is the behavior of the empty
// and multi-scope cases at the store boundary.
func TestScopeSetIsUnforgeable(t *testing.T) {
	var zero ScopeSet
	if !zero.Empty() || zero.Len() != 0 {
		t.Fatal("the zero ScopeSet must be empty: it is what a failed resolution leaves behind")
	}
	if _, err := zero.writeTarget(); !errors.Is(err, ErrNoScope) {
		t.Fatalf("empty write target error = %v, want ErrNoScope", err)
	}
	if err := zero.requireSingle(); !errors.Is(err, ErrNoScope) {
		t.Fatalf("empty requireSingle error = %v, want ErrNoScope", err)
	}
	if _, err := buildGraphQuery(testEnt, zero, &GraphQuery{}); !errors.Is(err, ErrNoScope) {
		t.Fatalf("graph build on an empty scope set = %v, want ErrNoScope (no statement may be built)", err)
	}

	one := newScopeSet(testAgent)
	if got, err := one.writeTarget(); err != nil || got != testAgent {
		t.Fatalf("single write target = %q, %v; want %q, nil", got, err, testAgent)
	}
	if got, ok := one.clamp().(string); !ok || got != testAgent {
		t.Fatalf("single scope must bind as a STRING (the equality form), got %T", one.clamp())
	}

	many := newScopeSet(testAgent, "other-scope")
	if _, err := many.writeTarget(); !errors.Is(err, ErrMultiScopeWrite) {
		t.Fatalf("multi-scope write error = %v, want ErrMultiScopeWrite (a commit writes exactly one scope)", err)
	}
	if err := many.requireSingle(); !errors.Is(err, ErrMultiScopeUnsupported) {
		t.Fatalf("multi-scope requireSingle error = %v, want ErrMultiScopeUnsupported", err)
	}
	got, ok := many.clamp().([]string)
	if !ok || len(got) != 2 {
		t.Fatalf("a resolved set must bind as an ARRAY (the IN UNNEST form), got %T", many.clamp())
	}

	// Deduplication is not cosmetic: the same scope named twice must not widen the
	// clamp form from equality to array, or a repeated route scope would silently
	// change the query plan.
	if dup := newScopeSet(testAgent, testAgent, " "+testAgent+" "); dup.Len() != 1 {
		t.Fatalf("a repeated scope id resolved to %d scopes, want 1", dup.Len())
	}
}

// TestTrustedScopeCallers enumerates every place that builds a scope set WITHOUT
// an authorization decision. Each is a server-side caller with no request behind
// it (an operator command, a smoke test, a background writer working from a
// stored row); adding one is a security-reviewed decision, exactly like adding a
// table to enterpriseScopedTables.
//
// The failure this prevents is specific and quiet: TrustedScope takes a string,
// so calling it with a value that came from a request would launder caller input
// straight past the selector match that AdmittedScopes exists to require.
func TestTrustedScopeCallers(t *testing.T) {
	allowed := map[string]bool{
		// Records an approval decision into the agent's own log; the scope id comes
		// from the stored approval row, not from a request.
		"jennah/services/approvalmemory.go": true,
		// Operator commands driving the store directly, with no gRPC context.
		"internal/enterprise/dpsmoke_cmd.go": true,
		"jennah/subcmds/longmemeval.go":      true,
		// The BEIR benchmark, on the same terms as longmemeval: the scope id is a
		// uuid the command itself generates for a throwaway corpus workspace, so
		// there is no request and nothing to authorize against.
		"jennah/subcmds/beir.go": true,
		// The LoCoMo harness (add-locomo-harness), on the same terms again: the scope
		// id is the agent workspace the command itself creates for each conversation
		// (and destroys unless kept), so no request reaches it and there is no caller
		// whose selectors could be matched.
		"jennah/subcmds/locomo.go": true,
		// The ontology round trip (dp-smoke --ontology), on the same terms as the
		// other dp-smoke modes: both scope ids are uuids this command generates for
		// its own scratch workspaces, and the reads are the verification step
		// (listing a scope's node classes, and running a class-filtered traversal
		// against a scope it just created). No request reaches it, so there is no
		// caller whose selectors could be matched.
		"internal/enterprise/dpsmokeontology.go": true,
		// The volume check (dp-smoke --volume, add-scope-volume-bounds), on the same
		// terms again: every scope id is "dp-vol-*.<uuid>" minted by this command for
		// its own scratch scopes, and no request reaches it.
		"internal/enterprise/dpsmokevolume.go": true,
	}
	root := filepath.Join("..", "..")
	var found []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", ".git", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(src), "TrustedScope(") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "pkg/agentstore/scope.go" { // the definition itself
			return nil
		}
		found = append(found, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}
	for _, f := range found {
		if !allowed[f] {
			t.Errorf("%s calls agentstore.TrustedScope, which bypasses the authorization path. "+
				"If the scope id there does NOT come from a request, add the file to this test's allowed set "+
				"with the reason; if it does, resolve it through authz.Admit + AdmittedScopes instead.", f)
		}
	}
	if len(found) == 0 {
		t.Fatal("no TrustedScope call sites found; the guard scanned nothing (did the repository layout change?)")
	}
}
