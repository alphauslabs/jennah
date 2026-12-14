package subcmds

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// writeGraphDoc writes a --graph-json document to a temporary file.
func writeGraphDoc(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "graph.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

// TestReadGraphDocument pins the document reader: a file and standard input both
// work, both protojson spellings are read, and everything that is not a
// GraphQuery is refused locally rather than sent or trimmed to fit.
func TestReadGraphDocument(t *testing.T) {
	const valid = `{"start":{"label":"Person"},"steps":[{"relationship_type":"WORKS_AT","node":{"label":"Company"}}],"limit":5}`
	const camel = `{"start":{"label":"Person"},"steps":[{"relationshipType":"WORKS_AT","direction":"GRAPH_DIRECTION_ANY"}]}`

	t.Run("file", func(t *testing.T) {
		g, err := readGraphDocument(writeGraphDoc(t, valid), nil)
		if err != nil {
			t.Fatalf("readGraphDocument = %v", err)
		}
		if g.GetStart().GetLabel() != "Person" || g.GetSteps()[0].GetRelationshipType() != "WORKS_AT" ||
			g.GetSteps()[0].GetNode().GetLabel() != "Company" || g.GetLimit() != 5 {
			t.Errorf("parsed %v, want the document's traversal", g)
		}
	})
	t.Run("stdin", func(t *testing.T) {
		g, err := readGraphDocument("-", strings.NewReader(valid))
		if err != nil {
			t.Fatalf("readGraphDocument = %v", err)
		}
		if g.GetStart().GetLabel() != "Person" {
			t.Errorf("parsed %v, want the traversal read from stdin", g)
		}
	})
	t.Run("camel spelling", func(t *testing.T) {
		g, err := readGraphDocument("-", strings.NewReader(camel))
		if err != nil {
			t.Fatalf("readGraphDocument = %v", err)
		}
		st := g.GetSteps()[0]
		if st.GetRelationshipType() != "WORKS_AT" || st.GetDirection() != agentpb.GraphDirection_GRAPH_DIRECTION_ANY {
			t.Errorf("parsed %v, want the camelCase fields read", st)
		}
	})

	for _, tc := range []struct {
		name, body string
		want       []string // substrings the refusal carries, message and hint
	}{
		// The case strictness exists for: a typo would otherwise drop the anchor's
		// label and match every node.
		{"misspelled field", `{"start":{"lable":"Person"}}`, []string{"lable", "update jnh"}},
		{"wrapped request", `{"graph":{"start":{"label":"Person"}}}`, []string{"graph", "not a whole request"}},
		{"not json", `start: {label: Person}`, []string{"not a GraphQuery"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readGraphDocument("-", strings.NewReader(tc.body))
			var refusal *cliError
			if !errors.As(err, &refusal) {
				t.Fatalf("error = %v, want a local refusal", err)
			}
			full := err.Error() + " " + refusal.hint
			for _, w := range tc.want {
				if !strings.Contains(full, w) {
					t.Errorf("refusal %q does not mention %q", full, w)
				}
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		if _, err := readGraphDocument(filepath.Join(t.TempDir(), "absent.json"), nil); err == nil {
			t.Fatal("want an error for a file that does not exist")
		}
	})
}

// TestQueryGraphSection verifies a traversal is a section in its own right: alone
// it is a whole query, beside the others it joins them, and --filter beside it is
// refused rather than applied to some sections and not others.
func TestQueryGraphSection(t *testing.T) {
	graph := &agentpb.GraphQuery{Start: &agentpb.GraphNodeMatch{Label: "Person"}}

	in, err := buildQueryMemoryRequest("", 10, 0, graph, nil, nil, timeBounds{})
	if err != nil {
		t.Fatalf("graph-only: buildQueryMemoryRequest = %v", err)
	}
	if in.GetGraph().GetStart().GetLabel() != "Person" {
		t.Errorf("graph-only: graph section = %v, want the traversal", in.GetGraph())
	}
	if in.GetSemantic() != nil || in.GetLog() != nil {
		t.Errorf("graph-only: request carries semantic=%v log=%v, want only the graph", in.GetSemantic(), in.GetLog())
	}

	in, err = buildQueryMemoryRequest("where is the office", 10, 20, graph, nil, nil, timeBounds{})
	if err != nil {
		t.Fatalf("all three: buildQueryMemoryRequest = %v", err)
	}
	if in.GetSemantic() == nil || in.GetLog() == nil || in.GetGraph() == nil {
		t.Errorf("all three: request = %v, want every section", in)
	}

	// Refused with or without other sections: the promise --filter breaks is the
	// same either way.
	for _, text := range []string{"", "where is the office"} {
		_, err = buildQueryMemoryRequest(text, 10, 0, graph, nil, []string{"session=s-991"}, timeBounds{})
		var refusal *cliError
		if !errors.As(err, &refusal) || refusal.reason != ReasonConflictingFlags {
			t.Fatalf("text=%q: error = %v, want a conflicting-flags refusal", text, err)
		}
		if !strings.Contains(refusal.hint, "steps[].node.metadata") {
			t.Errorf("text=%q: hint = %q, want it to say where graph tags go", text, refusal.hint)
		}
	}
}

// TestQueryGraphDocumentRefusedBeforeCredentials verifies a bad document fails
// the command with no session and no request: the read precedes session().
func TestQueryGraphDocumentRefusedBeforeCredentials(t *testing.T) {
	resetPresentation(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("JENNAH_API_KEY", "")
	for _, fam := range []memoryFamily{agentMemoryFamily(), scopeMemoryFamily()} {
		cmd := memoryQueryCmd(fam)
		if cmd.Flags().Lookup("graph-json") == nil {
			t.Fatalf("%s: memory query has no --graph-json flag", fam.arg)
		}
		cmd.SetArgs([]string{"x-1", "--graph-json", writeGraphDoc(t, `{"strat":{}}`)})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "strat") {
			t.Errorf("%s: error = %v, want the document refusal naming the field", fam.arg, err)
		}
	}
}

// TestQueryGraphProjectionRefusedBeforeSending verifies --fields beside a graph
// document is refused by the command itself, not after the platform answered.
func TestQueryGraphProjectionRefusedBeforeSending(t *testing.T) {
	resetPresentation(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("JENNAH_API_KEY", "")
	pres = presentation{format: FormatTable, fields: []string{"n0_id"}}
	cmd := memoryQueryCmd(agentMemoryFamily())
	cmd.SetArgs([]string{"agent-1", "--graph-json", writeGraphDoc(t, `{"start":{}}`)})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	var refusal *cliError
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "graph traversal") {
		t.Fatalf("error = %v, want the graph projection refusal", err)
	}
	if !strings.Contains(refusal.hint, "-o json") {
		t.Errorf("hint = %q, want it to name the structured formats", refusal.hint)
	}
}

func graphRow(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatalf("NewStruct: %v", err)
	}
	return s
}

// TestGraphColumns pins the display order: along the path, a fixed order within
// an element, unknown fields after known ones, and keys naming no element last.
func TestGraphColumns(t *testing.T) {
	rows := []*structpb.Struct{
		// n0 unclassified, so the platform omitted its node_type from this row.
		graphRow(t, map[string]any{
			"n1_id": "acme", "e0_type": "WORKS_AT", "n0_label": "Person", "e1_id": "e-2",
			"n2_id": "tokyo", "n0_id": "alice", "e0_id": "e-1", "e0_valid_at": "2026-01-01T00:00:00Z",
			"e1_type": "LOCATED_IN", "n1_label": "Company", "n2_label": "City",
			"n0_scope": "s-1", "n10_id": "far", "e0_weight": 1, "total": 3,
		}),
		graphRow(t, map[string]any{"n0_id": "bob", "n0_node_type": "Employee"}),
	}
	want := []string{
		"n0_id", "n0_label", "n0_node_type", "n0_scope",
		"e0_id", "e0_type", "e0_valid_at", "e0_weight",
		"n1_id", "n1_label",
		"e1_id", "e1_type",
		"n2_id", "n2_label",
		"n10_id",
		"total",
	}
	if got := graphColumns(rows); !equalStrings(got, want) {
		t.Errorf("graphColumns =\n %v\nwant\n %v", got, want)
	}
	// Order is a function of the key set alone.
	if got := graphColumns([]*structpb.Struct{rows[1], rows[0]}); !equalStrings(got, want) {
		t.Errorf("graphColumns depends on row order: %v", got)
	}
	for _, key := range []string{"total", "x0_id", "n_id", "n01_id", "n0_", "nx_id"} {
		if _, _, ok := graphBinding(key); ok {
			t.Errorf("graphBinding(%q) = ok, want it not to name an element", key)
		}
	}
}

// TestPrintMemoryQueryGraph pins the graph section in every format.
func TestPrintMemoryQueryGraph(t *testing.T) {
	paths := &agentpb.GraphResult{Rows: []*structpb.Struct{
		graphRow(t, map[string]any{"n0_id": "alice", "n0_label": "Person", "e0_id": "e-1", "e0_type": "WORKS_AT", "n1_id": "acme", "n1_label": "Company"}),
		graphRow(t, map[string]any{"n0_id": "bob", "n0_label": "Person", "e0_id": "e-2", "e0_type": "WORKS_AT", "n1_id": "acme", "n1_label": "Company"}),
	}}
	render := func(out *agentpb.QueryMemoryResponse, format Format) string {
		resetPresentation(t)
		pres = presentation{format: format}
		return captureStdout(t, func() {
			if err := printMemoryQuery(out, false, timeBounds{}); err != nil {
				t.Fatalf("printMemoryQuery: %v", err)
			}
		})
	}

	graphOnly := &agentpb.QueryMemoryResponse{Graph: paths}
	const wantTable = "N0_ID  N0_LABEL  E0_ID  E0_TYPE   N1_ID  N1_LABEL\n" +
		"alice  Person    e-1    WORKS_AT  acme   Company\n" +
		"bob    Person    e-2    WORKS_AT  acme   Company\n"
	got := render(graphOnly, FormatTable)
	if got != wantTable {
		t.Errorf("table =\n%s\nwant\n%s", got, wantTable)
	}
	if again := render(graphOnly, FormatTable); again != got {
		t.Error("two renders of the same result differ")
	}

	withSemantic := &agentpb.QueryMemoryResponse{
		Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{{ChunkId: "c-1"}}},
		Graph:    paths,
	}
	got = render(withSemantic, FormatTable)
	if i, j := strings.Index(got, "c-1"), strings.Index(got, "N0_ID"); i < 0 || j < i {
		t.Errorf("output = %q, want the semantic section, then the graph", got)
	}
	if !strings.Contains(got, "\n\nN0_ID") {
		t.Errorf("output = %q, want a section break before the graph", got)
	}

	if got := render(&agentpb.QueryMemoryResponse{Graph: &agentpb.GraphResult{}}, FormatTable); got != "No graph paths.\n" {
		t.Errorf("empty graph = %q, want the empty note", got)
	}

	got = render(graphOnly, FormatNDJSON)
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 2 {
		t.Fatalf("ndjson = %q, want one record per path", got)
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, `{"section":"graph","record":{`) {
			t.Errorf("ndjson line %q, want a graph-tagged record", l)
		}
	}

	got = render(graphOnly, FormatJSON)
	if !strings.Contains(got, `"graph"`) || !strings.Contains(got, `"n0_id": "alice"`) {
		t.Errorf("json = %q, want the response verbatim", got)
	}
}

// TestPrintMemoryQueryProjectionRefusals verifies the two projection refusals stay
// distinct: a graph result refuses its own way even alone, and semantic plus log
// still meets the multi-section refusal it always did.
func TestPrintMemoryQueryProjectionRefusals(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatJSON, fields: []string{"chunkId"}}
	err := printMemoryQuery(&agentpb.QueryMemoryResponse{Graph: &agentpb.GraphResult{}}, false, timeBounds{})
	if err == nil || !strings.Contains(err.Error(), "graph traversal") {
		t.Errorf("graph + --fields: error = %v, want the graph refusal", err)
	}
	err = printMemoryQuery(&agentpb.QueryMemoryResponse{Semantic: &agentpb.SemanticResult{}, Log: &agentpb.LogResult{}}, false, timeBounds{})
	if err == nil || !strings.Contains(err.Error(), "cannot span sections") {
		t.Errorf("semantic + log + --fields: error = %v, want the multi-section refusal", err)
	}
}

// TestQueryHelpDocumentsTheGraphDocument verifies what a caller needs to write a
// traversal is in the help where the flag is offered.
func TestQueryHelpDocumentsTheGraphDocument(t *testing.T) {
	help := memoryQueryCmd(agentMemoryFamily()).Long
	for _, want := range []string{
		"--graph-json",
		"standard input",
		"STRICTLY",
		"not a whole request",
		"steps[].node.metadata",
		"--filter is refused beside",
		"--limit bounds the semantic section only",
		"path order",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("query help does not mention %q", want)
		}
	}
	if strings.Contains(help, "no graph\nsection") || strings.Contains(help, "There is no filter for a graph traversal") {
		t.Error("query help still says the command has no graph section")
	}
}
