package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jnh/params"
)

// TestVocabularyPathCarriesTheLevel pins the one thing that decides which level a
// vocabulary call reaches.
//
// The enterprise level is the ABSENCE of a scope id, so it must carry no query
// string at all: a `?scopeId=` would be a scope named by the empty string, which
// no scope can be, and the two would be indistinguishable in a proxy log.
func TestVocabularyPathCarriesTheLevel(t *testing.T) {
	if got, want := memoryVocabularyPath(""), "/v1/memory/vocabulary"; got != want {
		t.Errorf("enterprise path = %q, want %q with no query string", got, want)
	}
	// A scope id is query-escaped, not path-escaped: it is a query parameter, and
	// an id needing escaping must survive intact rather than reaching a different
	// scope or none.
	got := memoryVocabularyPath("acme.user/48 21")
	want := "/v1/memory/vocabulary?scopeId=acme.user%2F48+21"
	if got != want {
		t.Errorf("scope path = %q, want %q", got, want)
	}
}

// TestVocabularyRoutes pins each operation to its published verb. All three share
// one route, so the verb is the only thing separating a read from a removal.
func TestVocabularyRoutes(t *testing.T) {
	type call struct{ method, path, query string }
	var seen []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, call{r.Method, r.URL.Path, r.URL.RawQuery})
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	cl, ctx := newClient(srv.URL), context.Background()

	if _, err := cl.getMemoryVocabulary(ctx, "at", "", &agentpb.GetMemoryVocabularyResponse{}); err != nil {
		t.Fatalf("getMemoryVocabulary: %v", err)
	}
	if _, err := cl.declareMemoryVocabulary(ctx, "at", "s-1",
		&agentpb.DeclareMemoryVocabularyRequest{Vocabulary: &agentpb.MemoryVocabulary{}},
		&agentpb.DeclareMemoryVocabularyResponse{}); err != nil {
		t.Fatalf("declareMemoryVocabulary: %v", err)
	}
	if _, err := cl.removeMemoryVocabulary(ctx, "at", "s-1", &agentpb.RemoveMemoryVocabularyResponse{}); err != nil {
		t.Fatalf("removeMemoryVocabulary: %v", err)
	}

	want := []call{
		{http.MethodGet, "/v1/memory/vocabulary", ""},
		{http.MethodPut, "/v1/memory/vocabulary", "scopeId=s-1"},
		{http.MethodDelete, "/v1/memory/vocabulary", "scopeId=s-1"},
	}
	if len(seen) != len(want) {
		t.Fatalf("calls = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("call %d = %v, want %v", i, seen[i], want[i])
		}
	}
}

func TestParseNamedDescription(t *testing.T) {
	cases := []struct {
		raw      string
		wantName string
		wantDesc string
		wantErr  bool
	}{
		{"Person=a named human being", "Person", "a named human being", false},
		// A description is prose: it may hold the separator, commas, and colons,
		// because the split takes the FIRST `=` and a name can contain neither.
		{"WORKS_AT=employment: current, or past = whichever", "WORKS_AT", "employment: current, or past = whichever", false},
		// An empty description on purpose. The separator is what makes it
		// deliberate rather than forgotten.
		{"Person=", "Person", "", false},
		{"  Person  =  spaced  ", "Person", "spaced", false},
		// No separator: refused, because a class with no description silently
		// loses the primary signal classification has.
		{"Person", "", "", true},
		{"=orphan", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			name, desc, err := parseNamedDescription("--class", tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				var refusal *cliError
				if !errors.As(err, &refusal) {
					t.Fatalf("err = %v, want a local refusal", err)
				}
				return
			}
			if name != tc.wantName || desc != tc.wantDesc {
				t.Errorf("= (%q, %q), want (%q, %q)", name, desc, tc.wantName, tc.wantDesc)
			}
		})
	}
}

func TestParseSignature(t *testing.T) {
	name, source, target, err := parseSignature("WORKS_AT=Person:Organization")
	if err != nil {
		t.Fatalf("parseSignature: %v", err)
	}
	if name != "WORKS_AT" || source != "Person" || target != "Organization" {
		t.Errorf("= (%q, %q, %q), want (WORKS_AT, Person, Organization)", name, source, target)
	}
	for _, bad := range []string{"WORKS_AT", "WORKS_AT=Person", "=Person:Organization", "WORKS_AT=:Organization", "WORKS_AT=Person:", "WORKS_AT=A:B:C"} {
		if _, _, _, err := parseSignature(bad); err == nil {
			t.Errorf("parseSignature(%q) was accepted, want a refusal", bad)
		}
	}
}

// TestVocabularyFromTermsAttachesSignatures verifies the flag form assembles the
// nested shape, and that a signature with nothing to attach to is refused here
// rather than sent.
func TestVocabularyFromTermsAttachesSignatures(t *testing.T) {
	v, err := vocabularyFromFlags(vocabularyInput{
		classes:    []string{"Person=a named human being", "Organization=a company"},
		relations:  []string{"WORKS_AT=employment", "FOUNDED="},
		signatures: []string{"WORKS_AT=Person:Organization", "WORKS_AT=Person:Person"},
	})
	if err != nil {
		t.Fatalf("vocabularyFromFlags: %v", err)
	}
	if got := classNames(v); len(got) != 2 || got[0] != "Person" || got[1] != "Organization" {
		t.Errorf("classes = %v, want them in the order given", got)
	}
	if n := len(v.GetRelationTypes()); n != 2 {
		t.Fatalf("relation types = %d, want 2", n)
	}
	if got := signatureCell(v.GetRelationTypes()[0].GetSignatures()); got != "Person>Organization, Person>Person" {
		t.Errorf("signatures = %q, want both attached to WORKS_AT in order", got)
	}
	if n := len(v.GetRelationTypes()[1].GetSignatures()); n != 0 {
		t.Errorf("FOUNDED got %d signatures, want none", n)
	}

	// A signature naming no declared relation type has nothing to belong to. That
	// is a statement about the command line, so it is refused locally; whether the
	// CLASSES exist is the platform's rule and is not checked here.
	_, err = vocabularyFromFlags(vocabularyInput{
		classes:    []string{"Person=x"},
		signatures: []string{"WORKS_AT=Person:Organization"},
	})
	var refusal *cliError
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "WORKS_AT") {
		t.Fatalf("err = %v, want a local refusal naming the relation type", err)
	}

	// A signature naming an UNDECLARED class is sent, not refused: that bound
	// belongs to the platform, and a CLI that enforced it would refuse from a
	// stale binary what a current platform accepts.
	if _, err := vocabularyFromFlags(vocabularyInput{
		relations:  []string{"WORKS_AT=x"},
		signatures: []string{"WORKS_AT=Ghost:Phantom"},
	}); err != nil {
		t.Errorf("a signature naming undeclared classes was refused locally: %v", err)
	}
}

// TestVocabularyInputFormsAreExclusive verifies no invocation can name a
// declaration twice, and that naming nothing is refused rather than read as an
// empty declaration.
func TestVocabularyInputFormsAreExclusive(t *testing.T) {
	cases := []struct {
		name  string
		in    vocabularyInput
		want  string
		empty bool
	}{
		{"file and flags", vocabularyInput{fromFile: "v.yaml", classes: []string{"A=b"}}, ReasonConflictingFlags, false},
		{"file and none", vocabularyInput{fromFile: "v.yaml", none: true}, ReasonConflictingFlags, false},
		{"none and flags", vocabularyInput{none: true, relations: []string{"A=b"}}, ReasonConflictingFlags, false},
		{"nothing at all", vocabularyInput{}, ReasonEmptyInput, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := vocabularyFromFlags(tc.in)
			var refusal *cliError
			if !errors.As(err, &refusal) || refusal.Reason() != tc.want {
				t.Fatalf("err = %v, want a %s refusal", err, tc.want)
			}
		})
	}

	// --none is the one way to say "classify nothing", and it produces a PRESENT
	// but empty vocabulary: the platform rejects an absent one rather than reading
	// it as this, so the message has to carry the empty one.
	v, err := vocabularyFromFlags(vocabularyInput{none: true})
	if err != nil {
		t.Fatalf("--none: %v", err)
	}
	if v == nil {
		t.Fatal("--none produced no vocabulary message; an absent one is refused by the platform")
	}
	if !vocabularyIsEmpty(v) {
		t.Error("--none produced a non-empty vocabulary")
	}
}

// TestVocabularyEmptinessFollowsEntityClasses verifies the CLI agrees with the
// platform about what "empty" means. Relation types are advisory, so a
// declaration carrying only them constrains nothing and resolves to nothing;
// counting them as content would have the CLI describe a level as classifying
// when the platform has already decided it does not.
func TestVocabularyEmptinessFollowsEntityClasses(t *testing.T) {
	relationsOnly := &agentpb.MemoryVocabulary{
		RelationTypes: []*agentpb.RelationType{{Name: "WORKS_AT"}},
	}
	if !vocabularyIsEmpty(relationsOnly) {
		t.Error("a vocabulary with relation types and no classes was treated as non-empty")
	}
	if vocabularyIsEmpty(&agentpb.MemoryVocabulary{EntityClasses: []*agentpb.EntityClass{{Name: "Person"}}}) {
		t.Error("a vocabulary with a class was treated as empty")
	}
}

// TestReadVocabularyFileAcceptsBothShapes verifies a file may carry the wire
// shape or be the vocabulary itself, in JSON or YAML, under either field-name
// convention.
func TestReadVocabularyFileAcceptsBothShapes(t *testing.T) {
	cases := map[string]string{
		"wrapped json":  `{"vocabulary":{"entityClasses":[{"name":"Person","description":"a human"}]}}`,
		"bare json":     `{"entityClasses":[{"name":"Person","description":"a human"}]}`,
		"bare snake":    `{"entity_classes":[{"name":"Person","description":"a human"}]}`,
		"bare yaml":     "entityClasses:\n  - name: Person\n    description: a human\n",
		"wrapped yaml":  "vocabulary:\n  entityClasses:\n    - name: Person\n      description: a human\n",
		"snake in yaml": "entity_classes:\n  - name: Person\n    description: a human\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "vocab")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			v, err := readVocabularyFile(path)
			if err != nil {
				t.Fatalf("readVocabularyFile: %v", err)
			}
			got := v.GetEntityClasses()
			if len(got) != 1 || got[0].GetName() != "Person" {
				t.Fatalf("classes = %v, want one named Person", classNames(v))
			}
			// The description is an input to classification, not decoration: a
			// reader that dropped it would silently degrade every formation.
			if got[0].GetDescription() != "a human" {
				t.Errorf("description = %q, want it preserved", got[0].GetDescription())
			}
		})
	}
}

// TestReadVocabularyFileCannotRetargetTheLevel verifies a scope id in the file is
// ignored. The level is a command-line decision, and a file that could change it
// could point an enterprise-wide declaration at one scope, or the reverse.
func TestReadVocabularyFileCannotRetargetTheLevel(t *testing.T) {
	for _, spelling := range []string{"scope_id", "scopeId"} {
		t.Run(spelling, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "vocab.json")
			body := `{"` + spelling + `":"other-scope","vocabulary":{"entityClasses":[{"name":"Person"}]}}`
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			// The parsed result is the vocabulary alone: the request this command
			// sends takes its scope from --scope, so there is nowhere for a file's
			// id to land.
			v, err := readVocabularyFile(path)
			if err != nil {
				t.Fatalf("readVocabularyFile: %v", err)
			}
			if got := classNames(v); len(got) != 1 || got[0] != "Person" {
				t.Errorf("classes = %v, want the file's one class", got)
			}
		})
	}

	// A file that declares nothing recognisable is refused rather than lifted into
	// an empty declaration: an empty or unrecognised document must not come to
	// mean "turn classification off".
	path := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := readVocabularyFile(path); err == nil {
		t.Error("an empty document was accepted as a declaration")
	}

	// An explicit empty vocabulary IS accepted: the file says so in as many words.
	path = filepath.Join(t.TempDir(), "none.json")
	if err := os.WriteFile(path, []byte(`{"vocabulary":{}}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	v, err := readVocabularyFile(path)
	if err != nil {
		t.Fatalf("an explicit empty declaration was refused: %v", err)
	}
	if !vocabularyIsEmpty(v) {
		t.Error("an explicit empty declaration did not come back empty")
	}
}

// TestVocabularyStatusTellsAbsentFromEmpty is the guard for the distinction this
// whole surface exists to keep.
//
// A scope that declares nothing inherits; a scope that declares an EMPTY
// vocabulary classifies nothing. Both render as no rows in any table, so the
// difference lives in the status lines or it is lost, and losing it would leave a
// caller unable to tell a working default from a switched-off scope.
func TestVocabularyStatusTellsAbsentFromEmpty(t *testing.T) {
	resetPresentation(t)
	enterprise := `{"entityClasses":[{"name":"Person"},{"name":"Organization"}]}`

	cases := []struct {
		name     string
		scope    string
		response string
		want     []string
		notWant  []string
	}{
		{
			name:     "scope inherits",
			scope:    "s-1",
			response: `{"resolved":` + enterprise + `}`,
			want:     []string{"none: this scope inherits the enterprise default", "RESOLVES", "the enterprise default"},
		},
		{
			name:     "scope classifies nothing",
			scope:    "s-1",
			response: `{"declaration":{}}`,
			want:     []string{"empty: classification is deliberately OFF", "nothing: this level declares an empty vocabulary"},
			notWant:  []string{"inherits"},
		},
		{
			name:     "scope overrides",
			scope:    "s-1",
			response: `{"declaration":{"entityClasses":[{"name":"Ticket"}]},"resolved":{"entityClasses":[{"name":"Ticket"}]}}`,
			want:     []string{"1 entity class, 0 relation types", "replacing the enterprise default", "Ticket"},
			notWant:  []string{"Organization"},
		},
		{
			name:     "nothing anywhere",
			scope:    "s-1",
			response: `{}`,
			want:     []string{"none: this scope inherits the enterprise default", "no vocabulary is declared here or at the enterprise level"},
		},
		{
			name:     "enterprise declares",
			scope:    "",
			response: `{"declaration":` + enterprise + `,"resolved":` + enterprise + `}`,
			want:     []string{"LEVEL", "the enterprise level", "2 entity classes", "this enterprise declaration"},
			notWant:  []string{"inherits"},
		},
		{
			name:     "enterprise declares nothing",
			scope:    "",
			response: `{}`,
			want: []string{
				"none: this enterprise declares no vocabulary",
				// Not "declared here or at the enterprise level": at this level
				// those are one place, and naming it twice reads as a bug.
				"every scope inheriting this default classifies nothing",
			},
			notWant: []string{"inherits the enterprise default", "declared here or at"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.response)
			}))
			defer srv.Close()

			out, err := fetchVocabulary(context.Background(), newClient(srv.URL), testSession(srv.URL), tc.scope)
			if err != nil {
				t.Fatalf("fetchVocabulary: %v", err)
			}
			got := captureStdout(t, func() {
				printVocabularyStatus(tc.scope, out)
				if err := printVocabularyTerms(out.GetResolved(), out); err != nil {
					t.Errorf("printVocabularyTerms: %v", err)
				}
			})
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("output = %q, want it to contain %q", got, want)
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(got, notWant) {
					t.Errorf("output = %q, want it NOT to contain %q", got, notWant)
				}
			}
		})
	}
}

// TestInheritingAndEmptyDoNotRenderAlike states the same guard as a direct
// comparison, because the two cases above could both drift into the same wording
// and each assertion would still pass.
func TestInheritingAndEmptyDoNotRenderAlike(t *testing.T) {
	resetPresentation(t)
	render := func(body string) string {
		var out agentpb.GetMemoryVocabularyResponse
		if err := protojsonUnmarshal.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return captureStdout(t, func() { printVocabularyStatus("s-1", &out) })
	}
	inherits := render(`{"resolved":{"entityClasses":[{"name":"Person"}]}}`)
	empty := render(`{"declaration":{}}`)
	if inherits == empty {
		t.Fatalf("a scope that inherits and a scope that classifies nothing render identically:\n%s", inherits)
	}
}

// TestVocabularyMachineFormats verifies each format carries the whole answer, and
// that a projection which cannot mean one thing across both sections is refused
// rather than silently answering about one of them.
func TestVocabularyMachineFormats(t *testing.T) {
	body := `{"declaration":{"entityClasses":[{"name":"Person","description":"a human"}],
		"relationTypes":[{"name":"WORKS_AT","signatures":[{"sourceClass":"Person","targetClass":"Org"}]}]},
		"resolved":{"entityClasses":[{"name":"Person","description":"a human"}],
		"relationTypes":[{"name":"WORKS_AT","signatures":[{"sourceClass":"Person","targetClass":"Org"}]}]}}`
	var out agentpb.GetMemoryVocabularyResponse
	if err := protojsonUnmarshal.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	t.Run("json is the response verbatim", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatJSON}
		got := captureStdout(t, func() {
			if err := printVocabularyTerms(out.GetResolved(), &out); err != nil {
				t.Fatalf("printVocabularyTerms: %v", err)
			}
		})
		// The DECLARATION is in there too, which is the point: presence is what
		// carries absent-versus-empty, and json is where it survives intact.
		for _, want := range []string{`"declaration"`, `"resolved"`, `"sourceClass"`} {
			if !strings.Contains(got, want) {
				t.Errorf("json output = %q, want it to contain %q", got, want)
			}
		}
	})

	t.Run("ndjson tags each section", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatNDJSON}
		got := captureStdout(t, func() {
			if err := printVocabularyTerms(out.GetResolved(), &out); err != nil {
				t.Fatalf("printVocabularyTerms: %v", err)
			}
		})
		lines := strings.Split(strings.TrimSpace(got), "\n")
		if len(lines) != 2 {
			t.Fatalf("ndjson lines = %d, want one per term:\n%s", len(lines), got)
		}
		if !strings.Contains(lines[0], `"section":"entityClass"`) || !strings.Contains(lines[1], `"section":"relationType"`) {
			t.Errorf("ndjson = %q, want each record tagged with its section", got)
		}
	})

	t.Run("name reduces to the class names", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatName}
		got := captureStdout(t, func() {
			if err := printVocabularyTerms(out.GetResolved(), &out); err != nil {
				t.Fatalf("printVocabularyTerms: %v", err)
			}
		})
		if strings.TrimSpace(got) != "Person" {
			t.Errorf("-o name = %q, want the resolved entity class names alone", got)
		}
	})

	t.Run("fields cannot span the sections", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable, fields: []string{"name"}}
		err := printVocabularyTerms(out.GetResolved(), &out)
		var refusal *cliError
		if !errors.As(err, &refusal) || refusal.Reason() != ReasonConflictingFlags {
			t.Fatalf("err = %v, want a refusal: one selection cannot mean the same thing in both sections", err)
		}
		if !strings.Contains(refusal.hint, "-o json") {
			t.Errorf("hint = %q, want it to name a format that carries both", refusal.hint)
		}
	})

	t.Run("fields work when only one section has rows", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable, fields: []string{"name"}}
		classesOnly := &agentpb.MemoryVocabulary{EntityClasses: out.GetResolved().GetEntityClasses()}
		got := captureStdout(t, func() {
			if err := printVocabularyTerms(classesOnly, &out); err != nil {
				t.Errorf("printVocabularyTerms: %v", err)
			}
		})
		if !strings.Contains(got, "Person") {
			t.Errorf("output = %q, want the projected class", got)
		}
	})
}

// TestRelationTypeViewDropsAnAllDashSignatureColumn verifies a vocabulary that
// declares no signatures does not pay a column of dashes for the ones it could
// have declared.
func TestRelationTypeViewDropsAnAllDashSignatureColumn(t *testing.T) {
	plain := []*agentpb.RelationType{{Name: "WORKS_AT"}}
	if got := publishedNames(relationTypeView(plain)); len(got) != 2 {
		t.Errorf("columns = %v, want the signature column dropped", got)
	}
	signed := []*agentpb.RelationType{{Name: "WORKS_AT", Signatures: []*agentpb.RelationSignature{{SourceClass: "A", TargetClass: "B"}}}}
	if got := publishedNames(relationTypeView(signed)); len(got) != 3 {
		t.Errorf("columns = %v, want the signature column kept", got)
	}
}

// TestDiffVocabularyIsAgainstTheDeclaration verifies the diff reports what a
// declaration would really change.
//
// Diffing against what RESOLVES would report every inherited class as dropped the
// first time a scope declares anything, which is both wrong and alarming: the
// scope had no declaration, so it drops nothing.
func TestDiffVocabularyIsAgainstTheDeclaration(t *testing.T) {
	cur := &agentpb.MemoryVocabulary{
		EntityClasses: []*agentpb.EntityClass{
			{Name: "Person", Description: "a human"},
			{Name: "Place", Description: "somewhere"},
		},
		RelationTypes: []*agentpb.RelationType{{Name: "WORKS_AT", Description: "employment"}},
	}
	want := &agentpb.MemoryVocabulary{
		EntityClasses: []*agentpb.EntityClass{
			{Name: "Person", Description: "a NAMED human"},
			{Name: "Ticket", Description: "a support request"},
		},
		RelationTypes: []*agentpb.RelationType{
			{Name: "WORKS_AT", Description: "employment", Signatures: []*agentpb.RelationSignature{{SourceClass: "Person", TargetClass: "Org"}}},
		},
	}

	got := map[string]string{}
	for _, c := range diffVocabulary(cur, want) {
		got[c.kind+" "+c.name] = c.op + " " + c.detail
	}
	for key, wantOp := range map[string]string{
		"class Ticket":      "+ ",
		"class Place":       "- ",
		"class Person":      "~ description changed",
		"relation WORKS_AT": "~ signatures changed",
	} {
		if got[key] != wantOp {
			t.Errorf("%s = %q, want %q", key, got[key], wantOp)
		}
	}

	// Declaring the same thing twice changes nothing, so a caller is told that
	// rather than being asked to confirm a no-op as if it were an edit.
	if n := len(diffVocabulary(cur, cur)); n != 0 {
		t.Errorf("a declaration identical to the current one reported %d changes", n)
	}

	// A first declaration at a scope adds everything and drops nothing.
	first := diffVocabulary(nil, want)
	for _, c := range first {
		if c.op == "-" {
			t.Errorf("a first declaration reported %q as dropped; there was no declaration to drop from", c.name)
		}
	}
	if len(first) != 3 {
		t.Errorf("first declaration reported %d changes, want 3 additions", len(first))
	}
}

// TestDeclareReadsBeforeItWrites verifies the review step is real: the current
// declaration is read first, what the declaration drops is printed, and a
// confirmation that cannot be given stops the write.
func TestDeclareReadsBeforeItWrites(t *testing.T) {
	resetPresentation(t)
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"declaration":{"entityClasses":[{"name":"Person"},{"name":"Place"}]}}`)
			return
		}
		fmt.Fprint(w, `{"vocabulary":{"entityClasses":[{"name":"Person"}]}}`)
	}))
	defer srv.Close()
	cl, creds := newClient(srv.URL), testSession(srv.URL)
	want := &agentpb.MemoryVocabulary{EntityClasses: []*agentpb.EntityClass{{Name: "Person"}}}

	// stdin is not a terminal under `go test`, so an unasserted intent refuses.
	// That is the same guard a scripted run hits, and it must stop the write.
	var err error
	out := captureStdout(t, func() {
		_ = captureStderr(t, func() {
			err = runVocabularyDeclare(context.Background(), cl, creds, "s-1", want, false)
		})
	})
	var refusal *cliError
	if !errors.As(err, &refusal) || refusal.Reason() != ReasonConfirmationRequired {
		t.Fatalf("err = %v, want a confirmation refusal", err)
	}
	if !strings.Contains(out, "- class") || !strings.Contains(out, "Place") {
		t.Errorf("diff = %q, want the dropped class named before anything is sent", out)
	}
	if len(methods) != 1 || methods[0] != http.MethodGet {
		t.Fatalf("requests = %v, want the read alone: a refused confirmation must send nothing", methods)
	}

	// Asserted, it reads and then writes, in that order.
	methods = nil
	_ = captureStdout(t, func() {
		err = runVocabularyDeclare(context.Background(), cl, creds, "s-1", want, true)
	})
	if err != nil {
		t.Fatalf("runVocabularyDeclare: %v", err)
	}
	if len(methods) != 2 || methods[0] != http.MethodGet || methods[1] != http.MethodPut {
		t.Errorf("requests = %v, want the read then the write", methods)
	}
}

// TestDeclareDegradesWhenTheReadIsRefused verifies a caller who may declare but
// may not read is not locked out of declaring.
//
// agent.vocabulary:manage and agent.vocabulary:read are held independently,
// so the read is a courtesy and cannot become a precondition.
func TestDeclareDegradesWhenTheReadIsRefused(t *testing.T) {
	resetPresentation(t)
	var wrote bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"caller lacks the agent.vocabulary:read permission"}`)
			return
		}
		wrote = true
		fmt.Fprint(w, `{"vocabulary":{"entityClasses":[{"name":"Person"}]}}`)
	}))
	defer srv.Close()

	want := &agentpb.MemoryVocabulary{EntityClasses: []*agentpb.EntityClass{{Name: "Person"}}}
	var err error
	warning := captureStderr(t, func() {
		_ = captureStdout(t, func() {
			err = runVocabularyDeclare(context.Background(), newClient(srv.URL), testSession(srv.URL), "", want, true)
		})
	})
	if err != nil {
		t.Fatalf("a refused read blocked the declaration: %v", err)
	}
	if !wrote {
		t.Error("nothing was written after the read was refused")
	}
	if !strings.Contains(warning, "could not read") || !strings.Contains(warning, "REPLACES") {
		t.Errorf("warning = %q, want it to say the change could not be shown and that this replaces", warning)
	}
}

// TestConfirmEmptyDeclarationIsNotAConfirmRemoval verifies the two opposite
// outcomes are stated in words, not left to the flag names.
func TestConfirmEmptyDeclarationIsNotAConfirmRemoval(t *testing.T) {
	out := captureStderr(t, func() {
		_ = confirmVocabularyDeclare("s-1", &agentpb.MemoryVocabulary{}, false)
	})
	for _, want := range []string{"EMPTY", "turned OFF", "NOT a removal", "jnh vocabulary remove --scope s-1"} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt = %q, want it to contain %q", out, want)
		}
	}

	// A declaration carrying relation types but no classes is empty by the
	// platform's rule, and the prompt says so rather than describing it as a
	// vocabulary that will classify.
	relationsOnly := &agentpb.MemoryVocabulary{RelationTypes: []*agentpb.RelationType{{Name: "WORKS_AT"}}}
	out = captureStderr(t, func() { _ = confirmVocabularyDeclare("s-1", relationsOnly, false) })
	if !strings.Contains(out, "no entity classes") {
		t.Errorf("prompt = %q, want it to explain that relation types alone are an empty vocabulary", out)
	}
}

// TestConfirmRemoveNamesWhatResolvesAfterwards verifies a removal reports the
// OUTCOME rather than the operation, which is the only thing that distinguishes
// it from declaring an empty vocabulary.
func TestConfirmRemoveNamesWhatResolvesAfterwards(t *testing.T) {
	cases := []struct {
		name       string
		scope      string
		enterprise string
		want       []string
	}{
		{
			name:       "scope inherits something",
			scope:      "s-1",
			enterprise: `{"declaration":{"entityClasses":[{"name":"Person"},{"name":"Org"}]},"resolved":{"entityClasses":[{"name":"Person"},{"name":"Org"}]}}`,
			want:       []string{"inherits the enterprise default", "Person, Org", "NOT the same as turning classification off", "--none"},
		},
		{
			name:       "scope inherits nothing",
			scope:      "s-1",
			enterprise: `{}`,
			want:       []string{"resolves NOTHING", "the enterprise declares no vocabulary either"},
		},
		{
			name:       "the enterprise default itself",
			scope:      "",
			enterprise: `{}`,
			want:       []string{"every scope that inherits the default resolves NOTHING", "A scope with its own declaration is unaffected"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.enterprise)
			}))
			defer srv.Close()
			out := captureStderr(t, func() {
				_ = confirmVocabularyRemove(context.Background(), newClient(srv.URL), testSession(srv.URL), tc.scope)
			})
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("prompt = %q, want it to contain %q", out, want)
				}
			}
		})
	}
}

// TestRemoveDoesNotClaimARemovalThatDidNotHappen verifies the one thing the
// platform cannot tell a caller on its own.
//
// The removal is a Spanner key delete, so removing a declaration that was never
// there is a no-op that answers exactly as a real removal does. Reporting
// "removed" off the back of that response would be the CLI inventing an event.
// Finding nothing is reported as nothing, and is NOT an error: a script re-running
// a removal is asking for a state, not for an event.
func TestRemoveDoesNotClaimARemovalThatDidNotHappen(t *testing.T) {
	resetPresentation(t)
	var deletes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes++
		}
		fmt.Fprint(w, `{}`) // no declaration: the level declares nothing
	}))
	defer srv.Close()

	var err error
	out := captureStdout(t, func() {
		err = runVocabularyRemove(context.Background(), newClient(srv.URL), testSession(srv.URL), "s-1", true)
	})
	if err != nil {
		t.Fatalf("removing a declaration that is not there failed: %v; re-running a script must not break", err)
	}
	if !strings.Contains(out, "Nothing to remove") {
		t.Errorf("output = %q, want it to say there was nothing to remove", out)
	}
	if strings.Contains(out, "Removed the vocabulary declaration") {
		t.Errorf("output = %q, claimed a removal that did not happen", out)
	}
	if deletes != 0 {
		t.Errorf("issued %d deletes for a level that declares nothing", deletes)
	}
}

// TestRemoveProceedsWhenTheReadIsRefused verifies the pre-read is a courtesy, not
// a precondition: the permission to remove and the permission to read are held
// independently.
func TestRemoveProceedsWhenTheReadIsRefused(t *testing.T) {
	resetPresentation(t)
	var deletes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes++
			fmt.Fprint(w, `{}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"caller lacks the agent.vocabulary:read permission"}`)
	}))
	defer srv.Close()

	var err error
	warning := captureStderr(t, func() {
		_ = captureStdout(t, func() {
			err = runVocabularyRemove(context.Background(), newClient(srv.URL), testSession(srv.URL), "s-1", true)
		})
	})
	if err != nil {
		t.Fatalf("a refused read blocked the removal: %v", err)
	}
	if deletes != 1 {
		t.Errorf("deletes = %d, want the removal to have gone ahead", deletes)
	}
	if !strings.Contains(warning, "removing anyway") {
		t.Errorf("warning = %q, want it to say the read failed and the removal proceeded", warning)
	}
}

// TestNodeListingShowsTheClassOnlyWhenThereIsOne verifies the read half of a
// vocabulary: after declaring one, the node listing is where a caller sees
// whether formation actually classified anything.
//
// The class is a different thing from the label, which is the trap the ontology
// change was written to fix: the label holds the entity's NAME ("Admon"), so a
// listing showing only the label looks fully populated while carrying no class at
// all. An untyped listing must still render exactly as it did before classes
// existed, since every node written before a vocabulary reads as untyped.
func TestNodeListingShowsTheClassOnlyWhenThereIsOne(t *testing.T) {
	resetPresentation(t)
	untyped := []*agentpb.GraphNode{{NodeId: "n1", Label: "Admon"}}
	typed := []*agentpb.GraphNode{{NodeId: "n1", Label: "Admon", NodeType: "Person"}}

	if got := publishedNames(classedIf(untyped, nodeView)); contains(got, "nodeType") {
		t.Errorf("columns = %v, want no class column when no node carries one", got)
	}
	if got := publishedNames(classedIf(typed, nodeView)); !contains(got, "nodeType") {
		t.Errorf("columns = %v, want the class column when a node carries one", got)
	}

	// The label is not the class. A rendering that showed one as the other would
	// read as classified when nothing is.
	out := captureStdout(t, func() {
		v := classedIf(typed, nodeView)
		if err := printListing(v, typed, &agentpb.InspectMemoryResponse{}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	if !strings.Contains(out, "CLASS") || !strings.Contains(out, "Person") {
		t.Errorf("output = %q, want a CLASS column carrying the entity class", out)
	}
	if !strings.Contains(out, "LABEL") || !strings.Contains(out, "Admon") {
		t.Errorf("output = %q, want the label kept alongside it", out)
	}

	// A projection keeps the field whatever the rows hold: `nodeType` is a
	// published name, so it must not come and go with the data.
	pres = presentation{format: FormatTable, fields: []string{"nodeType"}}
	if got := publishedNames(classedIf(untyped, nodeView)); !contains(got, "nodeType") {
		t.Errorf("columns = %v, want --fields nodeType honoured on an untyped listing", got)
	}
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// TestVocabularyAPIKeyRefusalFollowsPermissionClass verifies the two writes refuse
// locally under a key and the read does not.
//
// agent.vocabulary:manage is management-class and can appear in no key's
// scope, so no widening would make a declare succeed. agent.vocabulary:read is
// not, and refusing the read would take away something the platform grants.
func TestVocabularyAPIKeyRefusalFollowsPermissionClass(t *testing.T) {
	resetPresentation(t)
	// An unreachable endpoint: a command that gets past the local guard fails on
	// transport, which is how the test tells "refused locally" from "sent".
	params.APIKey = "jennah_sk_test"
	params.Endpoint = "http://127.0.0.1:1"
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })

	cases := []struct {
		name        string
		args        []string
		wantRefusal bool
	}{
		{"declare", []string{"declare", "--class", "Person=a human", "--yes"}, true},
		{"declare none", []string{"declare", "--none", "--yes"}, true},
		{"remove", []string{"remove", "--yes"}, true},
		{"get", []string{"get"}, false},
		{"get at a scope", []string{"get", "--scope", "s-1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := VocabularyCmd()
			cmd.SetArgs(tc.args)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err := cmd.Execute()
			if err == nil {
				t.Fatal("want an error (nothing here can reach the endpoint)")
			}
			var refusal *cliError
			got := errors.As(err, &refusal) && refusal.Reason() == ReasonManagementByKey
			if got != tc.wantRefusal {
				t.Fatalf("management-by-key refusal = %v, want %v (err: %v)", got, tc.wantRefusal, err)
			}
		})
	}
}

// TestVocabularyTreeSharesOneLevelFlag verifies the level is chosen in exactly one
// way, on every subcommand. Two mechanisms would be two contracts, and the one
// that got it wrong would target the enterprise default by accident.
func TestVocabularyTreeSharesOneLevelFlag(t *testing.T) {
	cmd := VocabularyCmd()
	if cmd.PersistentFlags().Lookup("scope") == nil {
		t.Fatal("the vocabulary parent declares no --scope flag")
	}
	want := map[string]bool{"get": false, "declare": false, "remove": false}
	for _, sub := range cmd.Commands() {
		if _, ok := want[sub.Name()]; !ok {
			t.Errorf("unexpected subcommand %q", sub.Name())
			continue
		}
		want[sub.Name()] = true
		if sub.Flags().Lookup("scope") != nil && sub.Flags().Lookup("scope") != cmd.PersistentFlags().Lookup("scope") {
			t.Errorf("%q declares its own --scope, shadowing the shared one", sub.Name())
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("no %q subcommand", name)
		}
	}
	// A vocabulary is typed often enough to earn a short spelling.
	if len(cmd.Aliases) == 0 || cmd.Aliases[0] != "vocab" {
		t.Errorf("aliases = %v, want vocab", cmd.Aliases)
	}
}

// TestDeclareNamingNothingSendsNothing verifies the forgotten-argument guard holds
// at the command level, where it matters: the refusal must come before a session
// is even resolved, so no request can escape.
func TestDeclareNamingNothingSendsNothing(t *testing.T) {
	resetPresentation(t)
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	params.APIKey, params.Endpoint = "jennah_sk_test", srv.URL
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })

	cmd := VocabularyCmd()
	cmd.SetArgs([]string{"declare", "--yes"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()

	var refusal *cliError
	if !errors.As(err, &refusal) || refusal.Reason() != ReasonEmptyInput {
		t.Fatalf("err = %v, want a %s refusal", err, ReasonEmptyInput)
	}
	if requests != 0 {
		t.Errorf("made %d requests for a declaration that named nothing", requests)
	}
	if !strings.Contains(refusal.hint, "--none") {
		t.Errorf("hint = %q, want it to name the flag that turns classification off deliberately", refusal.hint)
	}
}
