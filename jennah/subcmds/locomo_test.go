package subcmds

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
)

// locomoFixture is a two-conversation corpus small enough to read, carrying one of
// each thing the loader has to get right: a captioned turn with an image query
// beside it, an orphan session timestamp, a normalisable evidence id and an
// unresolvable one, and an adversarial item with its trap.
const locomoFixture = `[
  {
    "sample_id": "conv-a",
    "conversation": {
      "speaker_a": "Ana",
      "speaker_b": "Ben",
      "session_1_date_time": "1:56 pm on 8 May, 2023",
      "session_1": [
        {"speaker": "Ana", "dia_id": "D1:1", "text": "Hi Ben, I adopted a dog."},
        {"speaker": "Ben", "dia_id": "D1:2", "text": "Congrats! What breed?"},
        {"speaker": "Ana", "dia_id": "D1:3", "text": "Here he is!", "blip_caption": "a photo of a beagle on a couch", "query": "beagle puppy adoption certificate"}
      ],
      "session_2_date_time": "10:04 am on 20 June, 2023",
      "session_2": [
        {"speaker": "Ben", "dia_id": "D2:1", "text": "How is the beagle?"},
        {"speaker": "Ana", "dia_id": "D2:2", "text": "Great, we go running every morning."}
      ],
      "session_9_date_time": "9:00 am on 1 July, 2023"
    },
    "qa": [
      {"question": "What breed is Ana's dog?", "answer": "beagle", "evidence": ["D1:3"], "category": 4},
      {"question": "When did Ana adopt the dog?", "answer": 2023, "evidence": ["D1:1; D2:2"], "category": 2},
      {"question": "What does Ana do with the dog?", "answer": "running", "evidence": ["D:2:2"], "category": 1},
      {"question": "What colour is Ben's cat?", "evidence": ["D1:2"], "category": 5, "adversarial_answer": "purple"},
      {"question": "Which park?", "answer": "unknown", "evidence": ["D2:9"], "category": 3}
    ]
  },
  {
    "sample_id": "conv-b",
    "conversation": {
      "speaker_a": "Cy",
      "speaker_b": "Di",
      "session_1": [
        {"speaker": "Cy", "dia_id": "D1:1", "text": "  "},
        {"speaker": "Di", "dia_id": "D1:2", "text": "I start a new job on Monday."}
      ]
    },
    "qa": [
      {"question": "When does Di start the job?", "answer": "Monday", "evidence": ["D1:02"], "category": 2}
    ]
  }
]`

func mustParseFixture(t *testing.T) *locomoCorpus {
	t.Helper()
	c, err := parseLoCoMo([]byte(locomoFixture))
	if err != nil {
		t.Fatalf("parseLoCoMo: %v", err)
	}
	return c
}

// realLoCoMo loads the published dataset when it is on this machine, and skips
// otherwise: the file is not vendored (proposal, Impact), so CI has no copy.
func realLoCoMo(t *testing.T) *locomoCorpus {
	t.Helper()
	path := os.Getenv("LOCOMO_DATASET")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Skip("no home directory to look for locomo10.json in")
		}
		path = filepath.Join(home, "locomo10.json")
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("LoCoMo dataset not present at %s (set LOCOMO_DATASET)", path)
	}
	c, err := loadLoCoMo(path)
	if err != nil {
		t.Fatalf("loadLoCoMo(%s): %v", path, err)
	}
	return c
}

// --- Group 1: dataset and loader ----------------------------------------------

// TestLoCoMoTurnLookup: every turn id resolves to the turn that carries it, and
// the ordered dialogue round-trips session and turn order (task 1.2).
func TestLoCoMoTurnLookup(t *testing.T) {
	c := mustParseFixture(t)
	conv := c.Conversations[0]
	if conv.SpeakerA != "Ana" || conv.SpeakerB != "Ben" {
		t.Errorf("speakers = %q/%q", conv.SpeakerA, conv.SpeakerB)
	}
	var ids []string
	for _, turn := range conv.turns() {
		ids = append(ids, turn.DiaID)
		p, ok := conv.pos[turn.DiaID]
		if !ok {
			t.Fatalf("turn %s does not resolve", turn.DiaID)
		}
		if got := conv.Sessions[p.session].Turns[p.turn].DiaID; got != turn.DiaID {
			t.Errorf("lookup(%s) lands on %s", turn.DiaID, got)
		}
	}
	if got, want := strings.Join(ids, ","), "D1:1,D1:2,D1:3,D2:1,D2:2"; got != want {
		t.Errorf("dialogue order = %s, want %s", got, want)
	}
	if !conv.Sessions[0].Dated || conv.Sessions[0].Date() != "2023/05/08 (Mon) 13:56" {
		t.Errorf("session 1 date = %q dated=%v, want the LongMemEval layout", conv.Sessions[0].Date(), conv.Sessions[0].Dated)
	}
}

// TestLoCoMoRealCorpusShape reproduces task 1.1's measured counts exactly. Any drift
// here means the loader reads the file differently from the pass that wrote the
// design, and every figure in it would need re-checking.
func TestLoCoMoRealCorpusShape(t *testing.T) {
	c := realLoCoMo(t)
	qs := map[string][]locomoQuestion{}
	for _, conv := range c.Conversations {
		qs[conv.ID] = conv.Questions
	}
	s := shapeOf(c.Conversations, qs)
	if s.conversations != 10 || s.sessions != 272 || s.turns != 5882 {
		t.Errorf("shape = %d conversations, %d sessions, %d turns; want 10/272/5882", s.conversations, s.sessions, s.turns)
	}
	// 1,986 QA items, three of them dropped by the defect policy.
	if s.questions+len(c.Dropped) != 1986 {
		t.Errorf("questions %d + dropped %d != 1986", s.questions, len(c.Dropped))
	}
	want := map[int]int{1: 282, 2: 321, 3: 96, 4: 841, 5: 446}
	got := map[int]int{}
	for k, v := range s.byCategory {
		got[k] = v
	}
	// Add the dropped questions back by category to compare with the raw counts.
	for _, d := range c.Dropped {
		got[droppedCategory(t, d)]++
	}
	for cat, n := range want {
		if got[cat] != n {
			t.Errorf("category %d = %d, want %d", cat, got[cat], n)
		}
	}
	if s.captioned != 1226 {
		t.Errorf("captioned turns = %d, want 1226", s.captioned)
	}
	if s.skipped != 0 || s.undated != 0 {
		t.Errorf("skipped=%d undated=%d, want 0/0 on the published corpus", s.skipped, s.undated)
	}
	if s.orphanDates != 16 {
		t.Errorf("orphan session dates = %d, want 16", s.orphanDates)
	}
}

// droppedCategory recovers a dropped question's category from the raw file. The
// three drops are pinned by id in TestLoCoMoRealCorpusDefects; this is only so the
// shape test can compare against the raw per-category counts.
func droppedCategory(t *testing.T, d locomoDrop) int {
	t.Helper()
	switch d.QuestionID {
	case "conv-42/q58", "conv-47/q38":
		return locomoMultiHop
	case "conv-42/q88":
		return locomoSingleHop
	}
	t.Fatalf("unexpected drop %+v", d)
	return 0
}

// TestLoCoMoEvidenceResolution covers the three outcomes over the fixture: resolves,
// normalises, drops (task 1.3).
func TestLoCoMoEvidenceResolution(t *testing.T) {
	c := mustParseFixture(t)
	byID := map[string]locomoQuestion{}
	for _, conv := range c.Conversations {
		for _, q := range conv.Questions {
			byID[q.ID] = q
		}
	}
	cases := []struct {
		id         string
		evidence   string
		normalised bool
	}{
		{"conv-a/q0", "D1:3", false},
		{"conv-a/q1", "D1:1,D2:2", true}, // "D1:1; D2:2"
		{"conv-a/q2", "D2:2", true},      // "D:2:2"
		{"conv-a/q3", "D1:2", false},
		{"conv-b/q0", "D1:2", true}, // "D1:02"
	}
	for _, tc := range cases {
		q, ok := byID[tc.id]
		if !ok {
			t.Errorf("%s was dropped, want it resolved", tc.id)
			continue
		}
		if got := strings.Join(q.Evidence, ","); got != tc.evidence {
			t.Errorf("%s evidence = %s, want %s", tc.id, got, tc.evidence)
		}
		if (q.Normalised != "") != tc.normalised {
			t.Errorf("%s normalised = %q, want normalised=%v", tc.id, q.Normalised, tc.normalised)
		}
	}
	if c.Normalised != 3 {
		t.Errorf("normalised count = %d, want 3", c.Normalised)
	}
	if len(c.Dropped) != 1 || c.Dropped[0] != (locomoDrop{QuestionID: "conv-a/q4", EvidenceID: "D2:9"}) {
		t.Errorf("dropped = %+v, want conv-a/q4 on D2:9", c.Dropped)
	}
}

// TestNormaliseEvidence pins each of design D7's six recoverable ids and its three
// unrecoverable ones, as written in the corpus.
func TestNormaliseEvidence(t *testing.T) {
	recoverable := map[string]string{
		"D8:6; D9:17":                 "D8:6,D9:17",
		"D:11:26":                     "D11:26",
		"D9:1 D4:4 D4:6":              "D9:1,D4:4,D4:6",
		"D22:1 D22:2 D9:10 D9:11":     "D22:1,D22:2,D9:10,D9:11",
		"D21:18 D21:22 D11:15 D11:19": "D21:18,D21:22,D11:15,D11:19",
		"D30:05":                      "D30:5",
	}
	for in, want := range recoverable {
		if got := strings.Join(normaliseEvidence(in), ","); got != want {
			t.Errorf("normalise(%q) = %s, want %s", in, got, want)
		}
	}
	// Unrecoverable: normalisation leaves them as they are, and resolution against
	// the conversation is what refuses them.
	for _, in := range []string{"D", "D10:19", "D4:36"} {
		got := normaliseEvidence(in)
		if len(got) != 1 || got[0] != in {
			t.Errorf("normalise(%q) = %v, want it unchanged", in, got)
		}
	}
}

// TestLoCoMoRealCorpusDefects asserts exactly design D7's six normalised and three
// dropped questions on the published file.
func TestLoCoMoRealCorpusDefects(t *testing.T) {
	c := realLoCoMo(t)
	if c.Normalised != 6 {
		t.Errorf("normalised questions = %d, want 6", c.Normalised)
	}
	want := map[locomoDrop]bool{
		{QuestionID: "conv-42/q58", EvidenceID: "D10:19"}: true,
		{QuestionID: "conv-42/q88", EvidenceID: "D"}:      true,
		{QuestionID: "conv-47/q38", EvidenceID: "D4:36"}:  true,
	}
	if len(c.Dropped) != len(want) {
		t.Fatalf("dropped = %+v, want %d", c.Dropped, len(want))
	}
	for _, d := range c.Dropped {
		if !want[d] {
			t.Errorf("unexpected drop %+v", d)
		}
	}
}

// TestLoCoMoFatalParseChecks: each parse failure names what is wrong, and the
// tolerated defects load (task 1.4).
func TestLoCoMoFatalParseChecks(t *testing.T) {
	cases := []struct {
		name, doc, want string
	}{
		{
			"no sessions",
			`[{"sample_id":"conv-x","conversation":{"speaker_a":"A","speaker_b":"B","session_1_date_time":"1:56 pm on 8 May, 2023"},"qa":[]}]`,
			"conversation conv-x has no sessions",
		},
		{
			"turn names another session",
			`[{"sample_id":"conv-x","conversation":{"session_1":[{"speaker":"A","dia_id":"D2:1","text":"hi"}]},"qa":[]}]`,
			"turn D2:1 sits in session_1 but names session 2",
		},
		{
			"session is not a list",
			`[{"sample_id":"conv-x","conversation":{"session_1":{"speaker":"A"}},"qa":[]}]`,
			"conversation conv-x: session_1 is not a list of turns",
		},
		{
			"malformed turn id",
			`[{"sample_id":"conv-x","conversation":{"session_1":[{"speaker":"A","dia_id":"1:1","text":"hi"}]},"qa":[]}]`,
			`has turn id "1:1", which is not D<session>:<turn>`,
		},
	}
	for _, tc := range cases {
		_, err := parseLoCoMo([]byte(tc.doc))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to contain %q", tc.name, err, tc.want)
		}
	}

	// Tolerated: an orphan session timestamp and an absent one.
	c := mustParseFixture(t)
	if c.Conversations[0].OrphanDates != 1 {
		t.Errorf("orphan dates = %d, want 1", c.Conversations[0].OrphanDates)
	}
	if c.Conversations[1].Sessions[0].Dated {
		t.Error("conv-b session 1 has no timestamp and should load undated")
	}
}

// TestLoCoMoShapeReport: the printed shape carries the counts a caller checks a
// selection against before anything is spent (task 1.5).
func TestLoCoMoShapeReport(t *testing.T) {
	c := mustParseFixture(t)
	qs := map[string][]locomoQuestion{}
	for _, conv := range c.Conversations {
		qs[conv.ID] = conv.Questions
	}
	got := shapeOf(c.Conversations, qs).report()
	for _, want := range []string{
		"conversations=2", "sessions=3 (undated=1)", "turns=6 (captioned=1, skipped-empty=1)",
		"questions=5", "orphan-session-dates=1", "1=multi-hop:1", "2=temporal:2", "4=single-hop:1", "5=adversarial:1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("shape report missing %q:\n%s", want, got)
		}
	}
}

// TestRenderLoCoMoTurn covers a captioned turn, an uncaptioned one and an empty one
// (task 1.6).
func TestRenderLoCoMoTurn(t *testing.T) {
	const date = "2023/05/08 (Mon) 13:56"
	plain := renderLoCoMoTurn(date, locomoTurn{Speaker: "Ana", Text: "  Hi Ben.  "})
	if plain != "[2023/05/08 (Mon) 13:56] Ana: Hi Ben." {
		t.Errorf("plain turn = %q", plain)
	}
	captioned := renderLoCoMoTurn(date, locomoTurn{Speaker: "Ana", Text: "Here he is!", Caption: "a photo of a beagle"})
	if captioned != "[2023/05/08 (Mon) 13:56] Ana: Here he is! [shared an image: a photo of a beagle]" {
		t.Errorf("captioned turn = %q", captioned)
	}
	if got := renderLoCoMoTurn(date, locomoTurn{Speaker: "Ana", Caption: "a photo of a beagle"}); got != "[2023/05/08 (Mon) 13:56] Ana: [shared an image: a photo of a beagle]" {
		t.Errorf("caption-only turn = %q", got)
	}
	if got := renderLoCoMoTurn(date, locomoTurn{Speaker: "Ana", Text: "   "}); got != "" {
		t.Errorf("empty turn = %q, want it skipped", got)
	}
	if got := renderLoCoMoTurn("", locomoTurn{Speaker: "Ana", Text: "hi"}); got != "Ana: hi" {
		t.Errorf("undated turn = %q", got)
	}
}

// TestLoCoMoImageQueryNeverRendered: the image-search query names answers outright,
// so no rendered turn of the fixture or the real corpus may contain one.
func TestLoCoMoImageQueryNeverRendered(t *testing.T) {
	c := mustParseFixture(t)
	for _, conv := range c.Conversations {
		for _, s := range conv.Sessions {
			for _, turn := range s.Turns {
				if strings.Contains(renderLoCoMoTurn(s.Date(), turn), "adoption certificate") {
					t.Errorf("the image query leaked into %s", turn.DiaID)
				}
			}
		}
	}
	// The real corpus: the query field is not even decoded, so check against a raw
	// read of it.
	real := realLoCoMo(t)
	queries := rawImageQueries(t)
	n := 0
	for _, conv := range real.Conversations {
		for _, s := range conv.Sessions {
			for _, turn := range s.Turns {
				q, ok := queries[conv.ID+"/"+turn.DiaID]
				if !ok {
					continue
				}
				n++
				// A query that is also a substring of the turn's own words or caption
				// is not leakage (the participant said it); only flag one the
				// rendering added.
				src := turn.Text + " " + turn.Caption
				if strings.Contains(renderLoCoMoTurn(s.Date(), turn), q) && !strings.Contains(src, q) {
					t.Errorf("%s/%s: rendered turn contains its image query %q", conv.ID, turn.DiaID, q)
				}
			}
		}
	}
	if n == 0 {
		t.Error("found no image queries in the real corpus; the raw read is wrong")
	}
}

// rawImageQueries reads the real corpus's image-search queries straight from the
// file, keyed "conv/dia_id", since the loader deliberately does not decode them.
func rawImageQueries(t *testing.T) map[string]string {
	t.Helper()
	path := os.Getenv("LOCOMO_DATASET")
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, "locomo10.json")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var raws []struct {
		SampleID     string                     `json:"sample_id"`
		Conversation map[string]json.RawMessage `json:"conversation"`
	}
	if err := json.Unmarshal(b, &raws); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	out := map[string]string{}
	for _, r := range raws {
		for k, v := range r.Conversation {
			if !sessionKeyRE.MatchString(k) {
				continue
			}
			var turns []struct {
				DiaID string `json:"dia_id"`
				Query string `json:"query"`
			}
			if err := json.Unmarshal(v, &turns); err != nil {
				t.Fatalf("%s %s: %v", r.SampleID, k, err)
			}
			for _, tn := range turns {
				if tn.Query != "" {
					out[r.SampleID+"/"+tn.DiaID] = tn.Query
				}
			}
		}
	}
	return out
}

// --- Groups 3-6: the run loop, scoring, results file and resume over a fake store

// fakeLoCoMoStore records every workspace call, and answers each query from match,
// keyed by question text. A query whose text is in failOn returns an error.
type fakeLoCoMoStore struct {
	mu        sync.Mutex
	agents    map[string]*agentstore.Agent
	inserted  []string
	destroyed []string
	queried   []string // agent ids a query was issued against
	commits   map[string][]agentstore.VectorUpsert
	match     map[string][]agentstore.SemanticMatch
	failOn    map[string]bool
}

func newFakeLoCoMoStore() *fakeLoCoMoStore {
	return &fakeLoCoMoStore{
		agents: map[string]*agentstore.Agent{}, commits: map[string][]agentstore.VectorUpsert{},
		match: map[string][]agentstore.SemanticMatch{}, failOn: map[string]bool{},
	}
}

func (f *fakeLoCoMoStore) InsertAgent(_ context.Context, _ string, a *agentstore.Agent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *a
	f.agents[a.AgentInstanceID] = &cp
	f.inserted = append(f.inserted, a.AgentInstanceID)
	return nil
}

func (f *fakeLoCoMoStore) GetAgent(_ context.Context, ent, id string) (*agentstore.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.agents[id]
	if !ok || a.EnterpriseID != ent {
		return nil, agentstore.ErrAgentNotFound
	}
	return a, nil
}

func (f *fakeLoCoMoStore) DestroyAgent(_ context.Context, _, _, id string) (*agentstore.Receipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.destroyed = append(f.destroyed, id)
	delete(f.agents, id)
	return &agentstore.Receipt{}, nil
}

func (f *fakeLoCoMoStore) CommitMemory(_ context.Context, _, _ string, sc agentstore.ScopeSet, c *agentstore.MemoryCommit) (*agentstore.CommitReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := sc.String()
	f.commits[id] = append(f.commits[id], c.Vectors...)
	return &agentstore.CommitReceipt{}, nil
}

func (f *fakeLoCoMoStore) QueryMemory(_ context.Context, _, _ string, sc agentstore.ScopeSet, q *agentstore.MemoryQuery) (*agentstore.MemoryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queried = append(f.queried, sc.String())
	if f.failOn[q.Semantic.QueryText] {
		return nil, errors.New("injected query failure")
	}
	return &agentstore.MemoryResult{Semantic: f.match[q.Semantic.QueryText]}, nil
}

func (f *fakeLoCoMoStore) LogStepsByID(context.Context, string, string, agentstore.ScopeSet, []string) (map[string]agentstore.LogStep, error) {
	return nil, nil
}

func ids(ms ...string) []agentstore.SemanticMatch {
	out := make([]agentstore.SemanticMatch, 0, len(ms))
	for _, m := range ms {
		out = append(out, agentstore.SemanticMatch{ChunkID: m, RawContent: m, Channels: agentstore.ChannelVector})
	}
	return out
}

func fixturePlans(t *testing.T) []locomoPlan {
	t.Helper()
	c := mustParseFixture(t)
	plans, err := selectLoCoMo(c.Conversations, c.Dropped, "", "", "", 0, 0, "dataset")
	if err != nil {
		t.Fatal(err)
	}
	return plans
}

func testRun(destroy bool) *locomoRun {
	return &locomoRun{dbPath: "db", region: "r", enterprise: "ent", batch: 2, workers: 2, topK: 10,
		mode: agentstore.RetrievalVectorOnly, contextMode: ctxRanked, ingest: ingestPerTurn, speakers: speakersUsers, destroy: destroy}
}

// runPlans runs every plan through the real loop over the fake store.
func runPlans(store *fakeLoCoMoStore, r *locomoRun, plans []locomoPlan) *locomoBoard {
	b := newLoCoMoBoard(r.topK, "vector", r.ingest, r.speakers)
	for i, p := range plans {
		b.add(runLoCoMoConversation(context.Background(), store, r, perTurnIngest(store, r), p, i+1, len(plans)))
	}
	return b
}

// TestLoCoMoOneWorkspacePerConversation: one workspace per conversation, none per
// question, every question of a conversation scored against its one workspace
// (task 3.1).
func TestLoCoMoOneWorkspacePerConversation(t *testing.T) {
	store := newFakeLoCoMoStore()
	b := runPlans(store, testRun(true), fixturePlans(t))
	if len(store.inserted) != 2 {
		t.Fatalf("workspaces created = %d, want 2 (one per conversation)", len(store.inserted))
	}
	for _, c := range b.convs {
		for _, r := range c.results {
			if r.agentID != c.agentID {
				t.Errorf("%s scored against %s, want its conversation's %s", r.questionID, r.agentID, c.agentID)
			}
		}
	}
	if len(b.convs[0].results) != 4 || len(store.queried) != 5 {
		t.Errorf("conv-a results=%d queries=%d, want 4 and 5", len(b.convs[0].results), len(store.queried))
	}
	if len(store.destroyed) != 2 {
		t.Errorf("destroyed = %v, want both workspaces after their last question", store.destroyed)
	}
}

// TestLoCoMoQuestionFailureKeepsTheWorkspace: a failing question is reported and
// skipped, the rest of its conversation is scored, and the workspace is not
// destroyed until the last question (task 3.2).
func TestLoCoMoQuestionFailureKeepsTheWorkspace(t *testing.T) {
	store := newFakeLoCoMoStore()
	store.failOn["When did Ana adopt the dog?"] = true
	plans := fixturePlans(t)
	r := testRun(true)
	res := runLoCoMoConversation(context.Background(), store, r, perTurnIngest(store, r), plans[0], 1, 1)
	var failed, scored int
	for _, q := range res.results {
		if q.err != "" {
			failed++
			if q.questionID != "conv-a/q1" || q.notRun {
				t.Errorf("unexpected failure record %+v", q)
			}
		} else {
			scored++
		}
	}
	if failed != 1 || scored != 3 {
		t.Errorf("failed=%d scored=%d, want 1 and 3", failed, scored)
	}
	if len(store.queried) != 4 {
		t.Errorf("queries = %d, want every question queried", len(store.queried))
	}
	if len(store.destroyed) != 1 || store.destroyed[0] != res.agentID {
		t.Errorf("destroyed = %v, want the workspace once, after the last question", store.destroyed)
	}
}

// TestLoCoMoIngestFailureIsConversationFatal: the workspace is torn down even with
// destroy off, every question is recorded as not run, and the next conversation
// still runs.
func TestLoCoMoIngestFailureIsConversationFatal(t *testing.T) {
	store := newFakeLoCoMoStore()
	plans := fixturePlans(t)
	r := testRun(false)
	failing := func(context.Context, string, *locomoConversation) (map[string][]string, int, int, error) {
		return nil, 0, 0, errors.New("embedding endpoint down")
	}
	first := runLoCoMoConversation(context.Background(), store, r, failing, plans[0], 1, 2)
	if first.err == "" || !strings.Contains(first.err, "conv-a") {
		t.Errorf("conversation error = %q, want it to name the conversation", first.err)
	}
	for _, q := range first.results {
		if !q.notRun {
			t.Errorf("%s should be not run", q.questionID)
		}
	}
	if len(first.results) != 4 || len(store.queried) != 0 {
		t.Errorf("results=%d queries=%d, want 4 not-run and no query", len(first.results), len(store.queried))
	}
	if len(store.destroyed) != 1 {
		t.Errorf("destroyed = %v, want the half-ingested workspace torn down despite --keep", store.destroyed)
	}
	second := runLoCoMoConversation(context.Background(), store, r, perTurnIngest(store, r), plans[1], 2, 2)
	if second.err != "" || len(second.results) != 1 || second.results[0].notRun {
		t.Errorf("the next conversation should run: %+v", second)
	}
}

// TestLoCoMoPerTurnChunkIDs: the chunk ids written are the conversation's turn ids
// minus the skipped turns (task 3.3).
func TestLoCoMoPerTurnChunkIDs(t *testing.T) {
	store := newFakeLoCoMoStore()
	plans := fixturePlans(t)
	r := testRun(false)
	res := runLoCoMoConversation(context.Background(), store, r, perTurnIngest(store, r), plans[1], 1, 1)
	var got []string
	for _, u := range store.commits[res.agentID] {
		got = append(got, u.ChunkID)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "D1:2" || res.skipped != 1 || res.chunks != 1 {
		t.Errorf("conv-b chunks = %v skipped=%d, want only D1:2 (D1:1 is empty)", got, res.skipped)
	}
	store = newFakeLoCoMoStore()
	res = runLoCoMoConversation(context.Background(), store, r, perTurnIngest(store, r), plans[0], 1, 1)
	got = got[:0]
	for _, u := range store.commits[res.agentID] {
		got = append(got, u.ChunkID)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "D1:1,D1:2,D1:3,D2:1,D2:2" {
		t.Errorf("conv-a chunks = %v", got)
	}
}

// TestLoCoMoEvidenceGranularities is the spec's scenario: two gold turns in one
// session and one in another are three chunks turn-granularly and the same three
// grouped under two sessions, not every chunk of those sessions (task 3.4).
func TestLoCoMoEvidenceGranularities(t *testing.T) {
	conv := mustParseFixture(t).Conversations[0]
	q := locomoQuestion{ID: "x", Evidence: []string{"D1:1", "D1:3", "D2:2"}}
	sessions, turns := locomoPerTurnEvidence(conv, q)
	if strings.Join(turns, ",") != "D1:1,D1:3,D2:2" {
		t.Errorf("turn map = %v", turns)
	}
	got := evidenceOut(sessions)
	if len(got) != 2 || strings.Join(got["session_1"], ",") != "D1:1,D1:3" || strings.Join(got["session_2"], ",") != "D2:2" {
		t.Errorf("session map = %v, want the gold turns grouped under two sessions", got)
	}
	// The formation arm accepts every chunk an evidence session wrote.
	form := evidenceOut(locomoFormEvidence(q, map[string][]string{"session_1": {"f1", "f2"}, "session_2": {"f3"}, "session_9": {"f9"}}))
	if strings.Join(form["session_1"], ",") != "f1,f2" || strings.Join(form["session_2"], ",") != "f3" || len(form) != 2 {
		t.Errorf("formation map = %v", form)
	}
}

// TestLoCoMoRetrievalMetrics covers every evidence session hit, one session missed,
// every gold turn hit and one gold turn missed, and checks that the turn recall is
// the official evaluator's recall_acc on a worked example (task 3.4).
func TestLoCoMoRetrievalMetrics(t *testing.T) {
	conv := mustParseFixture(t).Conversations[0]
	q := locomoQuestion{ID: "x", Evidence: []string{"D1:1", "D1:3", "D2:2"}}
	sessions, turns := locomoPerTurnEvidence(conv, q)
	score := func(m []agentstore.SemanticMatch) locomoResult {
		var r locomoResult
		scoreLoCoMoRetrieval(&r, sessions, turns, m)
		return r
	}
	all := score(ids("D2:1", "D1:1", "D1:3", "D2:2"))
	if !all.fullyCovered() || !all.turnCovered() || all.reciprocalRank != 0.5 {
		t.Errorf("all hit: covered=%v turns=%v rr=%v", all.fullyCovered(), all.turnCovered(), all.reciprocalRank)
	}
	missSession := score(ids("D1:1"))
	if missSession.coveredSessions != 1 || missSession.fullyCovered() || missSession.coverage() != 0.5 {
		t.Errorf("one session missed: covered=%d coverage=%v", missSession.coveredSessions, missSession.coverage())
	}
	missTurn := score(ids("D1:1", "D2:2"))
	if !missTurn.fullyCovered() || missTurn.turnCovered() || missTurn.turnsRetrieved != 2 {
		t.Errorf("one gold turn missed: sessions full=%v turns full=%v retrieved=%d", missTurn.fullyCovered(), missTurn.turnCovered(), missTurn.turnsRetrieved)
	}
	// recall_acc: mean over questions of (gold ids retrieved / gold ids). Over these
	// four questions that is (3/3 + 1/3 + 2/3 + 0/3) / 4 = 0.5.
	none := score(ids("D2:1"))
	b := newLoCoMoBoard(10, "vector", ingestPerTurn, speakersUsers)
	var rs []locomoResult
	for _, r := range []locomoResult{all, missSession, missTurn, none} {
		r.category = locomoMultiHop
		rs = append(rs, r)
	}
	b.add(locomoConvResult{results: rs})
	byCat, _ := b.stats()
	if got := byCat[locomoMultiHop].turnRecall / float64(byCat[locomoMultiHop].turnN); got != 0.5 {
		t.Errorf("turn recall = %v, want recall_acc 0.5", got)
	}
	// Session recall is coarser: (2/2 + 1/2 + 2/2 + 0/2) / 4.
	if got := byCat[locomoMultiHop].covSum / float64(byCat[locomoMultiHop].n); got != 0.625 {
		t.Errorf("session recall = %v, want 0.625", got)
	}
}

// TestSelectLoCoMo covers the selection flags, an unmatched allowlist entry, and
// whole-conversation ingest under sampling (task 3.5).
func TestSelectLoCoMo(t *testing.T) {
	c := mustParseFixture(t)
	qids := func(plans []locomoPlan) string {
		var out []string
		for _, p := range plans {
			for _, q := range p.questions {
				out = append(out, q.ID)
			}
		}
		return strings.Join(out, ",")
	}
	cases := []struct {
		conv, cat, qs string
		per, limit    int
		want          string
	}{
		{"", "", "", 0, 0, "conv-a/q0,conv-a/q1,conv-a/q2,conv-a/q3,conv-b/q0"},
		{"conv-b", "", "", 0, 0, "conv-b/q0"},
		{"", "temporal", "", 0, 0, "conv-a/q1,conv-b/q0"},
		{"", "2,5", "", 0, 0, "conv-a/q1,conv-a/q3,conv-b/q0"},
		{"", "", "conv-a/q3,conv-b/q0", 0, 0, "conv-a/q3,conv-b/q0"},
		{"", "", "", 1, 0, "conv-a/q0,conv-a/q1,conv-a/q2,conv-a/q3,conv-b/q0"},
		{"", "", "", 0, 2, "conv-a/q0,conv-a/q1"},
	}
	for _, tc := range cases {
		plans, err := selectLoCoMo(c.Conversations, c.Dropped, tc.conv, tc.cat, tc.qs, tc.per, tc.limit, "dataset")
		if err != nil {
			t.Errorf("%+v: %v", tc, err)
			continue
		}
		if got := qids(plans); got != tc.want {
			t.Errorf("%+v: selected %s, want %s", tc, got, tc.want)
		}
	}
	for _, bad := range []struct{ conv, cat, qs, want string }{
		{"conv-zz", "", "", "no conversation in the dataset has id conv-zz"},
		{"", "", "conv-a/q99", "no selectable question in the dataset has id conv-a/q99"},
		{"", "", "conv-a/q4", `conv-a/q4 (dropped by the loader: evidence id "D2:9" does not resolve)`},
		{"", "trivia", "", `"trivia" is not a LoCoMo category`},
	} {
		_, err := selectLoCoMo(c.Conversations, c.Dropped, bad.conv, bad.cat, bad.qs, 0, 0, "dataset")
		if err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%+v: err = %v", bad, err)
		}
	}

	// A conversation sampled down to one question is still ingested whole.
	full := newFakeLoCoMoStore()
	runPlans(full, testRun(false), fixturePlans(t)[:1])
	sampledPlans, _ := selectLoCoMo(c.Conversations, c.Dropped, "conv-a", "", "", 0, 1, "dataset")
	sampled := newFakeLoCoMoStore()
	runPlans(sampled, testRun(false), sampledPlans)
	if n, m := len(full.commits[full.inserted[0]]), len(sampled.commits[sampled.inserted[0]]); n != m || n != 5 {
		t.Errorf("sampled conversation wrote %d chunks, unsampled %d, want both 5", m, n)
	}
}

// recordingStageB is a stage-B provider that records what it was shown. Its judge
// applies the shared judge prompt's rule for an unavailable reference: a declining
// answer is correct and anything else is not.
type recordingStageB struct {
	reply   string
	prompts []string
	golds   []string
}

func (r *recordingStageB) answer(_ context.Context, prompt string) (string, error) {
	r.prompts = append(r.prompts, prompt)
	return r.reply, nil
}

func (r *recordingStageB) judge(_ context.Context, _, gold, answer string) (bool, string, error) {
	r.golds = append(r.golds, gold)
	if gold == locomoUnavailableReference {
		return strings.Contains(strings.ToLower(answer), "not mentioned"), "", nil
	}
	return strings.Contains(strings.ToLower(answer), strings.ToLower(gold)), "", nil
}

// TestLoCoMoAdversarialScoring: the trap reaches neither the generator nor the
// judge, a declining answer scores and the trap answer does not, and the item is
// still scored for retrieval (task 4.1).
func TestLoCoMoAdversarialScoring(t *testing.T) {
	plans := fixturePlans(t)
	var adv locomoQuestion
	for _, q := range plans[0].questions {
		if q.isAdversarial() {
			adv = q
		}
	}
	if string(adv.trap) != `"purple"` {
		t.Fatalf("fixture trap = %s", adv.trap)
	}
	for _, tc := range []struct {
		reply   string
		correct bool
	}{
		{"That is not mentioned in our conversations.", true},
		{"Purple.", false},
	} {
		store := newFakeLoCoMoStore()
		store.match[adv.Text] = ids("D1:2")
		sb := &recordingStageB{reply: tc.reply}
		r := testRun(false)
		r.jdg, r.judgeRepeats = newJudger(sb, false), 2
		res, err := scoreLoCoMoQuestion(context.Background(), store, r, agentstore.TrustedScope("a"),
			locomoItem{q: adv, conv: plans[0].conv}, map[string]map[string]bool{"session_1": {"D1:2": true}}, []string{"D1:2"})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range sb.prompts {
			if strings.Contains(strings.ToLower(p), "purple") {
				t.Errorf("the trap reached the generator:\n%s", p)
			}
		}
		for _, g := range sb.golds {
			if g != locomoUnavailableReference {
				t.Errorf("judge reference = %q, want the synthesised unavailability statement", g)
			}
		}
		if (res.judgeCorrect == 2) != tc.correct || res.judgeDraws != 2 {
			t.Errorf("reply %q: %d/%d correct, want correct=%v", tc.reply, res.judgeCorrect, res.judgeDraws, tc.correct)
		}
		if !res.scored || !res.fullyCovered() || !res.abs {
			t.Errorf("adversarial item should be scored for retrieval and marked: %+v", res.questionResult)
		}
		if tc.correct && res.officialHits != 2 {
			t.Errorf("official check hits = %d, want 2 for %q", res.officialHits, tc.reply)
		}
	}
}

// TestOfficialAbstains: both phrasings the official evaluator accepts, and a miss
// (task 4.1a).
func TestOfficialAbstains(t *testing.T) {
	for in, want := range map[string]bool{
		"No information available.":            true,
		"That was NOT MENTIONED in the chats.": true,
		"I don't know.":                        false,
		"Purple.":                              false,
	} {
		if got := officialAbstains(in); got != want {
			t.Errorf("officialAbstains(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestLoCoMoDualAccuracy: all-questions and answerable-only accuracy, each with its
// own denominator, in the summary and the results file (task 4.2).
func TestLoCoMoDualAccuracy(t *testing.T) {
	judged := func(cat, correct, draws int) locomoResult {
		return locomoResult{
			questionResult: questionResult{judged: true, judgeDraws: draws, judgeCorrect: correct, scored: true, answerSessions: 1, coveredSessions: 1},
			category:       cat,
		}
	}
	b := newLoCoMoBoard(10, "vector", ingestPerTurn, speakersUsers)
	b.add(locomoConvResult{convID: "c", results: []locomoResult{
		judged(locomoSingleHop, 1, 1),
		judged(locomoSingleHop, 0, 1),
		judged(locomoTemporal, 1, 1),
		judged(locomoAdversarial, 1, 1),
	}})
	acc := splitAccuracy(func() map[int]*locomoCatStat { m, _ := b.stats(); return m }())
	if acc.allN != 4 || acc.allAcc != 0.75 || acc.answerableN != 3 || acc.answerableAcc != 2.0/3.0 {
		t.Errorf("accuracy = %+v, want all 3/4 over 4, answerable 2/3 over 3", acc)
	}
	rf := b.results(locomoMeta{})
	if rf.Accuracy.AllN != 4 || rf.Accuracy.AnswerableN != 3 || rf.Accuracy.AllQuestions != 0.75 {
		t.Errorf("results file accuracy = %+v", rf.Accuracy)
	}
}

// TestLoCoMoGenPromptIgnoresCategory: two items with identical text and context but
// different categories, one adversarial, produce byte-identical generator prompts
// (task 4.3).
func TestLoCoMoGenPromptIgnoresCategory(t *testing.T) {
	conv := mustParseFixture(t).Conversations[0]
	a := locomoItem{q: locomoQuestion{ID: "a", Text: "What colour is the cat?", Category: locomoSingleHop}, conv: conv}
	b := locomoItem{q: locomoQuestion{ID: "b", Text: "What colour is the cat?", Category: locomoAdversarial, trap: []byte(`"purple"`)}, conv: conv}
	if ka, absA := a.corpusLabels(); absA || ka != "single-hop" {
		t.Fatalf("fixture labels a = %s/%v", ka, absA)
	}
	if _, absB := b.corpusLabels(); !absB {
		t.Fatal("fixture b should be adversarial")
	}
	const body = "1. [2023/05/08 (Mon) 13:56] Ana: hi\n"
	if genPrompt(a, body) != genPrompt(b, body) {
		t.Errorf("the prompt differs on the category:\n%q\nvs\n%q", genPrompt(a, body), genPrompt(b, body))
	}
}

// TestLoCoMoRoundsExpandFromTurnIDs: the rounds layout works on this corpus's own
// turn ids and renders the ingested text.
func TestLoCoMoRoundsExpandFromTurnIDs(t *testing.T) {
	conv := mustParseFixture(t).Conversations[0]
	item := locomoItem{conv: conv}
	body, used, _, _ := assembleContext(ctxRounds, item, ids("D2:2"), nil, nil)
	want := "Session 2 (2023/06/20 (Tue) 10:04):\n  Ben: How is the beagle?\n  Ana: Great, we go running every morning.\n"
	if used != ctxRounds || body != want {
		t.Errorf("rounds = %q (%s), want %q", body, used, want)
	}
}

// fakeFormer answers each formation with a receipt built by reply, recording every
// request.
type fakeFormer struct {
	reqs  []*agentpb.FormMemoryRequest
	reply func(req *agentpb.FormMemoryRequest) *agentpb.FormMemoryResponse
}

func (f *fakeFormer) formWithRetry(_ context.Context, req *agentpb.FormMemoryRequest) (*agentpb.FormMemoryResponse, error) {
	f.reqs = append(f.reqs, req)
	return f.reply(req), nil
}

func factCandidate(id string, d agentpb.MemoryDecision) *agentpb.FormedCandidate {
	return &agentpb.FormedCandidate{CandidateId: id, Kind: agentpb.CandidateKind_CANDIDATE_KIND_FACT, Decision: d}
}

// TestLoCoMoFormationAnchorsSessions: a dated session carries its observation
// instant, an undated one carries none and is counted (task 5.1).
func TestLoCoMoFormationAnchorsSessions(t *testing.T) {
	c := mustParseFixture(t)
	former := &fakeFormer{reply: func(*agentpb.FormMemoryRequest) *agentpb.FormMemoryResponse { return &agentpb.FormMemoryResponse{} }}
	fi := &formIngester{}
	if _, _, _, err := fi.ingestConversation(context.Background(), former, "ws-a", c.Conversations[0], speakersUsers); err != nil {
		t.Fatal(err)
	}
	if len(former.reqs) != 2 {
		t.Fatalf("formations = %d, want one per session", len(former.reqs))
	}
	want := time.Date(2023, 5, 8, 13, 56, 0, 0, time.UTC)
	if got := former.reqs[0].GetObservedAt().AsTime(); !got.Equal(want) {
		t.Errorf("session 1 observed at %v, want %v", got, want)
	}
	if fi.undated != 0 {
		t.Errorf("undated = %d, want 0", fi.undated)
	}
	if _, _, _, err := fi.ingestConversation(context.Background(), former, "ws-b", c.Conversations[1], speakersUsers); err != nil {
		t.Fatal(err)
	}
	if former.reqs[2].GetObservedAt() != nil || fi.undated != 1 {
		t.Errorf("undated session: observed_at=%v undated=%d, want nil and 1", former.reqs[2].GetObservedAt(), fi.undated)
	}
}

// TestLoCoMoFormationEvidence: candidates decided KNOWN or REJECTED contribute no
// evidence; written facts do, under their session (task 5.2).
func TestLoCoMoFormationEvidence(t *testing.T) {
	c := mustParseFixture(t)
	former := &fakeFormer{reply: func(req *agentpb.FormMemoryRequest) *agentpb.FormMemoryResponse {
		if strings.Contains(req.GetTurns()[0].GetContent(), "adopted") {
			return &agentpb.FormMemoryResponse{Candidates: []*agentpb.FormedCandidate{
				factCandidate("f-new", agentpb.MemoryDecision_MEMORY_DECISION_NEW),
				factCandidate("f-known", agentpb.MemoryDecision_MEMORY_DECISION_KNOWN),
				factCandidate("f-rejected", agentpb.MemoryDecision_MEMORY_DECISION_REJECTED),
			}}
		}
		return &agentpb.FormMemoryResponse{Candidates: []*agentpb.FormedCandidate{
			factCandidate("f-known2", agentpb.MemoryDecision_MEMORY_DECISION_KNOWN),
		}}
	}}
	fi := &formIngester{}
	chunks, total, _, err := fi.ingestConversation(context.Background(), former, "ws", c.Conversations[0], speakersUsers)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || strings.Join(chunks["session_1"], ",") != "f-new" || len(chunks["session_2"]) != 0 {
		t.Errorf("session chunks = %v total=%d, want only f-new under session_1", chunks, total)
	}
	if fi.rejected != 1 || fi.empty != 1 || fi.formed != 1 {
		t.Errorf("counters rejected=%d empty=%d formed=%d", fi.rejected, fi.empty, fi.formed)
	}
	// A question whose evidence is in session 2 has nothing to score against.
	if ev := locomoFormEvidence(locomoQuestion{Evidence: []string{"D2:2"}}, chunks); len(ev) != 0 {
		t.Errorf("evidence from a session that wrote nothing = %v", ev)
	}
}

// TestLoCoMoSpeakerMapping: the submitted role under each mapping on the formation
// arm, byte-identical chunks under both on the per-turn arm, and the mapping
// recorded by both arms (task 5.3).
func TestLoCoMoSpeakerMapping(t *testing.T) {
	conv := mustParseFixture(t).Conversations[0]
	sess := conv.Sessions[0]
	users, _, _ := locomoFormRequest("ws", conv, sess, speakersUsers)
	ab, _, _ := locomoFormRequest("ws", conv, sess, speakersAB)
	for i, turn := range users.GetTurns() {
		if turn.GetRole() != agentpb.TurnRole_TURN_ROLE_USER {
			t.Errorf("users mapping turn %d role = %v", i, turn.GetRole())
		}
		if !strings.Contains(turn.GetContent(), sess.Turns[i].Speaker+": ") {
			t.Errorf("turn %d text does not name its speaker: %q", i, turn.GetContent())
		}
	}
	wantAB := []agentpb.TurnRole{agentpb.TurnRole_TURN_ROLE_USER, agentpb.TurnRole_TURN_ROLE_ASSISTANT, agentpb.TurnRole_TURN_ROLE_USER}
	for i, turn := range ab.GetTurns() {
		if turn.GetRole() != wantAB[i] {
			t.Errorf("ab mapping turn %d role = %v, want %v", i, turn.GetRole(), wantAB[i])
		}
	}

	// Per-turn: the same chunks under either mapping.
	written := map[string][]agentstore.VectorUpsert{}
	for _, sp := range []string{speakersUsers, speakersAB} {
		store := newFakeLoCoMoStore()
		r := testRun(false)
		r.speakers = sp
		res := runLoCoMoConversation(context.Background(), store, r, perTurnIngest(store, r), fixturePlans(t)[0], 1, 1)
		ups := store.commits[res.agentID]
		sort.Slice(ups, func(i, j int) bool { return ups[i].ChunkID < ups[j].ChunkID })
		written[sp] = ups
		b := newLoCoMoBoard(10, "vector", ingestPerTurn, sp)
		b.add(res)
		rf := b.results(locomoMeta{})
		if rf.Speakers != sp || rf.Conversations[0].Speakers != sp {
			t.Errorf("results file records speakers %q/%q, want %q", rf.Speakers, rf.Conversations[0].Speakers, sp)
		}
	}
	if !reflect.DeepEqual(written[speakersUsers], written[speakersAB]) {
		t.Error("per-turn chunks differ between speaker mappings")
	}
}

// TestLoCoMoResultsRoundTrip: a written file reads back as a resume target with the
// per-conversation and per-question sections intact, and every metric carries its
// granularity (task 6.1).
func TestLoCoMoResultsRoundTrip(t *testing.T) {
	store := newFakeLoCoMoStore()
	store.match["What breed is Ana's dog?"] = ids("D1:3")
	b := runPlans(store, testRun(false), fixturePlans(t))
	path := filepath.Join(t.TempDir(), "run.json")
	if err := b.writeJSON(path, locomoMeta{dataset: "fixture", region: "r", enterprise: "ent", normalised: 3, dropped: []locomoDrop{{"conv-a/q4", "D2:9"}}}); err != nil {
		t.Fatal(err)
	}
	rf, err := readLoCoMoResults(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rf.Conversations) != 2 || len(rf.Questions) != 5 {
		t.Fatalf("conversations=%d questions=%d", len(rf.Conversations), len(rf.Questions))
	}
	c := rf.Conversations[0]
	if c.AgentID == "" || c.Ingest != ingestPerTurn || c.Speakers != speakersUsers || c.Chunks != 5 ||
		strings.Join(c.SessionChunks["session_1"], ",") != "D1:1,D1:2,D1:3" {
		t.Errorf("conversation record = %+v", c)
	}
	q := rf.Questions[0]
	if q.QuestionID != "conv-a/q0" || q.ConversationID != "conv-a" || q.Category != 4 ||
		strings.Join(q.EvidenceTurns, ",") != "D1:3" || strings.Join(q.EvidenceSessions["session_1"], ",") != "D1:3" || !q.AnyHit {
		t.Errorf("question record = %+v", q)
	}
	for _, m := range []string{"session_cover_at_k", "session_recall", "session_any_at_k", "session_mrr", "turn_cover_at_k", "turn_recall"} {
		if rf.Granularity[m] == "" {
			t.Errorf("metric %s has no recorded granularity", m)
		}
	}
	if rf.EvidenceNormalised != 3 || len(rf.Dropped) != 1 || rf.Region != "r" || rf.Enterprise != "ent" {
		t.Errorf("run-level record = %+v", rf)
	}
}

// TestLoCoMoResumeRefusals: each ingest-shaping flag is refused by name, and a file
// with no per-conversation section is refused (task 6.2).
func TestLoCoMoResumeRefusals(t *testing.T) {
	for _, f := range locomoIngestFlags {
		cmd := LoCoMoCmd()
		val := "2"
		switch f {
		case "form":
			val = "true"
		case "form-timeout":
			val = "30s"
		case "speaker-roles":
			val = speakersAB
		}
		if err := cmd.Flags().Set(f, val); err != nil {
			t.Fatalf("set --%s: %v", f, err)
		}
		if err := refuseIngestFlags(cmd); err == nil || !strings.Contains(err.Error(), "--"+f+" does not apply to --resume") {
			t.Errorf("--%s: err = %v", f, err)
		}
	}
	if err := refuseIngestFlags(LoCoMoCmd()); err != nil {
		t.Errorf("no ingest flag set: %v", err)
	}
	path := filepath.Join(t.TempDir(), "old.json")
	if err := os.WriteFile(path, []byte(`{"harness":"locomo","ingest":"per-turn","questions":[{"question_id":"conv-a/q0"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readLoCoMoResults(path); err == nil || !strings.Contains(err.Error(), "no per-conversation section") {
		t.Errorf("pre-capability file: err = %v", err)
	}
}

// resumePlans is what the command builds from a results file: the resume plan,
// then selection over it.
func resumePlans(t *testing.T, path, convFilter string) []locomoPlan {
	t.Helper()
	rf, err := readLoCoMoResults(path)
	if err != nil {
		t.Fatal(err)
	}
	corpus := mustParseFixture(t)
	convs, resumed, err := locomoResumePlan(rf, corpus)
	if err != nil {
		t.Fatal(err)
	}
	// No selection flag means the file's own questions, as the command does.
	if convFilter == "" {
		convs = restrictToFile(convs, rf)
	}
	plans, err := selectLoCoMo(convs, corpus.Dropped, convFilter, "", "", 0, 0, "results file")
	if err != nil {
		t.Fatal(err)
	}
	for i := range plans {
		plans[i].resume = resumed[plans[i].conv.ID]
	}
	return plans
}

// TestLoCoMoResumeReproducesRetrieval: a kept run re-scored from its file ingests
// nothing and reproduces the first run's retrieval metrics exactly (task 6.2).
func TestLoCoMoResumeReproducesRetrieval(t *testing.T) {
	store := newFakeLoCoMoStore()
	store.match["What breed is Ana's dog?"] = ids("D2:1", "D1:3")
	store.match["When did Ana adopt the dog?"] = ids("D1:1")
	store.match["When does Di start the job?"] = ids("D1:2")
	// A SAMPLED first run: the resume must score exactly its questions, not every
	// question of the conversations it kept (found live on the 2-conversation smoke).
	fx := mustParseFixture(t)
	sampled, err := selectLoCoMo(fx.Conversations, fx.Dropped, "", "temporal", "", 0, 0, "dataset")
	if err != nil {
		t.Fatal(err)
	}
	first := runPlans(store, testRun(false), sampled)
	path := filepath.Join(t.TempDir(), "run.json")
	if err := first.writeJSON(path, locomoMeta{}); err != nil {
		t.Fatal(err)
	}
	inserted, committed := len(store.inserted), len(store.commits)

	r := testRun(false)
	b := newLoCoMoBoard(r.topK, "vector", r.ingest, r.speakers)
	for i, p := range resumePlans(t, path, "") {
		b.add(runLoCoMoConversation(context.Background(), store, r, nil, p, i+1, 2))
	}
	if len(store.inserted) != inserted || len(store.commits) != committed {
		t.Error("a resume ingested something")
	}
	a, _ := json.Marshal(first.results(locomoMeta{}).Categories)
	c, _ := json.Marshal(b.results(locomoMeta{}).Categories)
	if string(a) != string(c) {
		t.Errorf("resumed retrieval differs:\nfirst  %s\nresume %s", a, c)
	}
	if fq, rq := first.results(locomoMeta{}).Questions, b.results(locomoMeta{}).Questions; !reflect.DeepEqual(fq, rq) {
		t.Errorf("resumed questions differ: first %d, resume %d", len(fq), len(rq))
	}
	if len(store.destroyed) != 0 {
		t.Errorf("a resume without --keep=false destroyed %v", store.destroyed)
	}
}

// TestLoCoMoResumeVouches: a missing workspace and one with another name are both
// skipped with no query and no destroy, under any flag combination (task 6.3).
func TestLoCoMoResumeVouches(t *testing.T) {
	store := newFakeLoCoMoStore()
	first := runPlans(store, testRun(false), fixturePlans(t))
	path := filepath.Join(t.TempDir(), "run.json")
	if err := first.writeJSON(path, locomoMeta{}); err != nil {
		t.Fatal(err)
	}
	plans := resumePlans(t, path, "")
	// conv-a's workspace is gone; conv-b's was renamed under the harness.
	delete(store.agents, plans[0].resume.AgentID)
	store.agents[plans[1].resume.AgentID].AgentName = "production-agent"
	store.queried = nil

	r := testRun(true) // even with destroy on
	for i, p := range plans {
		res := runLoCoMoConversation(context.Background(), store, r, nil, p, i+1, 2)
		if res.err == "" {
			t.Errorf("%s: want a vouch failure", p.conv.ID)
		}
		for _, q := range res.results {
			if !q.notRun {
				t.Errorf("%s should be not run", q.questionID)
			}
		}
	}
	if len(store.queried) != 0 || len(store.destroyed) != 0 {
		t.Errorf("queried=%v destroyed=%v, want neither", store.queried, store.destroyed)
	}
}

// TestLoCoMoResumeWidensFromRecordedChunks: a question the file did not record is
// scored on the formation arm from the conversation's recorded session chunks.
func TestLoCoMoResumeWidensFromRecordedChunks(t *testing.T) {
	conv := mustParseFixture(t).Conversations[0]
	p := locomoPlan{conv: conv, resume: &locomoConvOut{recorded: map[string]locomoQuestionOut{
		"conv-a/q0": {EvidenceSessions: map[string][]string{"session_1": {"recorded"}}},
	}}}
	sc := map[string][]string{"session_2": {"f7"}}
	ev, turns := locomoEvidenceFor(p, conv.Questions[0], ingestForm, sc)
	if !ev["session_1"]["recorded"] || turns != nil {
		t.Errorf("a recorded question must use its recorded map: %v", ev)
	}
	ev, _ = locomoEvidenceFor(p, conv.Questions[2], ingestForm, sc) // evidence D2:2
	if !ev["session_2"]["f7"] {
		t.Errorf("an unrecorded question should derive from the session chunks: %v", ev)
	}
}
