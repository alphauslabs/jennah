// Package authz is the RBAC vocabulary and policy for jennah: the fixed
// permission catalog (three-part "group.resource:action" grants), the built-in
// role→permission bundles, the method→permission registry that says which
// permission each gRPC method requires, and the PermissionSet type used for
// membership and subset (anti-escalation) checks.
//
// It is deliberately low-level and pure: the catalog and built-in expansions
// need no database, so any instance can consult them without I/O. Custom roles
// (persisted per enterprise) and the request-time resolver live in authstore
// and authorizemw respectively; this package only defines the grammar and the
// static policy they build on. Nothing outside the catalog is grantable.
package authz

import (
	"context"
	"sort"
	"strings"
)

// Permission is a single authorization grant, identified by a three-part
// "group.resource:action" string. group is the top-level domain namespace,
// resource is the object type within it, and action is the operation. Only the
// values in the catalog below are valid; wildcards are not a grant form (v1).
type Permission string

// The permission catalog. These constants are the ONLY valid permissions; a
// stored grant (a custom role's set or an API key's scope) must enumerate
// concrete values from this list — wildcards are rejected at storage.
const (
	// agent group: the data plane.
	AgentAgentsCreate Permission = "agent.agents:create"
	AgentAgentsRead   Permission = "agent.agents:read"
	AgentAgentsDelete Permission = "agent.agents:delete"
	AgentMemoryRead   Permission = "agent.memory:read"
	AgentMemoryWrite  Permission = "agent.memory:write"
	// agent.access governs the SELECTOR layer (see selector.go), not memory
	// itself: read shows which agents a role or key may reach, manage sets it.
	// Neither confers access to any agent's memory on its own.
	AgentAccessRead   Permission = "agent.access:read"
	AgentAccessManage Permission = "agent.access:manage"
	// agent.subjects governs the SUBJECT selector namespace (add-memory-scopes),
	// exactly as agent.access governs the agent one. It is a separate pair rather
	// than a reuse of agent.access because the two namespaces are independent by
	// design: an administrator delegated reach over a fleet of agent workspaces
	// must not thereby gain reach over the enterprise's per-person memory, which is
	// the more sensitive of the two and the one an erasure obligation attaches to.
	SubjectAccessRead   Permission = "agent.subjects:read"
	SubjectAccessManage Permission = "agent.subjects:manage"
	// agent.vocabulary governs the memory VOCABULARY (add-memory-ontology): the
	// entity classes and relation types formation classifies against. It lives in
	// the agent group because that is where the memory it classifies lives, and it
	// is a separate pair from agent.memory for the reason agent.subjects is separate
	// from agent.access: authority over what memory SAYS and authority over how it
	// is TYPED are delegated to different people. Holding agent.memory:write confers
	// nothing here, and holding vocabulary:manage reaches no scope's memory.
	//
	// It replaced settings.enterprise:* (fix-vocabulary-permissions), which named a
	// resource this does not govern and could not be delegated without also
	// conferring authority over the enterprise's own settings.
	AgentVocabularyRead   Permission = "agent.vocabulary:read"
	AgentVocabularyManage Permission = "agent.vocabulary:manage"

	// datastore group: tenant application data (add-app-datastore). The second
	// data surface, peer to the agent group: datasets are the scoping unit,
	// schema is the tenant's declared tables, and data is the row transport.
	DatastoreDatasetsCreate Permission = "datastore.datasets:create"
	DatastoreDatasetsRead   Permission = "datastore.datasets:read"
	DatastoreDatasetsDelete Permission = "datastore.datasets:delete"
	DatastoreSchemaRead     Permission = "datastore.schema:read"
	DatastoreSchemaManage   Permission = "datastore.schema:manage"
	DatastoreDataRead       Permission = "datastore.data:read"
	DatastoreDataWrite      Permission = "datastore.data:write"
	// datastore.access governs the DATASET selector namespace (see selector.go),
	// exactly as agent.access governs the agent one: read shows which datasets a
	// role or key may reach, manage sets it. Neither confers access to any
	// dataset's data on its own, and the two access permissions are INDEPENDENT —
	// holding one confers no authority in the other namespace — so agent reach and
	// dataset reach can be delegated to different administrators.
	DatastoreAccessRead   Permission = "datastore.access:read"
	DatastoreAccessManage Permission = "datastore.access:manage"

	// iam group: identity & access.
	IAMApiKeysCreate Permission = "iam.apikeys:create"
	IAMApiKeysRead   Permission = "iam.apikeys:read"
	IAMApiKeysRevoke Permission = "iam.apikeys:revoke"
	IAMMembersRead   Permission = "iam.members:read"
	IAMMembersInvite Permission = "iam.members:invite"
	IAMMembersManage Permission = "iam.members:manage"
	IAMRolesRead     Permission = "iam.roles:read"
	IAMRolesManage   Permission = "iam.roles:manage"

	// settings group: organization configuration.
	SettingsEnterpriseRead   Permission = "settings.enterprise:read"
	SettingsEnterpriseUpdate Permission = "settings.enterprise:update"

	// billing group: commercial state. Read-only by design — the group carries no
	// write action because changing an enterprise's commercial state is not
	// authorized by a catalog permission at all. Binding a subscription is an
	// ownership act gated on the caller's live Memberships role (see registry.go
	// and the rbac spec, "Subscription binding is authorized by role identity, not
	// a permission"), so a billing.plan:manage would name a delegation the system
	// refuses to perform. Every permission in the group is a read.
	BillingPlanRead Permission = "billing.plan:read"
	// usage:read reads the enterprise's recorded formation token usage
	// (add-formation-token-usage-cli). Separate from plan:read, and deliberately
	// NOT in the member bundle (see roles.go), because a breakdown by caller names
	// every member and key of the enterprise alongside what each spent.
	BillingUsageRead Permission = "billing.usage:read"

	// approval group: putting a decision to a human (add-human-approvals).
	//
	// approval.requests is the REQUESTING side, and it is data-plane class because
	// the normal caller is an agent: a service principal raises a request and may
	// withdraw its own. approval.approvers governs who the enterprise's agents may
	// email at all.
	//
	// THE GROUP CONTAINS NO DECIDE ACTION, and that absence is the design rather
	// than an omission. Authority to decide is CAPABILITY-based — holding the
	// emailed token, or being listed on the approval — so it is not something a
	// role can be granted. A hypothetical approval.requests:decide would let an
	// administrator grant themselves the ability to answer a question addressed to
	// somebody else, which is precisely the property the feature exists to prevent.
	// The decision methods therefore ride the no-permission allowlist as
	// dynamic-authorization entries, exactly as root transfer does.
	ApprovalRequestsCreate  Permission = "approval.requests:create"
	ApprovalRequestsRead    Permission = "approval.requests:read"
	ApprovalRequestsCancel  Permission = "approval.requests:cancel"
	ApprovalApproversRead   Permission = "approval.approvers:read"
	ApprovalApproversManage Permission = "approval.approvers:manage"

	// gateway group: LLM and MCP governance via agentgateway ext_authz and OTLP.
	// Manage permissions are management-class so API keys can never modify
	// policies or budgets.
	GatewayPoliciesRead   Permission = "gateway.policies:read"
	GatewayPoliciesManage Permission = "gateway.policies:manage"
	GatewayBudgetsRead    Permission = "gateway.budgets:read"
	GatewayBudgetsManage  Permission = "gateway.budgets:manage"
	GatewayEventsRead     Permission = "gateway.events:read"
)

// catalog maps each valid permission to whether it is management-class.
// Management-class permissions gate administrative operations and may never
// appear in an API key's scope; the classification is a per-permission property
// (NOT derived from the group prefix — e.g. iam.members:read is data-plane).
var catalog = map[Permission]bool{
	AgentAgentsCreate: false,
	AgentAgentsRead:   false,
	AgentAgentsDelete: false,
	AgentMemoryRead:   false,
	AgentMemoryWrite:  false,
	AgentAccessRead:   false,
	// access:manage is management-class even though it lives in the agent group:
	// it is the authority to widen who may reach which agent. Being
	// management-class also keeps it out of every API-key scope, which is what
	// guarantees a key never qualifies for the selector-check exemption.
	AgentAccessManage: true,
	SubjectAccessRead: false,
	// subjects:manage is management-class for the same reason the other two
	// access:manage permissions are: it is the authority to widen who may reach
	// which subject, so it must never appear in an API key's scope. A key can
	// therefore never widen anyone's subject reach, including its own successor's.
	SubjectAccessManage: true,
	AgentVocabularyRead: false,
	// vocabulary:manage is management-class for the reason the access:manage
	// permissions are, not because of the group it lives in: declaring a vocabulary
	// changes how formation classifies for every scope the declaration resolves
	// for, so an agent must never be able to retune the classification of its own
	// memory. Being management-class is the mechanism that keeps it out of every
	// API key's scope.
	//
	// The READ stays data-plane. Learning what classifies a scope's memory is not
	// the act of changing it, and a machine principal may legitimately need to know
	// the classes it will be queried against.
	AgentVocabularyManage:   true,
	DatastoreDatasetsCreate: false,
	DatastoreDatasetsRead:   false,
	DatastoreDatasetsDelete: false,
	DatastoreSchemaRead:     false,
	// schema:manage is DATA-PLANE class even though it makes the control plane
	// issue Spanner DDL: the DDL is confined to the caller's own dataset and
	// bounded by that dataset's entitlement ceilings, and declaring tables is a
	// routine application-build operation a machine principal must be able to
	// perform — management-class would bar it from every API key's scope and make
	// the whole surface human-only. It is kept OUT of the member bundle instead
	// (see roles.go), so schema authority is always a deliberate grant.
	DatastoreSchemaManage: false,
	DatastoreDataRead:     false,
	DatastoreDataWrite:    false,
	DatastoreAccessRead:   false,
	// access:manage is management-class for the same reason AgentAccessManage is:
	// it is the authority to widen who may reach which dataset, so it must never
	// appear in an API key's scope — a key can never widen anyone's dataset reach,
	// including its own successor's.
	DatastoreAccessManage: true,
	IAMApiKeysCreate:      true,
	// apikeys:read is data-plane: listing key metadata (never the secret) is
	// available to any member, matching pre-RBAC behavior, so member holds it and
	// a default-scoped key may carry it.
	IAMApiKeysRead:           false,
	IAMApiKeysRevoke:         true,
	IAMMembersRead:           false,
	IAMMembersInvite:         true,
	IAMMembersManage:         true,
	IAMRolesRead:             false,
	IAMRolesManage:           true,
	SettingsEnterpriseRead:   false,
	SettingsEnterpriseUpdate: true,
	// plan:read is data-plane: it is a read, and an API key must be able to carry
	// it — management-class would bar it from every key's scope, which is the
	// wrong outcome for a credential reporting on the enterprise it belongs to.
	// Same reasoning as iam.apikeys:read.
	BillingPlanRead: false,
	// usage:read is data-plane for the same reason: a reporting job reading its own
	// enterprise's spend is a machine principal's ordinary job, and management-class
	// would bar every key from it. Being outside the member bundle is what makes it
	// a deliberate grant, not the class.
	BillingUsageRead: false,

	// The requesting side is data-plane: an agent is the normal caller, so a key
	// must be able to carry these or the whole feature is human-only. None of them
	// is in the member bundle (see roles.go), so raising an approval — and thereby
	// causing the platform to send mail — is always a deliberate grant.
	ApprovalRequestsCreate: false,
	ApprovalRequestsRead:   false,
	ApprovalRequestsCancel: false,
	ApprovalApproversRead:  false,
	// approvers:manage is MANAGEMENT-CLASS, which is what keeps it out of every
	// API key's scope. That is the whole anti-abuse mechanism: an agent must never
	// be able to widen the set of people the platform will email on its behalf, or
	// a compromised or careless agent turns the platform into an unbranded phishing
	// and spam channel. Only a human administrator adds an address.
	ApprovalApproversManage: true,

	// Gateway governance reads are data-plane so custom roles or reporting keys
	// may inspect policies, budgets, and audit events when explicitly granted.
	// Manage permissions are management-class so a compromised API key can never
	// weaken its own gateway guardrails or raise its own budget caps.
	GatewayPoliciesRead:   false,
	GatewayPoliciesManage: true,
	GatewayBudgetsRead:    false,
	GatewayBudgetsManage:  true,
	GatewayEventsRead:     false,
}

// Parse splits p into its group, resource, and action and reports whether it is
// a well-formed three-part "group.resource:action" string (each token matching
// [a-z][a-z0-9_-]*, exactly one '.' before exactly one ':'). It does NOT check
// catalog membership — use IsKnown for that. A wildcard or a two-part string
// with no group prefix fails to parse.
func Parse(p Permission) (group, resource, action string, ok bool) {
	s := string(p)
	left, action, found := strings.Cut(s, ":")
	if !found || strings.Contains(action, ":") {
		return "", "", "", false
	}
	group, resource, found = strings.Cut(left, ".")
	if !found || strings.Contains(resource, ".") {
		return "", "", "", false
	}
	if !isToken(group) || !isToken(resource) || !isToken(action) {
		return "", "", "", false
	}
	return group, resource, action, true
}

// isToken reports whether s matches [a-z][a-z0-9_-]* (a group/resource/action
// token). This rejects wildcards ('*'), empty tokens, and uppercase.
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case i > 0 && (c >= '0' && c <= '9' || c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// IsKnown reports whether p is a concrete permission in the catalog. It returns
// false for a malformed string and for a wildcard, so it doubles as the
// validator for stored grants (explicit-enumeration-only in v1).
func IsKnown(p Permission) bool {
	_, ok := catalog[p]
	return ok
}

// IsManagement reports whether p is a management-class permission. It returns
// false for any permission not in the catalog.
func IsManagement(p Permission) bool {
	return catalog[p]
}

// Catalog returns every permission, sorted, for discovery (e.g. ListPermissions).
func Catalog() []Permission {
	out := make([]Permission, 0, len(catalog))
	for p := range catalog {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// PermissionSet is a set of permissions — a caller's effective permissions, a
// role's grants, or an API key's scope.
type PermissionSet map[Permission]struct{}

// NewSet builds a PermissionSet from perms.
func NewSet(perms ...Permission) PermissionSet {
	s := make(PermissionSet, len(perms))
	for _, p := range perms {
		s[p] = struct{}{}
	}
	return s
}

// Has reports whether p is in the set.
func (s PermissionSet) Has(p Permission) bool {
	_, ok := s[p]
	return ok
}

// Add inserts p into the set.
func (s PermissionSet) Add(p Permission) { s[p] = struct{}{} }

// IsSubsetOf reports whether every permission in s is also in other. The empty
// set is a subset of anything. This is the core anti-escalation check: a
// requested grant must be a subset of the grantor's own effective permissions.
func (s PermissionSet) IsSubsetOf(other PermissionSet) bool {
	for p := range s {
		if !other.Has(p) {
			return false
		}
	}
	return true
}

// Intersect returns a new PermissionSet containing only permissions present in
// both s and other.
func (s PermissionSet) Intersect(other PermissionSet) PermissionSet {
	out := make(PermissionSet)
	for p := range s {
		if other.Has(p) {
			out.Add(p)
		}
	}
	return out
}

// Except returns the permissions in s that are NOT in other, sorted. It names
// exactly what an anti-escalation check rejected (for the error message).
func (s PermissionSet) Except(other PermissionSet) []Permission {
	var out []Permission
	for p := range s {
		if !other.Has(p) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Slice returns the set's permissions, sorted.
func (s PermissionSet) Slice() []Permission {
	out := make([]Permission, 0, len(s))
	for p := range s {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ctxKey is unexported so only this package can set or read the attached set.
type ctxKey struct{}

// WithPermissions returns a copy of ctx carrying the caller's resolved effective
// permissions, so a handler that needs a finer check (e.g. RemoveMember's
// self-vs-other rule, or assignment anti-escalation) can read them back with
// FromContext instead of re-resolving.
func WithPermissions(ctx context.Context, s PermissionSet) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

// FromContext returns the effective permissions attached by the authorization
// interceptor. ok is false when none were attached (an unauthenticated call).
func FromContext(ctx context.Context) (s PermissionSet, ok bool) {
	s, ok = ctx.Value(ctxKey{}).(PermissionSet)
	return s, ok && s != nil
}
