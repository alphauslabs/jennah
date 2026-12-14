package services

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The admission guard (fix-scope-namespace-admission).
//
// Which selector namespace authorizes a call is a property of the SCOPE, resolved
// from its kind. A call site that writes the namespace down instead has decided it
// from the code path rather than from the scope, which is how the single-scope memory
// admission came to match every request against the caller's AGENT selectors whatever
// kind of scope they named.
//
// So: ADMITTING AN EXISTING SCOPE SHALL take a namespace VALUE that was resolved,
// never a namespace literal. A resolved namespace is a variable or a field (`tgt.ns`,
// `ns`, `info[sid].ns`); a literal is `authz.NamespaceAgent` or
// `authz.NamespaceSubject` written at the call.
//
// The rule covers admission and not reach LOOKUP, and that boundary is where the two
// legitimate literals live. `canReachAgent` names the agent namespace because it is the
// AGENT surface's own check on a resource that does not exist yet, and `CreateScope`
// maps the kind the REQUEST declared for the same reason: creation is the one place
// there is no stored kind to resolve, and the caller has just said which regime the
// scope is entering. Both are about a scope that is not there, so neither can consult
// one. Everything that acts on a scope that DOES exist resolves its kind.
//
// If a future call site genuinely must name a namespace while admitting an existing
// scope, the exemption belongs here with its reason, where it is reviewable.

// admissionCalls are the functions whose namespace argument must be resolved rather
// than written down. Both take it as their SECOND argument, after the context.
var admissionCalls = map[string]int{
	"Admit":       1, // authz.Admit(ctx, ns, id)
	"admitScopes": 1, // (*memoryService).admitScopes(ctx, ns, id)
}

func TestAdmissionNamespaceIsResolvedNeverWritten(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob package files: %v", err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn := calleeName(call.Fun)
			pos, ok := admissionCalls[fn]
			if !ok || len(call.Args) <= pos {
				return true
			}
			checked++
			if lit, isLit := namespaceLiteral(call.Args[pos]); isLit {
				t.Errorf("%s: %s is called with the namespace literal %s; pass the namespace resolved from the scope's kind instead "+
					"(see fix-scope-namespace-admission)", fset.Position(call.Pos()), fn, lit)
			}
			return true
		})
	}
	// A guard that matched nothing would pass forever, so the floor is deliberately
	// above zero.
	//
	// It was 7 while SupersedeEdge and SupersedeChunk each admitted for themselves.
	// They no longer do: both are now single-item forms of CommitMemory's
	// supersession section and delegate to that handler, which admits once for the
	// commit (fix-supersession-transport-drift). Two call sites disappearing is this
	// rule getting STRONGER rather than a gap opening, because the namespace those
	// two routes act under is now resolved in the one place every memory write
	// resolves it. Lowered to match what remains.
	if checked < 6 {
		t.Errorf("the guard inspected only %d admission call(s); it is no longer finding them, so it is not guarding anything", checked)
	}
}

// namespaceLiteral reports whether e names a namespace constant directly, e.g.
// authz.NamespaceAgent or (within package authz) NamespaceSubject.
func namespaceLiteral(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.SelectorExpr:
		if pkg, ok := v.X.(*ast.Ident); ok && pkg.Name == "authz" && strings.HasPrefix(v.Sel.Name, "Namespace") {
			return pkg.Name + "." + v.Sel.Name, true
		}
	case *ast.Ident:
		if strings.HasPrefix(v.Name, "Namespace") {
			return v.Name, true
		}
	}
	return "", false
}

// calleeName is the bare function or method name of a call's callee.
func calleeName(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return v.Sel.Name
	}
	return ""
}
