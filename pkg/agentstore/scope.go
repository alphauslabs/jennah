package agentstore

import (
	"errors"
	"strings"

	"github.com/alphauslabs/jennah/pkg/authz"
)

// This file holds the RESOLVED SCOPE SET: the value every per-scope data-plane
// statement is clamped to (add-memory-scopes phase 1).
//
// NAMING DEBT, stated loudly because it is load-bearing: the column is called
// `AgentInstanceId` and it holds a SCOPE id. A memory scope is an isolated
// context bucket owned by one enterprise; an agent workspace is one KIND of
// scope, and it was the only kind when the schema was written. The column keeps
// the name because renaming it means rewriting every data-plane table (Spanner
// primary keys are immutable), and it would also invalidate the selector
// grammar's documented reasoning, the tenancy guard's regexps, and every spec and
// note that names it. Read `AgentInstanceId` as "scope id" everywhere in this
// package, in `notes/jennah-arch.md`, and in the specs. If it is ever renamed,
// that is a data migration of its own, not a rider on another change.
//
// The type exists to make the tenant boundary hold by construction rather than by
// every call site remembering to check. A ScopeSet cannot be built from a
// []string and cannot be built from request data: the only two constructors take
// either an authz.Admission (which only the authorization path can produce,
// because producing one runs the selector match) or an explicit server-side
// scope id for callers that have no request at all. This mirrors the precedent
// set when the tenancy guard was taught to reject helper-built Params: the
// boundary holds because the wrong thing does not typecheck.
//
// PHASE 1 STATE: a ScopeSet always carries EXACTLY ONE scope, so every statement
// emits the same `AgentInstanceId = @agentId` equality it emitted before this
// type existed and no query plan changes. The set-valued clamp
// (`AgentInstanceId IN UNNEST(@agentId)`) is what the type is for, and arrives
// with the multi-scope query; the tenancy guards already accept both forms and
// reject a third, so the widening lands against a boundary check that is already
// in place.

var (
	// ErrNoScope is the typed refusal for a request whose resolved scope set is
	// empty. It is NOT executed as an unclamped or empty-set query: an empty result
	// is indistinguishable from "nothing matched", which would report an
	// authorization outcome as an absence of data.
	ErrNoScope = errors.New("no resolved scope")
	// ErrMultiScopeWrite is the typed refusal for a write naming more than one
	// scope. A commit writes exactly one scope: multi-scope atomic writes are
	// impossible across regions, so allowing them where two scopes happen to share a
	// database would make a commit's meaning depend on deployment topology.
	ErrMultiScopeWrite = errors.New("a write targets exactly one scope")
	// ErrMultiScopeUnsupported guards the statements whose SQL is a single fixed
	// literal (memory.go, embedding.go), which can therefore carry only the equality
	// clamp form. Reachable only once a constructor admits more than one scope; the
	// multi-scope query replaces these guards with the array-form literals rather
	// than removing them.
	ErrMultiScopeUnsupported = errors.New("multi-scope read not supported by this statement")
	// ErrMultiScopeFilters refuses a metadata-filtered semantic section over SEVERAL
	// scopes. The filter is an EXISTS over the interleaved metadata child, which must
	// correlate to the chunk's OWN scope: chunk ids are unique within a scope and not
	// across them, so clamping the child to the same SET would let one scope's
	// metadata row satisfy a filter for another scope's identically-named chunk. The
	// correlated form that would be correct is a THIRD clamp form, which the tenancy
	// guard exists to make impossible, so this is refused rather than answered
	// wrongly. Filtering within one scope is unaffected.
	ErrMultiScopeFilters = errors.New("metadata filters are not supported across several scopes")
	// ErrMultiScopeGenerate refuses server-side query embedding over several scopes.
	// The managed-embedding search is its own fixed literal (embedding.go) and the
	// set-valued form of it is not written yet; a caller may supply a precomputed
	// query vector meanwhile. Narrow and mechanical, unlike ErrMultiScopeFilters,
	// which is a boundary decision.
	// ErrMultiScopeGenerate refuses server-side query embedding over several scopes.
	//
	// IT IS NOW A DELIBERATE HOLD RATHER THAN A MECHANICAL LIMIT. It originally existed
	// because the managed-embedding search was its own fixed literal and the set-valued
	// form of it was never written. fix-query-embedding-per-row deleted that literal:
	// the query vector is resolved separately and bound, so the multi-scope search
	// would now serve query text with no new statement at all. The refusal is kept
	// because lifting it WIDENS a caller-facing capability, which wants its own review
	// rather than arriving as a side effect of a performance fix. A caller may supply a
	// precomputed query vector meanwhile.
	ErrMultiScopeGenerate = errors.New("server-side query embedding is not supported across several scopes")
	// ErrNoQueryVector is returned when a semantic section resolves to no query
	// vector: neither a caller-supplied embedding nor query text the platform could
	// embed, or an embedding call that came back empty.
	//
	// An empty vector is refused rather than searched with, because it would rank
	// every chunk identically and return an arbitrary top-k indistinguishable from a
	// real answer.
	ErrNoQueryVector = errors.New("the semantic section has no query vector")
	// ErrWrongNamespace rejects an Admission resolved in a namespace other than the
	// agent/scope one. An admission carries no meaning outside the namespace whose
	// selectors produced it.
	ErrWrongNamespace = errors.New("admission is not scope-namespaced")
	// ErrHybridNeedsQueryText refuses a hybrid semantic section that supplies only a
	// precomputed embedding (add-hybrid-retrieval). The lexical channel matches WORDS,
	// and the query text cannot be recovered from a vector, so there is nothing for it
	// to search.
	//
	// It REFUSES rather than degrading to vector-only, which is the same rule
	// reranking follows: a caller who asked for two channels and silently got one has
	// been handed a plain result that looks like a better one, with no way to tell.
	ErrHybridNeedsQueryText = errors.New("hybrid retrieval requires query text, not only an embedding")
	// ErrSupersededWithAsOf refuses a semantic section that asks for superseded
	// chunks AND supplies a valid-time instant (add-superseded-memory-context).
	//
	// "What was held at T" and "what has since been replaced" are different
	// questions with overlapping answers, and a result satisfying either would be
	// read as the other: an as-of search legitimately returns passages that are
	// retired NOW, so serving one for the other would look right and mean something
	// else. Refused rather than resolved in favour of one, on the same rule the
	// hybrid and rerank refusals follow.
	ErrSupersededWithAsOf = errors.New("the superseded selector and a valid-time instant are different questions; supply one")
	// ErrLexicalNotReady refuses hybrid retrieval for an enterprise whose stored
	// chunks are not fully indexed: one that has not adopted the lexical channel, or
	// one whose enable backfill has not finished.
	//
	// It REFUSES rather than falling back to the vector channel, for the reason the
	// spec gives: a lexical channel ranking over a partially built index returns fewer
	// results than the slice contains and says nothing about it, which is the same
	// silent under-return the index's partitioning exists to prevent.
	ErrLexicalNotReady = errors.New("the lexical channel is not ready for this enterprise")
)

// ScopeSet is the resolved set of memory scopes a request is clamped to: the
// scopes the gateway ADMITTED, never the scopes a caller named. Every per-scope
// data-plane statement binds it as a query parameter, so no scope identifier ever
// enters query text.
//
// The zero value is empty and is refused by every store method (ErrNoScope).
type ScopeSet struct {
	ids []string
}

// newScopeSet is the single internal constructor. It is unexported on purpose:
// the two exported constructors below are the only ways in from outside this
// package, and each carries its own evidence that the ids were resolved rather
// than supplied.
func newScopeSet(ids ...string) ScopeSet {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return ScopeSet{}
	}
	return ScopeSet{ids: out}
}

// AdmittedScopes converts an authorization decision into the scope set the store
// will clamp to. The Admission is the evidence: it exists only because every id
// in it matched the caller's resolved selectors for the scope namespace, so a
// scope set can never be assembled from a request body.
func AdmittedScopes(a authz.Admission) (ScopeSet, error) {
	if a.IsEmpty() {
		return ScopeSet{}, ErrNoScope
	}
	if !isScopeNamespace(a.Namespace()) {
		return ScopeSet{}, ErrWrongNamespace
	}
	s := newScopeSet(a.IDs()...)
	if s.Empty() {
		return ScopeSet{}, ErrNoScope
	}
	return s, nil
}

// AdmittedScopeSet unions several authorization decisions into one resolved scope
// set, for a request naming scopes of BOTH kinds (add-memory-scopes phase 4).
//
// It takes admissions rather than ids for the same reason AdmittedScopes does, and
// takes SEVERAL because the namespace that authorizes a scope follows the scope's
// KIND: an agent workspace is admitted against the caller's agent selectors and a
// subject scope against their subject selectors, so a query spanning both is two
// decisions whose results clamp one statement. Each admission must be scope-
// namespaced; one resolved in the dataset namespace is refused, because an
// admission carries no meaning outside the namespace whose selectors produced it.
//
// The union is deduplicated by newScopeSet. Two admissions cannot name the same id
// in different namespaces for the same request, since a scope has exactly one kind,
// but the set does not depend on that to be correct.
func AdmittedScopeSet(admissions ...authz.Admission) (ScopeSet, error) {
	ids := make([]string, 0, len(admissions))
	for _, a := range admissions {
		if a.IsEmpty() {
			continue
		}
		if !isScopeNamespace(a.Namespace()) {
			return ScopeSet{}, ErrWrongNamespace
		}
		ids = append(ids, a.IDs()...)
	}
	s := newScopeSet(ids...)
	if s.Empty() {
		return ScopeSet{}, ErrNoScope
	}
	return s, nil
}

// isScopeNamespace reports whether ns authorizes MEMORY SCOPES. Two do, one per
// scope kind, and they are independent: which one governs a given scope is decided
// by that scope's kind, never by the request.
func isScopeNamespace(ns authz.Namespace) bool {
	return ns == authz.NamespaceAgent || ns == authz.NamespaceSubject
}

// TrustedScope builds a single-scope set for a SERVER-SIDE caller acting without
// a request: an operator command, a smoke test, or a background writer whose
// scope id comes from a stored row rather than from anyone's input. There is no
// authorization decision to carry because there is no caller to authorize.
//
// It is deliberately the narrow exception, named to be conspicuous in review, and
// its call sites are enumerated by TestTrustedScopeCallers. Adding one is a
// security-reviewed decision, exactly like adding a table to
// enterpriseScopedTables. It MUST NOT be called with a value that came from a
// request: that would launder caller input past the authorization path this type
// exists to require.
func TrustedScope(id string) ScopeSet { return newScopeSet(id) }

// Empty reports whether the set clamps to no scope at all.
func (s ScopeSet) Empty() bool { return len(s.ids) == 0 }

// Len returns how many scopes the set clamps to.
func (s ScopeSet) Len() int { return len(s.ids) }

// IDs returns the scope ids as a copy, so a holder cannot widen the set.
func (s ScopeSet) IDs() []string {
	if len(s.ids) == 0 {
		return nil
	}
	return append([]string(nil), s.ids...)
}

// String renders the set for logs. Scope ids are the caller's own identifiers and
// are already logged by the request path.
func (s ScopeSet) String() string { return strings.Join(s.ids, ",") }

// clamp returns the value to bind to the scope-clamp parameter, choosing the form
// by CARDINALITY: one scope binds as a string against `AgentInstanceId =
// @agentId`, several bind as an array against `AgentInstanceId IN
// UNNEST(@agentId)`. There is no third form, and the tenancy guards fail any
// statement that emits one.
//
// Choosing by cardinality rather than always binding an array is what keeps every
// existing single-scope request byte-identical: the same statement text, the same
// bound string, and the same single-contiguous-range query plan. A blanket switch
// to the array form would make every request in the platform pay a plan change to
// enable a feature most requests do not use.
func (s ScopeSet) clamp() any {
	if len(s.ids) == 1 {
		return s.ids[0]
	}
	return append([]string(nil), s.ids...)
}

// writeTarget returns the one scope a write lands in, refusing an empty set and a
// set naming more than one scope.
func (s ScopeSet) writeTarget() (string, error) {
	switch len(s.ids) {
	case 0:
		return "", ErrNoScope
	case 1:
		return s.ids[0], nil
	default:
		return "", ErrMultiScopeWrite
	}
}

// requireSingle is the entry check for the statements built from a single fixed
// SQL literal, which can carry only the equality clamp form. An empty set is
// refused before any statement executes.
func (s ScopeSet) requireSingle() error {
	switch len(s.ids) {
	case 0:
		return ErrNoScope
	case 1:
		return nil
	default:
		return ErrMultiScopeUnsupported
	}
}
