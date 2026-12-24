package authz

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// This file is the selector layer: the second, orthogonal half of
// authorization. A Permission answers "what KIND of operation may you perform";
// a Selector answers "on WHICH resource". Both must pass for a resource-scoped
// call (see internal/aclmw), and neither substitutes for the other or for
// the enterprise row-level tenancy clamp.
//
// Selectors live in NAMESPACES — one per resource family (agent, dataset). The
// grammar, matching, containment, and key-range translation are shared, because
// every selector-addressable id has the same shape (see IsValidResourceID). What
// is NOT shared is reach: a principal's sets are resolved and contained
// PER NAMESPACE, so blanket agent reach grants nothing over datasets and cannot
// fund a dataset grant. See SelectorGrants.
//
// The grammar is deliberately narrower than shell glob and much narrower than
// regex: exactly three forms, at most one '*', and a '*' only as the whole
// selector or as a ".*" suffix. That restriction is what makes both Contains
// (the anti-escalation check) and KeyRanges (the listing filter) total,
// exact functions rather than best-effort ones. A regex could express more, but
// it cannot be converted into a Spanner key range, its containment relation is
// not something to be hand-rolling in an authorization path, and REGEXP_CONTAINS
// is unanchored — so a selector "support" would silently also match
// "acme-support-evil".

// Namespace is the resource family a selector set scopes. Selectors are only
// ever compared, contained, or matched WITHIN a namespace.
type Namespace string

const (
	// NamespaceAgent scopes agent_instance_id, gated by agent.access:manage.
	NamespaceAgent Namespace = "agent"
	// NamespaceDataset scopes dataset_id, gated by datastore.access:manage.
	NamespaceDataset Namespace = "dataset"
	// NamespaceSubject scopes SUBJECT-kind memory scopes (add-memory-scopes),
	// gated by agent.subjects:manage.
	//
	// It is a third namespace rather than a widening of NamespaceAgent even though
	// both address ids in one identifier space, and that is the point: a subject
	// scope concentrates one person's memory into a single addressable unit, which
	// is what makes erasure possible and is also what raises the cost of a mistaken
	// grant. Independent namespaces mean no existing role or key gains subject
	// reach at deploy time and no migration grants it, so the rollout needs no
	// backfill of the kind the agent namespace itself required.
	NamespaceSubject Namespace = "subject"
)

// Namespaces returns every selector namespace, in a stable order. Iterating this
// rather than hard-coding a pair is what makes a third namespace a one-line
// addition instead of a hunt for every two-branch switch.
func Namespaces() []Namespace {
	return []Namespace{NamespaceAgent, NamespaceDataset, NamespaceSubject}
}

// noun is the word used for this namespace's resource in caller-facing error
// messages ("an agent selector must not be empty").
func (n Namespace) noun() string {
	if n == "" {
		return "resource"
	}
	return string(n)
}

// BlanketPermission returns the permission required to grant the blanket "*"
// selector in this namespace. ok is false for an unknown namespace, which callers
// must treat as fail-closed: an unrecognized namespace has no permission that
// unlocks blanket reach over it.
func (n Namespace) BlanketPermission() (Permission, bool) {
	switch n {
	case NamespaceAgent:
		return AgentAccessManage, true
	case NamespaceDataset:
		return DatastoreAccessManage, true
	case NamespaceSubject:
		return SubjectAccessManage, true
	default:
		return "", false
	}
}

// ReadPermission returns the permission that confers VISIBILITY of this
// namespace's selectors on a role or key (never access to the resources
// themselves). Either the read or the manage permission suffices.
func (n Namespace) ReadPermission() (Permission, bool) {
	switch n {
	case NamespaceAgent:
		return AgentAccessRead, true
	case NamespaceDataset:
		return DatastoreAccessRead, true
	case NamespaceSubject:
		return SubjectAccessRead, true
	default:
		return "", false
	}
}

const (
	// SelectorSeparator is the hierarchy separator inside a resource id. It is '.'
	// and NOT '/' because agent_instance_id binds as a single REST path segment in
	// every generated gateway route, so an id containing a '/' is reachable over
	// raw gRPC but 404s through the HTTP gateway.
	SelectorSeparator = "."

	// BlanketSelector matches every agent in the enterprise. Granting it requires
	// the AgentAccessManage permission.
	BlanketSelector Selector = "*"

	// MaxSelectorLen bounds a stored selector, matching the AgentSelectors column
	// width and the agent-id ceiling.
	MaxSelectorLen = 128

	// MaxSelectorsPerGrant caps how many selectors one role or API key may carry.
	// It keeps the listing disjunction small and bounds the per-request match cost;
	// a subtree prefix is the intended way to cover many agents, not a long list.
	MaxSelectorsPerGrant = 32

	// prefixSuffix is the only wildcard form a non-blanket selector may use.
	prefixSuffix = SelectorSeparator + "*"

	// rangeUpperSentinel is appended to a subtree prefix to form the exclusive
	// upper bound of its key range. 0x7B ('{') sits immediately above 'z' (0x7A),
	// the highest character a valid agent id may contain, so every id under the
	// prefix sorts below it. An id containing an out-of-charset character above
	// 0x7B would fall outside the range and simply not match, which fails closed.
	rangeUpperSentinel = "{"

	// unboundedUpper is the coarse upper bound used when a selector set is
	// unrestricted. It is the maximum Unicode code point, so it exceeds any id.
	unboundedUpper = "\U0010FFFF"
)

// Selector is one agent-access grant. It is exactly one of three forms:
//
//	"support.tier1.bot-01"  exact    — matches that one agent id
//	"support.tier1.*"       prefix   — matches "support.tier1" and its subtree
//	"*"                     blanket  — matches every agent in the enterprise
//
// Any other shape (a mid-string '*', a bare trailing '*' with no separator, more
// than one '*', a '?', a character class, a regular expression, a '/' separator)
// is rejected by ParseSelector and is therefore never storable.
type Selector string

// ParseSelector validates s as a selector in namespace ns and returns it. The
// error is suitable for a codes.InvalidArgument message: it names what was wrong
// without echoing unbounded caller input.
//
// ns affects only the wording of the error and the noun in the id rule — the
// grammar itself is namespace-invariant, because every selector-addressable id
// has the same shape (IsValidResourceID). Keeping one grammar is deliberate: two
// parsers would be two places for the "is '*' allowed here" question to be
// answered differently.
func ParseSelector(ns Namespace, s string) (Selector, error) {
	noun := ns.noun()
	switch {
	case s == "":
		return "", fmt.Errorf("a %s selector must not be empty", noun)
	case len(s) > MaxSelectorLen:
		return "", fmt.Errorf("a %s selector must be at most %d characters", noun, MaxSelectorLen)
	case s == string(BlanketSelector):
		return BlanketSelector, nil
	}
	if n := strings.Count(s, "*"); n > 0 {
		if n > 1 {
			return "", fmt.Errorf("a %s selector may contain at most one %q", noun, "*")
		}
		if !strings.HasSuffix(s, prefixSuffix) {
			// Catches "sup*.bot" (mid-string), "support*" (no separator before the
			// star), and "*.bot" (leading star) alike.
			return "", fmt.Errorf("a wildcard %s selector must be %q or end with %q", noun, "*", prefixSuffix)
		}
		core := strings.TrimSuffix(s, prefixSuffix)
		if !IsValidResourceID(core) {
			return "", fmt.Errorf("the prefix of a %q %s selector must be a valid %s id", prefixSuffix, noun, noun)
		}
		return Selector(s), nil
	}
	if !IsValidResourceID(s) {
		return "", fmt.Errorf("an exact %s selector must be a valid %s id", noun, noun)
	}
	return Selector(s), nil
}

// IsBlanket reports whether s matches every agent in the enterprise.
func (s Selector) IsBlanket() bool { return s == BlanketSelector }

// IsPrefix reports whether s is a subtree (".*") selector.
func (s Selector) IsPrefix() bool {
	return !s.IsBlanket() && strings.HasSuffix(string(s), prefixSuffix)
}

// core returns the literal part of the selector: the id itself for an exact
// selector, the prefix for a subtree selector, and "*" for the blanket (which is
// not a valid id, so it can never be matched by another selector).
func (s Selector) core() string {
	if s.IsPrefix() {
		return strings.TrimSuffix(string(s), prefixSuffix)
	}
	return string(s)
}

// Match reports whether s grants access to agentID.
//
// Matching is SEGMENT-ANCHORED: a subtree selector "p.*" matches only the id "p"
// itself and ids beginning with "p." — never an id that merely starts with the
// same characters. Without that anchoring, "support.*" would match
// "supportive-bot", which is a silent over-grant.
//
// agentID is always compared as a literal. No character of an id is ever treated
// as a pattern operator, so an id cannot act as a selector.
func (s Selector) Match(agentID string) bool {
	if agentID == "" {
		return false
	}
	if s.IsBlanket() {
		return true
	}
	if s.IsPrefix() {
		p := s.core()
		return agentID == p || strings.HasPrefix(agentID, p+SelectorSeparator)
	}
	return agentID == string(s)
}

// Contains reports whether every agent other can reach is also reachable by s —
// the per-selector half of the anti-escalation check.
//
// The blanket selector contains everything; nothing but the blanket contains the
// blanket. A subtree selector contains an exact selector or a narrower subtree it
// matches. An exact selector contains only itself: it does NOT contain the
// subtree selector of the same name, because "p.*" also reaches p's descendants.
func (s Selector) Contains(other Selector) bool {
	if s.IsBlanket() {
		return true
	}
	if other.IsBlanket() {
		return false
	}
	if s.IsPrefix() {
		// other.core() is a valid agent id here (guaranteed by ParseSelector), so
		// the segment-anchored rule applies to it directly: a subtree is contained
		// when its prefix is inside s, and an exact id when the id is inside s.
		return s.Match(other.core())
	}
	// s is exact: only the identical exact selector is contained.
	return !other.IsPrefix() && other == s
}

// Intersect returns the narrower selector when s and other overlap, or false
// when they are disjoint. Because selectors are tree-structured (blanket,
// segment-anchored subtree, or exact id), two overlapping selectors always have
// a containment relationship.
func (s Selector) Intersect(other Selector) (Selector, bool) {
	if s.Contains(other) {
		return other, true
	}
	if other.Contains(s) {
		return s, true
	}
	return "", false
}

// KeyRange is a half-open [Lo, Hi) range over AgentInstanceId, used to translate
// a subtree selector into a bounded scan of AgentDirectory's
// (EnterpriseId, AgentInstanceId) primary key order.
type KeyRange struct {
	Lo string
	Hi string
}

// SelectorSet is a principal's full agent reach: the union of its selectors. The
// empty set is the DEFAULT and grants access to no agent — it is not an error
// state and must never be read as "unrestricted".
type SelectorSet struct {
	sels []Selector // sorted, deduplicated
}

// NewSelectorSet builds a set from already-validated selectors.
func NewSelectorSet(sels ...Selector) SelectorSet {
	seen := make(map[Selector]struct{}, len(sels))
	out := make([]Selector, 0, len(sels))
	for _, s := range sels {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return SelectorSet{sels: out}
}

// ParseSelectorSet validates raw selector strings from a request against the
// grammar of namespace ns. It rejects the whole set if any entry is malformed or
// if the set exceeds MaxSelectorsPerGrant, so a partially-valid grant is never
// stored. The cap is per namespace, so granting dataset reach never crowds out
// agent reach.
func ParseSelectorSet(ns Namespace, ss []string) (SelectorSet, error) {
	if len(ss) > MaxSelectorsPerGrant {
		return SelectorSet{}, fmt.Errorf("at most %d %s selectors may be granted, got %d", MaxSelectorsPerGrant, ns.noun(), len(ss))
	}
	out := make([]Selector, 0, len(ss))
	for _, raw := range ss {
		s, err := ParseSelector(ns, raw)
		if err != nil {
			return SelectorSet{}, err
		}
		out = append(out, s)
	}
	return NewSelectorSet(out...), nil
}

// SelectorSetFromStrings builds a set from STORED selector strings, dropping any
// entry that no longer parses. Storage already validated them, so a drop can only
// mean the grammar tightened — and dropping is fail-safe, since a dropped
// selector grants nothing. Use ParseSelectorSet for caller input, which must be
// rejected rather than silently narrowed.
func SelectorSetFromStrings(ss []string) SelectorSet {
	out := make([]Selector, 0, len(ss))
	for _, raw := range ss {
		// The grammar is namespace-invariant, so stored strings re-parse without
		// knowing which namespace they came from; the namespace is carried by the
		// column they were read out of, not by the string.
		if s, err := ParseSelector("", raw); err == nil {
			out = append(out, s)
		}
	}
	return NewSelectorSet(out...)
}

// IsEmpty reports whether the set grants access to no agent.
func (s SelectorSet) IsEmpty() bool { return len(s.sels) == 0 }

// IsBlanket reports whether the set reaches every agent in the enterprise.
func (s SelectorSet) IsBlanket() bool {
	for _, sel := range s.sels {
		if sel.IsBlanket() {
			return true
		}
	}
	return false
}

// Len returns how many selectors the set holds.
func (s SelectorSet) Len() int { return len(s.sels) }

// Match reports whether any selector in the set grants access to agentID.
func (s SelectorSet) Match(agentID string) bool {
	for _, sel := range s.sels {
		if sel.Match(agentID) {
			return true
		}
	}
	return false
}

// Contains reports whether s reaches every agent other reaches — the
// anti-escalation check for a selector grant. The empty set is contained by
// anything; nothing but a set containing the blanket contains a blanket grant.
func (s SelectorSet) Contains(other SelectorSet) bool {
	for _, o := range other.sels {
		covered := false
		for _, mine := range s.sels {
			if mine.Contains(o) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// Intersect returns a SelectorSet matching only resources reachable by both s
// and other.
func (s SelectorSet) Intersect(other SelectorSet) SelectorSet {
	if s.IsEmpty() || other.IsEmpty() {
		return SelectorSet{}
	}
	var out []Selector
	for _, a := range s.sels {
		for _, b := range other.sels {
			if sel, ok := a.Intersect(b); ok {
				out = append(out, sel)
			}
		}
	}
	return NewSelectorSet(out...)
}

// names exactly what an anti-escalation check rejected, for the error message.
func (s SelectorSet) Except(other SelectorSet) []Selector {
	var out []Selector
	for _, mine := range s.sels {
		covered := false
		for _, o := range other.sels {
			if o.Contains(mine) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, mine)
		}
	}
	return out
}

// Slice returns the set's selectors, sorted.
func (s SelectorSet) Slice() []Selector {
	out := make([]Selector, len(s.sels))
	copy(out, s.sels)
	return out
}

// Strings returns the set's selectors as strings, sorted, for storage or for a
// response message. It returns nil for the empty set so a NULL column round-trips
// as NULL rather than as an empty array.
func (s SelectorSet) Strings() []string {
	if len(s.sels) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.sels))
	for _, sel := range s.sels {
		out = append(out, string(sel))
	}
	return out
}

// Exacts returns the ids the set matches exactly: every exact selector, plus the
// bare prefix of every subtree selector (since "p.*" also matches "p"). These are
// bound as an IN UNNEST array rather than a key range, because a point range
// cannot be expressed as [lo, hi) without a successor trick that would
// over-match a legacy id carrying an out-of-charset character.
func (s SelectorSet) Exacts() []string {
	if s.IsBlanket() {
		return nil
	}
	out := make([]string, 0, len(s.sels))
	for _, sel := range s.sels {
		out = append(out, sel.core())
	}
	sort.Strings(out)
	return out
}

// KeyRanges returns the half-open subtree ranges the set matches, one per prefix
// selector. It returns nil for a blanket or exact-only set (nothing to scan by
// range — see Exacts).
func (s SelectorSet) KeyRanges() []KeyRange {
	if s.IsBlanket() {
		return nil
	}
	var out []KeyRange
	for _, sel := range s.sels {
		if !sel.IsPrefix() {
			continue
		}
		lo := sel.core() + SelectorSeparator
		out = append(out, KeyRange{Lo: lo, Hi: lo + rangeUpperSentinel})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Lo < out[j].Lo })
	return out
}

// Bound returns a coarse [lo, hi) key bound covering everything the set can
// match. It is a scan-narrowing HINT, not the access decision: correctness comes
// from Exacts and KeyRanges, so an over-wide bound is safe while a too-narrow one
// would not be. For the common case — every selector under one subtree — it
// collapses the listing scan to that subtree's key range.
//
// A blanket or empty set returns the full range; callers short-circuit both cases
// before querying anyway.
func (s SelectorSet) Bound() (lo, hi string) {
	if s.IsBlanket() || s.IsEmpty() {
		return "", unboundedUpper
	}
	first := true
	for _, sel := range s.sels {
		// Each selector contributes [core, core+sentinel): the core itself is
		// matchable, and for a prefix selector the sentinel bound also covers the
		// whole subtree, since "p." sorts above "p" and below "p{".
		cLo := sel.core()
		cHi := cLo + rangeUpperSentinel
		if first {
			lo, hi, first = cLo, cHi, false
			continue
		}
		if cLo < lo {
			lo = cLo
		}
		if cHi > hi {
			hi = cHi
		}
	}
	return lo, hi
}

// UnboundedUpper is the coarse upper bound used for an unrestricted set. It is
// exported so the store layer can bind the same sentinel it documents.
func UnboundedUpper() string { return unboundedUpper }

// SelectorGrants is a principal's reach across every selector namespace: one
// SelectorSet per namespace, resolved together from the same role or key row.
//
// The zero value is the empty grant — no reach in any namespace — which is the
// correct default for a principal nobody has scoped, NOT an "unrestricted"
// sentinel. Reading a namespace nobody granted returns the empty set for the
// same reason.
//
// Namespaces never interact. That is the whole point of the type: a blanket
// agent selector must not confer, imply, or fund one byte of dataset reach, and
// the only way to guarantee that is to keep the sets in separate buckets and
// never fold them into a union.
type SelectorGrants struct {
	byNS map[Namespace]SelectorSet
}

// NewSelectorGrants builds a grant from per-namespace sets. Namespaces absent
// from the map resolve to the empty set.
func NewSelectorGrants(byNS map[Namespace]SelectorSet) SelectorGrants {
	if len(byNS) == 0 {
		return SelectorGrants{}
	}
	m := make(map[Namespace]SelectorSet, len(byNS))
	for ns, set := range byNS {
		m[ns] = set
	}
	return SelectorGrants{byNS: m}
}

// AgentGrants is the common single-namespace constructor: a principal scoped
// only over agents. It exists so the many agent-only call sites need not spell
// out a map literal.
func AgentGrants(s SelectorSet) SelectorGrants {
	return NewSelectorGrants(map[Namespace]SelectorSet{NamespaceAgent: s})
}

// BlanketGrants is the reach of a principal that holds every namespace's blanket
// selector (root and admin). It is written as an iteration over Namespaces()
// rather than a literal so a namespace added later is not silently withheld from
// the roles that are defined to reach everything.
func BlanketGrants() SelectorGrants {
	m := make(map[Namespace]SelectorSet, len(Namespaces()))
	for _, ns := range Namespaces() {
		m[ns] = NewSelectorSet(BlanketSelector)
	}
	return NewSelectorGrants(m)
}

// For returns the principal's reach in namespace ns, or the empty set if it has
// none. It never returns a set from a different namespace.
func (g SelectorGrants) For(ns Namespace) SelectorSet {
	if g.byNS == nil {
		return SelectorSet{}
	}
	return g.byNS[ns]
}

// With returns a copy of g with namespace ns set to s, leaving every other
// namespace untouched.
func (g SelectorGrants) With(ns Namespace, s SelectorSet) SelectorGrants {
	m := make(map[Namespace]SelectorSet, len(g.byNS)+1)
	for k, v := range g.byNS {
		m[k] = v
	}
	m[ns] = s
	return SelectorGrants{byNS: m}
}

// IsEmpty reports whether g reaches nothing in any namespace.
func (g SelectorGrants) IsEmpty() bool {
	for _, set := range g.byNS {
		if !set.IsEmpty() {
			return false
		}
	}
	return true
}

// Contains reports whether g reaches everything other reaches, checked
// INDEPENDENTLY IN EACH NAMESPACE — the anti-escalation rule for a selector
// grant. Reach in one namespace can never cover a request in another, so a
// grantor holding blanket agent reach and no dataset reach fails to contain any
// non-empty dataset request.
func (g SelectorGrants) Contains(other SelectorGrants) bool {
	for ns, req := range other.byNS {
		if !g.For(ns).Contains(req) {
			return false
		}
	}
	return true
}

// Intersect returns a SelectorGrants containing the intersection of g and other
// independently within each namespace.
func (g SelectorGrants) Intersect(other SelectorGrants) SelectorGrants {
	m := make(map[Namespace]SelectorSet, len(Namespaces()))
	for _, ns := range Namespaces() {
		if inter := g.For(ns).Intersect(other.For(ns)); !inter.IsEmpty() {
			m[ns] = inter
		}
	}
	return NewSelectorGrants(m)
}

// message. Namespaces with no reach are omitted.
func (g SelectorGrants) Strings() map[Namespace][]string {
	if len(g.byNS) == 0 {
		return nil
	}
	out := make(map[Namespace][]string, len(g.byNS))
	for ns, set := range g.byNS {
		if ss := set.Strings(); len(ss) > 0 {
			out[ns] = ss
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Grant is a principal's fully resolved authorization state: what kinds of
// operations it may perform (Permissions) and on which resources, per namespace
// (Selectors). The two are resolved together — from the same membership/role row,
// or from the same API-key row — so a caller can never end up with one dimension
// resolved and the other stale or missing.
type Grant struct {
	Permissions PermissionSet
	Selectors   SelectorGrants
}

// selCtxKey is unexported so only this package can set or read the attached set.
type selCtxKey struct{}

// WithSelectors returns a copy of ctx carrying the caller's resolved selector
// grants, so the selector interceptor and any handler that filters by resource
// (ListAgents, ListDatasets, CreateAgent's coverage check) can read them back
// without re-resolving.
func WithSelectors(ctx context.Context, g SelectorGrants) context.Context {
	return context.WithValue(ctx, selCtxKey{}, g)
}

// SelectorsFromContext returns the selector grants attached by the authorization
// interceptor. ok is false when NONE were attached, which is a different state
// from an empty grant: empty means "this principal reaches no resource" (a
// normal, authoritative answer), while !ok means resolution never ran. The
// selector interceptor treats !ok on an authenticated call as fail-closed, so a
// misconfigured chain denies rather than opens.
func SelectorsFromContext(ctx context.Context) (g SelectorGrants, ok bool) {
	g, ok = ctx.Value(selCtxKey{}).(SelectorGrants)
	return g, ok
}
