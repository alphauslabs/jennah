package cognition

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"sort"
	"strings"
	"testing"
)

// TestFormationHoldsNoStorePath is the layering rule as a test rather than a
// comment, in the spirit of the tenancy scan and TestGraphStmtAlwaysClamped.
//
// The rule: formation reaches agent memory ONLY through the same clamped handlers a
// caller's own request reaches, so the platform keeps exactly one auditable
// isolation boundary. Nothing in the type system enforces that. The failure it
// guards against is also the easiest one to introduce with good intentions ("recall
// is slow, read the chunks directly", "the formation key needs its own read"), and
// each of those would put a second place where tenancy is decided, in a package
// whose entire input is model output.
//
// So: this package may name agentstore ONLY for the exported validation predicates
// it shares with the commit path, and may not import a Spanner client at all.
func TestFormationHoldsNoStorePath(t *testing.T) {
	// The whole of what cognition is allowed to use agentstore for: the rules that
	// define what a valid metadata key and value ARE. Sharing them is the point:
	// re-expressing them here is how the two would drift into disagreeing.
	allowed := map[string]bool{
		"ValidMetadataKey":       true,
		"ValidMetadataValue":     true,
		"MaxMetadataKeysPerItem": true,
	}

	// Import paths that would mean this package had its own way to Spanner.
	forbiddenImports := []string{
		"cloud.google.com/go/spanner",
		"github.com/alphauslabs/jennah/pkg/dsstore",
		"github.com/alphauslabs/jennah/pkg/cpcache",
	}

	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package: %v", err)
	}

	var used []string
	seen := map[string]bool{}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			for _, imp := range file.Imports {
				path := strings.Trim(imp.Path.Value, `"`)
				for _, bad := range forbiddenImports {
					if path == bad || strings.HasPrefix(path, bad+"/") {
						t.Errorf("%s imports %q.\n"+
							"Formation must reach agent memory only through the commit and query "+
							"handlers, so that the platform has exactly one place where tenancy is "+
							"decided. A store or client handle here is a second one.", name, path)
					}
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				id, ok := sel.X.(*ast.Ident)
				if !ok || id.Name != "agentstore" {
					return true
				}
				if !seen[sel.Sel.Name] {
					seen[sel.Sel.Name] = true
					used = append(used, sel.Sel.Name)
				}
				return true
			})
		}
	}

	sort.Strings(used)
	for _, name := range used {
		if !allowed[name] {
			t.Errorf("this package uses agentstore.%s.\n"+
				"Only the shared validation predicates may be used from the store package "+
				"(%v). Anything else means formation grew a path to Spanner that is not the "+
				"commit or query handler, which is the one thing the layering rule forbids. "+
				"If this is genuinely a validation rule, add it to the allowlist here AND say "+
				"so in the memory-cognition spec.", name, sortedKeys(allowed))
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// The two handler seams are the ONLY function-typed fields on a Formation that
// reach the substrate. A third would be the shape a bypass takes, so the set is
// pinned by name.
//
// It is a weaker check than the scan above and it exists for a different failure: a
// bypass does not have to import anything new if it arrives as another injected
// callback.
func TestFormationSubstrateSeamsAreTheTwoHandlers(t *testing.T) {
	want := map[string]string{
		"Commit": "CommitFn",
		"Query":  "QueryFn",
	}

	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package: %v", err)
	}

	got := map[string]string{}
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				ts, ok := n.(*ast.TypeSpec)
				if !ok || ts.Name.Name != "Formation" {
					return true
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					return true
				}
				for _, f := range st.Fields.List {
					id, ok := f.Type.(*ast.Ident)
					if !ok {
						continue
					}
					if id.Name == "CommitFn" || id.Name == "QueryFn" {
						got[f.Names[0].Name] = id.Name
						continue
					}
					// Any OTHER function-typed field is the thing being guarded
					// against; report it by name rather than silently allowing it.
					if strings.HasSuffix(id.Name, "Fn") {
						t.Errorf("Formation has an extra substrate seam %q of type %q.\n"+
							"Formation's access to memory is the commit and query handlers and "+
							"nothing else. A third callback is how a bypass arrives without a "+
							"new import.", f.Names[0].Name, id.Name)
					}
				}
				return false
			})
		}
	}
	if len(got) != len(want) {
		t.Fatalf("found substrate seams %v, want %v", got, want)
	}
	for name, typ := range want {
		if got[name] != typ {
			t.Errorf("seam %q is %q, want %q", name, got[name], typ)
		}
	}
}
