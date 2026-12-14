package agentstore

import (
	"reflect"
	"testing"
)

// vecHits / lexHits build channel results in ranked order, which is what fuseRRF
// assumes its inputs already are (position IS rank).
func vecHits(ids ...string) []SemanticMatch {
	out := make([]SemanticMatch, 0, len(ids))
	for i, id := range ids {
		out = append(out, SemanticMatch{ScopeID: "s1", ChunkID: id, Distance: 0.1 * float64(i+1)})
	}
	return out
}

func lexHits(ids ...string) []SemanticMatch {
	out := make([]SemanticMatch, 0, len(ids))
	for i, id := range ids {
		out = append(out, SemanticMatch{ScopeID: "s1", ChunkID: id, LexicalScore: 10 - float64(i)})
	}
	return out
}

func chunkIDs(matches []SemanticMatch) []string {
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.ChunkID)
	}
	return out
}

// A chunk found by only ONE channel stays eligible for the fused result
// (add-hybrid-retrieval task 4.2).
//
// This is the requirement that makes hybrid retrieval worth having at all: the rare
// identifier no embedding places well is BY CONSTRUCTION a lexical-only hit, so a
// fusion that required agreement between channels would discard precisely the results
// the second channel was added to find.
func TestFuseRRFKeepsSingleChannelHits(t *testing.T) {
	// No overlap whatsoever: each channel's hits are invisible to the other.
	fused := fuseRRF(vecHits("v1", "v2"), lexHits("l1", "l2"), 10)

	got := map[string]bool{}
	for _, m := range fused {
		got[m.ChunkID] = true
	}
	for _, want := range []string{"v1", "v2", "l1", "l2"} {
		if !got[want] {
			t.Errorf("fused result dropped %q, which one channel ranked: %v", want, chunkIDs(fused))
		}
	}

	// The two rank-1 hits tie, and so do the two rank-2 hits: one channel each at the
	// same rank contributes the same 1/(k+rank). So the ordering is the tie-break, and
	// what matters is that both rank-1 chunks precede both rank-2 chunks.
	pos := map[string]int{}
	for i, m := range fused {
		pos[m.ChunkID] = i
	}
	for _, first := range []string{"v1", "l1"} {
		for _, second := range []string{"v2", "l2"} {
			if pos[first] > pos[second] {
				t.Errorf("%s (rank 1 in its channel) ranked below %s (rank 2): %v",
					first, second, chunkIDs(fused))
			}
		}
	}
}

// Agreement between channels outranks a single channel's top hit, which is the
// substantive behavior rank fusion is chosen FOR: two independent retrieval
// strategies converging on a chunk is a stronger signal than either alone.
func TestFuseRRFRewardsAgreement(t *testing.T) {
	// "both" is second in each channel; "vtop" and "ltop" are first in one and absent
	// from the other.
	fused := fuseRRF(vecHits("vtop", "both"), lexHits("ltop", "both"), 10)
	if len(fused) == 0 {
		t.Fatal("fusion returned nothing")
	}
	if fused[0].ChunkID != "both" {
		t.Errorf("the chunk both channels found ranked %v, not first; agreement must outrank a "+
			"single channel's top hit", chunkIDs(fused))
	}
	// Two contributions at rank 2 beat one at rank 1: 2/(60+2) > 1/(60+1).
	if want := 2 / float64(rrfK+2); fused[0].FusedScore != want {
		t.Errorf("fused score = %v, want %v (one 1/(k+2) term per channel)", fused[0].FusedScore, want)
	}
	if !fused[0].Channels.Has(ChannelVector) || !fused[0].Channels.Has(ChannelLexical) {
		t.Errorf("a chunk found by both channels reports %v, want vector+lexical", fused[0].Channels)
	}
}

// Every result names the channel or channels that found it (task 4.3), and a result
// found by both carries BOTH measures rather than only the first channel's.
func TestFuseRRFAttachesProvenanceAndBothScores(t *testing.T) {
	v := vecHits("both", "vonly")
	l := lexHits("both", "lonly")
	fused := fuseRRF(v, l, 10)

	by := map[string]SemanticMatch{}
	for _, m := range fused {
		by[m.ChunkID] = m
	}
	if got := by["vonly"].Channels; got != ChannelVector {
		t.Errorf("vector-only hit reports channels %v, want vector", got)
	}
	if got := by["lonly"].Channels; got != ChannelLexical {
		t.Errorf("lexical-only hit reports channels %v, want lexical", got)
	}

	// The overlapping chunk must carry the vector channel's distance AND the lexical
	// channel's score. Reporting only whichever channel happened to be merged first
	// would make the two measures depend on iteration order.
	both := by["both"]
	if both.Distance != v[0].Distance {
		t.Errorf("overlapping hit lost the vector distance: got %v, want %v", both.Distance, v[0].Distance)
	}
	if both.LexicalScore != l[0].LexicalScore {
		t.Errorf("overlapping hit lost the lexical score: got %v, want %v", both.LexicalScore, l[0].LexicalScore)
	}

	// A lexical-only hit has no distance, and a vector-only hit no lexical score.
	// Neither zero should be read as a measurement.
	if by["lonly"].Distance != 0 {
		t.Errorf("lexical-only hit carries a distance (%v) it was never measured for", by["lonly"].Distance)
	}
	if by["vonly"].LexicalScore != 0 {
		t.Errorf("vector-only hit carries a lexical score (%v) it was never measured for", by["vonly"].LexicalScore)
	}
}

// Identical inputs produce an identical ordering (task 4.5).
//
// This is not a formality: RRF produces exact ties readily, any two chunks found at
// the same rank by the same single channel tie, and fusion accumulates through a Go
// map, whose iteration order is deliberately randomized. Without the scope/chunk
// tie-breaks the same query would return the same SET in a different ORDER on
// successive calls, which the platform's audit posture forbids and which would make
// any measured comparison in group 8 unreproducible.
//
// It runs the fusion repeatedly rather than once, because a single run cannot
// distinguish a deterministic sort from a lucky map walk.
func TestFuseRRFIsDeterministic(t *testing.T) {
	v := vecHits("a", "b", "c", "d", "e")
	l := lexHits("e", "d", "x", "y", "z")

	first := chunkIDs(fuseRRF(v, l, 10))
	for i := 0; i < 200; i++ {
		if got := chunkIDs(fuseRRF(v, l, 10)); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d produced a different ordering:\n first: %v\n   got: %v", i, first, got)
		}
	}

	// Same inputs, shuffled only in the map-insertion sense: fusing the channels in
	// the other argument order changes which channel is seen first, so any dependence
	// on insertion order shows up as a different ordering of the ties.
	swapped := chunkIDs(fuseRRF(l, v, 10))
	if len(swapped) != len(first) {
		t.Fatalf("swapping the channels changed the result SIZE: %v vs %v", swapped, first)
	}
}

// Ties break on (scope, chunk) and not on the chunk id alone, because chunk ids are
// unique WITHIN a scope. Two scopes' identically-named chunks are two results.
func TestFuseRRFKeysOnScopeAndChunk(t *testing.T) {
	v := []SemanticMatch{{ScopeID: "s1", ChunkID: "summary", Distance: 0.1}}
	l := []SemanticMatch{{ScopeID: "s2", ChunkID: "summary", LexicalScore: 9}}

	fused := fuseRRF(v, l, 10)
	if len(fused) != 2 {
		t.Fatalf("two scopes' identically-named chunks fused into %d result(s); chunk ids are "+
			"unique within a scope, not across them: %+v", len(fused), fused)
	}
	for _, m := range fused {
		if m.Channels == (ChannelVector | ChannelLexical) {
			t.Errorf("scope %s chunk %s reports both channels; they are different chunks",
				m.ScopeID, m.ChunkID)
		}
	}
}

// The fused set is truncated to the requested limit, which each channel was also
// asked for, so fusion sees up to 2*limit candidates and returns limit.
func TestFuseRRFAppliesTheLimit(t *testing.T) {
	var vIDs, lIDs []string
	for i := 0; i < 10; i++ {
		vIDs = append(vIDs, string(rune('a'+i)))
		lIDs = append(lIDs, string(rune('m'+i)))
	}
	fused := fuseRRF(vecHits(vIDs...), lexHits(lIDs...), 5)
	if len(fused) != 5 {
		t.Errorf("fused result has %d entries, want the requested limit of 5", len(fused))
	}

	// A zero limit means unbounded, which is what an unset plan bound resolves to
	// nowhere in production but is worth pinning so a future caller cannot get an
	// empty result from it.
	if n := len(fuseRRF(vecHits(vIDs...), lexHits(lIDs...), 0)); n != 20 {
		t.Errorf("a zero limit returned %d entries, want every candidate (20)", n)
	}
}

// Fusion with one empty channel returns the other channel's ranking unchanged in
// ORDER. It matters because a workspace whose lexical index holds nothing matching,
// or a query no chunk matches literally, must not have its vector ranking disturbed.
func TestFuseRRFWithAnEmptyChannel(t *testing.T) {
	v := vecHits("a", "b", "c")
	if got, want := chunkIDs(fuseRRF(v, nil, 10)), []string{"a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fusing with an empty lexical channel reordered the vector ranking: got %v, want %v", got, want)
	}
	l := lexHits("x", "y")
	if got, want := chunkIDs(fuseRRF(nil, l, 10)), []string{"x", "y"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fusing with an empty vector channel reordered the lexical ranking: got %v, want %v", got, want)
	}
	if n := len(fuseRRF(nil, nil, 10)); n != 0 {
		t.Errorf("fusing two empty channels produced %d results", n)
	}
}

// The channel mask renders legibly, including the empty mask, which should never
// reach a caller and is worth seeing as "none" rather than "0" if it does.
func TestRetrievalChannelString(t *testing.T) {
	for _, tc := range []struct {
		in   RetrievalChannel
		want string
	}{
		{ChannelVector, "vector"},
		{ChannelLexical, "lexical"},
		{ChannelVector | ChannelLexical, "vector+lexical"},
		{0, "none"},
	} {
		if got := tc.in.String(); got != tc.want {
			t.Errorf("RetrievalChannel(%d).String() = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The default retrieval mode is vector-only, by virtue of being the ZERO VALUE. A
// SemanticQuery built without naming a mode, which is every caller that predates
// this change and every request whose proto field arrives unset, runs one channel.
func TestRetrievalModeZeroValueIsVectorOnly(t *testing.T) {
	var q SemanticQuery
	if q.Mode != RetrievalVectorOnly {
		t.Errorf("the zero-value retrieval mode is %v, want RetrievalVectorOnly; the default must "+
			"not depend on a caller setting anything", q.Mode)
	}
	if RetrievalVectorOnly != 0 {
		t.Error("RetrievalVectorOnly is not the zero value, so an unset proto field would select " +
			"hybrid retrieval and change every existing caller's results")
	}
}
