package services

import (
	"context"
	"testing"

	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-memory-scopes task 4.5: anti-escalation on SUBJECT selector grants, on the
// same terms as the two existing namespaces.
//
// "Same terms" is the claim under test, and it has two halves that fail
// differently. Containment within the namespace stops a delegate widening their own
// reach; independence ACROSS namespaces stops any amount of agent or dataset
// authority funding a subject grant. The second is the one this namespace exists
// for: subject reach is reach over a person's memory.

// grantIn returns a caller holding perms with reach only in ns.
func grantIn(t *testing.T, ns authz.Namespace, perms []authz.Permission, sels ...string) context.Context {
	t.Helper()
	set, err := authz.ParseSelectorSet(ns, sels)
	if err != nil {
		t.Fatalf("test setup %v: %v", sels, err)
	}
	ctx := authz.WithPermissions(context.Background(), authz.NewSet(perms...))
	return authz.WithSelectors(ctx, authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{ns: set}))
}

// Containment inside the subject namespace behaves exactly as it does in the agent
// one: a delegate may carve within their own subtree and may not step outside it,
// and subjects:manage lets them SET selectors, never widen them.
func TestSubjectSelectorContainment(t *testing.T) {
	granter := grantIn(t, authz.NamespaceSubject,
		[]authz.Permission{authz.IAMRolesManage, authz.SubjectAccessManage}, "acme.*")

	got, err := checkGrantableSelectors(granter, authz.NamespaceSubject, []string{"acme.user.*"})
	if err != nil {
		t.Fatalf("carving inside the caller's own subtree: %v", err)
	}
	if len(got) != 1 || got[0] != "acme.user.*" {
		t.Fatalf("normalized set = %v, want [acme.user.*]", got)
	}
	for _, escape := range []string{"globex.*", "acmeish.*", "*"} {
		if _, err := checkGrantableSelectors(granter, authz.NamespaceSubject, []string{escape}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("granting %q from a subtree-scoped caller: got %v, want PermissionDenied", escape, err)
		}
	}
}

// THE CROSS-NAMESPACE HALF. No amount of agent or dataset authority funds a subject
// grant. A caller with BLANKET agent reach and agent.access:manage, the widest
// agent-side authority there is, can grant no subject selector at all.
func TestAgentAuthorityCannotFundASubjectGrant(t *testing.T) {
	agentAdmin := grantIn(t, authz.NamespaceAgent,
		[]authz.Permission{authz.IAMRolesManage, authz.AgentAccessManage, authz.DatastoreAccessManage},
		string(authz.BlanketSelector))

	for _, want := range []string{"acme.user.*", "*", "subj.alice"} {
		if _, err := checkGrantableSelectors(agentAdmin, authz.NamespaceSubject, []string{want}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("blanket AGENT admin granting subject %q: got %v, want PermissionDenied", want, err)
		}
	}
	// Their own namespace is unaffected, so this is containment and not a blanket
	// refusal of the caller.
	if _, err := checkGrantableSelectors(agentAdmin, authz.NamespaceAgent, []string{"support.*"}); err != nil {
		t.Fatalf("the same caller granting inside the AGENT namespace: %v", err)
	}
}

// Blanket subject reach requires the subject namespace's OWN manage permission.
// Holding the other two is not enough, which is what keeps the three delegable
// independently.
func TestSubjectBlanketRequiresItsOwnManagePermission(t *testing.T) {
	// Blanket reach, but manage in the wrong namespaces.
	wrongManage := grantIn(t, authz.NamespaceSubject,
		[]authz.Permission{authz.IAMRolesManage, authz.AgentAccessManage, authz.DatastoreAccessManage},
		string(authz.BlanketSelector))
	if _, err := checkGrantableSelectors(wrongManage, authz.NamespaceSubject, []string{"*"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("blanket subject grant without agent.subjects:manage: got %v, want PermissionDenied", err)
	}

	right := grantIn(t, authz.NamespaceSubject,
		[]authz.Permission{authz.IAMRolesManage, authz.SubjectAccessManage},
		string(authz.BlanketSelector))
	if _, err := checkGrantableSelectors(right, authz.NamespaceSubject, []string{"*"}); err != nil {
		t.Fatalf("blanket subject grant with agent.subjects:manage and blanket reach: %v", err)
	}
}

// Changing a role's or key's subject reach requires agent.subjects:manage on top of
// iam.roles:manage, so delegating role administration never implicitly delegates
// widening reach over a person's memory.
func TestRequireSubjectSelectorManage(t *testing.T) {
	if err := requireSelectorManage(ctxWithPerms(authz.IAMRolesManage), authz.NamespaceSubject); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("roles:manage alone: got %v, want PermissionDenied", err)
	}
	// The other namespaces' manage permissions do not substitute.
	if err := requireSelectorManage(ctxWithPerms(authz.IAMRolesManage, authz.AgentAccessManage), authz.NamespaceSubject); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("agent.access:manage standing in for subjects:manage: got %v, want PermissionDenied", err)
	}
	if err := requireSelectorManage(ctxWithPerms(authz.IAMRolesManage, authz.SubjectAccessManage), authz.NamespaceSubject); err != nil {
		t.Fatalf("with agent.subjects:manage: %v", err)
	}
}

// Selector VISIBILITY is per namespace too: agent.access:read reveals agent
// selectors and nothing else, so an agent-access administrator cannot enumerate an
// enterprise's subject topology through a role or key listing.
func TestSubjectSelectorVisibilityIsIndependent(t *testing.T) {
	agentReader := ctxWithPerms(authz.IAMRolesRead, authz.AgentAccessRead)
	vis := selectorVisibility(agentReader)
	if !vis[authz.NamespaceAgent] {
		t.Error("agent.access:read did not reveal agent selectors")
	}
	if vis[authz.NamespaceSubject] {
		t.Error("agent.access:read revealed SUBJECT selectors; the read permissions are independent")
	}

	subjectReader := ctxWithPerms(authz.IAMRolesRead, authz.SubjectAccessRead)
	if !selectorVisibility(subjectReader)[authz.NamespaceSubject] {
		t.Error("agent.subjects:read did not reveal subject selectors")
	}
	if selectorVisibility(subjectReader)[authz.NamespaceAgent] {
		t.Error("agent.subjects:read revealed AGENT selectors")
	}
}
