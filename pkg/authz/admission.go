package authz

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Admission is the RECORD OF AN AUTHORIZATION DECISION: the resource ids a
// caller was admitted to in one namespace, produced only by Admit below and
// therefore only from a context carrying resolved selector grants.
//
// It exists so a downstream layer can take "these are the resources this request
// may touch" as a value it cannot forge. The store layer converts it into its own
// resolved-scope-set type (agentstore.ScopeSet) and clamps every statement to it;
// because the ids live in an unexported field and the only constructor performs
// the selector match, a caller-supplied list of strings cannot become one.
//
// A caller NAMES candidates; the gateway ADMITS them. That distinction is the
// point of the type: Admit refuses the whole request when any named id is out of
// reach rather than dropping it from the set, because a silently narrowed set
// returns a partial answer indistinguishable from a complete one.
type Admission struct {
	ns  Namespace
	ids []string
}

var (
	// ErrNoAdmittedResource is returned when a request names no resource at all.
	// An empty admitted set would clamp a statement to nothing and return an empty
	// result, which reports an authorization outcome as an absence of data.
	ErrNoAdmittedResource = errors.New("authz: no resource named for admission")
	// ErrSelectorsUnresolved is returned when the context carries no resolved
	// selector grants. That state means the authorization interceptor never ran, so
	// nothing about the caller's reach has been established and the honest answer is
	// no. It is the same fail-closed direction aclmw takes.
	ErrSelectorsUnresolved = errors.New("authz: no resolved selectors on the request")
	// ErrNotAdmitted is returned when the caller holds no selector reaching one of
	// the named resources.
	ErrNotAdmitted = errors.New("authz: caller has no access to the named resource")
)

// Admit resolves the ids a request names in ns into an Admission, matching each
// against the caller's resolved selectors for THAT namespace only: reach in
// another namespace never satisfies this check.
//
// It is the same decision aclmw's interceptor makes on the way in, deliberately:
// the interceptor DENIES an out-of-reach request, and this records what was
// admitted so the value reaching the store carries its authorization with it.
// Running both means a handler cannot be reached by an unadmitted id even if the
// interceptor chain is ever misconfigured, and it costs one in-memory match.
//
// Every named id must match, or the whole request is refused with ErrNotAdmitted.
func Admit(ctx context.Context, ns Namespace, ids ...string) (Admission, error) {
	admitted := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			admitted = append(admitted, id)
		}
	}
	if len(admitted) == 0 {
		return Admission{}, ErrNoAdmittedResource
	}
	grants, ok := SelectorsFromContext(ctx)
	if !ok {
		return Admission{}, ErrSelectorsUnresolved
	}
	set := grants.For(ns)
	for _, id := range admitted {
		if !set.Match(id) {
			return Admission{}, &NotAdmittedError{Namespace: ns, ID: id}
		}
	}
	return Admission{ns: ns, ids: admitted}, nil
}

// NotAdmittedError names WHICH resource was out of reach, structurally rather than only
// inside a message.
//
// A caller needs it to refuse in the right terms. A request may name several resources,
// and its refusal has to be indistinguishable from the not-found for the same
// identifier, which means the refusal has to be able to say which identifier: reporting
// "one of the named scopes" where the absent case reports the offending id is exactly
// the difference that discloses existence. The id is the caller's own input, so naming
// it back reveals nothing they did not supply.
//
// It unwraps to ErrNotAdmitted, so existing errors.Is checks keep working.
type NotAdmittedError struct {
	Namespace Namespace
	ID        string
}

func (e *NotAdmittedError) Error() string {
	return fmt.Sprintf("%s: %s=%s", ErrNotAdmitted.Error(), e.Namespace, e.ID)
}

func (e *NotAdmittedError) Unwrap() error { return ErrNotAdmitted }

// Namespace returns the namespace the admission was resolved in. A consumer that
// expects one namespace MUST check it: an admission carries no meaning outside
// the namespace whose selectors produced it.
func (a Admission) Namespace() Namespace { return a.ns }

// IDs returns the admitted resource ids as a copy, so a consumer cannot widen the
// set it was handed.
func (a Admission) IDs() []string {
	if len(a.ids) == 0 {
		return nil
	}
	return append([]string(nil), a.ids...)
}

// IsEmpty reports whether the admission holds no resource, true for the zero
// value, which is what a failed Admit returns.
func (a Admission) IsEmpty() bool { return len(a.ids) == 0 }
