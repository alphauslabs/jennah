package services

import (
	"context"
	"testing"

	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The grant-time half of the namespace-isolation guarantee (add-app-datastore).
// internal/aclmw covers the enforcement half — that a dataset selector is what
// admits a call to a dataset. This file covers the DELEGATION half: that reach in
// one namespace can never be spent to buy reach in the other.
//
// Both halves matter and neither implies the other. A platform that enforced
// per-namespace but delegated across namespaces would let a holder of blanket
// agent reach mint themselves a role with blanket dataset reach and then pass the
// enforcement check honestly.

// ctxWithGrants returns a context carrying a resolved grant with selectors in
// both namespaces, as the authorization interceptor attaches them.
func ctxWithGrants(t *testing.T, perms []authz.Permission, agentSels, datasetSels []string) context.Context {
	t.Helper()
	sets := map[authz.Namespace]authz.SelectorSet{}
	for ns, raw := range map[authz.Namespace][]string{
		authz.NamespaceAgent:   agentSels,
		authz.NamespaceDataset: datasetSels,
	} {
		set, err := authz.ParseSelectorSet(ns, raw)
		if err != nil {
			t.Fatalf("test setup %s %v: %v", ns, raw, err)
		}
		sets[ns] = set
	}
	ctx := authz.WithPermissions(context.Background(), authz.NewSet(perms...))
	return authz.WithSelectors(ctx, authz.NewSelectorGrants(sets))
}

// Blanket AGENT reach funds no dataset grant, however broad it is. This is the
// escalation the per-namespace containment rule exists to stop: without it, every
// role and key already holding "*" over agents — which is every root- and
// admin-created one, plus every custom role backfilled when the agent selector
// layer shipped — would have been able to hand out the entire application
// datastore.
func TestAgentReachCannotFundDatasetGrant(t *testing.T) {
	// A caller with blanket agent reach, blanket agent-access authority, and NO
	// dataset reach of any kind.
	granter := ctxWithGrants(t,
		[]authz.Permission{authz.IAMRolesManage, authz.AgentAccessManage},
		[]string{"*"}, nil)

	for _, want := range []string{"acme.prod", "acme.*", "*"} {
		if _, err := checkGrantableSelectors(granter, authz.NamespaceDataset, []string{want}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("granting dataset selector %q from blanket AGENT reach: got %v, want PermissionDenied", want, err)
		}
	}
	// The same caller may still grant within its own namespace.
	if _, err := checkGrantableSelectors(granter, authz.NamespaceAgent, []string{"support.*"}); err != nil {
		t.Errorf("granting an agent selector from blanket agent reach: %v", err)
	}
}

// ...and the converse, so neither namespace is privileged over the other.
func TestDatasetReachCannotFundAgentGrant(t *testing.T) {
	granter := ctxWithGrants(t,
		[]authz.Permission{authz.IAMRolesManage, authz.DatastoreAccessManage},
		nil, []string{"*"})

	if _, err := checkGrantableSelectors(granter, authz.NamespaceAgent, []string{"support.bot"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("granting an agent selector from blanket DATASET reach: got %v, want PermissionDenied", err)
	}
	if _, err := checkGrantableSelectors(granter, authz.NamespaceDataset, []string{"acme.prod"}); err != nil {
		t.Errorf("granting a dataset selector from blanket dataset reach: %v", err)
	}
}

// The blanket selector is gated on the namespace's OWN access:manage permission.
// agent.access:manage must not unlock a blanket dataset grant, which is what
// makes the two administrations independently delegable.
func TestBlanketGateIsPerNamespace(t *testing.T) {

	// Blanket reach in both namespaces, but only AGENT access administration.
	agentAdmin := ctxWithGrants(t,
		[]authz.Permission{authz.IAMRolesManage, authz.AgentAccessManage},
		[]string{"*"}, []string{"*"})
	if _, err := checkGrantableSelectors(agentAdmin, authz.NamespaceDataset, []string{"*"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("blanket dataset grant with only agent.access:manage: got %v, want PermissionDenied", err)
	}
	if _, err := checkGrantableSelectors(agentAdmin, authz.NamespaceAgent, []string{"*"}); err != nil {
		t.Errorf("blanket agent grant with agent.access:manage: %v", err)
	}

	// The mirror image: only DATASET access administration.
	datasetAdmin := ctxWithGrants(t,
		[]authz.Permission{authz.IAMRolesManage, authz.DatastoreAccessManage},
		[]string{"*"}, []string{"*"})
	if _, err := checkGrantableSelectors(datasetAdmin, authz.NamespaceAgent, []string{"*"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("blanket agent grant with only datastore.access:manage: got %v, want PermissionDenied", err)
	}
	if _, err := checkGrantableSelectors(datasetAdmin, authz.NamespaceDataset, []string{"*"}); err != nil {
		t.Errorf("blanket dataset grant with datastore.access:manage: %v", err)
	}
}

// Changing a namespace's stored selectors requires that namespace's
// access:manage, independently. Role administration alone widens nothing, and
// authority over one namespace confers none over the other.
func TestSelectorManageIsPerNamespace(t *testing.T) {
	agentAdmin := ctxWithPerms(authz.IAMRolesManage, authz.AgentAccessManage)
	if err := requireSelectorManage(agentAdmin, authz.NamespaceAgent); err != nil {
		t.Errorf("agent.access:manage should permit changing agent selectors: %v", err)
	}
	if err := requireSelectorManage(agentAdmin, authz.NamespaceDataset); status.Code(err) != codes.PermissionDenied {
		t.Errorf("agent.access:manage must not permit changing dataset selectors: got %v", err)
	}

	rolesOnly := ctxWithPerms(authz.IAMRolesManage)
	for _, ns := range authz.Namespaces() {
		if err := requireSelectorManage(rolesOnly, ns); status.Code(err) != codes.PermissionDenied {
			t.Errorf("iam.roles:manage alone must not permit changing %s selectors: got %v", ns, err)
		}
	}
}

// A scoped dataset administrator carves within its subtree and cannot escape it —
// the dataset namespace's copy of the rule that access:manage governs WHETHER you
// may set selectors, never WHAT you may hand out.
func TestScopedDatasetAdminCannotEscape(t *testing.T) {
	granter := ctxWithGrants(t,
		[]authz.Permission{authz.IAMRolesManage, authz.DatastoreAccessManage},
		nil, []string{"analytics.*"})

	if _, err := checkGrantableSelectors(granter, authz.NamespaceDataset, []string{"analytics.reporting.*"}); err != nil {
		t.Errorf("carving inside the granted subtree: %v", err)
	}
	for _, escape := range []string{"finance.*", "analyticsx.prod", "*"} {
		if _, err := checkGrantableSelectors(granter, authz.NamespaceDataset, []string{escape}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("requesting %q from an analytics.*-scoped admin: got %v, want PermissionDenied", escape, err)
		}
	}
}

// A malformed dataset selector is InvalidArgument, not a denial: the caller's
// grammar is wrong, not their authority. Same split the agent namespace makes,
// and the same grammar — dataset ids reuse the agent-id shape precisely so a
// selector stays writable.
func TestDatasetSelectorGrammarErrors(t *testing.T) {
	granter := ctxWithGrants(t,
		[]authz.Permission{authz.IAMRolesManage, authz.DatastoreAccessManage},
		nil, []string{"*"})

	for _, bad := range []string{"acme*.prod", "acme/prod", "acme..*", "acme.", "ACME"} {
		if _, err := checkGrantableSelectors(granter, authz.NamespaceDataset, []string{bad}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("dataset selector %q: got %v, want InvalidArgument", bad, err)
		}
	}
}
