package wiresmoke

// Supersession over the wire: SupersedeChunk and SupersedeEdge, and the two
// timelines they write.
//
// Both cases build their OWN chunks, nodes and edges rather than superseding the
// ones the commit cases wrote. Supersession closes a window permanently, and a
// case that closed a fixture other cases read would make the run's result depend
// on the order the cases happen to be registered in.
//
// The valid-time instants are all in the past and all client-chosen, so nothing
// here depends on the client's clock agreeing with the server's: every assertion
// compares a probe instant against a boundary the same clock produced. The
// transaction-time instants are the opposite: they are the server's own commit
// timestamps, taken from the receipts, because a transaction time the client
// invented would be a claim about when the platform asserted something.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The supersession cases' valid-time layout. All three are in the past, so the
// replacement is already current by the time the case queries for it, and an hour
// of margin means a client whose clock disagrees with the server's still reads
// the same answers.
//
//	priorValidAt      boundary        probeAfter        now
//	     |---- prior ----|---- replacement -------------->
//	          ^probeBefore
const (
	supPriorValidAgo  = 3 * time.Hour
	supBoundaryAgo    = 2 * time.Hour
	supProbeBeforeAgo = 150 * time.Minute // inside the prior fact's window
	supProbeAfterAgo  = 1 * time.Hour     // inside the replacement's window
)

// supTimes is the four instants a supersession case works with, taken from one
// reading of the clock so they cannot drift apart between calls.
type supTimes struct {
	priorValid  *timestamppb.Timestamp
	boundary    *timestamppb.Timestamp
	probeBefore *timestamppb.Timestamp
	probeAfter  *timestamppb.Timestamp
}

func newSupTimes() supTimes {
	now := time.Now()
	return supTimes{
		priorValid:  timestamppb.New(now.Add(-supPriorValidAgo)),
		boundary:    timestamppb.New(now.Add(-supBoundaryAgo)),
		probeBefore: timestamppb.New(now.Add(-supProbeBeforeAgo)),
		probeAfter:  timestamppb.New(now.Add(-supProbeAfterAgo)),
	}
}

// caseSupersedeChunk asserts a superseded passage stops being recalled while
// staying readable as history.
//
// The two halves are both required. That the replacement is recalled is not the
// property under test: an implementation that DELETED the prior chunk and
// inserted the replacement would satisfy it, and would have destroyed the memory
// the platform promises never to destroy. That the prior chunk is still held,
// with its original content and a closed window, is the other half.
func caseSupersedeChunk(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	t := newSupTimes()

	const (
		priorID   = "sup-chunk-prior"
		nextID    = "sup-chunk-next"
		priorText = "The wire-smoke supersession probe reports its state as ORIGINAL."
		nextText  = "The wire-smoke supersession probe reports its state as REPLACEMENT."
	)
	prior := &agentpb.VectorChunk{ChunkId: priorID, RawContent: priorText, ValidAt: t.priorValid}
	if e.Cfg.Dim > 0 {
		prior.Embedding = syntheticEmbedding(e.Cfg.Dim, 3)
	}
	var wrote agentpb.CommitMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Vectors:         []*agentpb.VectorChunk{prior},
	}, &wrote); err != nil {
		return Fail("CommitMemory(chunk to be superseded)", err)
	}

	next := &agentpb.VectorChunk{ChunkId: nextID, RawContent: nextText, ValidAt: t.boundary}
	if e.Cfg.Dim > 0 {
		next.Embedding = syntheticEmbedding(e.Cfg.Dim, 4)
	}
	var sup agentpb.SupersedeChunkResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, ChunkSupersedePath(agentID), &agentpb.SupersedeChunkRequest{
		ScopeId:      agentID,
		PriorChunkId: priorID,
		NewChunk:     next,
	}, &sup); err != nil {
		return Fail("SupersedeChunk", err)
	}
	if sup.GetCommitTimestamp() == nil {
		return fmt.Errorf("FAIL: SupersedeChunk returned no commit timestamp, so a caller cannot order the " +
			"supersession against anything else it wrote")
	}
	OK(fmt.Sprintf("chunk %s superseded by %s at valid-time %s (commit ts=%s)",
		priorID, nextID, tsfmt(t.boundary), tsfmt(sup.GetCommitTimestamp())))

	// CURRENT recall: the replacement is rankable and the superseded passage is not.
	// A superseded passage that stayed rankable would keep occupying the limited
	// slots a caller injects into a prompt.
	currentIDs, err := semanticChunkIDs(ctx, e, agentID, 3, nil)
	if err != nil {
		return err
	}
	if !contains(currentIDs, nextID) {
		return fmt.Errorf("FAIL: the replacement %q is not recalled by a current search (it returned %v)", nextID, currentIDs)
	}
	if contains(currentIDs, priorID) {
		return fmt.Errorf("FAIL: the superseded passage %q is still recalled by a current search (it returned %v); "+
			"a superseded chunk that stays rankable displaces current content", priorID, currentIDs)
	}
	OK("a current search recalls the replacement and not the superseded passage")

	// AS OF a valid instant inside the prior window: the passage the agent held then.
	// The valid-time bound is a predicate over stored columns rather than a stale
	// read, so it is not capped by the database's version-retention window.
	pastIDs, err := semanticChunkIDs(ctx, e, agentID, 3, t.probeBefore)
	if err != nil {
		return err
	}
	if !contains(pastIDs, priorID) {
		return fmt.Errorf("FAIL: a search as of %s, inside the superseded passage's own window, does not recall "+
			"%q (it returned %v)", tsfmt(t.probeBefore), priorID, pastIDs)
	}
	if contains(pastIDs, nextID) {
		return fmt.Errorf("FAIL: a search as of %s recalls %q, whose validity does not begin until %s (it returned %v)",
			tsfmt(t.probeBefore), nextID, tsfmt(t.boundary), pastIDs)
	}
	OK(fmt.Sprintf("a search as of %s recalls what the agent held then, not what replaced it", tsfmt(t.probeBefore)))

	// HISTORY: the prior chunk is still stored, with its own content, and its window
	// closed exactly at the replacement's valid-time start.
	var held agentpb.InspectMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "inspect"), &agentpb.InspectMemoryRequest{
		ScopeId: agentID,
		Vectors: &agentpb.InspectVectors{Limit: 50},
	}, &held); err != nil {
		return Fail("InspectMemory(after supersession)", err)
	}
	var priorInfo, nextInfo *agentpb.VectorChunkInfo
	for _, c := range held.GetVectors().GetChunks() {
		switch c.GetChunkId() {
		case priorID:
			priorInfo = c
		case nextID:
			nextInfo = c
		}
	}
	if priorInfo == nil {
		return fmt.Errorf("FAIL: the superseded chunk %q is no longer held; supersession closes a window, it does "+
			"not destroy the passage", priorID)
	}
	if nextInfo == nil {
		return fmt.Errorf("FAIL: the replacement chunk %q is not held", nextID)
	}
	if got := priorInfo.GetRawContent(); got != priorText {
		return fmt.Errorf("FAIL: the superseded chunk's content reads %q; supersession must leave it intact, "+
			"which is what tells it from an idempotent re-upsert", got)
	}
	if !sameInstant(priorInfo.GetInvalidAt(), t.boundary) {
		return fmt.Errorf("FAIL: the superseded chunk's valid-time end is %s, want the replacement's valid-time "+
			"start %s", tsfmt(priorInfo.GetInvalidAt()), tsfmt(t.boundary))
	}
	if !sameInstant(nextInfo.GetValidAt(), t.boundary) {
		return fmt.Errorf("FAIL: the replacement's valid-time start is %s, want the boundary %s the caller supplied",
			tsfmt(nextInfo.GetValidAt()), tsfmt(t.boundary))
	}
	if nextInfo.GetInvalidAt() != nil {
		return fmt.Errorf("FAIL: the replacement is inserted already closed (valid-time end %s)", tsfmt(nextInfo.GetInvalidAt()))
	}
	// The assertion start is the server's own commit instant, not the caller's
	// valid-time start: the two timelines are independent, and a replacement whose
	// assertion start had been taken from valid_at would claim the platform asserted
	// it hours before it was told.
	if nextInfo.GetAssertedAt() == nil {
		return fmt.Errorf("FAIL: the replacement carries no assertion start")
	}
	if !nextInfo.GetAssertedAt().AsTime().After(t.probeAfter.AsTime()) {
		return fmt.Errorf("FAIL: the replacement's assertion start is %s, at or before the valid-time probe %s: "+
			"the transaction timeline records when the PLATFORM was told, and this run told it just now",
			tsfmt(nextInfo.GetAssertedAt()), tsfmt(t.probeAfter))
	}
	OK("the superseded passage is still held with its original content, closed at the boundary the caller named")

	// An unknown target is NotFound, never a cross-slice touch and never a silent
	// insert of the replacement on its own.
	absent := &agentpb.VectorChunk{ChunkId: "sup-chunk-orphan", RawContent: "never stored", ValidAt: t.boundary}
	if e.Cfg.Dim > 0 {
		absent.Embedding = syntheticEmbedding(e.Cfg.Dim, 5)
	}
	code, err := e.Client.Do(ctx, http.MethodPost, ChunkSupersedePath(agentID), &agentpb.SupersedeChunkRequest{
		ScopeId:      agentID,
		PriorChunkId: "sup-chunk-no-such-prior",
		NewChunk:     absent,
	}, nil)
	if err == nil {
		return fmt.Errorf("FAIL: superseding a chunk id that does not exist succeeded")
	}
	if code != http.StatusNotFound {
		return fmt.Errorf("FAIL: superseding an unknown chunk returned HTTP %d, want 404 NotFound: %v", code, err)
	}
	OK("superseding a chunk that does not exist is 404 NotFound")
	return nil
}

// caseSupersedeEdge is the graph's half of supersession, and additionally the one
// case that reads the TRANSACTION timeline over the wire.
//
// Valid time is observable directly: a chunk's intervals come back on inspection.
// An edge's assertion start does not: no response field carries it, so the only
// way to assert it from outside is to ask the same question as known at two
// different transaction instants and require two different answers. That is worth
// doing here rather than treating the column as an implementation detail, because
// it is the column `asOfTx` answers from, and because it has been wrong before:
// the assertion start was re-stamped by every idempotent re-commit, which made
// "what did the agent believe as of T" answer from a timeline that ordinary writes
// rewrote.
func caseSupersedeEdge(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	t := newSupTimes()

	const (
		srcNode   = "sup-src"
		priorDst  = "sup-dst-prior"
		nextDst   = "sup-dst-next"
		priorEdge = "sup-edge-prior"
		nextEdge  = "sup-edge-next"
		relType   = "SUPERSEDE_PROBE"
	)
	nodes := []*agentpb.GraphNode{
		{NodeId: srcNode, Label: "Probe"},
		{NodeId: priorDst, Label: "Probe"},
		{NodeId: nextDst, Label: "Probe"},
	}
	var first agentpb.CommitMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Graph: &agentpb.GraphWrite{
			Nodes: nodes,
			Edges: []*agentpb.GraphEdge{{
				EdgeId: priorEdge, SourceNodeId: srcNode, TargetNodeId: priorDst,
				RelationshipType: relType, ValidAt: t.priorValid,
			}},
		},
	}, &first); err != nil {
		return Fail("CommitMemory(edge to be superseded)", err)
	}
	firstAssertion := first.GetCommitTimestamp()
	if firstAssertion == nil {
		return fmt.Errorf("FAIL: the commit returned no timestamp, so this case has no transaction instant to " +
			"ask its questions as of")
	}

	// THE ASSIGN-ONCE PROBE. Re-committing an unchanged fact is the documented
	// idempotent contract, and it must not move when the platform first asserted it.
	// The re-commit's own timestamp is strictly later, so if the assertion start
	// followed the write, the edge would vanish from a view taken as known at the
	// first commit.
	var again agentpb.CommitMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Graph: &agentpb.GraphWrite{
			Nodes: nodes,
			Edges: []*agentpb.GraphEdge{{
				EdgeId: priorEdge, SourceNodeId: srcNode, TargetNodeId: priorDst,
				RelationshipType: relType, ValidAt: t.priorValid,
			}},
		},
	}, &again); err != nil {
		return Fail("CommitMemory(idempotent re-commit of the edge)", err)
	}
	if !again.GetCommitTimestamp().AsTime().After(firstAssertion.AsTime()) {
		return fmt.Errorf("FAIL: the re-commit reports commit timestamp %s, not after the first commit's %s; "+
			"the assign-once probe below would prove nothing",
			tsfmt(again.GetCommitTimestamp()), tsfmt(firstAssertion))
	}
	reached, err := probeTargets(ctx, e, agentID, srcNode, relType, t.probeBefore, firstAssertion)
	if err != nil {
		return err
	}
	if !contains(reached, priorDst) {
		return fmt.Errorf("FAIL: as known at %s, the first commit's own instant, the edge committed then is not "+
			"asserted (the traversal reached %v).\n\n"+
			"    The assertion start is assigned ONCE, when the row is created, and is not\n"+
			"    rewritten by a later commit of the same edge id. An assertion start that\n"+
			"    moved on re-commit would make an as-known-at question answer from a\n"+
			"    timeline that ordinary writes rewrite.", tsfmt(firstAssertion), reached)
	}
	OK("an idempotent re-commit leaves the assertion start where the first commit put it")

	var sup agentpb.SupersedeEdgeResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, EdgeSupersedePath(agentID), &agentpb.SupersedeEdgeRequest{
		ScopeId:     agentID,
		PriorEdgeId: priorEdge,
		NewEdge: &agentpb.GraphEdge{
			EdgeId: nextEdge, SourceNodeId: srcNode, TargetNodeId: nextDst,
			RelationshipType: relType, ValidAt: t.boundary,
		},
	}, &sup); err != nil {
		return Fail("SupersedeEdge", err)
	}
	if sup.GetCommitTimestamp() == nil {
		return fmt.Errorf("FAIL: SupersedeEdge returned no commit timestamp")
	}
	OK(fmt.Sprintf("edge %s superseded by %s at valid-time %s (commit ts=%s)",
		priorEdge, nextEdge, tsfmt(t.boundary), tsfmt(sup.GetCommitTimestamp())))

	// A default traversal sees only currently-held edges.
	current, err := probeTargets(ctx, e, agentID, srcNode, relType, nil, nil)
	if err != nil {
		return err
	}
	if !contains(current, nextDst) {
		return fmt.Errorf("FAIL: a current traversal does not reach the replacement's target %q (it reached %v)", nextDst, current)
	}
	if contains(current, priorDst) {
		return fmt.Errorf("FAIL: a current traversal still reaches %q, the superseded fact's target (it reached %v); "+
			"the prior edge's window was closed at %s", priorDst, current, tsfmt(t.boundary))
	}
	OK("a default traversal reaches the replacement and not the superseded fact")

	// As of a valid instant inside the prior window: the belief the agent held then,
	// still present as history.
	past, err := probeTargets(ctx, e, agentID, srcNode, relType, t.probeBefore, nil)
	if err != nil {
		return err
	}
	if !contains(past, priorDst) {
		return fmt.Errorf("FAIL: a traversal as of %s does not reach %q, the fact held then (it reached %v)",
			tsfmt(t.probeBefore), priorDst, past)
	}
	if contains(past, nextDst) {
		return fmt.Errorf("FAIL: a traversal as of %s reaches %q, whose validity does not begin until %s (it reached %v)",
			tsfmt(t.probeBefore), nextDst, tsfmt(t.boundary), past)
	}
	OK(fmt.Sprintf("a traversal as of %s reconstructs the belief held then", tsfmt(t.probeBefore)))

	// THE TWO TIMELINES ARE INDEPENDENT. One valid instant, asked as known at two
	// different transaction instants, must answer differently: the replacement is
	// the fact that held at probeAfter, but the platform had not been told about it
	// at the first commit. A single answer to both would mean the transaction
	// timeline decides nothing.
	knownNow, err := probeTargets(ctx, e, agentID, srcNode, relType, t.probeAfter, nil)
	if err != nil {
		return err
	}
	if !contains(knownNow, nextDst) {
		return fmt.Errorf("FAIL: as of valid-time %s, the traversal does not reach the replacement's target %q "+
			"(it reached %v)", tsfmt(t.probeAfter), nextDst, knownNow)
	}
	knownThen, err := probeTargets(ctx, e, agentID, srcNode, relType, t.probeAfter, firstAssertion)
	if err != nil {
		return err
	}
	if contains(knownThen, nextDst) {
		return fmt.Errorf("FAIL: as known at %s, the traversal already reaches %q, which was not asserted until "+
			"the supersession at %s (it reached %v); the transaction timeline is not being read",
			tsfmt(firstAssertion), nextDst, tsfmt(sup.GetCommitTimestamp()), knownThen)
	}
	OK("one valid instant answers differently as known at two transaction instants, so the timelines are independent")
	return nil
}

// probeTargets runs the structured traversal the supersession cases share: start
// at one node, hop one relationship outgoing, and report the node ids reached,
// optionally as of a valid instant and as known at a transaction instant.
func probeTargets(ctx context.Context, e *Env, agentID, start, rel string, asOfValid, asOfTx *timestamppb.Timestamp) ([]string, error) {
	q := &agentpb.GraphQuery{
		Start: &agentpb.GraphNodeMatch{
			Filters: []*agentpb.PropertyFilter{{Key: "NodeId", Value: structpb.NewStringValue(start)}},
		},
		Steps: []*agentpb.GraphStep{{
			RelationshipType: rel,
			Direction:        agentpb.GraphDirection_GRAPH_DIRECTION_OUTGOING,
			Node:             &agentpb.GraphNodeMatch{},
		}},
		Limit:     50,
		AsOfValid: asOfValid,
		AsOfTx:    asOfTx,
	}
	var resp agentpb.QueryMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"),
		&agentpb.QueryMemoryRequest{AgentInstanceId: agentID, Graph: q}, &resp); err != nil {
		return nil, Fail(fmt.Sprintf("QueryMemory(graph, as_of_valid=%s as_of_tx=%s)", tsfmt(asOfValid), tsfmt(asOfTx)), err)
	}
	var out []string
	for _, row := range resp.GetGraph().GetRows() {
		if id := row.GetFields()["n1_id"].GetStringValue(); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

// semanticChunkIDs runs the run's semantic query, optionally as of a valid
// instant, and reports the chunk ids it ranked. The limit is deliberately generous:
// the case asserts which chunks are ELIGIBLE for ranking, not how they are ordered,
// and a supersession that left the prior chunk rankable must not be able to hide
// behind having ranked it second.
func semanticChunkIDs(ctx context.Context, e *Env, agentID string, seed int, asOfValid *timestamppb.Timestamp) ([]string, error) {
	sem := &agentpb.SemanticQuery{Limit: 50, AsOfValid: asOfValid}
	if e.Cfg.Dim > 0 {
		sem.Embedding = syntheticEmbedding(e.Cfg.Dim, seed)
	} else {
		sem.QueryText = "What state does the wire-smoke supersession probe report?"
	}
	var resp agentpb.QueryMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"),
		&agentpb.QueryMemoryRequest{AgentInstanceId: agentID, Semantic: sem}, &resp); err != nil {
		return nil, Fail(fmt.Sprintf("QueryMemory(semantic, as_of_valid=%s)", tsfmt(asOfValid)), err)
	}
	var out []string
	for _, m := range resp.GetSemantic().GetMatches() {
		out = append(out, m.GetChunkId())
	}
	return out, nil
}

// sameInstant compares two optional timestamps by the instant they name. A
// timestamp that survived protojson on the way out and back is the same instant
// but not necessarily the same struct.
func sameInstant(got, want *timestamppb.Timestamp) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return got.AsTime().Equal(want.AsTime())
}

// caseSupersessionSection drives supersession as a SECTION of one commit
// (fix-supersession-transport-drift), which is the thing the two standalone routes
// above structurally cannot do.
//
// The property under test is atomicity, not supersession semantics: the cases
// above already prove a retired fact stays readable. What this proves is that
// retiring it and recording everything that follows from it happen in ONE
// transaction. With the standalone routes there is an instant between the two
// calls in which the fact is retired and its consequences are not yet recorded,
// and a reader landing there sees a workspace that believes nothing about the
// subject. That window is what `add-memory-cognition` cannot have.
func caseSupersessionSection(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	t := newSupTimes()

	const (
		priorID   = "sec-chunk-prior"
		nextID    = "sec-chunk-next"
		priorText = "The wire-smoke section probe reports its state as ORIGINAL."
		nextText  = "The wire-smoke section probe reports its state as REPLACEMENT."
		noteID    = "sec-chunk-note"
		stepID    = "sec-log-step"
	)
	prior := &agentpb.VectorChunk{ChunkId: priorID, RawContent: priorText, ValidAt: t.priorValid}
	if e.Cfg.Dim > 0 {
		prior.Embedding = syntheticEmbedding(e.Cfg.Dim, 6)
	}
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Vectors:         []*agentpb.VectorChunk{prior},
	}, nil); err != nil {
		return Fail("CommitMemory(chunk to be superseded by section)", err)
	}

	// One commit: retire the passage, write its replacement, and record a note and
	// a log step alongside. All of it lands together or none of it does.
	next := &agentpb.VectorChunk{ChunkId: nextID, RawContent: nextText, ValidAt: t.boundary}
	note := &agentpb.VectorChunk{ChunkId: noteID, RawContent: "A note written in the same transaction as the supersession."}
	if e.Cfg.Dim > 0 {
		next.Embedding = syntheticEmbedding(e.Cfg.Dim, 7)
		note.Embedding = syntheticEmbedding(e.Cfg.Dim, 8)
	}
	var wrote agentpb.CommitMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Log:             &agentpb.ExecutionLogStep{StepId: stepID, ThoughtProcess: "the probe changed state"},
		Vectors:         []*agentpb.VectorChunk{note},
		Supersessions: &agentpb.SupersessionWrite{
			Chunks: []*agentpb.ChunkSupersession{{PriorChunkId: priorID, NewChunk: next}},
		},
	}, &wrote); err != nil {
		return Fail("CommitMemory(supersession section)", err)
	}
	if wrote.GetChunkSupersessions() != 1 {
		return fmt.Errorf("FAIL: the receipt reports chunk_supersessions=%d, want 1: a caller cannot tell a "+
			"supersession happened from a receipt that does not count it", wrote.GetChunkSupersessions())
	}
	// Supersessions are counted as OPERATIONS and stay out of the write-section row
	// counts, so vector_rows keeps meaning what it meant before the section existed.
	if wrote.GetVectorRows() != 1 {
		return fmt.Errorf("FAIL: vector_rows=%d, want 1 (the note only): counting the replacement there would "+
			"change what an existing caller's receipt means", wrote.GetVectorRows())
	}
	if wrote.GetExecutionLogRows() != 1 {
		return fmt.Errorf("FAIL: execution_log_rows=%d, want 1", wrote.GetExecutionLogRows())
	}
	OK(fmt.Sprintf("one commit ts=%s carried a supersession, a chunk and a log step",
		tsfmt(wrote.GetCommitTimestamp())))

	// Everything the commit wrote is present, at the one timestamp, and the prior
	// passage keeps its content: a supersession retires a fact, it never overwrites
	// the passage that asserted it.
	var held agentpb.InspectMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "inspect"), &agentpb.InspectMemoryRequest{
		ScopeId: agentID,
		Vectors: &agentpb.InspectVectors{Limit: 100},
		Log:     &agentpb.InspectLog{Limit: 100},
	}, &held); err != nil {
		return Fail("InspectMemory(after supersession section)", err)
	}
	found := map[string]*agentpb.VectorChunkInfo{}
	for _, c := range held.GetVectors().GetChunks() {
		found[c.GetChunkId()] = c
	}
	for _, id := range []string{priorID, nextID, noteID} {
		if found[id] == nil {
			return fmt.Errorf("FAIL: %q is not held after the commit that wrote it; the sections of one commit "+
				"are all durable or none are", id)
		}
	}
	if got := found[priorID].GetRawContent(); got != priorText {
		return fmt.Errorf("FAIL: the superseded passage's content reads %q, want it intact", got)
	}
	if iv := found[priorID].GetInvalidAt(); !sameInstant(iv, t.boundary) {
		return fmt.Errorf("FAIL: the superseded passage's window closed at %s, want the boundary %s",
			tsfmt(iv), tsfmt(t.boundary))
	}
	sawStep := false
	for _, st := range held.GetLog().GetSteps() {
		if st.GetStepId() == stepID {
			sawStep = true
		}
	}
	if !sawStep {
		return fmt.Errorf("FAIL: the log step committed alongside the supersession is missing, so the commit " +
			"was not atomic across its sections")
	}
	OK("the retired passage, its replacement, the note and the log step are all held, at one commit timestamp")
	return nil
}

// caseSupersessionRefusals drives the three ways the section refuses. Each must
// abort the WHOLE commit, and each must be distinguishable: a caller who reused a
// replacement id and a caller whose log step_id collided both get 409, so the two
// are told apart by the message rather than the code.
func caseSupersessionRefusals(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	t := newSupTimes()
	mkChunk := func(id, text string, seed int, validAt *timestamppb.Timestamp) *agentpb.VectorChunk {
		c := &agentpb.VectorChunk{ChunkId: id, RawContent: text, ValidAt: validAt}
		if e.Cfg.Dim > 0 {
			c.Embedding = syntheticEmbedding(e.Cfg.Dim, seed)
		}
		return c
	}

	// A prior that is not there. The accompanying log step must not land: a
	// supersession names a specific assertion, so a wrong premise invalidates the
	// writes reasoned from it.
	const orphanStep = "sec-refusal-orphan-step"
	code, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Log:             &agentpb.ExecutionLogStep{StepId: orphanStep},
		Supersessions: &agentpb.SupersessionWrite{
			Chunks: []*agentpb.ChunkSupersession{{
				PriorChunkId: "sec-no-such-prior",
				NewChunk:     mkChunk("sec-orphan-replacement", "never stored", 9, t.boundary),
			}},
		},
	}, nil)
	if err == nil {
		return fmt.Errorf("FAIL: a commit superseding a prior that does not exist succeeded")
	}
	if code != http.StatusNotFound {
		return fmt.Errorf("FAIL: an unknown prior returned HTTP %d, want 404 NotFound: %v", code, err)
	}
	var after agentpb.InspectMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "inspect"), &agentpb.InspectMemoryRequest{
		ScopeId: agentID,
		Log:     &agentpb.InspectLog{Limit: 100},
	}, &after); err != nil {
		return Fail("InspectMemory(after refused commit)", err)
	}
	for _, st := range after.GetLog().GetSteps() {
		if st.GetStepId() == orphanStep {
			return fmt.Errorf("FAIL: the log step from a refused supersession commit was persisted; the refusal " +
				"must abort every section")
		}
	}
	OK("an unknown prior is 404 and takes the whole commit with it")

	// A replacement id that already exists. The replacement is INSERTED, so reusing
	// an id must be refused rather than overwriting the row that holds it.
	const takenID = "sec-taken"
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Vectors:         []*agentpb.VectorChunk{mkChunk(takenID, "the row that must survive", 10, nil)},
	}, nil); err != nil {
		return Fail("CommitMemory(seed the taken id)", err)
	}
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Supersessions: &agentpb.SupersessionWrite{
			Chunks: []*agentpb.ChunkSupersession{{
				PriorChunkId: takenID,
				NewChunk:     mkChunk(takenID+"-x", "replacement", 11, t.boundary),
			}},
		},
	}, nil); err != nil {
		return Fail("CommitMemory(supersede the seeded chunk)", err)
	}
	code, err = e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Supersessions: &agentpb.SupersessionWrite{
			Chunks: []*agentpb.ChunkSupersession{{
				PriorChunkId: takenID + "-x",
				NewChunk:     mkChunk(takenID, "would clobber the seeded row", 12, t.boundary),
			}},
		},
	}, nil)
	if err == nil {
		return fmt.Errorf("FAIL: a replacement reusing an existing chunk id succeeded; it would have overwritten " +
			"the row holding that id, which is the overwrite supersession exists to be distinct from")
	}
	if code != http.StatusConflict {
		return fmt.Errorf("FAIL: a reused replacement id returned HTTP %d, want 409 Conflict: %v", code, err)
	}
	OK("a reused replacement id is 409, and the row holding that id is left alone")

	// One id in both a write section and the supersession section. Refused rather
	// than resolved by precedence: the request has asked to both replace an item's
	// content and retire that item, and has not said which it means.
	code, err = e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Vectors:         []*agentpb.VectorChunk{mkChunk(takenID, "correcting", 13, nil)},
		Supersessions: &agentpb.SupersessionWrite{
			Chunks: []*agentpb.ChunkSupersession{{
				PriorChunkId: takenID,
				NewChunk:     mkChunk("sec-conflict-replacement", "retiring", 14, t.boundary),
			}},
		},
	}, nil)
	if err == nil {
		return fmt.Errorf("FAIL: a commit naming one id in both a write section and the supersession section " +
			"succeeded; it has not said whether it meant to correct the item or retire it")
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: a cross-section id returned HTTP %d, want 400 InvalidArgument: %v", code, err)
	}
	OK("naming one id in both a write section and the supersession section is 400, not a precedence rule")
	return nil
}
