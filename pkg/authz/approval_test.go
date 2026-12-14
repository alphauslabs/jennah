package authz

import (
	"strings"
	"testing"
)

// approvalPermissions is the whole group, listed here so a permission added to the
// catalog without being considered by these guards fails the completeness check
// below rather than slipping past them.
var approvalPermissions = []Permission{
	ApprovalRequestsCreate,
	ApprovalRequestsRead,
	ApprovalRequestsCancel,
	ApprovalApproversRead,
	ApprovalApproversManage,
}

func TestApprovalGroupIsComplete(t *testing.T) {
	listed := NewSet(approvalPermissions...)
	for p := range catalog {
		group, _, _, ok := Parse(p)
		if !ok || group != "approval" {
			continue
		}
		if !listed.Has(p) {
			t.Errorf("catalog has approval permission %q that these guards do not cover; add it to approvalPermissions", p)
		}
	}
	for _, p := range approvalPermissions {
		if !IsKnown(p) {
			t.Errorf("approvalPermissions lists %q, which is not in the catalog", p)
		}
	}
}

// NO APPROVAL PERMISSION IS IN THE MEMBER BUNDLE, and that is the property that
// makes this change ship without altering any existing credential.
//
// The default API-key scope tracks the member bundle, so a permission entering it
// would silently hand every live key in the fleet the ability to make the platform
// send email — on the day this deploys, with no administrator having chosen it.
// Raising an approval must always be a deliberate grant.
func TestNoApprovalPermissionIsInTheMemberBundle(t *testing.T) {
	member, ok := Expand(RoleMember)
	if !ok {
		t.Fatal("Expand(member) not ok")
	}
	for _, p := range approvalPermissions {
		if member.Has(p) {
			t.Errorf("member holds %q: every existing key would gain it on deploy, and mailing people "+
				"is not something a default role should do", p)
		}
	}
}

// The default API-key scope is what an UNSCOPED key resolves to — including every
// key minted before scopes existed. It must be unchanged by this change.
func TestDefaultAPIKeyScopeGainsNoApprovalPermission(t *testing.T) {
	def := DefaultAPIKeyScopes()
	for _, p := range approvalPermissions {
		if def.Has(p) {
			t.Errorf("the default API-key scope holds %q; a pre-existing key would gain it silently", p)
		}
	}
}

// approvers:manage is management-class, which is what keeps it out of every API
// key's scope. That is the whole anti-abuse mechanism: an agent must never be able
// to widen the set of people the platform will email on its behalf.
func TestApproverManageIsManagementClass(t *testing.T) {
	if !IsManagement(ApprovalApproversManage) {
		t.Error("approval.approvers:manage is not management-class, so it could appear in an API key's scope — " +
			"an agent could then widen who it is allowed to email")
	}
	// The requesting side must NOT be management-class: an agent is the normal
	// caller, and management-class would bar it from every key and make the whole
	// feature human-only.
	for _, p := range []Permission{ApprovalRequestsCreate, ApprovalRequestsRead, ApprovalRequestsCancel, ApprovalApproversRead} {
		if IsManagement(p) {
			t.Errorf("%q is management-class, so no API key could carry it and no agent could use the feature", p)
		}
	}
}

// THE GROUP HAS NO DECIDE ACTION. Authority to decide is capability-based — an
// emailed token, or being a listed approver — so it is not something a role can be
// granted. A permission that let an administrator answer a question addressed to
// somebody else would defeat the point of asking a named human.
//
// The decision methods are on the no-permission allowlist instead, as
// dynamic-authorization entries.
func TestApprovalGroupHasNoDecideAction(t *testing.T) {
	for p := range catalog {
		group, resource, action, ok := Parse(p)
		if !ok || group != "approval" {
			continue
		}
		if strings.Contains(action, "decide") || strings.Contains(action, "approve") {
			t.Errorf("catalog has %q (%s:%s): deciding must not be expressible as a role grant", p, resource, action)
		}
	}
}
