package cognition

import (
	"context"
	"fmt"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Recalled is one existing memory the recall stage surfaced for a candidate.
//
// Ref is how the reconciliation prompt names it, and the model may name it back.
// The real id never goes to the model and never comes back from it: a decision that
// says "this supersedes m2" can only mean one of the rows this formation actually
// retrieved, whereas a decision naming a raw id would be a claim about the workspace
// that the platform would have to go and disprove. Refs make the model's reachable
// vocabulary exactly the set it was shown.
type Recalled struct {
	Ref  string
	ID   string
	Kind Kind
	Text string

	// ValidAt is when this memory's content began to hold, or NIL when the workspace
	// records none (fix-date-blind-reconcile).
	//
	// It is what lets reconciliation order two contradicting statements, and what the
	// commit stage checks the model's answer against. NIL is not "unknown, so be
	// careful": it means valid since the beginning of time, so anything may revise
	// it, which is how every memory behaved before this field existed. Every chunk
	// written before this change has NIL here and none can be backfilled.
	//
	// VALID-time, not the assertion timestamp, and the difference is the whole point.
	// Assertion time is when the platform stored the row, which equals world time
	// only for an agent forming memory as it goes; for a backfill every row asserts
	// at ingest and ordering by it says nothing.
	ValidAt *time.Time
}

// recall runs the recall stage: for each candidate, retrieve the semantically
// nearest existing memory in the scope.
//
// It goes through the ORDINARY clamped query path: the same handler function a
// caller's own `memory:query` reaches, with the request's identity in the context,
// so reconciliation judges against what the workspace actually holds, under the same
// clamp, with no privileged read. No model is involved here; this is the cheap
// stage between the two expensive ones.
//
// Per candidate rather than one query for the whole conversation, deliberately: a
// single embedding of a multi-topic exchange retrieves poorly for every topic in it,
// which is the reason extraction runs first at all.
// A relationship candidate ALSO recalls the graph, and that is not an
// embellishment: a revision may only retire a memory of its own kind, so without a
// graph recall the model would never be shown an edge and no relationship could
// ever be revised, and the contradicting-fact case is the whole reason supersession
// exists. The graph recall is anchored on the candidate's own derived source-entity
// id and narrowed to its relationship type, so what comes back is precisely the set
// of assertions the candidate could be contradicting ("lives in Tokyo" against
// "lives in Osaka"), not a general neighbourhood.
//
// THE QUERIES RUN CONCURRENTLY, AND THE REFERENCES ARE STILL ASSIGNED IN CANDIDATE
// ORDER (fix-concurrent-recall). Each recall is an exact scan of the whole
// workspace, so issuing them one at a time made the stage's latency the SUM of the
// scans: ~1.2-1.6 s per candidate at 100k chunks, which put a 64-candidate
// formation far past formationOverheadAllowance. The queries are independent reads
// (each was always its own snapshot), so overlapping them loses nothing.
//
// What reconciliation is shown must not depend on which query finished first, so
// this runs in two passes: fetch every response into its candidate's slot, then
// walk the slots in candidate order and hand out references exactly as the serial
// loop did. A single pass with a locked counter would number memories in
// completion order, and the same conversation could then present m3 as a different
// memory from one run to the next.
func (f *Formation) recall(ctx context.Context, scopeID string, cands []Candidate) (map[string][]Recalled, error) {
	resps := make([]*agentpb.QueryMemoryResponse, len(cands))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(recallConcurrency)
	for i, c := range cands {
		// A candidate with no text has nothing to recall by, and asking anyway is a
		// query the memory surface refuses, which would fail the WHOLE formation over
		// one item that validation rejects later regardless. Seen on Sonnet 5.5
		// through Bedrock (add-byo-formation-model): one empty item among real ones.
		// It goes to reconciliation with no neighbours and to the receipt as rejected.
		if strings.TrimSpace(c.Text) == "" {
			continue
		}
		req := f.recallRequest(scopeID, c)
		g.Go(func() error {
			resp, err := f.Query(gctx, req)
			if err != nil {
				return fmt.Errorf("cognition: recall for candidate %s: %w", c.Ref, err)
			}
			resps[i] = resp
			return nil
		})
	}
	// Wait returns the FIRST failure, not the cancellations it caused in the
	// queries still in flight, so the error names the candidate whose query actually
	// failed. No reconciliation runs on a partial recall.
	if err := g.Wait(); err != nil {
		return nil, err
	}

	out := make(map[string][]Recalled, len(cands))
	seen := 0
	nextRef := func() string {
		r := fmt.Sprintf("m%d", seen)
		seen++
		return r
	}
	for i, c := range cands {
		resp := resps[i]
		var got []Recalled
		for _, m := range resp.GetSemantic().GetMatches() {
			got = append(got, Recalled{
				Ref:     nextRef(),
				ID:      m.GetChunkId(),
				Kind:    KindFact,
				Text:    m.GetRawContent(),
				ValidAt: validAtOf(m.GetValidAt()),
			})
		}
		for _, row := range resp.GetGraph().GetRows() {
			r, ok := recalledEdge(row, nextRef)
			if !ok {
				continue
			}
			got = append(got, r)
		}
		out[c.Ref] = got
	}
	return out, nil
}

// recallConcurrency bounds how many of ONE formation's recall queries are in flight
// at once.
//
// Sized from the 100k-chunk measurements (notes/pricing-and-cost-model.md section
// 12): 8 concurrent scans took 4.1 s wall on a 200 PU instance against ~12.5 s
// serial, and 1.0 s on 1000 PU against ~4.7 s. Past 8, 200 PU is CPU-bound (64 at
// once took 46 s), so a larger bound mostly lets one formation crowd out every
// other tenant's queries on a shared instance without finishing much sooner. A
// typical formation (~4 candidates) never reaches it.
//
// A constant rather than a Limits field because nothing configures Limits: every
// production path takes DefaultLimits, and New replaces the whole struct when any
// field is zero, so a new field would need that rule changed for a value nobody sets.
const recallConcurrency = 8

// recallRequest builds one candidate's recall query: semantic always, plus a one-hop
// graph query for a relationship candidate.
func (f *Formation) recallRequest(scopeID string, c Candidate) *agentpb.QueryMemoryRequest {
	req := &agentpb.QueryMemoryRequest{
		ScopeId: scopeID,
		Semantic: &agentpb.SemanticQuery{
			QueryText: c.Text,
			Limit:     int32(f.Limits.RecallPerCandidate),
		},
	}
	if c.Kind == KindRelationship {
		req.Graph = &agentpb.GraphQuery{
			Start: &agentpb.GraphNodeMatch{Filters: []*agentpb.PropertyFilter{{
				// NodeId, not Label: the derived entity id is exact, where a label
				// match would drag in every entity that happens to share a name.
				// The filter key allowlist admits exactly NodeId and Label.
				Key:   "NodeId",
				Value: structpb.NewStringValue(c.SourceID),
			}}},
			Steps: []*agentpb.GraphStep{{
				RelationshipType: c.Type,
				Direction:        agentpb.GraphDirection_GRAPH_DIRECTION_OUTGOING,
			}},
			Limit: int32(f.Limits.RecallPerCandidate),
		}
	}
	return req
}

// recalledEdge reads one graph row from a single-hop traversal into a Recalled.
//
// The row is a schemaless map keyed by the traversal's own aliases (n0/e0/n1), so
// a row missing what this needs is SKIPPED rather than guessed at: a half-read edge
// would become a revision that retires the wrong assertion.
func recalledEdge(row *structpb.Struct, nextRef func() string) (Recalled, bool) {
	fields := row.GetFields()
	str := func(k string) string { return fields[k].GetStringValue() }
	edgeID := str("e0_id")
	if edgeID == "" {
		return Recalled{}, false
	}
	return Recalled{
		Ref:  nextRef(),
		ID:   edgeID,
		Kind: KindRelationship,
		Text: fmt.Sprintf("%s -[%s]-> %s", str("n0_label"), str("e0_type"), str("n1_label")),
		// The traversal returns the edge's valid-time start as an RFC 3339 string,
		// because a graph row is a schemaless map that carries no time type. An
		// absent or unparsable value leaves this nil, which reads as valid since the
		// beginning of time: the same tolerance the store's own temporal predicates
		// apply, and the safe direction, since nil permits a revision rather than
		// refusing one on a value nobody could read.
		ValidAt: parseGraphValidAt(str(graphEdgeValidAtKey)),
	}, true
}

// graphEdgeValidAtKey is the row key holding the first hop's edge valid-time start.
// Recall issues a ONE-HOP traversal anchored on the candidate's own source entity,
// so e0 is the only edge in the row and there is no second hop to read.
const graphEdgeValidAtKey = "e0_valid_at"

// validAtOf narrows a protobuf timestamp to the package's nil-means-unrecorded
// convention. An unset timestamp and an invalid one both mean "no start recorded",
// because neither can be compared against a conversation's date.
func validAtOf(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil || ts.CheckValid() != nil {
		return nil
	}
	t := ts.AsTime()
	return &t
}

// parseGraphValidAt reads the RFC 3339 rendering the store puts in a graph row.
// An empty or malformed value is nil rather than an error: a traversal row is
// decoded field by field and a half-read edge is already skipped upstream, so the
// only thing a parse failure could add here is refusing a revision on the strength
// of an unreadable timestamp.
func parseGraphValidAt(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil
	}
	return &t
}
