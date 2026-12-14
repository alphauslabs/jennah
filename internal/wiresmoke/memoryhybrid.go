package wiresmoke

// Hybrid retrieval over the wire: the semantic section's `retrieval_mode` and the
// fused result it returns (add-hybrid-retrieval).
//
// WHY THIS IS HERE. The mode is served from the same binary as everything else in
// this category, and the store-level harnesses cannot see it the way a caller does:
// the fused ranking, the per-result channel provenance and the RRF score are all
// RESPONSE FIELDS, so a handler that computed fusion correctly and then dropped a
// field on the way out looks identical to a working platform from in-process. It is
// visible from here and only from here.
//
// WHAT IT ASSERTS, AND WHAT IT DELIBERATELY DOES NOT. It does NOT assert that hybrid
// ranks better than vector-only. Whether a second channel helps a corpus is the
// empirical question the spec reserves for the measurement, and a case asserting an
// ordering between the two modes would fail on a corpus difference and report it as
// a platform fault. What holds regardless, and is checked:
//
//   - a chunk containing a rare term the query names verbatim comes back, and says
//     the LEXICAL channel found it,
//   - fusion is by RANK, checkable from the score itself: a result found by exactly
//     one channel scores exactly 1/(60+rank) for a whole rank, which no combination
//     of a cosine distance and a lexical relevance score can produce by accident,
//   - the default is unchanged, from the same query text in the same workspace.
//
// ADOPTION IS A PRECONDITION, NOT A FAILURE. The lexical channel is opt-in per
// enterprise and unavailable until the enterprise's chunks are fully indexed, so a
// run against an enterprise that has not adopted it must SKIP rather than fail. That
// answer is about the deployment, which is why it is a Precondition: a case body
// that skipped itself on a refusal would report the platform refusing something it
// should have served as an unmet precondition, which is the defect class this suite
// exists to find.

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// lexicalProbeTerm is a term no other chunk in the fixture contains, and that no
// tokenizer splits: whole-word tokenization is what the lexical channel promises,
// so a term carrying a hyphen or a dot would make a failure ambiguous between "the
// channel did not match" and "it tokenized the query differently than the content".
const lexicalProbeTerm = "ZARQUON4711"

// lexicalProbeChunk is the chunk that term lives in. It is committed by the hybrid
// case itself rather than added to the shared commit fixture, so the cases that
// assert the fixture's row counts keep asserting the counts they were written for.
const lexicalProbeChunk = "lexical-probe"

// rrfK is the fusion constant the platform documents (agentstore.rrfK). Restated
// here rather than imported because this suite talks to a DEPLOYMENT: it must read
// the number out of the served response and compare it against the contract, not
// against whatever the binary it was compiled beside happens to believe.
const rrfK = 60

func init() {
	Register(
		Case{
			ID:       "memory-hybrid-refusals",
			Category: CategoryMemory,
			Title:    "the hybrid mode's refusals hold, and rerank is never served indistinguishably from the plain ranking",
			Covers:   []string{agentpb.MemoryService_QueryMemory_FullMethodName},
			// NO precondition. Every refusal here is decided before the lexical channel
			// or the embedding model is reached, so this half runs on every memory run
			// and proves the mode is routed and parsed even where the channel is not
			// adopted. Same split as the formation cases.
			Run: caseHybridRefusals,
		},
		Case{
			ID:       "memory-hybrid-fusion",
			Category: CategoryMemory,
			Title:    "hybrid mode fuses the lexical and vector channels by rank, and reports which found what",
			Covers: []string{
				agentpb.MemoryService_CommitMemory_FullMethodName,
				agentpb.MemoryService_QueryMemory_FullMethodName,
			},
			Precondition: preHybrid,
			Run:          caseHybridFusion,
		},
	)
}

// preHybrid answers whether this deployment can serve hybrid retrieval at all.
//
// It probes with a real hybrid request rather than reading configuration, because
// what gates the mode is the ENTERPRISE's adoption and index readiness, and no
// served RPC reports either: the only way to find out is to ask for the mode and
// read the refusal. A probe that cannot reach an answer returns false, so the body
// runs and fails loudly with the real error rather than reporting a platform fault
// as an unmet precondition.
func preHybrid(ctx context.Context, e *Env) (bool, string) {
	if e.Cfg.Dim > 0 {
		return true, "hybrid retrieval matches words, so it needs query_text; a --dim run brings its own vectors and sends none"
	}
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return false, ""
	}
	var probe agentpb.QueryMemoryResponse
	code, perr := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic: &agentpb.SemanticQuery{
			QueryText:     "lexical channel readiness probe",
			Limit:         1,
			RetrievalMode: agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID,
		},
	}, &probe)
	if perr == nil {
		return false, ""
	}
	msg := RefusalMessage(perr)
	// FailedPrecondition and InvalidArgument BOTH arrive as 400 through the gateway,
	// so the status cannot separate "this enterprise has not adopted the channel"
	// from a malformed request. The message is the only signal, and this probe is
	// well-formed, so a 400 that names the adoption state is the adoption state.
	if code == http.StatusBadRequest && strings.Contains(msg, "not enabled for this enterprise") {
		return true, "the lexical channel is not enabled for this enterprise, or its stored memory is still " +
			"being indexed (an operator enables it with `jennah lexical-enable`)"
	}
	// Hybrid needs query_text, and query_text needs a region that can embed it.
	if code == http.StatusNotImplemented {
		return true, fmt.Sprintf("this region cannot embed query_text server-side, which hybrid mode requires: %s", msg)
	}
	// Anything else is not an answer about the deployment. Let the body run.
	return false, ""
}

// caseHybridFusion commits a chunk carrying a rare term, then reads it back through
// the fused ranking.
func caseHybridFusion(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}

	// The probe chunk. Committed with raw_content only: this case runs solely where
	// the region embeds server-side (see preHybrid), so the platform generates the
	// vector, exactly as the caller this case imitates would let it.
	var receipt agentpb.CommitMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "commit"), &agentpb.CommitMemoryRequest{
		AgentInstanceId: agentID,
		Vectors: []*agentpb.VectorChunk{{
			ChunkId: lexicalProbeChunk,
			RawContent: "Incident " + lexicalProbeTerm + " was filed against the wire-smoke lexical probe " +
				"and is unrelated to any capital city.",
		}},
	}, &receipt); err != nil {
		return Fail("CommitMemory(lexical probe chunk)", err)
	}
	if receipt.GetVectorRows() != 1 {
		return fmt.Errorf("FAIL: the probe commit wrote %d chunk(s), want 1", receipt.GetVectorRows())
	}

	// THE HYBRID READ. The query is the rare term alone: the fixture's other chunks
	// ("The capital of France is Paris.", and the graph's) contain none of it, so the
	// lexical channel has exactly one chunk to match and its rank-1 hit is not a
	// matter of ranking quality. The vector channel is free to rank whatever it
	// likes; nothing below depends on what it returns.
	var hybrid agentpb.QueryMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic: &agentpb.SemanticQuery{
			QueryText:     lexicalProbeTerm,
			Limit:         10,
			RetrievalMode: agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID,
		},
	}, &hybrid); err != nil {
		return Fail("QueryMemory(hybrid)", err)
	}
	matches := hybrid.GetSemantic().GetMatches()
	Printf("  read ts=%s hybrid_hits=%d\n", tsfmt(hybrid.GetReadTimestamp()), len(matches))
	if len(matches) == 0 {
		return fmt.Errorf("FAIL: a hybrid search for %q returned nothing, though a chunk containing it verbatim "+
			"was just committed", lexicalProbeTerm)
	}

	// 1. PROVENANCE. Every result says which channel found it, or a caller cannot
	// tell why a chunk was recalled, and an empty channel set is what a handler
	// that dropped the field returns.
	var probe *agentpb.SemanticMatch
	for _, m := range matches {
		if len(m.GetChannels()) == 0 {
			return fmt.Errorf("FAIL: match %q carries no channels, so a caller cannot tell which channel found it",
				m.GetChunkId())
		}
		if m.GetChunkId() == lexicalProbeChunk {
			probe = m
		}
	}
	OK(fmt.Sprintf("every one of the %d fused result(s) reports its channel provenance", len(matches)))

	// 2. THE LEXICAL CHANNEL ACTUALLY RAN. The rare term is the whole point of the
	// channel: embeddings retrieve poorly for exactly this kind of token, so a
	// result set that omits the chunk containing it, or that includes it without
	// claiming the lexical channel, means the fused answer came from the vector
	// channel alone.
	if probe == nil {
		return fmt.Errorf("FAIL: a hybrid search for the rare term %q did not return chunk %q, which contains it "+
			"verbatim; got %s", lexicalProbeTerm, lexicalProbeChunk, chunkIDs(matches))
	}
	if !hasChannel(probe, agentpb.RetrievalChannel_RETRIEVAL_CHANNEL_LEXICAL) {
		return fmt.Errorf("FAIL: chunk %q came back for the rare term %q but claims only %s; the lexical channel "+
			"either did not run or did not match the term it was given",
			lexicalProbeChunk, lexicalProbeTerm, channelNames(probe.GetChannels()))
	}
	OK(fmt.Sprintf("the rare term recalled chunk %q, found by %s (lexical_score=%.6f rrf=%.6f)",
		lexicalProbeChunk, channelNames(probe.GetChannels()), probe.GetLexicalScore(), probe.GetRrfScore()))

	// 3. FUSION IS BY RANK, NOT BY SCORE. A result found by exactly one channel
	// carries that channel's single RRF term, 1/(60+rank) for a whole rank. Reading
	// the rank back out of the score is the cheapest possible check that the
	// platform is fusing ranks: a cosine distance, a lexical relevance score, or any
	// normalized blend of the two lands on a whole rank only by coincidence, and
	// never for several results at once.
	single := 0
	for _, m := range matches {
		if len(m.GetChannels()) != 1 {
			continue
		}
		score := m.GetRrfScore()
		if score <= 0 {
			return fmt.Errorf("FAIL: fused match %q carries rrf_score %v; a fused result found by %s must carry "+
				"its channel's positive rank term", m.GetChunkId(), score, channelNames(m.GetChannels()))
		}
		rank := 1/score - rrfK
		if math.Abs(rank-math.Round(rank)) > 1e-6 || math.Round(rank) < 1 {
			return fmt.Errorf("FAIL: single-channel match %q scores %.9f, which is not 1/(%d+rank) for any rank "+
				"(implied rank %.4f). Fusion must combine the channels by RANK; a score-based combination is what "+
				"this arithmetic rules out", m.GetChunkId(), score, rrfK, rank)
		}
		single++
	}
	if single == 0 {
		// Not a failure: it means every result was found by both channels, which is a
		// legitimate outcome and leaves the arithmetic above with nothing to check.
		Note("every result was found by both channels, so no single-channel rank term was available to check")
	} else {
		OK(fmt.Sprintf("%d single-channel result(s) carry exactly 1/(%d+rank), so fusion is by rank and not by score",
			single, rrfK))
	}

	// 4. THE FUSED SET IS ORDERED BY THE FUSED SCORE. A caller reads the list in
	// order; a set that is fused correctly and then returned in the vector channel's
	// order is wrong in a way no individual result reveals.
	for i := 1; i < len(matches); i++ {
		if matches[i].GetRrfScore() > matches[i-1].GetRrfScore()+1e-12 {
			return fmt.Errorf("FAIL: fused result %d (%q, rrf=%.9f) outranks result %d (%q, rrf=%.9f), so the "+
				"returned order is not the fused order", i, matches[i].GetChunkId(), matches[i].GetRrfScore(),
				i-1, matches[i-1].GetChunkId(), matches[i-1].GetRrfScore())
		}
	}
	OK("the fused results are returned in fused-score order")

	// 5. THE DEFAULT IS UNCHANGED. Same query text, same workspace, mode left unset:
	// the vector channel alone, with no fusion score. This is the requirement that a
	// caller who never asked for hybrid observes what it observed before hybrid
	// existed, and it is checkable only by asking both ways in one run.
	var vectorOnly agentpb.QueryMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic:        &agentpb.SemanticQuery{QueryText: lexicalProbeTerm, Limit: 10},
	}, &vectorOnly); err != nil {
		return Fail("QueryMemory(vector-only control)", err)
	}
	plain := vectorOnly.GetSemantic().GetMatches()
	if len(plain) == 0 {
		return fmt.Errorf("FAIL: the vector-only control returned nothing, so it cannot show the default is unchanged")
	}
	for _, m := range plain {
		if hasChannel(m, agentpb.RetrievalChannel_RETRIEVAL_CHANNEL_LEXICAL) {
			return fmt.Errorf("FAIL: match %q came back from the LEXICAL channel with retrieval_mode unset; "+
				"an unmodified caller's retrieval must not change", m.GetChunkId())
		}
		if m.GetRrfScore() != 0 {
			return fmt.Errorf("FAIL: vector-only match %q carries rrf_score %v; nothing was fused, so there is no "+
				"fused score to report", m.GetChunkId(), m.GetRrfScore())
		}
	}
	OK(fmt.Sprintf("with the mode unset the same query is served by the vector channel alone (%d hit(s), no fused score)",
		len(plain)))
	return nil
}

// caseHybridRefusals drives the refusals the hybrid surface owes, none of which
// depend on the lexical channel being adopted.
func caseHybridRefusals(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	var out agentpb.QueryMemoryResponse

	// Hybrid with a precomputed embedding and no query_text. The lexical channel
	// matches words and a vector cannot be turned back into any, so the request is
	// refused rather than quietly served as vector-only: a caller who asked for the
	// better answer and got the plain one has no way to tell.
	//
	// THE WIDTH HAS TO BE RIGHT, even though the request is refused before the vector
	// is used: width is validated in the handler, BEFORE the retrieval mode is read,
	// so a wrong width would be refused with the same 400 for an unrelated reason and
	// this case would pass having never reached the refusal it is about.
	width, err := embeddingWidth(ctx, e, agentID)
	if err != nil {
		return err
	}
	code, cerr := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic: &agentpb.SemanticQuery{
			Embedding:     syntheticEmbedding(width, 1),
			Limit:         5,
			RetrievalMode: agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID,
		},
	}, &out)
	if cerr == nil {
		return fmt.Errorf("FAIL: hybrid mode with only a precomputed embedding was accepted; there is no query text " +
			"for the lexical channel to match, so it can only have been served as vector-only")
	}
	if code == http.StatusNotFound {
		return fmt.Errorf("FAIL: POST %s returned 404, so memory:query is not routed", MemoryPath(agentID, "query"))
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: hybrid mode without query_text returned HTTP %d, want 400: %v", code, cerr)
	}
	// And refused for the RIGHT reason. The width is correct by construction above,
	// so a message that does not name the missing query text means something else
	// rejected the request and the hybrid refusal is still unproven.
	if msg := RefusalMessage(cerr); !strings.Contains(msg, "query_text") {
		return fmt.Errorf("FAIL: hybrid mode without query_text was refused with 400, but for another reason: %q. "+
			"The refusal has to name the missing query text, or this case does not reach the hybrid refusal at all", msg)
	}
	OK("hybrid mode with only an embedding is refused with 400 naming query_text, not served as vector-only")

	// Reranking. THE CONTRACT CHANGED and this case changed with it.
	//
	// It used to assert 501: reranking was declared in the API and unimplemented, so
	// a request opting into it was refused rather than served, because a plain fused
	// result returned as though it had been reranked is indistinguishable from one
	// that was. `add-retrieval-reranking` implemented the stage on 2026-09-06 and
	// deliberately removed that refusal (see the comment on ErrRerankUnavailable in
	// services/memory.go). This case kept asserting 501 for thirteen days, which it
	// could do unnoticed because a wire case only runs against a live deployment with
	// a credential, so nobody creates the conditions by accident.
	//
	// The CONCERN survives the contract change, and it is what this now asserts: a
	// caller who asked for the better answer must be able to tell they got it. That
	// used to mean a refusal; it now means the served result carries rerank
	// PROVENANCE. A response indistinguishable from the ordinary ranking would be
	// exactly the failure the old refusal existed to prevent, arriving as a 200.
	var reranked agentpb.QueryMemoryResponse
	code, cerr = e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic: &agentpb.SemanticQuery{
			QueryText:     lexicalProbeTerm,
			Limit:         5,
			RetrievalMode: agentpb.RetrievalMode_RETRIEVAL_MODE_HYBRID,
			Rerank:        true,
		},
	}, &reranked)
	switch {
	case cerr != nil && code == http.StatusBadRequest && strings.Contains(RefusalMessage(cerr), "not configured"):
		// The region has no rerankerEndpoint. FailedPrecondition, which the gateway
		// renders as 400 exactly like InvalidArgument, so the MESSAGE is what tells
		// the two apart; the hybrid refusal above reads its message for the same
		// reason. Refused rather than served unreranked, which is the half of the old
		// 501's intent that outlived it.
		OK(fmt.Sprintf("rerank is refused where the region configures no reranker (%s)", RefusalMessage(cerr)))
	case cerr != nil:
		return fmt.Errorf("FAIL: a rerank request returned HTTP %d: %v. Reranking is implemented, so a "+
			"configured region serves it and an unconfigured one refuses it naming the missing "+
			"configuration; neither produces this", code, cerr)
	default:
		// SERVED, so it must be visibly reranked.
		rr := reranked.GetSemantic().GetMatches()
		if len(rr) == 0 {
			return fmt.Errorf("FAIL: the rerank request was served but matched nothing, so whether the result " +
				"carries rerank provenance is unproven")
		}
		var scored int
		for _, m := range rr {
			if m.GetRerankScore() != 0 {
				scored++
			}
		}
		if scored == 0 {
			return fmt.Errorf("FAIL: %d result(s) came back from a rerank request and NONE carries a "+
				"rerank_score. That is the ordinary ranking returned as though it had been reranked, which "+
				"the caller cannot tell apart from the guarantee they asked for", len(rr))
		}
		OK(fmt.Sprintf("rerank is served and visibly reranked: %d of %d result(s) carry a rerank_score",
			scored, len(rr)))
	}

	// An unknown mode. Refused rather than defaulted to the vector channel: a client
	// built against a later API that selects a mode this deployment does not have
	// must be told, not quietly served something else. Sent as an enum number the
	// server cannot name, which is exactly what such a client would send.
	code, cerr = e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic: &agentpb.SemanticQuery{
			QueryText:     "anything at all",
			Limit:         5,
			RetrievalMode: agentpb.RetrievalMode(9999),
		},
	}, &out)
	if cerr == nil {
		return fmt.Errorf("FAIL: an unknown retrieval_mode was accepted, so it was silently downgraded to some " +
			"mode the caller did not ask for")
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: an unknown retrieval_mode returned HTTP %d, want 400: %v", code, cerr)
	}
	OK("an unknown retrieval_mode is refused with 400 rather than defaulted")
	return nil
}

// embeddingWidth is the query-embedding width this database expects.
//
// It asks the PLATFORM rather than assuming a number, because the width is a
// property of the deployment's model and column, and a suite that hardcoded 3072
// would silently stop testing what it claims on a deployment configured for
// anything else. The way to ask is to supply a width no database uses and read the
// expected one out of the refusal, which is the only place the served API states it.
func embeddingWidth(ctx context.Context, e *Env, agentID string) (int, error) {
	// A --dim run already knows: the operator passed the width their vectors carry,
	// and a mismatch with the database would have failed the commit cases long before
	// this one.
	if e.Cfg.Dim > 0 {
		return e.Cfg.Dim, nil
	}
	var out agentpb.QueryMemoryResponse
	code, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
		AgentInstanceId: agentID,
		Semantic:        &agentpb.SemanticQuery{Embedding: []float32{0}, Limit: 1},
	}, &out)
	if err == nil {
		return 0, fmt.Errorf("FAIL: a width-1 query embedding was ACCEPTED; a vector narrower than the column " +
			"cannot be compared against what is stored, so it must be refused")
	}
	if code != http.StatusBadRequest {
		return 0, fmt.Errorf("FAIL: a width-1 query embedding returned HTTP %d, want 400: %v", code, err)
	}
	msg := RefusalMessage(err)
	const marker = "expects "
	i := strings.Index(msg, marker)
	if i < 0 {
		return 0, fmt.Errorf("FAIL: the width refusal %q does not say what width the database expects, so a caller "+
			"cannot correct the request", msg)
	}
	var w int
	if _, serr := fmt.Sscanf(strings.TrimSpace(msg[i+len(marker):]), "%d", &w); serr != nil || w <= 0 {
		return 0, fmt.Errorf("FAIL: could not read the expected width out of %q", msg)
	}
	Note(fmt.Sprintf("this database expects width-%d query embeddings", w))
	return w, nil
}

// hasChannel reports whether a match claims the given channel.
func hasChannel(m *agentpb.SemanticMatch, c agentpb.RetrievalChannel) bool {
	for _, got := range m.GetChannels() {
		if got == c {
			return true
		}
	}
	return false
}

// channelNames renders a match's channels for a message, short form.
func channelNames(cs []agentpb.RetrievalChannel) string {
	if len(cs) == 0 {
		return "no channel"
	}
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, strings.ToLower(strings.TrimPrefix(c.String(), "RETRIEVAL_CHANNEL_")))
	}
	return strings.Join(out, "+")
}

// chunkIDs renders the chunk ids a result set carried, so a FAIL says what came
// back rather than only what did not.
func chunkIDs(ms []*agentpb.SemanticMatch) string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.GetChunkId())
	}
	return "[" + strings.Join(out, " ") + "]"
}
