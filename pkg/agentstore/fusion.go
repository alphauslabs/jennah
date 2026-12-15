package agentstore

import "sort"

// RetrievalMode selects which channels the semantic section runs
// (add-hybrid-retrieval).
//
// THE ZERO VALUE IS VECTOR-ONLY, and that is the whole backward-compatibility story
// rather than a convention: a caller that says nothing, a proto field that arrives
// unset, and a struct built before this type existed all resolve to exactly the
// behavior the platform had before hybrid retrieval. Flipping the default is a
// separate change carrying the `vector-memory` delta, justified by measurement.
type RetrievalMode uint8

const (
	// RetrievalVectorOnly ranks by exact cosine distance and runs no lexical
	// statement. The default.
	RetrievalVectorOnly RetrievalMode = iota
	// RetrievalHybrid runs both channels over one snapshot and fuses them by rank.
	RetrievalHybrid
	// RetrievalLexicalOnly runs only the lexical full-text channel over one
	// snapshot without requiring an embedding model or query vector.
	RetrievalLexicalOnly
)

// RetrievalChannel is a bitmask of the channels that found a chunk, carried on every
// result so a caller can tell WHY a chunk was recalled: semantic similarity, a
// literal term match, or both agreeing.
//
// A bitmask rather than a single value because "both channels found this" is the
// interesting case and the one a caller most wants to distinguish: agreement between
// two independent retrieval strategies is a stronger signal than either alone, and a
// single-valued field would force it to be encoded as a third pseudo-channel.
type RetrievalChannel uint8

const (
	// ChannelVector: found by cosine similarity.
	ChannelVector RetrievalChannel = 1 << iota
	// ChannelLexical: found by whole-word term match.
	ChannelLexical
)

// Has reports whether the mask includes c.
func (r RetrievalChannel) Has(c RetrievalChannel) bool { return r&c != 0 }

// String renders the mask for logs and operator output. The empty mask renders as
// "none", which should never appear on a returned result and is worth seeing plainly
// if it does.
func (r RetrievalChannel) String() string {
	switch {
	case r.Has(ChannelVector) && r.Has(ChannelLexical):
		return "vector+lexical"
	case r.Has(ChannelVector):
		return "vector"
	case r.Has(ChannelLexical):
		return "lexical"
	default:
		return "none"
	}
}

// rrfK damps the influence of the very top ranks in Reciprocal Rank Fusion: a
// chunk's contribution from one channel is 1/(rrfK + rank).
//
// IT IS A CONSTANT AND NOT A CALLER KNOB. Rank fusion was chosen partly because it
// needs no per-corpus tuning, and exposing k would give that back: every caller
// would face a parameter whose right value they cannot determine, and fusion behavior
// would become per-caller rather than one thing the platform can reason about and
// measure. 60 is the conventional value; if measurement argues for another, it changes
// here, once, for everyone.
const rrfK = 60

// fusedKey identifies a chunk across channels.
//
// It is (scope, chunk) and NOT the chunk id alone, because chunk ids are unique
// WITHIN a scope and not across them. Keying on the id alone would merge two
// different scopes' identically-named chunks into one fused result, silently, and
// most often for exactly the generic ids callers reuse across workspaces ("summary",
// "profile").
type fusedKey struct {
	scope string
	chunk string
}

// fuseRRF combines the two channels' rankings by Reciprocal Rank Fusion and returns
// the top `limit` results.
//
// RANKS, NOT SCORES. A cosine distance and a lexical relevance score are on
// incomparable scales whose distributions vary by workspace and by query, so any score
// combination needs normalization plus a weight, and any weight chosen centrally is
// wrong for some corpus. Rank fusion needs neither. It also absorbs the fact that
// Spanner's SCORE algorithm is versioned and improves over time: fusion consumes only
// the ORDER that score produces, so an upstream scorer change cannot shift fusion's
// behavior beyond the ordering it was always reading.
//
// A chunk found by only ONE channel stays eligible: it simply scores from one term
// instead of two. Requiring agreement would discard precisely the results hybrid
// retrieval exists to add: the rare identifier no embedding places well is, by
// construction, a lexical-only hit.
//
// Each input is assumed already ranked by its own channel (vector ascending by
// distance, lexical descending by score), which is what the statements' ORDER BY
// guarantees. Position in the slice IS the rank, 1-based.
//
// DEPTH: each channel contributes at most the results it was asked for, and the fused
// set is truncated to the same limit. So fusion sees up to 2*limit candidates and
// returns limit. Over-fetching deeper would change which chunks are eligible and is a
// ranking-quality question for the measurement in group 8, not a correctness one.
func fuseRRF(vector, lexical []SemanticMatch, limit int) []SemanticMatch {
	merged := make(map[fusedKey]*SemanticMatch, len(vector)+len(lexical))
	order := make([]fusedKey, 0, len(vector)+len(lexical))

	add := func(m SemanticMatch, rank int, channel RetrievalChannel) {
		k := fusedKey{scope: m.ScopeID, chunk: m.ChunkID}
		cur, ok := merged[k]
		if !ok {
			copied := m
			copied.Channels = channel
			copied.FusedScore = 1 / float64(rrfK+rank)
			merged[k] = &copied
			order = append(order, k)
			return
		}
		cur.Channels |= channel
		cur.FusedScore += 1 / float64(rrfK+rank)
		// Carry across whichever channel's score the other one does not have, so a
		// result found by both reports both measures rather than only the first
		// channel's.
		if channel.Has(ChannelLexical) {
			cur.LexicalScore = m.LexicalScore
		}
		if channel.Has(ChannelVector) {
			cur.Distance = m.Distance
		}
	}

	for i, m := range vector {
		add(m, i+1, ChannelVector)
	}
	for i, m := range lexical {
		add(m, i+1, ChannelLexical)
	}

	out := make([]SemanticMatch, 0, len(order))
	for _, k := range order {
		out = append(out, *merged[k])
	}
	// DETERMINISTIC ORDER. Fused score descending, then scope and chunk id ascending
	// as tie-breaks. The tie-breaks are not cosmetic: RRF produces exact ties readily
	// (any two chunks each found at the same rank by the same single channel tie), and
	// without them the order would depend on map iteration and the same query could
	// return the same set differently ordered. The platform's audit posture requires
	// that identical inputs produce an identical answer.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].FusedScore != out[j].FusedScore {
			return out[i].FusedScore > out[j].FusedScore
		}
		if out[i].ScopeID != out[j].ScopeID {
			return out[i].ScopeID < out[j].ScopeID
		}
		return out[i].ChunkID < out[j].ChunkID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
