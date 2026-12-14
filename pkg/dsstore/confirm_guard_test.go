package dsstore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// THE INVARIANT THE CONFIRM DESIGN RESTS ON, AND THE ONLY THING ENFORCING IT.
//
// `Catalog resolution may confirm presence but never absence` puts the remedy for a
// lagging catalog read one layer above the read: the listing may omit a table the caller
// declared moments ago, and the CONSUMER is required to re-read authoritatively before it
// reports not-found. Everything downstream of that (the cache, the bounded-staleness
// read, the 87ms-to-8.9ms the cache bought the data path) is sound only while every
// consumer of a possibly-stale view actually does so.
//
// Exactly one production call site does, and until this scan nothing detected a second
// one that forgot. That failure is invisible to the tests most likely to be run against
// it: a consumer resolving names against an unconfirmed cached view refuses a table that
// EXISTS, but only within the staleness window, and only where reads can actually lag, so
// it passes the whole emulator suite (where a weak read is always fresh) and fails in
// production. This is not hypothetical: the ds-smoke assertion this scan ships alongside
// was written under exactly that assumption, and the emulator test agreed with it.
//
// The check is deliberately COARSE, a function that calls ListTablesCached must also
// build a confirming resolver, because the failure it exists to catch is someone adding
// a consumer without knowing the contract, not someone routing around a scan. If it ever
// fires for a legitimate consumer that cannot be shaped this way, the recorded escalation
// is to make the invariant unrepresentable instead of tested: have ListTablesCached return
// a *Catalog rather than a slice. That is the better answer structurally and was not taken
// here only because it changes a production signature to close a test gap.
const (
	cachedListing     = "ListTablesCached"
	confirmingWrapper = "NewCatalog"
)

func TestEveryCachedCatalogConsumerConfirms(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root %s does not look like the module root: %v", root, err)
	}
	consumers, violations, err := scanCachedCatalogConsumers(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
	// A scan that finds nothing to check is a scan that has stopped protecting anything:
	// a rename, a package move, or a build-tag change would silently make this vacuous.
	if consumers == 0 {
		t.Fatalf("no production consumer of %s found; the guard scanned nothing (did the API get renamed or the layout change?)", cachedListing)
	}
	t.Logf("scanned %d production consumer(s) of %s", consumers, cachedListing)
}

// TestCachedCatalogConsumerGuardFires proves the tripwire fires, rather than assuming it.
//
// A guard whose failing case has never been observed is indistinguishable from one whose
// matcher silently stopped matching, and this one would then report the same clean pass
// forever. Both fixtures are checked: the unwrapped consumer must be reported, and the
// wrapped one must not, so the scan is known to discriminate rather than merely to be
// quiet.
func TestCachedCatalogConsumerGuardFires(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	write("unwrapped.go", `package fixture

func resolveWithoutConfirming(s *Store, ctx interface{}) {
	tables, _, _ := s.ListTablesCached(ctx, "e", "d", nil)
	_ = tables
}
`)
	write("wrapped.go", `package fixture

func resolveThroughACatalog(s *Store, ctx interface{}) {
	tables, fromCache, _ := s.ListTablesCached(ctx, "e", "d", nil)
	_ = NewCatalog(s, "e", "d", tables, nil, fromCache)
}
`)
	consumers, violations, err := scanCachedCatalogConsumers(dir)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if consumers != 2 {
		t.Fatalf("scanned %d consumers, want 2 (the fixtures were not both seen)", consumers)
	}
	if len(violations) != 1 {
		t.Fatalf("got %d violation(s), want exactly 1 (the unwrapped fixture): %v", len(violations), violations)
	}
	if !strings.Contains(violations[0], "resolveWithoutConfirming") {
		t.Errorf("the violation names the wrong function: %s", violations[0])
	}
	// 3.4: whoever trips this learns why rather than deleting the test, so the message
	// has to carry the contract and where it is written down, not just the rule.
	for _, want := range []string{confirmingWrapper, "confirm", "spec.md"} {
		if !strings.Contains(violations[0], want) {
			t.Errorf("the failure message never mentions %q; it must name the contract and point at the requirement:\n%s", want, violations[0])
		}
	}
}

// scanCachedCatalogConsumers reports every function under root that reads a possibly-stale
// catalog view without building a confirming resolver from it.
//
// Scoped to the ENCLOSING FUNCTION rather than the file, so a consumer is identified by a
// name that survives edits, and so a file holding both a compliant and a non-compliant
// consumer is not excused by its compliant one.
func scanCachedCatalogConsumers(root string) (consumers int, violations []string, err error) {
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// vendor is other people's code and testdata is fixtures; neither is a
			// production call site this platform is answerable for.
			switch d.Name() {
			case "vendor", "testdata", ".git", "node_modules":
				return fs.SkipDir
			}
			return nil
		}
		// Test files are excluded deliberately: they assert on the raw listing to prove
		// the cache's own behavior (that a hit is served, that a declaration drops the
		// entry), which is exactly what a confirming resolver would hide.
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(src), cachedListing) {
			return nil
		}
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			var reads, confirms bool
			var where token.Position
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch callee(call.Fun) {
				case cachedListing:
					reads = true
					where = fset.Position(call.Pos())
				case confirmingWrapper:
					confirms = true
				}
				return true
			})
			if !reads {
				continue
			}
			consumers++
			if confirms {
				continue
			}
			violations = append(violations, where.String()+" ("+fn.Name.Name+"): reads the catalog through "+cachedListing+
				" but never builds a confirming resolver from the result.\n"+
				"  That view may be served from this node's cache or read at bounded staleness, so it can omit a table the\n"+
				"  caller declared moments ago. Resolving a name against it directly refuses a table that EXISTS, inside the\n"+
				"  staleness window only, so it passes wherever the backing read is always fresh and fails in production.\n"+
				"  Wrap the listing: dsstore."+confirmingWrapper+"(store, ent, ds, tables, generation, fromCache), and resolve through it,\n"+
				"  so a miss is confirmed by an authoritative re-read before it becomes a refusal. fromCache is load-bearing.\n"+
				"  Contract: openspec/specs/datastore-schema-catalog/spec.md, \"Catalog resolution may confirm presence but\n"+
				"  never absence\" and \"A possibly-stale catalog view is resolved only through a confirming resolver\".")
		}
		return nil
	})
	return consumers, violations, err
}

// callee returns the name of the function being called, for both f() and x.f().
func callee(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}
