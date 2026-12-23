package subcmds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestAgentMemoryQueryNothingToQuery verifies the guard rejects a query with no
// section requested (neither --text nor --log-limit) before any network/session
// work. The guard runs ahead of session(), so this needs no stored credentials.
func TestAgentMemoryQueryNothingToQuery(t *testing.T) {
	cmd := memoryQueryCmd(agentMemoryFamily())
	cmd.SetArgs([]string{"agent-1"})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true

	err := cmd.Execute()
	if err == nil {
		t.Fatal("want an error when neither --text nor --log-limit is set")
	}
	if !strings.Contains(err.Error(), "nothing to query") {
		t.Fatalf("error = %q, want it to mention \"nothing to query\"", err.Error())
	}
}

// TestQueryFiltersReachEverySection verifies the same filters are attached to
// every section the command requested, and that a section that was not requested
// carries none. One tag, asked once, answered by every memory type the CLI can
// express.
func TestQueryFiltersReachEverySection(t *testing.T) {
	in, err := buildQueryMemoryRequest("where is the office", 10, 20, nil, nil,
		[]string{"session=s-991", "day>=2026-07-01"}, timeBounds{})
	if err != nil {
		t.Fatalf("buildQueryMemoryRequest = error %v", err)
	}
	for _, sec := range []struct {
		name    string
		filters []*agentpb.MetadataFilter
	}{
		{"semantic", in.GetSemantic().GetFilters()},
		{"log", in.GetLog().GetMetadata()},
	} {
		if len(sec.filters) != 2 {
			t.Fatalf("%s section carries %d filters, want both", sec.name, len(sec.filters))
		}
		if sec.filters[0].GetKey() != "session" || sec.filters[0].GetValue() != "s-991" {
			t.Errorf("%s filter[0] = %v, want session=s-991", sec.name, sec.filters[0])
		}
		if got := sec.filters[1].GetOperator(); got != agentpb.MetadataFilter_OPERATOR_GREATER_THAN_OR_EQUAL {
			t.Errorf("%s filter[1] operator = %s, want >=", sec.name, got)
		}
	}

	// Semantic only: the log section is absent, so it holds no filter to be wrong
	// about.
	in, err = buildQueryMemoryRequest("where is the office", 10, 0, nil, nil, []string{"session=s-991"}, timeBounds{})
	if err != nil {
		t.Fatalf("buildQueryMemoryRequest = error %v", err)
	}
	if in.GetLog() != nil {
		t.Error("log section present when --log-limit was not set")
	}
	if len(in.GetSemantic().GetFilters()) != 1 {
		t.Error("semantic section lost its filter")
	}

	// Log only, and the mirror image.
	in, err = buildQueryMemoryRequest("", 10, 20, nil, nil, []string{"session=s-991"}, timeBounds{})
	if err != nil {
		t.Fatalf("buildQueryMemoryRequest = error %v", err)
	}
	if in.GetSemantic() != nil {
		t.Error("semantic section present when --text was not set")
	}
	if len(in.GetLog().GetMetadata()) != 1 {
		t.Error("log section lost its filter")
	}

	// No filters at all: neither section carries an empty list.
	in, err = buildQueryMemoryRequest("where is the office", 10, 20, nil, nil, nil, timeBounds{})
	if err != nil {
		t.Fatalf("buildQueryMemoryRequest = error %v", err)
	}
	if in.GetSemantic().Filters != nil || in.GetLog().Metadata != nil {
		t.Error("an unfiltered query carried a filter list")
	}
}

// TestQueryFilterWithoutASection verifies a filter with nothing to filter is
// refused locally, naming the two flags that request a section. Sending it would
// mean a request whose predicate applies to nothing.
func TestQueryFilterWithoutASection(t *testing.T) {
	_, err := buildQueryMemoryRequest("", 10, 0, nil, nil, []string{"session=s-991"}, timeBounds{})
	var refusal *cliError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a local refusal", err)
	}
	if !strings.Contains(err.Error(), "--text") || !strings.Contains(err.Error(), "--log-limit") {
		t.Errorf("error = %q, want it to name both section flags", err)
	}
	if !strings.Contains(err.Error(), "--filter") {
		t.Errorf("error = %q, want it to say which flag had nothing to narrow", err)
	}
}

// TestParseMetadataFilterSplit pins where the operator split falls, which is the
// whole of the flag's grammar. The split is on the KEY side: a metadata key's
// charset excludes every operator character, so the first occurrence of one is
// the operator and a value carrying `=`, `>` or `:` is data.
func TestParseMetadataFilterSplit(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		key   string
		value string
		op    agentpb.MetadataFilter_Operator
		why   string
	}{
		{"session=s-991", "session", "s-991", agentpb.MetadataFilter_OPERATOR_EQUALS, "equality"},
		{"day<2026-07-01", "day", "2026-07-01", agentpb.MetadataFilter_OPERATOR_LESS_THAN, "less than"},
		{"day<=2026-07-31", "day", "2026-07-31", agentpb.MetadataFilter_OPERATOR_LESS_THAN_OR_EQUAL, "less than or equal"},
		{"day>2026-07-01", "day", "2026-07-01", agentpb.MetadataFilter_OPERATOR_GREATER_THAN, "greater than"},
		{"day>=2026-07-01", "day", "2026-07-01", agentpb.MetadataFilter_OPERATOR_GREATER_THAN_OR_EQUAL, "greater than or equal"},
		// A base64 value pads with '='; a query string is full of them. Both are
		// legal metadata values and neither may re-split.
		{"token=YWJjZA==", "token", "YWJjZA==", agentpb.MetadataFilter_OPERATOR_EQUALS, "a value ending in the base64 pad"},
		{"query=a=1&b=2", "query", "a=1&b=2", agentpb.MetadataFilter_OPERATOR_EQUALS, "a value full of '='"},
		// The ISO-8601 encoding the docs tell callers to use for an ordered
		// comparison: two colons and two dashes, none of them an operator.
		{"asserted>=2026-07-01T09:30:00Z", "asserted", "2026-07-01T09:30:00Z", agentpb.MetadataFilter_OPERATOR_GREATER_THAN_OR_EQUAL, "an ISO-8601 value"},
		// A key carrying an operator character is not a key the platform's charset
		// permits, so it MUST split rather than be read as part of the key: the
		// caller learns the truth from the platform's charset refusal, not from a
		// silent equality on a key that cannot exist.
		{"a>b=c", "a", "b=c", agentpb.MetadataFilter_OPERATOR_GREATER_THAN, "an operator character before the one the caller meant"},
		// The value side may be empty: "this key holds the empty string" is a
		// question the platform can answer.
		{"session=", "session", "", agentpb.MetadataFilter_OPERATOR_EQUALS, "an empty value"},
		// The key is trimmed, on the same terms parseMetadata trims it; the value
		// is not, because it is compared byte-for-byte against what was stored.
		{" session = s-991", "session", " s-991", agentpb.MetadataFilter_OPERATOR_EQUALS, "a padded key"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := parseMetadataFilter(tc.raw)
			if err != nil {
				t.Fatalf("parseMetadataFilter(%q) = error %v (%s)", tc.raw, err, tc.why)
			}
			if got.GetKey() != tc.key || got.GetValue() != tc.value || got.GetOperator() != tc.op {
				t.Errorf("parseMetadataFilter(%q) = %s/%s/%s, want %s/%s/%s (%s)",
					tc.raw, got.GetKey(), got.GetOperator(), got.GetValue(),
					tc.key, tc.op, tc.value, tc.why)
			}
		})
	}
}

// TestParseMetadataFilterRefusals pins what is refused locally, before anything
// is sent.
func TestParseMetadataFilterRefusals(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
		why  string
	}{
		{"session", "no operator", "a pair with no operator at all"},
		{"=s-991", "empty key", "an empty key"},
		{" >=2026-07-01", "empty key", "an empty key with padding"},
		{"session!=s-991", "inequality", "an inequality, which would otherwise split into the key \"session!\""},
		{"session<>s-991", "inequality", "the other inequality spelling, which would otherwise split into the value \">s-991\""},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			_, err := parseMetadataFilter(tc.raw)
			if err == nil {
				t.Fatalf("parseMetadataFilter(%q) = no error, want a refusal (%s)", tc.raw, tc.why)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q (%s)", err, tc.want, tc.why)
			}
		})
	}

	// The inequality refusal is the CLI's own, and carries the reason a repair
	// loop branches on: no spelling of it will ever be accepted.
	_, err := parseMetadataFilter("session!=s-991")
	var refusal *cliError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a local refusal", err)
	}
	if refusal.Reason() != ReasonUnsupportedOperator {
		t.Errorf("reason = %q, want %q", refusal.Reason(), ReasonUnsupportedOperator)
	}
}

// TestParseMetadataFilterLongestMatchFirst verifies `>=` is one operator and not
// `>` followed by a value beginning with `=`. The same for `<=`. A transposition
// here is invisible: both readings parse, and the wrong one silently answers a
// different question.
func TestParseMetadataFilterLongestMatchFirst(t *testing.T) {
	for raw, want := range map[string]agentpb.MetadataFilter_Operator{
		"day>=2026-07-01": agentpb.MetadataFilter_OPERATOR_GREATER_THAN_OR_EQUAL,
		"day<=2026-07-01": agentpb.MetadataFilter_OPERATOR_LESS_THAN_OR_EQUAL,
	} {
		got, err := parseMetadataFilter(raw)
		if err != nil {
			t.Fatalf("parseMetadataFilter(%q) = error %v", raw, err)
		}
		if got.GetOperator() != want {
			t.Errorf("parseMetadataFilter(%q) operator = %s, want %s", raw, got.GetOperator(), want)
		}
		if got.GetValue() != "2026-07-01" {
			t.Errorf("parseMetadataFilter(%q) value = %q, want the date with no leading '='", raw, got.GetValue())
		}
	}
}

// TestMetadataFilterOperatorCoversEverySpelling verifies the mapping is
// exhaustive over the scan table. Without this, adding a spelling to the table
// and forgetting the switch would send OPERATOR_UNSPECIFIED, which the platform
// reads as equality: a wrong answer rather than a refusal.
func TestMetadataFilterOperatorCoversEverySpelling(t *testing.T) {
	for _, token := range metadataFilterOperators {
		op, err := metadataFilterOperator(token)
		if err != nil {
			t.Errorf("metadataFilterOperator(%q) = error %v; the scan table has a spelling the mapping does not", token, err)
			continue
		}
		if op == agentpb.MetadataFilter_OPERATOR_UNSPECIFIED {
			t.Errorf("metadataFilterOperator(%q) = OPERATOR_UNSPECIFIED, which the platform reads as equality", token)
		}
	}
	// And no two spellings map to the same operator, which is what a transposition
	// would look like.
	seen := map[agentpb.MetadataFilter_Operator]string{}
	for _, token := range metadataFilterOperators {
		op, err := metadataFilterOperator(token)
		if err != nil {
			continue
		}
		if prior, dup := seen[op]; dup {
			t.Errorf("%q and %q both map to %s", prior, token, op)
		}
		seen[op] = token
	}
}

// TestParseMetadataFiltersEmptyIsNil verifies a command that was not filtered
// carries no filter list at all rather than an empty one.
func TestParseMetadataFiltersEmptyIsNil(t *testing.T) {
	for _, in := range [][]string{nil, {}} {
		got, err := parseMetadataFilters(in)
		if err != nil {
			t.Fatalf("parseMetadataFilters(%v) = error %v", in, err)
		}
		if got != nil {
			t.Errorf("parseMetadataFilters(%v) = %v, want nil", in, got)
		}
	}
	// One bad pair refuses the whole set: a partially-applied filter list would
	// return a wider result than the caller asked for.
	if _, err := parseMetadataFilters([]string{"session=s-991", "oops"}); err == nil {
		t.Error("want a refusal when one pair of several is malformed")
	}
}

// TestInspectRequestSections verifies inspectRequest includes exactly the
// requested sections, maps --limit onto each section's limit field(s), and only
// carries a log `since` bound when one is supplied (the --tail incremental case).
func TestInspectRequestSections(t *testing.T) {
	// All sections, no since (a plain one-shot full inspect).
	in := inspectRequest(inspectSpec{chunks: true, graph: true, logSec: true, limit: 50})
	if in.GetVectors() == nil {
		t.Error("vectors section missing when --chunks set")
	}
	if g := in.GetGraph(); g == nil {
		t.Error("graph section missing when --graph set")
	} else if g.GetNodeLimit() != 50 || g.GetEdgeLimit() != 50 {
		t.Errorf("graph limits = node:%d edge:%d, want both 50", g.GetNodeLimit(), g.GetEdgeLimit())
	}
	if lg := in.GetLog(); lg == nil {
		t.Error("log section missing when --log set")
	} else if lg.GetSince() != nil {
		t.Error("log carries a since bound when none was supplied")
	}

	// Only the log section, with a since bound (the --tail follow case).
	since := timestamppb.New(mustTime(t, "2026-07-16T00:00:00Z"))
	in = inspectRequest(inspectSpec{logSec: true, limit: 10, since: since})
	if in.GetVectors() != nil {
		t.Error("vectors section present when --chunks not set")
	}
	if in.GetGraph() != nil {
		t.Error("graph section present when --graph not set")
	}
	lg := in.GetLog()
	if lg == nil {
		t.Fatal("log section missing")
	}
	if !lg.GetSince().AsTime().Equal(since.AsTime()) {
		t.Errorf("log since = %v, want the supplied timestamp", lg.GetSince())
	}
}

// TestInspectRequestPageTokens verifies a token is sent only when the walk holds
// one. A first page must carry no token at all: sending an empty one would be
// indistinguishable from a token the backend cannot interpret, which it rejects
// rather than treating as "start over".
func TestInspectRequestPageTokens(t *testing.T) {
	in := inspectRequest(inspectSpec{chunks: true, graph: true, logSec: true, limit: 50})
	if in.GetVectors().GetPageToken() != "" {
		t.Error("vectors section carries a page token on a first page")
	}
	if in.GetLog().GetPageToken() != "" {
		t.Error("log section carries a page token on a first page")
	}
	if in.GetGraph().GetNodePageToken() != "" {
		t.Error("graph section carries a node_page_token on a first page")
	}
	if in.GetGraph().GetEdgePageToken() != "" {
		t.Error("graph section carries an edge_page_token on a first page")
	}
	if in.GetAsOf() != nil {
		t.Error("request carries as_of when the walk is not pinned")
	}

	asOf := timestamppb.New(mustTime(t, "2026-07-31T00:00:00Z"))
	in = inspectRequest(inspectSpec{
		chunks: true, graph: true, logSec: true, limit: 50,
		chunkToken: "ct", nodeToken: "nt", edgeToken: "et", logToken: "lt",
		asOf: asOf,
	})
	if in.GetVectors().GetPageToken() != "ct" {
		t.Errorf("vectors page token = %q, want the supplied token", in.GetVectors().GetPageToken())
	}
	if in.GetGraph().GetNodePageToken() != "nt" || in.GetGraph().GetEdgePageToken() != "et" {
		t.Errorf("graph tokens = %q/%q, want the supplied node/edge tokens", in.GetGraph().GetNodePageToken(), in.GetGraph().GetEdgePageToken())
	}
	if in.GetLog().GetPageToken() != "lt" {
		t.Errorf("log page token = %q, want the supplied token", in.GetLog().GetPageToken())
	}
	if !in.GetAsOf().AsTime().Equal(asOf.AsTime()) {
		t.Errorf("as_of = %v, want the pinned read timestamp", in.GetAsOf())
	}
}

// TestInspectRequestGraphListingLimits verifies the per-listing limit override
// that lets a walk finish edges after nodes are exhausted: the finished listing
// is held to a single (discarded) row rather than dropped from the request,
// since dropping it would restart it at its first page.
func TestInspectRequestGraphListingLimits(t *testing.T) {
	in := inspectRequest(inspectSpec{graph: true, limit: 50, nodeLimit: 1, edgeToken: "et"})
	g := in.GetGraph()
	if g == nil {
		t.Fatal("graph section missing")
	}
	if g.GetNodeLimit() != 1 {
		t.Errorf("node limit = %d, want 1 for an exhausted node listing", g.GetNodeLimit())
	}
	if g.GetEdgeLimit() != 50 {
		t.Errorf("edge limit = %d, want the full --limit for the listing still walking", g.GetEdgeLimit())
	}
}

// TestInspectAllAndTailMutuallyExclusive verifies the guard rejects --all with
// --tail before any session work: one walks the store to its end, the other
// follows it forward, and combining them has no coherent meaning.
func TestInspectAllAndTailMutuallyExclusive(t *testing.T) {
	cmd := memoryInspectCmd(agentMemoryFamily())
	cmd.SetArgs([]string{"agent-1", "--all", "--tail"})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true

	err := cmd.Execute()
	if err == nil {
		t.Fatal("want an error when both --all and --tail are set")
	}
	if !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("error = %q, want it to say the flags are mutually exclusive", err.Error())
	}
}

// TestInspectRefusesAFilter verifies the flag a caller will reach for after
// learning it on `query` is answered with an explanation rather than "unknown
// flag": inspect enumerates and the platform takes no predicate on it, so the
// message says which command the predicate belongs to. The refusal is local and
// precedes any session work.
func TestInspectRefusesAFilter(t *testing.T) {
	cmd := memoryInspectCmd(scopeMemoryFamily())
	cmd.SetArgs([]string{"scope-1", "--filter", "session=s-991"})
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true

	err := cmd.Execute()
	var refusal *cliError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a local refusal", err)
	}
	if !strings.Contains(err.Error(), "enumerates") {
		t.Errorf("error = %q, want it to say inspect takes no predicate", err)
	}
	if !strings.Contains(refusal.hint, "query --filter") {
		t.Errorf("hint = %q, want it to point at the command that does narrow", refusal.hint)
	}
	// Hidden, because a flag that never works has no business in the help.
	if f := cmd.Flags().Lookup("filter"); f == nil || !f.Hidden {
		t.Error("want --filter declared but hidden on inspect")
	}
}

// TestTailIgnoresTagsInTheDedupKey verifies tags ride WITH their item and take no
// part in the (id, updated-at) de-duplication key. If they did, a workspace that
// re-tagged a row without touching it would see the row again, and --tail would
// report a write that never happened.
func TestTailIgnoresTagsInTheDedupKey(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	seen := map[string]bool{}
	ts := timestamppb.New(mustTime(t, "2026-08-24T09:00:00Z"))
	first := &agentpb.GraphNode{NodeId: "n-1", Label: "A", UpdatedAt: ts, Metadata: map[string]string{"session": "s-1"}}
	retagged := &agentpb.GraphNode{NodeId: "n-1", Label: "A", UpdatedAt: ts, Metadata: map[string]string{"session": "s-2"}}

	out := captureStdout(t, func() {
		printNewRow("node", first.GetNodeId(), first.GetUpdatedAt(), first, seen)
		printNewRow("node", retagged.GetNodeId(), retagged.GetUpdatedAt(), retagged, seen)
	})
	if n := strings.Count(out, "\n"); n != 1 {
		t.Fatalf("printed %d lines, want 1: differing tags at the same (id, updated-at) must not re-surface the row: %q", n, out)
	}
	// And the tags that did print are the row's own, carried whole.
	if !strings.Contains(out, `"session":"s-1"`) {
		t.Errorf("output = %q, want the row's tags to ride with it", out)
	}
}

// TestPrintNewRowDedup verifies printNewRow prints a row (tagged with its
// section) only the first time its id is seen, and skips rows whose id is
// absent: the de-duplication that lets --tail follow vectors/graph by id.
func TestPrintNewRowDedup(t *testing.T) {
	seen := map[string]bool{}
	row := &agentpb.VectorChunkInfo{ChunkId: "c1", RawContent: "hello"}
	out := captureStdout(t, func() {
		printNewRow("chunk", row.GetChunkId(), nil, row, seen)
		printNewRow("chunk", row.GetChunkId(), nil, row, seen) // same id: must not reprint
		printNewRow("chunk", "", nil, &agentpb.VectorChunkInfo{RawContent: "no id"}, seen)
	})
	if n := strings.Count(out, "\n"); n != 1 {
		t.Fatalf("printed %d lines, want 1 (one new row, one dup, one id-less): %q", n, out)
	}
	if !strings.HasPrefix(out, "chunk") || !strings.Contains(out, `"chunkId":"c1"`) {
		t.Errorf("output = %q, want it tagged \"chunk\" and carrying the row", out)
	}
	if len(seen) == 0 {
		t.Error("first row was not recorded as seen")
	}
}

// TestPrintNewRowResurfacesOnUpdate verifies that a row whose id was already
// seen re-surfaces when its updatedAt changes (the tail dedup key is
// (id, updatedAt)), while an identical (id, updatedAt) repeat stays suppressed.
func TestPrintNewRowResurfacesOnUpdate(t *testing.T) {
	seen := map[string]bool{}
	t1 := timestamppb.New(mustTime(t, "2026-07-16T00:00:00Z"))
	t2 := timestamppb.New(mustTime(t, "2026-07-16T00:00:05Z"))
	v1 := &agentpb.GraphNode{NodeId: "n1", Label: "A", UpdatedAt: t1}
	v2 := &agentpb.GraphNode{NodeId: "n1", Label: "B", UpdatedAt: t2}
	out := captureStdout(t, func() {
		printNewRow("node", v1.GetNodeId(), v1.GetUpdatedAt(), v1, seen)
		printNewRow("node", v1.GetNodeId(), v1.GetUpdatedAt(), v1, seen) // same id+updatedAt: suppressed
		printNewRow("node", v2.GetNodeId(), v2.GetUpdatedAt(), v2, seen) // same id, newer updatedAt: re-surfaces
	})
	if n := strings.Count(out, "\n"); n != 2 {
		t.Fatalf("printed %d lines, want 2 (initial write + re-write; the exact repeat suppressed): %q", n, out)
	}
	if !strings.Contains(out, `"label":"A"`) || !strings.Contains(out, `"label":"B"`) {
		t.Errorf("output = %q, want both the original and re-written row", out)
	}
}

// TestPrintNewRowSectionScopesTheKey verifies two listings that happen to share
// an id do not suppress each other. The append-only log dedupes on id alone (it
// has no updated-at), so without the section in the key a chunk and a step with
// the same id would collide.
func TestPrintNewRowSectionScopesTheKey(t *testing.T) {
	seen := map[string]bool{}
	out := captureStdout(t, func() {
		printNewRow("chunk", "x1", nil, &agentpb.VectorChunkInfo{ChunkId: "x1"}, seen)
		printNewRow("log", "x1", nil, &agentpb.ExecutionLogStep{StepId: "x1"}, seen)
	})
	if n := strings.Count(out, "\n"); n != 2 {
		t.Fatalf("printed %d lines, want 2: a shared id across sections must not suppress: %q", n, out)
	}
}

// TestRenderMetadataSortsAndEmpties pins the two properties the tag cell has to
// hold: keys in sorted order, because a Go map iterates randomly and an unsorted
// cell would differ between two runs over identical data; and nothing at all for
// an absent or empty set, so an untagged row's cell is empty rather than "{}".
func TestRenderMetadataSortsAndEmpties(t *testing.T) {
	got := renderMetadata(map[string]string{"session": "s-991", "day": "2026-08-24", "author": "hr"})
	want := "author=hr, day=2026-08-24, session=s-991"
	if got != want {
		t.Errorf("renderMetadata = %q, want %q", got, want)
	}
	// The same map rendered again is the same string: the sort is what makes this
	// true, and a random-order rendering would fail this only sometimes.
	for i := 0; i < 32; i++ {
		if again := renderMetadata(map[string]string{"session": "s-991", "day": "2026-08-24", "author": "hr"}); again != got {
			t.Fatalf("renderMetadata is not stable across runs: %q then %q", got, again)
		}
	}
	for _, empty := range []map[string]string{nil, {}} {
		if s := renderMetadata(empty); s != "" {
			t.Errorf("renderMetadata(%v) = %q, want the empty string", empty, s)
		}
	}
}

// TestQueryRendersTags verifies a returned item's tags are printed with it, in
// both sections, without a second command.
func TestQueryRendersTags(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	out := &agentpb.QueryMemoryResponse{
		Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{{
			ChunkId:  "c-1",
			Distance: 0.125,
			Metadata: map[string]string{"session": "s-991", "author": "hr"},
		}}},
		Log: &agentpb.LogResult{Steps: []*agentpb.ExecutionLogStep{{
			StepId:   "s-1",
			Metadata: map[string]string{"session": "s-991"},
		}}},
	}
	got := captureStdout(t, func() {
		if err := printMemoryQuery(out, false, timeBounds{}); err != nil {
			t.Fatalf("printMemoryQuery: %v", err)
		}
	})
	if strings.Count(got, "TAGS") != 2 {
		t.Errorf("output = %q, want a TAGS column on both sections", got)
	}
	if !strings.Contains(got, "author=hr, session=s-991") {
		t.Errorf("output = %q, want the match's tags rendered sorted", got)
	}
	if strings.Count(got, "session=s-991") != 2 {
		t.Errorf("output = %q, want the step's tags rendered too", got)
	}
}

// TestInspectRendersTags verifies all four listings print an item's tags. Graph
// tags are the case worth pinning: they are not filterable from the CLI, so
// inspect is the only place a caller sees them.
func TestInspectRendersTags(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	tags := map[string]string{"session": "s-991"}
	out := &agentpb.InspectMemoryResponse{
		Vectors: &agentpb.VectorInspectResult{Chunks: []*agentpb.VectorChunkInfo{
			{ChunkId: "c-1", Metadata: tags},
		}},
		Graph: &agentpb.GraphInspectResult{
			Nodes: []*agentpb.GraphNode{{NodeId: "n-1", Metadata: tags}},
			Edges: []*agentpb.GraphEdge{{EdgeId: "e-1", Metadata: tags}},
		},
		Log: &agentpb.LogResult{Steps: []*agentpb.ExecutionLogStep{{StepId: "s-1", Metadata: tags}}},
	}
	got := captureStdout(t, func() {
		if err := printInspect(out); err != nil {
			t.Fatalf("printInspect: %v", err)
		}
	})
	if n := strings.Count(got, "TAGS"); n != 4 {
		t.Errorf("output = %q, want a TAGS column on all four listings, got %d", got, n)
	}
	if n := strings.Count(got, "session=s-991"); n != 4 {
		t.Errorf("output = %q, want each of the four rows to carry its tag, got %d", got, n)
	}
	// Tags sit BESIDE a graph element's properties, never merged into them: the
	// properties are the typed payload, the tags are the flat index.
	if strings.Contains(got, "PROPERTIES") {
		t.Errorf("output = %q, want the tag column not to have absorbed a properties column", got)
	}
}

// TestTagCellIsTruncatedButTheMapIsNot verifies the split the output contract
// requires: the table cell is a rendering and obeys the same fixed cutoff every
// unbounded cell obeys, while the structured formats carry the tag MAP whole.
func TestTagCellIsTruncatedButTheMapIsNot(t *testing.T) {
	resetPresentation(t)
	wide := map[string]string{}
	for i := 0; i < 12; i++ {
		wide[fmt.Sprintf("key%02d", i)] = strings.Repeat("v", 12)
	}
	out := &agentpb.InspectMemoryResponse{
		Vectors: &agentpb.VectorInspectResult{Chunks: []*agentpb.VectorChunkInfo{
			{ChunkId: "c-1", Metadata: wide},
		}},
	}

	pres = presentation{format: FormatTable}
	table := captureStdout(t, func() {
		if err := printInspect(out); err != nil {
			t.Fatalf("printInspect: %v", err)
		}
	})
	if !strings.Contains(table, "...") {
		t.Errorf("table = %q, want the tag cell truncated at the shared cutoff", table)
	}
	if strings.Contains(table, "key11") {
		t.Errorf("table = %q, want the cell to stop at the cutoff", table)
	}

	// -o json prints the response as the platform expressed it, so every key is
	// there and the map is still a map.
	pres = presentation{format: FormatJSON}
	doc := captureStdout(t, func() {
		if err := printInspect(out); err != nil {
			t.Fatalf("printInspect: %v", err)
		}
	})
	for key := range wide {
		if !strings.Contains(doc, key) {
			t.Fatalf("json = %q, want every tag key; %q is missing", doc, key)
		}
	}
	if strings.Contains(doc, "...") {
		t.Errorf("json = %q, want no truncation in a verbatim format", doc)
	}

	// -o ndjson nests each record verbatim, so the same holds one line at a time.
	pres = presentation{format: FormatNDJSON}
	stream := captureStdout(t, func() {
		if err := printInspect(out); err != nil {
			t.Fatalf("printInspect: %v", err)
		}
	})
	if strings.Contains(stream, "...") || !strings.Contains(stream, "key11") {
		t.Errorf("ndjson = %q, want the whole tag map on the record", stream)
	}
}

// TestUntaggedRendersExactlyAsBefore is the test that keeps this change
// invisible to a workspace that does not use tags. The expected text is the
// rendering as it stood BEFORE a tag column existed: no TAGS header, and every
// other column in the same order and the same width.
func TestUntaggedRendersExactlyAsBefore(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	ts := timestamppb.New(mustTime(t, "2026-08-24T09:00:00Z"))

	query := captureStdout(t, func() {
		err := printMemoryQuery(&agentpb.QueryMemoryResponse{
			Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{
				{ChunkId: "c-1", RawContent: "the office moved to Osaka", Distance: 0.125},
			}},
			Log: &agentpb.LogResult{Steps: []*agentpb.ExecutionLogStep{
				{StepId: "s-1", Timestamp: ts, ToolUsed: "roster.read", ThoughtProcess: "checked the roster", ToolInput: "{}", ToolOutput: "3 members"},
			}},
		}, false, timeBounds{})
		if err != nil {
			t.Fatalf("printMemoryQuery: %v", err)
		}
	})
	wantQuery := "DISTANCE  CHUNK  CONTENT\n" +
		"0.1250    c-1    the office moved to Osaka\n" +
		"\n" +
		"STEP  AT                    TOOL         THOUGHT             INPUT  OUTPUT\n" +
		"s-1   2026-08-24T09:00:00Z  roster.read  checked the roster  {}     3 members\n"
	if query != wantQuery {
		t.Errorf("untagged query rendering changed:\n got %q\nwant %q", query, wantQuery)
	}

	inspect := captureStdout(t, func() {
		err := printInspect(&agentpb.InspectMemoryResponse{
			Vectors: &agentpb.VectorInspectResult{Chunks: []*agentpb.VectorChunkInfo{
				{ChunkId: "c-1", RawContent: "hello", TokenCount: proto.Int64(3), UpdatedAt: ts},
			}},
			Graph: &agentpb.GraphInspectResult{
				Nodes: []*agentpb.GraphNode{{NodeId: "n-1", Label: "Person", UpdatedAt: ts}},
				Edges: []*agentpb.GraphEdge{{EdgeId: "e-1", SourceNodeId: "n-1", TargetNodeId: "n-2", RelationshipType: "WORKS_AT", UpdatedAt: ts}},
			},
			Log: &agentpb.LogResult{Steps: []*agentpb.ExecutionLogStep{{StepId: "s-1", Timestamp: ts, ToolUsed: "t"}}},
		})
		if err != nil {
			t.Fatalf("printInspect: %v", err)
		}
	})
	wantInspect := "CHUNK  CONTENT  TOKENS  TRUNCATED  UPDATED\n" +
		"c-1    hello    3       no         2026-08-24T09:00:00Z\n" +
		"\n" +
		"NODE  LABEL   UPDATED\n" +
		"n-1   Person  2026-08-24T09:00:00Z\n" +
		"\n" +
		"EDGE  SOURCE  RELATIONSHIP  TARGET  UPDATED\n" +
		"e-1   n-1     WORKS_AT      n-2     2026-08-24T09:00:00Z\n" +
		"\n" +
		"STEP  AT                    TOOL  THOUGHT  INPUT  OUTPUT\n" +
		"s-1   2026-08-24T09:00:00Z  t                     \n"
	if inspect != wantInspect {
		t.Errorf("untagged inspect rendering changed:\n got %q\nwant %q", inspect, wantInspect)
	}
}

// TestTagColumnFollowsTheRowsNotTheRequest verifies the column appears when a row
// carries tags and not otherwise, and that a projection always publishes the
// field: the --fields vocabulary is a contract and cannot depend on whether this
// particular result happened to be tagged.
func TestTagColumnFollowsTheRowsNotTheRequest(t *testing.T) {
	resetPresentation(t)
	tagged := []*agentpb.SemanticMatch{{ChunkId: "c-1", Metadata: map[string]string{"a": "1"}}}
	plain := []*agentpb.SemanticMatch{{ChunkId: "c-1"}}
	get := (*agentpb.SemanticMatch).GetMetadata

	pres = presentation{format: FormatTable}
	if got := taggedIf(plain, get, matchView, matchPlainView); len(got.cols) != len(matchPlainView.cols) {
		t.Error("an untagged listing chose the tag-carrying view")
	}
	if got := taggedIf(tagged, get, matchView, matchPlainView); len(got.cols) != len(matchView.cols) {
		t.Error("a tagged listing dropped the tag column")
	}
	// One tagged row among untagged ones is enough: the column belongs to the
	// listing, not to a row.
	mixed := []*agentpb.SemanticMatch{{ChunkId: "c-1"}, {ChunkId: "c-2", Metadata: map[string]string{"a": "1"}}}
	if got := taggedIf(mixed, get, matchView, matchPlainView); len(got.cols) != len(matchView.cols) {
		t.Error("a listing with one tagged row dropped the tag column")
	}

	pres = presentation{format: FormatTable, fields: []string{"metadata"}}
	if got := taggedIf(plain, get, matchView, matchPlainView); len(got.cols) != len(matchView.cols) {
		t.Error("a projection was denied the metadata field on an untagged result")
	}
	got := captureStdout(t, func() {
		if err := printListing(taggedIf(plain, get, matchView, matchPlainView), plain, &agentpb.QueryMemoryResponse{}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	if !strings.Contains(got, "TAGS") {
		t.Errorf("output = %q, want --fields metadata to be honoured on an untagged result", got)
	}
}

// captureStdout runs fn with os.Stdout redirected to a pipe and returns what it
// wrote.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = orig
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read captured stdout: %v", err)
	}
	return string(b)
}

// TestReadRequestProtoDropsAgentID verifies a memory request file cannot
// redirect a write to a workspace other than the one named on the command line:
// agent_instance_id is a route parameter, in either spelling.
func TestReadRequestProtoDropsAgentID(t *testing.T) {
	for _, spelling := range []string{"agent_instance_id", "agentInstanceId"} {
		t.Run(spelling, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "commit.json")
			body := `{"` + spelling + `":"other-agent","vectors":[{"chunk_id":"c-1","raw_content":"hello"}]}`
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			var in agentpb.CommitMemoryRequest
			if err := readRequestProto(path, "agent_instance_id", nil, &in); err != nil {
				t.Fatalf("readRequestProto = error %v", err)
			}
			if in.GetAgentInstanceId() != "" {
				t.Errorf("agent id from the file survived into the request: %q", in.GetAgentInstanceId())
			}
			if got := in.GetVectors(); len(got) != 1 || got[0].GetChunkId() != "c-1" {
				t.Errorf("vector section = %v, want the file's one chunk", got)
			}
		})
	}
}

// TestReadRequestProtoNilEdit verifies the memory surface reads its file without
// the datastore's body rewrite: a `type` key inside a memory request belongs to
// the tenant's own data, not to a column declaration.
func TestReadRequestProtoNilEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "commit.json")
	body := `{"graph":{"edges":[{"edge_id":"e-1","source_node_id":"a","target_node_id":"b",` +
		`"relationship_type":"string","properties":{"type":"string"}}]}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	var in agentpb.CommitMemoryRequest
	if err := readRequestProto(path, "agent_instance_id", nil, &in); err != nil {
		t.Fatalf("readRequestProto = error %v", err)
	}
	edge := in.GetGraph().GetEdges()[0]
	if got := edge.GetRelationshipType(); got != "string" {
		t.Errorf("relationshipType = %q, want %q verbatim", got, "string")
	}
	if got := edge.GetProperties().GetFields()["type"].GetStringValue(); got != "string" {
		t.Errorf("properties.type = %q, want %q verbatim (not expanded to an enum name)", got, "string")
	}
}

// TestLowerCamel pins the route-parameter spelling the CLI strips alongside the
// snake_case one, since dropping only one of the two would let a file redirect a
// write by spelling the field the other way.
func TestLowerCamel(t *testing.T) {
	for in, want := range map[string]string{
		"dataset_id":        "datasetId",
		"agent_instance_id": "agentInstanceId",
		"id":                "id",
	} {
		if got := lowerCamel(in); got != want {
			t.Errorf("lowerCamel(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestParseBoundaryBareDateOpensTheDay pins the reading that separates a
// validity boundary from an expiry ceiling: a bare date is the FIRST instant of
// that day here, and the LAST one for --expires-at. Reusing the expiry parser
// would shift every date-only supersession by almost a day, in a direction
// nothing downstream can detect.
func TestParseBoundaryBareDateOpensTheDay(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)

	got, err := parseBoundary("--valid-at", "2026-08-01", now)
	if err != nil {
		t.Fatalf("parseBoundary = error %v", err)
	}
	want := time.Date(2026, 8, 1, 0, 0, 0, 0, now.Location())
	if !got.AsTime().Equal(want) {
		t.Errorf("boundary = %s, want the start of the day (%s)", got.AsTime(), want)
	}

	expiry, err := parseExpiresAt("2026-08-01", now)
	if err != nil {
		t.Fatalf("parseExpiresAt = error %v", err)
	}
	if !expiry.After(got.AsTime().Add(23 * time.Hour)) {
		t.Errorf("expiry = %s, want the END of the same day; the two readings must not have collapsed", expiry)
	}
}

// TestParseBoundaryAcceptsTheSharedVocabulary verifies a boundary accepts every
// spelling --expires-at does, so the CLI has one date vocabulary rather than two.
func TestParseBoundaryAcceptsTheSharedVocabulary(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	for _, s := range []string{
		"2026-08-01T09:00:00Z",
		"2026-08-01T09:00:00",
		"2026-08-01T09:00",
		"2026-08-01 09:00:00",
		"2026-08-01 09:00",
		"2026-08-01",
	} {
		if _, err := parseBoundary("--valid-at", s, now); err != nil {
			t.Errorf("parseBoundary(%q) = error %v", s, err)
		}
	}
	if _, err := parseBoundary("--valid-at", "last tuesday", now); err == nil {
		t.Error("want an error for an unparseable instant")
	} else if !strings.Contains(err.Error(), "--valid-at") {
		t.Errorf("error = %q, want it to name the flag the value came from", err)
	}
}

// inspectFake is a gateway that records every InspectMemoryRequest and answers
// from a script of pages, the last of which repeats once the script runs out.
type inspectFake struct {
	*httptest.Server
	mu     sync.Mutex
	paths  []string
	sent   []*agentpb.InspectMemoryRequest
	pages  []*agentpb.InspectMemoryResponse
	onSend func()
}

func newInspectFake(t *testing.T, pages ...*agentpb.InspectMemoryResponse) *inspectFake {
	t.Helper()
	if len(pages) == 0 {
		pages = []*agentpb.InspectMemoryResponse{{}}
	}
	f := &inspectFake{pages: pages}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var in agentpb.InspectMemoryRequest
		_ = protojsonUnmarshal.Unmarshal(b, &in)
		f.mu.Lock()
		n := len(f.sent)
		f.paths = append(f.paths, r.URL.Path)
		f.sent = append(f.sent, &in)
		page := f.pages[min(n, len(f.pages)-1)]
		onSend := f.onSend
		f.mu.Unlock()
		if onSend != nil {
			onSend()
		}
		writeProto(w, page)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *inspectFake) requests() []*agentpb.InspectMemoryRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*agentpb.InspectMemoryRequest(nil), f.sent...)
}

// runInspect runs `<family> memory inspect` against the fake with args, under ctx.
func runInspect(t *testing.T, ctx context.Context, f *inspectFake, fam memoryFamily, args ...string) error {
	t.Helper()
	resetPresentation(t)
	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	restore := setEndpoint(t, f.URL)
	defer restore()
	var err error
	captureStdout(t, func() {
		cmd := memoryInspectCmd(fam)
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err = cmd.ExecuteContext(ctx)
	})
	return err
}

// inspectLimits flattens one request's per-listing limits, -1 for a listing the
// request does not carry.
type inspectLimits struct{ chunks, nodes, edges, log int32 }

func limitsOf(in *agentpb.InspectMemoryRequest) inspectLimits {
	l := inspectLimits{-1, -1, -1, -1}
	if v := in.GetVectors(); v != nil {
		l.chunks = v.GetLimit()
	}
	if g := in.GetGraph(); g != nil {
		l.nodes, l.edges = g.GetNodeLimit(), g.GetEdgeLimit()
	}
	if lg := in.GetLog(); lg != nil {
		l.log = lg.GetLimit()
	}
	return l
}

// twoPageWalk is a store whose node listing fits one page while chunks, edges and
// log steps each need a second: the walk's second request still owes everything
// but nodes.
func twoPageWalk() []*agentpb.InspectMemoryResponse {
	return []*agentpb.InspectMemoryResponse{
		{NextChunkToken: "c1", NextEdgeToken: "e1", NextLogToken: "l1"},
		{},
	}
}

// TestInspectWalkDefaultsToPlatformMaximum verifies `--all` without `--limit`
// asks for the largest page the wire allows on every listing still being walked,
// so the platform bounds each section to its own maximum and no maximum is copied
// into the CLI. A graph listing that finished first is still held to one row.
func TestInspectWalkDefaultsToPlatformMaximum(t *testing.T) {
	const most = math.MaxInt32
	for _, fam := range []memoryFamily{agentMemoryFamily(), scopeMemoryFamily()} {
		f := newInspectFake(t, twoPageWalk()...)
		if err := runInspect(t, context.Background(), f, fam, "s-1", "--all"); err != nil {
			t.Fatalf("%s inspect --all: %v", fam.cmdline, err)
		}
		got := f.requests()
		if len(got) != 2 {
			t.Fatalf("%s: %d requests, want 2", fam.cmdline, len(got))
		}
		if l := limitsOf(got[0]); l != (inspectLimits{most, most, most, most}) {
			t.Errorf("%s first page limits = %+v, want MaxInt32 on every listing", fam.cmdline, l)
		}
		if l := limitsOf(got[1]); l != (inspectLimits{most, 1, most, most}) {
			t.Errorf("%s second page limits = %+v, want MaxInt32 on the listings still walking and 1 on the finished node listing", fam.cmdline, l)
		}
	}
}

// TestInspectWalkHonoursAnExplicitLimit verifies a caller's --limit is the page
// size a walk requests, unchanged by the platform-maximum default.
func TestInspectWalkHonoursAnExplicitLimit(t *testing.T) {
	f := newInspectFake(t, twoPageWalk()...)
	if err := runInspect(t, context.Background(), f, agentMemoryFamily(), "s-1", "--all", "--limit", "20"); err != nil {
		t.Fatalf("inspect --all --limit 20: %v", err)
	}
	got := f.requests()
	if len(got) != 2 {
		t.Fatalf("%d requests, want 2", len(got))
	}
	if l := limitsOf(got[0]); l != (inspectLimits{20, 20, 20, 20}) {
		t.Errorf("first page limits = %+v, want 20 on every listing", l)
	}
	if l := limitsOf(got[1]); l != (inspectLimits{20, 1, 20, 20}) {
		t.Errorf("second page limits = %+v, want 20 on the listings still walking and 1 on the finished node listing", l)
	}
}

// TestInspectSinglePageAndTailKeepTheDefault verifies only a walk changes its
// page size: a single page and a follow still ask for the flag's default of 50.
func TestInspectSinglePageAndTailKeepTheDefault(t *testing.T) {
	want := inspectLimits{50, 50, 50, 50}

	f := newInspectFake(t)
	if err := runInspect(t, context.Background(), f, agentMemoryFamily(), "s-1"); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if got := f.requests(); len(got) != 1 {
		t.Fatalf("single page: %d requests, want 1", len(got))
	} else if l := limitsOf(got[0]); l != want {
		t.Errorf("single page limits = %+v, want %+v", l, want)
	}

	// A follow has no end; stop it after its first poll.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f = newInspectFake(t)
	f.onSend = cancel
	_ = runInspect(t, ctx, f, agentMemoryFamily(), "s-1", "--tail", "--interval", "10ms")
	got := f.requests()
	if len(got) == 0 {
		t.Fatal("tail sent no request")
	}
	if l := limitsOf(got[0]); l != want {
		t.Errorf("tail limits = %+v, want %+v", l, want)
	}
}

func TestReadQueryMemoryRequestFromYAMLAndStdin(t *testing.T) {
	body := `link: true
fusion_direction: graph_first
as_of: "2026-10-01T09:00:00Z"
semantic:
  query_text: "where is the office"
  limit: 5
graph:
  start:
    label: Person
  limit: 10
`
	path := filepath.Join(t.TempDir(), "query.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, tc := range []struct {
		name string
		src  string
		in   io.Reader
	}{
		{"file", path, nil},
		{"stdin", "-", strings.NewReader(body)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := readQueryMemoryRequest(tc.src, tc.in, "my-agent")
			if err != nil {
				t.Fatalf("readQueryMemoryRequest: %v", err)
			}
			if !req.GetLink() {
				t.Error("expected link=true")
			}
			if got := req.GetFusionDirection(); got != agentpb.FusionDirection_FUSION_DIRECTION_GRAPH_FIRST {
				t.Errorf("fusionDirection = %v, want FUSION_DIRECTION_GRAPH_FIRST", got)
			}
			if req.GetAsOf() == nil || !req.GetAsOf().AsTime().Equal(mustTime(t, "2026-10-01T09:00:00Z")) {
				t.Errorf("asOf = %v, want 2026-10-01T09:00:00Z", req.GetAsOf())
			}
			if req.GetSemantic().GetQueryText() != "where is the office" || req.GetSemantic().GetLimit() != 5 {
				t.Errorf("semantic = %v", req.GetSemantic())
			}
			if req.GetGraph().GetStart().GetLabel() != "Person" || req.GetGraph().GetLimit() != 10 {
				t.Errorf("graph = %v", req.GetGraph())
			}
		})
	}
}

func TestReadQueryMemoryRequestStrictRefusals(t *testing.T) {
	t.Run("unknown field", func(t *testing.T) {
		_, err := readQueryMemoryRequest("-", strings.NewReader(`{"unknown_field": true}`), "agent-a")
		if err == nil || !strings.Contains(err.Error(), "unknown_field") {
			t.Fatalf("error = %v, want refusal naming unknown_field", err)
		}
	})
	t.Run("unknown enum", func(t *testing.T) {
		_, err := readQueryMemoryRequest("-", strings.NewReader(`{"fusion_direction": "sideways"}`), "agent-a")
		if err == nil || !strings.Contains(err.Error(), "sideways") {
			t.Fatalf("error = %v, want refusal naming sideways", err)
		}
	})
}

func TestReadQueryMemoryRequestScopeIDHandling(t *testing.T) {
	for _, key := range []string{"scope_id", "scopeId", "agent_instance_id", "agentInstanceId"} {
		t.Run("conflict_"+key, func(t *testing.T) {
			body := fmt.Sprintf(`{"%s":"agent-b","semantic":{"query_text":"hi"}}`, key)
			_, err := readQueryMemoryRequest("-", strings.NewReader(body), "agent-a")
			var refusal *cliError
			if !errors.As(err, &refusal) || refusal.Reason() != ReasonConflictingFlags {
				t.Fatalf("error = %v, want ReasonConflictingFlags", err)
			}
			if !strings.Contains(err.Error(), "agent-b") || !strings.Contains(err.Error(), "agent-a") {
				t.Errorf("error = %q, want both scope ids named", err.Error())
			}
		})
		t.Run("matching_"+key, func(t *testing.T) {
			body := fmt.Sprintf(`{"%s":"agent-a","semantic":{"query_text":"hi"}}`, key)
			req, err := readQueryMemoryRequest("-", strings.NewReader(body), "agent-a")
			if err != nil {
				t.Fatalf("readQueryMemoryRequest: %v", err)
			}
			if req.GetScopeId() != "" || req.GetAgentInstanceId() != "" {
				t.Errorf("expected route scope stripped, got scope=%q agent=%q", req.GetScopeId(), req.GetAgentInstanceId())
			}
		})
	}
}

func TestMemoryQueryFromFileConflictingFlags(t *testing.T) {
	resetPresentation(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("JENNAH_API_KEY", "")
	path := filepath.Join(t.TempDir(), "query.yaml")
	if err := os.WriteFile(path, []byte(`semantic: {query_text: hi}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, tc := range []struct {
		flag string
		args []string
	}{
		{"text", []string{"--text", "hello"}},
		{"limit", []string{"--limit", "5"}},
		{"log-limit", []string{"--log-limit", "5"}},
		{"graph-json", []string{"--graph-json", "g.json"}},
		{"scope", []string{"--scope", "other"}},
		{"filter", []string{"--filter", "k=v"}},
		{"as-of-valid", []string{"--as-of-valid", "2026-10-01"}},
		{"as-of-tx", []string{"--as-of-tx", "2026-10-01"}},
		{"since", []string{"--since", "2026-10-01"}},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			cmd := memoryQueryCmd(agentMemoryFamily())
			cmd.SetArgs(append([]string{"agent-a", "--from-file", path}, tc.args...))
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err := cmd.Execute()
			var refusal *cliError
			if !errors.As(err, &refusal) || refusal.Reason() != ReasonConflictingFlags {
				t.Fatalf("flag --%s: error = %v, want ReasonConflictingFlags", tc.flag, err)
			}
			if !strings.Contains(err.Error(), "--"+tc.flag) {
				t.Errorf("error = %q, want it to name --%s", err.Error(), tc.flag)
			}
		})
	}
}

func TestMemoryQueryFromFileAllowsDefaultLimitAndSendsRequest(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	var gotPath string
	var gotReq agentpb.QueryMemoryRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		if err := protojsonUnmarshal.Unmarshal(b, &gotReq); err != nil {
			t.Errorf("unmarshal request: %v", err)
		}
		writeProto(w, &agentpb.QueryMemoryResponse{
			Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{{ChunkId: "c-1", RawContent: "ok"}}},
		})
	}))
	defer srv.Close()

	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	restore := setEndpoint(t, srv.URL)
	defer restore()

	path := filepath.Join(t.TempDir(), "query.yaml")
	body := `link: true
fusion_direction: graph_first
semantic:
  query_text: "hello"
  limit: 3
graph:
  start:
    label: Person
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	var execErr error
	out := captureStdout(t, func() {
		cmd := memoryQueryCmd(agentMemoryFamily())
		cmd.SetArgs([]string{"agent-a", "--from-file", path})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		execErr = cmd.Execute()
	})
	if execErr != nil {
		t.Fatalf("execute: %v", execErr)
	}
	if gotPath != "/v1/agents/agent-a/memory:query" {
		t.Errorf("path = %q, want /v1/agents/agent-a/memory:query", gotPath)
	}
	if !gotReq.GetLink() || gotReq.GetFusionDirection() != agentpb.FusionDirection_FUSION_DIRECTION_GRAPH_FIRST {
		t.Errorf("sent request = %+v", &gotReq)
	}
	if !strings.Contains(out, "c-1") {
		t.Errorf("output = %q, want c-1", out)
	}
}

func TestPrintMemoryQueryFused(t *testing.T) {
	fused := &agentpb.FusedResult{Items: []*structpb.Struct{
		graphRow(t, map[string]any{"score": 0.9, "chunk_id": "c-1", "n0_id": "alice"}),
		graphRow(t, map[string]any{"score": 0.7, "chunk_id": "c-2", "note": "extra"}),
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

	fusedOnly := &agentpb.QueryMemoryResponse{Fused: fused}
	const wantTable = "N0_ID  CHUNK_ID  NOTE   SCORE\n" +
		"alice  c-1       -      0.9\n" +
		"-      c-2       extra  0.7\n"
	got := render(fusedOnly, FormatTable)
	if got != wantTable {
		t.Errorf("table =\n%s\nwant\n%s", got, wantTable)
	}
	if again := render(fusedOnly, FormatTable); again != got {
		t.Error("two renders of the same fused result differ")
	}

	withSections := &agentpb.QueryMemoryResponse{
		Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{{ChunkId: "c-1"}}},
		Graph:    &agentpb.GraphResult{Rows: []*structpb.Struct{graphRow(t, map[string]any{"n0_id": "alice"})}},
		Fused:    fused,
	}
	got = render(withSections, FormatTable)
	i, j, k := strings.Index(got, "DISTANCE"), strings.Index(got, "N0_ID\n"), strings.Index(got, "\n\nN0_ID  CHUNK_ID")
	if i < 0 || j < i || k < j {
		t.Errorf("output = %q, want semantic, then graph, then fused after a section break", got)
	}

	if empty := render(&agentpb.QueryMemoryResponse{Fused: &agentpb.FusedResult{}}, FormatTable); empty != "No fused items.\n" {
		t.Errorf("empty fused = %q, want empty note", empty)
	}

	ndjson := render(fusedOnly, FormatNDJSON)
	lines := strings.Split(strings.TrimSpace(ndjson), "\n")
	if len(lines) != 2 {
		t.Fatalf("ndjson = %q, want one record per fused item", ndjson)
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, `{"section":"fused","record":{`) {
			t.Errorf("ndjson line %q, want a fused-tagged record", l)
		}
	}

	doc := render(fusedOnly, FormatJSON)
	if !strings.Contains(doc, `"fused"`) || !strings.Contains(doc, `"chunk_id": "c-1"`) {
		t.Errorf("json = %q, want the response verbatim", doc)
	}
}

func TestMemoryQueryFusedProjectionRefused(t *testing.T) {
	for _, p := range []presentation{
		{format: FormatTable, fields: []string{"score"}},
		{format: FormatName},
	} {
		resetPresentation(t)
		pres = p
		err := printMemoryQuery(&agentpb.QueryMemoryResponse{Fused: &agentpb.FusedResult{}}, false, timeBounds{})
		var refusal *cliError
		if !errors.As(err, &refusal) || refusal.Reason() != ReasonConflictingFlags || !strings.Contains(err.Error(), "fused results") {
			t.Errorf("pres=%+v: printMemoryQuery err = %v, want fused projection refusal", p, err)
		}

		t.Setenv("HOME", t.TempDir())
		t.Setenv("JENNAH_API_KEY", "")
		path := filepath.Join(t.TempDir(), "query.yaml")
		if err := os.WriteFile(path, []byte("link: true\nsemantic: {query_text: hi}\ngraph: {start: {label: Person}}\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		cmd := memoryQueryCmd(agentMemoryFamily())
		cmd.SetArgs([]string{"agent-a", "--from-file", path})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err = cmd.Execute()
		if !errors.As(err, &refusal) || refusal.Reason() != ReasonConflictingFlags || !strings.Contains(err.Error(), "fused results") {
			t.Errorf("pres=%+v: cmd err = %v, want local fused projection refusal", p, err)
		}
	}
}

func TestInspectValidityColumns(t *testing.T) {
	ts1 := timestamppb.New(mustTime(t, "2026-08-24T09:00:00Z"))
	ts2 := timestamppb.New(mustTime(t, "2026-09-01T10:00:00Z"))

	t.Run("temporal rows show VALID FROM and VALID TO before TAGS", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable}
		out := &agentpb.InspectMemoryResponse{
			Vectors: &agentpb.VectorInspectResult{Chunks: []*agentpb.VectorChunkInfo{
				{ChunkId: "c-1", RawContent: "old", TokenCount: proto.Int64(2), UpdatedAt: ts1, ValidAt: ts1, InvalidAt: ts2, Metadata: map[string]string{"k": "v"}},
				{ChunkId: "c-2", RawContent: "new", TokenCount: proto.Int64(3), UpdatedAt: ts2},
			}},
			Graph: &agentpb.GraphInspectResult{
				Edges: []*agentpb.GraphEdge{
					{EdgeId: "e-1", SourceNodeId: "a", TargetNodeId: "b", RelationshipType: "KNOWS", UpdatedAt: ts1, ValidAt: ts1},
					{EdgeId: "e-2", SourceNodeId: "b", TargetNodeId: "c", RelationshipType: "KNOWS", UpdatedAt: ts2, InvalidAt: ts2},
				},
			},
		}
		got := captureStdout(t, func() {
			if err := printInspect(out); err != nil {
				t.Fatalf("printInspect: %v", err)
			}
		})
		if n := strings.Count(got, "VALID FROM"); n != 2 {
			t.Errorf("got %d VALID FROM headers, want 2:\n%s", n, got)
		}
		if n := strings.Count(got, "VALID TO"); n != 2 {
			t.Errorf("got %d VALID TO headers, want 2:\n%s", n, got)
		}
		chunkHeader := strings.Split(got, "\n")[0]
		if strings.Index(chunkHeader, "VALID TO") > strings.Index(chunkHeader, "TAGS") {
			t.Errorf("chunk header = %q, want VALID TO before TAGS", chunkHeader)
		}
		if !strings.Contains(got, "2026-08-24T09:00:00Z  2026-09-01T10:00:00Z") {
			t.Errorf("output missing chunk validity timestamps:\n%s", got)
		}
	})

	t.Run("untemporal rows omit validity columns", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable}
		out := &agentpb.InspectMemoryResponse{
			Vectors: &agentpb.VectorInspectResult{Chunks: []*agentpb.VectorChunkInfo{
				{ChunkId: "c-1", RawContent: "hello", TokenCount: proto.Int64(3), UpdatedAt: ts1},
			}},
			Graph: &agentpb.GraphInspectResult{
				Edges: []*agentpb.GraphEdge{
					{EdgeId: "e-1", SourceNodeId: "n-1", TargetNodeId: "n-2", RelationshipType: "WORKS_AT", UpdatedAt: ts1},
				},
			},
		}
		got := captureStdout(t, func() {
			if err := printInspect(out); err != nil {
				t.Fatalf("printInspect: %v", err)
			}
		})
		if strings.Contains(got, "VALID FROM") || strings.Contains(got, "VALID TO") {
			t.Errorf("untemporal inspect showed validity columns:\n%s", got)
		}
	})

	t.Run("projection keeps validAt and invalidAt on untemporal chunks", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable, fields: []string{"validAt", "invalidAt"}}
		out := &agentpb.InspectMemoryResponse{
			Vectors: &agentpb.VectorInspectResult{Chunks: []*agentpb.VectorChunkInfo{
				{ChunkId: "c-1", RawContent: "hello", UpdatedAt: ts1},
			}},
		}
		got := captureStdout(t, func() {
			if err := printInspect(out); err != nil {
				t.Fatalf("printInspect: %v", err)
			}
		})
		want := "VALID FROM  VALID TO\n-           -\n"
		if got != want {
			t.Errorf("projected output =\n%q\nwant\n%q", got, want)
		}
	})
}

func TestQueryRetrievalFlags(t *testing.T) {
	t.Run("default omits retrieval_mode and rerank", func(t *testing.T) {
		in, err := buildQueryMemoryRequestWithRetrieval("hello", 10, 0, nil, nil, nil, timeBounds{}, "", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if in.GetSemantic().GetRetrievalMode() != agentpb.RetrievalMode_RETRIEVAL_MODE_UNSPECIFIED {
			t.Errorf("mode = %v, want UNSPECIFIED", in.GetSemantic().GetRetrievalMode())
		}
		if in.GetSemantic().GetRerank() {
			t.Error("rerank = true, want false")
		}
	})

	t.Run("vector and hybrid modes and rerank flag", func(t *testing.T) {
		in, err := buildQueryMemoryRequestWithRetrieval("hello", 10, 0, nil, nil, nil, timeBounds{}, "vector", false)
		if err != nil {
			t.Fatalf("vector: %v", err)
		}
		if in.GetSemantic().GetRetrievalMode() != agentpb.RetrievalMode_RETRIEVAL_MODE_VECTOR_ONLY {
			t.Errorf("mode = %v, want VECTOR_ONLY", in.GetSemantic().GetRetrievalMode())
		}

		in, err = buildQueryMemoryRequestWithRetrieval("hello", 10, 0, nil, nil, nil, timeBounds{}, "HYBRID", true)
		if err != nil {
			t.Fatalf("hybrid+rerank: %v", err)
		}
		if in.GetSemantic().GetRetrievalMode() != agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID || !in.GetSemantic().GetRerank() {
			t.Errorf("semantic = %+v, want HYBRID and rerank=true", in.GetSemantic())
		}
	})

	t.Run("unknown mode refused locally", func(t *testing.T) {
		_, err := buildQueryMemoryRequestWithRetrieval("hello", 10, 0, nil, nil, nil, timeBounds{}, "lexical", false)
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonConflictingFlags {
			t.Fatalf("err = %v, want %s", err, ReasonConflictingFlags)
		}
		if !strings.Contains(ce.msg, "vector") || !strings.Contains(ce.msg, "hybrid") {
			t.Errorf("msg = %q, want it to name vector and hybrid", ce.msg)
		}
	})

	t.Run("retrieval-mode and rerank require text", func(t *testing.T) {
		cases := []struct {
			name     string
			logLimit int
			mode     string
			rerank   bool
		}{
			{"mode alone", 0, "hybrid", false},
			{"mode with log-limit", 10, "hybrid", false},
			{"rerank alone", 0, "", true},
			{"rerank with log-limit", 10, "", true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := buildQueryMemoryRequestWithRetrieval("", 10, tc.logLimit, nil, nil, nil, timeBounds{}, tc.mode, tc.rerank)
				var ce *cliError
				if !errors.As(err, &ce) || ce.Reason() != ReasonConflictingFlags {
					t.Fatalf("err = %v, want %s", err, ReasonConflictingFlags)
				}
			})
		}
	})

	t.Run("from-file conflicts with retrieval-mode and rerank", func(t *testing.T) {
		resetPresentation(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("JENNAH_API_KEY", "")
		path := filepath.Join(t.TempDir(), "query.yaml")
		if err := os.WriteFile(path, []byte("semantic: {query_text: hi}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, flagArgs := range [][]string{{"--retrieval-mode", "hybrid"}, {"--rerank"}} {
			cmd := memoryQueryCmd(agentMemoryFamily())
			cmd.SetArgs(append([]string{"agent-a", "--from-file", path}, flagArgs...))
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err := cmd.Execute()
			var ce *cliError
			if !errors.As(err, &ce) || ce.Reason() != ReasonConflictingFlags {
				t.Errorf("%v: err = %v, want %s", flagArgs, err, ReasonConflictingFlags)
			}
		}
	})
}

func TestQueryRetrievalRendering(t *testing.T) {
	baseResp := func(truncated bool) *agentpb.QueryMemoryResponse {
		return &agentpb.QueryMemoryResponse{
			Semantic: &agentpb.SemanticResult{
				Matches: []*agentpb.SemanticMatch{
					{
						ChunkId:         "c-1",
						RawContent:      "error code E42",
						Distance:        0.1234,
						Channels:        []agentpb.RetrievalChannel{agentpb.RetrievalChannel_RETRIEVAL_CHANNEL_VECTOR, agentpb.RetrievalChannel_RETRIEVAL_CHANNEL_LEXICAL},
						RrfScore:        0.0328,
						RerankScore:     0.9123,
						RerankTruncated: truncated,
					},
					{
						ChunkId:         "c-2",
						RawContent:      "other",
						Distance:        0.5678,
						Channels:        []agentpb.RetrievalChannel{agentpb.RetrievalChannel_RETRIEVAL_CHANNEL_VECTOR},
						RrfScore:        0.0164,
						RerankScore:     0.4567,
						RerankTruncated: false,
					},
				},
			},
		}
	}

	t.Run("default vector-only unreranked table unchanged", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable}
		got := captureStdout(t, func() {
			if err := printMemoryQueryWithRetrieval(baseResp(false), false, timeBounds{}, retrievalOptions{}); err != nil {
				t.Fatalf("printMemoryQueryWithRetrieval: %v", err)
			}
		})
		for _, forbidden := range []string{"CHANNELS", "RRF", "RERANK", "RERANK TRUNCATED"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("default output unexpectedly contains %q:\n%s", forbidden, got)
			}
		}
	})

	t.Run("hybrid table includes CHANNELS and RRF", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable}
		ret := retrievalOptions{mode: agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID}
		got := captureStdout(t, func() {
			if err := printMemoryQueryWithRetrieval(baseResp(false), false, timeBounds{}, ret); err != nil {
				t.Fatalf("printMemoryQueryWithRetrieval: %v", err)
			}
		})
		for _, want := range []string{"CHANNELS", "RRF", "vector,lexical", "0.0328", "0.0164"} {
			if !strings.Contains(got, want) {
				t.Errorf("hybrid output missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "RERANK") {
			t.Errorf("hybrid-only output unexpectedly contains RERANK:\n%s", got)
		}
	})

	t.Run("rerank without truncation omits RERANK TRUNCATED", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable}
		ret := retrievalOptions{rerank: true}
		got := captureStdout(t, func() {
			if err := printMemoryQueryWithRetrieval(baseResp(false), false, timeBounds{}, ret); err != nil {
				t.Fatalf("printMemoryQueryWithRetrieval: %v", err)
			}
		})
		for _, want := range []string{"RERANK", "0.9123", "0.4567"} {
			if !strings.Contains(got, want) {
				t.Errorf("rerank output missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "RERANK TRUNCATED") {
			t.Errorf("untruncated rerank output unexpectedly contains RERANK TRUNCATED:\n%s", got)
		}
	})

	t.Run("hybrid and rerank with truncation shows all columns", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatTable}
		ret := retrievalOptions{mode: agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID, rerank: true}
		got := captureStdout(t, func() {
			if err := printMemoryQueryWithRetrieval(baseResp(true), false, timeBounds{}, ret); err != nil {
				t.Fatalf("printMemoryQueryWithRetrieval: %v", err)
			}
		})
		for _, want := range []string{"CHANNELS", "RRF", "RERANK", "RERANK TRUNCATED", "vector,lexical", "0.0328", "0.9123", "yes", "no"} {
			if !strings.Contains(got, want) {
				t.Errorf("output missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("json preserves all returned fields verbatim", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatJSON}
		ret := retrievalOptions{mode: agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID, rerank: true}
		got := captureStdout(t, func() {
			if err := printMemoryQueryWithRetrieval(baseResp(true), false, timeBounds{}, ret); err != nil {
				t.Fatalf("printMemoryQueryWithRetrieval: %v", err)
			}
		})
		for _, want := range []string{`"RETRIEVAL_CHANNEL_VECTOR"`, `"RETRIEVAL_CHANNEL_LEXICAL"`, `"rrfScore": 0.0328`, `"rerankScore": 0.9123`, `"rerankTruncated": true`} {
			if !strings.Contains(got, want) {
				t.Errorf("json output missing %q:\n%s", want, got)
			}
		}
	})
}
