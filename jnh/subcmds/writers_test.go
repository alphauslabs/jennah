package subcmds

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// writerExempt names the files that may reach the process's standard streams
// directly. output.go defines the shared writers, and mcp.go hands the real
// stdout to a protocol transport, which must receive bytes untouched.
var writerExempt = map[string]bool{
	"output.go": true,
	"mcp.go":    true,
}

// TestWritesGoThroughTheSharedWriters keeps every write of this package on the
// output writers, which escape what a terminal would act on (see humanWriter).
//
// A direct os.Stdout or fmt.Println reads as an ordinary line in the file that
// has it, so a convention nothing checks is one the next command breaks. This
// parses the package and refuses any reference to os.Stdout or os.Stderr, and
// any fmt.Print, fmt.Printf, or fmt.Println call, outside the exempt files.
// Write with fmt.Fprint*(stdout, ...) or fmt.Fprint*(stderr, ...) instead.
func TestWritesGoThroughTheSharedWriters(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var found []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || writerExempt[name] {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		osName, fmtName := importName(f, "os"), importName(f, "fmt")
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			switch {
			case pkg.Name == osName && (sel.Sel.Name == "Stdout" || sel.Sel.Name == "Stderr"):
				found = append(found, fset.Position(sel.Pos()).String()+": os."+sel.Sel.Name)
			case pkg.Name == fmtName && (sel.Sel.Name == "Print" || sel.Sel.Name == "Printf" || sel.Sel.Name == "Println"):
				found = append(found, fset.Position(sel.Pos()).String()+": fmt."+sel.Sel.Name)
			}
			return true
		})
	}
	if len(found) > 0 {
		sort.Strings(found)
		t.Errorf("%d writes bypass the shared output writers; use fmt.Fprint*(stdout|stderr, ...):\n  %s",
			len(found), strings.Join(found, "\n  "))
	}
}

// importName is the name a file refers to an imported package by, or "" when the
// file does not import it.
func importName(f *ast.File, path string) string {
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != path {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return path
	}
	return ""
}
