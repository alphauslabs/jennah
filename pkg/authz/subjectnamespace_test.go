package authz

import "testing"

// add-memory-scopes phase 3: the subject selector namespace.
//
// The namespace exists to keep two kinds of reach apart. A subject scope
// concentrates one person's memory into a single addressable unit, which is what
// makes erasure possible and is also what raises the cost of a mistaken grant. So
// the guarantee under test is a NEGATIVE one: reach in one namespace confers
// nothing in another, in either direction, no matter how wide it is.

// Blanket reach is the widest grant the platform has, and it still does not cross
// a namespace boundary. Both directions are asserted, because a containment rule
// that leaked only one way would be just as wrong and half as visible.
func TestBlanketReachDoesNotCrossNamespaces(t *testing.T) {
	blanketAgent := NewSelectorGrants(map[Namespace]SelectorSet{
		NamespaceAgent: NewSelectorSet(BlanketSelector),
	})
	if !blanketAgent.For(NamespaceAgent).Match("bot-09") {
		t.Fatal("blanket agent reach did not match an agent")
	}
	if blanketAgent.For(NamespaceSubject).Match("subj-alice") {
		t.Error("blanket AGENT reach matched a subject scope; the namespaces are independent")
	}
	if blanketAgent.For(NamespaceDataset).Match("ds-1") {
		t.Error("blanket AGENT reach matched a dataset")
	}

	blanketSubject := NewSelectorGrants(map[Namespace]SelectorSet{
		NamespaceSubject: NewSelectorSet(BlanketSelector),
	})
	if !blanketSubject.For(NamespaceSubject).Match("subj-alice") {
		t.Fatal("blanket subject reach did not match a subject scope")
	}
	if blanketSubject.For(NamespaceAgent).Match("bot-09") {
		t.Error("blanket SUBJECT reach matched an agent workspace; the namespaces are independent")
	}
}

// The same id can name a scope of either kind, since both kinds share one
// identifier space. A selector matching it in one namespace must still not match it
// in the other: what governs is the namespace the id was resolved INTO, never the
// spelling of the id.
func TestOneIdIsMatchedPerNamespace(t *testing.T) {
	g := NewSelectorGrants(map[Namespace]SelectorSet{
		NamespaceAgent: NewSelectorSet("support.*"),
	})
	const id = "support.tier1.bot-09"
	if !g.For(NamespaceAgent).Match(id) {
		t.Fatalf("agent reach did not match %s", id)
	}
	if g.For(NamespaceSubject).Match(id) {
		t.Errorf("a subject scope named %s was matched by an AGENT selector", id)
	}
}

// A grant that names no subject selectors reaches no subject. This is what every
// role and key written before the namespace existed carries, and it is why the
// rollout needs no backfill: the safe answer is the default, not a migration.
func TestAbsentSubjectSelectorsReachNothing(t *testing.T) {
	g := NewSelectorGrants(map[Namespace]SelectorSet{
		NamespaceAgent:   NewSelectorSet(BlanketSelector),
		NamespaceDataset: NewSelectorSet(BlanketSelector),
	})
	if !g.For(NamespaceSubject).IsEmpty() {
		t.Fatal("a grant with no subject selectors resolved to a non-empty subject set")
	}
	if g.For(NamespaceSubject).Match("subj-alice") {
		t.Error("an empty subject set matched a subject scope; default-deny is the whole rollout plan")
	}
}

// root and admin are defined to reach everything, and BlanketGrants is written as
// an iteration over Namespaces() precisely so a namespace added later is not
// silently withheld from them. This pins that the third namespace arrived there.
func TestBlanketGrantsCoversEveryNamespaceIncludingSubject(t *testing.T) {
	g := BlanketGrants()
	for _, ns := range Namespaces() {
		if !g.For(ns).IsBlanket() {
			t.Errorf("BlanketGrants() does not hold blanket reach in %q", ns)
		}
	}
	if !g.For(NamespaceSubject).Match("subj-alice") {
		t.Error("a blanket principal (root/admin) could not reach a subject scope")
	}
}

// Each namespace's blanket grant is gated by its OWN permission, so no
// administrator delegated reach over one resource family can widen another.
func TestSubjectBlanketHasItsOwnPermission(t *testing.T) {
	subj, ok := NamespaceSubject.BlanketPermission()
	if !ok {
		t.Fatal("the subject namespace has no blanket permission, so nothing can grant it")
	}
	agent, _ := NamespaceAgent.BlanketPermission()
	dataset, _ := NamespaceDataset.BlanketPermission()
	if subj == agent || subj == dataset {
		t.Errorf("subject blanket reuses %q; delegating one namespace would widen another", subj)
	}
	// Management-class, so it can never appear in an API key's scope: a key must not
	// be able to widen anyone's reach over a person's memory, including its own
	// successor's.
	if !IsManagement(subj) {
		t.Errorf("%q is not management-class, so an API key could carry it", subj)
	}
	read, ok := NamespaceSubject.ReadPermission()
	if !ok || read == subj {
		t.Errorf("subject read permission = %q (ok=%v); it must exist and differ from manage", read, ok)
	}
}
