package cognition

import (
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// fix-formation-duplicate-supersession: decisions that would collide inside one
// formation's commit are resolved per candidate, so the built request never breaks
// the substrate's id rules and the formation never fails on its own commit.

// assertIDRules checks a built request against the substrate's four id rules
// (agentstore validateSupersessions), per table. The validator itself is unexported
// and this package may not name agentstore's store paths
// (TestFormationHoldsNoStorePath), so the rules are restated here; the services
// emulator test confirms the substrate accepts the observed shape end to end.
func assertIDRules(t errorReporter, req *agentpb.CommitMemoryRequest) {
	t.Helper()
	check := func(table string, written []string, priors, repls []string) {
		inWrite := map[string]bool{}
		for _, id := range written {
			inWrite[id] = true
		}
		seenPrior, seenRepl := map[string]bool{}, map[string]bool{}
		for i := range priors {
			p, r := priors[i], repls[i]
			if inWrite[p] {
				t.Errorf("%s %q is a supersession prior and in a write section", table, p)
			}
			if inWrite[r] {
				t.Errorf("%s %q is a supersession replacement and in a write section", table, r)
			}
			if seenPrior[p] {
				t.Errorf("%s %q superseded twice", table, p)
			}
			if seenRepl[r] {
				t.Errorf("%s %q inserted twice", table, r)
			}
			seenPrior[p], seenRepl[r] = true, true
		}
	}

	var chunks, cPriors, cRepls []string
	for _, v := range req.GetVectors() {
		chunks = append(chunks, v.GetChunkId())
	}
	for _, s := range req.GetSupersessions().GetChunks() {
		cPriors = append(cPriors, s.GetPriorChunkId())
		cRepls = append(cRepls, s.GetNewChunk().GetChunkId())
	}
	check("chunk", chunks, cPriors, cRepls)

	var edges, ePriors, eRepls []string
	for _, e := range req.GetGraph().GetEdges() {
		edges = append(edges, e.GetEdgeId())
	}
	for _, s := range req.GetSupersessions().GetEdges() {
		ePriors = append(ePriors, s.GetPriorEdgeId())
		eRepls = append(eRepls, s.GetNewEdge().GetEdgeId())
	}
	check("edge", edges, ePriors, eRepls)
}

// errorReporter is the part of testing.T assertIDRules uses, so its own test can
// hand it a recorder.
type errorReporter interface {
	Helper()
	Errorf(format string, args ...any)
}

type failRecorder struct{ failed bool }

func (*failRecorder) Helper()                 {}
func (r *failRecorder) Errorf(string, ...any) { r.failed = true }

// formOne forms the turns and returns the receipt and the one commit it sent,
// checked against the id rules.
func formOne(t *testing.T, h *harness) (*agentpb.FormMemoryResponse, *agentpb.CommitMemoryRequest) {
	t.Helper()
	resp := form(t, h, turns("hello"))
	if len(h.commits) != 1 {
		t.Fatalf("issued %d commits, want 1", len(h.commits))
	}
	assertIDRules(t, h.commits[0])
	return resp, h.commits[0]
}

func factID(text string) string { return deriveID("fct", "agent-1", text) }

func wantDecision(t *testing.T, c *agentpb.FormedCandidate, want agentpb.MemoryDecision, reason string) {
	t.Helper()
	if c.GetDecision() != want {
		t.Errorf("candidate %q decision = %v (%q), want %v", c.GetText(), c.GetDecision(), c.GetRejectionReason(), want)
	}
	if reason != "" && !strings.Contains(c.GetRejectionReason(), reason) {
		t.Errorf("candidate %q rejection reason = %q, want it to mention %q", c.GetText(), c.GetRejectionReason(), reason)
	}
}

// The observed failure: reconciliation revised one recalled edge twice ("B owns T"
// replaced by both "A owns T" and "B reports to A"). The prior is retired once, the
// second replacement is an ordinary write valid from the same boundary, and both
// candidates are recorded as revisions of that edge.
func TestTwoRevisionsOfOneEdgeSplit(t *testing.T) {
	h := newHarness(t,
		`{"facts":[],"relationships":[
			{"source":"A","type":"OWNS","target":"T","text":"A owns T"},
			{"source":"B","type":"REPORTS_TO","target":"A","text":"B reports to A"}]}`,
		`{"decisions":[
			{"candidate":"c0","decision":"revised","matches":"m0"},
			{"candidate":"c1","decision":"revised","matches":"m1"}]}`)
	row, _ := structpb.NewStruct(map[string]any{
		"n0_id": "ent-b", "n0_label": "B",
		"e0_id": "edge-b-owns-t", "e0_type": "OWNS",
		"n1_id": "ent-t", "n1_label": "T",
	})
	h.graphRows = []*structpb.Struct{row}

	resp, req := formOne(t, h)
	sup := req.GetSupersessions().GetEdges()
	if len(sup) != 1 || sup[0].GetPriorEdgeId() != "edge-b-owns-t" {
		t.Fatalf("edge supersessions = %v, want exactly one of edge-b-owns-t", sup)
	}
	cands := resp.GetCandidates()
	if sup[0].GetNewEdge().GetEdgeId() != cands[0].GetCandidateId() {
		t.Errorf("the supersession's replacement is not the first revision")
	}
	edges := req.GetGraph().GetEdges()
	if len(edges) != 1 || edges[0].GetEdgeId() != cands[1].GetCandidateId() {
		t.Fatalf("edge writes = %v, want the second replacement only", edges)
	}
	if !edges[0].GetValidAt().AsTime().Equal(sup[0].GetNewEdge().GetValidAt().AsTime()) {
		t.Errorf("split replacement valid_at = %v, want the supersession boundary %v",
			edges[0].GetValidAt().AsTime(), sup[0].GetNewEdge().GetValidAt().AsTime())
	}
	for _, c := range cands {
		wantDecision(t, c, agentpb.MemoryDecision_MEMORY_DECISION_REVISED, "")
		if c.GetMatchedId() != "edge-b-owns-t" {
			t.Errorf("candidate %q matched_id = %q, want edge-b-owns-t", c.GetText(), c.GetMatchedId())
		}
	}
}

// The same for a chunk.
func TestTwoRevisionsOfOneChunkSplit(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"},{"text":"the user works in Kyoto"}],"relationships":[]}`,
		`{"decisions":[
			{"candidate":"c0","decision":"revised","matches":"m0"},
			{"candidate":"c1","decision":"revised","matches":"m1"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: "chunk-tokyo", RawContent: "the user lives and works in Tokyo"}}

	resp, req := formOne(t, h)
	sup := req.GetSupersessions().GetChunks()
	if len(sup) != 1 || sup[0].GetPriorChunkId() != "chunk-tokyo" {
		t.Fatalf("chunk supersessions = %v, want exactly one of chunk-tokyo", sup)
	}
	vecs := req.GetVectors()
	if len(vecs) != 1 || vecs[0].GetChunkId() != factID("the user works in Kyoto") {
		t.Fatalf("chunk writes = %v, want the second replacement only", vecs)
	}
	if vecs[0].GetValidAt() == nil || !vecs[0].GetValidAt().AsTime().Equal(sup[0].GetNewChunk().GetValidAt().AsTime()) {
		t.Errorf("split replacement valid_at = %v, want the supersession boundary", vecs[0].GetValidAt())
	}
	// The split replacement carries provenance like any formed fact.
	if vecs[0].GetMetadata()[keySourceStep] == "" {
		t.Error("the split replacement carries no source step")
	}
	for _, c := range resp.GetCandidates() {
		wantDecision(t, c, agentpb.MemoryDecision_MEMORY_DECISION_REVISED, "")
		if c.GetMatchedId() != "chunk-tokyo" {
			t.Errorf("candidate %q matched_id = %q, want chunk-tokyo", c.GetText(), c.GetMatchedId())
		}
	}
}

// D4 row 1: a NEW write of a memory another candidate retires is refused. The NEW
// is listed FIRST, so this also shows the outcome does not depend on model order.
func TestNewWriteOfARetiredMemoryIsRefused(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Tokyo"},{"text":"the user lives in Osaka"}],"relationships":[]}`,
		`{"decisions":[
			{"candidate":"c0","decision":"new"},
			{"candidate":"c1","decision":"revised","matches":"m1"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: factID("the user lives in Tokyo"), RawContent: "the user lives in Tokyo"}}

	resp, req := formOne(t, h)
	cands := resp.GetCandidates()
	wantDecision(t, cands[0], agentpb.MemoryDecision_MEMORY_DECISION_REJECTED, "retired by another decision")
	wantDecision(t, cands[1], agentpb.MemoryDecision_MEMORY_DECISION_REVISED, "")
	if len(req.GetVectors()) != 0 {
		t.Errorf("chunk writes = %v, want none", req.GetVectors())
	}
	if n := len(req.GetSupersessions().GetChunks()); n != 1 {
		t.Errorf("chunk supersessions = %d, want 1", n)
	}
}

// D4 rows 2 and 5: a NEW identical to a revision's replacement is not written a
// second time, and keeps its NEW decision because its content is stored.
func TestNewEqualToAReplacementIsWrittenOnce(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"},{"text":"the user lives in Osaka"}],"relationships":[]}`,
		`{"decisions":[
			{"candidate":"c0","decision":"new"},
			{"candidate":"c1","decision":"revised","matches":"m1"}]}`)
	h.semantic = []*agentpb.SemanticMatch{{ChunkId: "chunk-tokyo", RawContent: "the user lives in Tokyo"}}

	resp, req := formOne(t, h)
	cands := resp.GetCandidates()
	wantDecision(t, cands[0], agentpb.MemoryDecision_MEMORY_DECISION_NEW, "")
	wantDecision(t, cands[1], agentpb.MemoryDecision_MEMORY_DECISION_REVISED, "")
	if len(req.GetVectors()) != 0 {
		t.Errorf("chunk writes = %v, want none (the replacement stores it)", req.GetVectors())
	}
	sup := req.GetSupersessions().GetChunks()
	if len(sup) != 1 || sup[0].GetNewChunk().GetChunkId() != factID("the user lives in Osaka") {
		t.Errorf("chunk supersessions = %v, want one inserting the shared content", sup)
	}
}

// D4 row 3: two revisions of DIFFERENT priors with one replacement. The second is
// refused and its prior stays current.
func TestRevisionWhoseReplacementIsAlreadyInsertedIsRefused(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"},{"text":"the user lives in Osaka"}],"relationships":[]}`,
		`{"decisions":[
			{"candidate":"c0","decision":"revised","matches":"m0"},
			{"candidate":"c1","decision":"revised","matches":"m3"}]}`)
	h.semantic = []*agentpb.SemanticMatch{
		{ChunkId: "chunk-tokyo", RawContent: "the user lives in Tokyo"},
		{ChunkId: "chunk-nagoya", RawContent: "the user lives in Nagoya"},
	}

	resp, req := formOne(t, h)
	cands := resp.GetCandidates()
	wantDecision(t, cands[0], agentpb.MemoryDecision_MEMORY_DECISION_REVISED, "")
	wantDecision(t, cands[1], agentpb.MemoryDecision_MEMORY_DECISION_REJECTED, "already stored by another decision")
	sup := req.GetSupersessions().GetChunks()
	if len(sup) != 1 || sup[0].GetPriorChunkId() != "chunk-tokyo" {
		t.Fatalf("chunk supersessions = %v, want only chunk-tokyo retired", sup)
	}
	if len(req.GetVectors()) != 0 {
		t.Errorf("chunk writes = %v, want none", req.GetVectors())
	}
}

// D4 row 4: a revision whose replacement is a memory another revision retires is
// refused, and its prior stays current.
func TestRevisionWhoseReplacementIsRetiredIsRefused(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"the user lives in Osaka"},{"text":"the user lives in Tokyo"}],"relationships":[]}`,
		`{"decisions":[
			{"candidate":"c0","decision":"revised","matches":"m0"},
			{"candidate":"c1","decision":"revised","matches":"m3"}]}`)
	h.semantic = []*agentpb.SemanticMatch{
		{ChunkId: factID("the user lives in Tokyo"), RawContent: "the user lives in Tokyo"},
		{ChunkId: "chunk-nagoya", RawContent: "the user lives in Nagoya"},
	}

	resp, req := formOne(t, h)
	cands := resp.GetCandidates()
	wantDecision(t, cands[0], agentpb.MemoryDecision_MEMORY_DECISION_REVISED, "")
	wantDecision(t, cands[1], agentpb.MemoryDecision_MEMORY_DECISION_REJECTED, "another decision in the same formation retires")
	sup := req.GetSupersessions().GetChunks()
	if len(sup) != 1 || sup[0].GetPriorChunkId() != factID("the user lives in Tokyo") {
		t.Fatalf("chunk supersessions = %v, want only the Tokyo chunk retired", sup)
	}
	for _, s := range sup {
		if s.GetPriorChunkId() == "chunk-nagoya" {
			t.Error("the refused revision's prior was retired")
		}
	}
}

// The helper itself catches each rule, so a pass above means something.
func TestAssertIDRulesCatchesEachRule(t *testing.T) {
	chunk := func(id string) *agentpb.VectorChunk { return &agentpb.VectorChunk{ChunkId: id} }
	sup := func(prior, repl string) *agentpb.ChunkSupersession {
		return &agentpb.ChunkSupersession{PriorChunkId: prior, NewChunk: chunk(repl)}
	}
	cases := map[string]*agentpb.CommitMemoryRequest{
		"prior written": {Vectors: []*agentpb.VectorChunk{chunk("p")},
			Supersessions: &agentpb.SupersessionWrite{Chunks: []*agentpb.ChunkSupersession{sup("p", "r")}}},
		"replacement written": {Vectors: []*agentpb.VectorChunk{chunk("r")},
			Supersessions: &agentpb.SupersessionWrite{Chunks: []*agentpb.ChunkSupersession{sup("p", "r")}}},
		"superseded twice": {Supersessions: &agentpb.SupersessionWrite{Chunks: []*agentpb.ChunkSupersession{sup("p", "r1"), sup("p", "r2")}}},
		"inserted twice":   {Supersessions: &agentpb.SupersessionWrite{Chunks: []*agentpb.ChunkSupersession{sup("p1", "r"), sup("p2", "r")}}},
	}
	for name, req := range cases {
		var r failRecorder
		assertIDRules(&r, req)
		if !r.failed {
			t.Errorf("%s: assertIDRules passed a request that breaks the rule", name)
		}
	}
}
