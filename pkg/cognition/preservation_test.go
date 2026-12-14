package cognition

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// A preservation claim is checked against text the platform already holds. These
// tests are the checking, from the model's side: what it takes to have a claim
// honoured, and the three ways to have one thrown away.

const tableTurn = "Here is the rotation:\n\n| agent | shift |\n|-------|-------|\n| Admon | early |\n| Magdy | late  |"

// preservedFact is an extraction answer claiming preservation of turn 0, with a
// stored text that really does carry the table.
const preservedFact = `{"facts":[{
	"text":"Shift rotation for the GM social media agents:\n\n| agent | shift |\n|-------|-------|\n| Admon | early |\n| Magdy | late  |",
	"preserves_structure":true,
	"source_turns":[0]
}],"relationships":[]}`

func extractOne(t *testing.T, answer string, ts []*agentpb.ConversationTurn) []Candidate {
	t.Helper()
	h := newHarness(t, answer)
	rendered, err := h.f.renderTurns(ts)
	if err != nil {
		t.Fatalf("renderTurns: %v", err)
	}
	cands, _, err := h.f.extract(context.Background(), "agent-1", rendered.prompt, rendered.eligible, len(ts))
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("got %d candidates, want 1", len(cands))
	}
	return cands
}

// TestPreservationClaimIsHonouredWhenItChecksOut is the positive case, and it is
// here so the three refusals below cannot be satisfied by a check that always says no.
func TestPreservationClaimIsHonouredWhenItChecksOut(t *testing.T) {
	got := extractOne(t, preservedFact, turns(tableTurn))[0]
	if !got.Preserves {
		t.Fatal("a claim on an eligible turn, with a structure in the stored text, was not honoured")
	}
	if got.SourceTurn != 0 {
		t.Fatalf("got source turn %d, want 0", got.SourceTurn)
	}
}

// TestPreservationClaimOnAnIneligibleTurnIsIgnored is task 4.4: the model cannot talk
// the platform into preserving prose. The conversation here contains no structure at
// all, so nothing in it is eligible however the extractor answers.
func TestPreservationClaimOnAnIneligibleTurnIsIgnored(t *testing.T) {
	answer := `{"facts":[{
		"text":"| claim | value |\n|-------|-------|\n| this  | is a table I invented |",
		"preserves_structure":true,
		"source_turns":[0]
	}],"relationships":[]}`
	got := extractOne(t, answer, turns("I moved to Berlin in March and started the new job the week after."))[0]
	if got.Preserves {
		t.Fatal("a claim on a prose-only turn was honoured")
	}
	if got.SourceTurn != -1 {
		t.Fatalf("got source turn %d, want -1 for an unverified claim", got.SourceTurn)
	}
	// The fact itself survives. What was rejected is the assertion about it, not the
	// memory, and the turn is left to fall into the receipt's disclosure.
	if got.Text == "" {
		t.Fatal("the candidate was dropped; a failed claim downgrades, it does not reject")
	}
}

// TestPreservationClaimOnAnUnknownTurnIsIgnored covers the invented index. Turn 7 does
// not exist, so it cannot be in the eligible set, and the claim selects nothing rather
// than selecting something else.
func TestPreservationClaimOnAnUnknownTurnIsIgnored(t *testing.T) {
	answer := `{"facts":[{
		"text":"Rotation:\n\n| agent | shift |\n|-------|-------|\n| Admon | early |",
		"preserves_structure":true,
		"source_turns":[7]
	}],"relationships":[]}`
	if got := extractOne(t, answer, turns(tableTurn))[0]; got.Preserves {
		t.Fatal("a claim naming a turn outside the conversation was honoured")
	}
}

// TestPreservationClaimWithoutAStructureIsIgnored is the check that catches the
// failure this whole change is about, arriving with a label on it: a fact that says
// it kept the schedule and actually describes the schedule's shape. The turn IS
// eligible here, so only the stored text can disprove the claim.
func TestPreservationClaimWithoutAStructureIsIgnored(t *testing.T) {
	answer := `{"facts":[{
		"text":"The GM social media team operates across 4 shifts and consists of 7 agents.",
		"preserves_structure":true,
		"source_turns":[0]
	}],"relationships":[]}`
	got := extractOne(t, answer, turns(tableTurn))[0]
	if got.Preserves {
		t.Fatal("a claim whose stored text contains no structure was honoured")
	}
	if got.SourceTurn != -1 {
		t.Fatalf("got source turn %d, want -1", got.SourceTurn)
	}
}

// TestOrdinaryFactsClaimNothing keeps the default where it belongs. An extraction
// that never mentions preservation produces candidates that preserve nothing and
// point at no turn, which is what ~95% of sessions will do.
func TestOrdinaryFactsClaimNothing(t *testing.T) {
	answer := `{"facts":[{"text":"The user moved to Berlin in March 2023."}],"relationships":[]}`
	got := extractOne(t, answer, turns("I moved to Berlin in March."))[0]
	if got.Preserves || got.SourceTurn != -1 {
		t.Fatalf("an ordinary fact came back preserves=%v turn=%d", got.Preserves, got.SourceTurn)
	}
}

// TestEligibleTurnsAreMarkedInThePrompt pins the one thing the model is given to act
// on. Without the marker the instruction in extractSystem refers to nothing, and the
// failure would be silent: extraction would simply never claim preservation.
func TestEligibleTurnsAreMarkedInThePrompt(t *testing.T) {
	h := newHarness(t)
	got, err := h.f.renderTurns(turns("What does the rotation look like?", tableTurn))
	if err != nil {
		t.Fatalf("renderTurns: %v", err)
	}
	if want := "[1] user (STRUCTURE-BEARING: 1 table):"; !strings.Contains(got.prompt, want) {
		t.Fatalf("prompt does not mark the eligible turn; want %q in\n%s", want, got.prompt)
	}
	if strings.Contains(got.prompt, "[0] user (STRUCTURE-BEARING") {
		t.Fatalf("prompt marked a prose turn:\n%s", got.prompt)
	}
}

// The disclosure is the gap between what the platform found and what a verified
// candidate preserved. These tests are that subtraction, at the level it is computed,
// ahead of the receipt field it lands on.

func TestSummarizeReportsAnUnpreservedStructure(t *testing.T) {
	eligible := []eligibleTurn{{index: 3, structures: []Structure{{Kind: StructureTable}}}}
	got := summarize(eligible, []Candidate{{Kind: KindFact, Text: "the team works four shifts", SourceTurn: -1}})
	if len(got) != 1 {
		t.Fatalf("got %d disclosures %v, want 1", len(got), got)
	}
	if got[0].turnIndex != 3 || got[0].count != 1 || got[0].description != "1 table" {
		t.Fatalf("got %+v, want turn 3, count 1, %q", got[0], "1 table")
	}
}

func TestSummarizeIsSilentWhenEverythingWasPreserved(t *testing.T) {
	eligible := []eligibleTurn{{index: 0, structures: []Structure{{Kind: StructureTable}}}}
	cands := []Candidate{{Kind: KindFact, Preserves: true, SourceTurn: 0}}
	if got := summarize(eligible, cands); len(got) != 0 {
		t.Fatalf("got %v, want no disclosure", got)
	}
}

// A prose-only conversation discloses nothing, which is the ~95% case the corpus
// scan found and the state a caller should almost always see.
func TestSummarizeIsSilentOnProseOnlyConversations(t *testing.T) {
	if got := summarize(nil, []Candidate{{Kind: KindFact, Text: "the user moved to Berlin"}}); len(got) != 0 {
		t.Fatalf("got %v, want no disclosure", got)
	}
}

// The partial case: a turn held three structures and one candidate preserved one of
// them. Two are reported lost, and deliberately NOT identified, because a candidate
// records the turn it came from and nothing narrower.
func TestSummarizeCountsPartialPreservation(t *testing.T) {
	eligible := []eligibleTurn{{index: 1, structures: []Structure{
		{Kind: StructureTable}, {Kind: StructureTable}, {Kind: StructureCodeBlock},
	}}}
	cands := []Candidate{{Kind: KindFact, Preserves: true, SourceTurn: 1}}
	got := summarize(eligible, cands)
	if len(got) != 1 {
		t.Fatalf("got %d disclosures, want 1", len(got))
	}
	if got[0].count != 2 {
		t.Fatalf("got count %d, want 2", got[0].count)
	}
	if got[0].description != "2 tables and 1 code block" {
		t.Fatalf("got description %q, want the whole turn described", got[0].description)
	}
}

// A preservation claim the platform threw away must not silence the disclosure. This
// is the case that would let a model retire a disclosure it did not earn, by
// mislabelling a summary as a preservation.
func TestSummarizeIgnoresUnverifiedClaims(t *testing.T) {
	eligible := []eligibleTurn{{index: 0, structures: []Structure{{Kind: StructureTable}}}}
	// SourceTurn -1 is what extract writes on a claim that failed checking.
	cands := []Candidate{{Kind: KindFact, Preserves: false, SourceTurn: -1}}
	if got := summarize(eligible, cands); len(got) != 1 {
		t.Fatalf("got %v, want the turn disclosed", got)
	}
}

// The disclosure as a caller reads it: through Form, on the receipt.

// reconcileAll is a stage-2 answer marking every candidate new, so these tests
// exercise the receipt rather than reconciliation.
const reconcileAll = `{"decisions":[{"candidate":"c0","decision":"new"}]}`

func TestReceiptDisclosesASummarisedStructure(t *testing.T) {
	// The turn holds a table; extraction returns a fact that describes it and claims
	// nothing. This is the diagnosed failure, and the receipt now says so.
	extracted := `{"facts":[{"text":"The GM social media team operates across 4 shifts."}],"relationships":[]}`
	h := newHarness(t, extracted, reconcileAll)
	got := form(t, h, turns("Morning!", tableTurn))

	if len(got.GetSummarizedStructures()) != 1 {
		t.Fatalf("got %d disclosures, want 1: %v", len(got.GetSummarizedStructures()), got.GetSummarizedStructures())
	}
	d := got.GetSummarizedStructures()[0]
	if d.GetTurnIndex() != 1 {
		t.Fatalf("got turn %d, want 1", d.GetTurnIndex())
	}
	if d.GetSummarizedCount() != 1 || d.GetDescription() != "1 table" {
		t.Fatalf("got count %d description %q, want 1 and %q", d.GetSummarizedCount(), d.GetDescription(), "1 table")
	}
	// The fact itself was still stored. The disclosure says the ENTRIES are not
	// retrievable, not that the formation failed.
	if len(got.GetCandidates()) != 1 || got.GetCandidates()[0].GetPreservesStructure() {
		t.Fatalf("candidate should be stored and unmarked: %v", got.GetCandidates())
	}
}

func TestReceiptIsSilentOnProseOnlyConversations(t *testing.T) {
	extracted := `{"facts":[{"text":"The user moved to Berlin in March 2023."}],"relationships":[]}`
	h := newHarness(t, extracted, reconcileAll)
	got := form(t, h, turns("I moved to Berlin in March."))
	if len(got.GetSummarizedStructures()) != 0 {
		t.Fatalf("prose produced a disclosure: %v", got.GetSummarizedStructures())
	}
}

// A preserved structure is marked on the candidate and discloses nothing, and the
// two halves have to agree: this is the case the requirement calls "the caller can
// tell a stored structure from a stored description of one".
func TestReceiptMarksAPreservedStructure(t *testing.T) {
	h := newHarness(t, preservedFact, reconcileAll)
	got := form(t, h, turns(tableTurn))
	if len(got.GetSummarizedStructures()) != 0 {
		t.Fatalf("a preserved structure was also disclosed as lost: %v", got.GetSummarizedStructures())
	}
	if c := got.GetCandidates()[0]; !c.GetPreservesStructure() {
		t.Fatal("candidate not marked as preserving a structure")
	}
}

// THE PATH THAT MATTERS MOST, and the one an early return would have skipped. A
// conversation whose table extraction ignored entirely writes nothing at all, and
// that is exactly when a caller most needs to be told their schedule is not stored.
func TestReceiptDisclosesEvenWhenNothingWasExtracted(t *testing.T) {
	h := newHarness(t, `{"facts":[],"relationships":[]}`)
	got := form(t, h, turns(tableTurn))
	if len(got.GetCandidates()) != 0 {
		t.Fatalf("expected an empty formation, got %v", got.GetCandidates())
	}
	if len(got.GetSummarizedStructures()) != 1 {
		t.Fatalf("a formation that stored nothing disclosed nothing: %v", got.GetSummarizedStructures())
	}
}

// A resend under the same formation key is answered from a STORED blob rather than
// by forming again, so anything the receipt says has to survive that round trip. If
// the disclosure did not, a caller who retried after a timeout would silently lose
// the warning that their schedule is not in memory: the first call would have told
// them and the replay would not, which is the worst possible place to drop it.
func TestDisclosureSurvivesTheStoredReceipt(t *testing.T) {
	extracted := `{"facts":[{"text":"The GM social media team operates across 4 shifts."}],"relationships":[]}`
	h := newHarness(t, extracted, reconcileAll)
	h.commitResp = &agentpb.CommitMemoryResponse{VectorRows: 1}

	first, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{
		Turns:        turns("Morning!", tableTurn),
		FormationKey: "k1",
	})
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if len(first.GetSummarizedStructures()) != 1 {
		t.Fatalf("the live receipt disclosed nothing: %v", first.GetSummarizedStructures())
	}
	if len(h.records) != 1 || h.records[0] == nil {
		t.Fatalf("no idempotency record was built: %v", h.records)
	}

	blob, err := h.records[0].Render(Counts{VectorRows: 1})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	replayed, err := DecodeReceipt(blob, time.Now())
	if err != nil {
		t.Fatalf("DecodeReceipt: %v", err)
	}
	got := replayed.GetSummarizedStructures()
	if len(got) != 1 {
		t.Fatalf("the replayed receipt disclosed nothing: %v", got)
	}
	if got[0].GetTurnIndex() != 1 || got[0].GetSummarizedCount() != 1 {
		t.Fatalf("replayed disclosure changed: %+v", got[0])
	}
}

// verifySourceTurns is what stands between the model's claim about where a fact came
// from and what the platform stores as that fact's provenance. Every case here is a
// claim the platform can disprove from the submission it already holds.
func TestVerifySourceTurns(t *testing.T) {
	for name, tc := range map[string]struct {
		reported  []int
		turnCount int
		want      []int
	}{
		"a clean list is kept in order": {
			reported: []int{3, 5}, turnCount: 12, want: []int{3, 5},
		},
		"an unsorted list comes back ascending": {
			reported: []int{5, 3, 0}, turnCount: 12, want: []int{0, 3, 5},
		},
		// An index naming no turn is dropped, never clamped: clamping would attribute
		// the fact to a turn the model did not name.
		"an out-of-range index is dropped": {
			reported: []int{2, 40}, turnCount: 12, want: []int{2},
		},
		"a negative index is dropped": {
			reported: []int{-1, 2}, turnCount: 12, want: []int{2},
		},
		"duplicates collapse": {
			reported: []int{2, 2, 2}, turnCount: 12, want: []int{2},
		},
		// The spec's worked example: partly usable keeps its usable part.
		"a partly usable list keeps its usable part": {
			reported: []int{2, 2, 99}, turnCount: 12, want: []int{2},
		},
		"nothing usable yields nothing": {
			reported: []int{40, 41}, turnCount: 12, want: nil,
		},
		"an empty claim yields nothing": {
			reported: nil, turnCount: 12, want: nil,
		},
		// Turn 0 is a real turn and must not be confused with "no turn".
		"turn zero is a real turn": {
			reported: []int{0}, turnCount: 1, want: []int{0},
		},
		"a submission with no turns yields nothing": {
			reported: []int{0}, turnCount: 0, want: nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := verifySourceTurns(tc.reported, tc.turnCount)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// The cap keeps the stored value a short list rather than a transcript, and keeps
// the EARLIEST turns so an over-long claim degrades predictably.
func TestVerifySourceTurnsCap(t *testing.T) {
	reported := make([]int, 0, 30)
	for i := 29; i >= 0; i-- { // reversed, so ordering is exercised alongside the cap
		reported = append(reported, i)
	}
	got := verifySourceTurns(reported, 30)
	if len(got) != maxSourceTurns {
		t.Fatalf("got %d turns, want the cap of %d", len(got), maxSourceTurns)
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("cap did not keep the earliest turns ascending: %v", got)
		}
	}
}

// Provenance and preservation are DIFFERENT claims about a fact, and this is the
// test that keeps them apart. A preserved structure lives in one turn, so a claim
// naming several is not a preservation claim at all, while provenance keeps every
// verified turn either way.
func TestSourceTurnsAndPreservationAreIndependent(t *testing.T) {
	t.Run("a preserved structure sets both", func(t *testing.T) {
		got := extractOne(t, preservedFact, turns(tableTurn))[0]
		if !got.Preserves {
			t.Errorf("preservation claim did not survive: %+v", got)
		}
		if got.SourceTurn != 0 {
			t.Errorf("SourceTurn = %d, want 0", got.SourceTurn)
		}
		if len(got.SourceTurns) != 1 || got.SourceTurns[0] != 0 {
			t.Errorf("SourceTurns = %v, want [0]", got.SourceTurns)
		}
	})

	t.Run("a claim naming several turns preserves nothing but keeps provenance", func(t *testing.T) {
		answer := `{"facts":[{
			"text":"Rotation:\n\n| agent | shift |\n|-------|-------|\n| Admon | early |",
			"preserves_structure":true,
			"source_turns":[0,1]
		}],"relationships":[]}`
		got := extractOne(t, answer, turns(tableTurn, "and that is the whole rota"))[0]
		if got.Preserves {
			t.Errorf("a multi-turn claim was accepted as preservation: %+v", got)
		}
		if got.SourceTurn != -1 {
			t.Errorf("SourceTurn = %d, want -1", got.SourceTurn)
		}
		if len(got.SourceTurns) != 2 {
			t.Errorf("SourceTurns = %v, want both turns kept as provenance", got.SourceTurns)
		}
	})

	t.Run("an ordinary fact carries provenance and no preservation", func(t *testing.T) {
		answer := `{"facts":[{"text":"The user prefers oat milk.","source_turns":[0]}],"relationships":[]}`
		got := extractOne(t, answer, turns("i prefer oat milk"))[0]
		if got.Preserves || got.SourceTurn != -1 {
			t.Errorf("ordinary fact claimed preservation: %+v", got)
		}
		if len(got.SourceTurns) != 1 || got.SourceTurns[0] != 0 {
			t.Errorf("SourceTurns = %v, want [0]", got.SourceTurns)
		}
	})

	t.Run("a fact with no usable turns keeps neither", func(t *testing.T) {
		answer := `{"facts":[{"text":"The user prefers oat milk.","source_turns":[40]}],"relationships":[]}`
		got := extractOne(t, answer, turns("i prefer oat milk"))[0]
		if len(got.SourceTurns) != 0 {
			t.Errorf("SourceTurns = %v, want empty", got.SourceTurns)
		}
		if got.SourceTurn != -1 {
			t.Errorf("SourceTurn = %d, want -1", got.SourceTurn)
		}
	})
}

// The step's turn offsets are what makes a "turn 4" reference followable. This
// slices the rendered prompt at them and requires the pieces back, on exactly the
// content that defeats parsing the prompt instead: a turn spanning several lines,
// and a turn whose text contains a line shaped like another turn's header.
func TestTurnOffsetsSliceThePromptBackIntoTurns(t *testing.T) {
	h := newHarness(t)
	in := turns(
		"first turn",
		"second turn\nwith a second line\nand a third",
		// A turn that impersonates a turn header. Parsing for "[2] user:" would cut
		// here and attribute the tail to the wrong turn.
		"third turn, quoting a log:\n[2] user: this is not really turn 2\nend of quote",
		"fourth turn",
	)
	got, err := h.f.renderTurns(in)
	if err != nil {
		t.Fatalf("renderTurns: %v", err)
	}
	if len(got.offsets) != len(in) {
		t.Fatalf("got %d offsets for %d turns", len(got.offsets), len(in))
	}
	if got.offsets[0] != 0 {
		t.Errorf("offsets[0] = %d, want 0", got.offsets[0])
	}

	for i := range in {
		end := len(got.prompt)
		if i+1 < len(got.offsets) {
			end = got.offsets[i+1]
		}
		block := got.prompt[got.offsets[i]:end]
		// Each block is exactly one turn: it opens with that turn's header and
		// contains the whole of its content.
		if want := fmt.Sprintf("[%d] user", i); !strings.HasPrefix(block, want) {
			t.Errorf("turn %d block does not open with %q:\n%q", i, want, block)
		}
		if !strings.Contains(block, in[i].GetContent()) {
			t.Errorf("turn %d block does not carry its whole content:\n%q", i, block)
		}
		// And it is exactly one turn: no other turn's header opens a line in it.
		for j := range in {
			if j == i {
				continue
			}
			if strings.Contains(block, fmt.Sprintf("\n[%d] user", j)) {
				t.Errorf("turn %d block bled into turn %d:\n%q", i, j, block)
			}
		}
	}

	// Concatenating every block reproduces the prompt exactly, so the offsets
	// partition it rather than merely indexing into it.
	var rebuilt strings.Builder
	for i := range in {
		end := len(got.prompt)
		if i+1 < len(got.offsets) {
			end = got.offsets[i+1]
		}
		rebuilt.WriteString(got.prompt[got.offsets[i]:end])
	}
	if rebuilt.String() != got.prompt {
		t.Errorf("the offsets do not partition the prompt")
	}
}

// A turn's tool traces are written immediately after it, so they belong to its
// block. A reader following a fact to "turn 2" gets the tool output the agent saw
// alongside the turn, which is what the audit trail is for.
func TestTurnOffsetsKeepToolTracesWithTheirTurn(t *testing.T) {
	h := newHarness(t)
	in := []*agentpb.ConversationTurn{
		{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "what is the weather"},
		{Role: agentpb.TurnRole_TURN_ROLE_ASSISTANT, Content: "let me check", Tools: []*agentpb.ToolTrace{
			{ToolUsed: "weather", ToolInput: "tokyo", ToolOutput: "sunny, 24C"},
		}},
		{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "thanks"},
	}
	got, err := h.f.renderTurns(in)
	if err != nil {
		t.Fatalf("renderTurns: %v", err)
	}
	block := got.prompt[got.offsets[1]:got.offsets[2]]
	for _, want := range []string{"let me check", "tool weather", "sunny, 24C"} {
		if !strings.Contains(block, want) {
			t.Errorf("turn 1's block is missing %q:\n%q", want, block)
		}
	}
	if strings.Contains(got.prompt[got.offsets[2]:], "sunny, 24C") {
		t.Errorf("the tool trace leaked into the following turn's block")
	}
}

// The step carries the offsets so a consumer never has to reconstruct them.
func TestFormationStepCarriesTurnOffsets(t *testing.T) {
	h := newHarness(t,
		`{"facts":[{"text":"The user prefers oat milk.","source_turns":[0]}],"relationships":[]}`,
		`{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	form(t, h, turns("i prefer oat milk", "noted"))

	if len(h.commits) != 1 {
		t.Fatalf("issued %d commits, want 1", len(h.commits))
	}
	step := h.commits[0].GetLog()
	if step == nil {
		t.Fatal("the commit carries no log step")
	}
	got := step.GetMetadata()[keyTurnOffsets]
	if got == "" {
		t.Fatalf("the step carries no %s: %v", keyTurnOffsets, step.GetMetadata())
	}
	// Two turns, so two offsets, the first at zero.
	if !strings.HasPrefix(got, "0,") || len(strings.Split(got, ",")) != 2 {
		t.Errorf("%s = %q, want two ascending offsets starting at 0", keyTurnOffsets, got)
	}
}
