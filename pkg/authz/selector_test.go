package authz

import (
	"strings"
	"testing"
)

// TestParseSelectorGrammar pins the three legal forms and, more importantly, the
// rejections: every entry in the bad list is a shape that would either widen
// access silently (an unanchored or mid-string wildcard) or be unreachable
// through the HTTP gateway (a '/' separator).
func TestParseSelectorGrammar(t *testing.T) {
	good := []string{
		"*",
		"a",
		"bot-01",
		"support.tier1.bot-01",
		"support.*",
		"support.tier1.*",
		"a.*",
		"under_score.bot",
	}
	for _, s := range good {
		if _, err := ParseSelector(NamespaceAgent, s); err != nil {
			t.Errorf("ParseSelector(NamespaceAgent, %q) = %v, want accepted", s, err)
		}
	}

	bad := []string{
		"",                     // empty
		"**",                   // two stars
		"*.*",                  // two stars
		"support*",             // trailing star with no separator: would match supportive-bot
		"sup*.bot",             // mid-string star
		"*.bot",                // leading star
		"support.?",            // glob single-char class
		"support.[ab]*",        // character class
		`^support\..*$`,        // regex
		"support/tier1/*",      // '/' separator: unreachable through the gateway
		"support..*",           // prefix ends on a separator
		".*",                   // empty prefix
		".support",             // leading separator
		"support.",             // trailing separator
		"Support.Bot",          // uppercase
		"support bot",          // whitespace
		"support.tier1.bot@01", // out-of-charset
		strings.Repeat("a", MaxSelectorLen+1),
	}
	for _, s := range bad {
		if got, err := ParseSelector(NamespaceAgent, s); err == nil {
			t.Errorf("ParseSelector(NamespaceAgent, %q) = %q, want rejected", s, got)
		}
	}
}

// TestSelectorMatchIsSegmentAnchored is the adversarial matching test. The
// supportive-bot and acme.support.bot cases are the whole reason matching is
// anchored on the separator rather than done with a raw prefix compare.
func TestSelectorMatchIsSegmentAnchored(t *testing.T) {
	cases := []struct {
		sel  string
		id   string
		want bool
	}{
		{"support.*", "support", true},           // the prefix itself is in the subtree
		{"support.*", "support.bot", true},       // direct child
		{"support.*", "support.tier1.bot", true}, /* grandchild */
		{"support.*", "supportive-bot", false},   // raw-prefix trap
		{"support.*", "supportive.bot", false},   // raw-prefix trap with a separator later
		{"support.*", "acme.support.bot", false}, /* unanchored-regex trap */
		{"support.*", "suppor", false},
		{"support.*", "", false},

		{"support.tier1.bot-01", "support.tier1.bot-01", true},
		{"support.tier1.bot-01", "support.tier1.bot-011", false}, // longer sibling
		{"support.tier1.bot-01", "support.tier1.bot-0", false},
		{"support.tier1.bot-01", "support.tier1.*", false}, // an id is never a pattern

		{"*", "anything.at.all", true},
		{"*", "", false},

		// An id that somehow carries a '*' is compared as a literal: it neither
		// gains wildcard behavior nor matches a narrower selector.
		{"support.*", "support.*", true}, // matched by the subtree, as a literal child
		{"support", "support.*", false},
	}
	for _, c := range cases {
		// Converted directly rather than parsed: some cases deliberately feed
		// Match an id the parser would reject (one carrying a '*'), to prove an id
		// is never interpreted as a pattern.
		if got := Selector(c.sel).Match(c.id); got != c.want {
			t.Errorf("Selector(%q).Match(%q) = %v, want %v", c.sel, c.id, got, c.want)
		}
	}
}

// TestSelectorContainsIsAntiEscalation pins the containment relation used to
// refuse a grant wider than the grantor's own reach.
func TestSelectorContainsIsAntiEscalation(t *testing.T) {
	cases := []struct {
		outer, inner string
		want         bool
	}{
		{"*", "*", true},
		{"*", "support.*", true},
		{"*", "support.bot", true},

		{"support.*", "*", false}, // cannot widen to blanket
		{"support.*", "support.*", true},
		{"support.*", "support.tier1.*", true},
		{"support.*", "support.tier1.bot-01", true},
		{"support.*", "support", true},
		{"support.*", "finance.*", false},
		{"support.*", "supportive.*", false}, // raw-prefix trap in containment
		{"support.*", "supportive-bot", false},

		// An exact selector contains only itself — NOT the same-named subtree,
		// which also reaches descendants.
		{"support.bot", "support.bot", true},
		{"support.bot", "support.bot.*", false},
		{"support", "support.*", false},
		{"support.bot", "support.bot2", false},
	}
	for _, c := range cases {
		outer, err := ParseSelector(NamespaceAgent, c.outer)
		if err != nil {
			t.Fatalf("test setup outer %q: %v", c.outer, err)
		}
		inner, err := ParseSelector(NamespaceAgent, c.inner)
		if err != nil {
			t.Fatalf("test setup inner %q: %v", c.inner, err)
		}
		if got := outer.Contains(inner); got != c.want {
			t.Errorf("Selector(%q).Contains(%q) = %v, want %v", c.outer, c.inner, got, c.want)
		}
	}
}

// TestSelectorSetSemantics covers the set-level behavior the authorization path
// depends on: the empty set denies everything, the blanket short-circuits, and
// containment is evaluated per selector against the whole grantor set.
func TestSelectorSetSemantics(t *testing.T) {
	empty := SelectorSet{}
	if !empty.IsEmpty() {
		t.Error("zero SelectorSet should be empty")
	}
	if empty.IsBlanket() {
		t.Error("empty set must never read as blanket")
	}
	if empty.Match("support.bot") {
		t.Error("empty set matched an agent; default-deny is broken")
	}
	if empty.Strings() != nil {
		t.Error("empty set should marshal to nil, not an empty slice")
	}

	blanket, err := ParseSelectorSet(NamespaceAgent, []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	if !blanket.IsBlanket() || !blanket.Match("anything") {
		t.Error("blanket set should match everything")
	}

	two, err := ParseSelectorSet(NamespaceAgent, []string{"support.*", "finance.ledger"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"support", "support.tier1.bot", "finance.ledger"} {
		if !two.Match(id) {
			t.Errorf("set should match %q", id)
		}
	}
	for _, id := range []string{"finance.ledger2", "finance.other", "supportive-bot"} {
		if two.Match(id) {
			t.Errorf("set should NOT match %q", id)
		}
	}

	// Containment is per-selector against the union of the grantor's selectors.
	narrower, _ := ParseSelectorSet(NamespaceAgent, []string{"support.tier1.*", "finance.ledger"})
	if !two.Contains(narrower) {
		t.Error("wider set should contain the narrower one")
	}
	if narrower.Contains(two) {
		t.Error("narrower set must not contain the wider one")
	}
	if !two.Contains(empty) {
		t.Error("every set contains the empty set")
	}
	if two.Contains(blanket) {
		t.Error("a non-blanket set must not contain a blanket grant")
	}
	if got := narrower.Except(two); len(got) != 0 {
		t.Errorf("Except reported %v for a contained set", got)
	}
	if got := two.Except(narrower); len(got) != 1 || got[0] != Selector("support.*") {
		t.Errorf("Except = %v, want [support.*]", got)
	}

	// Duplicates collapse and the set is sorted.
	dup, err := ParseSelectorSet(NamespaceAgent, []string{"b.*", "a", "b.*"})
	if err != nil {
		t.Fatal(err)
	}
	if got := dup.Strings(); len(got) != 2 || got[0] != "a" || got[1] != "b.*" {
		t.Errorf("Strings = %v, want [a b.*]", got)
	}
}

// TestSelectorSetCap guards the per-grant selector ceiling, which bounds the
// listing disjunction and the per-request match cost.
func TestSelectorSetCap(t *testing.T) {
	ok := make([]string, MaxSelectorsPerGrant)
	for i := range ok {
		ok[i] = "a" + strings.Repeat("b", i) + ".*"
	}
	if _, err := ParseSelectorSet(NamespaceAgent, ok); err != nil {
		t.Errorf("a set at the cap should be accepted: %v", err)
	}
	if _, err := ParseSelectorSet(NamespaceAgent, append(ok, "one.too.many")); err == nil {
		t.Error("a set over the cap should be rejected")
	}
}

// TestSelectorSetFromStringsIsFailSafe pins that STORED values that no longer
// parse are dropped (granting nothing) rather than surfacing an error, while
// caller input goes through ParseSelectorSet and is rejected outright.
func TestSelectorSetFromStringsIsFailSafe(t *testing.T) {
	set := SelectorSetFromStrings([]string{"support.*", "sup*.bad", "finance.ledger"})
	if set.Len() != 2 {
		t.Fatalf("Len = %d, want 2 (the malformed entry dropped)", set.Len())
	}
	if set.Match("sup.bad") {
		t.Error("a dropped selector must grant nothing")
	}
}

// TestKeyRangesAndExacts pins the translation into the listing filter's bound
// parameters. Correctness of the filter rests on Exacts + KeyRanges; Bound is
// only a scan-narrowing hint, so it may be wider but never narrower.
func TestKeyRangesAndExacts(t *testing.T) {
	set, err := ParseSelectorSet(NamespaceAgent, []string{"support.*", "finance.ledger"})
	if err != nil {
		t.Fatal(err)
	}

	// The prefix contributes its bare core to the exact list (because "p.*"
	// matches "p" itself) plus one subtree range.
	exacts := set.Exacts()
	if len(exacts) != 2 || exacts[0] != "finance.ledger" || exacts[1] != "support" {
		t.Errorf("Exacts = %v, want [finance.ledger support]", exacts)
	}
	ranges := set.KeyRanges()
	if len(ranges) != 1 {
		t.Fatalf("KeyRanges = %v, want exactly one subtree range", ranges)
	}
	if ranges[0].Lo != "support." {
		t.Errorf("range Lo = %q, want %q", ranges[0].Lo, "support.")
	}

	// Every id the set matches must fall in the exact list or inside a range, and
	// nothing it rejects may. This is the property the SQL filter relies on.
	inRange := func(id string) bool {
		for _, e := range exacts {
			if id == e {
				return true
			}
		}
		for _, r := range ranges {
			if id >= r.Lo && id < r.Hi {
				return true
			}
		}
		return false
	}
	for _, id := range []string{"support", "support.bot", "support.tier1.bot-01", "finance.ledger"} {
		if !set.Match(id) {
			t.Fatalf("test setup: set should match %q", id)
		}
		if !inRange(id) {
			t.Errorf("%q matches the set but falls outside Exacts+KeyRanges", id)
		}
	}
	for _, id := range []string{"supportive-bot", "supportive.bot", "finance.ledger2", "acme.support.bot", "support0"} {
		if set.Match(id) {
			t.Fatalf("test setup: set should NOT match %q", id)
		}
		if inRange(id) {
			t.Errorf("%q does not match the set but falls inside Exacts+KeyRanges", id)
		}
	}

	// The coarse bound must cover everything matched (it may be wider).
	lo, hi := set.Bound()
	for _, id := range []string{"support", "support.tier1.bot-01", "finance.ledger"} {
		if id < lo || id >= hi {
			t.Errorf("coarse bound [%q,%q) excludes matched id %q", lo, hi, id)
		}
	}

	// Blanket and empty sets short-circuit: nothing to scan by range.
	blanket, _ := ParseSelectorSet(NamespaceAgent, []string{"*"})
	if blanket.KeyRanges() != nil || blanket.Exacts() != nil {
		t.Error("blanket set should produce no ranges and no exacts")
	}
	bLo, bHi := blanket.Bound()
	if bLo != "" || bHi != UnboundedUpper() {
		t.Errorf("blanket bound = [%q,%q), want the full range", bLo, bHi)
	}
}

// TestAgentIDCharset pins the id validation the selector layer depends on: an id
// must never be able to carry a selector metacharacter.
func TestAgentIDCharset(t *testing.T) {
	good := []string{"a", "b1", "bot-01", "support.tier1.bot-01", "under_score", "a.b.c.d"}
	for _, id := range good {
		if !IsValidAgentID(id) {
			t.Errorf("IsValidAgentID(%q) = false, want true", id)
		}
	}
	bad := []string{
		"",              // empty
		"support.*",     // selector metacharacter: the escalation vector
		"*",             //
		"Support",       // uppercase
		"support/tier1", // gateway-unreachable
		"support bot",   // whitespace
		".support",      // leading separator
		"support.",      // trailing separator
		"-support",      // leading dash
		"support-",      // trailing dash
		"_support",      // leading underscore
		"support@host",  // out-of-charset
		"suppört",       // non-ASCII
		"support\x00",   // NUL
		strings.Repeat("a", MaxAgentIDLen+1),
	}
	for _, id := range bad {
		if IsValidAgentID(id) {
			t.Errorf("IsValidAgentID(%q) = true, want false", id)
		}
	}
}

// TestBuiltinSelectorExpansions is the behavior guard for the selector layer's
// defaults, in EVERY namespace: member reaches nothing (the point of the layer)
// and root/admin reach everything, with no stored row involved.
//
// Iterating Namespaces() rather than naming agent explicitly is deliberate: a
// namespace added later without being wired into ExpandSelectors fails here
// instead of silently leaving root unable to reach it (or, worse, leaving member
// able to).
func TestBuiltinSelectorExpansions(t *testing.T) {
	member, ok := ExpandSelectors(RoleMember)
	if !ok {
		t.Fatal("ExpandSelectors(member) not ok")
	}
	if !member.IsEmpty() {
		t.Errorf("member selectors = %v, want empty (default-deny)", member.Strings())
	}
	for _, ns := range Namespaces() {
		if member.For(ns).Match("support.bot") {
			t.Errorf("built-in member must reach no %s", ns)
		}
	}

	for _, role := range []string{RoleRoot, RoleAdmin} {
		grants, ok := ExpandSelectors(role)
		if !ok {
			t.Fatalf("ExpandSelectors(%s) not ok", role)
		}
		for _, ns := range Namespaces() {
			set := grants.For(ns)
			if !set.IsBlanket() || !set.Match("anything.at.all") {
				t.Errorf("%s %s selectors = %v, want blanket", role, ns, set.Strings())
			}
		}
	}

	if _, ok := ExpandSelectors("custom-role"); ok {
		t.Error("ExpandSelectors(custom-role) should not resolve as a built-in")
	}
}

// TestNamespacesAreIndependent is the anti-escalation guard for the second
// selector namespace: reach in one namespace must neither match nor fund a grant
// in the other. Without this, adding the dataset namespace would silently hand
// every holder of blanket agent reach the whole application datastore.
func TestNamespacesAreIndependent(t *testing.T) {
	agentOnly := AgentGrants(NewSelectorSet(BlanketSelector))

	// Matching: blanket agent reach matches no dataset.
	if agentOnly.For(NamespaceDataset).Match("acme.prod") {
		t.Error("blanket AGENT reach matched a dataset")
	}
	if !agentOnly.For(NamespaceAgent).Match("support.bot") {
		t.Error("blanket agent reach should match an agent")
	}

	// Containment: blanket agent reach cannot fund a dataset grant.
	wantsDataset := NewSelectorGrants(map[Namespace]SelectorSet{
		NamespaceDataset: NewSelectorSet("acme.prod"),
	})
	if agentOnly.Contains(wantsDataset) {
		t.Error("blanket AGENT reach funded a DATASET grant")
	}

	// ...and the converse.
	datasetOnly := NewSelectorGrants(map[Namespace]SelectorSet{
		NamespaceDataset: NewSelectorSet(BlanketSelector),
	})
	wantsAgent := AgentGrants(NewSelectorSet("support.bot"))
	if datasetOnly.Contains(wantsAgent) {
		t.Error("blanket DATASET reach funded an AGENT grant")
	}

	// Within a namespace, containment still works normally.
	if !datasetOnly.Contains(wantsDataset) {
		t.Error("blanket dataset reach should contain an exact dataset grant")
	}

	// The blanket permission differs per namespace, so neither access:manage
	// permission unlocks the other's blanket selector.
	agentPerm, _ := NamespaceAgent.BlanketPermission()
	datasetPerm, _ := NamespaceDataset.BlanketPermission()
	if agentPerm == datasetPerm {
		t.Fatalf("both namespaces gate blanket on %q; they must be independent", agentPerm)
	}
	if agentPerm != AgentAccessManage || datasetPerm != DatastoreAccessManage {
		t.Errorf("blanket permissions = (%q, %q), want (%q, %q)",
			agentPerm, datasetPerm, AgentAccessManage, DatastoreAccessManage)
	}
}

// TestBlanketGrantsCoversEveryNamespace pins the rule that root/admin reach is
// derived from Namespaces() rather than a hard-coded pair, so a new namespace is
// not silently withheld from the roles defined to reach everything.
func TestBlanketGrantsCoversEveryNamespace(t *testing.T) {
	g := BlanketGrants()
	for _, ns := range Namespaces() {
		if !g.For(ns).IsBlanket() {
			t.Errorf("BlanketGrants() has no blanket reach in namespace %q", ns)
		}
	}
}

// TestAgentAccessPermissionsClassification pins the two new catalog entries: they
// must reach root/admin automatically, must NOT reach member, and access:manage
// must be management-class so it can never appear in an API key's scope (which is
// what guarantees a key never bypasses the selector check).
func TestAgentAccessPermissionsClassification(t *testing.T) {
	for _, p := range []Permission{AgentAccessRead, AgentAccessManage} {
		if !IsKnown(p) {
			t.Errorf("%q is not in the catalog", p)
		}
	}
	if IsManagement(AgentAccessRead) {
		t.Error("agent.access:read should be data-plane")
	}
	if !IsManagement(AgentAccessManage) {
		t.Error("agent.access:manage should be management-class")
	}

	member, _ := Expand(RoleMember)
	if member.Has(AgentAccessRead) || member.Has(AgentAccessManage) {
		t.Error("built-in member must hold neither agent.access permission")
	}
	for _, role := range []string{RoleRoot, RoleAdmin} {
		set, _ := Expand(role)
		if !set.Has(AgentAccessRead) || !set.Has(AgentAccessManage) {
			t.Errorf("%s should hold both agent.access permissions", role)
		}
	}

	def := DefaultAPIKeyScopes()
	if def.Has(AgentAccessRead) || def.Has(AgentAccessManage) {
		t.Error("the default API-key scope must hold neither agent.access permission")
	}
}

func TestSelectorAndGrantIntersect(t *testing.T) {
	// Blanket intersected with subtree yields subtree.
	if got, ok := BlanketSelector.Intersect(Selector("support.*")); !ok || got != Selector("support.*") {
		t.Fatalf("blanket intersect subtree = (%q, %v)", got, ok)
	}
	// Subtree intersected with exact inside subtree yields exact.
	if got, ok := Selector("support.*").Intersect(Selector("support.bot-01")); !ok || got != Selector("support.bot-01") {
		t.Fatalf("subtree intersect exact = (%q, %v)", got, ok)
	}
	// Disjoint subtrees yield false.
	if _, ok := Selector("support.*").Intersect(Selector("billing.*")); ok {
		t.Fatal("expected disjoint subtrees not to intersect")
	}

	live := NewSelectorGrants(map[Namespace]SelectorSet{
		NamespaceAgent:   NewSelectorSet(Selector("support.*")),
		NamespaceDataset: NewSelectorSet(BlanketSelector),
	})
	bounded := NewSelectorGrants(map[Namespace]SelectorSet{
		NamespaceAgent:   NewSelectorSet(Selector("support.bot-01"), Selector("sales.bot-02")),
		NamespaceDataset: NewSelectorSet(Selector("fin.2026")),
		NamespaceSubject: NewSelectorSet(Selector("user.alice")),
	})
	got := live.Intersect(bounded)
	if s := got.For(NamespaceAgent).Strings(); len(s) != 1 || s[0] != "support.bot-01" {
		t.Fatalf("agent intersect = %v, want [support.bot-01]", s)
	}
	if s := got.For(NamespaceDataset).Strings(); len(s) != 1 || s[0] != "fin.2026" {
		t.Fatalf("dataset intersect = %v, want [fin.2026]", s)
	}
	if !got.For(NamespaceSubject).IsEmpty() {
		t.Fatalf("subject intersect = %v, want empty", got.For(NamespaceSubject).Strings())
	}
}
