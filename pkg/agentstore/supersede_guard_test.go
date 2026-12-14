package agentstore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// supersedeTables are the two tables a supersession touches. A mutation against
// either is either an ordinary section write or a supersession, and both must
// live in the one transaction that implements them.
var supersedeTables = map[string]bool{
	"GraphEdges":         true,
	"AgentVectorContext": true,
}

// TestSupersessionHasOneImplementation is the guard that makes
// fix-supersession-transport-drift stay fixed.
//
// The defect that change corrected was not a wrong line of code. It was that
// close-prior-and-insert-replacement existed TWICE (once in Store.SupersedeEdge
// and once in Store.SupersedeChunk) while `unified-memory` said supersession was a
// section of memory:commit. Two implementations drifted from the spec for a month
// because nothing made them agree, and the extraction that folded them together
// does not by itself stop a third from appearing: the next caller that needs to
// retire a fact can write its own close-and-insert and the platform is back where
// it started, with the spec quietly false again.
//
// So this asserts the property rather than the shape: every mutation against the
// tables a supersession touches is built inside CommitMemory, which is the ONE
// transaction that performs one. Store.SupersedeEdge and Store.SupersedeChunk hold
// no write path of their own (they build a single-supersession MemoryCommit), and
// this is what keeps that true.
//
// In the spirit of the tenancy scan and TestGraphStmtAlwaysClamped: a property the
// codebase must hold, checked by reading the codebase, not by remembering.
func TestSupersessionHasOneImplementation(t *testing.T) {
	const owner = "CommitMemory"

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	fset := token.NewFileSet()
	offenders := map[string][]string{} // enclosing func -> table mutated
	checked := 0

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
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok || pkg.Name != "spanner" {
					return true
				}
				switch sel.Sel.Name {
				case "Insert", "Update", "InsertOrUpdate", "Replace", "Delete":
				default:
					return true
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				table, err := strconv.Unquote(lit.Value)
				if err != nil || !supersedeTables[table] {
					return true
				}
				checked++
				if fn.Name.Name != owner {
					offenders[fn.Name.Name] = append(offenders[fn.Name.Name], table)
				}
				return true
			})
		}
	}

	// A guard that checks nothing is worse than no guard: it reports success while
	// the property it names goes unverified. If the mutations move or are renamed,
	// this must fail rather than pass vacuously.
	if checked == 0 {
		t.Fatalf("found no mutations against the supersession tables in the package; the guard is not looking where the writes are")
	}
	for fn, tables := range offenders {
		t.Errorf("%s builds a mutation against %v; supersession and the section writes belong to %s alone, "+
			"which is what keeps a second implementation from drifting from the spec again "+
			"(fix-supersession-transport-drift)", fn, tables, owner)
	}
}

// TestSupersessionNeverReUpsertsThePrior asserts the rule that separates a
// supersession from a correction: the replacement may not reuse the superseded
// item's identifier.
//
// A re-upsert of the prior id REPLACES that row's stored content, which is the
// correct operation for fixing a typo and the wrong one for retiring a fact: it
// destroys exactly the history supersession exists to preserve, while reporting
// success. temporal-vector states this as a requirement; this is where it is
// enforced, before a transaction is opened.
func TestSupersessionNeverReUpsertsThePrior(t *testing.T) {
	boundary := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)

	t.Run("edge", func(t *testing.T) {
		err := validateSupersessions(&MemoryCommit{
			EdgeSupersessions: []EdgeSupersession{{
				PriorEdgeID: "job",
				NewEdge:     GraphEdgeWrite{EdgeID: "job", ValidAt: &boundary},
			}},
		})
		if err == nil {
			t.Fatal("a replacement reusing the prior edge id must be refused; it would overwrite the superseded fact")
		}
	})
	t.Run("chunk", func(t *testing.T) {
		err := validateSupersessions(&MemoryCommit{
			ChunkSupersessions: []ChunkSupersession{{
				PriorChunkID: "c1",
				NewChunk:     VectorUpsert{ChunkID: "c1", ValidAt: &boundary},
			}},
		})
		if err == nil {
			t.Fatal("a replacement reusing the prior chunk id must be refused; it would overwrite the superseded passage")
		}
	})
	// The boundary is what makes the prior's window closable at a definite instant,
	// so a supersession without one is refused rather than defaulted.
	t.Run("boundary required", func(t *testing.T) {
		if err := validateSupersessions(&MemoryCommit{
			EdgeSupersessions: []EdgeSupersession{{PriorEdgeID: "job", NewEdge: GraphEdgeWrite{EdgeID: "job2"}}},
		}); err == nil {
			t.Fatal("a supersession without a valid-time boundary must be refused")
		}
	})
}
