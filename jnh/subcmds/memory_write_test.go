package subcmds

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestMemoryCommitRequiresFile verifies the file is not optional: the guard runs
// before session(), so a caller learns a commit has no flag form without a
// credential.
func TestMemoryCommitRequiresFile(t *testing.T) {
	cmd := memoryCommitCmd(agentMemoryFamily())
	cmd.SetArgs([]string{"agent-1"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true

	err := cmd.Execute()
	if err == nil {
		t.Fatal("want an error when --from-file is absent")
	}
	if !strings.Contains(err.Error(), "--from-file") {
		t.Fatalf("error = %q, want it to name --from-file", err)
	}
}

// TestMemoryCommitDryRunSendsNothing verifies --dry-run reaches the memory
// write path: the interception lives in authedProto, so every command routed
// through it inherits the guarantee, and this pins that these do.
func TestMemoryCommitDryRunSendsNothing(t *testing.T) {
	resetPresentation(t)
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	params.DryRun = true
	t.Cleanup(func() { params.DryRun = false })

	cl := newClient(srv.URL)
	in := &agentpb.CommitMemoryRequest{
		Vectors: []*agentpb.VectorChunk{{ChunkId: "c-1", RawContent: "the office moved to Osaka"}},
	}
	var out agentpb.CommitMemoryResponse
	printed := captureStdout(t, func() {
		_, err := cl.commitMemory(context.Background(), "at_test", agentPath, "agent-1", in, &out)
		if !errors.Is(err, ErrDryRun) {
			t.Fatalf("err = %v, want the dry-run sentinel", err)
		}
	})
	if len(methods) != 0 {
		t.Fatalf("a dry run issued %v, want nothing sent", methods)
	}
	if !strings.Contains(printed, "POST /v1/agents/agent-1/memory:commit") {
		t.Errorf("stdout = %q, want the request it would have sent", printed)
	}
	if !strings.Contains(printed, "c-1") {
		t.Errorf("stdout = %q, want the chunk it would have written", printed)
	}
}

// TestMemoryWritePaths pins each write to its published route. A supersession
// sent to the commit route would be a different operation entirely, and the
// difference is invisible in the receipt.
func TestMemoryWritePaths(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	cl := newClient(srv.URL)
	ctx := context.Background()

	if _, err := cl.commitMemory(ctx, "at_test", agentPath, "a 1", &agentpb.CommitMemoryRequest{}, &agentpb.CommitMemoryResponse{}); err != nil {
		t.Fatalf("commitMemory: %v", err)
	}
	if _, err := cl.supersedeChunk(ctx, "at_test", agentPath, "a 1", &agentpb.SupersedeChunkRequest{}, &agentpb.SupersedeChunkResponse{}); err != nil {
		t.Fatalf("supersedeChunk: %v", err)
	}
	if _, err := cl.supersedeEdge(ctx, "at_test", agentPath, "a 1", &agentpb.SupersedeEdgeRequest{}, &agentpb.SupersedeEdgeResponse{}); err != nil {
		t.Fatalf("supersedeEdge: %v", err)
	}

	want := []string{
		"/v1/agents/a 1/memory:commit",
		"/v1/agents/a 1/vectors/chunks:supersede",
		"/v1/agents/a 1/graph/edges:supersede",
	}
	for i, w := range want {
		if paths[i] != w {
			t.Errorf("path[%d] = %q, want %q", i, paths[i], w)
		}
	}
}

// TestPrintMemoryCommitReceiptReportsTruncation verifies a SUCCESSFUL commit
// still reports which chunks were truncated, by id. A count could not tell a
// caller which passage to split, and no exit code conveys it at all.
func TestPrintMemoryCommitReceiptReportsTruncation(t *testing.T) {
	resp := &agentpb.CommitMemoryResponse{
		CommitTimestamp:   timestamppb.New(time.Date(2026, 8, 17, 9, 0, 0, 0, time.UTC)),
		VectorRows:        2,
		GraphEdgeRows:     1,
		TruncatedChunkIds: []string{"c-long"},
	}
	out := captureStdout(t, func() { printMemoryCommitReceipt(resp) })

	for _, want := range []string{"TRUNCATED", "c-long", "vectors"} {
		if !strings.Contains(out, want) {
			t.Errorf("receipt = %q, want it to mention %q", out, want)
		}
	}
}

// TestPrintMemoryCommitReceiptSupersessions verifies supersession rows appear
// when either counter is non-zero and are omitted when both are zero.
func TestPrintMemoryCommitReceiptSupersessions(t *testing.T) {
	ts := timestamppb.New(time.Date(2026, 8, 17, 9, 0, 0, 0, time.UTC))

	t.Run("both non-zero", func(t *testing.T) {
		resp := &agentpb.CommitMemoryResponse{
			CommitTimestamp:    ts,
			ScopeId:            "bot-1",
			VectorRows:         1,
			EdgeSupersessions:  2,
			ChunkSupersessions: 1,
		}
		out := captureStdout(t, func() { printMemoryCommitReceipt(resp) })
		for _, want := range []string{"edge supersessions   2", "chunk supersessions  1"} {
			if !strings.Contains(out, want) {
				t.Errorf("receipt missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("only one non-zero prints both rows", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			edges  int64
			chunks int64
			wants  []string
		}{
			{"edge only", 3, 0, []string{"edge supersessions   3", "chunk supersessions  0"}},
			{"chunk only", 0, 4, []string{"edge supersessions   0", "chunk supersessions  4"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := &agentpb.CommitMemoryResponse{
					CommitTimestamp:    ts,
					EdgeSupersessions:  tc.edges,
					ChunkSupersessions: tc.chunks,
				}
				out := captureStdout(t, func() { printMemoryCommitReceipt(resp) })
				for _, want := range tc.wants {
					if !strings.Contains(out, want) {
						t.Errorf("receipt missing %q:\n%s", want, out)
					}
				}
			})
		}
	})

	t.Run("both zero omits supersession rows", func(t *testing.T) {
		resp := &agentpb.CommitMemoryResponse{
			CommitTimestamp: ts,
			ScopeId:         "bot-1",
			VectorRows:      2,
			GraphEdgeRows:   1,
		}
		out := captureStdout(t, func() { printMemoryCommitReceipt(resp) })
		want := "Committed at 2026-08-17T09:00:00Z\n" +
			"Wrote scope bot-1\n" +
			"SECTION      ROWS\n" +
			"log          0\n" +
			"vectors      2\n" +
			"graph nodes  0\n" +
			"graph edges  1\n"
		if out != want {
			t.Errorf("zero-supersession receipt changed:\ngot:\n%s\nwant:\n%s", out, want)
		}
	})
}

// TestAddStepBuildsLogSectionOnly verifies the flag form writes one step and
// nothing else: a commit writes only the sections it carries, so an empty
// vector or graph section must stay absent rather than arriving empty.
func TestAddStepBuildsLogSectionOnly(t *testing.T) {
	in, err := buildAddStepRequest("s-1", "checked the roster", "roster.read", `{"team":"ops"}`, "3 members", nil)
	if err != nil {
		t.Fatalf("buildAddStepRequest = error %v", err)
	}
	if in.GetLog().GetStepId() != "s-1" || in.GetLog().GetToolUsed() != "roster.read" {
		t.Errorf("log step = %v, want the flags verbatim", in.GetLog())
	}
	// The two fields --tool-input / --tool-output carry. Their SPELLING is pinned
	// separately (TestAddStepToolFieldsAreSpelledForTheStep); this is that they
	// land in the step's own fields and not in each other.
	if got := in.GetLog().GetToolInput(); got != `{"team":"ops"}` {
		t.Errorf("toolInput = %q, want the --tool-input value", got)
	}
	if got := in.GetLog().GetToolOutput(); got != "3 members" {
		t.Errorf("toolOutput = %q, want the --tool-output value", got)
	}
	if in.GetVectors() != nil || in.GetGraph() != nil {
		t.Error("a step append carried a vector or graph section")
	}
	// The platform stamps the step; a caller-supplied timestamp is ignored, so
	// the CLI does not invent one.
	if in.GetLog().GetTimestamp() != nil {
		t.Error("the CLI set a step timestamp; it is server-assigned")
	}

	if _, err := buildAddStepRequest("", "t", "", "", "", nil); err == nil {
		t.Error("want an error when --step-id is absent")
	}
}

// TestAddStepToolFieldsAreSpelledForTheStep verifies the step's own fields arrive
// under --tool-input / --tool-output, and that the old spellings are GONE rather
// than aliased.
//
// `--output` shadowed the shared format flag, so passing it wrote its value into
// the step's tool_output while the format silently stayed the human rendering.
// cli-surface requires the duplicate be removed and the removal be loud: --output
// now reaches the shared flag, so an old invocation fails as an unknown format
// instead of writing a wrong row.
func TestAddStepToolFieldsAreSpelledForTheStep(t *testing.T) {
	cmd := memoryAddStepCmd(scopeMemoryFamily())
	for _, gone := range []string{"input", "output"} {
		if f := cmd.Flags().Lookup(gone); f != nil {
			t.Errorf("--%s is still declared on add-step; the duplicate must be removed, not aliased or hidden", gone)
		}
	}
	for _, want := range []string{"tool-input", "tool-output"} {
		f := cmd.Flags().Lookup(want)
		if f == nil {
			t.Fatalf("--%s is not declared", want)
		}
		if f.Hidden {
			t.Errorf("--%s is hidden; it is the spelling that replaces the removed one and has to be discoverable", want)
		}
	}
}

// The runtime half of the rename — that `-o` and `--output` actually PARSE on
// add-step now — is pinned in package main, against the real root command whose
// persistent flags they come from. A constructor built standalone here has no
// parent, so the shared flags are absent and the check would pass or fail for a
// reason that has nothing to do with the shadow.

// TestAddStepCarriesTheTagSet verifies a step's tags reach the request unchanged,
// and that a malformed pair is refused locally so nothing is sent: a step is
// written once, so a write that succeeded with the tag silently dropped could not
// be corrected afterwards.
func TestAddStepCarriesTheTagSet(t *testing.T) {
	in, err := buildAddStepRequest("s-1", "", "roster.read", "", "",
		[]string{"session=s-991", "day=2026-08-24"})
	if err != nil {
		t.Fatalf("buildAddStepRequest = error %v", err)
	}
	got := in.GetLog().GetMetadata()
	if len(got) != 2 || got["session"] != "s-991" || got["day"] != "2026-08-24" {
		t.Errorf("step metadata = %v, want the flags verbatim", got)
	}

	if _, err := buildAddStepRequest("s-1", "", "", "", "", []string{"session"}); err == nil {
		t.Error("want a local refusal for a pair with no '='")
	}
	if _, err := buildAddStepRequest("s-1", "", "", "", "", []string{"=s-991"}); err == nil {
		t.Error("want a local refusal for a pair with an empty key")
	}
}

// TestAddStepWithoutMetadataSendsNoField verifies the field stays ABSENT rather
// than arriving as an empty map. The platform reads an empty map as "carry no
// tags", and for an append-only row the CLI must not invent the difference
// between a caller who said nothing and one who said "none".
func TestAddStepWithoutMetadataSendsNoField(t *testing.T) {
	in, err := buildAddStepRequest("s-1", "", "roster.read", "", "", nil)
	if err != nil {
		t.Fatalf("buildAddStepRequest = error %v", err)
	}
	if in.GetLog().Metadata != nil {
		t.Errorf("step metadata = %v, want nil when --metadata was not passed", in.GetLog().Metadata)
	}
	// An empty (but non-nil) flag slice is the same absence: cobra hands one over
	// for a repeatable flag that was never given.
	in, err = buildAddStepRequest("s-1", "", "", "", "", []string{})
	if err != nil {
		t.Fatalf("buildAddStepRequest = error %v", err)
	}
	if in.GetLog().Metadata != nil {
		t.Errorf("step metadata = %v, want nil for an empty --metadata slice", in.GetLog().Metadata)
	}
	// And the marshalled request carries no metadata key at all, which is what the
	// platform actually reads.
	b, err := protojson.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), "metadata") {
		t.Errorf("request = %s, want no metadata field on the wire", b)
	}
}

// TestSupersedeRefusesWithoutBoundary verifies the instant is required rather
// than defaulted to now: a correction made today is rarely a correction
// effective today, and a defaulted boundary is wrong in a way nothing
// downstream can detect.
func TestSupersedeRefusesWithoutBoundary(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)

	_, err := buildSupersedeChunkRequest("c-1", "c-2", "the office moved to Osaka", "", "", "", nil, now, "jnh scopes memory")
	if err == nil || !strings.Contains(err.Error(), "--valid-at") {
		t.Fatalf("chunk error = %v, want it to name --valid-at", err)
	}
	_, err = buildSupersedeEdgeRequest("e-1", "e-2", "n-1", "n-2", "WORKS_AT", "", "", "", nil, now, "jnh scopes memory")
	if err == nil || !strings.Contains(err.Error(), "--valid-at") {
		t.Fatalf("edge error = %v, want it to name --valid-at", err)
	}
}

// TestSupersedeRefusesReusedIdentifier verifies the replacement cannot reuse the
// id it replaces. The API rejects it too; refusing locally means the caller
// reads about their own flags rather than about a proto field.
func TestSupersedeRefusesReusedIdentifier(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)

	_, err := buildSupersedeChunkRequest("c-1", "c-1", "text", "", "2026-08-01", "", nil, now, "jnh scopes memory")
	var refusal *cliError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a local refusal", err)
	}
	if refusal.Reason() != ReasonConflictingFlags {
		t.Errorf("reason = %q, want %q", refusal.Reason(), ReasonConflictingFlags)
	}
	if _, err := buildSupersedeEdgeRequest("e-1", "e-1", "n-1", "n-2", "WORKS_AT", "2026-08-01", "", "", nil, now, "jnh scopes memory"); err == nil {
		t.Error("want a refusal when an edge replacement reuses its prior id")
	}
}

// TestSupersedeChunkResolvesBoundaryAndMetadata verifies the two things a chunk
// supersession resolves locally: the boundary (a bare date opens the day) and
// the metadata set the replacement carries.
func TestSupersedeChunkResolvesBoundaryAndMetadata(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	in, err := buildSupersedeChunkRequest("c-1", "c-2", "the office moved to Osaka", "",
		"2026-08-01", "2026-09-01", []string{"source=hr-announcement", "confidence=high"}, now, "jnh scopes memory")
	if err != nil {
		t.Fatalf("buildSupersedeChunkRequest = error %v", err)
	}
	if in.GetPriorChunkId() != "c-1" {
		t.Errorf("priorChunkId = %q, want c-1", in.GetPriorChunkId())
	}
	chunk := in.GetNewChunk()
	want := time.Date(2026, 8, 1, 0, 0, 0, 0, now.Location())
	if !chunk.GetValidAt().AsTime().Equal(want) {
		t.Errorf("validAt = %s, want the start of the day (%s)", chunk.GetValidAt().AsTime(), want)
	}
	if chunk.GetInvalidAt() == nil {
		t.Error("invalidAt was dropped")
	}
	if got := chunk.GetMetadata()["source"]; got != "hr-announcement" {
		t.Errorf("metadata[source] = %q, want hr-announcement", got)
	}
	if got := chunk.GetMetadata()["confidence"]; got != "high" {
		t.Errorf("metadata[confidence] = %q, want high", got)
	}
	// No embedding: the flag form has no way to carry one, so the platform
	// generates it from the content.
	if len(chunk.GetEmbedding()) != 0 {
		t.Error("the CLI invented an embedding")
	}
}

// TestSupersedeChunkReadsContentFile verifies a passage too long to type comes
// from a file, and that naming both sources is refused rather than one silently
// winning.
func TestSupersedeChunkReadsContentFile(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "passage.txt")
	if err := os.WriteFile(path, []byte("the office moved to Osaka"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	in, err := buildSupersedeChunkRequest("c-1", "c-2", "", path, "2026-08-01", "", nil, now, "jnh scopes memory")
	if err != nil {
		t.Fatalf("buildSupersedeChunkRequest = error %v", err)
	}
	if in.GetNewChunk().GetRawContent() != "the office moved to Osaka" {
		t.Errorf("rawContent = %q, want the file's contents", in.GetNewChunk().GetRawContent())
	}

	if _, err := buildSupersedeChunkRequest("c-1", "c-2", "inline", path, "2026-08-01", "", nil, now, "jnh scopes memory"); err == nil {
		t.Error("want a refusal when --content and --content-file are both given")
	}
	if _, err := buildSupersedeChunkRequest("c-1", "c-2", "", "", "2026-08-01", "", nil, now, "jnh scopes memory"); err == nil {
		t.Error("want an error when the replacement has no content at all")
	}
}

// TestSupersedeEdgePropertiesKeepTheirTypes verifies --properties preserves what
// JSON expressed: a graph property is typed, and a key=value form would have to
// guess. A malformed object is a local parse error, not a round trip.
func TestSupersedeEdgePropertiesKeepTheirTypes(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	in, err := buildSupersedeEdgeRequest("e-1", "e-2", "n-1", "n-2", "WORKS_AT",
		"2026-08-01", "", `{"weight":0.8,"confirmed":true,"note":"2"}`, nil, now, "jnh scopes memory")
	if err != nil {
		t.Fatalf("buildSupersedeEdgeRequest = error %v", err)
	}
	fields := in.GetNewEdge().GetProperties().GetFields()
	if got := fields["weight"].GetNumberValue(); got != 0.8 {
		t.Errorf("weight = %v, want the number 0.8", got)
	}
	if !fields["confirmed"].GetBoolValue() {
		t.Error("confirmed lost its boolean type")
	}
	if got := fields["note"].GetStringValue(); got != "2" {
		t.Errorf("note = %q, want the string \"2\" (not coerced to a number)", got)
	}

	if _, err := buildSupersedeEdgeRequest("e-1", "e-2", "n-1", "n-2", "WORKS_AT",
		"2026-08-01", "", `weight=0.8`, nil, now, "jnh scopes memory"); err == nil {
		t.Error("want a local parse error for --properties that is not a JSON object")
	}
	if _, err := buildSupersedeEdgeRequest("e-1", "e-2", "", "n-2", "WORKS_AT",
		"2026-08-01", "", "", nil, now, "jnh scopes memory"); err == nil {
		t.Error("want an error when an endpoint is missing")
	}
}

// TestSupersedeEdgeResolvesBoundaryAndMetadata mirrors the chunk form's case: an
// edge replacement resolves its boundary and carries its own tag set, and the
// tags land on the REPLACEMENT rather than anywhere near the prior edge, which is
// the row the request names by id alone.
//
// The tags are a separate axis from --properties and both are asserted in one
// request, because the failure worth catching is one being written into the
// other: they are the two bags an edge carries and they are spelled differently
// on purpose.
func TestSupersedeEdgeResolvesBoundaryAndMetadata(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	in, err := buildSupersedeEdgeRequest("e-1", "e-2", "n-1", "n-2", "WORKS_AT",
		"2026-08-01", "2026-09-01", `{"weight":0.8}`,
		[]string{"source=hr-announcement", "confidence=high"}, now, "jnh scopes memory")
	if err != nil {
		t.Fatalf("buildSupersedeEdgeRequest = error %v", err)
	}
	if in.GetPriorEdgeId() != "e-1" {
		t.Errorf("priorEdgeId = %q, want e-1", in.GetPriorEdgeId())
	}
	edge := in.GetNewEdge()
	if edge.GetEdgeId() != "e-2" {
		t.Errorf("the tagged edge is %q, want the replacement e-2", edge.GetEdgeId())
	}
	want := time.Date(2026, 8, 1, 0, 0, 0, 0, now.Location())
	if !edge.GetValidAt().AsTime().Equal(want) {
		t.Errorf("validAt = %s, want the start of the day (%s)", edge.GetValidAt().AsTime(), want)
	}
	if edge.GetInvalidAt() == nil {
		t.Error("invalidAt was dropped")
	}
	if got := edge.GetMetadata()["source"]; got != "hr-announcement" {
		t.Errorf("metadata[source] = %q, want hr-announcement", got)
	}
	if got := edge.GetMetadata()["confidence"]; got != "high" {
		t.Errorf("metadata[confidence] = %q, want high", got)
	}
	// The two bags stayed apart: a tag did not become a property, and the property
	// did not become a tag.
	if fields := edge.GetProperties().GetFields(); len(fields) != 1 || fields["weight"].GetNumberValue() != 0.8 {
		t.Errorf("properties = %v, want only the typed weight", fields)
	}
	if _, ok := edge.GetMetadata()["weight"]; ok {
		t.Error("a property leaked into the tag set")
	}
}

// TestSupersessionsAgreeOnTags is the requirement being satisfied, stated as one
// test rather than two: the two supersessions must accept the same tag spellings
// and refuse the same bad input, and a test per command would let them drift
// apart while both stayed green. Each case is fed to BOTH builders and the
// outcomes compared, so a change to one that skips the other fails here.
func TestSupersessionsAgreeOnTags(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	chunk := func(metadata []string) (map[string]string, error) {
		in, err := buildSupersedeChunkRequest("c-1", "c-2", "the office moved to Osaka", "",
			"2026-08-01", "", metadata, now, "jnh scopes memory")
		return in.GetNewChunk().GetMetadata(), err
	}
	edge := func(metadata []string) (map[string]string, error) {
		in, err := buildSupersedeEdgeRequest("e-1", "e-2", "n-1", "n-2", "WORKS_AT",
			"2026-08-01", "", "", metadata, now, "jnh scopes memory")
		return in.GetNewEdge().GetMetadata(), err
	}

	cases := []struct {
		name     string
		metadata []string
		want     map[string]string // nil when the pair is expected to be refused
	}{
		{"one pair", []string{"source=hr"}, map[string]string{"source": "hr"}},
		{"several pairs", []string{"source=hr", "confidence=high"}, map[string]string{"source": "hr", "confidence": "high"}},
		{"a value containing '='", []string{"query=a=b"}, map[string]string{"query": "a=b"}},
		{"an empty value", []string{"source="}, map[string]string{"source": ""}},
		{"a surrounding-space key", []string{" source =hr"}, map[string]string{"source": "hr"}},
		{"a repeated key, last wins", []string{"source=hr", "source=slack"}, map[string]string{"source": "slack"}},
		{"no '=' at all", []string{"source"}, nil},
		{"an empty key", []string{"=hr"}, nil},
		{"an all-space key", []string{"  =hr"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotChunk, chunkErr := chunk(tc.metadata)
			gotEdge, edgeErr := edge(tc.metadata)
			if (chunkErr != nil) != (edgeErr != nil) {
				t.Fatalf("the two supersessions disagree: chunk err = %v, edge err = %v", chunkErr, edgeErr)
			}
			if chunkErr != nil {
				if tc.want != nil {
					t.Fatalf("both refused %v, want it accepted: %v", tc.metadata, chunkErr)
				}
				// Same input, same refusal: a caller who has learned one command's
				// error has learned the other's.
				if chunkErr.Error() != edgeErr.Error() {
					t.Errorf("refusals differ:\n chunk: %v\n  edge: %v", chunkErr, edgeErr)
				}
				return
			}
			if tc.want == nil {
				t.Fatalf("both accepted %v, want a local refusal", tc.metadata)
			}
			if !maps.Equal(gotChunk, tc.want) {
				t.Errorf("chunk metadata = %v, want %v", gotChunk, tc.want)
			}
			if !maps.Equal(gotEdge, gotChunk) {
				t.Errorf("edge metadata = %v, chunk metadata = %v, want the same set", gotEdge, gotChunk)
			}
		})
	}
}

// TestSupersedeEdgeWithoutMetadataSendsNoField verifies the field stays ABSENT
// rather than arriving as an empty map, which is the step append's rule applied
// where it matters more: a supersession REPLACES the replacement's tag set, so an
// empty map says "carry no tags" while absence says the caller did not speak to
// tags at all. Sending one for the other would be the CLI choosing.
func TestSupersedeEdgeWithoutMetadataSendsNoField(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	for _, metadata := range [][]string{nil, {}} {
		in, err := buildSupersedeEdgeRequest("e-1", "e-2", "n-1", "n-2", "WORKS_AT",
			"2026-08-01", "", "", metadata, now, "jnh scopes memory")
		if err != nil {
			t.Fatalf("buildSupersedeEdgeRequest = error %v", err)
		}
		if in.GetNewEdge().Metadata != nil {
			t.Errorf("edge metadata = %v, want nil for --metadata %v", in.GetNewEdge().Metadata, metadata)
		}
		// And nothing on the wire, which is what the platform actually reads.
		b, err := protojson.Marshal(in)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(b), "metadata") {
			t.Errorf("request = %s, want no metadata field on the wire", b)
		}
	}
}

// TestPrintSupersedeReceiptEchoesTheBoundary verifies the receipt says what the
// CLI resolved the boundary to, and that the prior row survives. An input
// spelled one way and meant another is otherwise invisible until a later
// time-travel read answers with it.
func TestPrintSupersedeReceiptEchoesTheBoundary(t *testing.T) {
	commit := timestamppb.New(time.Date(2026, 8, 17, 9, 0, 0, 0, time.UTC))
	validAt := timestamppb.New(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	out := captureStdout(t, func() {
		printSupersedeReceipt(commit, "c-1", "c-2", validAt, nil)
	})

	for _, want := range []string{"c-1", "c-2", "valid from", "still readable as history"} {
		if !strings.Contains(out, want) {
			t.Errorf("receipt = %q, want it to mention %q", out, want)
		}
	}
	// The boundary is echoed in the caller's own clock as well as in UTC. A
	// bare date typed east of Greenwich resolves to the previous UTC day, and a
	// receipt carrying only the UTC form makes a correct reading look like an
	// off-by-one-day.
	if !strings.Contains(out, validAt.AsTime().Local().Format(expiryDisplayLayout)) {
		t.Errorf("receipt = %q, want the boundary in the caller's local zone", out)
	}
	if !strings.Contains(out, "2026-08-01T00:00:00Z") {
		t.Errorf("receipt = %q, want the stored UTC instant alongside it", out)
	}
}

// TestMemoryWriteReceiptsRefuseProjection verifies a write receipt behaves as
// every other acknowledgement does under the CLI-wide output contract: it
// publishes no field vocabulary, so a projection is refused rather than
// silently ignored.
func TestMemoryWriteReceiptsRefuseProjection(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable, fields: []string{"commitTimestamp"}}

	err := printReceipt(&agentpb.CommitMemoryResponse{}, func() {})
	var refusal *cliError
	if !errors.As(err, &refusal) || refusal.Reason() != ReasonUnknownField {
		t.Fatalf("err = %v, want a %s refusal", err, ReasonUnknownField)
	}
}
