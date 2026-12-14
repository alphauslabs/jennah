package lifecycle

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

// This is the lifecycle journal's statement guard: the counterpart to dsstore's
// TestEveryStatementClampsTenancy and agentstore's TestEveryStatementClampsEnterprise,
// with the clamp this package's rows actually have.
//
// WHY A THIRD SCAN RATHER THAN JOINING ONE. This package's rule is ALMOST dsstore's
// — every subject-addressed statement clamps EnterpriseId with a bound parameter,
// which is why EnterpriseId leads the journal's primary key — but it differs in two
// ways that a shared scan could not express without being weakened for everyone.
// The resource clamp is a (SubjectKind, SubjectKey) PAIR rather than a single
// DatasetId or AgentInstanceId, and one statement is legitimately cross-enterprise
// because a sweep asks a question about a database, not about a tenant. A scan taught
// to accept whichever clamp it happens to find stops being a guarantee for the
// package it was written for.
//
// WHY IT EXISTS AT ALL. Because the honest summary of this package — "its sweep read
// is cross-tenant by design" — is one short step from "this package does not clamp",
// and that step must not be available. The rule here is:
//
//   - A SUBJECT-ADDRESSED statement clamps EnterpriseId, SubjectKind AND SubjectKey,
//     all with bound parameters. The enterprise is the tenant boundary; the kind/key
//     pair is the resource within it. Naming only the kind would return every
//     tenant's intent of that kind, and dropping the enterprise would make one
//     tenant's intent readable by guessing another's resource id.
//
//   - An OPERATOR-SCOPE statement clamps Scope with a bound parameter. Scope is a
//     data-plane locus (a region, a database), not a tenant, so such a statement does
//     cross enterprises — that is the point of a sweep — but it is still bounded to
//     one locus an operator named, and it can never be reached from a tenant request.
//     Each one is listed by name below with the argument for it.
//
//   - Every statement is a static string literal, whichever category it is in. An
//     exemption from a clamp is never also a licence to assemble query text.
var operatorScopeStatements = map[string]bool{
	// OverdueInScope is the sweep's read: "what work in this locus is overdue?" It is
	// inherently cross-tenant — unfinished work in a database belongs to whichever
	// tenants own it, and an operator asking what is stuck cannot enumerate them
	// first. What bounds it instead is Scope, which the caller supplies from
	// operator-configured region/database values, never from request input. It is
	// reachable only from the reconcile subcommand.
	//
	// It is the ONLY statement in this package that does not clamp EnterpriseId. Every
	// other one does, which is why that column leads the primary key — the exemption is
	// one statement wide, not package wide.
	//
	// The row payload it returns names an enterprise, a subject key, an operation and a
	// deadline — the identifiers an operator needs in order to finish the work — so
	// unlike dsstore's fleet-scoped exemptions this one DOES return rows that name
	// tenants.
	// That is not smuggled past the rule; it is what an operator repair path is for,
	// and it is why the statement must stay unreachable from any tenant-facing
	// handler. A future edit that exposed this read through an RPC would be a
	// tenancy break even though the statement itself is unchanged.
	"OverdueInScope": true,
}

var (
	entClampRe   = regexp.MustCompile(`EnterpriseId\s*=\s*@(\w+)`)
	kindClampRe  = regexp.MustCompile(`SubjectKind\s*=\s*@(\w+)`)
	keyClampRe   = regexp.MustCompile(`SubjectKey\s*=\s*@(\w+)`)
	scopeClampRe = regexp.MustCompile(`Scope\s*=\s*@(\w+)`)
)

func TestEveryStatementIsClamped(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob package files: %v", err)
	}
	fset := token.NewFileSet()
	found, subjectScoped, operatorScoped := 0, 0, 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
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
		// Walk per top-level declaration so the ENCLOSING FUNCTION is known for every
		// statement: an operator-scope exemption is named by the function it lives in,
		// which survives edits, rather than by a line number, which does not.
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
					t.Errorf("%s: spanner.Statement.SQL is not a static string literal; keep query text a literal so the clamp is verifiable", where)
					return true
				}

				if operatorScopeStatements[enclosing] {
					operatorScoped++
					m := scopeClampRe.FindStringSubmatch(sql)
					if m == nil {
						t.Errorf("%s (%s): operator-scope statement does not clamp Scope = @param; an unscoped sweep read would enumerate the whole fleet: %q", where, enclosing, firstLine(sql))
						return true
					}
					if param := m[1]; !bindsParam(lit, param) {
						t.Errorf("%s: SQL clamps Scope = @%s but the statement does not bind @%s in Params", where, param, param)
					}
					return true
				}

				subjectScoped++
				for _, c := range []struct {
					col string
					re  *regexp.Regexp
				}{{"EnterpriseId", entClampRe}, {"SubjectKind", kindClampRe}, {"SubjectKey", keyClampRe}} {
					m := c.re.FindStringSubmatch(sql)
					if m == nil {
						t.Errorf("%s (%s): statement does not clamp %s = @param (a subject-addressed read needs the tenant boundary and the whole resource key; add the function to operatorScopeStatements only if it is a sweep read bounded by Scope): %q",
							where, enclosing, c.col, firstLine(sql))
						continue
					}
					if param := m[1]; !bindsParam(lit, param) {
						t.Errorf("%s: SQL clamps %s = @%s but the statement does not bind @%s in Params", where, c.col, param, param)
					}
				}
				return true
			})
		}
	}
	if found == 0 {
		t.Fatal("no spanner.Statement literals found; the guard scanned nothing (did the package layout change?)")
	}
	// Both categories must be non-empty. A guard that happened to scan only one kind
	// would silently stop verifying the other's rule the day its last statement was
	// rewritten as a mutation or a ReadRow.
	if subjectScoped == 0 {
		t.Error("no subject-addressed statements scanned; the both-halves-of-the-key rule verified nothing")
	}
	if operatorScoped == 0 {
		t.Error("no operator-scope statements scanned; the Scope-clamp rule verified nothing")
	}
	t.Logf("scanned %d statement(s); %d subject-addressed, %d operator-scope", found, subjectScoped, operatorScoped)
}

// firstLine trims a multi-line statement down to something readable in a failure.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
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

// literalField returns the string value of the named field when it is a plain string
// literal. ok is false if the field is absent or is not a static string literal (a
// fmt.Sprintf call, a concatenation, a variable).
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

// bindsParam reports whether the statement's Params map literal contains the key. A
// missing or non-literal Params field counts as not binding it.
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
			s, err := strconv.Unquote(bl.Value)
			if err != nil {
				continue
			}
			if s == param {
				return true
			}
		}
		return false
	}
	return false
}
