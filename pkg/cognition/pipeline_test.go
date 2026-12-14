package cognition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/redact"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeModel returns canned answers and counts round-trips.
type fakeModel struct {
	answers []string
	calls   atomic.Int32
	prompts []string
	systems []string
	err     error
	// tokens, when set, is the (prompt, output) usage call n reports, and errs is
	// the error call n returns WITH that usage, which is the shape a response the
	// model layer rejected has (MAX_TOKENS, blocked). Either may be shorter than the
	// call count; a missing entry is zero usage and no error.
	tokens [][2]int
	errs   []error
	// bounds records the output bound each call was made under.
	bounds []int
}

func (m *fakeModel) Generate(_ context.Context, ep Endpoint, req GenerateRequest) (GenerateResponse, error) {
	n := int(m.calls.Add(1)) - 1
	m.bounds = append(m.bounds, ep.MaxOutputTokens)
	m.prompts = append(m.prompts, req.Prompt)
	m.systems = append(m.systems, req.System)
	if m.err != nil {
		return GenerateResponse{}, m.err
	}
	var usage GenerateResponse
	if n < len(m.tokens) {
		usage.PromptTokens, usage.OutputTokens = m.tokens[n][0], m.tokens[n][1]
	}
	if n < len(m.errs) && m.errs[n] != nil {
		return usage, m.errs[n]
	}
	if n >= len(m.answers) {
		return GenerateResponse{}, errors.New("fakeModel: unexpected extra call")
	}
	usage.JSON = json.RawMessage(m.answers[n])
	return usage, nil
}

// harness wires a Formation over fake substrate handlers and records what they saw.
type harness struct {
	f       *Formation
	model   *fakeModel
	commits []*agentpb.CommitMemoryRequest
	records []*IdempotencyRecord
	// queries is appended from recall's concurrent queries, so it is guarded.
	// Read it only after Form has returned.
	mu         sync.Mutex
	queries    []*agentpb.QueryMemoryRequest
	commitErr  error
	semantic   []*agentpb.SemanticMatch
	graphRows  []*structpb.Struct
	commitResp *agentpb.CommitMemoryResponse
	// query, when set, answers recall in place of the canned semantic and graph
	// results. It is called concurrently.
	query func(context.Context, *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error)
}

func newHarness(t *testing.T, answers ...string) *harness {
	t.Helper()
	h := &harness{
		model:      &fakeModel{answers: answers},
		commitResp: &agentpb.CommitMemoryResponse{VectorRows: 1},
	}
	f, err := New(Params{
		Model:    h.model,
		Endpoint: Endpoint{Project: "p", Location: "asia-northeast1", Model: "m"},
		Scrubber: redact.None{},
		Commit: func(_ context.Context, in *agentpb.CommitMemoryRequest, rec *IdempotencyRecord) (*agentpb.CommitMemoryResponse, error) {
			h.commits = append(h.commits, in)
			h.records = append(h.records, rec)
			if h.commitErr != nil {
				return nil, h.commitErr
			}
			return h.commitResp, nil
		},
		Query: func(ctx context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
			h.mu.Lock()
			h.queries = append(h.queries, in)
			h.mu.Unlock()
			if h.query != nil {
				return h.query(ctx, in)
			}
			return &agentpb.QueryMemoryResponse{
				Semantic: &agentpb.SemanticResult{Matches: h.semantic},
				Graph:    &agentpb.GraphResult{Rows: h.graphRows},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.f = f
	return h
}

func turns(texts ...string) []*agentpb.ConversationTurn {
	out := make([]*agentpb.ConversationTurn, 0, len(texts))
	for _, s := range texts {
		out = append(out, &agentpb.ConversationTurn{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: s})
	}
	return out
}

func form(t *testing.T, h *harness, ts []*agentpb.ConversationTurn) *agentpb.FormMemoryResponse {
	t.Helper()
	resp, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: ts})
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	return resp
}

// A formation path built without a scrubber is refused at construction. The nil and
// the None{} cases behave identically today, so the point is that they must not be
// spelled identically.
func TestFormationRequiresAScrubber(t *testing.T) {
	_, err := New(Params{
		Model: &fakeModel{},
		Commit: func(context.Context, *agentpb.CommitMemoryRequest, *IdempotencyRecord) (*agentpb.CommitMemoryResponse, error) {
			return nil, nil
		},
		Query: func(context.Context, *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
			return nil, nil
		},
	})
	if !errors.Is(err, ErrNoScrubber) {
		t.Fatalf("New with no scrubber = %v, want ErrNoScrubber", err)
	}
}

// maskingScrubber stands in for a detector that is not configured today, so the
// seam's plumbing is exercised rather than taken on trust.
type maskingScrubber struct{ find string }

func (m maskingScrubber) Scrub(s string) (string, int) {
	n := strings.Count(s, m.find)
	if n == 0 {
		return s, 0
	}
	return strings.ReplaceAll(s, m.find, "[MASKED]"), n
}

// Turn content reaches the model THROUGH the seam, and what was masked is named in
// the receipt.
func TestTurnContentReachesTheModelThroughTheSeam(t *testing.T) {
	h := newHarness(t, `{"facts":[],"relationships":[]}`)
	h.f.Scrubber = maskingScrubber{find: "hunter2"}

	resp := form(t, h, []*agentpb.ConversationTurn{
		{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "nothing here"},
		{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "my password is hunter2", Tools: []*agentpb.ToolTrace{
			{ToolUsed: "login", ToolInput: "hunter2"},
		}},
	})

	if strings.Contains(h.model.prompts[0], "hunter2") {
		t.Error("unmasked content reached the model")
	}
	if !strings.Contains(h.model.prompts[0], "[MASKED]") {
		t.Error("masked content did not reach the model")
	}
	if len(resp.GetRedactions()) != 1 {
		t.Fatalf("receipt names %d redactions, want 1", len(resp.GetRedactions()))
	}
	// The turn is named, and both the content and the tool trace were counted: the
	// seam covers everything that leaves, not just the turn body.
	if got := resp.GetRedactions()[0]; got.GetTurnIndex() != 1 || got.GetMaskedCount() != 2 {
		t.Errorf("redaction = turn %d, %d masked; want turn 1, 2 masked", got.GetTurnIndex(), got.GetMaskedCount())
	}
}

// Oversize submissions are refused BEFORE the model call, and refused rather than
// truncated: forming from a prefix would leave the caller believing the tail was
// considered.
func TestInputBoundsRefuseBeforeTheModelCall(t *testing.T) {
	h := newHarness(t, `{"facts":[],"relationships":[]}`)
	h.f.Limits.MaxTurns = 2

	_, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("a", "b", "c")})
	if !errors.Is(err, ErrTooManyTurns) {
		t.Fatalf("too many turns = %v, want ErrTooManyTurns", err)
	}

	h.f.Limits.MaxTurns = 200
	h.f.Limits.MaxInputTokens = 4
	_, err = h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{
		Turns: turns(strings.Repeat("long ", 200)),
	})
	if !errors.Is(err, ErrInputTooLarge) {
		t.Fatalf("oversize input = %v, want ErrInputTooLarge", err)
	}

	if n := h.model.calls.Load(); n != 0 {
		t.Errorf("the model was called %d times for a refused submission, want 0", n)
	}
	if len(h.commits) != 0 {
		t.Error("a refused submission reached the commit path")
	}
}

// Extraction beyond the cap is DROPPED and the drop is reported, so a caller can
// tell that the conversation held more than one formation can carry.
func TestCandidateCapIsReportedNotSilent(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"a"},{"text":"b"},{"text":"c"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"},{"candidate":"c1","decision":"new"}]}`)
	h.f.Limits.MaxCandidates = 2

	resp := form(t, h, turns("hello"))
	if got := resp.GetCandidatesDropped(); got != 1 {
		t.Errorf("candidates_dropped = %d, want 1", got)
	}
	if got := resp.GetCandidateCap(); got != 2 {
		t.Errorf("candidate_cap = %d, want 2", got)
	}
	if got := len(resp.GetCandidates()); got != 2 {
		t.Errorf("receipt carries %d candidates, want the 2 that survived the cap", got)
	}
}

// Exactly two model round-trips, whatever the candidate count. The batching is the
// cost property the design promises, and a per-candidate reconciliation call would
// pass every other test in this file.
func TestExactlyTwoModelRoundTrips(t *testing.T) {
	for _, n := range []int{1, 5, 25} {
		facts := make([]string, n)
		decisions := make([]string, n)
		for i := range facts {
			facts[i] = `{"text":"fact ` + string(rune('a'+i%26)) + `"}`
			decisions[i] = `{"candidate":"c` + itoa(i) + `","decision":"new"}`
		}
		h := newHarness(t,
			`{"facts":[`+strings.Join(facts, ",")+`],"relationships":[]}`,
			`{"decisions":[`+strings.Join(decisions, ",")+`]}`)

		form(t, h, turns("hello"))
		if got := h.model.calls.Load(); got != 2 {
			t.Errorf("%d candidates cost %d model calls, want 2", n, got)
		}
		// Recall is per candidate and involves no model.
		if got := len(h.queries); got != n {
			t.Errorf("%d candidates cost %d recall queries, want %d", n, got, n)
		}
	}
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}

// A conversation holding nothing memorable is a SUCCESSFUL formation of nothing,
// and it must not write a row.
func TestEmptyExtractionWritesNothing(t *testing.T) {
	h := newHarness(t, `{"facts":[],"relationships":[]}`)
	resp := form(t, h, turns("hi", "hello"))

	if len(resp.GetCandidates()) != 0 {
		t.Errorf("receipt carries %d candidates, want 0", len(resp.GetCandidates()))
	}
	if len(h.commits) != 0 {
		t.Error("a zero-candidate formation issued a commit")
	}
	if n := h.model.calls.Load(); n != 1 {
		t.Errorf("model called %d times, want 1 (no reconciliation with no candidates)", n)
	}
}

// Every candidate known means no write either, but the receipt still explains
// itself: that is what distinguishes "already knew this" from "found nothing".
func TestAllKnownWritesNothingButExplains(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Tokyo"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"known","matches":"m0"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: "chunk-1", RawContent: "the user lives in Tokyo"}}

	resp := form(t, h, turns("I live in Tokyo"))
	if len(h.commits) != 0 {
		t.Error("an all-known formation issued a commit")
	}
	if len(resp.GetCandidates()) != 1 {
		t.Fatalf("receipt carries %d candidates, want 1", len(resp.GetCandidates()))
	}
	c := resp.GetCandidates()[0]
	if c.GetDecision() != agentpb.MemoryDecision_MEMORY_DECISION_KNOWN {
		t.Errorf("decision = %v, want KNOWN", c.GetDecision())
	}
	if c.GetMatchedId() != "chunk-1" {
		t.Errorf("matched_id = %q, want the memory that already held it", c.GetMatchedId())
	}
}

// A new fact becomes an idempotent chunk write carrying the content-derived id.
func TestNewFactBecomesAChunkWrite(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user prefers dark mode","attributes":[{"key":"topic","value":"ui"}]}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"}]}`)

	resp := form(t, h, turns("I prefer dark mode"))
	if len(h.commits) != 1 {
		t.Fatalf("issued %d commits, want 1", len(h.commits))
	}
	req := h.commits[0]
	if len(req.GetVectors()) != 1 {
		t.Fatalf("commit carries %d chunks, want 1", len(req.GetVectors()))
	}
	v := req.GetVectors()[0]
	if v.GetRawContent() != "the user prefers dark mode" {
		t.Errorf("chunk content = %q", v.GetRawContent())
	}
	if v.GetMetadata()["topic"] != "ui" {
		t.Errorf("chunk metadata = %v, want the extracted attribute", v.GetMetadata())
	}
	if v.GetChunkId() != resp.GetCandidates()[0].GetCandidateId() {
		t.Error("the receipt's candidate id is not the id that was written")
	}
	if req.GetScopeId() != "agent-1" {
		t.Errorf("commit scope = %q, want the route's", req.GetScopeId())
	}
	// The turns ride in the same commit, so the input is recoverable.
	if req.GetLog() == nil || !strings.Contains(req.GetLog().GetToolInput(), "I prefer dark mode") {
		t.Error("the submitted turns were not committed as the log step")
	}
}

// An identically-worded fact re-extracted derives the SAME id, so the substrate's
// idempotent upsert converges it onto one row.
func TestIdenticalFactsConverge(t *testing.T) {
	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		h := newHarness(t,
			`{"facts":[{"text":"The  user   lives in TOKYO "}],"relationships":[]}`,
			`{"decisions":[{"candidate":"c0","decision":"new"}]}`)
		resp := form(t, h, turns("hello"))
		ids[resp.GetCandidates()[0].GetCandidateId()] = true
	}
	if len(ids) != 1 {
		t.Errorf("re-extraction derived %d ids, want 1", len(ids))
	}

	// A different scope derives a different id for the same sentence, so an id
	// cannot correlate one tenant's memory with another's.
	a := deriveID("fct", "agent-1", "the user lives in Tokyo")
	b := deriveID("fct", "agent-2", "the user lives in Tokyo")
	if a == b {
		t.Error("the same sentence derives the same id in two scopes")
	}
}

// A revision becomes a SUPERSESSION in the same commit, never a re-upsert of the
// superseded id.
func TestRevisionSupersedesInTheSameCommit(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: "chunk-tokyo", RawContent: "the user lives in Tokyo"}}

	resp := form(t, h, turns("I moved to Osaka"))
	if len(h.commits) != 1 {
		t.Fatalf("issued %d commits, want 1 (a revision rides with everything else)", len(h.commits))
	}
	req := h.commits[0]
	sup := req.GetSupersessions().GetChunks()
	if len(sup) != 1 {
		t.Fatalf("commit carries %d chunk supersessions, want 1", len(sup))
	}
	if sup[0].GetPriorChunkId() != "chunk-tokyo" {
		t.Errorf("prior chunk = %q, want chunk-tokyo", sup[0].GetPriorChunkId())
	}
	// THE CENTRAL ASSERTION: the replacement is a new id, and the superseded id is
	// nowhere in a write section. A re-upsert of chunk-tokyo would replace its
	// content and destroy the history the decision exists to keep.
	if sup[0].GetNewChunk().GetChunkId() == "chunk-tokyo" {
		t.Error("the replacement reused the superseded id")
	}
	for _, v := range req.GetVectors() {
		if v.GetChunkId() == "chunk-tokyo" {
			t.Error("the superseded chunk was re-upserted in a write section")
		}
	}
	if sup[0].GetNewChunk().GetValidAt() == nil {
		t.Error("the replacement carries no valid_at; the supersession boundary is required")
	}
	if got := resp.GetCandidates()[0].GetMatchedId(); got != "chunk-tokyo" {
		t.Errorf("receipt matched_id = %q, want the superseded assertion", got)
	}
}

// A contradicting RELATIONSHIP supersedes the edge recall surfaced. Without the
// graph half of recall no relationship could ever be revised.
func TestRelationshipRevisionSupersedesAnEdge(t *testing.T) {
	h := newHarness(t,
		`{"facts":[],"relationships":[{"source":"the user","type":"LIVES_IN","target":"Osaka","text":"the user lives in Osaka"}]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	row, _ := structpb.NewStruct(map[string]any{
		"n0_id": "ent-user", "n0_label": "the user",
		"e0_id": "edge-tokyo", "e0_type": "LIVES_IN",
		"n1_id": "ent-tokyo", "n1_label": "Tokyo",
	})
	h.graphRows = []*structpb.Struct{row}

	form(t, h, turns("I moved to Osaka"))

	// The graph section of the recall query was anchored on the candidate's own
	// derived source-entity id, not on a label.
	q := h.queries[0]
	if q.GetGraph() == nil {
		t.Fatal("a relationship candidate ran no graph recall")
	}
	if k := q.GetGraph().GetStart().GetFilters()[0].GetKey(); k != "NodeId" {
		t.Errorf("graph recall anchored on %q, want NodeId", k)
	}
	if got := q.GetGraph().GetSteps()[0].GetRelationshipType(); got != "LIVES_IN" {
		t.Errorf("graph recall hop type = %q, want the candidate's", got)
	}

	sup := h.commits[0].GetSupersessions().GetEdges()
	if len(sup) != 1 {
		t.Fatalf("commit carries %d edge supersessions, want 1", len(sup))
	}
	if sup[0].GetPriorEdgeId() != "edge-tokyo" {
		t.Errorf("prior edge = %q, want edge-tokyo", sup[0].GetPriorEdgeId())
	}
	// The replacement's endpoints are written, because a revision can introduce an
	// entity the workspace has never seen.
	var sawOsaka bool
	for _, n := range h.commits[0].GetGraph().GetNodes() {
		if n.GetLabel() == "Osaka" {
			sawOsaka = true
		}
	}
	if !sawOsaka {
		t.Error("the replacement edge's new endpoint was not written")
	}
}

// A revision naming a memory of a different TYPE is refused rather than written:
// the replacement would land on a different table from the assertion it claims to
// close, leaving the original current.
func TestRevisionAcrossTypesIsRefused(t *testing.T) {
	h := newHarness(t,
		`{"facts":[],"relationships":[{"source":"the user","type":"LIVES_IN","target":"Osaka","text":"the user lives in Osaka"}]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: "chunk-tokyo", RawContent: "the user lives in Tokyo"}}

	resp := form(t, h, turns("I moved to Osaka"))
	c := resp.GetCandidates()[0]
	if c.GetDecision() != agentpb.MemoryDecision_MEMORY_DECISION_REJECTED {
		t.Fatalf("decision = %v, want REJECTED", c.GetDecision())
	}
	if !strings.Contains(c.GetRejectionReason(), "different type") {
		t.Errorf("rejection reason = %q", c.GetRejectionReason())
	}
	if len(h.commits) != 0 {
		t.Error("a refused revision reached the commit path")
	}
}

// NO DECISION PATH EMITS A DELETE. The assertion is over the whole built request,
// so a future decision that tried to would have to add a field this checks.
func TestNoDecisionPathDeletesOrOverwrites(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"new fact"},{"text":"revised fact"},{"text":"known fact"}],"relationships":[]}`,
		`{"decisions":[
			{"candidate":"c0","decision":"new"},
			{"candidate":"c1","decision":"revised","matches":"m0"},
			{"candidate":"c2","decision":"known"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: "prior-chunk", RawContent: "prior fact"}}

	form(t, h, turns("hello"))
	req := h.commits[0]

	// The one existing id this formation touched appears ONLY as a supersession's
	// prior id: never in a write section, which would replace its content.
	for _, v := range req.GetVectors() {
		if v.GetChunkId() == "prior-chunk" {
			t.Error("an existing chunk id appears in a write section")
		}
	}
	for _, e := range req.GetGraph().GetEdges() {
		if e.GetEdgeId() == "prior-chunk" {
			t.Error("an existing id appears in a graph write section")
		}
	}
	if n := len(req.GetSupersessions().GetChunks()); n != 1 {
		t.Errorf("supersessions = %d, want 1", n)
	}
}

// A commit failure is a formation failure: no receipt describing writes that did
// not happen.
func TestCommitFailureFailsTheFormation(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"a fact"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	h.commitErr = errors.New("section failed")

	if _, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("hello")}); err == nil {
		t.Fatal("a failed commit reported success")
	}
}

// ---------------------------------------------------------------------------
// fix-date-blind-reconcile: a formation is anchored in when its conversation took
// place, and a revision may only retire a memory older than that conversation.
// ---------------------------------------------------------------------------

// formAt runs a formation declaring when the conversation took place.
func formAt(t *testing.T, h *harness, at time.Time, ts []*agentpb.ConversationTurn) *agentpb.FormMemoryResponse {
	t.Helper()
	resp, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{
		Turns:      ts,
		ObservedAt: timestamppb.New(at),
	})
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	return resp
}

// dated is a semantic match carrying a valid-time start, which is what recall now
// hands reconciliation for a fact.
func dated(id, content string, validAt time.Time) *agentpb.SemanticMatch {
	return &agentpb.SemanticMatch{ChunkId: id, RawContent: content, ValidAt: timestamppb.New(validAt)}
}

// THE DEFECT THIS CHANGE EXISTS TO FIX. A conversation that recounts history states
// an OLDER fact than the memory it contradicts. Reconciliation calling that a
// revision would close the CURRENT memory's validity window and install the stale
// fact in its place, and report success doing it.
//
// The model is made to answer "revised" here deliberately: the prompt asks it not
// to, and this test is about what happens when it does anyway.
func TestRecountedHistoryDoesNotRetireTheCurrentFact(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	// The workspace holds "Tokyo", valid since 2026. The conversation is from 2023.
	current := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	h.semantic = []*agentpb.SemanticMatch{dated("chunk-tokyo", "the user lives in Tokyo", current)}

	resp := formAt(t, h, time.Date(2023, 5, 20, 12, 17, 0, 0, time.UTC),
		turns("I used to live in Osaka before I moved"))

	if len(h.commits) != 0 {
		req := h.commits[0]
		if len(req.GetSupersessions().GetChunks()) > 0 {
			t.Error("a conversation OLDER than the memory it contradicts retired that memory")
		}
		for _, v := range req.GetVectors() {
			if v.GetChunkId() == "chunk-tokyo" {
				t.Error("the current memory was re-upserted by an older conversation")
			}
		}
	}
	cands := resp.GetCandidates()
	if len(cands) != 1 {
		t.Fatalf("receipt carries %d candidates, want 1", len(cands))
	}
	if got := cands[0].GetDecision(); got != agentpb.MemoryDecision_MEMORY_DECISION_REJECTED {
		t.Errorf("decision = %v, want REJECTED", got)
	}
	// The reason has to NAME the ordering, because it is the caller's only signal
	// that the model got the direction of time wrong.
	if r := cands[0].GetRejectionReason(); !strings.Contains(r, "became valid after this conversation") {
		t.Errorf("rejection reason = %q, want it to name the ordering", r)
	}
	// NOT quietly rewritten into a write. Reinterpreting a decision would store
	// memory nothing decided to store.
	if got := cands[0].GetMatchedId(); got != "" {
		t.Errorf("a rejected revision still named a matched id %q", got)
	}
}

// The mirror image: the conversation is LATER than the memory it contradicts, so
// the revision is exactly what it claims to be and is carried out, with the
// conversation's own instant as the boundary rather than the wall clock.
func TestDatedRevisionUsesTheConversationsDate(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	was := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
	moved := time.Date(2023, 5, 20, 12, 17, 0, 0, time.UTC)
	h.semantic = []*agentpb.SemanticMatch{dated("chunk-tokyo", "the user lives in Tokyo", was)}

	resp := formAt(t, h, moved, turns("I moved to Osaka"))

	sup := h.commits[0].GetSupersessions().GetChunks()
	if len(sup) != 1 {
		t.Fatalf("commit carries %d chunk supersessions, want 1", len(sup))
	}
	if got := sup[0].GetNewChunk().GetValidAt().AsTime(); !got.Equal(moved) {
		t.Errorf("supersession boundary = %v, want the conversation's %v", got, moved)
	}
	if got := resp.GetCandidates()[0].GetMatchedId(); got != "chunk-tokyo" {
		t.Errorf("receipt matched_id = %q, want the superseded assertion", got)
	}
}

// A NEW fact from a dated conversation is valid FROM that conversation, on both
// memory types. This is what makes formed memory answerable by valid-time travel
// for a backfill: without it every imported fact claims to have become true at
// ingest.
func TestDatedNewMemoryIsValidFromTheConversation(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"}],"relationships":[{"source":"the user","type":"LIVES_IN","target":"Osaka","text":"the user lives in Osaka"}]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"},{"candidate":"c1","decision":"new"}]}`)
	at := time.Date(2023, 5, 20, 12, 17, 0, 0, time.UTC)

	formAt(t, h, at, turns("I moved to Osaka"))

	req := h.commits[0]
	if len(req.GetVectors()) != 1 {
		t.Fatalf("commit carries %d chunks, want 1", len(req.GetVectors()))
	}
	if got := req.GetVectors()[0].GetValidAt().AsTime(); !got.Equal(at) {
		t.Errorf("new chunk ValidAt = %v, want the conversation's %v", got, at)
	}
	if len(req.GetGraph().GetEdges()) != 1 {
		t.Fatalf("commit carries %d edges, want 1", len(req.GetGraph().GetEdges()))
	}
	if got := req.GetGraph().GetEdges()[0].GetValidAt().AsTime(); !got.Equal(at) {
		t.Errorf("new edge ValidAt = %v, want the conversation's %v", got, at)
	}
}

// AN UNDATED FORMATION WRITES WHAT IT ALWAYS WROTE, which is the compatibility half
// of this change and is not merely cosmetic.
//
// A chunk and an edge do not default alike in the substrate: an edge with no
// valid-time gets the commit timestamp, a chunk leaves the column NULL and is
// treated as valid since the beginning of time. So stamping "now" onto an undated
// formation's chunks would CHANGE what a valid-time query as of an instant before
// the formation returns, for a caller who never asked for anything.
func TestUndatedFormationWritesNoExplicitValidTime(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"}],"relationships":[{"source":"the user","type":"LIVES_IN","target":"Osaka","text":"the user lives in Osaka"}]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"},{"candidate":"c1","decision":"new"}]}`)

	form(t, h, turns("I moved to Osaka"))

	req := h.commits[0]
	if v := req.GetVectors()[0].GetValidAt(); v != nil {
		t.Errorf("an undated formation stamped a chunk ValidAt of %v; the substrate's own default must stand", v.AsTime())
	}
	if e := req.GetGraph().GetEdges()[0].GetValidAt(); e != nil {
		t.Errorf("an undated formation stamped an edge ValidAt of %v; the substrate's own default must stand", e.AsTime())
	}
}

// An undated formation still supersedes, and its boundary is the wall clock, which
// is exactly what it was before this change. One boundary for the whole formation,
// so two revisions in one conversation share an instant.
func TestUndatedRevisionStillUsesTheWallClock(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: "chunk-tokyo", RawContent: "the user lives in Tokyo"}}

	before := time.Now()
	form(t, h, turns("I moved to Osaka"))
	after := time.Now()

	sup := h.commits[0].GetSupersessions().GetChunks()
	if len(sup) != 1 {
		t.Fatalf("commit carries %d chunk supersessions, want 1", len(sup))
	}
	got := sup[0].GetNewChunk().GetValidAt().AsTime()
	if got.Before(before) || got.After(after) {
		t.Errorf("undated supersession boundary %v is outside the call window [%v, %v]", got, before, after)
	}
}

// A memory the workspace cannot date may be revised by anything. Every chunk
// written before this change has no valid-time start and none can be backfilled, so
// refusing these would freeze revision on every existing workspace.
func TestLegacyMemoryWithoutValidAtCanBeRevised(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	// No ValidAt on the match: the pre-temporal case.
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: "chunk-tokyo", RawContent: "the user lives in Tokyo"}}

	// A conversation from long ago still revises it, because "not recorded" means
	// valid since the beginning of time rather than "unknown, so refuse".
	resp := formAt(t, h, time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC), turns("I moved to Osaka"))

	if len(h.commits[0].GetSupersessions().GetChunks()) != 1 {
		t.Error("a memory with no recorded valid-time start was not revisable")
	}
	if got := resp.GetCandidates()[0].GetDecision(); got != agentpb.MemoryDecision_MEMORY_DECISION_REVISED {
		t.Errorf("decision = %v, want REVISED", got)
	}
}

// The guard covers RELATIONSHIPS too, and the edge half is where it bites first in
// practice: an edge written with no valid-time already carries the commit
// timestamp, so pre-existing formed edges are dated and a backfill can meet one.
func TestEdgeRevisionRespectsTheOrdering(t *testing.T) {
	h := newHarness(t,
		`{"facts":[],"relationships":[{"source":"the user","type":"LIVES_IN","target":"Osaka","text":"the user lives in Osaka"}]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	row, _ := structpb.NewStruct(map[string]any{
		"n0_id": "ent-user", "n0_label": "the user",
		"e0_id": "edge-tokyo", "e0_type": "LIVES_IN",
		// The traversal renders an edge's valid-time start as RFC 3339, because a
		// graph row is a schemaless map with no time type.
		"e0_valid_at": "2026-03-01T00:00:00Z",
		"n1_id":       "ent-tokyo", "n1_label": "Tokyo",
	})
	h.graphRows = []*structpb.Struct{row}

	resp := formAt(t, h, time.Date(2023, 5, 20, 12, 17, 0, 0, time.UTC), turns("I used to live in Osaka"))

	if len(h.commits) != 0 && len(h.commits[0].GetSupersessions().GetEdges()) > 0 {
		t.Error("an older conversation retired a newer relationship")
	}
	if got := resp.GetCandidates()[0].GetDecision(); got != agentpb.MemoryDecision_MEMORY_DECISION_REJECTED {
		t.Errorf("decision = %v, want REJECTED", got)
	}
}

// The prompt STATES both halves of the comparison it asks the model to make: when
// the conversation took place, and when each recalled memory became valid. Neither
// was stated before this change, which is why the model had no way to tell a
// revision from a recounted history.
func TestReconcilePromptStatesTheDates(t *testing.T) {
	at := time.Date(2023, 5, 20, 12, 17, 0, 0, time.UTC)
	since := time.Date(2022, 1, 2, 3, 4, 5, 0, time.UTC)
	cands := []Candidate{{Ref: "c0", Kind: KindFact, Text: "the user lives in Osaka"}}
	recalled := map[string][]Recalled{"c0": {
		{Ref: "m0", Kind: KindFact, Text: "the user lives in Tokyo", ValidAt: &since},
		{Ref: "m1", Kind: KindFact, Text: "the user dislikes commuting"},
	}}

	got := renderReconcilePrompt(cands, recalled, observation{at: at, declared: true})

	if !strings.Contains(got, "This conversation took place at 2023-05-20T12:17:00Z") {
		t.Errorf("the prompt does not state the conversation's instant:\n%s", got)
	}
	if !strings.Contains(got, "m0 [valid since 2022-01-02T03:04:05Z]") {
		t.Errorf("the prompt does not date the recalled memory:\n%s", got)
	}
	// An unrecorded start SAYS SO. Omitting it would leave the model a missing
	// premise it cannot see; defaulting it to an instant would be a wrong one.
	if !strings.Contains(got, "m1 [valid since not recorded]") {
		t.Errorf("the prompt does not name an unrecorded start as unrecorded:\n%s", got)
	}
	// Deterministic, which the renderer has always promised: two identical
	// formations must produce an identical prompt.
	if again := renderReconcilePrompt(cands, recalled, observation{at: at, declared: true}); again != got {
		t.Error("the rendered prompt is not deterministic")
	}
}

// The system prompt tells the model which way a contradiction points. Pinned
// because the platform-side guard REJECTS a wrongly-ordered revision, so a prompt
// that stopped explaining the rule would turn a correct answer into a rejected
// candidate rather than a wrong write.
func TestReconcileSystemPromptExplainsTheOrdering(t *testing.T) {
	lower := strings.ToLower(reconcileSystem)
	for _, want := range []string{"took place after", "recounting history", "not recorded"} {
		if !strings.Contains(lower, want) {
			t.Errorf("the reconcile system prompt does not mention %q", want)
		}
	}
}

// The observation instant is part of a request's identity for the formation key.
// Two calls with the same turns and different instants form different memory, so
// the second is a key REUSE and must be refused rather than answered with the
// first's receipt.
func TestFingerprintCoversTheObservationInstant(t *testing.T) {
	ts := turns("I moved to Osaka")
	at := time.Date(2023, 5, 20, 12, 17, 0, 0, time.UTC)

	undatedA := Fingerprint(&agentpb.FormMemoryRequest{Turns: ts})
	undatedB := Fingerprint(&agentpb.FormMemoryRequest{Turns: ts})
	datedA := Fingerprint(&agentpb.FormMemoryRequest{Turns: ts, ObservedAt: timestamppb.New(at)})
	datedB := Fingerprint(&agentpb.FormMemoryRequest{Turns: ts, ObservedAt: timestamppb.New(at)})
	other := Fingerprint(&agentpb.FormMemoryRequest{Turns: ts, ObservedAt: timestamppb.New(at.Add(time.Second))})
	epoch := Fingerprint(&agentpb.FormMemoryRequest{Turns: ts, ObservedAt: timestamppb.New(time.Unix(0, 0))})

	if undatedA != undatedB || datedA != datedB {
		t.Error("Fingerprint is not deterministic")
	}
	if datedA == other {
		t.Error("two different instants fingerprint the same; a resend with a new date would replay the old receipt")
	}
	if datedA == undatedA {
		t.Error("a dated request fingerprints as an undated one")
	}
	// AN UNDATED REQUEST MUST HASH AS IT DID BEFORE THIS FIELD EXISTED, or every key
	// stored before the deploy stops matching its own resend and is refused as a
	// reuse. Pinned by hashing the turns exactly as the pre-change function did.
	h := sha256.New()
	for _, tn := range ts {
		fmt.Fprintf(h, "r%d:", int32(tn.GetRole()))
		fmt.Fprintf(h, "%d:%s", len(tn.GetContent()), tn.GetContent())
	}
	if want := hex.EncodeToString(h.Sum(nil)); undatedA != want {
		t.Errorf("an undated request's fingerprint changed: got %s, want the pre-change %s", undatedA, want)
	}
	// "No instant" and "the epoch" are different requests, which is what the
	// non-empty marker on the dated branch buys.
	if epoch == undatedA {
		t.Error("naming the epoch fingerprints as naming no instant at all")
	}
}

// Every formed fact carries where it came from. This is the write half of
// add-formation-source-reference: the read half is a caller following the reference,
// and it is worthless if the reference is not on the row.
func TestFormedFactCarriesItsProvenance(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"The user prefers oat milk.","source_turns":[0,2],
		            "attributes":[{"key":"topic","value":"diet"}]}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	form(t, h, turns("i prefer oat milk", "noted", "especially in coffee"))

	if len(h.commits) != 1 {
		t.Fatalf("issued %d commits, want 1", len(h.commits))
	}
	req := h.commits[0]
	if len(req.GetVectors()) != 1 {
		t.Fatalf("wrote %d chunks, want 1", len(req.GetVectors()))
	}
	md := req.GetVectors()[0].GetMetadata()

	// The reference names THIS formation's step, the one riding in the same commit.
	if got, want := md[keySourceStep], req.GetLog().GetStepId(); got != want {
		t.Errorf("%s = %q, want the commit's own step %q", keySourceStep, got, want)
	}
	if got := md[keySourceTurns]; got != "0,2" {
		t.Errorf("%s = %q, want %q", keySourceTurns, got, "0,2")
	}
	// The extracted attribute is still there: provenance is added, not substituted.
	if got := md["topic"]; got != "diet" {
		t.Errorf("extracted attribute lost: %v", md)
	}
}

// A fact whose turn claim was unusable is still stored and still names its
// conversation. Absent is the honest answer for "where in it", and it is
// distinguishable from turn 0.
func TestFormedFactWithoutUsableTurnsKeepsTheStepReference(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"The user prefers oat milk.","source_turns":[40]}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	form(t, h, turns("i prefer oat milk"))

	md := h.commits[0].GetVectors()[0].GetMetadata()
	if md[keySourceStep] == "" {
		t.Errorf("no step reference: %v", md)
	}
	if _, ok := md[keySourceTurns]; ok {
		t.Errorf("%s is present for an unusable claim: %v", keySourceTurns, md)
	}
}

// A revision's REPLACEMENT chunk carries this conversation's provenance, and the
// chunk it retires keeps its own. That is what makes the history readable: each
// stored state names the conversation that produced it.
func TestRevisionReplacementCarriesItsOwnProvenance(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"The user leads five engineers.","source_turns":[0]}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"revised","matches":"m0"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{
		ChunkId: "fct_prior", RawContent: "The user leads a team of 4 engineers.",
	}}
	form(t, h, turns("i lead five engineers now"))

	req := h.commits[0]
	sup := req.GetSupersessions().GetChunks()
	if len(sup) != 1 {
		t.Fatalf("wrote %d chunk supersessions, want 1", len(sup))
	}
	md := sup[0].GetNewChunk().GetMetadata()
	if got, want := md[keySourceStep], req.GetLog().GetStepId(); got != want {
		t.Errorf("replacement %s = %q, want %q", keySourceStep, got, want)
	}
	if got := md[keySourceTurns]; got != "0" {
		t.Errorf("replacement %s = %q, want %q", keySourceTurns, got, "0")
	}
	// The retired chunk is named for closing, never rewritten, so nothing here
	// touches its metadata.
	if sup[0].GetPriorChunkId() != "fct_prior" {
		t.Errorf("prior chunk = %q, want fct_prior", sup[0].GetPriorChunkId())
	}
}

// The candidate's own attribute map is not mutated by stamping, so the receipt keeps
// reporting what extraction produced rather than what the platform added.
func TestProvenanceStampDoesNotMutateExtractedAttributes(t *testing.T) {
	c := Candidate{
		Kind: KindFact, Text: "f", ID: "fct_1", SourceTurns: []int{1},
		Attributes: map[string]string{"topic": "ui"},
	}
	got := factMetadata(c, "frm_step")
	if len(c.Attributes) != 1 {
		t.Errorf("the candidate's attributes were mutated: %v", c.Attributes)
	}
	if _, ok := c.Attributes[keySourceStep]; ok {
		t.Errorf("the stamp leaked into the candidate: %v", c.Attributes)
	}
	if got[keySourceStep] != "frm_step" || got["topic"] != "ui" {
		t.Errorf("stamped metadata = %v", got)
	}
}

// oneFact and newDecision are the smallest extraction and reconciliation answers
// that make a formation reach its second model call and commit.
const (
	oneFact     = `{"facts":[{"text":"the user likes tea"}],"relationships":[]}`
	newDecision = `{"decisions":[{"candidate":"c0","decision":"new"}]}`
)

// A formation's usage is the SUM over its two calls, with input and output kept
// apart: they are priced differently, so a single total could not be priced.
func TestFormationUsageSumsBothCallsSeparately(t *testing.T) {
	h := newHarness(t, oneFact, newDecision)
	h.model.tokens = [][2]int{{100, 10}, {200, 25}}

	form(t, h, turns("I like tea"))
	if got := h.f.Usage(); got != (Usage{InputTokens: 300, OutputTokens: 35, Calls: 2, Attempts: 2}) {
		t.Fatalf("usage = %+v, want in 300 out 35 over 2 calls", got)
	}
}

// Reconciliation that answers with unusable JSON fails the formation, but the call
// returned and was billed, so it is counted alongside extraction.
func TestFormationUsageCountsUnusableReconciliation(t *testing.T) {
	h := newHarness(t, oneFact, `not json`)
	h.model.tokens = [][2]int{{100, 10}, {200, 25}}

	if _, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("I like tea")}); err == nil {
		t.Fatal("unusable reconciliation JSON must fail the formation")
	}
	if got := h.f.Usage(); got != (Usage{InputTokens: 300, OutputTokens: 35, Calls: 2, Attempts: 2}) {
		t.Fatalf("usage = %+v, want both calls counted", got)
	}
}

// Extraction the model layer rejects WITH usage (the MAX_TOKENS shape, where a
// thinking model spent its whole output budget) is counted as one call, and the
// formation still fails exactly as it would have.
func TestFormationUsageCountsRejectedExtraction(t *testing.T) {
	h := newHarness(t, oneFact, newDecision)
	h.model.tokens = [][2]int{{50, 900}}
	rejected := errors.New("cognition: generative call finished with MAX_TOKENS rather than STOP")
	h.model.errs = []error{rejected}

	_, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("I like tea")})
	if !errors.Is(err, rejected) {
		t.Fatalf("Form = %v, want the extraction's own error", err)
	}
	if got := h.f.Usage(); got != (Usage{InputTokens: 50, OutputTokens: 900, Calls: 1, Attempts: 1}) {
		t.Fatalf("usage = %+v, want the rejected response's counts as one call", got)
	}
}

// A reconciliation call that failed with no response (no reported usage) adds
// nothing, and is not counted as a call: only extraction is metered.
func TestFormationUsageSkipsACallWithNoResponse(t *testing.T) {
	h := newHarness(t, oneFact, newDecision)
	h.model.tokens = [][2]int{{100, 10}}
	h.model.errs = []error{nil, errors.New("cognition: generative call: context deadline exceeded")}

	if _, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("I like tea")}); err == nil {
		t.Fatal("a failed reconciliation call must fail the formation")
	}
	if got := h.f.Usage(); got != (Usage{InputTokens: 100, OutputTokens: 10, Calls: 1, Attempts: 2}) {
		// Two attempts, one reported call: the call with no response reached the model
		// (it is metered, add-free-tier) but reported no usage (no token counts).
		t.Fatalf("usage = %+v, want only extraction's counts, over two attempts", got)
	}
}

// A formation refused on its input bound never reaches the model, so it reports no
// calls, which is what keeps the handler from writing a token row for it.
func TestFormationUsageIsEmptyWhenRefusedBeforeTheModel(t *testing.T) {
	h := newHarness(t, oneFact, newDecision)
	h.model.tokens = [][2]int{{100, 10}, {200, 25}}
	h.f.Limits.MaxInputTokens = 4

	_, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns(strings.Repeat("long ", 200))})
	if !errors.Is(err, ErrInputTooLarge) {
		t.Fatalf("Form = %v, want ErrInputTooLarge", err)
	}
	if got := h.f.Usage(); got.Calls != 0 || got.InputTokens != 0 || got.OutputTokens != 0 {
		t.Fatalf("usage = %+v, want nothing for a formation refused before the model", got)
	}
}

// Every receipt reports the units its formation consumed: a committed one, and
// the stored record a replay is answered from (add-formation-units, design D4).
func TestCommittedReceiptAndRecordCarryUnits(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user prefers dark mode"}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	// 2,700 input and 9,000 output in total: 2 units.
	h.model.tokens = [][2]int{{2000, 5000}, {700, 4000}}
	resp, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{
		Turns: turns("I prefer dark mode"), FormationKey: "fk-units",
	})
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if resp.GetFormationUnits() != 2 {
		t.Errorf("receipt units = %d, want 2", resp.GetFormationUnits())
	}
	if len(h.records) != 1 || h.records[0] == nil {
		t.Fatalf("commit saw records %v, want one formation-key record", h.records)
	}
	blob, err := h.records[0].Render(Counts{VectorRows: 1})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var stored agentpb.FormMemoryResponse
	if err := proto.Unmarshal(blob, &stored); err != nil {
		t.Fatalf("unmarshal stored receipt: %v", err)
	}
	if stored.GetFormationUnits() != 2 {
		t.Errorf("stored receipt units = %d, want the original formation's 2", stored.GetFormationUnits())
	}
}

// A formation that stores nothing still reports its units, on both early returns.
func TestReceiptsThatStoreNothingCarryUnits(t *testing.T) {
	t.Run("nothing extracted", func(t *testing.T) {
		h := newHarness(t, `{"facts":[],"relationships":[]}`)
		// 2,400 input and 23,000 output: 3 units.
		h.model.tokens = [][2]int{{2400, 23000}}
		if got := form(t, h, turns("hi")).GetFormationUnits(); got != 3 {
			t.Errorf("units = %d, want 3", got)
		}
	})
	t.Run("everything already known", func(t *testing.T) {
		h := newHarness(t,
			`{"facts":[{"text":"the user lives in Tokyo"}],"relationships":[]}`,
			`{"decisions":[{"candidate":"c0","decision":"known","matches":"m0"}]}`)
		h.semantic = []*agentpb.SemanticMatch{{ChunkId: "chunk-1", RawContent: "the user lives in Tokyo"}}
		// The second call's output takes the total past one unit's share.
		h.model.tokens = [][2]int{{1000, 4000}, {1000, 5000}}
		if got := form(t, h, turns("I live in Tokyo")).GetFormationUnits(); got != 2 {
			t.Errorf("units = %d, want 2", got)
		}
	})
}

// TestDegenerateExtractionFailsTheFormation pins design D2a: an extraction that
// lists items with no text fails as a call, writes nothing, and is still counted as
// a call that reached the model, while two empty lists stay a successful formation
// that stored nothing.
func TestDegenerateExtractionFailsTheFormation(t *testing.T) {
	// The shape Sonnet 5.5 returned at "medium": one fact, every field empty.
	const emptyFact = `{"facts":[{"attributes":[],"preserves_structure":false,"source_turns":[],"text":""}],"relationships":[]}`
	h := newHarness(t, emptyFact)
	h.model.tokens = [][2]int{{3656, 54}}
	_, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("Aiko lives in Osaka")})
	if !errors.Is(err, ErrDegenerateExtraction) {
		t.Fatalf("Form = %v, want ErrDegenerateExtraction", err)
	}
	if len(h.commits) != 0 {
		t.Errorf("a degenerate extraction committed %d times", len(h.commits))
	}
	if n := h.model.calls.Load(); n != 1 {
		t.Errorf("model calls = %d, want extraction only", n)
	}
	if got := h.f.Usage(); got != (Usage{InputTokens: 3656, OutputTokens: 54, Calls: 1, Attempts: 1}) {
		t.Errorf("usage = %+v, want the call metered", got)
	}

	// Relationships with no text are the same answer.
	h = newHarness(t, `{"facts":[],"relationships":[{"source":"","type":"","target":"","text":" "}]}`)
	if _, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("hi")}); !errors.Is(err, ErrDegenerateExtraction) {
		t.Fatalf("Form = %v, want ErrDegenerateExtraction", err)
	}

	// Two empty lists are the model saying nothing is memorable: a success.
	h = newHarness(t, `{"facts":[],"relationships":[]}`)
	resp := form(t, h, turns("thanks!"))
	if len(resp.GetCandidates()) != 0 || len(h.commits) != 0 {
		t.Errorf("empty extraction: candidates=%d commits=%d", len(resp.GetCandidates()), len(h.commits))
	}

	// One item with text among empty ones is a real answer, and the empty one is
	// rejected by validation as before.
	h = newHarness(t, `{"facts":[{"text":""},{"text":"Aiko lives in Osaka."}],"relationships":[]}`, `{"decisions":[{"candidate":"c1","decision":"new"}]}`)
	if _, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("Aiko lives in Osaka")}); errors.Is(err, ErrDegenerateExtraction) {
		t.Fatalf("a partly empty extraction was treated as degenerate: %v", err)
	}
}

// TestEmptyCandidateDoesNotFailRecall: one empty item among real ones is rejected
// on its own, never by failing the whole formation through an empty recall query
// (which the memory surface refuses).
func TestEmptyCandidateDoesNotFailRecall(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"Aiko lives in Osaka."},{"text":""}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"},{"candidate":"c1","decision":"new"}]}`)
	h.query = func(_ context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
		if strings.TrimSpace(in.GetSemantic().GetQueryText()) == "" {
			return nil, errors.New("The semantic section requires either an embedding or query_text.")
		}
		return &agentpb.QueryMemoryResponse{}, nil
	}
	resp := form(t, h, turns("Aiko lives in Osaka"))
	if len(h.queries) != 1 {
		t.Errorf("recall queries = %d, want one, for the candidate with text", len(h.queries))
	}
	var rejected, kept int
	for _, c := range resp.GetCandidates() {
		if c.GetDecision() == agentpb.MemoryDecision_MEMORY_DECISION_REJECTED {
			rejected++
		} else {
			kept++
		}
	}
	if rejected != 1 || kept != 1 {
		t.Errorf("rejected=%d kept=%d, want the empty one rejected and the other kept", rejected, kept)
	}
}

// TestNoUnitsFormationReportsZero: a formation on the enterprise's own model
// reports 0 units on its receipt and on the receipt stored for replay, whatever
// its calls spent.
func TestNoUnitsFormationReportsZero(t *testing.T) {
	h := newHarness(t, oneFact, newDecision)
	h.f.ConsumesNoUnits = true
	h.model.tokens = [][2]int{{16552, 35000}, {1000, 35000}}
	resp, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("I like tea"), FormationKey: "k1"})
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if resp.GetFormationUnits() != 0 {
		t.Errorf("receipt units = %d, want 0", resp.GetFormationUnits())
	}
	if len(h.records) != 1 || h.records[0] == nil {
		t.Fatal("no idempotency record")
	}
	blob, err := h.records[0].Render(Counts{VectorRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := DecodeReceipt(blob, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if replay.GetFormationUnits() != 0 {
		t.Errorf("stored receipt units = %d, want 0", replay.GetFormationUnits())
	}
	// The usage itself is still reported, for the token record.
	if u := h.f.Usage(); u.OutputTokens != 70000 {
		t.Errorf("usage %+v", u)
	}
}
