package authz

// The memory-vocabulary permissions (fix-vocabulary-permissions).
//
// These operations used to be gated on settings.enterprise:update and
// settings.enterprise:read. The permission was borrowed because it was already
// management-class, but it named a resource it did not govern: that read gated
// this one surface and nothing else in the platform, and the write could not be
// delegated for vocabularies without also handing over the enterprise's own
// settings. These tests pin the properties that made the move safe.

import (
	"strings"
	"testing"
)

// TestVocabularyPermissionsAreInTheCatalog is the shallowest of these and still
// worth having: a stored grant may only enumerate catalog values, so a permission
// the registry requires but the catalog omits would be one no role could ever be
// granted.
func TestVocabularyPermissionsAreInTheCatalog(t *testing.T) {
	for _, p := range []Permission{AgentVocabularyRead, AgentVocabularyManage} {
		if !IsKnown(p) {
			t.Errorf("%q is not in the catalog, so no role or key could be granted it", p)
		}
		group, resource, action, ok := Parse(p)
		if !ok || group != "agent" || resource != "vocabulary" {
			t.Errorf("%q parses as (%s, %s, %s); it belongs to the agent group, beside the memory it classifies",
				p, group, resource, action)
		}
	}
}

// TestVocabularyClassSurvivedTheMove is the property the move had to preserve.
//
// The write must stay management-class, which is the mechanism that keeps it out
// of every API key's scope and therefore stops an agent retuning the
// classification of its own memory. The read must stay data-plane, so a machine
// principal can still learn the classes it will be queried against. Both were
// true of the settings permissions they replaced, and a move that silently
// flipped either would be a security change wearing a rename.
func TestVocabularyClassSurvivedTheMove(t *testing.T) {
	if !IsManagement(AgentVocabularyManage) {
		t.Error("agent.vocabulary:manage is not management-class, so it could appear in an API key's scope, " +
			"letting an agent retune the vocabulary that classifies its own memory")
	}
	if IsManagement(AgentVocabularyRead) {
		t.Error("agent.vocabulary:read is management-class, so no API key could read the vocabulary it is " +
			"queried against; reading what classifies memory is not the act of changing it")
	}
	// The class is a per-permission property and not a property of the group. If
	// that ever stops being true, this pair is where it breaks first: they are one
	// resource whose two actions sit on opposite sides of the line.
	if IsManagement(AgentVocabularyRead) == IsManagement(AgentVocabularyManage) {
		t.Error("both vocabulary actions have the same class; the read and the write are deliberately split")
	}
}

// TestVocabularyPermissionsAreNotInTheMemberBundle is what makes the move
// behaviour-preserving rather than a widening.
//
// settings.enterprise:read was in no built-in bundle, so a plain member could not
// read a vocabulary before this change. Adding the replacement to the member
// bundle would have quietly granted every member, and every default-scoped API
// key, a capability they did not have. The siblings agent.access:read and
// agent.subjects:read are absent for the same reason.
func TestVocabularyPermissionsAreNotInTheMemberBundle(t *testing.T) {
	member, ok := Expand(RoleMember)
	if !ok {
		t.Fatal("member is not a built-in role")
	}
	for _, p := range []Permission{AgentVocabularyRead, AgentVocabularyManage} {
		if member.Has(p) {
			t.Errorf("the member bundle carries %q; it was not reachable by a member before this change", p)
		}
	}
	// Root and admin expand to the whole catalog, so they gain both without the
	// bundle naming them. That is the half a caller notices: an owner's ability to
	// manage vocabularies is unchanged by the rename.
	for _, role := range []string{RoleRoot, RoleAdmin} {
		perms, ok := Expand(role)
		if !ok {
			t.Fatalf("%s is not a built-in role", role)
		}
		for _, p := range []Permission{AgentVocabularyRead, AgentVocabularyManage} {
			if !perms.Has(p) {
				t.Errorf("%s does not hold %q, so the rename took an ability away from an owner", role, p)
			}
		}
	}
}

// TestNoVocabularyMethodStillUsesEnterpriseSettings guards the actual regression
// this change exists to prevent, in the direction it would recur: a new vocabulary
// method added later and gated on the old permission out of habit.
func TestNoVocabularyMethodStillUsesEnterpriseSettings(t *testing.T) {
	for method, perm := range methodPermissions {
		if !strings.Contains(method, "MemoryVocabulary") {
			continue
		}
		if perm == SettingsEnterpriseRead || perm == SettingsEnterpriseUpdate {
			t.Errorf("%s is gated on %q; the vocabulary surface is governed by agent.vocabulary:*, and a "+
				"permission named for enterprise settings cannot be audited for what it actually confers",
				method, perm)
		}
	}
}
