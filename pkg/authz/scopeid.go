package authz

import "errors"

// ErrAmbiguousScope is returned when a request names a scope in BOTH of the
// fields that can carry one, with different values.
var ErrAmbiguousScope = errors.New("authz: request names two different scopes")

// ScopeIDOf resolves the memory scope a request names from the two fields that
// can carry it: `scope_id`, which every HTTP route binds today, and
// `agent_instance_id`, the deprecated name it replaced.
//
// Both fields exist because the id outlived its name. A memory scope is the
// addressable unit of memory and an agent workspace is one KIND of scope, so
// `agent_instance_id` describes only one of the two things the field now holds.
// The proto keeps it as a deprecated alias so gRPC and SDK callers written against
// the old name keep working unchanged; both REST routes bind `scope_id`, so a REST
// caller never populates the old one.
//
// THE CONFLICT CASE REFUSES rather than resolving by precedence, and that is the
// whole reason this is a function instead of an `if id == ""` at each call site. A
// request that names two different scopes has not said which one it means, and
// picking one would decide an authorization question by field order: the
// interceptor would match the caller's selectors against the field it preferred
// while the handler could read the other. Refusing keeps one request naming one
// scope, which is what every layer below assumes.
//
// Equal values are not a conflict: a client that sets both to the same id has been
// unambiguous, just redundant.
func ScopeIDOf(scopeID, agentInstanceID string) (string, error) {
	switch {
	case scopeID == "":
		return agentInstanceID, nil
	case agentInstanceID == "", agentInstanceID == scopeID:
		return scopeID, nil
	default:
		return "", ErrAmbiguousScope
	}
}
