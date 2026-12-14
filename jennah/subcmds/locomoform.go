package subcmds

import (
	"context"
	"fmt"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// Conversation-scoped formation ingest for the LoCoMo harness (add-locomo-harness
// design D3, D4).
//
// THE SAME FORMATION PATH THE LONGMEMEVAL ARM DRIVES, over a different unit. There a
// haystack of unrelated sessions is formed per question; here one relationship's
// sessions are formed in order into one scope, so every `known` and `revised`
// decision formation makes is reconciling a session against the same people's
// earlier sessions. That is the shape a deployed agent has and the one the
// formation arm has never been measured in.

// The two speaker mappings, as --speaker-roles and the results file spell them.
const (
	// speakersUsers is the DEFAULT and the truthful mapping: LoCoMo is two humans,
	// so both speakers are submitted as users, each turn carrying its speaker's name.
	speakersUsers = "users"
	// speakersAB submits speaker B as the assistant. A measured alternative, never
	// the default: under it the extractor may write "The assistant reported that ..."
	// about a human, and those phrases are exactly the marker set the attributed
	// context mode classifies on (design D4).
	speakersAB = "ab"
)

// locomoTurnRole is the role a turn is submitted under for a given mapping.
func locomoTurnRole(conv *locomoConversation, t locomoTurn, speakers string) agentpb.TurnRole {
	if speakers == speakersAB && t.Speaker == conv.SpeakerB {
		return agentpb.TurnRole_TURN_ROLE_ASSISTANT
	}
	return agentpb.TurnRole_TURN_ROLE_USER
}

// locomoFormRequest builds the formation request for one session: every turn that
// renders, in order, as the per-turn arm renders it (date, speaker's name, caption),
// under the mapping's role, with the session's own timestamp as the observation
// instant. It reports whether the session went undated and how many turns it
// skipped.
//
// The date reaches formation twice on purpose, exactly as in the LongMemEval arm:
// in each turn's TEXT, which is what the extractor and later the generator read,
// and as ObservedAt, which is what the platform records as the memory's valid-time
// start and the boundary of every supersession it performs.
func locomoFormRequest(agentID string, conv *locomoConversation, sess locomoSession, speakers string) (req *agentpb.FormMemoryRequest, undated bool, skipped int) {
	var turns []*agentpb.ConversationTurn
	for _, t := range sess.Turns {
		content := renderLoCoMoTurn(sess.Date(), t)
		if content == "" {
			skipped++
			continue
		}
		turns = append(turns, &agentpb.ConversationTurn{Role: locomoTurnRole(conv, t, speakers), Content: content})
	}
	if len(turns) == 0 {
		return nil, !sess.Dated, skipped
	}
	// Only a date the corpus actually gave: an undated session is submitted with no
	// instant and counted, never given a guessed one (sessionObservedAt).
	observedAt := sessionObservedAt(sess.Date())
	if !sess.Dated {
		observedAt = nil
	}
	return &agentpb.FormMemoryRequest{
		ScopeId:      agentID,
		Turns:        turns,
		ObservedAt:   observedAt,
		FormationKey: lmeFormationKey(agentID, conv.ID+"/"+sess.ID(), turns, observedAt),
	}, observedAt == nil, skipped
}

// formedChunkIDs is the chunks a formation receipt WROTE: fact candidates the
// platform did not decide known (the fact already lives under an earlier session)
// or rejected. Only fact candidates land as vector chunks, and only chunks are
// retrieved by the query this harness scores. This is the formation arm's whole
// session-granular evidence set for the session (design D3).
func formedChunkIDs(receipt *agentpb.FormMemoryResponse) []string {
	var out []string
	for _, c := range receipt.GetCandidates() {
		switch c.GetDecision() {
		case agentpb.MemoryDecision_MEMORY_DECISION_REJECTED, agentpb.MemoryDecision_MEMORY_DECISION_KNOWN:
			continue
		}
		if c.GetKind() != agentpb.CandidateKind_CANDIDATE_KIND_FACT {
			continue
		}
		out = append(out, c.GetCandidateId())
	}
	return out
}

// locomoFormer is the formation call, so the ingest loop can be tested without the
// handler behind it.
type locomoFormer interface {
	formWithRetry(ctx context.Context, req *agentpb.FormMemoryRequest) (*agentpb.FormMemoryResponse, error)
}

// ingestConversation forms every session of one conversation into one scope,
// sequentially and in session order, and returns the chunks each session wrote.
//
// SEQUENTIAL for the reason formIngester.ingest is: a formation reconciles against
// what the scope already holds, so concurrent formations on one scope would decide
// `known` and `revised` differently depending on goroutine interleaving.
//
// The counters are the formIngester's, so a LoCoMo run's summary line reads exactly
// as a LongMemEval formation run's does.
func (f *formIngester) ingestConversation(ctx context.Context, former locomoFormer, agentID string, conv *locomoConversation, speakers string) (sessionChunks map[string][]string, total, skipped int, err error) {
	sessionChunks = map[string][]string{}
	for _, sess := range conv.Sessions {
		req, undated, sk := locomoFormRequest(agentID, conv, sess, speakers)
		skipped += sk
		if req == nil {
			continue
		}
		if undated {
			f.undated++
		}
		// The structure counters, so the summary line formIngester prints is not a row
		// of zeros on this arm. raw is each turn without its date prefix, as
		// sessionTurns supplies it on the LongMemEval arm.
		var raw []string
		for _, t := range sess.Turns {
			if r := renderLoCoMoTurn("", t); r != "" {
				raw = append(raw, r)
			}
		}
		f.structure.observe(req.GetTurns(), raw)
		receipt, err := former.formWithRetry(ctx, req)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("FormMemory(%s %s): %w", conv.ID, sess.ID(), err)
		}
		f.sessions++
		f.candidates += len(receipt.GetCandidates())
		f.revised += int(receipt.GetChunkSupersessions() + receipt.GetEdgeSupersessions())
		for _, c := range receipt.GetCandidates() {
			if c.GetDecision() == agentpb.MemoryDecision_MEMORY_DECISION_REJECTED {
				f.rejected++
			}
		}
		ids := formedChunkIDs(receipt)
		if len(ids) == 0 {
			f.empty++
			continue
		}
		f.formed++
		total += len(ids)
		sessionChunks[sess.ID()] = ids
	}
	return sessionChunks, total, skipped, nil
}
