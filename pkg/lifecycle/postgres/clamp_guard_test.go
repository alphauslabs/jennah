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

// Mirror of internal/lifecycle/clamp_guard_test.go for the PostgreSQL driver.
// Every subject-addressed query/update/delete must clamp enterprise_id,
// subject_kind, and subject_key with bound positional parameters ($N). Only
// OverdueInScope is exempt from the enterprise clamp and must clamp scope.
var pgOperatorScopeStatements = map[string]bool{
	"OverdueInScope": true,
}

var (
	pgEntClampRe   = regexp.MustCompile(`enterprise_id\s*=\s*\$\d+`)
	pgKindClampRe  = regexp.MustCompile(`subject_kind\s*=\s*\$\d+`)
	pgKeyClampRe   = regexp.MustCompile(`subject_key\s*=\s*\$\d+`)
	pgScopeClampRe = regexp.MustCompile(`scope\s*=\s*\$\d+`)
)

func TestEveryPostgresStatementIsClamped(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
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
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			enclosing := fn.Name.Name
			ast.Inspect(fn, func(n ast.Node) bool {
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
				lit, ok := call.Args[1].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Errorf("%s (%s): SQL argument must be a static string literal", fset.Position(call.Pos()), enclosing)
					return true
				}
				sqlText, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Errorf("%s (%s): unquote SQL: %v", fset.Position(call.Pos()), enclosing, err)
					return true
				}
				found++
				trimmed := strings.ToUpper(strings.TrimSpace(sqlText))
				if strings.HasPrefix(trimmed, "INSERT INTO") {
					// Insert sets enterprise_id, subject_kind, and subject_key in VALUES.
					subjectScoped++
					return true
				}
				if pgOperatorScopeStatements[enclosing] {
					operatorScoped++
					if !pgScopeClampRe.MatchString(sqlText) {
						t.Errorf("%s (%s): operator-scope SQL does not clamp scope = $N", fset.Position(call.Pos()), enclosing)
					}
					return true
				}
				subjectScoped++
				for _, check := range []struct {
					col string
					re  *regexp.Regexp
				}{
					{"enterprise_id", pgEntClampRe},
					{"subject_kind", pgKindClampRe},
					{"subject_key", pgKeyClampRe},
				} {
					if !check.re.MatchString(sqlText) {
						t.Errorf("%s (%s): SQL does not clamp %s = $N", fset.Position(call.Pos()), enclosing, check.col)
					}
				}
				return true
			})
		}
	}
	if found == 0 || subjectScoped == 0 || operatorScoped == 0 {
		t.Fatalf("unexpected scan counts: found=%d subject=%d operator=%d", found, subjectScoped, operatorScoped)
	}
}
