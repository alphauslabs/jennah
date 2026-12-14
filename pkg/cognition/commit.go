package cognition

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// supersedable reports whether a memory kind can be revised without losing
// history.
//
// Both kinds formation writes support supersession today, so this never returns
// false in the current build, and it is kept anyway, because what it prevents is
// the failure that reports SUCCESS. A revision on a kind with no supersession has
// exactly one other expression, an idempotent re-upsert of the superseded item's
// id, which replaces the stored content and destroys the history the decision
// exists to preserve, while the receipt says the memory was revised. A future kind
// added without a supersession path must land here as a refusal, not as an
// overwrite.
func supersedable(k Kind) bool {
	switch k {
	case KindFact, KindRelationship:
		return true
	}
	return false
}

// observation is WHEN the conversation being formed took place.
//
// TWO FIELDS AND NOT ONE INSTANT, and the second is load-bearing. `at` is always
// usable and is what reconciliation is shown and what a supersession boundary is
// set to. `declared` says the CALLER stated it, rather than the platform defaulting
// to the receipt time, and it alone decides whether a new write carries an explicit
// valid-time start.
//
// The split exists because a chunk and an edge do not default alike in the
// substrate. An edge written with no valid-time gets the commit timestamp in the
// column; a chunk leaves the column NULL and gets its always-current behaviour from
// every temporal predicate reading NULL as "since the beginning of time". So
// stamping `at` onto an undated formation's chunks would not be a no-op: a
// valid-time query as of an instant BEFORE the formation returns such a chunk today
// and would stop returning it. An undated caller must not have that happen to them,
// so an undated formation writes exactly what it wrote before and only a declared
// one anchors its writes.
type observation struct {
	at       time.Time
	declared bool
}

// observedAt resolves a request's observation instant.
//
// An absent or unusable timestamp falls back to the receipt time UNDECLARED, which
// is precisely what the platform assumed before this field existed. The handler has
// already refused a malformed one (validateFormRequest), so the CheckValid here is
// the package refusing to trust that it was called through the handler rather than
// a second opinion about the caller's input.
func observedAt(in *agentpb.FormMemoryRequest) observation {
	if ts := in.GetObservedAt(); ts != nil && ts.CheckValid() == nil {
		return observation{at: ts.AsTime(), declared: true}
	}
	return observation{at: time.Now(), declared: false}
}

// validAtWrite is the valid-time start a NEW write carries: the declared instant,
// or nothing at all when the caller declared none. Nothing means the substrate
// keeps its own default, which differs by memory type and is deliberately not
// second-guessed here.
func (o observation) validAtWrite() *timestamppb.Timestamp {
	if !o.declared {
		return nil
	}
	return timestamppb.New(o.at)
}

// revisionAllowed reports whether this conversation may retire the memory m.
//
// It may, unless m became valid strictly AFTER the conversation took place: a
// statement cannot replace an assertion that did not exist when it was made.
//
// A memory with NO recorded start is revisable by anything. That is not leniency
// for its own sake, it is the substrate's own convention: NULL valid-time reads as
// "since the beginning of time" in every predicate, every chunk written before this
// change has it, and none can be backfilled. Refusing those would freeze revision
// on every existing workspace.
//
// EQUAL INSTANTS ARE ALLOWED. Two statements in one conversation share its instant,
// and the later one in the transcript is a legitimate revision of the earlier.
func (o observation) revisionAllowed(m *Recalled) bool {
	if m == nil || m.ValidAt == nil {
		return true
	}
	return !m.ValidAt.After(o.at)
}

// plan is the outcome of translating decisions into one commit: the request to
// send, and the per-candidate record of what happened.
type plan struct {
	req        *agentpb.CommitMemoryRequest
	candidates []*agentpb.FormedCandidate
}

// buildCommit turns reconciliation's decisions into ONE CommitMemoryRequest.
//
// ONE, for every decision including revisions. That is what makes a formation
// atomic for the same reason a commit is: either all of the memory a conversation
// produced is durable or none of it is, and there is no instant in which a
// formation is half-visible. It became expressible when the supersession section
// landed on the commit request; before that a revision was its own RPC in its own
// transaction and this promise could not be kept.
//
// NO DECISION PATH EMITS A DELETE. There is no branch here that removes a row or
// replaces an existing row's content, and there is deliberately no decision in the
// taxonomy that could: the substrate is history-preserving, and a model-inferred
// deletion is unrecoverable in a way a model-inferred write is not.
//
// A NOTE ON THE SECTION ASYMMETRY THIS CREATES INSIDE ONE REQUEST. `vectors` and
// `graph` UPSERT, so a re-extracted identical fact converges onto the same row;
// `supersessions` INSERTS its replacement, so the same revision re-extracted under
// a new formation fails AlreadyExists and aborts. Content-derived ids make that the
// NORMAL outcome when two formations extract the same revision, not a rare race.
// The formation key is what makes the losing caller's retry safe.
//
// NO DECISION CAN PRODUCE A COMMIT THE SUBSTRATE'S ID RULES REFUSE
// (fix-formation-duplicate-supersession). The substrate refuses, whole, a commit that
// names one id in a write section and in the supersession section, or names one
// prior or one replacement twice in the supersession section. Two decisions of an
// untrusted model can do any of those, and a refused commit fails a formation whose
// model calls were already paid for. So every decision is checked against an id
// ledger before it is added, and a collision costs its own candidate, never the
// formation.
//
// REVISIONS ARE PLANNED BEFORE NEW WRITES, so the outcome does not depend on the
// order the model listed its candidates: a revision says strictly more (it also
// retires something), and planning it first means a new write can be checked
// against every retirement rather than only the ones listed above it. Receipt
// records stay in the model's order; only the planning order changes.
func buildCommit(scopeID string, turnsStep *agentpb.ExecutionLogStep, decisions []Decision, obs observation) plan {
	req := &agentpb.CommitMemoryRequest{ScopeId: scopeID, Log: turnsStep}
	out := plan{req: req, candidates: make([]*agentpb.FormedCandidate, len(decisions))}
	led := newIDLedger()

	// The supersession boundary: the instant the prior assertion stopped holding and
	// the replacement started. One timestamp for the whole formation, so a
	// conversation's revisions share a boundary rather than differing by microseconds
	// according to the order a loop happened to run in.
	//
	// IT IS THE CONVERSATION'S OWN INSTANT (fix-date-blind-reconcile), not the wall
	// clock, so a fact learned in a conversation from March stops holding in March
	// rather than at ingest. For an undeclared observation the instant IS the wall
	// clock, so this is byte-for-byte what it was before.
	boundary := timestamppb.New(obs.at)

	// NEW decisions that passed validation, planned after every revision.
	var deferred []int

	for i, d := range decisions {
		c := d.Candidate
		rec := &agentpb.FormedCandidate{
			CandidateId:      c.ID,
			Kind:             kindPB(c.Kind),
			Text:             c.Text,
			SourceEntity:     c.Source,
			RelationshipType: c.Type,
			TargetEntity:     c.Target,
			Decision:         d.Verdict,
			// Already checked by the time it gets here: extract only sets Preserves
			// after the claim survived the eligible set and its own stored text, so
			// this copies a platform finding rather than relaying a model's claim.
			PreservesStructure: c.Preserves,
		}

		// Validation runs on the candidate before anything is added to the request,
		// so an unusable value costs its own candidate and not the formation. The
		// rules are the platform's own, called through the exported predicates.
		out.candidates[i] = rec
		if reason := c.Validate(); reason != "" {
			reject(rec, reason)
			continue
		}

		switch d.Verdict {
		case agentpb.MemoryDecision_MEMORY_DECISION_NEW:
			deferred = append(deferred, i)

		case agentpb.MemoryDecision_MEMORY_DECISION_KNOWN:
			// No write, by definition. The receipt still carries the candidate, so a
			// formation that stored nothing is distinguishable from one that
			// extracted nothing.
			rec.MatchedId = matchedID(d)

		case agentpb.MemoryDecision_MEMORY_DECISION_REVISED:
			if d.Matched == nil {
				reject(rec, "the revision named no existing memory to supersede")
				continue
			}
			if !supersedable(c.Kind) {
				reject(rec, "this memory type cannot be revised without discarding the superseded content")
				continue
			}
			if d.Matched.Kind != c.Kind {
				// A chunk cannot be retired by an edge or the reverse: the
				// replacement would land on a different table from the assertion it
				// claims to close, leaving the original current.
				reject(rec, "the revision names an existing memory of a different type")
				continue
			}
			if d.Matched.ID == c.ID {
				// Content-derived ids make this exact: identical ids mean identical
				// normalized content, so there is nothing to revise. The substrate
				// would reject it too (a replacement id must differ from the prior),
				// but that rejection aborts the whole commit.
				reject(rec, "the revision's replacement is identical to the memory it claims to supersede")
				continue
			}
			// THE ORDERING GUARD (fix-date-blind-reconcile). A revision retires the
			// memory it names, so it may only be assigned to a statement made AFTER
			// that memory became valid. A conversation recounting history states an
			// OLDER fact, and treating it as a revision would retire the current one
			// and report success.
			//
			// ENFORCED HERE AS WELL AS ASKED FOR IN THE PROMPT, because a model
			// instruction is not an invariant, and this package already treats every
			// decision as untrusted until the platform has checked it.
			//
			// REJECTED, NEVER DEGRADED TO "new". Reinterpreting a decision would store
			// memory nothing decided to store, which is the rule the default arm below
			// states for an unjudged candidate and holds equally here. The rejection is
			// also the only way a caller learns the model got the order wrong; a silent
			// "new" would hide it.
			if !obs.revisionAllowed(d.Matched) {
				reject(rec, "the revision would retire a memory that became valid after this conversation took place")
				continue
			}

			// The id ledger. The replacement is checked first: a replacement some
			// other decision already stores, or one this formation retires, cannot be
			// inserted, and the prior then stays current because nothing replaced it.
			prior := idKey{c.Kind, d.Matched.ID}
			repl := idKey{c.Kind, c.ID}
			if led.inserted[repl] || led.written[repl] {
				reject(rec, "the revision's replacement is already stored by another decision in the same formation")
				continue
			}
			if led.retired[repl] {
				reject(rec, "the revision's replacement is a memory another decision in the same formation retires")
				continue
			}
			if led.inserted[prior] || led.written[prior] {
				reject(rec, "the revision would retire a memory another decision in the same formation stores")
				continue
			}

			rec.MatchedId = d.Matched.ID
			if led.retired[prior] {
				// THE SPLIT REVISION. An earlier decision already retires this prior,
				// and a window closes once, so this replacement is written as an
				// ordinary upsert valid from the same boundary. Both decisions said
				// "retire X and store this", and both halves are carried out: X once,
				// each replacement stored. This is not the "degraded to new" the
				// ordering guard forbids, which is about storing memory nothing decided
				// to store; a one-to-many revision ("B owns T" becoming "A owns T" and
				// "B reports to A") is a legitimate decision.
				addWriteAt(req, c, boundary)
				led.written[repl] = true
				continue
			}
			addSupersession(req, c, d.Matched.ID, boundary)
			led.retired[prior] = true
			led.inserted[repl] = true

		default:
			// Reconciliation assigned nothing usable to this candidate. Recorded
			// rather than defaulted: writing a candidate no decision covered would
			// store memory the platform never decided to store.
			reject(rec, "reconciliation returned no usable decision for this candidate")
		}
	}

	// NEW decisions, against the settled ledger.
	for _, i := range deferred {
		c := decisions[i].Candidate
		id := idKey{c.Kind, c.ID}
		if led.retired[id] {
			// The formation cannot both keep and retire one row.
			reject(out.candidates[i], "this memory is retired by another decision in the same formation")
			continue
		}
		if led.inserted[id] {
			// A revision's replacement already stores this exact content (ids are
			// content-derived), so a second write would only collide with it. The
			// candidate keeps its NEW decision: its memory is stored.
			continue
		}
		addWrite(req, c, obs)
		led.written[id] = true
	}
	return out
}

// idKey names one row a commit touches. The kind is part of it because the
// substrate's id rules are per table: a chunk and an edge never collide.
type idKey struct {
	kind Kind
	id   string
}

// idLedger is what a commit under construction already does to each id: written
// through an upserting section, retired as a supersession's prior, or inserted as
// a supersession's replacement.
type idLedger struct {
	written, retired, inserted map[idKey]bool
}

func newIDLedger() idLedger {
	return idLedger{written: map[idKey]bool{}, retired: map[idKey]bool{}, inserted: map[idKey]bool{}}
}

// addWrite maps a NEW decision onto the commit's idempotent write sections.
//
// ValidAt carries the conversation's instant only where the caller DECLARED one;
// otherwise it is nil and each memory type keeps the substrate default it has
// always had. See the observation type for why that distinction is not cosmetic.
func addWrite(req *agentpb.CommitMemoryRequest, c Candidate, obs observation) {
	addWriteAt(req, c, obs.validAtWrite())
}

// addWriteAt is addWrite with an explicit valid-time start: nil for the substrate
// default, or the supersession boundary for a split revision's extra replacement.
func addWriteAt(req *agentpb.CommitMemoryRequest, c Candidate, validAt *timestamppb.Timestamp) {
	switch c.Kind {
	case KindFact:
		req.Vectors = append(req.Vectors, &agentpb.VectorChunk{
			ChunkId:    c.ID,
			RawContent: c.Text,
			Metadata:   factMetadata(c, req.GetLog().GetStepId()),
			ValidAt:    validAt,
		})
	case KindRelationship:
		if req.Graph == nil {
			req.Graph = &agentpb.GraphWrite{}
		}
		// The two entity nodes are written alongside the edge, in the same request:
		// an edge may only connect nodes in the same slice, and writing the edge
		// against nodes that might not exist would fail the whole commit. Node writes
		// are idempotent create-or-replace on the derived id, so an entity mentioned
		// by ten relationships is one node.
		//
		// Each node carries its entity CLASS where one was resolved
		// (add-memory-ontology). Label is what the entity is CALLED and NodeType is
		// what it is a KIND of; both are written and neither is derived from the
		// other. An unclassified entity leaves NodeType empty, which the commit path
		// reads as "supplies no class" and omits from the write entirely, so it
		// neither overwrites an existing class nor spends this node's one assign-once
		// write on a non-answer.
		req.Graph.Nodes = append(req.Graph.Nodes,
			&agentpb.GraphNode{NodeId: c.SourceID, Label: c.Source, NodeType: c.SourceClass},
			&agentpb.GraphNode{NodeId: c.TargetID, Label: c.Target, NodeType: c.TargetClass})
		req.Graph.Edges = append(req.Graph.Edges, &agentpb.GraphEdge{
			EdgeId:           c.ID,
			SourceNodeId:     c.SourceID,
			TargetNodeId:     c.TargetID,
			RelationshipType: c.Type,
			Metadata:         c.Attributes,
			ValidAt:          validAt,
		})
	}
}

// addSupersession maps a REVISED decision onto the commit's supersession section:
// close the prior assertion's valid-time window at the boundary, insert the
// replacement. Never a re-upsert of the prior id, which would replace the stored
// content and destroy exactly the history this decision preserves.
func addSupersession(req *agentpb.CommitMemoryRequest, c Candidate, priorID string, boundary *timestamppb.Timestamp) {
	if req.Supersessions == nil {
		req.Supersessions = &agentpb.SupersessionWrite{}
	}
	switch c.Kind {
	case KindFact:
		req.Supersessions.Chunks = append(req.Supersessions.Chunks, &agentpb.ChunkSupersession{
			PriorChunkId: priorID,
			NewChunk: &agentpb.VectorChunk{
				ChunkId:    c.ID,
				RawContent: c.Text,
				// The REPLACEMENT is a new chunk stating the revised fact, so it
				// carries this conversation's provenance exactly as a new fact does.
				// The chunk it retires keeps its own, which is the point: the retired
				// fact still names the conversation that produced it.
				Metadata: factMetadata(c, req.GetLog().GetStepId()),
				ValidAt:  boundary,
			},
		})
	case KindRelationship:
		// The replacement edge's endpoints are written too. A revision may introduce
		// an entity the workspace has never seen ("moved to Osaka" where Osaka is
		// new), and an edge naming an absent node aborts the commit.
		if req.Graph == nil {
			req.Graph = &agentpb.GraphWrite{}
		}
		// The class rides here too, on the same terms as the ordinary write above. A
		// superseded relationship still writes its two entity nodes, and leaving the
		// class off this path would mean an entity first seen in a revision stayed
		// unclassified until some later formation happened to assert it again.
		req.Graph.Nodes = append(req.Graph.Nodes,
			&agentpb.GraphNode{NodeId: c.SourceID, Label: c.Source, NodeType: c.SourceClass},
			&agentpb.GraphNode{NodeId: c.TargetID, Label: c.Target, NodeType: c.TargetClass})
		req.Supersessions.Edges = append(req.Supersessions.Edges, &agentpb.EdgeSupersession{
			PriorEdgeId: priorID,
			NewEdge: &agentpb.GraphEdge{
				EdgeId:           c.ID,
				SourceNodeId:     c.SourceID,
				TargetNodeId:     c.TargetID,
				RelationshipType: c.Type,
				Metadata:         c.Attributes,
				ValidAt:          boundary,
			},
		})
	}
}

// factMetadata is a formed fact's stored metadata: the validated extracted
// attributes, plus the platform's provenance (add-formation-source-reference).
//
// A NEW MAP EVERY TIME, never the candidate's own. The candidate is shared with the
// receipt and, for a revision, with a second write, and stamping into its map would
// leak the platform's keys back into what the receipt reports as extracted.
//
// The step reference is unconditional and the turn list is not. A fact always came
// from a conversation, so the step is always knowable; a fact only sometimes has a
// usable claim about WHERE in that conversation, and an absent turn list says so
// honestly rather than pointing at turn 0 by default. The pair is the difference
// between "somewhere in this conversation" and "these turns", and a reader can tell
// which they were given.
//
// Room for these keys was already checked by Validate, which counts them against the
// per-item bound before anything reaches here.
func factMetadata(c Candidate, stepID string) map[string]string {
	if stepID == "" {
		// No step means no provenance to record. Not reachable through Form, which
		// always builds the request with its log step, and left as the honest answer
		// rather than a panic for any future caller that assembles a commit itself.
		return c.Attributes
	}
	out := make(map[string]string, len(c.Attributes)+2)
	for k, v := range c.Attributes {
		out[k] = v
	}
	out[keySourceStep] = stepID
	if len(c.SourceTurns) > 0 {
		out[keySourceTurns] = joinInts(c.SourceTurns)
	}
	return out
}

func reject(rec *agentpb.FormedCandidate, reason string) *agentpb.FormedCandidate {
	rec.Decision = agentpb.MemoryDecision_MEMORY_DECISION_REJECTED
	rec.RejectionReason = reason
	return rec
}

func matchedID(d Decision) string {
	if d.Matched == nil {
		return ""
	}
	return d.Matched.ID
}

func kindPB(k Kind) agentpb.CandidateKind {
	switch k {
	case KindFact:
		return agentpb.CandidateKind_CANDIDATE_KIND_FACT
	case KindRelationship:
		return agentpb.CandidateKind_CANDIDATE_KIND_RELATIONSHIP
	}
	return agentpb.CandidateKind_CANDIDATE_KIND_UNSPECIFIED
}

// turnsLogStep renders the submitted turns into the execution-log step that rides
// in the SAME commit as the memory formed from them.
//
// Same commit, same timestamp, deliberately: it is what makes a formation auditable
// against its input. Without it a caller could see what the agent remembered and
// have no way to see what it was told, and a poisoned memory could not be traced to
// the conversation that caused it.
//
// The step id is derived from the rendered turns (normalized, like a candidate id),
// so every formation of one conversation into a scope names the same step. The log
// does NOT converge on its own: it is append-only and a reused step id is a
// conflict. What makes a repeat converge is the formation commit, which writes the
// step only if the scope has not recorded it yet and otherwise keeps the one an
// earlier formation wrote (fix-reform-step-conflict). The facts a repeat forms then
// reference that step, which holds the same conversation.
//
// IT CARRIES ITS OWN TURN BOUNDARIES (add-formation-source-reference). The step holds
// the whole rendered conversation in one string, and a fact that points at "turn 4"
// is useless unless a reader can find turn 4 in it. The offsets make the step
// self-describing, so any consumer slices it the same way rather than each writing
// its own parser for the prompt format, and none of them has to be wrong about a
// turn whose content contains a newline or a line shaped like a turn header.
func turnsLogStep(scopeID, prompt string, offsets []int) *agentpb.ExecutionLogStep {
	step := &agentpb.ExecutionLogStep{
		StepId:         deriveID("frm", scopeID, prompt),
		ToolUsed:       "memory:form",
		ToolInput:      prompt,
		ThoughtProcess: fmt.Sprintf("memory formation over %d characters of submitted conversation", len(prompt)),
	}
	if len(offsets) > 0 {
		step.Metadata = map[string]string{keyTurnOffsets: joinInts(offsets)}
	}
	return step
}

// joinInts renders an ascending index list as the comma-joined value both provenance
// keys use. One format for the turn list and the offset list, so a reader learns it
// once.
func joinInts(ns []int) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}
