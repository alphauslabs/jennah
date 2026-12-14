package agentstore

import (
	"context"
	"errors"
	"testing"
)

// fakeReranker is a Reranker whose behaviour each test dictates. It records
// whether it was called at all, which is what the "never runs unrequested" guard
// actually needs to observe.
type fakeReranker struct {
	called  int
	lastQ   string
	lastRec []RerankRecord
	scores  map[string]float64
	trunc   map[string]bool
	err     error
	// drop omits this id from the response, standing in for a reranker that
	// returned an incomplete result.
	drop string
}

func (f *fakeReranker) Rerank(_ context.Context, _ string, query string, recs []RerankRecord) ([]RerankScore, error) {
	f.called++
	f.lastQ = query
	f.lastRec = recs
	if f.err != nil {
		return nil, f.err
	}
	out := make([]RerankScore, 0, len(recs))
	for _, r := range recs {
		if r.ID == f.drop {
			continue
		}
		out = append(out, RerankScore{ID: r.ID, Score: f.scores[r.ID], Truncated: f.trunc[r.ID]})
	}
	return out, nil
}

func matches(ids ...string) []SemanticMatch {
	out := make([]SemanticMatch, 0, len(ids))
	for i, id := range ids {
		out = append(out, SemanticMatch{ChunkID: id, RawContent: "content of " + id, Distance: float64(i) / 100})
	}
	return out
}

func rerankIDs(ms []SemanticMatch) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.ChunkID)
	}
	return out
}

// TestRerankDepthIsWiderThanTheLimit is the measured decision as a test. Reranking
// only the caller's own limit reorders the same chunks and cannot change which
// ones they see, so the depth has to exceed the limit or the stage is pointless.
func TestRerankDepthIsWiderThanTheLimit(t *testing.T) {
	if got := rerankDepth(10); got != rerankCandidateDepth {
		t.Errorf("rerankDepth(10) = %d, want the candidate depth %d", got, rerankCandidateDepth)
	}
	if rerankCandidateDepth <= semanticDefaultLimit {
		t.Fatalf("the candidate depth (%d) must exceed the default limit (%d), or reranking "+
			"reorders the same set it would have returned", rerankCandidateDepth, semanticDefaultLimit)
	}
	// A caller asking for more than the depth keeps their own limit: retrieving
	// fewer rows than they asked to receive would lose results rather than reorder.
	if got := rerankDepth(200); got != 200 {
		t.Errorf("rerankDepth(200) = %d, want 200", got)
	}
}

// TestRerankMatchesReordersAndCuts: the stage promotes on score, and cuts the
// widened candidate set back to the caller's limit.
func TestRerankMatchesReordersAndCuts(t *testing.T) {
	f := &fakeReranker{scores: map[string]float64{"a": 0.1, "b": 0.9, "c": 0.5}}
	got, err := rerankMatches(context.Background(), f, "db", "q", matches("a", "b", "c"), 2, false)
	if err != nil {
		t.Fatalf("rerankMatches: %v", err)
	}
	if want := []string{"b", "c"}; !equal(rerankIDs(got), want) {
		t.Errorf("order = %v, want %v (descending by score, cut to the limit)", rerankIDs(got), want)
	}
	if got[0].RerankScore != 0.9 {
		t.Errorf("the winning score was not carried onto the match: %+v", got[0])
	}
	if f.lastQ != "q" {
		t.Errorf("the reranker was given query %q", f.lastQ)
	}
}

// TestRerankMatchesCarriesTruncation: a record the reranker only partly saw is
// reported as such, because that is not detectable from the result otherwise.
func TestRerankMatchesCarriesTruncation(t *testing.T) {
	f := &fakeReranker{
		scores: map[string]float64{"a": 0.9, "b": 0.1},
		trunc:  map[string]bool{"a": true},
	}
	got, err := rerankMatches(context.Background(), f, "db", "q", matches("a", "b"), 10, false)
	if err != nil {
		t.Fatalf("rerankMatches: %v", err)
	}
	if !got[0].RerankTruncated {
		t.Error("a truncated record must report it; a score computed on a prefix is invisible otherwise")
	}
	if got[1].RerankTruncated {
		t.Error("an untruncated record must not report truncation")
	}
}

// TestRerankMatchesRefusesIncompleteResponse: a reranker that dropped a record is
// not serving the request, and ranking the remainder would return a set the caller
// cannot tell from a complete one.
func TestRerankMatchesRefusesIncompleteResponse(t *testing.T) {
	f := &fakeReranker{scores: map[string]float64{"a": 0.1, "b": 0.9}, drop: "b"}
	_, err := rerankMatches(context.Background(), f, "db", "q", matches("a", "b"), 10, false)
	if !errors.Is(err, ErrRerankUnavailable) {
		t.Errorf("err = %v, want ErrRerankUnavailable for a response missing a record", err)
	}
}

// TestRerankMatchesRefusesOnError and with no reranker at all. Both are the same
// contract: never return the plain ranking in place of a reranked one.
func TestRerankMatchesRefusesRatherThanDegrades(t *testing.T) {
	boom := errors.New("ranking API is down")
	f := &fakeReranker{err: boom}
	_, err := rerankMatches(context.Background(), f, "db", "q", matches("a", "b"), 10, false)
	if err == nil {
		t.Fatal("a failed reranking call must not fall back to the retrieval order")
	}
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want the underlying failure surfaced", err)
	}

	_, err = rerankMatches(context.Background(), nil, "db", "q", matches("a", "b"), 10, false)
	if !errors.Is(err, ErrRerankUnavailable) {
		t.Errorf("err = %v, want ErrRerankUnavailable when no reranker is configured", err)
	}
}

// TestRerankRecordIDIsScopeQualifiedWhenMulti: chunk ids are unique within a
// scope, not across scopes, so a multi-scope candidate set would otherwise collide
// two different chunks onto one record and silently lose a result.
func TestRerankRecordIDIsScopeQualifiedWhenMulti(t *testing.T) {
	a := SemanticMatch{ScopeID: "s1", ChunkID: "c1"}
	b := SemanticMatch{ScopeID: "s2", ChunkID: "c1"}
	if rerankRecordID(a, true) == rerankRecordID(b, true) {
		t.Error("two scopes' identical chunk ids must not share a record id")
	}
	if got := rerankRecordID(a, false); got != "c1" {
		t.Errorf("single-scope record id = %q, want the bare chunk id", got)
	}

	// And the collision is not merely cosmetic: a fake that scores by record id
	// must still see both chunks.
	f := &fakeReranker{scores: map[string]float64{
		rerankRecordID(a, true): 0.2,
		rerankRecordID(b, true): 0.8,
	}}
	got, err := rerankMatches(context.Background(), f, "db", "q", []SemanticMatch{a, b}, 10, true)
	if err != nil {
		t.Fatalf("rerankMatches: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d matches, want both scopes' chunks", len(got))
	}
	if got[0].ScopeID != "s2" {
		t.Errorf("the higher-scored chunk is from %q, want s2", got[0].ScopeID)
	}
}

// TestRerankMatchesStableForEqualScores: identical inputs produce an identical
// ordering, so a repeated request cannot reshuffle equally-scored results.
func TestRerankMatchesStableForEqualScores(t *testing.T) {
	f := &fakeReranker{scores: map[string]float64{"a": 0.5, "b": 0.5, "c": 0.5}}
	in := matches("a", "b", "c")
	first, err := rerankMatches(context.Background(), f, "db", "q", in, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b", "c"}; !equal(rerankIDs(first), want) {
		t.Errorf("equal scores reordered the retrieval ranking: %v, want %v", rerankIDs(first), want)
	}
}

// TestRerankMatchesEmptyCandidateSet: nothing to rerank is not a failure, and it
// must not call the model.
func TestRerankMatchesEmptyCandidateSet(t *testing.T) {
	f := &fakeReranker{}
	got, err := rerankMatches(context.Background(), f, "db", "q", nil, 10, false)
	if err != nil {
		t.Fatalf("rerankMatches on an empty set: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d matches from an empty candidate set", len(got))
	}
	if f.called != 0 {
		t.Error("an empty candidate set must not reach the reranking model")
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
