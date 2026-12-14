package cognition

// Vocabulary-steered classification through the whole pipeline (add-memory-ontology).
//
// The fake model returns whatever index these tests tell it to, so what is proved
// here is the PLATFORM's half: that the vocabulary reaches the model's instructions,
// that a returned index becomes the right class name on the right node, and that
// every outcome the model can produce (including a nonsense one) lands somewhere
// sensible. Whether a real model picks the right index given two descriptions is a
// model-behavior claim, and it is measured on the LongMemEval arm rather than
// asserted here.

import (
	"strconv"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/redact"
)

// newVocabHarness is newHarness with a vocabulary attached.
func newVocabHarness(t *testing.T, v Vocabulary, answers ...string) *harness {
	t.Helper()
	h := newHarness(t, answers...)
	f, err := New(Params{
		Model:      h.model,
		Endpoint:   Endpoint{Project: "p", Location: "asia-northeast1", Model: "m"},
		Scrubber:   redact.None{},
		Vocabulary: v,
		Commit:     h.f.Commit,
		Query:      h.f.Query,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.f = f
	return h
}

// relAnswer is a stage-1 answer carrying one relationship with the given selectors.
func relAnswer(srcClass, tgtClass int) string {
	return `{"facts":[],"relationships":[{"source":"Admon","type":"WORKS_AT","target":"Acme",` +
		`"text":"Admon works at Acme.","source_class":` + strconv.Itoa(srcClass) + `,"target_class":` + strconv.Itoa(tgtClass) + `}]}`
}

// The reconcile answer that writes both candidates as new.
const keepAll = `{"decisions":[{"candidate":"c0","decision":"new"}]}`

// A formation under a vocabulary writes CLASSIFIED source and target nodes, and an
// edge that is unchanged by the vocabulary's presence.
func TestFormationUnderAVocabularyClassifiesNodes(t *testing.T) {
	h := newVocabHarness(t, testVocab(), relAnswer(1, 2), keepAll)
	form(t, h, turns("Admon works at Acme."))

	if len(h.commits) != 1 {
		t.Fatalf("commits = %d, want 1", len(h.commits))
	}
	g := h.commits[0].GetGraph()
	if len(g.GetNodes()) != 2 {
		t.Fatalf("nodes = %d, want 2: %+v", len(g.GetNodes()), g.GetNodes())
	}
	byLabel := map[string]*agentpb.GraphNode{}
	for _, n := range g.GetNodes() {
		byLabel[n.GetLabel()] = n
	}
	if got := byLabel["Admon"].GetNodeType(); got != "Person" {
		t.Errorf("source node class = %q, want Person", got)
	}
	if got := byLabel["Acme"].GetNodeType(); got != "Organization" {
		t.Errorf("target node class = %q, want Organization", got)
	}
	// The EDGE is untouched: a vocabulary classifies entities, it does not retype
	// relationships. The relation type is whatever the model extracted, even though
	// the vocabulary declares WORKS_AT and could have been read as a closed set.
	if len(g.GetEdges()) != 1 {
		t.Fatalf("edges = %d, want 1", len(g.GetEdges()))
	}
	if got := g.GetEdges()[0].GetRelationshipType(); got != "WORKS_AT" {
		t.Errorf("edge type = %q, want the extracted WORKS_AT", got)
	}
}

// AN OUT-OF-RANGE SELECTOR IS NOT AN ERROR. The entity is left unclassified, the
// candidate is not rejected, and the formation succeeds.
func TestOutOfRangeSelectorLeavesTheEntityUnclassified(t *testing.T) {
	for _, sel := range []int{0, 3, 99, -1} {
		h := newVocabHarness(t, testVocab(), relAnswer(sel, sel), keepAll)
		resp, err := h.f.Form(t.Context(), "agent-1", &agentpb.FormMemoryRequest{
			Turns: turns("Admon works at Acme."),
		})
		if err != nil {
			t.Fatalf("selector %d failed the formation: %v", sel, err)
		}
		if len(h.commits) != 1 {
			t.Fatalf("selector %d: commits = %d, want 1", sel, len(h.commits))
		}
		for _, n := range h.commits[0].GetGraph().GetNodes() {
			if got := n.GetNodeType(); got != "" {
				t.Errorf("selector %d: node %q carries class %q, want none", sel, n.GetLabel(), got)
			}
		}
		// NO REJECTED CANDIDATE. An unclassifiable entity must not cost its
		// relationship.
		for _, c := range resp.GetCandidates() {
			if c.GetDecision() == agentpb.MemoryDecision_MEMORY_DECISION_REJECTED {
				t.Errorf("selector %d: the candidate was rejected over an unresolvable class", sel)
			}
		}
		if len(resp.GetCandidates()) == 0 {
			t.Errorf("selector %d: the relationship was dropped entirely", sel)
		}
	}
}

// NO PLACEHOLDER CLASS reaches storage or the receipt. An unclassified entity is
// written with no class rather than with a base class name, because a base class
// would spend the node's one assign-once write on a non-answer.
func TestUnclassifiedWritesNoPlaceholder(t *testing.T) {
	h := newVocabHarness(t, testVocab(), relAnswer(0, 0), keepAll)
	resp := form(t, h, turns("Admon works at Acme."))

	for _, n := range h.commits[0].GetGraph().GetNodes() {
		if n.GetNodeType() != "" {
			t.Errorf("node %q carries %q; an unclassified node must carry no class at all",
				n.GetLabel(), n.GetNodeType())
		}
	}
	// Nothing that looks like a base class appears anywhere in the receipt.
	blob := resp.String()
	for _, placeholder := range []string{"Entity", "Unknown", "Unclassified", "BaseClass", "none of these"} {
		if strings.Contains(blob, placeholder) {
			t.Errorf("the receipt mentions a placeholder class %q: %s", placeholder, blob)
		}
	}
}

// THE SELECTOR NEVER REACHES STORAGE, A RECEIPT, OR A RESPONSE. It identifies a
// position in one rendered vocabulary and has no meaning outside the formation that
// produced it; persisting it would mean that editing a vocabulary silently
// reclassified entities already written.
func TestSelectorNeverLeavesTheFormation(t *testing.T) {
	h := newVocabHarness(t, testVocab(), relAnswer(2, 1), keepAll)
	resp := form(t, h, turns("Admon works at Acme."))

	// The stored nodes carry NAMES, and the names are the ones the indices selected
	// (2 -> Organization on the source, 1 -> Person on the target: deliberately
	// crossed, so a test that ignored the indices would still have to explain this).
	byLabel := map[string]string{}
	for _, n := range h.commits[0].GetGraph().GetNodes() {
		byLabel[n.GetLabel()] = n.GetNodeType()
	}
	if byLabel["Admon"] != "Organization" || byLabel["Acme"] != "Person" {
		t.Fatalf("the crossed selectors did not resolve as written: %+v", byLabel)
	}
	// No integer selector anywhere in the commit or the receipt.
	for _, blob := range []string{h.commits[0].String(), resp.String()} {
		for _, leak := range []string{"source_class", "target_class", "class_index", "classIndex"} {
			if strings.Contains(blob, leak) {
				t.Errorf("a selector field reached the wire: %q in %s", leak, blob)
			}
		}
	}
}

// A DESCRIPTION REACHES CLASSIFICATION, in the half a fake model can prove: it is
// present in the system prompt the model is given, beside its class's number.
//
// The other half, that a real model USES the description to choose between two
// classes whose names do not distinguish them, is model behavior, not platform
// behavior. It is exercised by the live round trip (task 9.1) and measured on the
// LongMemEval arm (task 10.x), because a fake model returns whatever index this test
// hands it and could not distinguish a prompt that carried descriptions from one
// that dropped them.
func TestDescriptionsReachTheModel(t *testing.T) {
	// Two classes whose NAMES do not distinguish them and whose DESCRIPTIONS do.
	v := Vocabulary{EntityClasses: []EntityClass{
		{Name: "PartyA", Description: "an individual human being, a natural person"},
		{Name: "PartyB", Description: "a company, agency, or other incorporated body"},
	}}
	h := newVocabHarness(t, v, relAnswer(1, 2), keepAll)
	form(t, h, turns("Admon works at Acme."))

	if len(h.model.systems) == 0 {
		t.Fatal("the model recorded no system prompt")
	}
	sys := h.model.systems[0]
	for _, want := range []string{
		"1. PartyA: an individual human being, a natural person",
		"2. PartyB: a company, agency, or other incorporated body",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("the system prompt does not carry %q; the description could not reach "+
				"classification:\n%s", want, sys)
		}
	}
	// The vocabulary is in the SYSTEM prompt and NOT in the user prompt. That is what
	// keeps the audit log step's identity independent of the vocabulary (see
	// TestVocabularyEditDoesNotForkTheLogStep).
	if strings.Contains(h.model.prompts[0], "PartyA") {
		t.Errorf("the vocabulary leaked into the USER prompt, which derives the log step id:\n%s",
			h.model.prompts[0])
	}
}

// A VOCABULARY EDIT DOES NOT FORK THE AUDIT LOG STEP. Forming the same conversation
// before and after an edit converges on one step, because the step's identity is
// derived from the rendered conversation and the vocabulary never enters it.
func TestVocabularyEditDoesNotForkTheLogStep(t *testing.T) {
	convo := turns("Admon works at Acme.")

	stepIDOf := func(v Vocabulary, sel int) string {
		h := newVocabHarness(t, v, relAnswer(sel, sel), keepAll)
		form(t, h, convo)
		if len(h.commits) != 1 {
			t.Fatalf("commits = %d, want 1", len(h.commits))
		}
		return h.commits[0].GetLog().GetStepId()
	}

	before := stepIDOf(testVocab(), 1)
	// An edited vocabulary: different classes, different order, different count.
	edited := Vocabulary{EntityClasses: []EntityClass{
		{Name: "Organization", Description: "changed"},
		{Name: "Person", Description: "also changed"},
		{Name: "Place"},
	}}
	after := stepIDOf(edited, 2)
	none := stepIDOf(Vocabulary{}, 0)

	if before == "" {
		t.Fatal("no log step id was derived")
	}
	if before != after || before != none {
		t.Errorf("the log step id depends on the vocabulary: before=%q after=%q none=%q, a resend "+
			"that should converge would write a second step, and formation's idempotency would break "+
			"for a reason no reader could trace to an ontology edit", before, after, none)
	}
}

// A VOCABULARY CLASSIFIES WITHOUT SELECTING. The same conversation formed with and
// without a vocabulary produces equivalent candidates, differing only in the classes
// carried by a relationship's entities.
func TestVocabularyDoesNotReduceWhatIsExtracted(t *testing.T) {
	convo := turns("Admon works at Acme.")
	// The SAME stage-1 answer both times, minus the selectors the no-vocabulary
	// schema does not ask for. What is being compared is what the platform does with
	// an identical extraction, not what a model returns for two different prompts.
	const withoutSelectors = `{"facts":[],"relationships":[{"source":"Admon","type":"WORKS_AT",` +
		`"target":"Acme","text":"Admon works at Acme."}]}`

	withVocab := newVocabHarness(t, testVocab(), relAnswer(1, 2), keepAll)
	respWith := form(t, withVocab, convo)

	without := newHarness(t, withoutSelectors, keepAll)
	respWithout := form(t, without, convo)

	// Same candidates, same refs, same decisions.
	if len(respWith.GetCandidates()) != len(respWithout.GetCandidates()) {
		t.Fatalf("candidate counts differ: %d with a vocabulary, %d without",
			len(respWith.GetCandidates()), len(respWithout.GetCandidates()))
	}
	for i := range respWith.GetCandidates() {
		a, b := respWith.GetCandidates()[i], respWithout.GetCandidates()[i]
		// Identity, decision, kind and the triple all have to match. The candidate id
		// is the load-bearing one: it is derived from the content, so if a vocabulary
		// changed it, classification would fork memory that would otherwise converge.
		if a.GetCandidateId() != b.GetCandidateId() || a.GetDecision() != b.GetDecision() ||
			a.GetKind() != b.GetKind() || a.GetText() != b.GetText() ||
			a.GetSourceEntity() != b.GetSourceEntity() || a.GetTargetEntity() != b.GetTargetEntity() ||
			a.GetRelationshipType() != b.GetRelationshipType() {
			t.Errorf("candidate %d differs with a vocabulary:\n with:    %v\n without: %v", i, a, b)
		}
	}

	// Same edge, same ids, same log step. The ONLY difference is the node classes.
	gw, gwo := withVocab.commits[0].GetGraph(), without.commits[0].GetGraph()
	if gw.GetEdges()[0].GetEdgeId() != gwo.GetEdges()[0].GetEdgeId() {
		t.Error("the edge id depends on the vocabulary; classification must not fork memory that " +
			"would otherwise converge")
	}
	for i := range gw.GetNodes() {
		if gw.GetNodes()[i].GetNodeId() != gwo.GetNodes()[i].GetNodeId() {
			t.Errorf("node %d's id differs with a vocabulary", i)
		}
		if gwo.GetNodes()[i].GetNodeType() != "" {
			t.Errorf("the no-vocabulary formation wrote a class: %q", gwo.GetNodes()[i].GetNodeType())
		}
	}
	if withVocab.commits[0].GetLog().GetStepId() != without.commits[0].GetLog().GetStepId() {
		t.Error("the log step id differs with a vocabulary")
	}
}

// A CLASS DISAGREEMENT IS NOT A REVISION. An entity's class is an attribute of the
// node a relationship candidate writes, not an assertion the workspace can hold,
// revise, or already know, so reconciliation never sees it and never decides about
// it.
//
// The structural form of that guarantee is that the class is not on the reconcile
// prompt at all: reconcile settles contradictions BY TIME, and two extractions
// classifying the same entity differently is model disagreement rather than a world
// event, carrying no valid time. A disagreement is settled by the substrate's
// assign-once rule instead, which is tested in agentstore.
func TestClassDisagreementIsNotARevision(t *testing.T) {
	// The same relationship, classified two different ways across two formations.
	first := newVocabHarness(t, testVocab(), relAnswer(1, 2), keepAll)
	form(t, first, turns("Admon works at Acme."))

	second := newVocabHarness(t, testVocab(), relAnswer(2, 1), keepAll)
	resp := form(t, second, turns("Admon works at Acme."))

	// NO REVISED decision, and no supersession section: the second formation's
	// classes differ from the first's, and the platform treats that as nothing to
	// decide about.
	for _, c := range resp.GetCandidates() {
		if c.GetDecision() == agentpb.MemoryDecision_MEMORY_DECISION_REVISED {
			t.Errorf("a class disagreement produced a REVISED decision: %v", c)
		}
	}
	if s := second.commits[0].GetSupersessions(); s != nil && len(s.GetEdges()) > 0 {
		t.Errorf("a class disagreement produced a supersession: %v", s)
	}

	// And the class never reached the reconcile prompt. The fake model records every
	// system prompt and every user prompt; stage 2 is the second call.
	if len(second.model.prompts) < 2 {
		t.Fatalf("expected two model calls, got %d", len(second.model.prompts))
	}
	reconcilePrompt, reconcileSystem := second.model.prompts[1], second.model.systems[1]
	for _, class := range []string{"Person", "Organization"} {
		if strings.Contains(reconcilePrompt, class) {
			t.Errorf("the reconcile prompt carries the class %q; reconciliation must not be able to "+
				"decide about a class:\n%s", class, reconcilePrompt)
		}
		if strings.Contains(reconcileSystem, class) {
			t.Errorf("the reconcile SYSTEM prompt carries the class %q; the vocabulary steers "+
				"extraction only:\n%s", class, reconcileSystem)
		}
	}
}
