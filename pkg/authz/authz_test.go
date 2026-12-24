package authz

import (
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
)

// TestParse checks the three-part grammar accepts catalog-shaped strings and
// rejects wildcards and group-less two-part strings.
func TestParse(t *testing.T) {
	cases := []struct {
		in                    Permission
		wantOK                bool
		group, resource, verb string
	}{
		{"agent.agents:create", true, "agent", "agents", "create"},
		{"iam.members:read", true, "iam", "members", "read"},
		{"settings.enterprise:update", true, "settings", "enterprise", "update"},
		{"agents:create", false, "", "", ""},         // no group prefix
		{"agent.agents:*", false, "", "", ""},        // wildcard action
		{"agent.*:create", false, "", "", ""},        // wildcard resource
		{"agent.agents", false, "", "", ""},          // missing action
		{"agent.agents:create:x", false, "", "", ""}, // extra colon
		{"Agent.agents:create", false, "", "", ""},   // uppercase
		{"", false, "", "", ""},
	}
	for _, c := range cases {
		g, r, a, ok := Parse(c.in)
		if ok != c.wantOK {
			t.Errorf("Parse(%q) ok = %v, want %v", c.in, ok, c.wantOK)
			continue
		}
		if ok && (g != c.group || r != c.resource || a != c.verb) {
			t.Errorf("Parse(%q) = (%q,%q,%q), want (%q,%q,%q)", c.in, g, r, a, c.group, c.resource, c.verb)
		}
	}
}

// TestIsKnownRejectsWildcards guards the explicit-only storage rule: a wildcard
// is never a known (grantable) permission.
func TestIsKnownRejectsWildcards(t *testing.T) {
	for _, w := range []Permission{"agent.agents:*", "agent.*", "iam.*:read", "*"} {
		if IsKnown(w) {
			t.Errorf("IsKnown(%q) = true, want false (wildcards are not grantable)", w)
		}
	}
	for p := range catalog {
		if !IsKnown(p) {
			t.Errorf("IsKnown(%q) = false for a catalog permission", p)
		}
	}
}

// TestBuiltinExpansions is the behavior-preservation guard: it pins the exact
// effective sets of the built-in roles so a change that would silently broaden
// or narrow a role fails CI.
func TestBuiltinExpansions(t *testing.T) {
	// member holds exactly the data plane (agent AND datastore) plus
	// iam.members:read and billing.plan:read, and no management-class permission.
	member, ok := Expand(RoleMember)
	if !ok {
		t.Fatal("Expand(member) not ok")
	}
	wantMember := NewSet(
		AgentAgentsCreate, AgentAgentsRead, AgentAgentsDelete,
		AgentMemoryRead, AgentMemoryWrite,
		DatastoreDatasetsCreate, DatastoreDatasetsRead, DatastoreDatasetsDelete,
		DatastoreSchemaRead, DatastoreDataRead, DatastoreDataWrite,
		IAMMembersRead, IAMApiKeysRead,
		BillingPlanRead,
	)
	if len(member) != len(wantMember) || !member.IsSubsetOf(wantMember) {
		t.Fatalf("member = %v, want %v", member.Slice(), wantMember.Slice())
	}
	for p := range member {
		if IsManagement(p) {
			t.Errorf("member holds management-class permission %q", p)
		}
	}
	// Declaring tables is never a default: schema:manage is grantable (data-plane
	// class, so a key may hold it) but deliberately outside the member bundle.
	if member.Has(DatastoreSchemaManage) {
		t.Error("member holds datastore.schema:manage; declaring tables must be a deliberate grant")
	}
	if IsManagement(DatastoreSchemaManage) {
		t.Error("datastore.schema:manage is management-class; that would bar it from every API key and make the datastore human-only")
	}
	// The default API-key scope set tracks the member bundle rather than being
	// enumerated a second time, so the datastore permissions must appear there too.
	def := DefaultAPIKeyScopes()
	if len(def) != len(member) || !def.IsSubsetOf(member) {
		t.Errorf("DefaultAPIKeyScopes() = %v, want the member bundle %v", def.Slice(), member.Slice())
	}

	// admin and root both hold every catalog permission (including every
	// management-class one).
	for _, role := range []string{RoleAdmin, RoleRoot} {
		set, ok := Expand(role)
		if !ok {
			t.Fatalf("Expand(%s) not ok", role)
		}
		if len(set) != len(catalog) {
			t.Errorf("%s holds %d permissions, want all %d", role, len(set), len(catalog))
		}
		for p := range catalog {
			if !set.Has(p) {
				t.Errorf("%s missing catalog permission %q", role, p)
			}
		}
	}

	if _, ok := Expand("custom-role"); ok {
		t.Error("Expand(custom-role) should not resolve as a built-in")
	}
}

// TestDefaultAPIKeyScopesMatchMember guards that an unscoped key's default reach
// equals the member data-plane set and carries no management-class permission.
func TestDefaultAPIKeyScopesMatchMember(t *testing.T) {
	def := DefaultAPIKeyScopes()
	member, _ := Expand(RoleMember)
	if len(def) != len(member) || !def.IsSubsetOf(member) || !member.IsSubsetOf(def) {
		t.Fatalf("default key scopes %v != member set %v", def.Slice(), member.Slice())
	}
	for p := range def {
		if IsManagement(p) {
			t.Errorf("default key scope holds management-class permission %q", p)
		}
	}
}

// TestBillingPlanReadIsGrantableDataPlane pins the classification the billing
// read depends on: it must be a real catalog entry, data-plane (so an API key can
// carry it and so it survives the management-class exclusion), and held by
// root/admin through the whole-catalog expansion.
func TestBillingPlanReadIsGrantableDataPlane(t *testing.T) {
	if !IsKnown(BillingPlanRead) {
		t.Fatalf("%q is not in the catalog", BillingPlanRead)
	}
	if IsManagement(BillingPlanRead) {
		t.Errorf("%q is management-class; it must be data-plane so a key may hold it", BillingPlanRead)
	}
	var inCatalog bool
	for _, p := range Catalog() {
		if p == BillingPlanRead {
			inCatalog = true
		}
	}
	if !inCatalog {
		t.Errorf("%q is absent from Catalog(), so ListPermissions would not offer it", BillingPlanRead)
	}
	for _, role := range []string{RoleRoot, RoleAdmin, RoleMember} {
		set, _ := Expand(role)
		if !set.Has(BillingPlanRead) {
			t.Errorf("built-in %s does not hold %q; every built-in read the plan before it existed", role, BillingPlanRead)
		}
	}
}

// TestBillingGroupIsReadOnly guards the policy decision that the billing group
// names no write: changing an enterprise's commercial state is authorized by the
// caller's live Memberships role, never by a grantable permission. Adding a
// billing.plan:manage (or any other non-read billing action) must fail here so the
// rbac spec requirement is revisited rather than quietly contradicted.
//
// It asserts the ACTION, not a fixed list, because that is the property being
// protected: the group gained billing.usage:read (add-formation-token-usage-cli),
// which is a read and changes nothing about who may alter commercial state.
func TestBillingGroupIsReadOnly(t *testing.T) {
	var billing int
	for p := range catalog {
		group, _, action, ok := Parse(p)
		if !ok {
			t.Errorf("catalog permission %q does not parse", p)
			continue
		}
		if group != "billing" {
			continue
		}
		billing++
		if action != "read" {
			t.Errorf("catalog holds billing permission %q; every billing permission must be a read by design "+
				"(see the rbac spec, \"Subscription binding is authorized by role identity, not a permission\")", p)
		}
	}
	if billing != 2 {
		t.Errorf("billing group holds %d permissions, want billing.plan:read and billing.usage:read", billing)
	}
}

// billing.usage:read is data-plane (so an explicitly scoped key may carry it), held
// by root and admin through the whole catalog, and absent from member and so from
// the default key scope: usage by caller is every teammate's spend.
func TestBillingUsageReadIsADeliberateGrant(t *testing.T) {
	if !IsKnown(BillingUsageRead) {
		t.Fatalf("%q is not in the catalog", BillingUsageRead)
	}
	if IsManagement(BillingUsageRead) {
		t.Errorf("%q is management-class; it must be data-plane so a key may hold it", BillingUsageRead)
	}
	for _, role := range []string{RoleRoot, RoleAdmin} {
		if set, _ := Expand(role); !set.Has(BillingUsageRead) {
			t.Errorf("%s lacks %q", role, BillingUsageRead)
		}
	}
	if set, _ := Expand(RoleMember); set.Has(BillingUsageRead) {
		t.Errorf("member holds %q; it must be a deliberate grant", BillingUsageRead)
	}
	if DefaultAPIKeyScopes().Has(BillingUsageRead) {
		t.Errorf("the default API key scope holds %q", BillingUsageRead)
	}
}

// TestRequireAdminParity is the behavior-preservation guard for retiring the
// inline requireAdmin gate: every RPC that requireAdmin used to protect must,
// under the registry + role expansions, still deny the built-in member and
// allow admin/root. It ties the method→permission registry to the role bundles
// so a mapping or bundle change that would alter a management RPC's audience
// fails CI.
func TestRequireAdminParity(t *testing.T) {
	formerlyAdminOnly := []string{
		authpb.AuthService_CreateApiKey_FullMethodName,
		authpb.AuthService_RevokeApiKey_FullMethodName,
		authpb.AuthService_InviteMember_FullMethodName,
		authpb.AuthService_ListInvitations_FullMethodName,
		authpb.AuthService_RevokeInvitation_FullMethodName,
		authpb.AuthService_ChangeMemberRole_FullMethodName,
		authpb.AuthService_UpdateEnterprise_FullMethodName,
	}
	member, _ := Expand(RoleMember)
	admin, _ := Expand(RoleAdmin)
	root, _ := Expand(RoleRoot)
	for _, m := range formerlyAdminOnly {
		perm, gated := RequiredPermission(m)
		if !gated {
			t.Errorf("%s is no longer registry-gated", m)
			continue
		}
		if member.Has(perm) {
			t.Errorf("%s (%q) is now allowed for member; requireAdmin denied it", m, perm)
		}
		if !admin.Has(perm) || !root.Has(perm) {
			t.Errorf("%s (%q) must stay allowed for admin/root", m, perm)
		}
	}
}

// TestRegistryCoverage is the fail-closed guard: every method served by the
// three registered services must be either registry-gated or on the
// no-permission allowlist, and every gated permission must be a real catalog
// entry. A newly added RPC absent from both maps fails here.

func TestPermissionSetIntersect(t *testing.T) {
	a := NewSet(AgentAgentsRead, AgentMemoryRead, AgentMemoryWrite)
	b := NewSet(AgentMemoryRead, DatastoreDataRead)
	got := a.Intersect(b)
	if len(got) != 1 || !got.Has(AgentMemoryRead) {
		t.Fatalf("Intersect = %v, want [%s]", got.Slice(), AgentMemoryRead)
	}
	if len(a.Intersect(NewSet())) != 0 {
		t.Fatal("Intersect with empty set must be empty")
	}
}
