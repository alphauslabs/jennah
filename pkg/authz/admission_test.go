package authz

import (
	"context"
	"errors"
	"testing"
)

func grantsFor(t *testing.T, ns Namespace, sels ...string) SelectorGrants {
	t.Helper()
	set, err := ParseSelectorSet(ns, sels)
	if err != nil {
		t.Fatalf("ParseSelectorSet(%s, %v): %v", ns, sels, err)
	}
	return NewSelectorGrants(map[Namespace]SelectorSet{ns: set})
}

// TestAdmitRequiresResolvedSelectors is the fail-closed half: an admission is
// evidence that the authorization layer ran, so a context without resolved
// selectors must not be able to produce one. Without this, a misconfigured
// interceptor chain would hand the store a scope set it never authorized.
func TestAdmitRequiresResolvedSelectors(t *testing.T) {
	if _, err := Admit(context.Background(), NamespaceAgent, "agent-1"); !errors.Is(err, ErrSelectorsUnresolved) {
		t.Fatalf("Admit with no resolved selectors = %v, want ErrSelectorsUnresolved", err)
	}
}

// TestAdmitRefusesUnreachable covers the rule that a caller NAMES candidates and
// the gateway ADMITS them: an id outside the caller's reach refuses the request
// whole. Dropping it instead would return a result computed over fewer scopes
// than asked for, indistinguishable from one computed over all of them.
func TestAdmitRefusesUnreachable(t *testing.T) {
	ctx := WithSelectors(context.Background(), grantsFor(t, NamespaceAgent, "acme.*"))

	a, err := Admit(ctx, NamespaceAgent, "acme.support")
	if err != nil {
		t.Fatalf("Admit of a reachable id: %v", err)
	}
	if got := a.IDs(); len(got) != 1 || got[0] != "acme.support" {
		t.Fatalf("admitted ids = %v, want [acme.support]", got)
	}
	if a.Namespace() != NamespaceAgent {
		t.Fatalf("admission namespace = %q, want %q", a.Namespace(), NamespaceAgent)
	}

	if _, err := Admit(ctx, NamespaceAgent, "other.support"); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("Admit of an unreachable id = %v, want ErrNotAdmitted", err)
	}
	// One reachable and one not: the whole request is refused, not narrowed.
	if _, err := Admit(ctx, NamespaceAgent, "acme.support", "other.support"); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("Admit of a mixed set = %v, want ErrNotAdmitted (no partial admission)", err)
	}
}

// TestAdmitNamespacesAreIndependent: reach in one namespace never satisfies a
// request in another, which is what keeps the scope namespace from inheriting
// dataset reach (and, once subject scopes land, agent reach from covering them).
func TestAdmitNamespacesAreIndependent(t *testing.T) {
	ctx := WithSelectors(context.Background(), grantsFor(t, NamespaceDataset, "*"))
	if _, err := Admit(ctx, NamespaceAgent, "agent-1"); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("blanket dataset reach admitted an agent = %v, want ErrNotAdmitted", err)
	}
}

// TestAdmitRefusesEmpty: a request naming no resource yields no admission. An
// empty admitted set would clamp a statement to nothing and return an empty
// result, reporting an authorization outcome as an absence of data.
func TestAdmitRefusesEmpty(t *testing.T) {
	ctx := WithSelectors(context.Background(), grantsFor(t, NamespaceAgent, "*"))
	for _, in := range [][]string{nil, {""}, {"   "}} {
		if _, err := Admit(ctx, NamespaceAgent, in...); !errors.Is(err, ErrNoAdmittedResource) {
			t.Fatalf("Admit(%q) = %v, want ErrNoAdmittedResource", in, err)
		}
	}
	var zero Admission
	if !zero.IsEmpty() || zero.IDs() != nil {
		t.Fatal("the zero Admission must be empty: it is what a failed Admit returns")
	}
}

// TestAdmissionIDsAreCopied: a holder must not be able to widen the set it was
// handed by writing through the slice it got back.
func TestAdmissionIDsAreCopied(t *testing.T) {
	ctx := WithSelectors(context.Background(), grantsFor(t, NamespaceAgent, "*"))
	a, err := Admit(ctx, NamespaceAgent, "agent-1")
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	got := a.IDs()
	got[0] = "someone-elses-agent"
	if again := a.IDs(); again[0] != "agent-1" {
		t.Fatalf("admission was mutated through its returned slice: %v", again)
	}
}
