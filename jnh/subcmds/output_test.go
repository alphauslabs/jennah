package subcmds

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// testView is a two-column view over a published message, standing in for any
// command's declaration. Using a real message keeps the verbatim path honest:
// protojson has to be able to marshal what the test renders.
var testView = view[*datastorepb.Dataset]{
	id: "datasetId",
	cols: []column[*datastorepb.Dataset]{
		{name: "datasetId", header: "DATASET", value: func(d *datastorepb.Dataset) string { return d.GetDatasetId() }},
		{name: "location", header: "LOCATION", value: func(d *datastorepb.Dataset) string { return d.GetLocation() }},
	},
}

func testRows() []*datastorepb.Dataset {
	return []*datastorepb.Dataset{
		{DatasetId: "ds-a", Location: "us-central1"},
		{DatasetId: "ds-b", Location: "asia-northeast1"},
	}
}

// resetPresentation restores the process-wide flag values and resolved
// presentation after a test, so one test's format cannot leak into the next.
func resetPresentation(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		params.Output, params.Compact, params.Fields = "", false, nil
		pres = presentation{format: FormatTable}
	})
}

func TestResolveOutputPrecedence(t *testing.T) {
	cmd := &cobra.Command{Use: "list"}

	// Nothing set: the human rendering, which is what a person at a terminal
	// gets without configuring anything.
	resetPresentation(t)
	if err := ResolveOutput(cmd); err != nil {
		t.Fatalf("ResolveOutput: %v", err)
	}
	if pres.format != FormatTable {
		t.Fatalf("format = %q, want table by default", pres.format)
	}

	// The environment names the default. This is the channel a harness sets
	// once, and it is what replaces inferring the same thing from a pipe.
	t.Setenv(OutputEnv, "json")
	if err := ResolveOutput(cmd); err != nil {
		t.Fatalf("ResolveOutput: %v", err)
	}
	if pres.format != FormatJSON {
		t.Fatalf("format = %q, want json from $%s", pres.format, OutputEnv)
	}

	// The flag outranks it: an explicit flag is the more specific statement of
	// intent, so a caller can always get a readable answer back out of a session
	// that was configured for a program.
	params.Output = "table"
	if err := ResolveOutput(cmd); err != nil {
		t.Fatalf("ResolveOutput: %v", err)
	}
	if pres.format != FormatTable {
		t.Fatalf("format = %q, want the flag to outrank $%s", pres.format, OutputEnv)
	}
}

func TestResolveOutputNamesTheSourceOfABadValue(t *testing.T) {
	cmd := &cobra.Command{Use: "list"}

	resetPresentation(t)
	params.Output = "yaml"
	err := ResolveOutput(cmd)
	if err == nil {
		t.Fatal("ResolveOutput accepted an unknown format")
	}
	var ce *cliError
	if !errors.As(err, &ce) || ce.Reason() != ReasonUnknownFormat {
		t.Fatalf("err = %v, want a %s refusal", err, ReasonUnknownFormat)
	}
	if !strings.Contains(err.Error(), "--output") {
		t.Fatalf("err = %q, want it to name the flag it came from", err)
	}

	// Same value, other channel: a caller who exported the variable months ago
	// needs to be told which of the two they are looking at.
	params.Output = ""
	t.Setenv(OutputEnv, "yaml")
	err = ResolveOutput(cmd)
	if err == nil || !strings.Contains(err.Error(), OutputEnv) {
		t.Fatalf("err = %v, want it to name $%s", err, OutputEnv)
	}
}

func TestResolveOutputNoStructuredResult(t *testing.T) {
	login := &cobra.Command{
		Use:         "login",
		Annotations: map[string]string{annotationNoStructuredOutput: "true"},
	}

	// Asked for explicitly: refused. The flag is a claim about THIS command, and
	// silently accepting it would let a caller believe json is coming.
	resetPresentation(t)
	params.Output = "json"
	err := ResolveOutput(login)
	if err == nil {
		t.Fatal("a command with no structured result accepted an explicit --output json")
	}
	var ce *cliError
	if !errors.As(err, &ce) || ce.Reason() != ReasonNoStructuredOutput {
		t.Fatalf("err = %v, want a %s refusal", err, ReasonNoStructuredOutput)
	}

	// Inherited from the environment: ignored, not refused. A harness that
	// exports the variable must not thereby break every command in the session
	// that has nothing to encode.
	params.Output = ""
	t.Setenv(OutputEnv, "json")
	if err := ResolveOutput(login); err != nil {
		t.Fatalf("an ambient default broke a command with no structured result: %v", err)
	}
	if pres.format != FormatTable {
		t.Fatalf("format = %q, want the ambient structured default to fall back to table", pres.format)
	}
}

func TestNoStructuredResultIsInherited(t *testing.T) {
	// cobra generates `completion` with one subcommand per shell, so the marking
	// has to be readable from the group. Otherwise `completion bash` would
	// happily accept a format it cannot possibly produce.
	group := &cobra.Command{Use: "completion", Annotations: noStructuredOutput()}
	shell := &cobra.Command{Use: "bash"}
	group.AddCommand(shell)

	resetPresentation(t)
	params.Output = "json"
	if err := ResolveOutput(shell); err == nil {
		t.Fatal("a subcommand of a no-structured-result group accepted --output json")
	}
}

func TestResolveOutputRefusesImpossibleCombinations(t *testing.T) {
	cmd := &cobra.Command{Use: "list"}

	// Two selections at once. -o name already selects the identifier, so
	// combining them is a contradiction rather than a narrowing.
	resetPresentation(t)
	params.Output, params.Fields = "name", []string{"location"}
	if err := ResolveOutput(cmd); err == nil {
		t.Fatal("ResolveOutput accepted -o name with --fields")
	}

	// --compact describes json's indentation and nothing else.
	params.Output, params.Fields = "", nil
	params.Compact, params.Output = true, "table"
	if err := ResolveOutput(cmd); err == nil {
		t.Fatal("ResolveOutput accepted --compact with table output")
	}
	params.Output = "json"
	if err := ResolveOutput(cmd); err != nil {
		t.Fatalf("--compact with json output was refused: %v", err)
	}
}

func TestColumnsForProjection(t *testing.T) {
	resetPresentation(t)

	// No projection: everything the view declares, in its order.
	cols, err := columnsFor(testView)
	if err != nil {
		t.Fatalf("columnsFor: %v", err)
	}
	if len(cols) != 2 {
		t.Fatalf("got %d columns, want the view's 2", len(cols))
	}

	// -o name reduces to the identifier, so a caller need not know what this
	// command calls its id field.
	pres.format = FormatName
	cols, err = columnsFor(testView)
	if err != nil {
		t.Fatalf("columnsFor(-o name): %v", err)
	}
	if len(cols) != 1 || cols[0].name != testView.id {
		t.Fatalf("-o name selected %v, want the identifier %q", publishedNames(testView), testView.id)
	}

	// A view with no identifier refuses -o name rather than guessing which
	// column is the one worth printing.
	noID := view[*datastorepb.Dataset]{cols: testView.cols}
	if _, err := columnsFor(noID); err == nil {
		t.Fatal("-o name was accepted for a view with no identifier")
	}

	// An unknown name is refused, and the refusal lists what is available: an
	// empty column would look like a value the platform did not return.
	pres.format = FormatTable
	pres.fields = []string{"nosuchfield"}
	_, err = columnsFor(testView)
	if err == nil {
		t.Fatal("columnsFor accepted an unpublished field name")
	}
	var ce *cliError
	if !errors.As(err, &ce) || ce.Reason() != ReasonUnknownField {
		t.Fatalf("err = %v, want a %s refusal", err, ReasonUnknownField)
	}
	if !strings.Contains(ce.hint, "datasetId") || !strings.Contains(ce.hint, "location") {
		t.Fatalf("hint = %q, want it to list the published names", ce.hint)
	}

	// Names are matched without regard to case, and the caller's order wins:
	// they asked for these fields in this order.
	pres.fields = []string{"LOCATION", "datasetid"}
	cols, err = columnsFor(testView)
	if err != nil {
		t.Fatalf("columnsFor: %v", err)
	}
	if len(cols) != 2 || cols[0].name != "location" || cols[1].name != "datasetId" {
		t.Fatalf("got %q, want location then datasetId", []string{cols[0].name, cols[1].name})
	}
}

func TestPrintListingTable(t *testing.T) {
	resetPresentation(t)
	out := captureStdout(t, func() {
		if err := printListing(testView, testRows(), &datastorepb.ListDatasetsResponse{}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	if !strings.HasPrefix(out, "DATASET") || !strings.Contains(out, "LOCATION") {
		t.Fatalf("output = %q, want a header row", out)
	}
	if !strings.Contains(out, "ds-a") || !strings.Contains(out, "asia-northeast1") {
		t.Fatalf("output = %q, want both rows", out)
	}
}

func TestNameFormatIsIdentifiersAlone(t *testing.T) {
	resetPresentation(t)
	pres.format = FormatName
	out := captureStdout(t, func() {
		if err := printListing(testView, testRows(), &datastorepb.ListDatasetsResponse{},
			listNotes{empty: "nothing here", truncated: "cut short"}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	if out != "ds-a\nds-b\n" {
		t.Fatalf("output = %q, want the two ids and nothing else (no header, no notes)", out)
	}
}

func TestPrintListingVerbatimWhenNotProjecting(t *testing.T) {
	resetPresentation(t)
	pres.format = FormatJSON
	raw := &datastorepb.ListDatasetsResponse{Datasets: testRows(), NextPageToken: "more"}
	out := captureStdout(t, func() {
		if err := printListing(testView, testRows(), raw, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	// The verbatim form is the whole response, including the fields the view
	// does not publish. That is what makes a table's omissions harmless.
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json output did not parse: %v (%q)", err, out)
	}
	if got["nextPageToken"] != "more" {
		t.Fatalf("output = %q, want the response's own continuation token", out)
	}
}

func TestProjectionSurvivesEveryFormat(t *testing.T) {
	// The same names, the same order, in json and in ndjson: the vocabulary
	// belongs to the command, not to the renderer.
	resetPresentation(t)
	pres.format, pres.fields = FormatJSON, []string{"location"}
	out := captureStdout(t, func() {
		if err := printListing(testView, testRows(), &datastorepb.ListDatasetsResponse{}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	var docs []map[string]string
	if err := json.Unmarshal([]byte(out), &docs); err != nil {
		t.Fatalf("projected json did not parse: %v (%q)", err, out)
	}
	if len(docs) != 2 || docs[0]["location"] != "us-central1" {
		t.Fatalf("projected json = %q, want one object per row keyed by the published name", out)
	}
	if _, ok := docs[0]["datasetId"]; ok {
		t.Fatalf("projected json = %q, want only the requested field", out)
	}

	pres.format = FormatNDJSON
	out = captureStdout(t, func() {
		if err := printListing(testView, testRows(), &datastorepb.ListDatasetsResponse{}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("ndjson printed %d lines, want one per row: %q", len(lines), out)
	}
	for _, line := range lines {
		var rec map[string]string
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("ndjson line did not parse on its own: %v (%q)", err, line)
		}
		if rec["location"] == "" {
			t.Fatalf("ndjson line = %q, want the projected field", line)
		}
	}
}

func TestFieldsSurviveJSON(t *testing.T) {
	// --fields selects WHAT is printed and -o selects HOW, so a narrowed set
	// still encodes as json rather than one flag winning.
	resetPresentation(t)
	pres.format, pres.fields = FormatJSON, []string{"datasetId"}
	out := captureStdout(t, func() {
		if err := printListing(testView, testRows(), &datastorepb.ListDatasetsResponse{}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	var docs []map[string]string
	if err := json.Unmarshal([]byte(out), &docs); err != nil {
		t.Fatalf("projected json did not parse: %v (%q)", err, out)
	}
	if len(docs) != 2 || docs[0]["datasetId"] != "ds-a" {
		t.Fatalf("projected json = %q, want the selected field", out)
	}
	if _, ok := docs[0]["location"]; ok {
		t.Fatalf("projected json = %q, want only what was asked for", out)
	}
}

func TestNDJSONWithoutProjectionIsTheRecordVerbatim(t *testing.T) {
	resetPresentation(t)
	pres.format = FormatNDJSON
	out := captureStdout(t, func() {
		if err := printListing(testView, testRows(), &datastorepb.ListDatasetsResponse{}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("ndjson line did not parse on its own: %v (%q)", err, line)
		}
		// Unprojected, the line is the record as the platform expressed it, so
		// it carries fields the view never declared.
		if rec["location"] == nil {
			t.Fatalf("ndjson line = %q, want the record's own fields", line)
		}
	}
}

func TestNotesAreHumanOnly(t *testing.T) {
	resetPresentation(t)

	// An empty listing explains itself to a reader.
	out := captureStdout(t, func() {
		if err := printListing(testView, nil, &datastorepb.ListDatasetsResponse{},
			listNotes{empty: "No datasets reachable."}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	if !strings.Contains(out, "No datasets reachable.") {
		t.Fatalf("output = %q, want the empty note", out)
	}

	// The same listing under a structured format prints the response and no
	// prose: a note is not something a parser can be handed.
	pres.format = FormatJSON
	out = captureStdout(t, func() {
		if err := printListing(testView, nil, &datastorepb.ListDatasetsResponse{},
			listNotes{empty: "No datasets reachable."}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	if strings.Contains(out, "No datasets reachable.") {
		t.Fatalf("output = %q, want no prose in a structured format", out)
	}
	if err := json.Unmarshal([]byte(out), &map[string]any{}); err != nil {
		t.Fatalf("structured empty listing did not parse: %v (%q)", err, out)
	}
}

func TestPrintRecord(t *testing.T) {
	resetPresentation(t)
	row := testRows()[0]

	out := captureStdout(t, func() {
		if err := printRecord(testView, row, row); err != nil {
			t.Fatalf("printRecord: %v", err)
		}
	})
	// A record reads down the page, not across it.
	if !strings.Contains(out, "DATASET") || !strings.Contains(out, "ds-a") {
		t.Fatalf("output = %q, want label/value rows", out)
	}
	if strings.Count(strings.TrimSuffix(out, "\n"), "\n") != 1 {
		t.Fatalf("output = %q, want one line per field", out)
	}

	pres.format = FormatName
	out = captureStdout(t, func() {
		if err := printRecord(testView, row, row); err != nil {
			t.Fatalf("printRecord: %v", err)
		}
	})
	if out != "ds-a\n" {
		t.Fatalf("output = %q, want the identifier alone", out)
	}
}

func TestCompactIsOneLine(t *testing.T) {
	resetPresentation(t)
	pres.format, pres.compact = FormatJSON, true
	row := testRows()[0]
	out := captureStdout(t, func() {
		if err := printRecord(testView, row, row); err != nil {
			t.Fatalf("printRecord: %v", err)
		}
	})
	if strings.Count(strings.TrimSuffix(out, "\n"), "\n") != 0 {
		t.Fatalf("compact output = %q, want a single line", out)
	}
	if err := json.Unmarshal([]byte(out), &map[string]any{}); err != nil {
		t.Fatalf("compact output did not parse: %v (%q)", err, out)
	}
}

// A multi-line value continues under the value column, and the rows after it stay
// aligned with the rows before it.
func TestPrintRecordIndentsMultiLineValues(t *testing.T) {
	resetPresentation(t)
	v := view[*datastorepb.Dataset]{
		id: "datasetId",
		cols: []column[*datastorepb.Dataset]{
			{name: "datasetId", header: "DATASET", value: func(d *datastorepb.Dataset) string { return d.GetDatasetId() }},
			{name: "description", header: "DESCRIPTION", value: func(d *datastorepb.Dataset) string { return d.GetStatusDetail() }},
			{name: "location", header: "LOCATION", value: func(d *datastorepb.Dataset) string { return d.GetLocation() }},
		},
	}
	row := &datastorepb.Dataset{DatasetId: "ds-a", StatusDetail: "first line\n\n- a bullet\n  indented", Location: "us-central1"}
	out := captureStdout(t, func() {
		if err := printRecord(v, row, row); err != nil {
			t.Fatalf("printRecord: %v", err)
		}
	})
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("got %d lines, want 6:\n%s", len(lines), out)
	}
	col := strings.Index(lines[0], "ds-a")
	if col <= 0 {
		t.Fatalf("no value column in %q", lines[0])
	}
	// Every row's value, and every continuation line, starts at the same column.
	for i, want := range map[int]string{1: "first line", 3: "- a bullet", 4: "  indented", 5: "us-central1"} {
		if got := strings.Index(lines[i], want); got != col {
			t.Errorf("line %d %q: %q starts at column %d, want %d\n%s", i, lines[i], want, got, col, out)
		}
	}
	if strings.TrimSpace(lines[2]) != "" {
		t.Errorf("the blank line in the value is not blank: %q", lines[2])
	}
}

// humanWrite runs chunks through a humanWriter in the given format and returns
// what reached the target, flushed.
func humanWrite(t *testing.T, format Format, chunks ...string) string {
	t.Helper()
	resetPresentation(t)
	pres = presentation{format: format}
	var got bytes.Buffer
	w := &humanWriter{target: func() io.Writer { return &got }}
	for _, c := range chunks {
		if n, err := w.Write([]byte(c)); err != nil || n != len(c) {
			t.Fatalf("Write(%q) = %d, %v", c, n, err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	return got.String()
}

func TestHumanWriterEscapes(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"plain text passes", "ds-a\tus-central1\n", "ds-a\tus-central1\n"},
		{"OSC title sequence", "\x1b]0;pwned\x07", `\x1b]0;pwned\x07`},
		{"clear screen", "\x1b[2J", `\x1b[2J`},
		{"lone CR", "safe\rDANGER\n", `safe\rDANGER` + "\n"},
		{"CR LF is a line ending", "one\r\ntwo\r\n", "one\ntwo\n"},
		{"other C0", "a\x00b\x08c", `a\x00b\x08c`},
		{"DEL", "a\x7fb", `a\x7fb`},
		{"C1 as a rune", "a\u009b2Jb", `a\u009b2Jb`},
		{"8-bit CSI as an invalid byte", "a\x9b2Jb", `a\x9b2Jb`},
		{"bidi override", "abc\u202edef", `abc\u202edef`},
		{"bidi isolate", "x\u2066y\u2069z", `x\u2066y\u2069z`},
		{"Japanese passes", "承認してください", "承認してください"},
		{"Arabic passes", "مرحبا بالعالم", "مرحبا بالعالم"},
		{"truncated rune at end", "ok\xe6\x89", `ok\xe6\x89`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := humanWrite(t, FormatTable, tc.in); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHumanWriterHoldsASplitSequence(t *testing.T) {
	// A rune and a CR LF split across writes must come out as if written whole.
	if got := humanWrite(t, FormatTable, "承"[:2], "承"[2:]+"x\r", "\ny"); got != "承x\ny" {
		t.Errorf("split rune and CR LF: got %q", got)
	}
	if got := humanWrite(t, FormatTable, "a\x1b", "[2J"); got != `a\x1b[2J` {
		t.Errorf("split CSI: got %q", got)
	}
}

func TestHumanWriterEscapesUnderName(t *testing.T) {
	if got := humanWrite(t, FormatName, "id\x1b[2J\n"); got != `id\x1b[2J`+"\n" {
		t.Errorf("-o name: got %q", got)
	}
}

func TestHumanWriterPassesStructuredFormats(t *testing.T) {
	in := "{\"t\":\"\u202e\x9b\"}\r\n"
	for _, f := range []Format{FormatJSON, FormatNDJSON} {
		if got := humanWrite(t, f, in); got != in {
			t.Errorf("%s: got %q, want the bytes unchanged", f, got)
		}
	}
}

func TestHumanWriterPassesProtocolOutput(t *testing.T) {
	resetPresentation(t)
	var got bytes.Buffer
	w := &humanWriter{target: func() io.Writer { return &got }}
	pres = presentation{format: FormatTable, protocol: true}
	frame := "Content-Length: 2\r\n\r\n{}\x1b"
	if _, err := w.Write([]byte(frame)); err != nil {
		t.Fatal(err)
	}
	if got.String() != frame {
		t.Errorf("protocol output: got %q, want it unchanged", got.String())
	}
}

// hostileID carries every class the human writer escapes.
const hostileID = "ds\x1b]0;pwned\x07-\u202eb\rX"

func TestStructuredOutputIsByteIdenticalWithControlCharacters(t *testing.T) {
	resetPresentation(t)
	d := &datastorepb.Dataset{DatasetId: hostileID, Location: "us-central1"}
	b, err := protojson.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := json.Indent(&want, b, "", "  "); err != nil {
		t.Fatal(err)
	}
	want.WriteByte('\n')

	pres = presentation{format: FormatJSON}
	got := captureStdout(t, func() {
		if err := printProto(d); err != nil {
			t.Fatal(err)
		}
	})
	if got != want.String() {
		t.Errorf("-o json changed:\n got %q\nwant %q", got, want.String())
	}
}

func TestTableRecordEscapesControlCharacters(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	d := &datastorepb.Dataset{DatasetId: hostileID, Location: "us-central1"}
	got := captureStdout(t, func() {
		if err := printRecord(testView, d, d); err != nil {
			t.Fatal(err)
		}
	})
	if strings.ContainsAny(got, "\x1b\x07\r\u202e") {
		t.Fatalf("raw control characters reached the terminal: %q", got)
	}
	for _, want := range []string{`\x1b]0;pwned\x07`, `\u202e`, `\r`} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q lacks the visible escape %s", got, want)
		}
	}
}

func TestProtocolCommandOutputIsNotEscaped(t *testing.T) {
	resetPresentation(t)
	root := &cobra.Command{Use: "jnh"}
	mcpCmd := &cobra.Command{Use: "mcp", Annotations: protocolOutput()}
	root.AddCommand(mcpCmd)
	if err := ResolveOutput(mcpCmd); err != nil {
		t.Fatal(err)
	}
	if pres.escapes() {
		t.Fatal("a protocol command's output would be escaped")
	}
	frame := "Content-Length: 4\r\n\r\n{\"\x1b\"}"
	got := captureStdout(t, func() { fmt.Fprint(stdout, frame) })
	if got != frame {
		t.Errorf("protocol bytes changed: got %q, want %q", got, frame)
	}
}

func TestTabInAValueKeepsColumnsAligned(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	rows := []*datastorepb.Dataset{
		{DatasetId: "ds\ta", Location: "us-central1"},
		{DatasetId: "ds-b\vx", Location: "asia-northeast1"},
	}
	got := captureStdout(t, func() {
		if err := printListing(testView, rows, nil, listNotes{}); err != nil {
			t.Fatal(err)
		}
	})
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("want a header and two rows, got %q", got)
	}
	// Every row's LOCATION starts in the header's column.
	col := strings.Index(lines[0], "LOCATION")
	for i, l := range lines[1:] {
		if strings.ContainsAny(l, "\t\v") {
			t.Errorf("row %q still carries a cell separator", l)
		}
		if at := strings.Index(l, rows[i].GetLocation()); at != col {
			t.Errorf("row %q: LOCATION at %d, header at %d", l, at, col)
		}
	}
	if !strings.Contains(lines[1], "ds a") || !strings.Contains(lines[2], `ds-b\x0bx`) {
		t.Errorf("values not shown as expected: %q", got)
	}
}

func TestProtocolOutputIsLeafScoped(t *testing.T) {
	root := &cobra.Command{Use: "jnh"}
	mcpCmd := MCPCmd()
	root.AddCommand(mcpCmd)

	var connectCmd *cobra.Command
	for _, sub := range mcpCmd.Commands() {
		if sub.Name() == "connect" {
			connectCmd = sub
			break
		}
	}
	if connectCmd == nil {
		t.Fatal("jnh mcp connect subcommand not found")
	}

	// `jnh mcp -o json` and `jnh mcp -o table` are still refused as protocol output.
	for _, fmtName := range []string{"json", "table"} {
		resetPresentation(t)
		params.Output = fmtName
		err := ResolveOutput(mcpCmd)
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonProtocolOutput {
			t.Fatalf("jnh mcp -o %s err = %v, want %s", fmtName, err, ReasonProtocolOutput)
		}
	}

	// Child setup commands like `jnh mcp connect` do not inherit protocol output.
	resetPresentation(t)
	params.Output = "json"
	if err := ResolveOutput(connectCmd); err != nil {
		t.Fatalf("jnh mcp connect -o json was refused: %v", err)
	}
	if pres.format != FormatJSON || pres.protocol {
		t.Fatalf("jnh mcp connect -o json presentation = %+v, want FormatJSON with protocol=false", pres)
	}

	resetPresentation(t)
	params.Output = "table"
	if err := ResolveOutput(connectCmd); err != nil {
		t.Fatalf("jnh mcp connect -o table was refused: %v", err)
	}
	if pres.format != FormatTable || pres.protocol {
		t.Fatalf("jnh mcp connect -o table presentation = %+v, want FormatTable with protocol=false", pres)
	}
}
