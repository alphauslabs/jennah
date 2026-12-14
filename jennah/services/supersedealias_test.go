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

// aliasHandlers are the per-type memory write routes that must remain thin aliases
// for a single-section commit, holding no implementation of their own.
var aliasHandlers = map[string]string{
	"SupersedeEdge":  "edge supersession",
	"SupersedeChunk": "chunk supersession",
}

// TestSupersedeRoutesAreThinAliases is the handler-layer half of the guard in
// internal/agentstore/supersede_guard_test.go, and it enforces what the
// `unified-memory` delta actually requires of a per-type route: that it "construct
// that unified request and reach the store through the same path the unified
// endpoint uses", holding "no store path of its own".
//
// The rule matters because it is the property that failed. SupersedeEdge and
// SupersedeChunk each held a full implementation of what supersession means, so
// when `unified-memory` said supersession was a section of memory:commit, nothing
// made the routes agree with it and nothing noticed they did not. Folding them into
// aliases fixes the instance; this stops the next one, because a route that starts
// reaching the store directly again is exactly how the drift would return.
//
// Checked structurally rather than by comparing outputs: two routes that produce
// the same answer today can diverge tomorrow, whereas a route that cannot reach the
// store cannot diverge at all.
func TestSupersedeRoutesAreThinAliases(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}

	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Recv == nil {
				continue
			}
			kind, watched := aliasHandlers[fn.Name.Name]
			if !watched {
				continue
			}
			seen[fn.Name.Name] = true

			var callsCommit bool
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name == "CommitMemory" {
					callsCommit = true
				}
				// Any selector rooted at the service's own appdata reaches a store.
				// `s.appdata.AgentStore.X(...)` is the shape that must not appear.
				if reachesAppdata(sel.X) {
					t.Errorf("%s: %s (%s) reaches the store directly via %s; it must construct a "+
						"CommitMemoryRequest and call CommitMemory instead, so there is one implementation "+
						"of what a memory write means (fix-supersession-transport-drift)",
						fset.Position(call.Pos()), fn.Name.Name, kind, render(sel))
				}
				return true
			})
			if !callsCommit {
				t.Errorf("%s no longer calls CommitMemory; a per-type route is permitted only as an alias "+
					"for a single-section unified call, so if it does the work itself the unified endpoint "+
					"has stopped being the one place a memory write is defined", fn.Name.Name)
			}
		}
	}

	// Vacuity: if the handlers are renamed or moved, this guard must fail rather
	// than quietly stop checking the thing it exists for.
	for name := range aliasHandlers {
		if !seen[name] {
			t.Errorf("handler %s was not found in this package; the guard is no longer watching it", name)
		}
	}
}

// reachesAppdata reports whether e is rooted at the service's appdata field, which
// is how every store handle is reached.
func reachesAppdata(e ast.Expr) bool {
	for {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if sel.Sel.Name == "appdata" {
			return true
		}
		e = sel.X
	}
}

// render prints a selector chain for an error message, e.g. "s.appdata.AgentStore".
func render(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return render(v.X) + "." + v.Sel.Name
	default:
		return "?"
	}
}
