package authz

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// How a REACH refusal is worded, in one place, because its whole requirement is that
// it be indistinguishable from something else.
//
// A caller denied for reach must receive exactly what a caller naming a resource that
// does not exist receives. Otherwise the refusal answers "does this identifier name a
// real resource?" for free, to a principal holding no selector over it, and on the
// subject namespace those identifiers are people. Splitting the two answers across a
// handler and an interceptor is how they drift apart, so both build them from here.
//
// This deliberately takes NO argument for whether the resource exists. Creation verbs
// are exempted from the selector check by method (see aclmw.HandlerEnforced), so every
// refusal built here is one that must collapse: where the resource is absent the
// not-found is the right answer anyway, and where it exists it is the answer the
// contract compels. That is what keeps the dataset namespace cheap, since its
// enforcement path never consults the catalog and has no existence to report.

// ResourceFamily is the kind of thing an identifier names, which decides how a
// not-found is WORDED. It is not the same idea as a selector Namespace: the agent and
// subject namespaces are governed independently but a memory route reports both as an
// agent, because that is what its handler has always said and parity with the handler
// is the requirement.
type ResourceFamily string

const (
	FamilyAgent   ResourceFamily = "agent"
	FamilyScope   ResourceFamily = "scope"
	FamilyDataset ResourceFamily = "dataset"
)

// notFoundMessages are the handlers' own not-found sentences, verbatim. A refusal that
// matched the status but not the message would disclose exactly what the status stopped
// disclosing, so these are shared rather than duplicated: the handler and the
// interceptor read the same constant, and a reworded handler cannot silently reopen the
// leak.
var notFoundMessages = map[ResourceFamily]string{
	FamilyAgent:   "The requested agent was not found.",
	FamilyScope:   "The requested scope was not found.",
	FamilyDataset: "The dataset was not found.",
}

// NotFoundMessage is what a caller is told when an identifier names nothing they may
// see. An unrecognized family falls back to the least specific wording rather than
// panicking or naming the family: a refusal is the wrong place to surface a
// programming error, and echoing an unknown family would leak the shape of a resource
// the caller was not told about.
func NotFoundMessage(f ResourceFamily) string {
	if m, ok := notFoundMessages[f]; ok {
		return m
	}
	return "The requested resource was not found."
}

// ReachRefusal is the error a caller gets when no selector of theirs covers the
// resource they named. Every enforcement point returns THIS, not a status of its own:
// the interceptor that refuses before the handler, and the handlers that re-make the
// same admission decision on the way to the store.
//
// It carries no detail about the namespace the decision was made in. That naming is
// genuinely useful, and it survives where it discloses nothing: on a creation, and on
// a permission-class denial. Here it would say "this exists, you just cannot see it".
// The server-side log at the point of refusal is where an operator should read it.
func ReachRefusal(f ResourceFamily) error {
	return status.Error(codes.NotFound, NotFoundMessage(f))
}

// NOT here, deliberately: the anti-escalation refusal for an attempt to CONFER reach
// the caller does not hold (services.checkGrantableSelectors, in roles.go). It stays
// PermissionDenied and keeps naming the namespace, unchanged by this file, because that
// request names a GRANT rather than a resource: it discloses no resource's existence,
// so there is nothing to collapse, and a not-found there would describe an absence
// nobody asked about. It is called out because it is the obvious casualty of anyone
// sweeping PermissionDenied sites onto ReachRefusal.
//
// NOTHING PINS THAT EXCLUSION. This comment previously claimed a TestReachRefusalSites
// guarded it; no such test has ever existed. The nearest coverage is partial and
// indirect: services.TestAdmissionRefusalNamesTheNamespace asserts that a CREATION
// refused for reach keeps PermissionDenied and names the namespace, which is the other
// exempt case, and asserts the reach refusal beside it discloses no namespace. The
// anti-escalation site in roles.go has no such assertion, so sweeping it onto
// ReachRefusal would turn a statement about the caller's own grants into a not-found
// describing an absence nobody asked about, and every test would stay green.
