package subcmds

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
)

// Context assembly for the LongMemEval harness: what the GENERATOR is handed,
// which is a different question from what retrieval returned.
//
// WHY THIS IS A SEPARATE STAGE AT ALL. The measured facts say accuracy is not
// retrieval-limited: on the structural subset, k=10 to k=30 moved coverage ten
// points and accuracy zero, so the questions that fail were handed their
// evidence and still failed. What a failing question is handed today is a flat
// rank-ordered list of isolated turns: an assistant reply with no idea what it
// was replying to, session 31 above session 4, and the date repeated on every
// line. Rounds and chronology are the cheapest change to that, and this file is
// where it happens.
//
// IT READS THE DATASET, NOT THE STORE. Expanding a hit to its round means
// rendering a turn the query did not return, and there is no chunk-by-id read on
// the store to fetch it with. Inventing one to measure a prompt change would be
// the wrong order: per-turn ingest is deterministic (five repeat sweeps recorded
// byte-identical chunk counts) and renderTurn is the function that produced the
// text, so rendering the neighbour from the dataset proves exactly the same
// thing about the generator at no platform cost.
//
// NOTHING HERE FEEDS A METRIC. cover@k, srecall, any@k and channel attribution
// are computed on the unexpanded hit set before any of this runs. Expansion can
// pull in a gold evidence turn the query missed, and crediting retrieval for it
// would make two runs that differ only in rendering report different recall.

// The two context layouts. ctxRanked is the DEFAULT, and that is a measured
// decision rather than a conservative one.
//
// The round layout was built by this change on the reasoning below, and then
// lost to the flat list it was meant to beat: paired on 90 questions at three
// draws each off one ingest, ranked 92.6% against rounds 91.5%, with 80 of 90
// questions scoring identically and a 4-6 split among the ten that moved. That
// is noise, and rounds paid about 4.15x the context characters for it, because
// the partner of a retrieved user turn is usually a long assistant reply.
//
// Rounds stays as a flag because the result is about expanding EVERY hit
// unconditionally, not about rounds as an idea: the expansion spends most of its
// extra context on turns carrying nothing (one rendered block was "user: Hi Chat
// / assistant: Hello! How can I assist you today?"). Selective expansion is the
// next thing to measure against this baseline.
// ctxHistory is the formation arm's mode (add-superseded-memory-context): the ranked
// list, then a labelled block of SUPERSEDED chunks each carrying the period it held.
//
// It exists because the formation arm was being judged with its distinguishing
// feature switched off. Formation retires a fact when a later one contradicts it, and
// the ordinary query hides retired chunks by design, so a question asking for the
// EARLIER value ("how many engineers before the change") was unanswerable from a
// workspace that held the answer. Three of the nine classified losses in the
// 90-question comparison are that shape.
//
// Unlike rounds, it reads the STORE rather than the dataset: the superseded block
// comes from a second query, because a retired chunk's text and window exist only in
// the workspace. That also means it is the one mode whose block cannot be reproduced
// from the corpus, which is why the counters live in the results file.
// ctxSource is the formation arm's second appendix mode (add-formation-source-
// reference): the ranked list, then the conversation TURNS the retrieved facts were
// extracted from, followed back through the reference each formed chunk carries.
//
// It exists for the other half of the formation gap. Where history answers "what did
// this workspace used to hold", source answers "what did the conversation actually
// say", which is the question four of the nine classified losses turn on: the
// evidence chunk was retrieved and the answer still was not in it, because
// extraction compressed the detail away. The fact stays the thing that is SEARCHED;
// the turn is what the generator gets to read.
// ctxAttributed is the source mode with a gate on it (add-attribution-gated-
// expansion): the same bounded prefix, the same step read, the same label, and a
// different answer to "which of this fact's turns does the generator see".
//
// It exists because the source measurement was directional rather than uniform.
// Expansion lifted the types whose fact had lost a detail (temporal-reasoning 80.0%
// to 97.8%, single-session-assistant 44.4% to 64.4%) and REGRESSED the type whose
// fact had cleanly resolved the question (single-session-preference 86.7% ranked to
// 73.3% expanded, the largest blocks in the run). Clipping every turn to its head
// then recovered preference and returned the assistant type to its unexpanded score
// to the decimal, so no length rule serves both: the two need opposite treatment of
// the same turn role.
//
// What separates them is not length and not question type, which a caller cannot
// see anyway. It is whose statement the retrieved fact is. An agent-authored fact
// needs its assistant turn whole, because the specifics are spread through it; a
// user-authored fact needs its own short user turn, and the long assistant turn
// beside it is what buried the one-line preference answer.
// ctxCombined is that gate plus the history mode's superseded block: the ranked
// list, what this workspace used to hold, and what the conversation actually said.
//
// The two appendices won different question types on the same arm (history took
// knowledge-update 75.6% to 88.9%, source took temporal-reasoning to 97.8%), and no
// run has yet given one workspace both. Each block is still omitted when it has
// nothing, so a question with only one of them renders identically to that block's
// own mode and the modes stay comparable.
const (
	ctxRounds     = "rounds"
	ctxRanked     = "ranked"
	ctxHistory    = "history"
	ctxSource     = "source"
	ctxAttributed = "attributed"
	ctxCombined   = "combined"
)

// agentMarkers classify a retrieved fact as the AGENT's statement.
//
// They are the phrasing the extraction prompt requires such a fact to carry
// ("Write such a fact so it says the agent supplied it"), not a guess about how the
// model writes: attribution lives in the fact's text by design, since
// fix-formation-assistant-output-loss weighed a `speaker` field on the extraction
// schema and rejected it to keep that schema small.
//
// START-ANCHORED, and that is measured rather than cautious. Over 840 retrieved
// facts of the two types this gate turns on (2026-09-19), matching the marker
// ANYWHERE in the fact adds exactly one hit against the prefix rule, and that hit is
// wrong: "The user requested that the assistant generate passages ..." is a fact
// about what the USER asked for. Subject position is what makes the marker mean
// "the agent said this" rather than "this mentions the agent".
//
// Matched share on the same 840: single-session-assistant 100 of 390 (25.6%),
// single-session-preference 77 of 450 (17.1%). An opening-phrase census over them
// found "the user" 471, "the assistant" 177, and every other opener a date clause;
// no "the AI", "the chatbot" or other agent phrasing occurs at all.
//
// "the agent" never fired in that corpus and is kept anyway: the prompt licenses
// both words, and a set that named only the one this corpus produced would describe
// LongMemEval rather than the platform.
var agentMarkers = []string{"the assistant", "the agent"}

// attributionRule is what the results file records beside a gated run's score, so a
// number is never read without knowing which classifier produced it. Widening the
// set is a different classifier and therefore a different measurement.
const attributionRule = `"the assistant", "the agent"; start-anchored, case-insensitive`

// agentAttributed is the gate's classifier. It reads the FACT and nothing else: not
// the dataset's question type, not the abstention marking, and not the role of the
// turns the fact references.
//
// The last exclusion is the one that matters. A user-authored fact referencing a
// long assistant turn is precisely the case this gate exists to catch, so deriving
// the fact's attribution from that turn's role would classify it as the agent's,
// render the turn whole, and reproduce the regression. The fact's text classifies;
// the turn's role filters. Two signals, two jobs.
//
// An unmarked fact classifies as the user's, which is the restrictive side: the
// prompt marks an agent-supplied fact, so an unmarked one is not known to be the
// agent's.
func agentAttributed(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	for _, m := range agentMarkers {
		if strings.HasPrefix(t, m) {
			return true
		}
	}
	return false
}

// roleUser is the word formation writes for a user turn (`roleWord`, in the
// cognition package). The gate compares against it rather than against "not
// assistant", so a system or tool turn is treated as not-the-user's too.
const roleUser = "user"

// turnSpeaker reads the speaker off the header formation wrote at the start of a
// rendered turn: "[4] user: ..." or "[4] assistant (STRUCTURE-BEARING: table): ...".
//
// It reads a turn the OFFSETS already located, and never scans the step to find one.
// That division is the whole point of the offsets: a turn's text can contain a line
// shaped like another turn's header, so anything that located turns by parsing would
// sometimes hand the generator a passage the fact does not name.
//
// A header it cannot read reports false, and the caller treats that as "not
// confirmed the user's". Restrictive on purpose: the alternative lets an unreadable
// header smuggle a long assistant turn into exactly the expansion the gate exists to
// prevent.
func turnSpeaker(rendered string) (string, bool) {
	s := strings.TrimLeft(rendered, " \t")
	if !strings.HasPrefix(s, "[") {
		return "", false
	}
	end := strings.Index(s, "] ")
	if end < 0 {
		return "", false
	}
	if _, err := strconv.Atoi(s[1:end]); err != nil {
		return "", false
	}
	rest := s[end+2:]
	stop := strings.IndexAny(rest, ":(")
	if stop < 0 {
		return "", false
	}
	role := strings.TrimSpace(rest[:stop])
	if role == "" {
		return "", false
	}
	return role, true
}

// lmeDateLayout parses LongMemEval's haystack_dates ("2023/05/20 (Sat) 02:21").
const lmeDateLayout = "2006/01/02 (Mon) 15:04"

// lmeChunkID is the per-turn ingest's chunk id: the turn's coordinate in the
// haystack, which is what makes round expansion arithmetic rather than a lookup.
func lmeChunkID(si, ti int) string {
	return fmt.Sprintf("s%d_t%d", si, ti)
}

// parseChunkID reads a chunk id back into its coordinate. The round-trip
// comparison is the validation: it rejects a formed chunk's content-derived id,
// and anything else that merely starts like a coordinate.
func parseChunkID(id string) (si, ti int, ok bool) {
	if n, err := fmt.Sscanf(id, "s%d_t%d", &si, &ti); err != nil || n != 2 {
		return 0, 0, false
	}
	if si < 0 || ti < 0 || lmeChunkID(si, ti) != id {
		return 0, 0, false
	}
	return si, ti, true
}

// stageBQuestion is what context assembly and the generation prompt read from a
// benchmark item, whichever corpus it came from (add-locomo-harness design D6).
//
// It is the seam two harnesses share, and it is drawn around what stage B actually
// reads rather than around either corpus's item type. Every block builder below
// already takes only matches and steps; the item is read for the question, its
// date, and (in the rounds layout) the turns around a hit.
type stageBQuestion interface {
	// promptText is the question as asked.
	promptText() string
	// promptDate is the "current date" the generator is told, or "" when the corpus
	// gives none.
	promptDate() string
	// corpusLabels is the item's dataset labels: its type or category, and whether it
	// is an abstention item.
	//
	// ON THE INTERFACE AND READ BY NOTHING, which is the point rather than an
	// oversight. Narrowing the interface to exclude them would delete the guard
	// genPrompt's comment describes: the test that two items with identical text and
	// opposite labels produce identical prompts is only meaningful while the prompt
	// builder could have branched.
	corpusLabels() (kind string, abstention bool)
	// rounds is the item's round expander, or nil for a corpus whose chunks carry no
	// turn coordinate to expand from.
	rounds() roundExpander
}

// roundExpander renders retrieved matches in the rounds layout: each hit expanded to
// its conversational round, grouped by session, sessions in date order. It reports
// whether the dates ordered the sessions, and whether the rendering was possible at
// all; a false ok falls the question back to the ranked rendering.
type roundExpander interface {
	expandRounds(matches []agentstore.SemanticMatch) (body string, dated, ok bool)
}

// The LongMemEval adapter. lmeQuestion satisfies stageBQuestion by value, so every
// existing caller passes it unchanged.
func (q lmeQuestion) promptText() string { return q.Question }
func (q lmeQuestion) promptDate() string { return q.QuestionDate }
func (q lmeQuestion) corpusLabels() (string, bool) {
	return q.QuestionType, q.isAbstention()
}
func (q lmeQuestion) rounds() roundExpander { return lmeRounds{q: q} }

// lmeRounds is the LongMemEval round expander: roundContext over the item's own
// haystack, whose chunk ids are positional turn coordinates.
type lmeRounds struct{ q lmeQuestion }

func (r lmeRounds) expandRounds(matches []agentstore.SemanticMatch) (string, bool, bool) {
	return roundContext(r.q, matches)
}

// assembleContext renders the retrieved matches as the generator's context. It
// returns the context body, the mode that actually built it, and a note for
// --judge-debug when the rendering had to give something up.
//
// The mode it returns is not always the mode it was asked for: a chunk id that
// is not a turn coordinate cannot be expanded, so that question falls back to
// the ranked rendering and says so. The results file records the returned mode
// per question, so what a number was measured under is never inferred.
//
// superseded is the history mode's second query result and steps is the source
// mode's step read. Both are passed to EVERY mode rather than only their own, so the
// signature says what the renderings have available; a mode ignores what it does not
// use, and a run in that mode never issues the read that would fill it.
func assembleContext(mode string, q stageBQuestion, matches, superseded []agentstore.SemanticMatch,
	steps map[string]agentstore.LogStep,
) (body, used, note string, counts sourceCounts) {
	switch mode {
	case ctxRounds:
		if rx := q.rounds(); rx != nil {
			if body, dated, ok := rx.expandRounds(matches); ok {
				if !dated {
					note = "session dates did not parse; sessions are in haystack order"
				}
				return body, ctxRounds, note, counts
			}
		}
		if len(matches) > 0 {
			note = "a retrieved chunk id is not a turn coordinate; context fell back to the ranked rendering"
		}
	case ctxHistory:
		// The mode is reported as history even when the block is empty, which is the
		// opposite of the rounds fallback and deliberate. Rounds falls back because it
		// COULD NOT render what it was asked for; an empty superseded block is history
		// rendering correctly over a workspace that has retired nothing, and reporting
		// ranked there would make the results file unable to distinguish "no
		// supersessions" from "the mode was refused".
		body, dropped := historyContext(matches, superseded)
		return body, ctxHistory, supersededNote(dropped), counts
	case ctxAttributed:
		// Reported as attributed on the same terms the source mode is reported when
		// nothing resolves: an empty block is the gate working over chunks that carry
		// no usable reference, and the counters say which happened.
		body, c := attributedContext(matches, steps)
		return body, ctxAttributed, joinNotes([]string{gateNote(c), sourceNote(c)}), c
	case ctxCombined:
		// Each block is built by the mode that owns it and appended only when it has
		// something, so a question with one block renders identically to that block's
		// own mode and a question with neither renders identically to ranked.
		sup, dropped := supersededBlock(superseded)
		src, c := sourcesBlock(matches, steps, true)
		notes := []string{gateNote(c), supersededNote(dropped), sourceNote(c)}
		return rankedContext(matches) + sup + src, ctxCombined, joinNotes(notes), c
	case ctxSource:
		// Reported as source even when nothing resolved, for the reason history is
		// reported when its block is empty: an empty Sources block is the mode working
		// over chunks that carry no usable reference, and reporting ranked would make
		// the results file unable to tell that from the mode being refused. The
		// counters say which happened.
		body, c := sourceContext(matches, steps)
		return body, ctxSource, sourceNote(c), c
	}
	return rankedContext(matches), ctxRanked, note, counts
}

// sourceNote says what the expansion could not deliver, for --judge-debug.
func sourceNote(c sourceCounts) string {
	switch {
	case c.unresolved > 0 && c.missingTurns > 0:
		return fmt.Sprintf("%d chunk(s) referenced a step that did not resolve and %d carried no turn list",
			c.unresolved, c.missingTurns)
	case c.unresolved > 0:
		return fmt.Sprintf("%d chunk(s) referenced a step that did not resolve", c.unresolved)
	case c.missingTurns > 0:
		return fmt.Sprintf("%d chunk(s) carried no turn list to expand", c.missingTurns)
	}
	return ""
}

// gateNote says what the gate DID on this question, for --judge-debug. Unlike the
// other notes it reports a normal outcome rather than something the rendering gave
// up: reading a gated context without knowing how its facts classified is reading
// the wrong half of the evidence, since a question whose facts all classified one
// way was rendered by one rule and nothing was gated at all.
func gateNote(c sourceCounts) string {
	if c.agentFacts+c.userFacts == 0 {
		return ""
	}
	return fmt.Sprintf("gate: %d agent-attributed, %d user-attributed; %d turn(s) whole, %d withheld, %d admitted by both",
		c.agentFacts, c.userFacts, c.wholeTurns, c.withheldTurns, c.bothRuleTurns)
}

// supersededNote says what the superseded block had to drop.
func supersededNote(dropped int) string {
	if dropped == 0 {
		return ""
	}
	return fmt.Sprintf("%d superseded match(es) carried no valid-time end and were dropped from the block", dropped)
}

// joinNotes renders a mode's notes as one line, skipping the empty ones, so a
// combined question reports both halves or neither.
func joinNotes(notes []string) string {
	var out []string
	for _, n := range notes {
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, "; ")
}

// The platform's provenance keys, as a formed chunk and its step carry them
// (add-formation-source-reference). Read here, never written: the harness follows
// references the platform stamped.
const (
	keySourceStep  = "jennah.source_step"
	keySourceTurns = "jennah.source_turns"
	keyTurnOffsets = "jennah.turn_offsets"
)

// sourceExpandDepth bounds how many of the highest-ranked retrieved chunks get
// expanded to their source turns.
//
// SET FROM A MEASUREMENT, not a guess. Expanding all thirty retrieved chunks was
// piloted against prod (`031748ae`, 2026-09-09) and produced a 23,934-character block
// over a 4,672-character ranked context: 6.1x, against the 4.15x that got the round
// mode rejected for buying nothing. The per-chunk bounds already in place cap what
// ONE chunk contributes and say nothing about thirty of them, and one rendered turn
// there was a full ASCII diagram from an assistant reply.
//
// The cost is the smaller half of the reason. A 6x rendering cannot answer the
// question this mode exists to ask: the ranked control carries no comparable text, so
// an accuracy gain would be unattributable between "the source turns held the missing
// detail" and "the generator was handed six times more to read". Bounding the
// expansion is what keeps the comparison about provenance rather than volume.
//
// It bounds EXPANSION and never RETRIEVAL: chunks past the depth are rendered in the
// ranked half exactly as before, so every retrieval metric is untouched by
// construction.
//
// A CONSTANT RATHER THAN A FLAG, because the depth is not what is being measured and
// a knob invites a sweep nobody planned. It is one line to change and a re-score off
// the kept agents costs minutes, so it becomes a flag the day the depth matters.
const sourceExpandDepth = 10

// sourceLabel introduces the expanded turns. Like the superseded label it explains
// itself, because generation guidance never reads a dataset label and the same
// sentence has to serve every question type.
const sourceLabel = "Sources (the conversation passages the facts above were drawn from):"

// sourceCounts is what a source-mode question reports. All four are REPORTED and
// none is a metric: the first two are the mode's context cost, and the last two say
// whether the platform delivered the reference the mode depends on.
type sourceCounts struct {
	// turns rendered, and how many characters the block added.
	turns int
	chars int
	// missingTurns is retrieved chunks carrying a step reference but no turn list:
	// the model's attribution was unusable, so there is nothing to expand to.
	missingTurns int
	// unresolved is retrieved chunks whose step the read did not return. That is a
	// PLATFORM defect rather than a model shortfall, which is why it is counted
	// apart from missingTurns.
	unresolved int
	// clipped is rendered turns that exceeded sourceTurnClipChars and were cut to
	// their head. Part of the mode's cost accounting: it says how much of the block
	// the generator saw was a passage's beginning rather than the passage.
	clipped int

	// The gate's counters (add-attribution-gated-expansion). All five are ZERO in the
	// ungated source mode, which classifies nothing, so an ungated run is readable as
	// the mode it always was.
	//
	// agentFacts and userFacts are how the expandable chunks classified. Their ratio
	// is the guard the whole measurement rests on: a run whose classifier matched
	// nothing renders precisely what a clipped source run renders, so it would score
	// as an ordinary null rather than as a measurement that never happened.
	agentFacts int
	userFacts  int
	// wholeTurns is turns rendered unclipped under the agent rule, and withheldTurns
	// is referenced turns the user rule refused because they were not the user's.
	// Together they say whether the gate had anything to act on: a near-zero
	// withheld count means the gate did not gate, which is a different finding from
	// gating not helping.
	wholeTurns    int
	withheldTurns int
	// bothRuleTurns is turns an agent-attributed chunk and a user-attributed chunk
	// both referenced, where the permissive rule decided the rendering. Counted so a
	// reader cannot take the two rules for disjoint.
	bothRuleTurns int
}

// sourceTurnClipChars bounds how much of ONE rendered turn the Sources block shows.
//
// SET FROM THE CORPUS, and the corpus is unambiguous about where the volume is. Over
// every LongMemEval haystack turn: user turns p50 184, p90 369 characters; assistant
// turns p50 1,704, p90 2,862. Unclipped expansion regressed `single-session-preference`
// 86.7% → 73.3% with the largest blocks in the run, and the spot check showed
// attribution was CORRECT: the expanded assistant turns were 1,500-character recipe
// dumps burying a one-line fact. The cost was volume per turn, which neither the depth
// bound nor the per-chunk turn cap touches.
//
// At 600, 97% of user turns render whole (the winning questions' phrasing, "three
// weeks now", "under my bed", lives there) and 89% of assistant turns are clipped.
//
// HEAD-CLIP, NOT DROP. An assistant recommendation names its subject early, so the
// head is where the fact-bearing part of a long assistant turn usually sits, and
// `single-session-assistant` is the type expansion lifted most (44.4% → 64.4%).
// Dropping long turns would cost it exactly the specifics it needs; clipping keeps
// them and cuts the tail. Whether 600 is the right place to cut is what the clipped
// arm measures against the unclipped one.
//
// A constant, recorded per run as source_clip_chars, for the reasons the depth is.
const sourceTurnClipChars = 600

// clipTurn cuts a rendered turn to its head when it exceeds the clip length, marking
// the cut with the shown and total lengths so the generator knows it was handed part
// of a passage and how much. Rune-based, so a multi-byte character is never split.
func clipTurn(s string) (string, bool) {
	r := []rune(s)
	if len(r) <= sourceTurnClipChars {
		return s, false
	}
	return string(r[:sourceTurnClipChars]) +
		fmt.Sprintf(" … [clipped: showing %d of %d characters]", sourceTurnClipChars, len(r)), true
}

// parseIntList reads one of the comma-joined index lists the platform writes. A
// malformed element makes the WHOLE list unusable rather than yielding a partial
// one: these lists are positions, and half a position list would slice a step at the
// wrong places and render a turn that is not the turn the fact names.
func parseIntList(s string) ([]int, bool) {
	if strings.TrimSpace(s) == "" {
		return nil, false
	}
	parts := strings.Split(s, ",")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// turnAt slices one rendered turn out of a step, using the step's own turn offsets.
//
// BY OFFSET, NEVER BY PARSING. The offsets exist precisely so this is arithmetic:
// a turn's text can span lines and can contain a line shaped like another turn's
// header, so scanning the step for "[4] " would sometimes cut in the wrong place and
// hand the generator a passage the fact does not name.
func turnAt(step agentstore.LogStep, offsets []int, turn int) (string, bool) {
	if turn < 0 || turn >= len(offsets) {
		return "", false
	}
	body := step.ToolInput
	start := offsets[turn]
	end := len(body)
	if turn+1 < len(offsets) {
		end = offsets[turn+1]
	}
	// The offsets were written against this exact string, so anything out of range
	// means the two disagree; render nothing rather than a mis-sliced passage.
	if start > len(body) || end > len(body) || start > end {
		return "", false
	}
	return strings.TrimRight(body[start:end], "\n"), true
}

// expandable is the prefix of the ranking that gets expanded: the highest-ranked
// chunks, bounded by sourceExpandDepth. Everything the source mode counts or renders
// is computed over exactly this slice, so the read, the rendering and the counters
// cannot disagree about which chunks were candidates.
func expandable(matches []agentstore.SemanticMatch) []agentstore.SemanticMatch {
	if len(matches) > sourceExpandDepth {
		return matches[:sourceExpandDepth]
	}
	return matches
}

// sourceStepIDs is the distinct steps the EXPANDABLE prefix references, in
// first-reference order. It is what the caller fetches before rendering, so one read
// serves the whole question, and bounding it here means a question whose deeper hits
// come from other conversations does not pay to read steps nothing will render.
func sourceStepIDs(matches []agentstore.SemanticMatch) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range expandable(matches) {
		id := m.Metadata[keySourceStep]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// sourceContext renders the ranked list followed by the Sources block: for every
// retrieved chunk whose reference resolves, the turns it was drawn from, each turn
// once however many chunks name it, grouped by step in first-reference order.
//
// The REFERENCED TURNS ONLY, never their conversational round. Whether a partner
// turn helps is a separate measurement, and the round mode already showed what
// unconditional expansion costs (4.15x the context for nothing).
//
// When nothing resolves the body is BYTE-IDENTICAL to rankedContext, label included,
// so one flag drives a paired run and a per-turn run is its own ranked control.
func sourceContext(matches []agentstore.SemanticMatch, steps map[string]agentstore.LogStep) (string, sourceCounts) {
	block, counts := sourcesBlock(matches, steps, false)
	return rankedContext(matches) + block, counts
}

// attributedContext is sourceContext with the gate on: same prefix, same read, same
// label, and the rendering decided per fact by whose statement it says it is.
func attributedContext(matches []agentstore.SemanticMatch, steps map[string]agentstore.LogStep) (string, sourceCounts) {
	block, counts := sourcesBlock(matches, steps, true)
	return rankedContext(matches) + block, counts
}

// admission is how one referenced turn reached the block: named by an
// agent-attributed chunk, by a user-attributed one, or by both.
//
// Both is not an error and not rare: one turn can be the source of the agent's
// recommendation and of the user's statement that prompted it.
type admission struct{ agent, user bool }

// sourcesBlock builds the Sources block alone, without the ranked half, so the two
// appendix blocks can be composed in the combined mode without either knowing about
// the other.
//
// WHEN gated, two rules decide what the generator sees:
//
//   - An agent-attributed chunk contributes every referenced turn that resolves, and
//     each renders WHOLE. The clip is refused here deliberately: clipping to a head
//     was measured to return single-session-assistant to its unexpanded score exactly,
//     because what an agent-authored fact loses is distributed through a long turn
//     rather than stated at its start.
//   - A user-attributed chunk contributes only those referenced turns the step records
//     as the user's, clipped as before. The withheld ones are the measured regression:
//     correctly attributed facts whose referenced assistant turns were long instruction
//     dumps burying a one-line answer.
//
// A turn both rules reach renders whole, once. The permissive rule wins because
// withholding it would forfeit exactly the turns the agent rule exists to deliver.
//
// WHEN NOT gated the behaviour is what the source mode always did, byte for byte:
// every referenced turn renders, every one of them clipped, and none of the gate's
// counters moves.
func sourcesBlock(matches []agentstore.SemanticMatch, steps map[string]agentstore.LogStep, gated bool) (string, sourceCounts) {
	var counts sourceCounts
	// Per step, the turns to render, deduplicated. Steps keep first-reference order;
	// turns within a step are rendered ascending, which is conversation order.
	//
	// Over the EXPANDABLE PREFIX only. The ranked half still carries every retrieved
	// chunk; what the bound removes is the expansion, and with it the counting: a
	// chunk past the depth was never a candidate, so reporting it as missing a turn
	// list or as unresolved would claim a delivery failure this run did not look for.
	// The classification follows the same bound, for the same reason.
	wanted := map[string]map[int]*admission{}
	var order []string
	for _, m := range expandable(matches) {
		stepID := m.Metadata[keySourceStep]
		if stepID == "" {
			// Not a formed chunk with a reference at all (a per-turn chunk, or one
			// written before this change). Not counted: there is nothing missing, and
			// nothing to classify either.
			continue
		}
		step, ok := steps[stepID]
		if !ok {
			counts.unresolved++
			continue
		}
		turnList, ok := parseIntList(m.Metadata[keySourceTurns])
		if !ok {
			counts.missingTurns++
			continue
		}
		offsets, ok := parseIntList(step.Metadata[keyTurnOffsets])
		if !ok {
			// The step is there but cannot be sliced, so its turns are unreachable.
			// Counted as unresolved, since it is the same platform-side failure as an
			// absent step from the reader's point of view.
			counts.unresolved++
			continue
		}
		byAgent := gated && agentAttributed(m.RawContent)
		if gated {
			if byAgent {
				counts.agentFacts++
			} else {
				counts.userFacts++
			}
		}
		for _, tn := range turnList {
			text, ok := turnAt(step, offsets, tn)
			if !ok || strings.TrimSpace(text) == "" {
				continue
			}
			if gated && !byAgent {
				if role, ok := turnSpeaker(text); !ok || role != roleUser {
					counts.withheldTurns++
					continue
				}
			}
			if wanted[stepID] == nil {
				wanted[stepID] = map[int]*admission{}
				order = append(order, stepID)
			}
			adm := wanted[stepID][tn]
			if adm == nil {
				adm = &admission{}
				wanted[stepID][tn] = adm
			}
			if byAgent {
				adm.agent = true
			} else {
				adm.user = true
			}
		}
	}
	if len(order) == 0 {
		return "", counts
	}

	var block strings.Builder
	block.WriteString(sourceLabel)
	block.WriteString("\n")
	for _, stepID := range order {
		tns := make([]int, 0, len(wanted[stepID]))
		for tn := range wanted[stepID] {
			tns = append(tns, tn)
		}
		sort.Ints(tns)
		fmt.Fprintf(&block, "From %s:\n", stepID)
		for _, tn := range tns {
			text, ok := turnAt(steps[stepID], mustOffsets(steps[stepID]), tn)
			if !ok {
				continue
			}
			adm := wanted[stepID][tn]
			whole := gated && adm.agent
			if whole {
				counts.wholeTurns++
				if adm.user {
					counts.bothRuleTurns++
				}
			} else {
				var wasClipped bool
				if text, wasClipped = clipTurn(text); wasClipped {
					counts.clipped++
				}
			}
			fmt.Fprintf(&block, "  %s\n", text)
			counts.turns++
		}
	}
	counts.chars = block.Len()
	return block.String(), counts
}

// mustOffsets re-reads a step's offsets during rendering. The caller has already
// established they parse (a step whose offsets do not parse never reaches the
// rendering loop), so this cannot fail there; it returns nil rather than panicking
// so a future caller gets an empty render instead of a crash.
func mustOffsets(step agentstore.LogStep) []int {
	offsets, _ := parseIntList(step.Metadata[keyTurnOffsets])
	return offsets
}

// lmeWindowLayout renders a validity instant to the MINUTE, which is the precision
// the corpus's own session dates carry. Fixed so two scorings of one workspace
// produce the same bytes.
const lmeWindowLayout = "2006-01-02 15:04"

// supersededLabel introduces the retired block. It explains itself in plain terms
// rather than relying on per-question guidance, because generation guidance never
// reads a dataset label: the same sentence has to work for a question about a change
// ("how many did they lead before") and one about the current state.
const supersededLabel = "Superseded (each of these was later replaced; it describes what was true during the stated period only):"

// historyContext renders the ranked list followed by the superseded block. It returns
// the body and how many superseded matches it DROPPED.
//
// A match with no valid-time end is dropped rather than rendered with an open window.
// The superseded arm selects on a closed window, so such a match cannot occur, and
// rendering one as though it held "until now" would tell the generator a retired
// fact is current. Dropping it and counting the drop makes a platform defect show up
// as a missing entry in --judge-debug instead.
//
// When nothing survives, the body is BYTE-IDENTICAL to rankedContext, label included:
// that is what lets one --context flag drive a paired run over both arms, and what
// makes a per-turn history run its own ranked control.
func historyContext(matches, superseded []agentstore.SemanticMatch) (body string, dropped int) {
	block, dropped := supersededBlock(superseded)
	return rankedContext(matches) + block, dropped
}

// supersededBlock builds the retired block alone, without the ranked half, so the
// combined mode can place it between the ranked list and the Sources block without
// either block knowing about the other. It is empty, label included, when nothing
// survives.
func supersededBlock(superseded []agentstore.SemanticMatch) (block string, dropped int) {
	var lines []string
	for _, m := range superseded {
		if m.InvalidAt == nil {
			dropped++
			continue
		}
		end := m.InvalidAt.UTC().Format(lmeWindowLayout)
		// A NULL start means valid since the beginning of time, exactly as every
		// temporal predicate in the store reads it, so it renders as an open start
		// rather than as a guessed instant.
		window := "held until " + end
		if m.ValidAt != nil {
			window = "held " + m.ValidAt.UTC().Format(lmeWindowLayout) + " to " + end
		}
		lines = append(lines, fmt.Sprintf("- [%s] %s", window, m.RawContent))
	}
	if len(lines) == 0 {
		return "", dropped
	}
	var b strings.Builder
	b.WriteString(supersededLabel)
	b.WriteString("\n")
	for _, l := range lines {
		b.WriteString(l)
		b.WriteString("\n")
	}
	return b.String(), dropped
}

// rankedContext is the rendering as it was before rounds existed: a flat
// numbered list of raw chunk contents in rank order.
//
// KEPT EXACTLY, not approximately. Its whole job is to be the control arm: the
// point of --context is to measure the new rendering against the old on the same
// ingested workspaces, and a control that drifted by a newline would quietly
// make every recorded number before this change incomparable.
func rankedContext(matches []agentstore.SemanticMatch) string {
	var b strings.Builder
	for i, m := range matches {
		fmt.Fprintf(&b, "%d. %s\n", i+1, m.RawContent)
	}
	return b.String()
}

// roundContext expands every hit to its conversational round and renders the
// result grouped by session, sessions in date order. It reports whether the
// dates parsed, and whether the whole rendering was possible at all.
func roundContext(q lmeQuestion, matches []agentstore.SemanticMatch) (body string, dated, ok bool) {
	if len(matches) == 0 {
		return "", false, false
	}
	// turns[si] is the set of turn indices to render for session si. A set, so a
	// turn reached by two hits (its own, and as another hit's partner) appears
	// once rather than twice.
	turns := map[int]map[int]bool{}
	add := func(si, ti int) {
		if turns[si] == nil {
			turns[si] = map[int]bool{}
		}
		turns[si][ti] = true
	}
	for _, m := range matches {
		si, ti, parsed := parseChunkID(m.ChunkID)
		if !parsed || si >= len(q.HaystackSessions) || ti >= len(q.HaystackSessions[si]) {
			// One unexpandable id fails the WHOLE question rather than dropping that
			// hit: silently rendering a context short of something retrieval returned
			// would understate the generator's input, and the caller's fallback still
			// shows the model every chunk.
			return "", false, false
		}
		add(si, ti)
		if pi, found := roundPartner(q.HaystackSessions[si], ti); found {
			add(si, pi)
		}
	}

	order := make([]int, 0, len(turns))
	for si := range turns {
		order = append(order, si)
	}
	sort.Ints(order)

	// Date order, ALL OR NOTHING. A mix of dated and index-ordered sessions is
	// worse than either: the model is told the context is chronological and it
	// would not be. One unparseable date among the hit sessions puts every
	// session back in haystack order, and --judge-debug says that happened.
	dated = true
	when := make(map[int]time.Time, len(order))
	for _, si := range order {
		t, err := time.Parse(lmeDateLayout, lmeSessionDate(q, si))
		if err != nil {
			dated = false
			break
		}
		when[si] = t
	}
	if dated {
		sort.SliceStable(order, func(i, j int) bool { return when[order[i]].Before(when[order[j]]) })
	}

	var b strings.Builder
	for n, si := range order {
		if n > 0 {
			b.WriteString("\n")
		}
		// The date goes on the header, once, instead of on every line: in this
		// layout the turns beneath it are all from that session, and repeating it
		// per turn is what the ranked rendering has to do only because its lines
		// arrive from unrelated sessions.
		if date := lmeSessionDate(q, si); date != "" {
			fmt.Fprintf(&b, "Session %d (%s):\n", si+1, date)
		} else {
			fmt.Fprintf(&b, "Session %d:\n", si+1)
		}
		tis := make([]int, 0, len(turns[si]))
		for ti := range turns[si] {
			tis = append(tis, ti)
		}
		sort.Ints(tis)
		for _, ti := range tis {
			// renderTurn is the function that produced the ingested text, called
			// with no date because the header carries it. Retrieved and added turns
			// render identically and the generator cannot tell them apart, which is
			// the point: the round is the unit, not the hit.
			line := renderTurn("", q.HaystackSessions[si][ti])
			if line == "" {
				continue
			}
			fmt.Fprintf(&b, "  %s\n", line)
		}
	}
	return b.String(), dated, true
}

// roundPartner is the other half of turn ti's conversational round: for an
// assistant turn the nearest preceding non-empty user turn, for a user turn the
// nearest following non-empty assistant turn.
//
// A retrieved assistant reply is the case that motivates this. "Yes, the 14th
// works" is a perfect semantic match for a question about scheduling and says
// nothing at all on its own; the user turn above it carries what was being
// agreed to. Empty turns are skipped because ingest skipped them, so the
// neighbour a hit is rendered with is one that exists in the index.
func roundPartner(sess []lmeTurn, ti int) (int, bool) {
	if lmeRole(sess[ti].Role) == agentpb.TurnRole_TURN_ROLE_ASSISTANT {
		for i := ti - 1; i >= 0; i-- {
			if strings.TrimSpace(sess[i].Content) == "" {
				continue
			}
			if lmeRole(sess[i].Role) == agentpb.TurnRole_TURN_ROLE_USER {
				return i, true
			}
		}
		return 0, false
	}
	for i := ti + 1; i < len(sess); i++ {
		if strings.TrimSpace(sess[i].Content) == "" {
			continue
		}
		if lmeRole(sess[i].Role) == agentpb.TurnRole_TURN_ROLE_ASSISTANT {
			return i, true
		}
	}
	return 0, false
}
