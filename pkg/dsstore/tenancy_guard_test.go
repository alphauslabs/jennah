package dsstore

import (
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

// This is the application datastore's row-level-tenancy guard: the counterpart to
// agentstore's TestEveryStatementClampsEnterprise, with DatasetId as the resource
// clamp in place of AgentInstanceId.
//
// It is a SEPARATE scan rather than a shared one because the two packages have
// different rules — an agent statement clamps AgentInstanceId, an application
// statement clamps DatasetId — and because a scan is only a guarantee over the
// package it walks. Making one scan cover both would mean either weakening it to
// accept whichever clamp appears (so an application statement carrying only an
// agent clamp would pass) or teaching it which package it is in, which is what
// two tests already express more plainly.
//
// The guarantee is the same and it is package-wide: a new query builder in this
// package that forgets a clamp, or that assembles query text instead of using a
// literal, fails the build. There is no per-statement enumeration to keep in sync.

// entClampRe matches an `EnterpriseId = @param` clamp and captures the parameter.
var entClampRe = regexp.MustCompile(`EnterpriseId\s*=\s*@(\w+)`)

// datasetClampRe matches a `DatasetId = @param` clamp — the per-dataset boundary —
// and captures the parameter.
var datasetClampRe = regexp.MustCompile(`DatasetId\s*=\s*@(\w+)`)

// enterpriseScopedTables are the tables whose statements are enterprise-scoped by
// design — a keyset range or count over an enterprise's datasets — so they clamp
// only EnterpriseId, not a single DatasetId. A statement touching any OTHER table
// is a per-dataset access over a shared application table and MUST additionally
// clamp `DatasetId = @param` with a bound parameter.
//
// Adding a table here is a deliberate, security-reviewed decision: it exempts that
// table's statements from the dataset-scope clamp.
var enterpriseScopedTables = []string{"DatasetDirectory"}

// fleetScopedStatements are the statements that legitimately clamp NEITHER key,
// keyed by the function they appear in.
//
// The bar is high, and each entry has to make the same two-part argument: it must
// genuinely need to see across tenants, AND it must return nothing that identifies
// one. "It needs to see across tenants" alone is never sufficient.
//
//   - countDatasetsOn answers a capacity question — "how many datasets sit on this
//     database" — which is inherently cross-tenant: clamping it to one enterprise
//     would answer a different question and place datasets wrongly. It returns a
//     COUNT with no row payload, so no tenant's data crosses the boundary, and it is
//     reachable only from placement with an operator-configured database path, never
//     from a request.
//
//   - presentTables asks which physical tables exist on a data-plane database, from
//     the teardown path. INFORMATION_SCHEMA has no EnterpriseId or DatasetId column,
//     so there is nothing to clamp. What makes it safe instead is that it returns a
//     SUBSET OF ITS OWN BOUND INPUT: the caller supplies the physical names it read
//     out of one dataset's catalog and learns only which of those exist. It cannot
//     enumerate, and it carries no row payload. A future edit that dropped the
//     `IN UNNEST(@names)` term would turn it into an enumeration of every tenant's
//     tables on a shared database and must not be made.
//
//   - presentIndexes is presentTables one object down, and carries the identical
//     argument: INFORMATION_SCHEMA.INDEXES has no tenancy column to clamp, and the
//     statement returns a SUBSET OF ITS OWN BOUND INPUT — index names the caller
//     minted from one dataset's own catalog — with no row payload. It exists because
//     confirming a declaration means confirming every object it named, and a
//     confirmation that checked only the table would promote a partially applied
//     batch to READY. The same warning applies: dropping `IN UNNEST(@names)` would
//     turn it into an enumeration of every tenant's indexes on a shared database.
//
//   - presentRetentions is presentTables reading one more column: the row
//     deletion policy of the same tables (add-dataset-row-retention). Same
//     argument: no tenancy column exists to clamp, and it answers only about its
//     OWN BOUND INPUT, returning schema metadata of tables the caller read out of
//     one dataset's catalog and no row payload. The same warning applies.
var fleetScopedStatements = map[string]bool{
	"countDatasetsOn":   true,
	"presentTables":     true,
	"presentIndexes":    true,
	"presentRetentions": true,
}

// exemptFiles are files deliberately outside this static scan, each with an
// adversarial test as its source of truth.
//
// There is exactly one, and it is the query compiler. A compiler CANNOT be a
// string literal: the statement's shape depends on how many predicates, joins,
// and projections the caller asked for. The rule the platform actually operates is
// not "never assemble query text" but "every statement builder is either a literal
// the scanner can verify, or a NAMED EXEMPTION WITH AN ADVERSARIAL TEST OF ITS
// OWN" — the same treatment agentstore gives graphquery.go and embedding.go.
//
// Weakening the scan to admit the compiler instead would dissolve the guarantee
// for every literal statement in the package too, since the scan is package-wide.
// The exemption is narrower than a weakening: everything else still must be a
// literal, and query.go answers to TestCompilerAlwaysClamps, which asserts what
// the scanner cannot — that every emitted statement clamps both keys as BOUND
// parameters and interpolates nothing but catalog-minted identifiers.
var exemptFiles = map[string]bool{
	"query.go": true,
}

func TestEveryStatementClampsTenancy(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob package files: %v", err)
	}
	fset := token.NewFileSet()
	found, datasetScoped, insertStatements := 0, 0, 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || exemptFiles[f] {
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
		// Walk per top-level declaration rather than over the whole file, so the
		// ENCLOSING FUNCTION is known for every statement. A fleet-scoped exemption
		// is then named by the function it lives in — which survives edits — rather
		// than by a line number, which does not.
		//
		// (Tracking the function with a stack inside a single ast.Inspect does not
		// work: Inspect emits a nil node after every node's children, not only after
		// a function's, so the stack unwinds far too eagerly.)
		for _, decl := range file.Decls {
			fn, isFn := decl.(*ast.FuncDecl)
			enclosing := ""
			if isFn {
				enclosing = fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isSpannerStatement(lit.Type) {
					return true
				}
				found++
				where := fset.Position(lit.Pos()).String()

				sql, sqlOK := literalField(lit, "SQL")
				if !sqlOK {
					t.Errorf("%s: spanner.Statement.SQL is not a static string literal; keep query text a literal so the tenant clamp is verifiable", where)
					return true
				}
				// An INSERT ... VALUES selects no rows, so it has no predicate a missing
				// clamp could widen: its tenancy is carried by the values written. It is
				// checked against that instead — both tenancy columns named, and both
				// supplied as BOUND PARAMETERS — which is a verification of the same
				// property in the form this statement shape can express it, not an
				// exemption from it.
				if cols, vals, isInsert := insertColumnsAndValues(sql); isInsert {
					insertStatements++
					checkInsertTenancy(t, where, enclosing, lit, cols, vals)
					return true
				}
				if fleetScopedStatements[enclosing] {
					// Exempt by name, but still required to be a literal (checked above) so
					// an exemption can never also become an interpolation.
					return true
				}
				m := entClampRe.FindStringSubmatch(sql)
				if m == nil {
					t.Errorf("%s (%s): statement does not clamp EnterpriseId = @param (row-level tenancy requires it): %q", where, enclosing, firstLine(sql))
					return true
				}
				if param := m[1]; !bindsParam(lit, param) {
					t.Errorf("%s: SQL clamps EnterpriseId = @%s but the statement does not bind @%s in Params", where, param, param)
				}

				// Per-dataset statements (everything except a by-design enterprise-wide
				// listing over an enterpriseScopedTables table) MUST also clamp the
				// dataset boundary with a bound parameter.
				if referencesEnterpriseScopedTable(sql) {
					return true
				}
				datasetScoped++
				dm := datasetClampRe.FindStringSubmatch(sql)
				if dm == nil {
					t.Errorf("%s (%s): statement does not clamp DatasetId = @param (per-dataset access requires it; add the table to enterpriseScopedTables only if it is enterprise-scoped by design): %q", where, enclosing, firstLine(sql))
					return true
				}
				if dparam := dm[1]; !bindsParam(lit, dparam) {
					t.Errorf("%s: SQL clamps DatasetId = @%s but the statement does not bind @%s in Params", where, dparam, dparam)
				}
				return true
			})
		}
	}
	if found == 0 {
		t.Fatal("no spanner.Statement literals found; the guard scanned nothing (did the package layout change?)")
	}
	// Unlike agentstore's guard this does NOT yet require a dataset-scoped
	// statement to exist: every statement in the package today is over the
	// enterprise-scoped directory, because the per-dataset application tables
	// arrive with the row transport. The counter is tracked so the assertion can be
	// tightened the moment there is something to assert, and logged so "zero" is
	// visible rather than silently vacuous.
	t.Logf("scanned %d statement(s); %d dataset-scoped, %d insert-by-bound-values", found, datasetScoped, insertStatements)
}

// insertRe matches an `INSERT INTO t (cols) VALUES (vals)` statement and captures the
// column and value lists. Deliberately narrow: an INSERT whose rows come from a
// SELECT does have a predicate that can be widened, so it must NOT match here and
// falls through to the clamp checks.
var insertRe = regexp.MustCompile(`(?is)^\s*INSERT\s+INTO\s+\w+\s*\(([^)]*)\)\s*VALUES\s*\(([^)]*)\)`)

// insertColumnsAndValues splits an INSERT ... VALUES into its column and value lists.
func insertColumnsAndValues(sql string) (cols, vals []string, ok bool) {
	m := insertRe.FindStringSubmatch(sql)
	if m == nil {
		return nil, nil, false
	}
	return splitList(m[1]), splitList(m[2]), true
}

func splitList(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

// checkInsertTenancy requires an insert to write BOTH tenancy columns from bound
// parameters. A literal or an expression in either position would let a statement
// write into a tenant boundary the caller did not supply — the insert equivalent of a
// missing clamp.
func checkInsertTenancy(t *testing.T, where, enclosing string, lit *ast.CompositeLit, cols, vals []string) {
	t.Helper()
	if len(cols) != len(vals) {
		t.Errorf("%s (%s): INSERT has %d columns and %d values; cannot verify tenancy", where, enclosing, len(cols), len(vals))
		return
	}
	for _, want := range []string{"EnterpriseId", "DatasetId"} {
		idx := -1
		for i, c := range cols {
			if strings.EqualFold(c, want) {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Errorf("%s (%s): INSERT does not write %s, so the row has no tenant boundary", where, enclosing, want)
			continue
		}
		val := vals[idx]
		if !strings.HasPrefix(val, "@") {
			t.Errorf("%s (%s): INSERT writes %s from %q rather than a bound parameter", where, enclosing, want, val)
			continue
		}
		if param := strings.TrimPrefix(val, "@"); !bindsParam(lit, param) {
			t.Errorf("%s: INSERT writes %s from @%s but the statement does not bind @%s in Params", where, want, param, param)
		}
	}
}

// referencesEnterpriseScopedTable reports whether the SQL references a table that
// is enterprise-scoped by design, matched on a word boundary so a table name is
// not caught as a substring of another.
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
// string literal. ok is false if the field is absent or is not a static string
// literal (e.g. a fmt.Sprintf call or a concatenation).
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

// bindsParam reports whether the statement's Params map literal contains the key.
// A missing or non-literal Params field counts as not binding it.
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

// firstLine returns the first non-empty line of s, trimmed, for error messages.
func firstLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			return t
		}
	}
	return ""
}

// TestTenancyGuardCatchesViolations exercises the guard's own machinery against
// synthetic source, because the scan above currently finds nothing to reject: every
// statement in the package legitimately passes, so a broken scan and a clean
// package are indistinguishable from its result alone. This asserts the scan can
// still tell them apart.
func TestTenancyGuardCatchesViolations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		src     string
		wantOK  bool
		wantWhy string
	}{
		{
			name:    "unclamped statement over an application table",
			src:     "package p\nvar s = spanner.Statement{SQL: `SELECT x FROM AppRows WHERE Y = @y`, Params: map[string]any{\"y\": 1}}",
			wantOK:  false,
			wantWhy: "no EnterpriseId clamp",
		},
		{
			name:    "enterprise clamp but no dataset clamp on an application table",
			src:     "package p\nvar s = spanner.Statement{SQL: `SELECT x FROM AppRows WHERE EnterpriseId = @e`, Params: map[string]any{\"e\": 1}}",
			wantOK:  false,
			wantWhy: "no DatasetId clamp",
		},
		{
			name:    "clamped but the parameter is not bound",
			src:     "package p\nvar s = spanner.Statement{SQL: `SELECT x FROM AppRows WHERE EnterpriseId = @e AND DatasetId = @d`, Params: map[string]any{\"e\": 1}}",
			wantOK:  false,
			wantWhy: "@d never bound",
		},
		{
			name:   "fully clamped and bound",
			src:    "package p\nvar s = spanner.Statement{SQL: `SELECT x FROM AppRows WHERE EnterpriseId = @e AND DatasetId = @d`, Params: map[string]any{\"e\": 1, \"d\": 2}}",
			wantOK: true,
		},
		{
			name:   "enterprise-scoped table needs no dataset clamp",
			src:    "package p\nvar s = spanner.Statement{SQL: `SELECT x FROM DatasetDirectory WHERE EnterpriseId = @e`, Params: map[string]any{\"e\": 1}}",
			wantOK: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scanSourceOK(t, tc.src); got != tc.wantOK {
				t.Errorf("scan accepted=%v, want %v (%s)", got, tc.wantOK, tc.wantWhy)
			}
		})
	}
}

// scanSourceOK applies the same checks TestEveryStatementClampsTenancy applies,
// to an in-memory source string, and reports whether every statement passed.
func scanSourceOK(t *testing.T, src string) bool {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "synthetic.go", src, 0)
	if err != nil {
		t.Fatalf("parse synthetic source: %v", err)
	}
	ok := true
	ast.Inspect(file, func(n ast.Node) bool {
		lit, isLit := n.(*ast.CompositeLit)
		if !isLit || !isSpannerStatement(lit.Type) {
			return true
		}
		sql, sqlOK := literalField(lit, "SQL")
		if !sqlOK {
			ok = false
			return true
		}
		m := entClampRe.FindStringSubmatch(sql)
		if m == nil || !bindsParam(lit, m[1]) {
			ok = false
			return true
		}
		if referencesEnterpriseScopedTable(sql) {
			return true
		}
		dm := datasetClampRe.FindStringSubmatch(sql)
		if dm == nil || !bindsParam(lit, dm[1]) {
			ok = false
		}
		return true
	})
	return ok
}
