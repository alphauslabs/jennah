package cognition

import (
	"context"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// Form runs one formation: extract -> recall -> reconcile -> commit, and returns
// the receipt.
//
// EXACTLY TWO MODEL ROUND-TRIPS, whatever the conversation contained. Extraction is
// one call; reconciliation is one batched call covering every candidate at once;
// recall in between involves no model at all. A long conversation therefore costs
// more input tokens but never more round-trips, which is what keeps formation's
// latency a property of the operation rather than of the caller's content.
//
// It writes NOTHING when there is nothing to write. A conversation from which
// extraction derives no candidates is a SUCCESSFUL formation of nothing, and so is
// one whose candidates reconciliation judges entirely already-known: the receipt
// reports them with their decisions, so the absence of new memory is
// distinguishable from a failure to extract. The commit is skipped in that case
// rather than sent empty, so a formation that stored nothing leaves no trace of
// having tried.
//
// The formation key, when the caller supplied one, rides into the SAME transaction
// as the memory this forms, so the record exists if and only if that commit
// committed. The PRE-CHECK that answers a resend without spending anything is the
// handler's, not this function's: it reads a table that is not agent memory, and
// this package holds no path to Spanner but the two memory handlers.
func (f *Formation) Form(ctx context.Context, scopeID string, in *agentpb.FormMemoryRequest) (*agentpb.FormMemoryResponse, error) {
	turns, err := f.renderTurns(in.GetTurns())
	if err != nil {
		return nil, err
	}

	// WHEN this conversation took place, resolved ONCE for the whole formation and
	// handed to both stages that need it, so what reconciliation was told and what
	// the commit stored cannot disagree.
	obs := observedAt(in)

	cands, dropped, err := f.extract(ctx, scopeID, turns.prompt, turns.eligible, len(in.GetTurns()))
	if err != nil {
		return nil, err
	}

	receipt := &agentpb.FormMemoryResponse{
		ScopeId:           scopeID,
		Redactions:        turns.redactions,
		CandidateCap:      int32(f.Limits.MaxCandidates),
		CandidatesDropped: int32(dropped),
		// SET HERE, BEFORE ANY OF THE EARLY RETURNS BELOW, and that placement is the
		// requirement rather than a convenience. The disclosure's whole purpose is to
		// reach a caller whose structure produced no memory, and the paths where that
		// is MOST likely are exactly the ones that return early: a conversation that
		// extracted nothing, and one whose candidates were all already known. Setting
		// it alongside the commit results would report the loss only when something
		// else was written, which is backwards.
		SummarizedStructures: summarizedPB(summarize(turns.eligible, cands)),
		// The units so far, for the early return below. Updated after the second
		// model call, so every receipt carries what its formation consumed.
		FormationUnits: f.units(),
	}
	if len(cands) == 0 {
		// Nothing was extracted, so there is nothing to commit and no transaction to
		// carry the formation key. A resend re-extracts, which is correct and cheap
		// to say plainly: the key records a formation that WROTE something, and this
		// one did not.
		return receipt, nil
	}

	recalled, err := f.recall(ctx, scopeID, cands)
	if err != nil {
		return nil, err
	}
	decisions, err := f.reconcile(ctx, cands, recalled, obs)
	if err != nil {
		return nil, err
	}
	// The last model call has been made, so the units are final. Set before the
	// formation key's record is built, so the stored receipt, and every replay of
	// it, reports the units the original formation consumed.
	receipt.FormationUnits = f.units()

	p := buildCommit(scopeID, turnsLogStep(scopeID, turns.prompt, turns.offsets), decisions, obs)
	receipt.Candidates = p.candidates
	if !writesAnything(p.req) {
		// Every candidate was known or rejected. Committing the log step alone would
		// record that a conversation was submitted and nothing was learned from it,
		// which is what the receipt already says, at the cost of a row per call.
		return receipt, nil
	}

	// The record is built here, after the candidates are known, so the stored
	// receipt explains the same formation the caller is handed. Built for EVERY
	// commit, keyed or not: a submitted formation stores its receipt in the commit
	// whether or not it carries a key (add-remote-mcp), and an empty Key tells the
	// commit there is no key to claim.
	rec := recordFor(in.GetFormationKey(), Fingerprint(in), receipt)
	resp, err := f.Commit(ctx, p.req, rec)
	if err != nil {
		// The commit is all-or-nothing, so a failure here means no row from any
		// section landed. The formation reports failure rather than a receipt
		// describing writes that did not happen.
		return nil, err
	}
	receipt.CommitTimestamp = resp.GetCommitTimestamp()
	receipt.ExecutionLogRows = resp.GetExecutionLogRows()
	receipt.VectorRows = resp.GetVectorRows()
	receipt.GraphNodeRows = resp.GetGraphNodeRows()
	receipt.GraphEdgeRows = resp.GetGraphEdgeRows()
	receipt.EdgeSupersessions = resp.GetEdgeSupersessions()
	receipt.ChunkSupersessions = resp.GetChunkSupersessions()
	return receipt, nil
}

// writesAnything reports whether a built commit carries memory, ignoring the log
// step (which every formation would otherwise carry).
func writesAnything(req *agentpb.CommitMemoryRequest) bool {
	return len(req.GetVectors()) > 0 ||
		len(req.GetGraph().GetNodes()) > 0 ||
		len(req.GetGraph().GetEdges()) > 0 ||
		len(req.GetSupersessions().GetChunks()) > 0 ||
		len(req.GetSupersessions().GetEdges()) > 0
}
