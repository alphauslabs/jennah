package wiresmoke

import (
	"net/url"
)

// The collection routes. A case names one of these rather than a literal, so a
// route that moves moves in one place.
const (
	AgentsPath       = "/v1/agents"
	ScopesPath       = "/v1/scopes"
	DatasetsPath     = "/v1/datasets"
	ApiKeysPath      = "/v1/apikeys"
	LocationsPath    = "/v1/locations"
	CapabilitiesPath = "/v1/capabilities"
)

// AgentPath is the REST route for a single agent workspace.
func AgentPath(id string) string { return AgentsPath + "/" + url.PathEscape(id) }

// MemoryPath is the REST route for a memory verb (commit/query) on an agent. The
// verb is a custom method, joined with ':' (e.g. /v1/agents/{id}/memory:query).
func MemoryPath(id, verb string) string { return AgentPath(id) + "/memory:" + verb }

// FormationsPath is the collection of an agent's submitted formations
// (add-remote-mcp), and FormationPath one of them.
func FormationsPath(id string) string { return AgentPath(id) + "/formations" }
func FormationPath(id, formationID string) string {
	return FormationsPath(id) + "/" + url.PathEscape(formationID)
}

// ChunkSupersedePath is the supersede verb on an agent's vector chunks.
func ChunkSupersedePath(id string) string { return AgentPath(id) + "/vectors/chunks:supersede" }

// EdgeSupersedePath is the supersede verb on an agent's graph edges.
func EdgeSupersedePath(id string) string { return AgentPath(id) + "/graph/edges:supersede" }

// ScopePath is the REST route for a single memory scope of either kind.
func ScopePath(id string) string { return ScopesPath + "/" + url.PathEscape(id) }

// ScopeMemoryPath is a memory verb on the general scope route. It is the same RPC
// the agent form reaches, bound to a second path, so a subject scope has a URL
// that does not call it an agent.
func ScopeMemoryPath(id, verb string) string { return ScopePath(id) + "/memory:" + verb }

// DatasetPath is the REST route for a single dataset.
func DatasetPath(id string) string { return DatasetsPath + "/" + url.PathEscape(id) }

// SchemaPath is a dataset's declared schema.
func SchemaPath(id string) string { return DatasetPath(id) + "/schema" }

// SchemaDeclarePath is the declare verb on a dataset's schema.
func SchemaDeclarePath(id string) string { return SchemaPath(id) + ":declare" }

// DataPath is a data verb (commit/query) on a dataset.
func DataPath(id, verb string) string { return DatasetPath(id) + "/data:" + verb }

// ApiKeyRevokePath is the revoke verb on a single API key.
func ApiKeyRevokePath(id string) string { return ApiKeysPath + "/" + url.PathEscape(id) + ":revoke" }

// The team routes.
const (
	WhoAmIPath      = "/v1/whoami"
	PermissionsPath = "/v1/permissions"
	MembersPath     = "/v1/members"
	RolesPath       = "/v1/roles"
	InvitationsPath = "/v1/invitations"
	EnterprisePath  = "/v1/org"
)

// FormationTokenUsagePath is the formation token usage read. Its request is
// carried entirely in query parameters.
const FormationTokenUsagePath = "/v1/billing/usage/formation-tokens"

// MemoryVocabularyPath addresses the ENTERPRISE-level vocabulary. The scope level
// is the same route with a scopeId query parameter, because an empty scope id
// means the enterprise level and an empty path segment would be a malformed URL.
//
// It is NOT under /v1/org, and deliberately so (fix-vocabulary-permissions). The
// enterprise resource holds itself and operations on it; a vocabulary is memory
// configuration with a per-scope form, and filing it there described who
// administers it rather than what it governs.
const MemoryVocabularyPath = "/v1/memory/vocabulary"

// ScopeVocabularyPath addresses one scope's vocabulary declaration.
func ScopeVocabularyPath(scopeID string) string {
	return MemoryVocabularyPath + "?scopeId=" + url.QueryEscape(scopeID)
}

// RolePath is the REST route for a single custom role.
func RolePath(id string) string { return RolesPath + "/" + url.PathEscape(id) }

// MemberPath is the REST route for a single member.
func MemberPath(userID string) string { return MembersPath + "/" + url.PathEscape(userID) }

// MemberRolePath is the set-role verb on a single member.
func MemberRolePath(userID string) string { return MemberPath(userID) + ":setRole" }

// InvitationRevokePath is the revoke verb on a single invitation.
func InvitationRevokePath(id string) string {
	return InvitationsPath + "/" + url.PathEscape(id) + ":revoke"
}

// InvitationAcceptPath is the accept verb, which names no invitation: the token in
// the body is what identifies it.
const InvitationAcceptPath = InvitationsPath + ":accept"

// TransferRootPath is the transfer verb on the enterprise.
const TransferRootPath = EnterprisePath + ":transferRoot"

// The agent gateway governance and OTLP/HTTP routes.
const (
	GatewayStatusPath      = "/v1/gateway/status"
	GatewayPoliciesPath    = "/v1/gateway/policies"
	GatewayBudgetsPath     = "/v1/gateway/budgets"
	GatewayPricesPath      = "/v1/gateway/prices"
	GatewayEventsPath      = "/v1/gateway/events"
	GatewayUsagePath       = "/v1/gateway/usage"
	GatewayUsageSeriesPath = "/v1/gateway/usage/series"
	GatewayTokensPath      = "/v1/gateway/tokens"

	OTLPTracesPath  = "/v1/traces"
	OTLPLogsPath    = "/v1/logs"
	OTLPMetricsPath = "/v1/metrics"
)

// GatewayPolicyPath is the REST route for a single gateway policy.
func GatewayPolicyPath(id string) string { return GatewayPoliciesPath + "/" + url.PathEscape(id) }

// GatewayBudgetPath is the REST route for a single gateway budget.
func GatewayBudgetPath(id string) string { return GatewayBudgetsPath + "/" + url.PathEscape(id) }

// GatewayTokenPath is the REST route for a single gateway token.
func GatewayTokenPath(id string) string { return GatewayTokensPath + "/" + url.PathEscape(id) }

// GatewayPriceResolvePath resolves the effective price for model.
func GatewayPriceResolvePath(model string) string {
	return GatewayPricesPath + ":resolve?model=" + url.QueryEscape(model)
}

// GatewayPriceDeletePath deletes an enterprise price override by pattern.
func GatewayPriceDeletePath(pattern string) string {
	return GatewayPricesPath + "?pattern=" + url.QueryEscape(pattern)
}
