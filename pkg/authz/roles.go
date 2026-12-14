package authz

// Built-in role names. These mirror authstore's role constants (kept in sync by
// value) so this package can expand a role without importing authstore. The
// built-ins are virtual: they are never stored as rows and cannot be edited or
// deleted; their permission sets are defined entirely here.
const (
	RoleRoot   = "root"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// memberPermissions is the built-in member bundle: the full data plane plus
// iam.members:read, and no management-class permission. It reproduces the
// pre-RBAC member's reach exactly, and is also the default scope for an API key
// created without an explicit scope.
//
// billing.plan:read is here for the same reason iam.apikeys:read is: reading the
// enterprise's plan was available to every member before the permission existed,
// and a built-in bundle reproduces prior reach rather than narrowing it. The
// permission's purpose is to let a CUSTOM role (or an explicitly scoped key)
// decline commercial visibility — an enterprise cannot withhold it from someone
// holding the built-in member role, which is true of every data-plane permission.
//
// The datastore data-plane permissions are here for symmetry with the agent ones:
// a member may create, read, and delete datasets and read and write their data
// exactly as they may spawn agents and commit memory. This widens NOBODY's reach
// on its own, because dataset access is default-deny — a member's dataset
// selector set is empty (see ExpandSelectors), so these permissions authorize the
// KIND of operation and reach no dataset until a selector is granted.
//
// AgentVocabularyRead is deliberately absent, as agent.access:read and
// agent.subjects:read are. All three are data-plane and therefore grantable to a
// custom role or an explicitly scoped key, but none is something every member
// carries by default. Leaving it out is also what makes the move off
// settings.enterprise:read behaviour-preserving: that permission was in no bundle
// either, so a plain member could not read a vocabulary before this change and
// still cannot. AgentVocabularyManage cannot appear here at all, being
// management-class.
//
// BillingUsageRead is deliberately absent, although BillingPlanRead is present.
// The plan is one fact every member could read before RBAC; usage broken down by
// caller is every teammate's and key's spend, which is a deliberate grant to a
// custom role or an explicitly scoped key. Because the default key scope tracks
// this bundle, an unscoped key cannot read usage either.
//
// DatastoreSchemaManage is deliberately absent. It is data-plane class and so IS
// grantable to a custom role or an explicitly scoped key, but declaring a table
// issues DDL against a shared data-plane database, so it is not something every
// member carries by default. This is a considered asymmetry with
// AgentAgentsCreate, which IS in the bundle: spawning an agent writes a row,
// declaring a table changes a schema.
var memberPermissions = []Permission{
	AgentAgentsCreate,
	AgentAgentsRead,
	AgentAgentsDelete,
	AgentMemoryRead,
	AgentMemoryWrite,
	DatastoreDatasetsCreate,
	DatastoreDatasetsRead,
	DatastoreDatasetsDelete,
	DatastoreSchemaRead,
	DatastoreDataRead,
	DatastoreDataWrite,
	IAMMembersRead,
	IAMApiKeysRead,
	BillingPlanRead,
}

// IsBuiltinRole reports whether role is one of the built-in role names.
func IsBuiltinRole(role string) bool {
	switch role {
	case RoleRoot, RoleAdmin, RoleMember:
		return true
	default:
		return false
	}
}

// Expand returns the effective permission set of a built-in role. ok is false
// for any name that is not a built-in (a custom role, resolved from storage by
// the caller instead). root and admin both hold every catalog permission — they
// differ only in root's immutability and enterprise ownership, not in reach.
func Expand(role string) (PermissionSet, bool) {
	switch role {
	case RoleRoot, RoleAdmin:
		return allPermissions(), true
	case RoleMember:
		return NewSet(memberPermissions...), true
	default:
		return nil, false
	}
}

// ExpandSelectors returns the implicit selector grants of a built-in role, in
// EVERY namespace. ok is false for any name that is not a built-in (a custom
// role, whose selectors are stored per enterprise and resolved from storage by
// the caller instead).
//
// The built-ins carry no rows, so their selector sets are code constants:
// root/admin reach every agent AND every dataset (they hold the whole catalog,
// including both access:manage permissions, so a stored grant would be
// redundant), and member reaches NONE in either namespace.
//
// The empty member grant is the whole point of the selector layer — an
// invitation grants admin or member only, so someone who just accepted an invite
// holds agent.memory:read and datastore.data:read yet can reach no agent and no
// dataset until a custom role carrying selectors is assigned to them. That is
// what lets the member bundle carry the datastore permissions (see
// memberPermissions) without widening anyone's reach.
func ExpandSelectors(role string) (SelectorGrants, bool) {
	switch role {
	case RoleRoot, RoleAdmin:
		return BlanketGrants(), true
	case RoleMember:
		return SelectorGrants{}, true
	default:
		return SelectorGrants{}, false
	}
}

// DefaultAPIKeyScopes is the scope an API key receives when created without an
// explicit scope: the member data-plane set. It preserves pre-RBAC key behavior
// (a key was a member-equivalent service principal).
func DefaultAPIKeyScopes() PermissionSet {
	return NewSet(memberPermissions...)
}

// PermissionSetFromStrings builds a PermissionSet from raw permission strings
// (a custom role's stored grants or an API key's scopes). Unknown/malformed
// entries are dropped — storage already validated them, and dropping is
// fail-safe (a stale, no-longer-cataloged grant simply grants nothing). An
// empty input yields an empty set (NOT the default key scope; callers that want
// the default apply DefaultAPIKeyScopes explicitly).
func PermissionSetFromStrings(ss []string) PermissionSet {
	s := make(PermissionSet, len(ss))
	for _, str := range ss {
		p := Permission(str)
		if IsKnown(p) {
			s[p] = struct{}{}
		}
	}
	return s
}

// allPermissions returns a set of every catalog permission (root/admin reach).
func allPermissions() PermissionSet {
	s := make(PermissionSet, len(catalog))
	for p := range catalog {
		s[p] = struct{}{}
	}
	return s
}
