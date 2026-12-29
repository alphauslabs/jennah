package authz

import (
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
)

// methodPermissions maps a full gRPC method name to the single catalog
// permission a caller must hold to invoke it. It is the sole source of truth for
// per-method authorization: the authorization interceptor consults it, and a
// coverage test asserts every served method is either here or on the
// no-permission allowlist so a newly added RPC fails closed (denied) rather than
// shipping ungated.
//
// Methods with dynamic authorization are NOT here — they live on the
// no-permission allowlist and enforce their own rule in the handler. Among them
// (the approval reads and decisions are described at their entries below):
// RemoveMember, whose self-removal path is permitted without members:manage;
// TransferRoot, which is authorized by identity (the caller must be the live root)
// and so cannot be a permission at all — root and admin are permission-identical,
// so any permission expressing ownership would either be held by every admin or
// would break admin's "every permission" guarantee; and
// BindMarketplaceRegistration, which could be a permission and deliberately is
// not (see the allowlist below).
//
// The role-management RPCs (ListPermissions/CreateRole/…) are absent until the
// jennah-api proto bump adds them to the SDK; their entries land with that work.
var methodPermissions = map[string]Permission{
	// AgentService (data plane).
	agentpb.AgentService_CreateAgent_FullMethodName: AgentAgentsCreate,
	agentpb.AgentService_GetAgent_FullMethodName:    AgentAgentsRead,
	agentpb.AgentService_ListAgents_FullMethodName:  AgentAgentsRead,
	agentpb.AgentService_DeleteAgent_FullMethodName: AgentAgentsDelete,

	// ScopeService (data plane): the same four operations over the general scope
	// surface, so they carry the SAME permissions. A permission per kind would be a
	// second authorization vocabulary for one set of operations; what varies by kind
	// is the selector namespace that grants reach, not the permission that gates the
	// verb.
	agentpb.ScopeService_CreateScope_FullMethodName: AgentAgentsCreate,
	agentpb.ScopeService_GetScope_FullMethodName:    AgentAgentsRead,
	agentpb.ScopeService_ListScopes_FullMethodName:  AgentAgentsRead,
	agentpb.ScopeService_DeleteScope_FullMethodName: AgentAgentsDelete,

	// MemoryService (data plane).
	agentpb.MemoryService_CommitMemory_FullMethodName:  AgentMemoryWrite,
	agentpb.MemoryService_QueryMemory_FullMethodName:   AgentMemoryRead,
	agentpb.MemoryService_InspectMemory_FullMethodName: AgentMemoryRead,
	agentpb.MemoryService_SupersedeEdge_FullMethodName: AgentMemoryWrite,
	// Supersession is a WRITE despite preserving history: it closes a window and
	// stores a new passage, and it changes what an ordinary search returns.
	agentpb.MemoryService_SupersedeChunk_FullMethodName: AgentMemoryWrite,
	// Memory formation (add-memory-cognition) is a memory write, and takes the
	// memory-write permission rather than one of its own.
	//
	// A separate `agent.memory:form` was considered and rejected. The argument for
	// it is real, since formation is the one memory operation whose marginal cost is
	// model tokens, so an admin might want to grant writing without granting
	// spending, but a permission is the wrong instrument for it: the spec meters
	// formation as its own entitlement dimension, which bounds the spend directly
	// and per enterprise, where a permission would only move who can incur it. And
	// splitting it would mean a role granted memory-write could not use the surface
	// the platform exists to offer, which is a packaging decision nobody has made.
	agentpb.MemoryService_FormMemory_FullMethodName: AgentMemoryWrite,
	// A submitted formation (add-remote-mcp) is the same write, accepted now and
	// run later, so it takes the same permission. Reading where one stands takes
	// memory-read, because a finished formation's receipt names what was stored.
	// Both name their scope in scope_id, so selector reach applies unchanged.
	agentpb.MemoryService_SubmitFormation_FullMethodName: AgentMemoryWrite,
	agentpb.MemoryService_GetFormation_FullMethodName:    AgentMemoryRead,

	// DatasetService (application datastore, control plane). Dataset lifecycle is
	// the datasets resource; note that holding these permissions reaches no
	// dataset on its own — a matching dataset selector is a separate, independent
	// check in the selector interceptor.
	datastorepb.DatasetService_CreateDataset_FullMethodName: DatastoreDatasetsCreate,
	datastorepb.DatasetService_GetDataset_FullMethodName:    DatastoreDatasetsRead,
	datastorepb.DatasetService_ListDatasets_FullMethodName:  DatastoreDatasetsRead,
	datastorepb.DatasetService_DeleteDataset_FullMethodName: DatastoreDatasetsDelete,

	// SchemaService (application datastore, control plane). DeclareTables is the
	// only RPC in the platform gated on a permission deliberately withheld from
	// the built-in member bundle: it issues Spanner DDL against a shared
	// data-plane database, so schema authority is always an explicit grant.
	datastorepb.SchemaService_DeclareTables_FullMethodName: DatastoreSchemaManage,
	datastorepb.SchemaService_GetSchema_FullMethodName:     DatastoreSchemaRead,

	// DataService (application datastore, data plane).
	datastorepb.DataService_CommitData_FullMethodName: DatastoreDataWrite,
	datastorepb.DataService_QueryData_FullMethodName:  DatastoreDataRead,

	// AuthService management RPCs (formerly gated by requireAdmin).
	authpb.AuthService_CreateApiKey_FullMethodName:     IAMApiKeysCreate,
	authpb.AuthService_ListApiKeys_FullMethodName:      IAMApiKeysRead,
	authpb.AuthService_RevokeApiKey_FullMethodName:     IAMApiKeysRevoke,
	authpb.AuthService_InviteMember_FullMethodName:     IAMMembersInvite,
	authpb.AuthService_ListInvitations_FullMethodName:  IAMMembersInvite,
	authpb.AuthService_RevokeInvitation_FullMethodName: IAMMembersInvite,
	authpb.AuthService_ChangeMemberRole_FullMethodName: IAMMembersManage,
	authpb.AuthService_ListMembers_FullMethodName:      IAMMembersRead,
	authpb.AuthService_UpdateEnterprise_FullMethodName: SettingsEnterpriseUpdate,

	// Enterprise verified email domains (add-domain-team-join): management-class
	// iam.members:manage, automatically refused for API keys.
	authpb.AuthService_AddEnterpriseDomain_FullMethodName:    IAMMembersManage,
	authpb.AuthService_VerifyEnterpriseDomain_FullMethodName: IAMMembersManage,
	authpb.AuthService_ListEnterpriseDomains_FullMethodName:  IAMMembersManage,
	authpb.AuthService_RemoveEnterpriseDomain_FullMethodName: IAMMembersManage,

	// Memory vocabulary (add-memory-ontology, re-homed by
	// fix-vocabulary-permissions). The two WRITES sit on agent.vocabulary:manage,
	// which is management-class and therefore on api-keys' exclusion list, so a
	// key-authenticated caller acting as an agent cannot declare or remove a
	// vocabulary at either level. That is the point rather than a side effect:
	// declaring a vocabulary changes how formation behaves for every scope it
	// resolves for, and an agent must not be able to retune the classification of
	// its own memory.
	//
	// The READ is deliberately the weaker agent.vocabulary:read. Learning what
	// classifies a scope's memory is not the same act as changing it.
	//
	// These were settings.enterprise:update/read until this change. The permission
	// was borrowed for being management-class already, but it named a resource it
	// does not govern: settings.enterprise:read gated this ONE method and nothing
	// else in the platform, and settings.enterprise:update could not be delegated
	// for vocabularies without also conferring authority over the enterprise's own
	// settings.
	//
	// NOTE that these methods being on MemoryService is load-bearing beyond
	// naming: aclmw's selector layer is keyed by SERVICE, so hosting them here is
	// what subjects a scope-level call to the caller's agent or subject reach. On
	// AuthService they carried a scope id that nothing checked.
	agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName: AgentVocabularyManage,
	agentpb.MemoryService_RemoveMemoryVocabulary_FullMethodName:  AgentVocabularyManage,
	agentpb.MemoryService_GetMemoryVocabulary_FullMethodName:     AgentVocabularyRead,

	// AuthService RBAC role management.
	authpb.AuthService_CreateRole_FullMethodName: IAMRolesManage,
	authpb.AuthService_UpdateRole_FullMethodName: IAMRolesManage,
	authpb.AuthService_DeleteRole_FullMethodName: IAMRolesManage,
	authpb.AuthService_ListRoles_FullMethodName:  IAMRolesRead,
	authpb.AuthService_GetRole_FullMethodName:    IAMRolesRead,

	// BillingService. Reading the plan is a normal gated read: the response
	// carries the tier, the owning source, the manage URL, and every bound
	// subscription with its provider identifiers, which an enterprise must be able
	// to withhold from a custom role or a scoped key. It stays on entitlemw's
	// inactive-caller exempt allowlist — a separate interceptor and a separate
	// list — so a blocked customer holding the permission still reaches the state
	// that explains how to recover.
	billingpb.BillingService_GetBillingState_FullMethodName: BillingPlanRead,

	// Formation token usage (add-formation-token-usage-cli). Its own permission
	// rather than plan:read, because member holds plan:read and a breakdown by
	// caller is every teammate's spend. A scope breakdown also needs blanket reach,
	// which the handler checks: the request deliberately carries no top-level
	// scope_id, so aclmw has nothing to act on. NOT on the inactive-caller exempt
	// allowlist: usage history is not part of recovering access.
	billingpb.BillingService_GetFormationTokenUsage_FullMethodName: BillingUsageRead,

	// ApprovalService, requesting side. The three READS (Get, List, Wait) are not
	// here: they are dynamic-authorization entries on the no-permission list below,
	// because a listed approver may read what was addressed to them without
	// approval.requests:read.
	//
	// ResendApprovalNotification is gated on CREATE rather than a read permission:
	// it sends mail, so it is a create-class act however much it looks like a
	// retry.
	approvalpb.ApprovalService_CreateApproval_FullMethodName:             ApprovalRequestsCreate,
	approvalpb.ApprovalService_CancelApproval_FullMethodName:             ApprovalRequestsCancel,
	approvalpb.ApprovalService_ResendApprovalNotification_FullMethodName: ApprovalRequestsCreate,

	// Approver allowlist. manage is management-class, so it can never appear in an
	// API key's scope — a key is refused from editing the allowlist by the scope
	// system itself, before the handler's own refusal.
	approvalpb.ApprovalService_ListApprovers_FullMethodName:  ApprovalApproversRead,
	approvalpb.ApprovalService_AddApprover_FullMethodName:    ApprovalApproversManage,
	approvalpb.ApprovalService_RemoveApprover_FullMethodName: ApprovalApproversManage,

	// GatewayService: LLM and MCP governance policies, budgets, and audit events.
	// Upsert and Delete methods require management-class permissions, which are
	// refused unconditionally for API-key callers.
	gatewaypb.GatewayService_GetGatewayStatus_FullMethodName:      GatewayPoliciesRead,
	gatewaypb.GatewayService_ListGatewayPolicies_FullMethodName:   GatewayPoliciesRead,
	gatewaypb.GatewayService_UpsertGatewayPolicy_FullMethodName:   GatewayPoliciesManage,
	gatewaypb.GatewayService_DeleteGatewayPolicy_FullMethodName:   GatewayPoliciesManage,
	gatewaypb.GatewayService_ListGatewayBudgets_FullMethodName:    GatewayBudgetsRead,
	gatewaypb.GatewayService_UpsertGatewayBudget_FullMethodName:   GatewayBudgetsManage,
	gatewaypb.GatewayService_DeleteGatewayBudget_FullMethodName:   GatewayBudgetsManage,
	gatewaypb.GatewayService_ListGatewayPrices_FullMethodName:     GatewayBudgetsRead,
	gatewaypb.GatewayService_ResolveGatewayPrice_FullMethodName:   GatewayBudgetsRead,
	gatewaypb.GatewayService_SetGatewayPrice_FullMethodName:       GatewayBudgetsManage,
	gatewaypb.GatewayService_DeleteGatewayPrice_FullMethodName:    GatewayBudgetsManage,
	gatewaypb.GatewayService_ListGatewayEvents_FullMethodName:     GatewayEventsRead,
	gatewaypb.GatewayService_GetGatewayUsage_FullMethodName:       GatewayEventsRead,
	gatewaypb.GatewayService_GetGatewayUsageSeries_FullMethodName: GatewayEventsRead,
	gatewaypb.GatewayService_CreateGatewayToken_FullMethodName:    GatewayPoliciesManage,
	gatewaypb.GatewayService_ListGatewayTokens_FullMethodName:     GatewayPoliciesRead,
	gatewaypb.GatewayService_RevokeGatewayToken_FullMethodName:    GatewayPoliciesManage,
}

// noPermissionMethods are authenticated methods that require NO catalog
// permission. Three kinds live here:
//   - session/self-service RPCs any member may call (WhoAmI, Logout,
//     AcceptInvitation);
//   - the pre-login and discovery RPCs that authmw already exempts from auth
//     (they reach the interceptor with no injected identity and pass through,
//     but are listed for the coverage guard's completeness);
//   - dynamic-authorization RPCs whose rule can't be a single static permission
//     (RemoveMember: self-removal is allowed without members:manage; TransferRoot:
//     the caller must be the enterprise's live root), which enforce their own
//     check in the handler.
//
// A method here still requires a valid token for everything except the
// authmw-exempt discovery/login RPCs — authmw, not this list, decides what is
// callable unauthenticated.
var noPermissionMethods = map[string]bool{
	authpb.AuthService_WhoAmI_FullMethodName:                  true,
	authpb.AuthService_Logout_FullMethodName:                  true,
	authpb.AuthService_AcceptInvitation_FullMethodName:        true,
	authpb.AuthService_ListJoinableEnterprises_FullMethodName: true, // human-only; handler refuses delegated credentials
	authpb.AuthService_JoinEnterpriseByDomain_FullMethodName:  true, // human-only; handler refuses delegated credentials
	authpb.AuthService_RemoveMember_FullMethodName:            true, // dynamic: handler decides
	authpb.AuthService_TransferRoot_FullMethodName:            true, // dynamic: caller must be the live root; no permission confers this
	authpb.AuthService_ListPermissions_FullMethodName:         true, // catalog is non-sensitive; any member may read it

	// authmw-exempt (no identity injected; pass through). Listed for coverage.
	authpb.AuthService_StartLogin_FullMethodName:               true,
	authpb.AuthService_CompleteLogin_FullMethodName:            true,
	authpb.AuthService_ExchangeCode_FullMethodName:             true,
	authpb.AuthService_StartDeviceLogin_FullMethodName:         true,
	authpb.AuthService_PollDeviceLogin_FullMethodName:          true,
	authpb.AuthService_RefreshToken_FullMethodName:             true,
	authpb.AuthService_RipplePasswordLogin_FullMethodName:      true,
	authpb.AuthService_RequestRippleEmailCode_FullMethodName:   true,
	authpb.OAuthService_RegisterOAuthClient_FullMethodName:     true,
	authpb.OAuthService_StartOAuthAuthorization_FullMethodName: true,
	authpb.OAuthService_ExchangeOAuthToken_FullMethodName:      true,
	authpb.OAuthService_RevokeOAuthToken_FullMethodName:        true,
	// Human-only OAuth consent and grant management; handlers refuse delegated callers.
	authpb.OAuthService_DescribeOAuthRequest_FullMethodName:   true,
	authpb.OAuthService_ApproveOAuthRequest_FullMethodName:    true,
	authpb.OAuthService_DenyOAuthRequest_FullMethodName:       true,
	authpb.OAuthService_ListOAuthGrants_FullMethodName:        true,
	authpb.OAuthService_RevokeOAuthGrant_FullMethodName:       true,
	platformpb.PlatformService_ListLocations_FullMethodName:   true,
	platformpb.PlatformService_GetCapabilities_FullMethodName: true,

	// Billing. GetBillingState is gated above; these two are not, for different
	// reasons:
	//
	//   - BindMarketplaceRegistration is NOT DELEGABLE. Unlike TransferRoot, it
	//     could be expressed as a permission — and deliberately is not. Attaching a
	//     paid agreement is an ownership act, so it is authorized by the caller's
	//     live Memberships role (root/admin, enforced in internal/billing) and no
	//     catalog permission confers it; there is no billing.plan:manage, so no
	//     custom role can be granted the ability to commit the enterprise to a
	//     contract. See the rbac spec, "Subscription binding is authorized by role
	//     identity, not a permission".
	//
	//     Being authorized by a live ROLE is exactly why the handler must also refuse
	//     API keys, and does. The role lookup is keyed on a user id, and a key's
	//     identity carries the id of the user who CREATED it — so an unrefused key
	//     would clear the admin check by presenting its creator's role. Nothing in
	//     this file can catch that: a method listed here is one no permission gates,
	//     so its authorization is only ever as good as its handler.
	//   - ResolveMarketplaceRegistration is authmw-exempt (the caller is AWS, so no
	//     identity is injected and this interceptor passes it through). Listed for
	//     the coverage guard, exactly like the pre-login RPCs above.
	billingpb.BillingService_BindMarketplaceRegistration_FullMethodName:    true,
	billingpb.BillingService_ResolveMarketplaceRegistration_FullMethodName: true,
	// SetFormationOverageCap is NOT DELEGABLE, on bind's reasoning: raising the
	// overage multiple commits the enterprise to more spend. Authorized by the live
	// root/admin role in internal/billing, and its handler refuses API keys.
	billingpb.BillingService_SetFormationOverageCap_FullMethodName: true,
	// The enterprise's own formation model (add-byo-formation-model, design D11)
	// is NOT DELEGABLE, on the overage cap's reasoning: choosing which model reads
	// every conversation the enterprise forms, and which account it calls into, is
	// an ownership act. All four are authorized by the live root/admin role in the
	// handler, which refuses API keys; Get is included because the setup values it
	// returns are what grant the platform access to the enterprise's account.
	agentpb.MemoryService_PrepareFormationModel_FullMethodName: true,
	agentpb.MemoryService_SetFormationModel_FullMethodName:     true,
	agentpb.MemoryService_GetFormationModel_FullMethodName:     true,
	agentpb.MemoryService_RemoveFormationModel_FullMethodName:  true,
	agentpb.MemoryService_CheckFormationModel_FullMethodName:   true,

	// Approvals, deciding side. DYNAMIC AUTHORIZATION, and unlike
	// BindMarketplaceRegistration these could not be permissions even in principle.
	//
	// Authority to decide is capability-based: a valid unspent emailed token, or
	// being a listed approver on that specific approval. Neither is expressible as
	// a catalog grant, and expressing it as one would be actively wrong — a
	// permission that let an administrator answer a question addressed to somebody
	// else defeats the entire point of asking a named human. Same shape as
	// TransferRoot's identity-based authority, for the same reason: the rule is
	// about WHO YOU ARE relative to one object, not what your role may do.
	//
	// Both are also authmw-exempt (the caller may hold no jennah account at all),
	// so they arrive with no injected identity and pass through this interceptor.
	// Listed here for the coverage guard, which is what stops either from shipping
	// silently ungated.
	approvalpb.ApprovalService_DescribeApprovalByToken_FullMethodName: true,
	approvalpb.ApprovalService_SubmitApprovalDecision_FullMethodName:  true,

	// Approvals, reading side. DYNAMIC AUTHORIZATION: approval.requests:read OR
	// being a listed approver. Reading and listing what was addressed to you must
	// not need a grant (human-approvals spec, "A listed approver may read and
	// decide their own approval"), or a plain member could be emailed a request
	// and then be refused the console page that answers it. A static permission
	// cannot express "or you are on this object", so the handlers enforce it:
	// without the permission, Get and Wait admit only a listed approver, List
	// narrows to the caller's queue, and an API key is refused (its identity
	// carries its creator's user id, so the approver path would lend it the
	// creator's queue).
	approvalpb.ApprovalService_GetApproval_FullMethodName:   true,
	approvalpb.ApprovalService_ListApprovals_FullMethodName: true,
	approvalpb.ApprovalService_WaitApproval_FullMethodName:  true,
}

// RequiredPermission returns the permission a method requires and whether the
// method is registry-gated. A false ok means the method is not in the registry;
// the caller (the interceptor) then denies it unless it is on the no-permission
// allowlist — fail-closed.
func RequiredPermission(fullMethod string) (Permission, bool) {
	p, ok := methodPermissions[fullMethod]
	return p, ok
}

// RequiresNoPermission reports whether fullMethod is on the no-permission
// allowlist (session/self-service, authmw-exempt, or dynamic-authorization).
func RequiresNoPermission(fullMethod string) bool {
	return noPermissionMethods[fullMethod]
}
