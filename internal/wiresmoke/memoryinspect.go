package wiresmoke

// InspectMemory over the wire: the four listings, and one of them walked to
// exhaustion a page at a time.
//
// Inspection is a different question from retrieval. QueryMemory reports what is
// CURRENT; inspection reports what is HELD, superseded rows included. Nothing
// drove it through the gateway before, which matters more here than for most
// methods: the four listings each carry their own continuation token, and a token
// that round-trips over gRPC can still be mangled by the JSON transcoding on the
// way out and back.

import (
	"context"
	"fmt"
	"net/http"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// caseInspectAllSections asks for all four listings in one call and asserts each
// one reports what the commit cases wrote.
//
// Every assertion is about rows THIS RUN created in its own workspace, so the case
// says nothing about how much the listing holds in total.
func caseInspectAllSections(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	var resp agentpb.InspectMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "inspect"), &agentpb.InspectMemoryRequest{
		ScopeId: agentID,
		Vectors: &agentpb.InspectVectors{Limit: 50},
		Graph:   &agentpb.InspectGraph{NodeLimit: 50, EdgeLimit: 50},
		Log:     &agentpb.InspectLog{Limit: 50},
	}, &resp); err != nil {
		return Fail("InspectMemory", err)
	}

	var chunkIDs []string
	for _, c := range resp.GetVectors().GetChunks() {
		chunkIDs = append(chunkIDs, c.GetChunkId())
	}
	var nodeIDs []string
	for _, n := range resp.GetGraph().GetNodes() {
		nodeIDs = append(nodeIDs, n.GetNodeId())
	}
	var edgeIDs []string
	for _, ed := range resp.GetGraph().GetEdges() {
		edgeIDs = append(edgeIDs, ed.GetEdgeId())
	}
	var stepIDs []string
	for _, s := range resp.GetLog().GetSteps() {
		stepIDs = append(stepIDs, s.GetStepId())
	}
	Printf("  read ts=%s chunks=%d nodes=%d edges=%d steps=%d\n",
		tsfmt(resp.GetReadTimestamp()), len(chunkIDs), len(nodeIDs), len(edgeIDs), len(stepIDs))

	// One read timestamp for every section: inspection is a single snapshot, so two
	// listings can never disagree about what the workspace held.
	if resp.GetReadTimestamp() == nil {
		return fmt.Errorf("FAIL: InspectMemory returned no read timestamp, so the four listings cannot be " +
			"known to have been read at one instant")
	}
	for _, want := range []struct {
		section string
		id      string
		got     []string
	}{
		{"vectors", "paris", chunkIDs},
		{"vectors", "berlin", chunkIDs},
		{"graph nodes", "paris", nodeIDs},
		{"graph nodes", "france", nodeIDs},
		{"graph edges", "cap-1", edgeIDs},
		{"log", "step-1", stepIDs},
	} {
		if !contains(want.got, want.id) {
			return fmt.Errorf("FAIL: the %s listing does not hold %q, which this run committed (it listed %v)",
				want.section, want.id, want.got)
		}
	}
	OK("all four listings report what the run committed, at one read timestamp")

	// The validity a chunk carries is what tells inspection ("what is held") from
	// retrieval ("what is current"), so a listing that reported no intervals at all
	// would be reporting a workspace with no history.
	for _, c := range resp.GetVectors().GetChunks() {
		if c.GetChunkId() != "paris" {
			continue
		}
		if c.GetAssertedAt() == nil {
			return fmt.Errorf("FAIL: chunk %q is listed with no assertion start, so a reader cannot tell when "+
				"the platform began asserting it", c.GetChunkId())
		}
		if c.GetInvalidAt() != nil {
			return fmt.Errorf("FAIL: chunk %q was never superseded but is listed with a valid-time end of %s",
				c.GetChunkId(), tsfmt(c.GetInvalidAt()))
		}
		OK(fmt.Sprintf("a currently-held chunk carries an assertion start (%s) and an open valid-time window",
			tsfmt(c.GetAssertedAt())))
	}
	return nil
}

// caseInspectPaging walks one listing to exhaustion a single row at a time.
//
// A page size of 1 is the point: it forces a continuation for every row, so a
// cursor that is mangled by the JSON transcoding, or one that restarts rather than
// continuing, shows up as a repeat or as a walk that never ends. The listing is
// the vector one because this run knows exactly which chunks it wrote, and because
// keyset paging over chunks is the listing the platform commits to walking "each
// exactly once, terminating on an empty next page token".
//
// The walk asserts what it saw, not how much: a chunk another operator's run added
// to this workspace is impossible (the workspace is this run's own), but a chunk
// an EARLIER case of this run added is not, so the assertion is containment and
// uniqueness rather than a count.
func caseInspectPaging(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var order []string
	token := ""
	pages := 0
	for {
		var page agentpb.InspectMemoryResponse
		if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "inspect"), &agentpb.InspectMemoryRequest{
			ScopeId: agentID,
			Vectors: &agentpb.InspectVectors{Limit: 1, PageToken: token},
		}, &page); err != nil {
			return Fail(fmt.Sprintf("InspectMemory(page %d, page_size=1)", pages+1), err)
		}
		pages++
		chunks := page.GetVectors().GetChunks()
		if len(chunks) > 1 {
			return fmt.Errorf("FAIL: a limit of 1 returned %d chunks, so the page size is not honored", len(chunks))
		}
		for _, c := range chunks {
			id := c.GetChunkId()
			if seen[id] {
				return fmt.Errorf("FAIL: the walk delivered chunk %q twice (after %d pages); a cursor that "+
					"restarts hands a caller a partial listing that looks complete", id, pages)
			}
			seen[id] = true
			order = append(order, id)
		}
		token = page.GetNextChunkToken()
		if token == "" {
			// An EMPTY token means EXHAUSTED, not merely "this page ended".
			break
		}
		if pages > 100 {
			return fmt.Errorf("FAIL: the chunk walk did not terminate after %d pages (saw %v)", pages, order)
		}
	}
	Printf("  walked %d pages, %d chunks, one at a time\n", pages, len(order))
	for _, want := range []string{"paris", "berlin"} {
		if !seen[want] {
			return fmt.Errorf("FAIL: walking the chunk listing to exhaustion never delivered %q, which this run "+
				"committed (it delivered %v)", want, order)
		}
	}
	OK(fmt.Sprintf("the chunk listing walks to exhaustion at one row a page, each chunk exactly once (%d pages)", pages))

	// A token the server cannot interpret is REJECTED rather than quietly restarting
	// from the first page, which is the difference between a caller learning their
	// walk is broken and a caller receiving a partial listing that looks whole.
	code, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "inspect"), &agentpb.InspectMemoryRequest{
		ScopeId: agentID,
		Vectors: &agentpb.InspectVectors{Limit: 1, PageToken: "not-a-cursor"},
	}, nil)
	if err == nil {
		return fmt.Errorf("FAIL: a page token the server did not mint was accepted; a silent restart hands a " +
			"caller walking to exhaustion a partial listing that looks complete")
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: an uninterpretable page token returned HTTP %d, want 400 (InvalidArgument): %v", code, err)
	}
	OK("a page token the server did not mint is refused with 400, never a silent restart")
	return nil
}
