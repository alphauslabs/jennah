package reconcile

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

// The sweep's statement guard.
//
// This package is CROSS-TENANT by design and that is the whole reason it needs a guard
// of its own rather than being folded into dsstore's. "What is stuck in this database"
// cannot clamp an enterprise: an operator asking it does not know the owners in
// advance, and clamping one would answer a different question and hide every other
// tenant's stranded work. So the rule here is not dsstore's rule, and pretending
// otherwise would either weaken that scan or produce a permanent exemption list.
//
// What IS required, on every statement:
//
//   - `Database = @param` with a bound parameter. Scope is the only boundary a sweep
//     read has. Without it the statement enumerates the entire fleet's drift from a
//     command an operator pointed at one database — and a repair loop over that result
//     would issue DDL against databases the operator never named.
//   - a static string literal, so the clamp is verifiable at all. An assembled
//     statement in a package whose statements cross tenants is not something a scan can
//     vouch for.
//
// The scope value itself is operator-supplied (a configured database path), never
// request input, and nothing in this package is reachable from a tenant-facing handler.
// That is a property of the call graph rather than of the SQL, so it is stated here to
// be checked in review: exposing any of this through an RPC would be a tenancy break
// even with every statement below unchanged.
var scopeClampRe = regexp.MustCompile(`Database\s*=\s*@(\w+)`)

func TestEveryStatementIsScopeClamped(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob package files: %v", err)
	}
	fset := token.NewFileSet()
	found := 0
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
					t.Errorf("%s (%s): spanner.Statement.SQL is not a static string literal; a cross-tenant statement must be verifiable", where, enclosing)
					return true
				}
				m := scopeClampRe.FindStringSubmatch(sql)
				if m == nil {
					t.Errorf("%s (%s): statement does not clamp Database = @param; an unscoped sweep read would enumerate the whole fleet: %q",
						where, enclosing, firstLine(sql))
					return true
				}
				if param := m[1]; !bindsParam(lit, param) {
					t.Errorf("%s: SQL clamps Database = @%s but the statement does not bind @%s in Params", where, param, param)
				}
				return true
			})
		}
	}
	if found == 0 {
		t.Fatal("no spanner.Statement literals found; the guard scanned nothing (did the package layout change?)")
	}
	t.Logf("scanned %d scope-clamped statement(s)", found)
}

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
// literal.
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
