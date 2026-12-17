package approvals

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fix-approvals-cognition-error-text: AN ERROR WHOSE TEXT MAY REACH A CALLER NAMES NOTHING
// INTERNAL TO THE PLATFORM.
//
// The services forward some of these errors' text to callers verbatim, so a caller
// could see `approvals: ...`: a Go package name in front of a message otherwise
// written for them. Every exported error is checked, whether or not a handler
// forwards it today, so the first one that does cannot ship an internal name.

// exportedErrors is every exported error the package defines. The scan below fails
// when a new one is added without being listed here, so it is checked from the
// moment it exists.
var exportedErrors = map[string]error{
	"ErrKindRuleMismatch":             ErrKindRuleMismatch,
	"ErrNotFound":                     ErrNotFound,
	"ErrRequestKeyConflict":           ErrRequestKeyConflict,
	"ErrTokenUnusable":                ErrTokenUnusable,
	"ErrAlreadyDecided":               ErrAlreadyDecided,
	"ErrNotPending":                   ErrNotPending,
	"ErrNotApproved":                  ErrNotApproved,
	"ErrAlreadyUsed":                  ErrAlreadyUsed,
	"ErrInvalidQuorum":                ErrInvalidQuorum,
	"ErrInvalidRequest":               ErrInvalidRequest,
	"ErrThresholdMismatch":            ErrThresholdMismatch,
	"ErrUndecidable":                  ErrUndecidable,
	"ErrApproverNotAddressable":       ErrApproverNotAddressable,
	"ErrExternalApproverNeedsAuth":    ErrExternalApproverNeedsAuth,
	"ErrExternalApproversNotEntitled": ErrExternalApproversNotEntitled,
	"ErrNotAnApprover":                ErrNotAnApprover,
	"ErrDistinctApproverRequired":     ErrDistinctApproverRequired,
	"ErrAuthenticatedDeciderRequired": ErrAuthenticatedDeciderRequired,
}

// internalTerms may not appear in a caller-facing message: the package prefix
// ("approvals:", not the bare word, which caller-facing text may legitimately use), and
// the architecture vocabulary that names how the platform is built rather than
// what the caller asked for.
var internalTerms = []string{"approvals:", "dsstore", "data-plane", "control-plane", "clamp", "spanner", "physical", "minted"}

func TestErrorTextNamesNothingInternal(t *testing.T) {
	names := make([]string, 0, len(exportedErrors))
	for name := range exportedErrors {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		msg := strings.ToLower(exportedErrors[name].Error())
		for _, term := range internalTerms {
			if strings.Contains(msg, term) {
				t.Errorf("%s = %q names %q", name, exportedErrors[name].Error(), term)
			}
		}
	}
}

// Every exported Err* variable in the package's own source must be in
// exportedErrors.
func TestErrorTextCoversEveryExportedError(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var missing []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				for _, n := range spec.(*ast.ValueSpec).Names {
					if strings.HasPrefix(n.Name, "Err") && ast.IsExported(n.Name) {
						if _, ok := exportedErrors[n.Name]; !ok {
							missing = append(missing, f+": "+n.Name)
						}
					}
				}
			}
		}
	}
	if len(missing) > 0 {
		t.Errorf("exported errors not checked by TestErrorTextNamesNothingInternal; add them to exportedErrors: %v", missing)
	}
}
