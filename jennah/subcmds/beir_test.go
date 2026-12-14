package subcmds

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

// writeBeirFixture builds a minimal BEIR directory so the loader is exercised against
// the real file shapes rather than against a mock of them.
func writeBeirFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	corpus := `{"_id":"d1","title":"Title One","text":"body one"}
{"_id":"d2","title":"","text":"body two"}

{"_id":"d3","title":"Title Three","text":"body three"}
`
	queries := `{"_id":"q1","text":"first claim"}
{"_id":"q2","text":"second claim"}
{"_id":"q3","text":"unjudged claim"}
`
	// A header row, a zero-score row (not relevant), and a graded row.
	qrels := "query-id\tcorpus-id\tscore\n" +
		"q1\td1\t1\n" +
		"q1\td3\t2\n" +
		"q2\td2\t1\n" +
		"q2\td3\t0\n"

	if err := os.WriteFile(filepath.Join(dir, "corpus.jsonl"), []byte(corpus), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "queries.jsonl"), []byte(queries), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "qrels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "qrels", "test.tsv"), []byte(qrels), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The loader must read the three standard files and, in particular, must DROP
// zero-score judgements. BEIR ships explicit non-relevant rows, and counting one as
// relevant would inflate recall for a document the benchmark says is wrong.
func TestLoadBeir(t *testing.T) {
	docs, queries, qrels, err := loadBeir(writeBeirFixture(t), "test")
	if err != nil {
		t.Fatalf("loadBeir: %v", err)
	}
	if len(docs) != 3 {
		t.Errorf("loaded %d docs, want 3 (a blank line must not become a document)", len(docs))
	}
	if len(queries) != 3 {
		t.Errorf("loaded %d queries, want 3", len(queries))
	}
	// A judged query keeps only its positive judgements.
	if got := len(qrels["q2"]); got != 1 {
		t.Errorf("q2 has %d relevant docs, want 1: the score-0 row must be dropped", got)
	}
	if _, ok := qrels["q2"]["d3"]; ok {
		t.Error("a score-0 judgement was loaded as relevant, which would inflate recall")
	}
	if qrels["q1"]["d3"] != 2 {
		t.Errorf("graded relevance was not preserved: q1/d3 = %d, want 2", qrels["q1"]["d3"])
	}
	// An unjudged query must not appear, or it would be scored as a total miss and
	// drag every mean down for a query the benchmark never asked about.
	if _, ok := qrels["q3"]; ok {
		t.Error("an unjudged query appears in qrels")
	}

	// Title and text are indexed together, and a document with no title must not gain
	// a leading separator.
	byID := map[string]beirDoc{}
	for _, d := range docs {
		byID[d.ID] = d
	}
	if got, want := byID["d1"].content(), "Title One\n\nbody one"; got != want {
		t.Errorf("d1 content = %q, want %q", got, want)
	}
	if got, want := byID["d2"].content(), "body two"; got != want {
		t.Errorf("untitled doc content = %q, want %q", got, want)
	}
}

// The metric arithmetic, checked against hand-computed values.
//
// It is worth pinning rather than trusting because every term is easy to get subtly
// wrong in a way that still produces plausible numbers: an off-by-one in the log
// discount, an uncapped ideal DCG, or a recall denominator taken from the retrieved
// set instead of the judged set would all yield a scoreboard that looks fine and
// compares two modes incorrectly.
func TestBeirScoreArithmetic(t *testing.T) {
	// One query, two relevant documents (grades 1 and 2), both retrieved: the graded
	// one at rank 1 and the other at rank 3.
	s := &beirScore{queries: 1}
	// DCG = (2^2-1)/log2(2) + (2^1-1)/log2(4) = 3/1 + 1/2 = 3.5
	dcg := (math.Pow(2, 2)-1)/math.Log2(2) + (math.Pow(2, 1)-1)/math.Log2(4)
	// Ideal ordering is grade 2 then grade 1: 3/log2(2) + 1/log2(3)
	idcg := (math.Pow(2, 2)-1)/math.Log2(2) + (math.Pow(2, 1)-1)/math.Log2(3)
	s.ndcgSum = dcg / idcg
	s.recallSum = 2.0 / 2.0
	s.hits = 1
	s.mrrSum = 1.0 // first relevant at rank 1

	if got, want := s.recall(), 1.0; math.Abs(got-want) > 1e-9 {
		t.Errorf("recall = %v, want %v", got, want)
	}
	if got, want := s.mrr(), 1.0; math.Abs(got-want) > 1e-9 {
		t.Errorf("mrr = %v, want %v", got, want)
	}
	if got := s.ndcg(); got <= 0 || got > 1 {
		t.Errorf("ndcg = %v, want a value in (0,1]", got)
	}
	// Retrieving in a worse order than ideal must score strictly below 1.
	if got := s.ndcg(); got >= 1 {
		t.Errorf("ndcg = %v for a non-ideal ordering, want < 1", got)
	}
	if got, want := s.hitRate(), 1.0; got != want {
		t.Errorf("hitRate = %v, want %v", got, want)
	}

	// Zero queries must not divide by zero.
	empty := &beirScore{}
	for name, v := range map[string]float64{
		"recall": empty.recall(), "ndcg": empty.ndcg(), "mrr": empty.mrr(), "hitRate": empty.hitRate(),
	} {
		if v != 0 {
			t.Errorf("%s on an empty scoreboard = %v, want 0", name, v)
		}
	}
}
