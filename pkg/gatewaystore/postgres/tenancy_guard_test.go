package postgres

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

var pgEntClampRe = regexp.MustCompile(`\b(?:[a-z]+\.)?enterprise_id\s*=\s*\$1\b`)

// TestEveryPostgresStatementClampsEnterprise statically scans all non-test Go
// files in pkg/gatewaystore/postgres for SQL passed to Query, QueryRow, or Exec
// and verifies that every statement is a static string literal and clamps
// enterprise_id = $1 (except SweepExpiredEvents, which deletes expired rows
// globally across tenants).
func TestEveryPostgresStatementClampsEnterprise(t *testing.T) {
	exemptFiles := map[string]bool{
		"ddl.go": true,
	}
	enterpriseWideFuncs := map[string]bool{
		// Deletes expired audit rows globally across tenants.
		"SweepExpiredEvents": true,
		// Resolves the owning enterprise from a globally unique SHA-256 token_hash
		// on incoming remote agentgateway authentication.
		"GetTokenByHash": true,
		// Takes an advisory lock named after the enterprise, and reads no table.
		"beginPriceWrite": true,
		// Operator reconciliation discovers enterprises with retained events or
		// daily rollups inside [sinceDay, untilDay] when --enterprise is omitted.
		"listUsageEnterprises": true,
	}

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, fname := range files {
		if strings.HasSuffix(fname, "_test.go") || exemptFiles[fname] {
			continue
		}
		src, err := os.ReadFile(fname)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, fname, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", fname, err)
		}

		consts := map[string]string{}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if s, ok := staticString(vs.Values[i], consts); ok {
							consts[n.Name] = s
						}
					}
				}
			}
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if enterpriseWideFuncs[fn.Name.Name] {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "Query", "QueryRow", "Exec":
				default:
					return true
				}
				if len(call.Args) < 2 {
					return true
				}
				sqlText, ok := staticString(call.Args[1], consts)
				if !ok {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d (%s): SQL argument to %s is not a static string literal",
						fname, pos.Line, fn.Name.Name, sel.Sel.Name)
					return true
				}
				trimmed := strings.TrimSpace(sqlText)
				checked++
				upper := strings.ToUpper(trimmed)
				if strings.HasPrefix(upper, "INSERT") {
					if !strings.Contains(trimmed, "enterprise_id") || !strings.Contains(trimmed, "$1") {
						pos := fset.Position(call.Pos())
						t.Errorf("%s:%d (%s): INSERT missing enterprise_id / $1:\n%s",
							fname, pos.Line, fn.Name.Name, trimmed)
					}
					return true
				}
				if !pgEntClampRe.MatchString(trimmed) {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d (%s): statement missing enterprise_id = $1 clamp:\n%s",
						fname, pos.Line, fn.Name.Name, trimmed)
				}
				return true
			})
		}
	}
	if checked == 0 {
		t.Fatal("tenancy guard scanned zero statements")
	}
}

func staticString(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.Ident:
		s, ok := consts[e.Name]
		return s, ok
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, lok := staticString(e.X, consts)
		r, rok := staticString(e.Y, consts)
		if !lok || !rok {
			return "", false
		}
		return l + r, true
	default:
		return "", false
	}
}
