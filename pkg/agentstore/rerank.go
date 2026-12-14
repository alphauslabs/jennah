package agentstore

import (
	"context"
	"errors"
	"sort"
)

// Reranking: the optional final stage over the semantic section's candidate set
// (add-retrieval-reranking).
//
// WHY IT LIVES BEHIND AN INTERFACE HERE. The store is otherwise a pure Spanner
// layer, and reranking is an external model round-trip, which is exactly the kind
// of dependency it has no business owning. It sits here anyway because the stage
// has to run where the candidate set exists: fusion happens inside QueryMemory,
// the reranked set has to be truncated to the caller's limit before metadata is
// attached, and a service-layer version would have to re-implement all of that
// against a result it had already been handed. The interface is how the store
// gets the capability without the lifecycle: the app supplies an implementation,
// the store calls it, and every test here supplies a fake.
//
// It is ALSO what makes the stage measurable. `jennah longmemeval` drives this
// store directly rather than going through the gateway, so a reranker wired only
// into the service layer could not be measured on the corpus the decision to keep
// it rests on.

// rerankCandidateDepth is how many candidates the semantic channel retrieves when
// reranking is on, before the reranked set is cut to the caller's limit.
//
// MEASURED, NOT CHOSEN (2026-09-06, notes/measurements/longmemeval-2026-09-06-depth-oracle.json).
// cover@N bounds the best cover@10 any reranker could reach from N candidates,
// because a reranker can only promote what retrieval already returned. On 90
// LongMemEval questions: 88.9% at 10, 96.7% at 30, 98.9% at 50, and 98.9% at 100.
// So 50 is where the ceiling saturates on that corpus, and the nine questions
// between 88.9% and 98.9% are the entire opportunity this stage is being built for.
//
// Reranking only the caller's own limit would reorder the same chunks and cannot
// move coverage at all, which is why the depth is deliberately wider than the
// limit rather than equal to it.
//
// It is a platform constant and not a caller knob, on the same grounds that keep
// RRF's k constant: a knob whose right value a caller cannot determine is not a
// feature. This measurement is how the platform determines it.
const rerankCandidateDepth = 50

// ErrRerankUnavailable is returned when a request opts into reranking and the
// stage cannot be served: no reranker is configured for the workspace's region,
// or the reranking call itself failed.
//
// REFUSAL IS THE CONTRACT, not a fallback. An unreranked result is not a degraded
// result a caller could detect; it is an ordinary result, with no field to inspect
// and nothing distinguishing it from a reranked one. A caller who asked for a
// quality guarantee and silently received a plain ranking would have been told
// something untrue with no way to discover it, so the request fails instead.
var ErrRerankUnavailable = errors.New("reranking is not available for this region")

// ErrRerankNeedsQueryText is returned when reranking is requested without query
// text. A reranker scores CONTENT against a QUERY, and a precomputed embedding
// carries no words to score against, exactly as the lexical channel cannot match
// words it was never given.
var ErrRerankNeedsQueryText = errors.New("reranking requires query_text")

// RerankRecord is one candidate handed to the reranker.
type RerankRecord struct {
	// ID identifies the record in the response. Scope-qualified by the caller,
	// because chunk ids are unique within a scope and not across scopes, and a
	// multi-scope candidate set would otherwise collide two different chunks onto
	// one id and silently drop a result.
	ID      string
	Content string
}

// RerankScore is one scored record coming back.
type RerankScore struct {
	ID    string
	Score float64
	// Truncated reports that the reranker saw only a prefix of this record's
	// content, because it exceeded the model's per-record token limit. Surfaced all
	// the way to the caller rather than dropped: a result ranked on its first N
	// tokens is the same "you cannot tell from the outside" defect that makes an
	// unreranked result a refusal, and reporting is what makes it visible.
	Truncated bool
}

// Reranker scores candidate records against a query for the data plane at dbPath.
//
// dbPath rather than a region id, because that is what QueryMemory has and what
// every other per-region resolution in this store keys on. The implementation maps
// it to the configured endpoint and refuses when there is none, which is where
// "never borrow another region's endpoint" is enforced.
type Reranker interface {
	Rerank(ctx context.Context, dbPath, query string, recs []RerankRecord) ([]RerankScore, error)
}

// SetReranker installs the reranking stage. Called once at startup from the
// resolved config; leaving it unset means every request that opts into reranking
// is refused, which is the correct behaviour for a deployment that configured no
// reranker rather than a reason to serve those requests unreranked.
func (s *Store) SetReranker(r Reranker) { s.reranker = r }

// rerankDepth is how many candidates to retrieve for a request that will be
// reranked. It never returns less than the caller's effective limit: retrieving
// fewer rows than the caller asked to receive would make reranking lose results
// rather than reorder them.
func rerankDepth(effectiveLimit int64) int64 {
	if effectiveLimit > rerankCandidateDepth {
		return effectiveLimit
	}
	return rerankCandidateDepth
}

// rerankMatches reorders matches by the reranker's score and cuts the result to
// limit. multi says whether chunk ids need scope qualification to be unique.
//
// Any failure returns ErrRerankUnavailable rather than the original ordering, for
// the reason on that error.
func rerankMatches(ctx context.Context, r Reranker, dbPath, query string, matches []SemanticMatch, limit int64, multi bool) ([]SemanticMatch, error) {
	if r == nil {
		return nil, ErrRerankUnavailable
	}
	if len(matches) == 0 {
		return matches, nil
	}
	recs := make([]RerankRecord, 0, len(matches))
	for _, m := range matches {
		recs = append(recs, RerankRecord{ID: rerankRecordID(m, multi), Content: m.RawContent})
	}
	scores, err := r.Rerank(ctx, dbPath, query, recs)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]RerankScore, len(scores))
	for _, sc := range scores {
		byID[sc.ID] = sc
	}
	// A reranker that dropped or invented ids is not serving this request, and
	// ranking the remainder would return a set the caller cannot tell from a
	// complete one. Refuse rather than paper over it.
	//
	// This is the failure mode the Ranking API was preferred FOR: a generative
	// reranker parses an ordering out of prose and can do exactly this, where a
	// purpose-built scorer returns a score per record. The check stays regardless,
	// because "the response covered every record" is cheap to verify and expensive
	// to assume.
	out := make([]SemanticMatch, 0, len(matches))
	for _, m := range matches {
		sc, ok := byID[rerankRecordID(m, multi)]
		if !ok {
			return nil, ErrRerankUnavailable
		}
		m.RerankScore = sc.Score
		m.RerankTruncated = sc.Truncated
		out = append(out, m)
	}
	// Descending by score: higher is more relevant, OPPOSITE to Distance. Stable, so
	// records the reranker scored equally keep the retrieval ordering rather than an
	// arbitrary one, which keeps an identical request's result identical.
	sort.SliceStable(out, func(i, j int) bool { return out[i].RerankScore > out[j].RerankScore })
	if limit > 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

// rerankRecordID builds the id the reranker echoes back. Scope-qualified in the
// multi-scope case because chunk ids are unique only within a scope; two scopes
// holding the same chunk id would otherwise map onto one record and lose a result.
func rerankRecordID(m SemanticMatch, multi bool) string {
	if !multi {
		return m.ChunkID
	}
	return m.ScopeID + "\x00" + m.ChunkID
}
