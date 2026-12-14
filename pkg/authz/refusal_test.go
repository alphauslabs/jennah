package authz

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The refusal's contract, which is a contract about what two answers have in COMMON.
// Asserting the status alone would miss the way this leaked before: a message that
// differs distinguishes precisely what the status stopped distinguishing.

func TestReachRefusalIsTheHandlersOwnNotFound(t *testing.T) {
	for _, f := range []ResourceFamily{FamilyAgent, FamilyScope, FamilyDataset} {
		err := ReachRefusal(f)
		st, ok := status.FromError(err)
		if !ok {
			t.Fatalf("family %q: not a status error: %v", f, err)
		}
		if st.Code() != codes.NotFound {
			t.Errorf("family %q: code = %v, want NotFound; any other code says the resource exists", f, st.Code())
		}
		// The message a caller naming a resource that does not exist receives, verbatim.
		// The handlers build theirs from NotFoundMessage too, so this is the pair being
		// held equal.
		if got, want := st.Message(), NotFoundMessage(f); got != want {
			t.Errorf("family %q: message = %q, want %q", f, got, want)
		}
		if st.Message() == "" {
			t.Errorf("family %q: empty message", f)
		}
	}
}

func TestReachRefusalCarriesNoNamespace(t *testing.T) {
	// The namespace of the decision is genuinely useful and is logged. On the wire it
	// announces that a scope by this id exists, which is the disclosure: "no SUBJECT
	// selector matches" says a subject scope is there.
	for _, f := range []ResourceFamily{FamilyAgent, FamilyScope, FamilyDataset} {
		msg := status.Convert(ReachRefusal(f)).Message()
		for _, leak := range []string{"subject", "selector", "access", "reach", "permission"} {
			if containsFold(msg, leak) {
				t.Errorf("family %q: refusal mentions %q: %q", f, leak, msg)
			}
		}
	}
}

func TestUnknownFamilyIsStillANotFound(t *testing.T) {
	// The wording depends on a map, and the guard in aclmw keeps it complete. The
	// SAFETY must not: an unclassified family still has to refuse as a not-found rather
	// than fall through to something that reveals the resource.
	err := ReachRefusal(ResourceFamily("something-new"))
	st := status.Convert(err)
	if st.Code() != codes.NotFound {
		t.Errorf("code = %v, want NotFound even for an unknown family", st.Code())
	}
	if st.Message() != "The requested resource was not found." {
		t.Errorf("message = %q, want the generic not-found", st.Message())
	}
}

func TestNotFoundMessageIsStableAcrossFamilies(t *testing.T) {
	// Each family words its own, and two families must not collide: a shared wording
	// would be fine for secrecy but would make the aclmw guard unable to tell a
	// classified service from an unclassified one.
	seen := map[string]ResourceFamily{}
	for _, f := range []ResourceFamily{FamilyAgent, FamilyScope, FamilyDataset} {
		m := NotFoundMessage(f)
		if prev, dup := seen[m]; dup {
			t.Errorf("families %q and %q share the wording %q", prev, f, m)
		}
		seen[m] = f
	}
}

// NotAdmittedError exists so a refusal can name WHICH id was out of reach, which is what
// lets the multi-scope surface match its own not-found instead of saying "one of the
// named scopes".
func TestNotAdmittedErrorNamesTheIDAndStaysComparable(t *testing.T) {
	err := error(&NotAdmittedError{Namespace: NamespaceSubject, ID: "acme.user.1"})
	if !errors.Is(err, ErrNotAdmitted) {
		t.Error("errors.Is(err, ErrNotAdmitted) is false; existing callers branch on that sentinel")
	}
	var na *NotAdmittedError
	if !errors.As(err, &na) {
		t.Fatal("errors.As could not recover the typed error")
	}
	if na.ID != "acme.user.1" || na.Namespace != NamespaceSubject {
		t.Errorf("recovered %+v, want the namespace and id it was built with", na)
	}
	if !containsFold(err.Error(), "acme.user.1") {
		t.Errorf("Error() = %q, want it to name the id for the log", err.Error())
	}
}

func containsFold(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}
