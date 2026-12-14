package subcmds

import (
	"errors"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The temporal flags share the CLI's one date vocabulary, and differ only in what
// a bare date means: the END of the day for the as-of pair, the START for --since
// (add-query-temporal-cli).
func TestResolveTimeBoundsSpellings(t *testing.T) {
	loc := time.FixedZone("JST", 9*3600)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, loc)
	for _, tc := range []struct {
		name, in string
		wantAsOf time.Time // as --as-of-valid
		wantFrom time.Time // as --since
	}{
		{"rfc3339", "2026-10-01T09:00:00Z",
			time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC), time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)},
		{"local T", "2026-10-01T09:00:00",
			time.Date(2026, 10, 1, 9, 0, 0, 0, loc), time.Date(2026, 10, 1, 9, 0, 0, 0, loc)},
		{"local minutes", "2026-10-01 09:00",
			time.Date(2026, 10, 1, 9, 0, 0, 0, loc), time.Date(2026, 10, 1, 9, 0, 0, 0, loc)},
		{"bare date", "2026-10-01",
			time.Date(2026, 10, 1, 23, 59, 59, 999999999, loc), time.Date(2026, 10, 1, 0, 0, 0, 0, loc)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb, err := resolveTimeBounds(tc.in, tc.in, tc.in, now)
			if err != nil {
				t.Fatalf("resolveTimeBounds(%q) = %v", tc.in, err)
			}
			if got := tb.asOfValid.AsTime(); !got.Equal(tc.wantAsOf) {
				t.Errorf("--as-of-valid %q = %v, want %v", tc.in, got, tc.wantAsOf)
			}
			if got := tb.asOfTx.AsTime(); !got.Equal(tc.wantAsOf) {
				t.Errorf("--as-of-tx %q = %v, want %v", tc.in, got, tc.wantAsOf)
			}
			if got := tb.since.AsTime(); !got.Equal(tc.wantFrom) {
				t.Errorf("--since %q = %v, want %v", tc.in, got, tc.wantFrom)
			}
		})
	}

	tb, err := resolveTimeBounds("", "", "", now)
	if err != nil || tb.asOfValid != nil || tb.asOfTx != nil || tb.since != nil {
		t.Errorf("no flags = %+v, %v; want every bound nil", tb, err)
	}

	for _, flag := range []string{"--as-of-valid", "--as-of-tx", "--since"} {
		args := map[string]string{flag: "last tuesday"}
		_, err := resolveTimeBounds(args["--as-of-valid"], args["--as-of-tx"], args["--since"], now)
		if err == nil || !strings.Contains(err.Error(), flag) || !strings.Contains(err.Error(), "RFC3339") {
			t.Errorf("%s malformed: error = %v, want it to name the flag and the accepted spellings", flag, err)
		}
	}
}

func ts(t *testing.T, s string) *timestamppb.Timestamp {
	t.Helper()
	return timestamppb.New(mustTime(t, s))
}

// The as-of pair lands on the semantic section and on a graph document that
// carries no bound of its own; --since lands on the log.
func TestBuildQueryMemoryRequestTimeBounds(t *testing.T) {
	valid, tx, since := ts(t, "2026-10-01T00:00:00Z"), ts(t, "2026-10-02T00:00:00Z"), ts(t, "2026-09-01T00:00:00Z")
	tb := timeBounds{asOfValid: valid, asOfTx: tx}

	in, err := buildQueryMemoryRequest("office", 10, 0, nil, nil, nil, tb)
	if err != nil {
		t.Fatalf("text only: %v", err)
	}
	if !in.GetSemantic().GetAsOfValid().AsTime().Equal(valid.AsTime()) || !in.GetSemantic().GetAsOfTx().AsTime().Equal(tx.AsTime()) {
		t.Errorf("text only: semantic = %v, want both bounds", in.GetSemantic())
	}

	in, err = buildQueryMemoryRequest("", 10, 0, &agentpb.GraphQuery{}, nil, nil, tb)
	if err != nil {
		t.Fatalf("graph only: %v", err)
	}
	if !in.GetGraph().GetAsOfValid().AsTime().Equal(valid.AsTime()) || !in.GetGraph().GetAsOfTx().AsTime().Equal(tx.AsTime()) {
		t.Errorf("graph only: graph = %v, want both bounds", in.GetGraph())
	}

	in, err = buildQueryMemoryRequest("office", 10, 0, &agentpb.GraphQuery{}, nil, nil, timeBounds{asOfValid: valid})
	if err != nil {
		t.Fatalf("text and graph: %v", err)
	}
	if !in.GetSemantic().GetAsOfValid().AsTime().Equal(valid.AsTime()) || !in.GetGraph().GetAsOfValid().AsTime().Equal(valid.AsTime()) {
		t.Errorf("text and graph: request = %v, want the same instant on both sections", in)
	}
	if in.GetSemantic().GetAsOfTx() != nil || in.GetGraph().GetAsOfTx() != nil {
		t.Errorf("text and graph: request = %v, want no transaction-time bound", in)
	}

	in, err = buildQueryMemoryRequest("office", 10, 20, nil, nil, nil, timeBounds{asOfValid: valid, since: since})
	if err != nil {
		t.Fatalf("log with since: %v", err)
	}
	if !in.GetLog().GetSince().AsTime().Equal(since.AsTime()) {
		t.Errorf("log with since: log = %v, want since %v", in.GetLog(), since.AsTime())
	}
	// The as-of pair is not a log bound: LogQuery has no valid time.
	if in.GetSemantic().GetAsOfValid() == nil {
		t.Errorf("log with since: semantic = %v, want the as-of bound kept", in.GetSemantic())
	}

	// No flags: nothing temporal on any section, as before.
	in, err = buildQueryMemoryRequest("office", 10, 20, &agentpb.GraphQuery{}, nil, nil, timeBounds{})
	if err != nil {
		t.Fatalf("no flags: %v", err)
	}
	if in.GetSemantic().GetAsOfValid() != nil || in.GetGraph().GetAsOfValid() != nil || in.GetLog().GetSince() != nil {
		t.Errorf("no flags: request = %v, want no time bound anywhere", in)
	}
}

// Every combination the platform would answer silently or ambiguously is refused
// locally, as conflicting flags, before any request.
func TestBuildQueryMemoryRequestTimeBoundRefusals(t *testing.T) {
	valid, tx, since := ts(t, "2026-10-01T00:00:00Z"), ts(t, "2026-10-02T00:00:00Z"), ts(t, "2026-09-01T00:00:00Z")
	for _, tc := range []struct {
		name     string
		text     string
		logLimit int
		graph    *agentpb.GraphQuery
		tb       timeBounds
		wantMsg  string
	}{
		{"as-of-tx alone", "office", 0, nil, timeBounds{asOfTx: tx}, "--as-of-valid"},
		{"as-of with only the log", "", 20, nil, timeBounds{asOfValid: valid}, "--text and/or --graph-json"},
		{"as-of with no section", "", 0, nil, timeBounds{asOfValid: valid}, "no section was requested"},
		{"since without the log", "office", 0, nil, timeBounds{since: since}, "--log-limit"},
		{"document sets the same valid time", "", 0, &agentpb.GraphQuery{AsOfValid: valid}, timeBounds{asOfValid: valid}, "--graph-json"},
		{"document sets a different valid time", "office", 0, &agentpb.GraphQuery{AsOfValid: tx}, timeBounds{asOfValid: valid}, "--graph-json"},
		{"document sets only transaction time", "", 0, &agentpb.GraphQuery{AsOfTx: tx}, timeBounds{asOfValid: valid}, "--graph-json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, err := buildQueryMemoryRequest(tc.text, 10, tc.logLimit, tc.graph, nil, nil, tc.tb)
			var refusal *cliError
			if !errors.As(err, &refusal) || refusal.reason != ReasonConflictingFlags {
				t.Fatalf("error = %v, want a conflicting-flags refusal", err)
			}
			if in != nil {
				t.Errorf("request = %v, want none built", in)
			}
			if !strings.Contains(refusal.Error(), tc.wantMsg) {
				t.Errorf("refusal = %q, want it to mention %q", refusal.Error(), tc.wantMsg)
			}
		})
	}

	// The document conflict carries a hint to set the bound in one place.
	_, err := buildQueryMemoryRequest("", 10, 0, &agentpb.GraphQuery{AsOfValid: valid}, nil, nil, timeBounds{asOfValid: valid})
	var refusal *cliError
	if errors.As(err, &refusal) && !strings.Contains(refusal.hint, "one place") {
		t.Errorf("hint = %q, want it to say to set the bound in one place", refusal.hint)
	}

	// A document's own bounds, with no flags, are sent as written.
	doc := &agentpb.GraphQuery{AsOfValid: valid, AsOfTx: tx}
	in, err := buildQueryMemoryRequest("", 10, 0, doc, nil, nil, timeBounds{})
	if err != nil {
		t.Fatalf("document bounds without flags: %v", err)
	}
	if !in.GetGraph().GetAsOfValid().AsTime().Equal(valid.AsTime()) || !in.GetGraph().GetAsOfTx().AsTime().Equal(tx.AsTime()) {
		t.Errorf("document bounds without flags: graph = %v, want them unchanged", in.GetGraph())
	}
}

// A time-travel read shows each match's validity window and names the instant it
// was read at; the structured formats stay the platform's response.
func TestPrintMemoryQueryTimeTravel(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	start, end := ts(t, "2026-09-01T00:00:00Z"), ts(t, "2026-10-07T10:00:53Z")
	out := &agentpb.QueryMemoryResponse{Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{
		{ChunkId: "retired", RawContent: "x", Distance: 0.1, ValidAt: start, InvalidAt: end},
		{ChunkId: "current", RawContent: "y", Distance: 0.2, ValidAt: start},
		{ChunkId: "undated", RawContent: "z", Distance: 0.3},
	}}}
	// A bare date resolves to the end of that day; the footer must show the
	// instant that was sent, not the date that was typed.
	tb, err := resolveTimeBounds("2026-10-01", "", "", time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}

	for _, multi := range []bool{false, true} {
		got := captureStdout(t, func() {
			if err := printMemoryQuery(out, multi, tb); err != nil {
				t.Fatalf("printMemoryQuery: %v", err)
			}
		})
		lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
		if !strings.Contains(lines[0], "VALID FROM") || !strings.Contains(lines[0], "VALID TO") {
			t.Fatalf("multi=%v: header = %q, want the validity columns", multi, lines[0])
		}
		if multi != strings.Contains(lines[0], "SCOPE") {
			t.Errorf("multi=%v: header = %q, SCOPE column presence wrong", multi, lines[0])
		}
		row := map[string]string{}
		for _, l := range lines[1:] {
			for _, id := range []string{"retired", "current", "undated"} {
				if strings.Contains(l, " "+id+" ") {
					row[id] = l
				}
			}
		}
		if !strings.Contains(row["retired"], "2026-09-01T00:00:00Z") || !strings.Contains(row["retired"], "2026-10-07T10:00:53Z") {
			t.Errorf("multi=%v: retired row = %q, want both ends", multi, row["retired"])
		}
		if f := strings.Fields(row["current"]); f[len(f)-1] != "-" || !strings.Contains(row["current"], "2026-09-01T00:00:00Z") {
			t.Errorf("multi=%v: current row = %q, want a start and an empty end", multi, row["current"])
		}
		if f := strings.Fields(row["undated"]); f[len(f)-1] != "-" || f[len(f)-2] != "-" {
			t.Errorf("multi=%v: undated row = %q, want both ends empty", multi, row["undated"])
		}
		if last := lines[len(lines)-1]; last != "as of valid 2026-10-01T23:59:59.999999999Z" {
			t.Errorf("multi=%v: footer = %q, want the resolved end-of-day instant", multi, last)
		}
	}

	// Tagged: the window sits before TAGS.
	tagged := &agentpb.QueryMemoryResponse{Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{
		{ChunkId: "c", RawContent: "x", ValidAt: start, Metadata: map[string]string{"kind": "calibration"}},
	}}}
	got := captureStdout(t, func() { _ = printMemoryQuery(tagged, false, tb) })
	if h := strings.Split(got, "\n")[0]; strings.Index(h, "VALID TO") > strings.Index(h, "TAGS") {
		t.Errorf("tagged header = %q, want the validity columns before TAGS", h)
	}

	// An empty time-travel result still says when it was read at.
	got = captureStdout(t, func() {
		_ = printMemoryQuery(&agentpb.QueryMemoryResponse{Semantic: &agentpb.SemanticResult{}}, false, tb)
	})
	if !strings.Contains(got, "No semantic matches as of valid 2026-10-01T23:59:59.999999999Z.") {
		t.Errorf("empty = %q, want the instant in the empty message", got)
	}

	// With a transaction-time bound too, the footer names both.
	both := timeBounds{asOfValid: ts(t, "2026-10-01T00:00:00Z"), asOfTx: ts(t, "2026-10-02T00:00:00Z")}
	got = captureStdout(t, func() { _ = printMemoryQuery(out, false, both) })
	if !strings.Contains(got, "as of valid 2026-10-01T00:00:00Z, as known at 2026-10-02T00:00:00Z") {
		t.Errorf("footer = %q, want both instants", got)
	}

	// Graph only: the footer goes on the graph listing.
	got = captureStdout(t, func() {
		_ = printMemoryQuery(&agentpb.QueryMemoryResponse{Graph: &agentpb.GraphResult{}}, false, both)
	})
	if !strings.Contains(got, "No graph paths as of valid 2026-10-01T00:00:00Z") {
		t.Errorf("graph only = %q, want the instant on the graph listing", got)
	}

	// The structured formats are the response verbatim: no footer, no added keys.
	for _, f := range []Format{FormatJSON, FormatNDJSON} {
		pres = presentation{format: f}
		got := captureStdout(t, func() { _ = printMemoryQuery(out, false, tb) })
		if strings.Contains(got, "as of valid") || strings.Contains(got, "VALID") {
			t.Errorf("%s output = %q, want the verbatim response only", f, got)
		}
	}
}
