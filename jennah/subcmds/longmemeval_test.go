package subcmds

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// TestLoadLongMemEval parses a minimal but structurally-faithful dataset and
// checks the fields the harness relies on: session ids line up with sessions,
// evidence turns are flagged, and the abstention suffix is detected.
func TestLoadLongMemEval(t *testing.T) {
	const sample = `[
      {
        "question_id": "q1",
        "question_type": "single-session-user",
        "question": "What is my favorite color?",
        "answer": "blue",
        "haystack_session_ids": ["s-a", "s-b"],
        "haystack_sessions": [
          [{"role": "user", "content": "hi"}, {"role": "assistant", "content": "hello"}],
          [{"role": "user", "content": "my favorite color is blue", "has_answer": true}]
        ],
        "answer_session_ids": ["s-b"]
      },
      {
        "question_id": "q2_abs",
        "question_type": "single-session-user",
        "question": "What is my dog's name?",
        "answer": "no information available",
        "haystack_session_ids": ["s-c"],
        "haystack_sessions": [[{"role": "user", "content": "unrelated"}]],
        "answer_session_ids": []
      }
    ]`

	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	if err := os.WriteFile(path, []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}
	qs, err := loadLongMemEval(path)
	if err != nil {
		t.Fatalf("loadLongMemEval: %v", err)
	}
	if len(qs) != 2 {
		t.Fatalf("got %d questions, want 2", len(qs))
	}

	q1 := qs[0]
	if len(q1.HaystackSessions) != 2 || len(q1.HaystackSessIDs) != 2 {
		t.Fatalf("q1 sessions/ids mismatch: %d sessions, %d ids", len(q1.HaystackSessions), len(q1.HaystackSessIDs))
	}
	if !q1.HaystackSessions[1][0].HasAnswer {
		t.Errorf("q1 evidence turn should have has_answer=true")
	}
	if q1.isAbstention() {
		t.Errorf("q1 is not an abstention item")
	}
	if !qs[1].isAbstention() {
		t.Errorf("q2_abs should be detected as abstention (by _abs suffix)")
	}
}

// TestScoreboard exercises the session-coverage aggregation across the outcome
// classes: a fully-covered item counts toward cover@k and contributes 1.0 to
// session-recall; a partially-covered item is an any@k hit but not a full cover,
// and contributes its fraction; abstention and evidence-less items are counted
// aside and never touch n / cover@k / srecall / any@k.
func TestScoreboard(t *testing.T) {
	sb := newScoreboard(10, "vector")
	// Full cover: 3 of 3 answer sessions covered.
	sb.add(questionResult{qtype: "multi-session", scored: true, answerSessions: 3, coveredSessions: 3, anyHit: true})
	// Partial: 1 of 3 covered -> any@k hit, not a full cover, coverage 1/3.
	sb.add(questionResult{qtype: "multi-session", scored: true, answerSessions: 3, coveredSessions: 1, anyHit: true})
	// Total miss: 0 of 2 covered -> not any@k, not full, coverage 0.
	sb.add(questionResult{qtype: "multi-session", scored: true, answerSessions: 2, coveredSessions: 0, anyHit: false})
	// One abstention, one evidence-less skip: neither touches the scored bucket.
	sb.add(questionResult{qtype: "multi-session", abs: true})
	sb.add(questionResult{qtype: "multi-session", scored: false})

	st := sb.byType["multi-session"]
	if st.n != 3 {
		t.Errorf("n = %d, want 3 (only scored items)", st.n)
	}
	if st.fullCovers != 1 {
		t.Errorf("fullCovers = %d, want 1", st.fullCovers)
	}
	if st.anyHits != 2 {
		t.Errorf("anyHits = %d, want 2", st.anyHits)
	}
	if st.abs != 1 {
		t.Errorf("abs = %d, want 1", st.abs)
	}
	if st.skipped != 1 {
		t.Errorf("skipped = %d, want 1", st.skipped)
	}
	// session-recall = (3/3 + 1/3 + 0/2) / 3 = 1.3333/3 ≈ 0.44444.
	if got := rateVal64(st.covSum, st.n); got < 0.4444 || got > 0.4445 {
		t.Errorf("session-recall = %v, want ~0.44444", got)
	}
	// cover@10 = 1/3 ≈ 0.33333.
	if cr := rateVal(st.fullCovers, st.n); cr < 0.3333 || cr > 0.3334 {
		t.Errorf("cover@k = %v, want ~0.33333", cr)
	}
}

// --- Fixtures ----------------------------------------------------------------

// perTurnFixtures is a two-question dataset shaped like the cases the per-turn
// ingest has to get right: an answer session with a flagged evidence turn, an
// answer session with NOTHING flagged (the any-turn fallback), a session that is
// not an answer session at all, an empty turn that ingest skips, and an
// abstention item with no evidence anywhere.
func perTurnFixtures() []lmeQuestion {
	return []lmeQuestion{
		{
			QuestionID:      "q1",
			QuestionType:    "multi-session",
			Question:        "when does the flight leave and where am I sitting?",
			Answer:          json.RawMessage(`"09:40, aisle"`),
			QuestionDate:    "2023/07/01 (Sat) 08:00",
			HaystackSessIDs: []string{"s-a", "s-b", "s-c"},
			// s-b is deliberately LATER than s-a, and s-c earlier than both, so a
			// rendering ordered by date is distinguishable from one ordered by rank
			// or by haystack index.
			HaystackDates: []string{
				"2023/05/20 (Sat) 02:21",
				"2023/06/02 (Fri) 14:10",
				"2023/04/01 (Sat) 09:00",
			},
			HaystackSessions: [][]lmeTurn{
				{
					{Role: "user", Content: "what time is the flight?"},
					{Role: "assistant", Content: "   "}, // empty: ingest skips it
					{Role: "assistant", Content: "it leaves at 09:40", HasAnswer: true},
				},
				{
					// An answer session with no has_answer turn: every turn is evidence.
					{Role: "user", Content: "i booked the aisle seat"},
					{Role: "assistant", Content: "noted"},
				},
				{
					{Role: "user", Content: "unrelated chatter"},
				},
			},
			AnswerSessionIDs: []string{"s-a", "s-b"},
		},
		{
			QuestionID:       "q2_abs",
			QuestionType:     "single-session-user",
			Question:         "what is my dog's name?",
			Answer:           json.RawMessage(`"no information available"`),
			HaystackSessIDs:  []string{"s-d"},
			HaystackDates:    []string{"2023/05/24 (Wed) 11:02"},
			HaystackSessions: [][]lmeTurn{{{Role: "user", Content: "nothing about pets"}}},
			AnswerSessionIDs: []string{},
		},
	}
}

// fixtureScoreboard is a completed run over perTurnFixtures, ready to serialise.
func fixtureScoreboard() (*scoreboard, runMeta) {
	qs := perTurnFixtures()
	sb := newScoreboard(10, "vector")

	ev0, total0 := perTurnEvidence(qs[0])
	sb.add(questionResult{
		questionID: qs[0].QuestionID, agentID: "agent-0000-1", ingest: ingestPerTurn,
		evidence: ev0, contextMode: ctxRounds, qtype: qs[0].QuestionType,
		chunks: total0, scored: true, answerSessions: 2, coveredSessions: 1,
		anyHit: true, vectorOnlyEvidence: 1,
		judged: true, judgeDraws: 3, judgeCorrect: 2,
	})
	ev1, total1 := perTurnEvidence(qs[1])
	sb.add(questionResult{
		questionID: qs[1].QuestionID, agentID: "agent-0000-2", ingest: ingestPerTurn,
		evidence: ev1, contextMode: ctxRounds, qtype: qs[1].QuestionType,
		chunks: total1, abs: true,
		judged: true, judgeDraws: 3, judgeCorrect: 3, correct: true,
	})
	return sb, runMeta{
		dataset: "longmemeval_s.json", region: "asia-northeast1", enterprise: "ent-1",
		ingest: ingestPerTurn, contextMode: ctxRounds, judgeRepeats: 3,
	}
}

// --- Group 1: the per-turn ingest as a pure function -------------------------

// TestPerTurnEvidence checks the extracted builder against the rules the inline
// code implemented: chunk ids are turn coordinates, evidence is the has_answer
// turns of an answer session, an answer session flagging none accepts all of its
// turns, non-answer sessions contribute no evidence, and the total counts the
// non-empty turns (which is what ingest writes and what --resume checks a
// dataset against).
func TestPerTurnEvidence(t *testing.T) {
	q := perTurnFixtures()[0]
	ev, total := perTurnEvidence(q)

	if total != 5 {
		t.Errorf("total = %d, want 5 (six turns, one empty)", total)
	}
	want := map[string][]string{
		"s-a": {"s0_t2"},          // only the has_answer turn
		"s-b": {"s1_t0", "s1_t1"}, // nothing flagged: the fallback accepts both
	}
	if got := evidenceOut(ev); !reflect.DeepEqual(got, want) {
		t.Errorf("evidence = %v, want %v", got, want)
	}

	// The chunks ingest writes agree with the count the evidence builder reports,
	// which is the equality --resume relies on to detect the wrong dataset file.
	chunks := perTurnChunks(q)
	if len(chunks) != total {
		t.Fatalf("perTurnChunks wrote %d chunks, perTurnEvidence counted %d", len(chunks), total)
	}
	ids := make([]string, 0, len(chunks))
	for _, c := range chunks {
		ids = append(ids, c.ChunkID)
	}
	wantIDs := []string{"s0_t0", "s0_t2", "s1_t0", "s1_t1", "s2_t0"}
	if !reflect.DeepEqual(ids, wantIDs) {
		t.Errorf("chunk ids = %v, want %v (the empty turn s0_t1 is skipped)", ids, wantIDs)
	}
	if got, want := chunks[0].RawContent, "[2023/05/20 (Sat) 02:21] user: what time is the flight?"; got != want {
		t.Errorf("rendering = %q, want %q", got, want)
	}
}

// --- Group 2: the results file ------------------------------------------------

// TestResultsFileRoundTrip writes a run, reads it back as a resume target, and
// checks that a second write of the same run is byte-identical: the evidence ids
// are sorted and the field order is fixed, so two files from one ingest can be
// diffed without noise.
func TestResultsFileRoundTrip(t *testing.T) {
	sb, meta := fixtureScoreboard()
	dir := t.TempDir()
	first, second := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
	if err := sb.writeJSON(first, meta); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	if err := sb.writeJSON(second, meta); err != nil {
		t.Fatalf("writeJSON (second): %v", err)
	}
	a, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Errorf("two writes of one run differ; a results file must be byte-stable")
	}

	rf, err := readResultsFile(first)
	if err != nil {
		t.Fatalf("readResultsFile: %v", err)
	}
	if rf.Region != "asia-northeast1" || rf.Enterprise != "ent-1" {
		t.Errorf("identity = %q/%q, want asia-northeast1/ent-1", rf.Region, rf.Enterprise)
	}
	if rf.TopK != 10 || rf.Ingest != ingestPerTurn || rf.ContextMode != ctxRounds || rf.JudgeRepeats != 3 {
		t.Errorf("run parameters round-tripped wrong: %+v", rf)
	}
	if len(rf.Questions) != 2 {
		t.Fatalf("questions = %d, want 2", len(rf.Questions))
	}
	e := rf.Questions[0]
	if e.QuestionID != "q1" || e.AgentID != "agent-0000-1" || e.Chunks != 5 {
		t.Errorf("entry 0 = %+v, want q1/agent-0000-1/5 chunks", e)
	}
	if e.JudgeDraws != 3 || e.JudgeCorrect != 2 || e.ContextMode != ctxRounds {
		t.Errorf("entry 0 outcomes = %+v, want 2 of 3 draws in rounds mode", e)
	}
	// The map a resume scores against must be the map the run scored against.
	wantEv, _ := perTurnEvidence(perTurnFixtures()[0])
	if got := evidenceIn(e.Evidence); !reflect.DeepEqual(got, wantEv) {
		t.Errorf("evidence did not survive the round trip: %v, want %v", got, wantEv)
	}

	// Repeated judging is reported as a mean over questions: 2/3 and 3/3 in
	// separate types, so each type's accuracy is its own question's fraction.
	types := map[string]typeOut{}
	for _, ty := range rf.Types {
		types[ty.Type] = ty
	}
	if got := types["multi-session"]; got.Draws != 3 || got.CorrectDraws != 2 || got.Accuracy < 0.666 || got.Accuracy > 0.667 {
		t.Errorf("multi-session judging = %+v, want 2 of 3 draws and accuracy 2/3", got)
	}
}

// TestResultsEvidenceMatchesBuilder is the check that keeps the serialised map
// and the builder honest with each other. A resume READS the map rather than
// re-deriving it, so nothing else would notice if a later change to the builder
// made the two disagree, and every historical run would then be rescored
// against a map it never used.
func TestResultsEvidenceMatchesBuilder(t *testing.T) {
	sb, meta := fixtureScoreboard()
	path := filepath.Join(t.TempDir(), "run.json")
	if err := sb.writeJSON(path, meta); err != nil {
		t.Fatal(err)
	}
	rf, err := readResultsFile(path)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]lmeQuestion{}
	for _, q := range perTurnFixtures() {
		byID[q.QuestionID] = q
	}
	for _, e := range rf.Questions {
		q, ok := byID[e.QuestionID]
		if !ok {
			t.Fatalf("entry %s is not in the fixture dataset", e.QuestionID)
		}
		ev, total := perTurnEvidence(q)
		if !reflect.DeepEqual(e.Evidence, evidenceOut(ev)) {
			t.Errorf("%s: serialised evidence %v, builder %v", e.QuestionID, e.Evidence, evidenceOut(ev))
		}
		if e.Chunks != total {
			t.Errorf("%s: chunks_ingested %d, builder %d", e.QuestionID, e.Chunks, total)
		}
	}
}

// --- Group 3: reading a file as a resume target ------------------------------

// TestReadResultsFileRefusals covers the two files a resume must not act on: one
// from before the per-question section existed (nothing to pick back up), and
// one whose entry is missing a field the resume acts on.
func TestReadResultsFileRefusals(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, body, want string
	}{
		{
			name: "no questions section",
			body: `{"dataset":"d.json","region":"r","top_k":10,"types":[]}`,
			want: "recorded no workspaces",
		},
		{
			name: "entry without an agent id",
			body: `{"questions":[{"question_id":"q1","agent_id":"a"},{"question_id":"q2"}]}`,
			want: "entry 1 (q2) has no agent_id",
		},
		{
			name: "entry without a question id",
			body: `{"questions":[{"agent_id":"a"}]}`,
			want: "entry 0 has no question_id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".json")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := readResultsFile(path)
			if err == nil {
				t.Fatalf("readResultsFile accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestResumePlan checks the two guards that run before anything is scored: a
// question the dataset does not have, and a dataset whose turns do not match the
// chunk count the ingest recorded (the cleaned and original LongMemEval files
// share ids but not content).
func TestResumePlan(t *testing.T) {
	dataset := perTurnFixtures()
	good := &resultsFile{Ingest: ingestPerTurn, Questions: []questionOut{
		{QuestionID: "q1", AgentID: "a1", Ingest: ingestPerTurn, Chunks: 5},
		{QuestionID: "q2_abs", AgentID: "a2", Ingest: ingestPerTurn, Chunks: 1},
	}}
	qs, es, err := resumePlan(good, dataset)
	if err != nil {
		t.Fatalf("resumePlan: %v", err)
	}
	if len(qs) != 2 || len(es) != 2 || qs[0].QuestionID != "q1" || es[1].AgentID != "a2" {
		t.Errorf("plan did not preserve the file's order and pairing: %v / %v", qs, es)
	}

	absent := &resultsFile{Ingest: ingestPerTurn, Questions: []questionOut{
		{QuestionID: "q1", AgentID: "a1", Ingest: ingestPerTurn, Chunks: 5},
		{QuestionID: "nope", AgentID: "a3", Ingest: ingestPerTurn, Chunks: 2},
	}}
	if _, _, err := resumePlan(absent, dataset); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("a question absent from the dataset should be named: %v", err)
	}

	wrongData := &resultsFile{Ingest: ingestPerTurn, Questions: []questionOut{
		{QuestionID: "q1", AgentID: "a1", Ingest: ingestPerTurn, Chunks: 41},
	}}
	_, _, err = resumePlan(wrongData, dataset)
	if err == nil || !strings.Contains(err.Error(), "q1 (file 41, dataset 5)") {
		t.Errorf("a chunk-count mismatch should name the question and both counts: %v", err)
	}

	// A formation entry has no derivable count, so it is trusted on the id match
	// and the count check does not fire on it.
	formed := &resultsFile{Ingest: ingestForm, Questions: []questionOut{
		{QuestionID: "q1", AgentID: "a1", Ingest: ingestForm, Chunks: 3},
	}}
	if _, _, err := resumePlan(formed, dataset); err != nil {
		t.Errorf("a formation entry should not be chunk-count checked: %v", err)
	}
}

// TestSelectQuestions checks that selection returns indices in the original
// order through every filter, so --resume can keep its per-question records
// aligned with the questions, and that an allowlisted id that is not in the
// population is named as an error against that population.
func TestSelectQuestions(t *testing.T) {
	qs := []lmeQuestion{
		{QuestionID: "a", QuestionType: "t1"},
		{QuestionID: "b", QuestionType: "t2"},
		{QuestionID: "c", QuestionType: "t1"},
		{QuestionID: "d", QuestionType: "t2"},
	}
	sel, err := selectQuestions(qs, "", "", 1, 0, "dataset")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sel, []int{0, 1}) {
		t.Errorf("--per-type 1 selected %v, want [0 1]", sel)
	}
	sel, err = selectQuestions(qs, "t2", "", 0, 1, "dataset")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sel, []int{1}) {
		t.Errorf("--types t2 --limit 1 selected %v, want [1]", sel)
	}
	if _, err := selectQuestions(qs, "", "c,zzz", 0, 0, "results file"); err == nil ||
		!strings.Contains(err.Error(), "results file") || !strings.Contains(err.Error(), "zzz") {
		t.Errorf("an unknown id should be named against its population: %v", err)
	}
}

// --- Group 4: repeated judging ------------------------------------------------

// TestScoreboardRepeatedJudging checks the estimator: accuracy is the mean of the
// per-question fractions, so three questions at 1, 2/3 and 0 report 5/9: not
// 3/6 from pooling draws, and not 1/3 from counting only the clean sweep.
func TestScoreboardRepeatedJudging(t *testing.T) {
	sb := newScoreboard(10, "vector")
	for _, c := range []struct{ draws, correct int }{{3, 3}, {3, 2}, {3, 0}} {
		sb.add(questionResult{qtype: "multi-session", judged: true, judgeDraws: c.draws, judgeCorrect: c.correct})
	}
	st := sb.byType["multi-session"]
	if st.judged != 3 || st.draws != 9 || st.correctDraws != 5 {
		t.Fatalf("counters = judged %d draws %d correct %d, want 3/9/5", st.judged, st.draws, st.correctDraws)
	}
	if got := rateVal64(st.accSum, st.judged); got < 0.5555 || got > 0.5556 {
		t.Errorf("accuracy = %v, want 5/9 (the mean of 1, 2/3 and 0)", got)
	}

	// The same three verdicts at one draw each: the old quantity, unchanged.
	one := newScoreboard(10, "vector")
	for _, correct := range []int{1, 0, 0} {
		one.add(questionResult{qtype: "multi-session", judged: true, judgeDraws: 1, judgeCorrect: correct})
	}
	st = one.byType["multi-session"]
	if got := rateVal64(st.accSum, st.judged); got < 0.3333 || got > 0.3334 {
		t.Errorf("single-draw accuracy = %v, want 1/3 (= correct/judged)", got)
	}
	if st.correctDraws != 1 || st.draws != 3 {
		t.Errorf("at one draw per question, draws should equal judged: %+v", st)
	}
}

// --- Group 5: context assembly ------------------------------------------------

func hits(ids ...string) []agentstore.SemanticMatch {
	out := make([]agentstore.SemanticMatch, 0, len(ids))
	for _, id := range ids {
		si, ti, ok := parseChunkID(id)
		content := id
		if ok {
			q := perTurnFixtures()[0]
			content = renderTurn(lmeSessionDate(q, si), q.HaystackSessions[si][ti])
		}
		out = append(out, agentstore.SemanticMatch{ChunkID: id, RawContent: content, Channels: agentstore.ChannelVector})
	}
	return out
}

// TestRoundContextExpandsAssistantHit is the case the whole layout exists for: a
// retrieved assistant reply says nothing without the user turn it was replying
// to, and that turn was never returned by the query.
func TestRoundContextExpandsAssistantHit(t *testing.T) {
	q := perTurnFixtures()[0]
	body, used, _, _ := assembleContext(ctxRounds, q, hits("s0_t2"), nil, nil)
	if used != ctxRounds {
		t.Fatalf("mode = %q, want %q", used, ctxRounds)
	}
	want := "Session 1 (2023/05/20 (Sat) 02:21):\n" +
		"  user: what time is the flight?\n" +
		"  assistant: it leaves at 09:40\n"
	if body != want {
		t.Errorf("context =\n%q\nwant\n%q", body, want)
	}
}

// TestRoundContextSessionDateOrder: the lower-ranked hit's session is older, so
// it renders first. Rank orders the ranked layout; dates order this one.
func TestRoundContextSessionDateOrder(t *testing.T) {
	q := perTurnFixtures()[0]
	// s-b (June) retrieved first, s-c (April) second.
	body, used, note, _ := assembleContext(ctxRounds, q, hits("s1_t0", "s2_t0"), nil, nil)
	if used != ctxRounds || note != "" {
		t.Fatalf("mode = %q note = %q, want a clean rounds rendering", used, note)
	}
	april := strings.Index(body, "Session 3 (2023/04/01")
	june := strings.Index(body, "Session 2 (2023/06/02")
	if april < 0 || june < 0 {
		t.Fatalf("both sessions should have dated headers:\n%s", body)
	}
	if april > june {
		t.Errorf("sessions rendered in rank order, want date order:\n%s", body)
	}
}

// TestRoundContextDeduplicates: a turn reached both as a hit and as another
// hit's round partner appears once.
func TestRoundContextDeduplicates(t *testing.T) {
	q := perTurnFixtures()[0]
	body, _, _, _ := assembleContext(ctxRounds, q, hits("s1_t0", "s1_t1"), nil, nil)
	if got := strings.Count(body, "user: i booked the aisle seat"); got != 1 {
		t.Errorf("turn rendered %d times, want 1:\n%s", got, body)
	}
	if got := strings.Count(body, "Session 2 ("); got != 1 {
		t.Errorf("session header rendered %d times, want 1:\n%s", got, body)
	}
}

// TestRoundContextUndatedFallback: one unparseable date puts EVERY session back
// in haystack order, and the debug note says so. A half-chronological context
// would be worse than either ordering, because the prompt tells the model the
// sessions are in date order.
func TestRoundContextUndatedFallback(t *testing.T) {
	q := perTurnFixtures()[0]
	q.HaystackDates[1] = "last Tuesday"
	body, used, note, _ := assembleContext(ctxRounds, q, hits("s1_t0", "s2_t0"), nil, nil)
	if used != ctxRounds {
		t.Fatalf("mode = %q, want %q", used, ctxRounds)
	}
	if !strings.Contains(note, "haystack order") {
		t.Errorf("note = %q, want it to say the ordering fell back", note)
	}
	if strings.Index(body, "Session 2 ") > strings.Index(body, "Session 3 ") {
		t.Errorf("want haystack index order when a date does not parse:\n%s", body)
	}
}

// TestRoundContextTextIsTheIngestedText: an expansion-added turn renders as the
// text that was ingested for it, modulo the date prefix the session header now
// carries. The generator must not be shown a turn that differs from the one the
// index holds.
func TestRoundContextTextIsTheIngestedText(t *testing.T) {
	q := perTurnFixtures()[0]
	body, _, _, _ := assembleContext(ctxRounds, q, hits("s0_t2"), nil, nil)

	// s0_t0 is the added turn: it was not retrieved.
	added := q.HaystackSessions[0][0]
	line := renderTurn("", added)
	if !strings.Contains(body, "  "+line+"\n") {
		t.Fatalf("the added turn is not in the context as rendered:\n%s", body)
	}
	// The same function, with the session date, is what ingest upserted.
	var ingested string
	for _, c := range perTurnChunks(q) {
		if c.ChunkID == "s0_t0" {
			ingested = c.RawContent
		}
	}
	if want := "[" + lmeSessionDate(q, 0) + "] " + line; ingested != want {
		t.Errorf("ingested %q, context line %q: the two renderings have diverged", ingested, want)
	}
}

// TestRankedContextIsUnchanged pins the control arm. --context ranked exists to
// be compared against results recorded before rounds existed, and a control that
// drifted by a newline would make every one of them incomparable.
func TestRankedContextIsUnchanged(t *testing.T) {
	q := perTurnFixtures()[0]
	body, used, _, _ := assembleContext(ctxRanked, q, hits("s0_t2", "s1_t0"), nil, nil)
	if used != ctxRanked {
		t.Fatalf("mode = %q, want %q", used, ctxRanked)
	}
	want := "1. [2023/05/20 (Sat) 02:21] assistant: it leaves at 09:40\n" +
		"2. [2023/06/02 (Fri) 14:10] user: i booked the aisle seat\n"
	if body != want {
		t.Errorf("ranked context =\n%q\nwant\n%q", body, want)
	}
}

// TestRoundContextFallsBackOnNonTurnIDs: a formed chunk's id is not a turn
// coordinate, so the question renders ranked and records that it did.
func TestRoundContextFallsBackOnNonTurnIDs(t *testing.T) {
	q := perTurnFixtures()[0]
	body, used, note, _ := assembleContext(ctxRounds, q, []agentstore.SemanticMatch{
		{ChunkID: "fact-9f2c", RawContent: "the flight leaves at 09:40"},
	}, nil, nil)
	if used != ctxRanked {
		t.Errorf("mode = %q, want a fallback to %q", used, ctxRanked)
	}
	if !strings.Contains(note, "not a turn coordinate") {
		t.Errorf("note = %q, want it to explain the fallback", note)
	}
	if body != "1. the flight leaves at 09:40\n" {
		t.Errorf("fallback body = %q", body)
	}
}

// TestRetrievalMetricsIgnoreExpansion is the ordering requirement as a test. The
// query returns an assistant turn that is NOT gold evidence; expansion adds the
// user turn beside it, which IS. Coverage is computed on what the query
// returned, so the session stays uncovered. Otherwise two runs differing only
// in context rendering would report different cover@k.
func TestRetrievalMetricsIgnoreExpansion(t *testing.T) {
	q := perTurnFixtures()[0]
	// Gold evidence for s-a is the user turn s0_t0; the query returns s0_t2.
	evidence := map[string]map[string]bool{"s-a": {"s0_t0": true}}
	matches := hits("s0_t2")

	var res questionResult
	scoreRetrieval(&res, evidence, matches)
	if res.coveredSessions != 0 || res.anyHit {
		t.Errorf("covered=%d anyHit=%v, want 0/false: the gold turn was not returned",
			res.coveredSessions, res.anyHit)
	}
	if !res.scored || res.answerSessions != 1 {
		t.Errorf("the question should still be scored against its one answer session: %+v", res)
	}

	// The generator does see the added turn (that is the point of expanding),
	// and it still must not move the metric.
	body, _, _, _ := assembleContext(ctxRounds, q, matches, nil, nil)
	if !strings.Contains(body, "user: what time is the flight?") {
		t.Errorf("expansion should have added the gold turn to the CONTEXT:\n%s", body)
	}
}

// --- Group 6: the generation prompt -------------------------------------------

// TestGenPromptIgnoresDatasetLabels: the dataset's question_type and the "_abs"
// abstention suffix are scoring metadata. A deployed caller has neither, so a
// prompt that read them would report a harness artifact as a capability.
func TestGenPromptIgnoresDatasetLabels(t *testing.T) {
	const body = "1. [2023/05/20 (Sat) 02:21] user: hello\n"
	a := lmeQuestion{
		QuestionID: "q1", QuestionType: "temporal-reasoning",
		Question: "what did I say?", QuestionDate: "2023/07/01 (Sat) 08:00",
	}
	b := a
	b.QuestionID = "q1_abs" // an abstention item...
	b.QuestionType = "knowledge-update"
	if !b.isAbstention() || a.isAbstention() {
		t.Fatal("the fixture should differ in the abstention label")
	}
	if genPrompt(a, body) != genPrompt(b, body) {
		t.Errorf("the prompt differs on a dataset label:\n%q\nvs\n%q", genPrompt(a, body), genPrompt(b, body))
	}
	// And the assembled context is what the prompt carries, verbatim.
	if !strings.Contains(genPrompt(a, body), "Context:\n"+body+"\nQuestion: what did I say?") {
		t.Errorf("prompt does not carry the context body verbatim:\n%s", genPrompt(a, body))
	}
}

// TestGenSystemHasNoLabelBranch is the belt to the braces above: the generator's
// instructions are a constant, so there is no place for a branch to appear.
func TestGenSystemHasNoLabelBranch(t *testing.T) {
	for _, word := range []string{"question_type", "abstention item", "_abs"} {
		if strings.Contains(genSystem, word) {
			t.Errorf("genSystem mentions %q; guidance must be written from the question, not the label", word)
		}
	}
	for _, want := range []string{"Session N (", "most-relevant first", "enumerate every"} {
		if !strings.Contains(genSystem, want) {
			t.Errorf("genSystem should describe %q", want)
		}
	}
}

// TestContextDefaultIsRanked pins the default that the 2026-09-06 measurement
// chose. Rounds was the default as specified, lost the paired comparison it was
// built to win, and costs ~4x the context; a silent flip back would make every
// later experiment pay that again on a hypothesis this harness disproved.
func TestContextDefaultIsRanked(t *testing.T) {
	f := LongMemEvalCmd().Flags().Lookup("context")
	if f == nil {
		t.Fatal("--context flag is missing")
	}
	if f.DefValue != ctxRanked {
		t.Errorf("--context default = %q, want %q", f.DefValue, ctxRanked)
	}
}

// The formation arm anchors each session in its haystack date, and reports a date
// it cannot use as no date rather than as a guess (fix-harness-formation-anchoring).
//
// The instant this returns becomes the valid-time start of the memory formed from
// the session and the boundary of every supersession that formation performs, so a
// silent regression here would not fail a run: it would produce a full set of
// knowledge-update and temporal-reasoning numbers describing a timeline the harness
// invented. That is the reason this trivial-looking function is pinned.
func TestSessionObservedAt(t *testing.T) {
	cases := []struct {
		name string
		date string
		want string // RFC 3339, or "" for no instant
	}{
		{
			name: "a real haystack date",
			date: "2023/05/20 (Sat) 02:21",
			want: "2023-05-20T02:21:00Z",
		},
		{
			// The corpus dates nothing here. Common enough that it must not be an
			// error: one such session in a 500-question corpus would otherwise cost a
			// two-hour ingest.
			name: "no date at all",
			date: "",
			want: "",
		},
		{
			// A date in a different shape. Not repaired, because a harness that
			// guessed at shapes would quietly accept a corpus it was never validated
			// against.
			name: "a differently shaped date",
			date: "2023-05-20 02:21",
			want: "",
		},
		{
			name: "a non-weekday in the weekday slot",
			date: "2023/05/20 (Xyz) 02:21",
			want: "",
		},
		{
			// SURVIVES, and this case exists because the opposite is easy to assume:
			// this change's own design assumed it. Go parses the `Mon` token and does
			// NOT check it against the rest of the date, so an inconsistent weekday is
			// ignored and the date stands. 2023-05-20 was a Saturday, not a Tuesday.
			//
			// Left that way deliberately. The weekday token is decorative: the instant
			// is what anchors the memory, and discarding a usable date over a
			// disagreeing day name would inflate the undated count for no gain.
			name: "an inconsistent weekday is ignored, not rejected",
			date: "2023/05/20 (Tue) 02:21",
			want: "2023-05-20T02:21:00Z",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sessionObservedAt(tc.date)
			if tc.want == "" {
				if got != nil {
					t.Fatalf("sessionObservedAt(%q) = %v, want no instant", tc.date, got.AsTime())
				}
				return
			}
			if got == nil {
				t.Fatalf("sessionObservedAt(%q) = no instant, want %s", tc.date, tc.want)
			}
			if have := got.AsTime().Format(time.RFC3339); have != tc.want {
				t.Errorf("sessionObservedAt(%q) = %s, want %s", tc.date, have, tc.want)
			}
			// UTC explicitly: the layout carries no zone, and a future change that
			// parsed in a location would shift every formed memory's valid-time by the
			// offset without failing anything.
			if _, offset := got.AsTime().Zone(); offset != 0 {
				t.Errorf("sessionObservedAt(%q) is not UTC (offset %d)", tc.date, offset)
			}
		})
	}
}

// --- Group: the history context (add-superseded-memory-context) --------------

// supersededMatch builds one retired match: content, and the window it held.
func supersededMatch(id, content string, validAt, invalidAt time.Time) agentstore.SemanticMatch {
	m := agentstore.SemanticMatch{ChunkID: id, RawContent: content}
	if !validAt.IsZero() {
		v := validAt
		m.ValidAt = &v
	}
	if !invalidAt.IsZero() {
		inv := invalidAt
		m.InvalidAt = &inv
	}
	return m
}

// A workspace with no supersessions must render BYTE-IDENTICALLY to the ranked mode.
//
// That is what lets one --context flag drive a paired run across both arms: the
// per-turn arm supersedes nothing, so its history run has to be its own ranked
// control, and a stray label or blank line would make the two incomparable.
func TestHistoryContextWithNoSupersessionsIsRanked(t *testing.T) {
	q := perTurnFixtures()[0]
	matches := hits("s0_t2", "s1_t0")

	want, wantMode, _, _ := assembleContext(ctxRanked, q, matches, nil, nil)
	for name, sup := range map[string][]agentstore.SemanticMatch{
		"nil":   nil,
		"empty": {},
	} {
		got, used, note, _ := assembleContext(ctxHistory, q, matches, sup, nil)
		if got != want {
			t.Errorf("%s: history body differs from the ranked rendering:\ngot:  %q\nwant: %q", name, got, want)
		}
		if strings.Contains(got, "Superseded") {
			t.Errorf("%s: an empty block still printed its label:\n%s", name, got)
		}
		if note != "" {
			t.Errorf("%s: unexpected note %q", name, note)
		}
		// The mode is reported as history even with an empty block, unlike the rounds
		// fallback: an empty block is history rendering correctly over a workspace
		// that retired nothing, and reporting ranked would make the results file
		// unable to tell that from the mode having been refused.
		if used != ctxHistory {
			t.Errorf("%s: mode = %q, want %q (ranked mode was %q)", name, used, ctxHistory, wantMode)
		}
	}
}

// The block that answers 031748ae: the retired value with the period it held, after
// the current one, under a label that explains itself.
func TestHistoryContextRendersTheRetiredValue(t *testing.T) {
	q := perTurnFixtures()[0]
	current := []agentstore.SemanticMatch{
		{ChunkID: "fact-a", RawContent: "The user leads five engineers."},
	}
	retired := []agentstore.SemanticMatch{
		supersededMatch("fact-b", "The user leads a team of 4 engineers.",
			time.Date(2023, 5, 10, 2, 21, 0, 0, time.UTC),
			time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)),
	}

	body, used, note, _ := assembleContext(ctxHistory, q, current, retired, nil)
	if used != ctxHistory {
		t.Fatalf("mode = %q, want %q", used, ctxHistory)
	}
	if note != "" {
		t.Errorf("unexpected note %q", note)
	}
	// The current chunk keeps the ranked rendering exactly, so the control arm's
	// text is unchanged for every question that has history.
	if !strings.HasPrefix(body, "1. The user leads five engineers.\n") {
		t.Errorf("the ranked half was not preserved:\n%s", body)
	}
	if !strings.Contains(body, supersededLabel) {
		t.Errorf("the block carries no label:\n%s", body)
	}
	if n := strings.Count(body, supersededLabel); n != 1 {
		t.Errorf("label appears %d times, want exactly 1:\n%s", n, body)
	}
	want := "- [held 2023-05-10 02:21 to 2023-08-05 14:03] The user leads a team of 4 engineers."
	if !strings.Contains(body, want) {
		t.Errorf("the retired entry is not rendered with its window:\ngot:\n%s\nwant a line:\n%s", body, want)
	}
	// The retired entry comes AFTER the current one. A retired fact above the
	// current one invites the generator to read it as the answer.
	if strings.Index(body, want) < strings.Index(body, "1. The user leads five engineers.") {
		t.Errorf("the superseded block precedes the ranked list:\n%s", body)
	}
}

// The window's two ends have different meanings when absent, and the rendering has
// to keep them apart: a missing START is "valid since the beginning of time", which
// every temporal predicate in the store already reads that way, while a missing END
// cannot occur on this arm and would say a retired fact is current.
func TestHistoryContextWindowEnds(t *testing.T) {
	q := perTurnFixtures()[0]
	validAt := time.Date(2023, 5, 10, 2, 21, 0, 0, time.UTC)
	invalidAt := time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)

	t.Run("no start renders as an open start", func(t *testing.T) {
		body, _, note, _ := assembleContext(ctxHistory, q, nil,
			[]agentstore.SemanticMatch{supersededMatch("c", "an old fact", time.Time{}, invalidAt)}, nil)
		if !strings.Contains(body, "- [held until 2023-08-05 14:03] an old fact") {
			t.Errorf("a start-less window did not render as an open start:\n%s", body)
		}
		if note != "" {
			t.Errorf("unexpected note %q", note)
		}
	})

	t.Run("no end is dropped and counted", func(t *testing.T) {
		body, _, note, _ := assembleContext(ctxHistory, q, nil,
			[]agentstore.SemanticMatch{supersededMatch("c", "an open fact", validAt, time.Time{})}, nil)
		if strings.Contains(body, "an open fact") {
			t.Errorf("a match with no valid-time end reached the block:\n%s", body)
		}
		if strings.Contains(body, supersededLabel) {
			t.Errorf("the label printed with nothing under it:\n%s", body)
		}
		// Counted rather than swallowed: the superseded arm selects on a closed
		// window, so this is a platform defect and the note is where it surfaces.
		if !strings.Contains(note, "carried no valid-time end") {
			t.Errorf("note = %q, want it to report the dropped match", note)
		}
	})

	t.Run("a dropped match does not suppress its neighbours", func(t *testing.T) {
		body, _, note, _ := assembleContext(ctxHistory, q, nil, []agentstore.SemanticMatch{
			supersededMatch("bad", "an open fact", validAt, time.Time{}),
			supersededMatch("good", "a retired fact", validAt, invalidAt),
		}, nil)
		if !strings.Contains(body, "a retired fact") {
			t.Errorf("the valid entry was dropped along with the invalid one:\n%s", body)
		}
		if strings.Contains(body, "an open fact") {
			t.Errorf("the invalid entry was rendered:\n%s", body)
		}
		if !strings.Contains(note, "1 superseded match") {
			t.Errorf("note = %q, want it to count exactly one drop", note)
		}
	})
}

// Entries keep the order the query returned them in, which is relevance order. The
// block is bounded by the query's own limit, so the harness never sorts or trims it:
// doing either here would silently make the block something other than "the most
// relevant retired passages".
func TestHistoryContextKeepsRelevanceOrder(t *testing.T) {
	q := perTurnFixtures()[0]
	invalidAt := time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)
	body, _, _, _ := assembleContext(ctxHistory, q, nil, []agentstore.SemanticMatch{
		supersededMatch("first", "nearest retired fact", time.Time{}, invalidAt),
		supersededMatch("second", "next retired fact", time.Time{}, invalidAt),
	}, nil)
	if i, j := strings.Index(body, "nearest retired fact"), strings.Index(body, "next retired fact"); i < 0 || j < 0 || i > j {
		t.Errorf("the block reordered the query's results:\n%s", body)
	}
}

// The instant layout is fixed and minute-precision, so two scorings of one workspace
// produce the same bytes. A default Go time rendering would carry nanoseconds and a
// monotonic suffix, and two runs over one kept workspace would then differ in the
// generator's input for no reason.
func TestHistoryContextInstantLayoutIsStable(t *testing.T) {
	q := perTurnFixtures()[0]
	// Same instant, one carrying sub-minute precision and a non-UTC zone.
	utc := time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)
	offset := time.Date(2023, 8, 5, 23, 3, 47, 500, time.FixedZone("JST", 9*3600))

	a, _, _, _ := assembleContext(ctxHistory, q, nil,
		[]agentstore.SemanticMatch{supersededMatch("c", "fact", time.Time{}, utc)}, nil)
	b, _, _, _ := assembleContext(ctxHistory, q, nil,
		[]agentstore.SemanticMatch{supersededMatch("c", "fact", time.Time{}, offset)}, nil)
	if a != b {
		t.Errorf("the same instant rendered two ways:\n%q\n%q", a, b)
	}
	if !strings.Contains(a, "2023-08-05 14:03") {
		t.Errorf("instant not rendered to the minute in UTC:\n%s", a)
	}
	// A default Go rendering would carry a zone, a monotonic reading, or sub-second
	// digits, any of which makes two scorings of one workspace differ in the
	// generator's input for no reason.
	for _, bad := range []string{"+0000", "UTC", "m=+", "14:03:00"} {
		if strings.Contains(a, bad) {
			t.Errorf("instant carries %q, which is not stable across runs:\n%s", bad, a)
		}
	}
}

// --context accepts the history mode, and the formation force narrowed to rounds
// only. Before this change the formation arm forced ANY non-ranked mode to ranked,
// which would have silently discarded the very measurement this mode exists for.
func TestContextModeAcceptsHistory(t *testing.T) {
	f := LongMemEvalCmd().Flags().Lookup("context")
	if f == nil {
		t.Fatal("--context flag is missing")
	}
	if !strings.Contains(f.Usage, ctxHistory) {
		t.Errorf("--context help does not mention %q: %s", ctxHistory, f.Usage)
	}
	// The default is unchanged: history is subject to the same rule that kept rounds
	// off the default, which is that a default is a claim the measurement supports.
	if f.DefValue != ctxRanked {
		t.Errorf("--context default = %q, want %q", f.DefValue, ctxRanked)
	}
}

// The superseded block must not move a retrieval metric, and the adversarial case
// is a gold evidence chunk that was CORRECTLY RETIRED: it appears in the block, so a
// coverage figure computed after assembly would credit retrieval with a chunk the
// query deliberately did not return.
//
// This is the `830ce83f` shape, which scored 1/2 covered and 3/3 correct: the
// evidence was retired, the generator could still answer, and the coverage number
// has to keep saying the retrieval missed it.
func TestRetrievalMetricsIgnoreTheSupersededBlock(t *testing.T) {
	q := perTurnFixtures()[0]
	// s-a's gold evidence is s0_t0. The query returns nothing for it; the retired
	// chunk carrying it comes back only on the superseded arm.
	evidence := map[string]map[string]bool{"s-a": {"s0_t0": true}}
	current := hits("s0_t2")
	retired := []agentstore.SemanticMatch{
		supersededMatch("s0_t0", "it leaves at 09:40",
			time.Date(2023, 5, 10, 2, 21, 0, 0, time.UTC),
			time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)),
	}

	var ranked, history questionResult
	scoreRetrieval(&ranked, evidence, current)
	scoreRetrieval(&history, evidence, current)

	// Identical, because both were computed from the same returned set and the block
	// is not part of it.
	if ranked.coveredSessions != history.coveredSessions ||
		ranked.anyHit != history.anyHit ||
		ranked.answerSessions != history.answerSessions ||
		ranked.coverage() != history.coverage() {
		t.Errorf("history mode changed a retrieval metric:\nranked:  %+v\nhistory: %+v", ranked, history)
	}
	if history.coveredSessions != 0 || history.anyHit {
		t.Errorf("a retired evidence chunk was credited to retrieval: covered=%d anyHit=%v",
			history.coveredSessions, history.anyHit)
	}

	// The generator DOES see it, which is the entire point of the mode.
	body, used, _, _ := assembleContext(ctxHistory, q, current, retired, nil)
	if used != ctxHistory {
		t.Fatalf("mode = %q, want %q", used, ctxHistory)
	}
	if !strings.Contains(body, "it leaves at 09:40") {
		t.Errorf("the retired evidence chunk did not reach the context:\n%s", body)
	}
}

// The two counters survive the results file, and a PRE-CHANGE file still reads: both
// are additive and absent means zero, so the kept agents' existing handles keep
// resuming.
func TestResultsFileCarriesSupersededCounters(t *testing.T) {
	sb := newScoreboard(30, "vector")
	sb.add(questionResult{
		questionID: "q1", agentID: "agent-1", ingest: ingestForm,
		qtype: "knowledge-update", contextMode: ctxHistory,
		evidence: map[string]map[string]bool{"s-a": {"c1": true}},
		scored:   true, answerSessions: 1, coveredSessions: 1, anyHit: true,
		judged: true, judgeDraws: 3, judgeCorrect: 2,
		chunks:             12,
		supersededRendered: 2, supersededEvidence: 1,
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "run.json")
	if err := sb.writeJSON(path, runMeta{
		dataset: "d.json", region: "ap-northeast-1", enterprise: "ent-1",
		ingest: ingestForm, contextMode: ctxHistory, judgeRepeats: 3,
	}); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	rf, err := readResultsFile(path)
	if err != nil {
		t.Fatalf("readResultsFile: %v", err)
	}
	if len(rf.Questions) != 1 {
		t.Fatalf("got %d questions, want 1", len(rf.Questions))
	}
	if got := rf.Questions[0].SupersededRendered; got != 2 {
		t.Errorf("superseded_rendered = %d, want 2", got)
	}
	if got := rf.Questions[0].SupersededEvidence; got != 1 {
		t.Errorf("superseded_evidence = %d, want 1", got)
	}
	if got := rf.Questions[0].ContextMode; got != ctxHistory {
		t.Errorf("context_mode = %q, want %q", got, ctxHistory)
	}

	// The per-type aggregate sums them, which is what the scoreboard prints.
	st := sb.byType["knowledge-update"]
	if st.supersededRendered != 2 || st.supersededEvidence != 1 {
		t.Errorf("aggregate = %d rendered / %d evidence, want 2/1",
			st.supersededRendered, st.supersededEvidence)
	}
}

// A results file written before this change has neither counter. It must still read
// and still resume, with the counters reading zero rather than failing the parse:
// the 90 kept formation agents are addressed by exactly such files.
func TestResultsFileWithoutSupersededCountersStillReads(t *testing.T) {
	const older = `{
	  "dataset": "d.json",
	  "region": "ap-northeast-1",
	  "enterprise": "ent-1",
	  "ingest": "form",
	  "context_mode": "ranked",
	  "judge_repeats": 3,
	  "top_k": 30,
	  "questions": [
	    {
	      "question_id": "q1",
	      "question_type": "knowledge-update",
	      "agent_id": "agent-1",
	      "ingest": "form",
	      "chunks_ingested": 12,
	      "evidence": {"s-a": ["c1"]},
	      "scored": true,
	      "answer_sessions": 1,
	      "covered_sessions": 1,
	      "context_mode": "ranked"
	    }
	  ]
	}`
	dir := t.TempDir()
	path := filepath.Join(dir, "older.json")
	if err := os.WriteFile(path, []byte(older), 0o644); err != nil {
		t.Fatal(err)
	}
	rf, err := readResultsFile(path)
	if err != nil {
		t.Fatalf("a pre-change results file no longer reads: %v", err)
	}
	if len(rf.Questions) != 1 {
		t.Fatalf("got %d questions, want 1", len(rf.Questions))
	}
	if rf.Questions[0].SupersededRendered != 0 || rf.Questions[0].SupersededEvidence != 0 {
		t.Errorf("absent counters should read as zero, got %d/%d",
			rf.Questions[0].SupersededRendered, rf.Questions[0].SupersededEvidence)
	}
}

// --judge-debug must show the superseded block, because the block is the whole
// difference the history mode makes and a wrong answer is only diagnosable against
// what the generator was actually handed.
//
// It needs no production run and no API key: debugContext takes the assembled body,
// so capturing stdout proves the block reaches the print path. What this cannot
// prove is that a real workspace HAS retired chunks to render, which is what the
// live run on the kept agents is for.
func TestJudgeDebugPrintsTheSupersededBlock(t *testing.T) {
	q := perTurnFixtures()[0]
	body, _, note, _ := assembleContext(ctxHistory, q,
		[]agentstore.SemanticMatch{{ChunkID: "a", RawContent: "The user leads five engineers."}},
		[]agentstore.SemanticMatch{supersededMatch("b", "The user leads a team of 4 engineers.",
			time.Date(2023, 5, 10, 2, 21, 0, 0, time.UTC),
			time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC))}, nil)

	orig := os.Stdout
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wr
	(&judger{debug: true}).debugContext(body, note, q.Question, "five")
	wr.Close()
	os.Stdout = orig

	var sb strings.Builder
	if _, err := io.Copy(&sb, rd); err != nil {
		t.Fatal(err)
	}
	out := sb.String()
	for _, want := range []string{
		supersededLabel,
		"- [held 2023-05-10 02:21 to 2023-08-05 14:03] The user leads a team of 4 engineers.",
		"1. The user leads five engineers.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("--judge-debug output is missing %q:\n%s", want, out)
		}
	}
}

// --- Group: the source context (add-formation-source-reference) --------------

// formedMatch is a retrieved chunk as formation writes it: the fact, plus the
// reference back to the conversation it came from.
func formedMatch(id, text, step, turnList string) agentstore.SemanticMatch {
	md := map[string]string{}
	if step != "" {
		md[keySourceStep] = step
	}
	if turnList != "" {
		md[keySourceTurns] = turnList
	}
	return agentstore.SemanticMatch{ChunkID: id, RawContent: text, Metadata: md}
}

// formationStep is a step as formation writes it: the rendered turns, plus the
// offsets that say where each one begins.
func formationStep(id string, turnTexts ...string) agentstore.LogStep {
	var b strings.Builder
	offsets := make([]string, 0, len(turnTexts))
	for i, tx := range turnTexts {
		offsets = append(offsets, strconv.Itoa(b.Len()))
		fmt.Fprintf(&b, "[%d] user: %s\n", i, tx)
	}
	return agentstore.LogStep{
		StepID:    id,
		ToolInput: b.String(),
		Metadata:  map[string]string{keyTurnOffsets: strings.Join(offsets, ",")},
	}
}

// The case the whole change exists for: a fact that compressed away the detail the
// question asks about, shown beside the turn it was drawn from.
func TestSourceContextRendersTheSourceTurn(t *testing.T) {
	q := perTurnFixtures()[0]
	step := formationStep("frm_one",
		"hi",
		"i'll drop off the old sneakers under my bed at the cobbler tomorrow",
	)
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user planned to drop off old sneakers at a cobbler.", "frm_one", "1"),
	}

	body, used, note, counts := assembleContext(ctxSource, q, matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if used != ctxSource {
		t.Fatalf("mode = %q, want %q", used, ctxSource)
	}
	if note != "" {
		t.Errorf("unexpected note %q", note)
	}
	// The ranked half is untouched, so the control arm's text is unchanged.
	if !strings.HasPrefix(body, "1. The user planned to drop off old sneakers at a cobbler.\n") {
		t.Errorf("the ranked half was not preserved:\n%s", body)
	}
	if !strings.Contains(body, sourceLabel) {
		t.Errorf("no Sources label:\n%s", body)
	}
	// The detail extraction lost is now in the context.
	if !strings.Contains(body, "under my bed") {
		t.Errorf("the source turn was not rendered:\n%s", body)
	}
	// And only the referenced turn: turn 0 was not named, so it is not shown.
	if strings.Contains(body, "] user: hi") {
		t.Errorf("an unreferenced turn was rendered:\n%s", body)
	}
	if counts.turns != 1 {
		t.Errorf("turns = %d, want 1", counts.turns)
	}
	if counts.chars == 0 {
		t.Errorf("chars = 0, want the block's length")
	}
	if counts.missingTurns != 0 || counts.unresolved != 0 {
		t.Errorf("counts = %+v, want no missing or unresolved", counts)
	}
}

// Two facts drawn from one turn render it once. The block is passages, not per-fact
// repetitions.
func TestSourceContextDeduplicatesTurns(t *testing.T) {
	q := perTurnFixtures()[0]
	step := formationStep("frm_one", "i moved to Osaka in March and started the new job that week")
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user moved to Osaka in March.", "frm_one", "0"),
		formedMatch("fct_b", "The user started a new job in March.", "frm_one", "0"),
	}
	body, _, _, counts := assembleContext(ctxSource, q, matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if n := strings.Count(body, "i moved to Osaka"); n != 1 {
		t.Errorf("the shared turn rendered %d times, want 1:\n%s", n, body)
	}
	if counts.turns != 1 {
		t.Errorf("turns = %d, want 1", counts.turns)
	}
}

// Turns of one step render in conversation order, whatever order the facts that
// reference them came back in.
func TestSourceContextRendersTurnsInConversationOrder(t *testing.T) {
	q := perTurnFixtures()[0]
	step := formationStep("frm_one", "first thing", "second thing", "third thing")
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_c", "third fact", "frm_one", "2"),
		formedMatch("fct_a", "first fact", "frm_one", "0"),
	}
	body, _, _, _ := assembleContext(ctxSource, q, matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if i, j := strings.Index(body, "first thing"), strings.Index(body, "third thing"); i < 0 || j < 0 || i > j {
		t.Errorf("turns are not in conversation order:\n%s", body)
	}
}

// A chunk with no turn list is counted and not rendered: the model's attribution was
// unusable, and there is nothing to expand to.
func TestSourceContextCountsAMissingTurnList(t *testing.T) {
	q := perTurnFixtures()[0]
	step := formationStep("frm_one", "some conversation")
	matches := []agentstore.SemanticMatch{formedMatch("fct_a", "a fact", "frm_one", "")}

	body, _, note, counts := assembleContext(ctxSource, q, matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if counts.missingTurns != 1 || counts.turns != 0 {
		t.Errorf("counts = %+v, want 1 missing and 0 turns", counts)
	}
	if strings.Contains(body, sourceLabel) {
		t.Errorf("the label printed with nothing under it:\n%s", body)
	}
	if !strings.Contains(note, "no turn list") {
		t.Errorf("note = %q, want it to report the missing list", note)
	}
}

// A dangling reference is a PLATFORM defect and is counted apart from a model
// shortfall, because the two call for different fixes.
func TestSourceContextCountsAnUnresolvedStep(t *testing.T) {
	q := perTurnFixtures()[0]
	matches := []agentstore.SemanticMatch{formedMatch("fct_a", "a fact", "frm_missing", "0")}

	body, _, note, counts := assembleContext(ctxSource, q, matches, nil,
		map[string]agentstore.LogStep{})

	if counts.unresolved != 1 || counts.missingTurns != 0 {
		t.Errorf("counts = %+v, want 1 unresolved and 0 missing", counts)
	}
	if strings.Contains(body, sourceLabel) {
		t.Errorf("the label printed with nothing under it:\n%s", body)
	}
	if !strings.Contains(note, "did not resolve") {
		t.Errorf("note = %q, want it to report the unresolved reference", note)
	}
}

// A step whose offsets do not parse cannot be sliced, so its turns are unreachable.
// That is the same platform-side failure as an absent step from the reader's point
// of view, and it is counted the same way rather than rendering a mis-sliced passage.
func TestSourceContextCountsAStepWithUnusableOffsets(t *testing.T) {
	q := perTurnFixtures()[0]
	step := formationStep("frm_one", "some conversation")
	step.Metadata[keyTurnOffsets] = "0,not-a-number"
	matches := []agentstore.SemanticMatch{formedMatch("fct_a", "a fact", "frm_one", "0")}

	body, _, _, counts := assembleContext(ctxSource, q, matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if counts.unresolved != 1 || counts.turns != 0 {
		t.Errorf("counts = %+v, want 1 unresolved and 0 turns", counts)
	}
	if strings.Contains(body, "some conversation") {
		t.Errorf("a step with unusable offsets was rendered anyway:\n%s", body)
	}
}

// Nothing resolvable renders BYTE-IDENTICALLY to ranked, which is what lets one flag
// drive a paired run and makes a per-turn source run its own ranked control.
func TestSourceContextWithNothingResolvableIsRanked(t *testing.T) {
	q := perTurnFixtures()[0]
	matches := hits("s0_t2", "s1_t0") // per-turn chunks: no reference at all

	want, _, _, _ := assembleContext(ctxRanked, q, matches, nil, nil)
	got, used, note, counts := assembleContext(ctxSource, q, matches, nil, nil)

	if got != want {
		t.Errorf("source body differs from ranked:\ngot:  %q\nwant: %q", got, want)
	}
	if used != ctxSource {
		t.Errorf("mode = %q, want %q even with an empty block", used, ctxSource)
	}
	if note != "" {
		t.Errorf("note = %q, want none: a per-turn chunk is not a missing reference", note)
	}
	if counts != (sourceCounts{}) {
		t.Errorf("counts = %+v, want all zero", counts)
	}
}

// Facts from two conversations group under their own steps, in first-reference
// order, so the generator can tell which passage came from where.
func TestSourceContextGroupsByStep(t *testing.T) {
	q := perTurnFixtures()[0]
	steps := map[string]agentstore.LogStep{
		"frm_one": formationStep("frm_one", "the first conversation"),
		"frm_two": formationStep("frm_two", "the second conversation"),
	}
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_b", "a fact from two", "frm_two", "0"),
		formedMatch("fct_a", "a fact from one", "frm_one", "0"),
	}
	body, _, _, counts := assembleContext(ctxSource, q, matches, nil, steps)

	if counts.turns != 2 {
		t.Errorf("turns = %d, want 2", counts.turns)
	}
	// First-reference order: frm_two was referenced by the top-ranked chunk.
	if i, j := strings.Index(body, "From frm_two:"), strings.Index(body, "From frm_one:"); i < 0 || j < 0 || i > j {
		t.Errorf("steps are not in first-reference order:\n%s", body)
	}
}

// --context accepts the source mode, for either ingest, and the default is unmoved.
func TestContextModeAcceptsSource(t *testing.T) {
	f := LongMemEvalCmd().Flags().Lookup("context")
	if f == nil {
		t.Fatal("--context flag is missing")
	}
	if !strings.Contains(f.Usage, ctxSource) {
		t.Errorf("--context help does not mention %q: %s", ctxSource, f.Usage)
	}
	if f.DefValue != ctxRanked {
		t.Errorf("--context default = %q, want %q", f.DefValue, ctxRanked)
	}
}

// The step read must not move a retrieval metric, and the adversarial case is a
// retrieved chunk whose SOURCE TURN is a gold evidence chunk the query did not
// return: crediting it would make the expansion look like better retrieval.
func TestRetrievalMetricsIgnoreTheSourcesBlock(t *testing.T) {
	q := perTurnFixtures()[0]
	evidence := map[string]map[string]bool{"s-a": {"s0_t0": true}}
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user asked about a flight.", "frm_one", "0"),
	}
	steps := map[string]agentstore.LogStep{
		"frm_one": formationStep("frm_one", "what time is the flight?"),
	}

	var ranked, source questionResult
	scoreRetrieval(&ranked, evidence, matches)
	scoreRetrieval(&source, evidence, matches)

	if ranked.coveredSessions != source.coveredSessions || ranked.anyHit != source.anyHit ||
		ranked.coverage() != source.coverage() {
		t.Errorf("source mode changed a retrieval metric:\nranked: %+v\nsource: %+v", ranked, source)
	}
	if source.coveredSessions != 0 || source.anyHit {
		t.Errorf("an expanded turn was credited to retrieval: covered=%d anyHit=%v",
			source.coveredSessions, source.anyHit)
	}

	// The generator DOES see the turn, which is the point of the mode.
	body, used, _, _ := assembleContext(ctxSource, q, matches, nil, steps)
	if used != ctxSource {
		t.Fatalf("mode = %q, want %q", used, ctxSource)
	}
	if !strings.Contains(body, "what time is the flight?") {
		t.Errorf("the source turn did not reach the context:\n%s", body)
	}
}

// The four counters survive the results file, and a pre-change file still reads.
func TestResultsFileCarriesSourceCounters(t *testing.T) {
	sb := newScoreboard(30, "vector")
	sb.add(questionResult{
		questionID: "q1", agentID: "agent-1", ingest: ingestForm,
		qtype: "single-session-user", contextMode: ctxSource,
		evidence: map[string]map[string]bool{"s-a": {"c1": true}},
		scored:   true, answerSessions: 1, coveredSessions: 1, anyHit: true,
		judged: true, judgeDraws: 3, judgeCorrect: 3,
		chunks:              12,
		sourceTurnsRendered: 4, sourceChars: 512, sourceMissingTurns: 2, sourceUnresolved: 1,
		sourceClipped: 3,
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "run.json")
	if err := sb.writeJSON(path, runMeta{
		dataset: "d.json", region: "ap-northeast-1", enterprise: "ent-1",
		ingest: ingestForm, contextMode: ctxSource, judgeRepeats: 3,
	}); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	rf, err := readResultsFile(path)
	if err != nil {
		t.Fatalf("readResultsFile: %v", err)
	}
	got := rf.Questions[0]
	if got.SourceTurnsRendered != 4 || got.SourceChars != 512 ||
		got.SourceMissingTurns != 2 || got.SourceUnresolved != 1 || got.SourceClipped != 3 {
		t.Errorf("counters did not round-trip: %+v", got)
	}
	if got.ContextMode != ctxSource {
		t.Errorf("context_mode = %q, want %q", got.ContextMode, ctxSource)
	}

	st := sb.byType["single-session-user"]
	if st.sourceTurnsRendered != 4 || st.sourceChars != 512 ||
		st.sourceMissingTurns != 2 || st.sourceUnresolved != 1 || st.sourceClipped != 3 {
		t.Errorf("aggregate did not sum: %+v", st)
	}
}

// --judge-debug shows the Sources block, because the block is the whole difference
// the mode makes and a wrong answer is only diagnosable against what was handed over.
func TestJudgeDebugPrintsTheSourcesBlock(t *testing.T) {
	q := perTurnFixtures()[0]
	steps := map[string]agentstore.LogStep{
		"frm_one": formationStep("frm_one", "i'll drop the sneakers under my bed at the cobbler"),
	}
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user planned to visit a cobbler.", "frm_one", "0"),
	}
	body, _, note, _ := assembleContext(ctxSource, q, matches, nil, steps)

	orig := os.Stdout
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wr
	(&judger{debug: true}).debugContext(body, note, q.Question, "a cobbler")
	wr.Close()
	os.Stdout = orig

	var sb strings.Builder
	if _, err := io.Copy(&sb, rd); err != nil {
		t.Fatal(err)
	}
	out := sb.String()
	for _, want := range []string{sourceLabel, "From frm_one:", "under my bed"} {
		if !strings.Contains(out, want) {
			t.Errorf("--judge-debug output is missing %q:\n%s", want, out)
		}
	}
}

// Expansion is bounded to the highest-ranked chunks, and the bound is what makes the
// comparison about provenance rather than volume: unbounded expansion measured 6.1x
// the ranked context, worse than the 4.15x that got the round mode rejected.
//
// What is bounded is EXPANSION, never RETRIEVAL. Every retrieved chunk still appears
// in the ranked half, so no metric can move.
func TestSourceContextBoundsExpansionToTopChunks(t *testing.T) {
	q := perTurnFixtures()[0]

	// One step per chunk, so an expanded chunk is identifiable by its turn text, and
	// more chunks than the bound.
	n := sourceExpandDepth + 5
	steps := map[string]agentstore.LogStep{}
	matches := make([]agentstore.SemanticMatch, 0, n)
	for i := 0; i < n; i++ {
		step := fmt.Sprintf("frm_%02d", i)
		steps[step] = formationStep(step, fmt.Sprintf("the conversation behind fact %02d", i))
		matches = append(matches, formedMatch(
			fmt.Sprintf("fct_%02d", i), fmt.Sprintf("fact %02d", i), step, "0"))
	}

	body, _, note, counts := assembleContext(ctxSource, q, matches, nil, steps)

	if counts.turns != sourceExpandDepth {
		t.Errorf("expanded %d turns, want the bound of %d", counts.turns, sourceExpandDepth)
	}
	// The ranked half is COMPLETE: every retrieved chunk is still listed.
	for i := 0; i < n; i++ {
		if !strings.Contains(body, fmt.Sprintf("fact %02d", i)) {
			t.Errorf("chunk %d is missing from the ranked half; the bound must not touch retrieval:\n%s", i, body)
		}
	}
	// Only the top chunks were expanded.
	for i := 0; i < sourceExpandDepth; i++ {
		if !strings.Contains(body, fmt.Sprintf("the conversation behind fact %02d", i)) {
			t.Errorf("chunk %d is within the bound but was not expanded:\n%s", i, body)
		}
	}
	for i := sourceExpandDepth; i < n; i++ {
		if strings.Contains(body, fmt.Sprintf("the conversation behind fact %02d", i)) {
			t.Errorf("chunk %d is past the bound but was expanded:\n%s", i, body)
		}
	}
	if note != "" {
		t.Errorf("note = %q, want none: every chunk within the bound resolved", note)
	}
}

// A chunk past the bound was never a candidate for expansion, so it must not be
// reported as a delivery failure. Counting it would claim the platform failed to
// deliver a reference the run never asked for.
func TestSourceContextCountsOnlyWithinTheBound(t *testing.T) {
	q := perTurnFixtures()[0]
	steps := map[string]agentstore.LogStep{
		"frm_ok": formationStep("frm_ok", "a real conversation"),
	}
	// The bound's worth of good chunks, then broken ones past it.
	matches := make([]agentstore.SemanticMatch, 0, sourceExpandDepth+4)
	for i := 0; i < sourceExpandDepth; i++ {
		matches = append(matches, formedMatch(fmt.Sprintf("fct_%02d", i), "a fact", "frm_ok", "0"))
	}
	matches = append(matches,
		formedMatch("fct_x1", "past the bound, no turns", "frm_ok", ""),
		formedMatch("fct_x2", "past the bound, dangling", "frm_gone", "0"),
	)

	_, _, note, counts := assembleContext(ctxSource, q, matches, nil, steps)

	if counts.missingTurns != 0 || counts.unresolved != 0 {
		t.Errorf("counts = %+v, want zero: both broken chunks are past the expansion bound", counts)
	}
	if note != "" {
		t.Errorf("note = %q, want none", note)
	}

	// The same two chunks INSIDE the bound are counted, so the check above is not
	// vacuous.
	inside := []agentstore.SemanticMatch{
		formedMatch("fct_x1", "no turns", "frm_ok", ""),
		formedMatch("fct_x2", "dangling", "frm_gone", "0"),
	}
	_, _, note2, counts2 := assembleContext(ctxSource, q, inside, nil, steps)
	if counts2.missingTurns != 1 || counts2.unresolved != 1 {
		t.Errorf("counts inside the bound = %+v, want 1 missing and 1 unresolved", counts2)
	}
	if note2 == "" {
		t.Error("a note was expected for chunks inside the bound")
	}
}

// The step read is bounded too: a question whose deeper hits come from other
// conversations does not pay to read steps nothing will render.
func TestSourceStepIDsAreBounded(t *testing.T) {
	n := sourceExpandDepth + 3
	matches := make([]agentstore.SemanticMatch, 0, n)
	for i := 0; i < n; i++ {
		matches = append(matches, formedMatch(
			fmt.Sprintf("fct_%02d", i), "a fact", fmt.Sprintf("frm_%02d", i), "0"))
	}
	if got := sourceStepIDs(matches); len(got) != sourceExpandDepth {
		t.Errorf("would read %d steps, want the bound of %d", len(got), sourceExpandDepth)
	}
}

// The depth a run used is recorded, because a constant is only unambiguous while it
// is unchanged and results files outlive the build that wrote them.
func TestResultsFileRecordsTheExpansionDepth(t *testing.T) {
	for mode, want := range map[string]int{ctxSource: sourceExpandDepth, ctxRanked: 0} {
		sb := newScoreboard(30, "vector")
		sb.add(questionResult{
			questionID: "q1", agentID: "agent-1", ingest: ingestForm,
			qtype: "knowledge-update", contextMode: mode, scored: true,
			evidence: map[string]map[string]bool{"s-a": {"c1": true}},
		})
		dir := t.TempDir()
		path := filepath.Join(dir, "run.json")
		if err := sb.writeJSON(path, runMeta{
			dataset: "d.json", region: "ap-northeast-1", enterprise: "ent-1",
			ingest: ingestForm, contextMode: mode, judgeRepeats: 3,
		}); err != nil {
			t.Fatalf("writeJSON: %v", err)
		}
		rf, err := readResultsFile(path)
		if err != nil {
			t.Fatalf("readResultsFile: %v", err)
		}
		if rf.SourceExpandDepth != want {
			t.Errorf("mode %q: source_expand_depth = %d, want %d", mode, rf.SourceExpandDepth, want)
		}
		// The clip is recorded on the same terms: present for source, absent otherwise.
		wantClip := 0
		if mode == ctxSource {
			wantClip = sourceTurnClipChars
		}
		if rf.SourceClipChars != wantClip {
			t.Errorf("mode %q: source_clip_chars = %d, want %d", mode, rf.SourceClipChars, wantClip)
		}
	}
}

// --- The per-turn clip (design D5, second amendment) --------------------------

// A turn within the clip length renders whole and is not counted: the clip exists
// for the assistant tail, and user turns (p90 369 chars) must pass through untouched.
func TestClipTurnKeepsShortTurnsWhole(t *testing.T) {
	s := strings.Repeat("x", sourceTurnClipChars)
	got, clipped := clipTurn(s)
	if clipped || got != s {
		t.Errorf("a turn at the limit was altered: clipped=%v len=%d", clipped, len(got))
	}
}

// A longer turn keeps its head and says how much was cut, so the generator knows it
// was handed part of a passage.
func TestClipTurnCutsLongTurnsWithMarker(t *testing.T) {
	s := strings.Repeat("y", 1500)
	got, clipped := clipTurn(s)
	if !clipped {
		t.Fatal("a 1500-char turn was not clipped")
	}
	if !strings.HasPrefix(got, strings.Repeat("y", sourceTurnClipChars)) {
		t.Errorf("the head was not preserved")
	}
	if !strings.Contains(got, fmt.Sprintf("showing %d of 1500 characters", sourceTurnClipChars)) {
		t.Errorf("marker missing or wrong: %q", got[len(got)-60:])
	}
}

// Rune-based, so a multi-byte character is never split into an invalid sequence.
func TestClipTurnDoesNotSplitRunes(t *testing.T) {
	s := strings.Repeat("日", 700)
	got, clipped := clipTurn(s)
	if !clipped {
		t.Fatal("a 700-rune turn was not clipped")
	}
	if !utf8.ValidString(got) {
		t.Errorf("clip produced invalid UTF-8")
	}
	head := strings.SplitN(got, " …", 2)[0]
	if n := utf8.RuneCountInString(head); n != sourceTurnClipChars {
		t.Errorf("head is %d runes, want %d", n, sourceTurnClipChars)
	}
}

// The clip applies inside the Sources block and is counted per turn, while a short
// turn beside it is untouched.
func TestSourceContextClipsLongTurnsAndCountsThem(t *testing.T) {
	q := perTurnFixtures()[0]
	long := "Here is a recipe. " + strings.Repeat("Step. ", 400) // well past the clip
	step := formationStep("frm_one", "i prefer oat milk", long)
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user prefers oat milk.", "frm_one", "0"),
		formedMatch("fct_b", "The assistant provided a recipe.", "frm_one", "1"),
	}
	body, _, _, counts := assembleContext(ctxSource, q, matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if counts.turns != 2 || counts.clipped != 1 {
		t.Errorf("counts = %+v, want 2 turns and 1 clipped", counts)
	}
	if !strings.Contains(body, "i prefer oat milk") {
		t.Errorf("the short turn was not rendered whole:\n%s", body)
	}
	if n := strings.Count(body, "[clipped: showing"); n != 1 {
		t.Errorf("clip marker appears %d times, want 1", n)
	}
	if strings.Contains(body, strings.Repeat("Step. ", 300)) {
		t.Errorf("the long turn's tail reached the context")
	}
}

// fix-formation-model-timeout task 4.1: a harness run is bounded the way the
// SERVED DEPLOYMENT is, unless it says otherwise.
//
// The 3.8-flash comparison run on 2026-09-07 was made at `--form-timeout 300s`
// against a platform whose hard-coded bound was 60s, so it measured a model no
// deployment could have served. The zero value now means "the region's own
// bound", which removes the way those two drift apart: nobody has to remember to
// keep a flag and a constant in step, because there is only the config.
func TestHarnessInheritsTheRegionsBound(t *testing.T) {
	const tokyo = "//aiplatform.googleapis.com/projects/p/locations/asia-northeast1/publishers/google/models/gemini-2.5-flash"
	cfg := app.Config{DataPlane: &app.DataPlaneConfig{
		DefaultRegion: "ap-northeast-1",
		Regions: map[string]*app.RegionConfig{
			"ap-northeast-1": {GenerativeEndpoint: tokyo, GenerativeTimeout: 90 * time.Second},
			"us-central-1":   {GenerativeEndpoint: tokyo},
		},
	}}

	// No flag: every region keeps exactly what it configured, including the region
	// that configured nothing and therefore takes the platform default.
	got := harnessSpecs(cfg, 0)
	if got["ap-northeast-1"].Timeout != 90*time.Second {
		t.Errorf("with no flag, the configured region's bound = %v, want 90s", got["ap-northeast-1"].Timeout)
	}
	if got["us-central-1"].Timeout != 0 {
		t.Errorf("with no flag, an unconfigured region's bound = %v, want 0 (the platform default)", got["us-central-1"].Timeout)
	}

	// A positive flag overrides it for the run, which is the run saying it is
	// measuring something this deployment would not serve unchanged.
	got = harnessSpecs(cfg, 30*time.Second)
	for id, s := range got {
		if s.Timeout != 30*time.Second {
			t.Errorf("with --form-timeout 30s, region %s ran at %v", id, s.Timeout)
		}
	}

	// And the ceiling still holds: a run cannot measure a bound no deployment
	// could honour. Derived from the constant rather than written as a literal,
	// because the ceiling moves with the load balancer's timeout (it went 140s ->
	// 890s on 2026-09-24) and a literal that was "above" it silently becomes a
	// legal value that asserts nothing.
	if _, err := cognition.NewRegistry(harnessSpecs(cfg, cognition.MaxGenerativeTimeout+time.Second)); err == nil {
		t.Error("--form-timeout above the platform ceiling was accepted")
	}
}

// TestStageBStaysOutputUnbounded pins add-formation-output-bound's one exclusion:
// the region's output bound reaches formation through harnessSpecs and the
// registry, and does NOT reach the benchmark's answer and judge calls, whose
// answers a bound would truncate into a different measurement.
func TestStageBStaysOutputUnbounded(t *testing.T) {
	const ep = "//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.8-flash"
	cfg := app.Config{DataPlane: &app.DataPlaneConfig{
		DefaultRegion: "ap-northeast-1",
		Regions: map[string]*app.RegionConfig{
			"ap-northeast-1": {GenerativeEndpoint: ep, GenerativeTimeout: 90 * time.Second, GenerativeMaxOutputTokens: 4096},
		},
	}}
	specs := harnessSpecs(cfg, 0)
	if got := specs["ap-northeast-1"].MaxOutputTokens; got != 4096 {
		t.Errorf("harnessSpecs dropped the region's output bound: got %d, want 4096", got)
	}
	reg, err := cognition.NewRegistry(specs)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if form, _ := reg.For("ap-northeast-1"); form.MaxOutputTokens != 4096 {
		t.Errorf("formation endpoint MaxOutputTokens = %d, want 4096", form.MaxOutputTokens)
	}

	gen, judge, err := stageBEndpoints(specs, "ap-northeast-1", "gemini-3.8-flash", "gemini-3.8-flash")
	if err != nil {
		t.Fatalf("stageBEndpoints: %v", err)
	}
	if gen.MaxOutputTokens != 0 || judge.MaxOutputTokens != 0 {
		t.Errorf("stage B inherited an output bound (answer %d, judge %d); it must stay unbounded",
			gen.MaxOutputTokens, judge.MaxOutputTokens)
	}
	if gen.Timeout != 90*time.Second {
		t.Errorf("stage B lost the region's time bound: %v", gen.Timeout)
	}
}

// --- Group: the attribution gate (add-attribution-gated-expansion) -----------

// rolesStep is a step as formation writes one from a MIXED conversation: each turn
// rendered under its own speaker, with the offsets that locate it. formationStep
// renders every turn as the user's, which is what the ungated tests need and what
// the gate exists to distinguish, so the gate's tests need their own.
func rolesStep(id string, roles, turnTexts []string) agentstore.LogStep {
	var b strings.Builder
	offsets := make([]string, 0, len(turnTexts))
	for i, tx := range turnTexts {
		offsets = append(offsets, strconv.Itoa(b.Len()))
		fmt.Fprintf(&b, "[%d] %s: %s\n", i, roles[i], tx)
	}
	return agentstore.LogStep{
		StepID:    id,
		ToolInput: b.String(),
		Metadata:  map[string]string{keyTurnOffsets: strings.Join(offsets, ",")},
	}
}

// The classifier reads the fact's subject, which is where the extraction prompt puts
// the attribution ("Write such a fact so it says the agent supplied it").
func TestAgentAttributedReadsTheFactsSubject(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"The assistant recommended Miss Bee Providore for nasi goreng.", true},
		{"The agent reported that the study had 38 subjects.", true},
		{"  the assistant outlined the security requirements.", true},
		{"The user decided to visit Miss Bee Providore.", false},
		// The measured false positive: matching the marker ANYWHERE classifies this
		// as the agent's, and it is a fact about what the USER asked for. It is the
		// only mid-sentence occurrence in 840 retrieved facts, and it is wrong, which
		// is why the rule is start-anchored.
		{"The user requested that the assistant generate passages focusing on grammar.", false},
		{"", false},
	}
	for _, c := range cases {
		if got := agentAttributed(c.text); got != c.want {
			t.Errorf("agentAttributed(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}

// The speaker comes off the header formation wrote, including the structure-bearing
// variant, and an unreadable header is reported as unreadable rather than guessed.
func TestTurnSpeakerReadsTheRecordedHeader(t *testing.T) {
	cases := []struct {
		rendered string
		want     string
		ok       bool
	}{
		{"[0] user: what time is the flight?", "user", true},
		{"[12] assistant: it leaves at 09:40", "assistant", true},
		{"[4] assistant (STRUCTURE-BEARING: a table): | a | b |", "assistant", true},
		{"  [2] user: indented by the renderer", "user", true},
		{"no header at all", "", false},
		{"[x] user: the index is not a number", "", false},
		{"[3] ", "", false},
	}
	for _, c := range cases {
		got, ok := turnSpeaker(c.rendered)
		if got != c.want || ok != c.ok {
			t.Errorf("turnSpeaker(%q) = (%q, %v), want (%q, %v)", c.rendered, got, ok, c.want, c.ok)
		}
	}
}

// An agent-authored fact gets its assistant turn WHOLE. The clip is what the clipped
// arm measured away: it returned single-session-assistant to its unexpanded score
// exactly, because the specifics are spread through a long turn.
func TestAttributedContextRendersAnAgentTurnWhole(t *testing.T) {
	long := "here is the itinerary: " + strings.Repeat("day after day, ", 80) + "and finally Split"
	step := rolesStep("frm_one",
		[]string{"user", "assistant"},
		[]string{"plan me a trip", long},
	)
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The assistant recommended a relaxed 14-day itinerary.", "frm_one", "1"),
	}
	body, used, _, counts := assembleContext(ctxAttributed, perTurnFixtures()[0], matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if used != ctxAttributed {
		t.Fatalf("mode = %q, want %q", used, ctxAttributed)
	}
	if !strings.Contains(body, "and finally Split") {
		t.Errorf("the assistant turn was cut; the tail is what the type needs:\n%s", body)
	}
	if strings.Contains(body, "clipped: showing") {
		t.Errorf("an agent-attributed turn was clipped:\n%s", body)
	}
	if counts.agentFacts != 1 || counts.userFacts != 0 {
		t.Errorf("classification = %d agent / %d user, want 1 / 0", counts.agentFacts, counts.userFacts)
	}
	if counts.wholeTurns != 1 || counts.clipped != 0 || counts.withheldTurns != 0 {
		t.Errorf("counts = whole %d, clipped %d, withheld %d; want 1, 0, 0",
			counts.wholeTurns, counts.clipped, counts.withheldTurns)
	}
}

// A user-authored fact keeps its own short turn and does NOT drag in the long
// assistant turn beside it. That pairing is the measured preference regression:
// correct attribution, and a one-line answer buried under an instruction dump.
func TestAttributedContextWithholdsAnotherSpeakersTurn(t *testing.T) {
	long := "you could try " + strings.Repeat("this vermouth or that one, ", 60)
	step := rolesStep("frm_one",
		[]string{"user", "assistant"},
		[]string{"i prefer a dry vermouth in a Negroni", long},
	)
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user prefers a dry vermouth in a Negroni.", "frm_one", "0,1"),
	}
	body, _, note, counts := assembleContext(ctxAttributed, perTurnFixtures()[0], matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if !strings.Contains(body, "i prefer a dry vermouth") {
		t.Errorf("the user's own turn was not rendered:\n%s", body)
	}
	if strings.Contains(body, "this vermouth or that one") {
		t.Errorf("the assistant turn was rendered for a user-attributed fact:\n%s", body)
	}
	if counts.userFacts != 1 || counts.withheldTurns != 1 || counts.turns != 1 {
		t.Errorf("counts = %d user facts, %d withheld, %d turns; want 1, 1, 1",
			counts.userFacts, counts.withheldTurns, counts.turns)
	}
	if !strings.Contains(note, "withheld") {
		t.Errorf("the debug note does not report the gate: %q", note)
	}
}

// Attribution is the FACT's, never the referenced turn's. A fact that says nothing
// about the agent and names only assistant turns is the user's, and gets nothing.
func TestAttributedContextClassifiesTheFactNotTheTurn(t *testing.T) {
	step := rolesStep("frm_one",
		[]string{"assistant"},
		[]string{"the workshop covered Agile methodologies and sprint planning"},
	)
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user attended a project management workshop.", "frm_one", "0"),
	}
	body, _, _, counts := assembleContext(ctxAttributed, perTurnFixtures()[0], matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if strings.Contains(body, sourceLabel) {
		t.Errorf("a block was rendered for a fact whose every turn is withheld:\n%s", body)
	}
	if counts.agentFacts != 0 || counts.userFacts != 1 || counts.withheldTurns != 1 {
		t.Errorf("counts = %d agent, %d user, %d withheld; want 0, 1, 1",
			counts.agentFacts, counts.userFacts, counts.withheldTurns)
	}
}

// A turn both rules reach renders once and whole. The permissive rule wins because
// withholding it would forfeit exactly what the agent rule exists to deliver.
func TestAttributedContextPermissiveOnATurnBothRulesReach(t *testing.T) {
	long := "I suggest the Negroni with a dry vermouth " + strings.Repeat("and one more thought, ", 60)
	step := rolesStep("frm_one",
		[]string{"user", "assistant"},
		[]string{"what should i pour?", long},
	)
	// The agent's fact was assembled from the question and its answer; the user's
	// fact rests on the question alone. Turn 0 is therefore reached by both rules.
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The assistant recommended a Negroni with a dry vermouth.", "frm_one", "0,1"),
		formedMatch("fct_b", "The user asked what to pour.", "frm_one", "0"),
	}
	body, _, _, counts := assembleContext(ctxAttributed, perTurnFixtures()[0], matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if n := strings.Count(body, "what should i pour?"); n != 1 {
		t.Errorf("the shared turn rendered %d times, want 1:\n%s", n, body)
	}
	if strings.Contains(body, "clipped: showing") {
		t.Errorf("a turn the agent rule admitted was clipped:\n%s", body)
	}
	if counts.bothRuleTurns != 1 || counts.wholeTurns != 2 || counts.withheldTurns != 0 {
		t.Errorf("counts = both %d, whole %d, withheld %d; want 1, 2, 0",
			counts.bothRuleTurns, counts.wholeTurns, counts.withheldTurns)
	}
}

// The gate never reads a dataset label, the same guard generation guidance carries:
// two items with identical text and opposite labels render identically.
func TestAttributedContextNeverReadsADatasetLabel(t *testing.T) {
	step := rolesStep("frm_one", []string{"user"}, []string{"i moved to Osaka in March"})
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user moved to Osaka in March.", "frm_one", "0"),
	}
	steps := map[string]agentstore.LogStep{"frm_one": step}

	a := perTurnFixtures()[0]
	b := perTurnFixtures()[0]
	b.QuestionType = "single-session-preference"
	b.QuestionID = a.QuestionID + "_abs"

	bodyA, _, _, _ := assembleContext(ctxAttributed, a, matches, nil, steps)
	bodyB, _, _, _ := assembleContext(ctxAttributed, b, matches, nil, steps)
	if bodyA != bodyB {
		t.Errorf("the rendering depends on the dataset label:\n%q\n%q", bodyA, bodyB)
	}
}

// Classification follows the expansion bound: a chunk past the depth was never a
// candidate, so it is neither classified nor counted.
func TestAttributedContextClassifiesOnlyWithinTheBound(t *testing.T) {
	texts := make([]string, 0, sourceExpandDepth+2)
	roles := make([]string, 0, sourceExpandDepth+2)
	for i := 0; i < sourceExpandDepth+2; i++ {
		roles = append(roles, "user")
		texts = append(texts, fmt.Sprintf("turn number %d", i))
	}
	step := rolesStep("frm_one", roles, texts)
	var matches []agentstore.SemanticMatch
	for i := 0; i < sourceExpandDepth+2; i++ {
		matches = append(matches, formedMatch(fmt.Sprintf("fct_%d", i),
			fmt.Sprintf("The assistant said thing %d.", i), "frm_one", strconv.Itoa(i)))
	}
	_, _, _, counts := assembleContext(ctxAttributed, perTurnFixtures()[0], matches, nil,
		map[string]agentstore.LogStep{"frm_one": step})

	if counts.agentFacts != sourceExpandDepth {
		t.Errorf("classified %d chunk(s), want the bound's %d", counts.agentFacts, sourceExpandDepth)
	}
	if counts.turns != sourceExpandDepth {
		t.Errorf("rendered %d turn(s), want %d", counts.turns, sourceExpandDepth)
	}
}

// When the gate leaves nothing, the body is byte-identical to the ranked rendering,
// label included. That is what makes one flag drive a paired run, and what makes a
// per-turn run in this mode its own ranked control.
func TestAttributedContextWithNothingToExpandIsRanked(t *testing.T) {
	q := perTurnFixtures()[0]
	// Per-turn chunks: no source reference at all, which is what the per-turn arm
	// hands this mode.
	matches := []agentstore.SemanticMatch{
		{ChunkID: "s0_t2", RawContent: "it leaves at 09:40"},
		{ChunkID: "s1_t0", RawContent: "i booked the aisle seat"},
	}
	want, _, _, _ := assembleContext(ctxRanked, q, matches, nil, nil)
	for _, mode := range []string{ctxAttributed, ctxCombined} {
		got, used, note, counts := assembleContext(mode, q, matches, nil, nil)
		if got != want {
			t.Errorf("%s: body is not byte-identical to ranked:\n%q\n%q", mode, got, want)
		}
		if used != mode {
			t.Errorf("%s: mode reported as %q", mode, used)
		}
		if note != "" {
			t.Errorf("%s: unexpected note %q", mode, note)
		}
		if counts.agentFacts != 0 || counts.userFacts != 0 {
			t.Errorf("%s: classified a chunk carrying no reference: %+v", mode, counts)
		}
	}
}

// The combined mode is the two appendices in order, each present only when it has
// something to render.
func TestCombinedContextRendersBothBlocks(t *testing.T) {
	q := perTurnFixtures()[0]
	step := rolesStep("frm_one", []string{"user"}, []string{"i lead a team of five engineers now"})
	matches := []agentstore.SemanticMatch{
		formedMatch("fct_a", "The user leads five engineers.", "frm_one", "0"),
	}
	retired := []agentstore.SemanticMatch{
		supersededMatch("fct_old", "The user leads a team of 4.",
			time.Date(2023, 5, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2023, 8, 5, 0, 0, 0, 0, time.UTC)),
	}
	steps := map[string]agentstore.LogStep{"frm_one": step}

	body, used, _, _ := assembleContext(ctxCombined, q, matches, retired, steps)
	if used != ctxCombined {
		t.Fatalf("mode = %q, want %q", used, ctxCombined)
	}
	iRanked := strings.Index(body, "1. The user leads five engineers.")
	iSup := strings.Index(body, supersededLabel)
	iSrc := strings.Index(body, sourceLabel)
	if iRanked < 0 || iSup < 0 || iSrc < 0 || !(iRanked < iSup && iSup < iSrc) {
		t.Errorf("blocks are missing or out of order (ranked %d, superseded %d, sources %d):\n%s",
			iRanked, iSup, iSrc, body)
	}

	// With nothing retired, the combined body is what the attributed mode renders.
	gotNoSup, _, _, _ := assembleContext(ctxCombined, q, matches, nil, steps)
	wantAttributed, _, _, _ := assembleContext(ctxAttributed, q, matches, nil, steps)
	if gotNoSup != wantAttributed {
		t.Errorf("with nothing retired, combined differs from attributed:\n%q\n%q", gotNoSup, wantAttributed)
	}
}

// The gate bounds EXPANSION and never RETRIEVAL: every retrieved chunk still appears
// in the ranked half, byte for byte, whatever the gate did with its turns. That is
// the property the retrieval metrics rest on, since they are computed on the
// returned set before any of this runs.
func TestAttributedContextLeavesTheRankedHalfIntact(t *testing.T) {
	q := perTurnFixtures()[0]
	roles := make([]string, 0, sourceExpandDepth+3)
	texts := make([]string, 0, sourceExpandDepth+3)
	var matches []agentstore.SemanticMatch
	for i := 0; i < sourceExpandDepth+3; i++ {
		roles = append(roles, "assistant")
		texts = append(texts, fmt.Sprintf("assistant turn %d", i))
		matches = append(matches, formedMatch(fmt.Sprintf("fct_%d", i),
			fmt.Sprintf("The user noted thing %d.", i), "frm_one", strconv.Itoa(i)))
	}
	steps := map[string]agentstore.LogStep{"frm_one": rolesStep("frm_one", roles, texts)}

	ranked, _, _, _ := assembleContext(ctxRanked, q, matches, nil, steps)
	for _, mode := range []string{ctxAttributed, ctxCombined} {
		body, _, _, counts := assembleContext(mode, q, matches, nil, steps)
		if !strings.HasPrefix(body, ranked) {
			t.Errorf("%s: the ranked half was altered:\n%s", mode, body)
		}
		// Every fact here is the user's and every turn an assistant's, so the gate
		// withholds within the bound and counts nothing beyond it.
		if counts.withheldTurns != sourceExpandDepth {
			t.Errorf("%s: withheld %d, want the bound's %d", mode, counts.withheldTurns, sourceExpandDepth)
		}
	}
}

// --- Group: the stage-B provider seam (add-stage-b-provider) -----------------

// fakeModel is a cognition.Model that records what it was asked and replays
// canned JSON, so the Vertex provider is testable without an outbound call.
type fakeModel struct {
	gotEP   []cognition.Endpoint
	gotReq  []cognition.GenerateRequest
	replies []string
	err     error
}

func (f *fakeModel) Generate(_ context.Context, ep cognition.Endpoint, req cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	f.gotEP = append(f.gotEP, ep)
	f.gotReq = append(f.gotReq, req)
	if f.err != nil {
		return cognition.GenerateResponse{}, f.err
	}
	reply := `{"answer":"an answer"}`
	if n := len(f.gotReq) - 1; n < len(f.replies) {
		reply = f.replies[n]
	}
	return cognition.GenerateResponse{JSON: json.RawMessage(reply)}, nil
}

func fakeVertex(replies ...string) (*vertexStageB, *fakeModel) {
	m := &fakeModel{replies: replies}
	ep := cognition.Endpoint{Project: "test-project", Location: "global", Timeout: 120 * time.Second}
	gen, jdg := ep, ep
	gen.Model, jdg.Model = "gemini-3.8-flash", "gemini-3.8-flash"
	return &vertexStageB{model: m, genEP: gen, judgeEP: jdg}, m
}

// The endpoint's project and location come from the region's CONFIG and its model
// from the run's flag. A second place to write a location is a second place to
// send this corpus to the wrong region.
func TestVertexEndpointTakesProjectFromConfigAndModelFromTheFlag(t *testing.T) {
	specs := map[string]cognition.GenerativeSpec{
		"ap-northeast-1": {
			Endpoint: "//aiplatform.googleapis.com/projects/test-project/locations/global/publishers/google/models/gemini-3.7-flash",
			Timeout:  90 * time.Second,
		},
		"us-central-1": {},
	}
	v, err := newVertexStageB(context.Background(), specs, "ap-northeast-1", "gemini-3.8-flash", "gemini-3.8-flash")
	if err != nil {
		// Credentials are not available in every test environment; the endpoint
		// resolution is what this test is about, so a credential failure is skipped
		// rather than failed.
		if strings.Contains(err.Error(), "credentials") {
			t.Skipf("no application default credentials: %v", err)
		}
		t.Fatalf("newVertexStageB: %v", err)
	}
	if v.genEP.Project != "test-project" || v.genEP.Location != "global" {
		t.Errorf("endpoint = %s/%s, want test-project/global", v.genEP.Project, v.genEP.Location)
	}
	if v.genEP.Model != "gemini-3.8-flash" || v.judgeEP.Model != "gemini-3.8-flash" {
		t.Errorf("models = %s / %s, want the flag's gemini-3.8-flash", v.genEP.Model, v.judgeEP.Model)
	}
	if v.genEP.Timeout != 90*time.Second {
		t.Errorf("timeout = %v, want the region's 90s", v.genEP.Timeout)
	}

	// A region with no generative endpoint refuses, exactly as formation refuses
	// there, rather than borrowing another region's.
	if _, err := newVertexStageB(context.Background(), specs, "us-central-1", "gemini-3.8-flash", "gemini-3.8-flash"); err == nil {
		t.Error("a region with no generativeEndpoint was accepted")
	}
	if _, err := newVertexStageB(context.Background(), specs, "eu-west-1", "gemini-3.8-flash", "gemini-3.8-flash"); err == nil {
		t.Error("an unconfigured region was accepted")
	}
}

// The Vertex provider sends the SHARED prompt constants, unmodified. A provider
// comparison in which the prompt also moved would measure neither.
func TestVertexStageBSendsTheSharedPrompts(t *testing.T) {
	v, m := fakeVertex(`{"answer":"blue"}`, `{"verdict":"CORRECT","reason":"matches"}`)
	q := perTurnFixtures()[0]
	prompt := genPrompt(q, "1. some context\n")

	if _, err := v.answer(context.Background(), prompt); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if _, _, err := v.judge(context.Background(), q.Question, "blue", "blue"); err != nil {
		t.Fatalf("judge: %v", err)
	}
	if m.gotReq[0].System != genSystem {
		t.Error("the generator's system prompt is not the shared constant")
	}
	if m.gotReq[0].Prompt != prompt {
		t.Error("the generator's user message is not what genPrompt built")
	}
	if m.gotReq[1].System != judgeSystem {
		t.Error("the grader's system prompt is not the shared constant")
	}
}

// Temperatures are per CALL. A zero-temperature generator would make three draws
// nearly one draw and report a noise floor far below the truth.
func TestVertexStageBGeneratesHotAndGradesCold(t *testing.T) {
	v, m := fakeVertex(`{"answer":"x"}`, `{"verdict":"INCORRECT","reason":"no"}`)
	if _, err := v.answer(context.Background(), "p"); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if _, _, err := v.judge(context.Background(), "q", "gold", "x"); err != nil {
		t.Fatalf("judge: %v", err)
	}
	if m.gotReq[0].Temperature != vertexGenTemperature || vertexGenTemperature == 0 {
		t.Errorf("generation temperature = %v, want a non-zero %v", m.gotReq[0].Temperature, vertexGenTemperature)
	}
	if m.gotReq[1].Temperature != vertexJudgeTemperature || vertexJudgeTemperature != 0 {
		t.Errorf("grading temperature = %v, want 0", m.gotReq[1].Temperature)
	}
}

// A verdict outside the closed set is an ERROR, not a wrong answer: scoring an
// ungraded question as INCORRECT converts a broken judge into a run of bad
// answers, which is the most expensive way to be wrong here.
func TestVertexStageBRefusesAnUnknownVerdict(t *testing.T) {
	v, _ := fakeVertex(`{"verdict":"MAYBE","reason":"unsure"}`)
	correct, _, err := v.judge(context.Background(), "q", "gold", "answer")
	if err == nil {
		t.Fatalf("an unknown verdict was accepted as correct=%v", correct)
	}
	if !strings.Contains(err.Error(), "MAYBE") {
		t.Errorf("the error does not name the verdict it got: %v", err)
	}

	// And the two it does accept are read from the field, not from prose.
	for _, tc := range []struct {
		reply string
		want  bool
	}{
		{`{"verdict":"CORRECT","reason":"r"}`, true},
		{`{"verdict":"INCORRECT","reason":"r"}`, false},
	} {
		v, _ := fakeVertex(tc.reply)
		got, _, err := v.judge(context.Background(), "q", "gold", "a")
		if err != nil || got != tc.want {
			t.Errorf("judge(%s) = (%v, %v), want (%v, nil)", tc.reply, got, err, tc.want)
		}
	}
}

// A transient failure is retried on this provider too, so a run's tolerance of
// overload does not depend on which provider it selected; a non-transient one
// returns at once rather than spending the wall clock.
func TestVertexTransientClassification(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("cognition: generative call returned 429: rate limited"), true},
		{fmt.Errorf("cognition: generative call returned 503: unavailable"), true},
		{fmt.Errorf("cognition: generative call: connection reset"), true},
		{fmt.Errorf("cognition: generative call returned 400: model not found"), false},
		{fmt.Errorf("cognition: generative call returned 404: no such model"), false},
		{context.DeadlineExceeded, false},
	}
	for _, c := range cases {
		if got := vertexTransient(c.err); got != c.want {
			t.Errorf("vertexTransient(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// A model that belongs to the other provider is refused BEFORE the first
// question. The harness survives per-question failure by design, so a mistake
// that fails every question would otherwise produce a clean exit and an empty
// file, which is how the spent budget hid itself through 107 scorings.
func TestCheckProviderRefusesMismatches(t *testing.T) {
	if err := checkProvider(providerVertex, "claude-opus-4-8", "claude-opus-4-8", false); err == nil {
		t.Error("a Claude model was accepted under the vertex provider")
	}
	if err := checkProvider(providerAnthropic, "gemini-3.8-flash", "gemini-3.8-flash", false); err == nil {
		t.Error("a Gemini model was accepted under the anthropic provider")
	}
	// A mismatch in EITHER role is caught, not only in the generator.
	if err := checkProvider(providerVertex, "gemini-3.8-flash", "claude-opus-4-8", false); err == nil {
		t.Error("a mismatched judge model was accepted")
	}
	// The thinking option is Anthropic's; refused rather than silently ignored, so
	// no run reports having disabled something it did not disable.
	if err := checkProvider(providerVertex, "gemini-3.8-flash", "gemini-3.8-flash", true); err == nil {
		t.Error("--no-gen-thinking was accepted under the vertex provider")
	}
	if err := checkProvider(providerAnthropic, "claude-opus-4-8", "claude-opus-4-8", true); err != nil {
		t.Errorf("the default pairing was refused: %v", err)
	}
	if err := checkProvider("openai", "gpt-5", "gpt-5", false); err == nil {
		t.Error("an unknown provider was accepted")
	}
}

// A results file says what scored it. Until this change it named the memory and
// the rendering but not the model, so an older file's models are recoverable only
// from this file's git history.
func TestResultsFileRecordsWhatScoredIt(t *testing.T) {
	sb, meta := fixtureScoreboard()
	meta.provider, meta.genModel, meta.judgeModel = providerVertex, "gemini-3.8-flash", "gemini-3.8-flash"
	path := filepath.Join(t.TempDir(), "run.json")
	if err := sb.writeJSON(path, meta); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	var got resultsFile
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.StageBProvider != providerVertex || got.GenModel != "gemini-3.8-flash" || got.JudgeModel != "gemini-3.8-flash" {
		t.Errorf("provider/models = %q/%q/%q", got.StageBProvider, got.GenModel, got.JudgeModel)
	}
	// Asserted on the RAW BYTES, not on the decoded struct. The grader's
	// temperature is zero, so a decode comparison passes whether the field was
	// written or dropped, which is exactly the bug this file had when a live run
	// first wrote it: `omitempty` on a plain float64 ate the one setting a reader
	// must not have to assume.
	if !strings.Contains(string(raw), `"gen_temperature": 1`) {
		t.Errorf("the generator's temperature was not recorded:\n%s", raw)
	}
	if !strings.Contains(string(raw), `"judge_temperature": 0`) {
		t.Errorf("the grader's temperature of 0 was dropped from the file:\n%s", raw)
	}
	if got.GenTemperature == nil || *got.GenTemperature != vertexGenTemperature ||
		got.JudgeTemperature == nil || *got.JudgeTemperature != vertexJudgeTemperature {
		t.Errorf("temperatures = %v/%v", got.GenTemperature, got.JudgeTemperature)
	}

	// A retrieval-only run grades nothing, so it names no model rather than the
	// flags' defaults.
	sb2, meta2 := fixtureScoreboard()
	path2 := filepath.Join(t.TempDir(), "retrieval.json")
	if err := sb2.writeJSON(path2, meta2); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	raw2, _ := os.ReadFile(path2)
	if strings.Contains(string(raw2), "stage_b_provider") {
		t.Error("a run that graded nothing recorded a provider")
	}
}

// Both providers are handed the SAME BYTES. This is the guard that makes a
// cross-provider comparison mean anything: if the prompt moved with the provider,
// a difference in score would be unattributable between them.
func TestBothProvidersAreHandedIdenticalPrompts(t *testing.T) {
	var gotSystem, gotUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System []struct {
				Text string `json:"text"`
			} `json:"system"`
			Messages []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if len(body.System) > 0 {
			gotSystem = body.System[0].Text
		}
		if len(body.Messages) > 0 && len(body.Messages[0].Content) > 0 {
			gotUser = body.Messages[0].Content[0].Text
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8",`+
			`"content":[{"type":"text","text":"blue"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer srv.Close()

	anth := &anthropicStageB{
		client:      anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test")),
		genModel:    "claude-opus-4-8",
		judgeModel:  "claude-opus-4-8",
		genThinking: true,
	}
	vert, fake := fakeVertex(`{"answer":"blue"}`)

	prompt := genPrompt(perTurnFixtures()[0], "1. some context\n")
	if _, err := anth.answer(context.Background(), prompt); err != nil {
		t.Fatalf("anthropic answer: %v", err)
	}
	if _, err := vert.answer(context.Background(), prompt); err != nil {
		t.Fatalf("vertex answer: %v", err)
	}
	if gotSystem != fake.gotReq[0].System {
		t.Errorf("system prompts differ by provider:\n anthropic: %q\n vertex:    %q",
			clip(gotSystem, 120), clip(fake.gotReq[0].System, 120))
	}
	if gotUser != fake.gotReq[0].Prompt {
		t.Errorf("user messages differ by provider:\n anthropic: %q\n vertex:    %q",
			clip(gotUser, 120), clip(fake.gotReq[0].Prompt, 120))
	}
}

// The default provider is the one there is budget for, and the model defaults
// follow it. A fixed model default would make one of the two providers refuse its
// own default pairing, since checkProvider rejects a cross-vendor model name.
func TestModelDefaultsFollowTheProvider(t *testing.T) {
	for _, p := range []string{providerVertex, providerAnthropic} {
		m := defaultModelFor(p)
		if err := checkProvider(p, m, m, false); err != nil {
			t.Errorf("provider %q refuses its own default model %q: %v", p, m, err)
		}
	}
	if defaultModelFor(providerVertex) == defaultModelFor(providerAnthropic) {
		t.Error("both providers default to the same model name, which one of them cannot serve")
	}
	// An unknown provider still yields a usable name rather than an empty one, so
	// the refusal a caller sees names the provider rather than an empty model.
	if defaultModelFor("nonesuch") == "" {
		t.Error("an unknown provider produced an empty default model")
	}
}
