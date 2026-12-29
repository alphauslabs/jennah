// Package entitlemw is the data-plane entitlements middleware: a unary
// interceptor, chained after authmw, that resolves the caller's entitlement
// State from the verified token (carried on authctx.Identity), injects it so
// every handler can read the caller's tier and limits, and applies the two
// entitlement gates in order — is the caller's tier usable at all, and does it
// grant the capability this method requires.
//
// It enforces ONLY the capability group. Parameter clamps live in handlers and
// counted ceilings in the control plane, because neither can be decided from the
// method name alone. See internal/entitlements for the group taxonomy.
package entitlemw

import (
	"context"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// exemptWhenInactive are full gRPC method names that remain callable whenever the
// caller's tier is unusable, mirroring authmw.unauthenticatedMethods. ONE
// allowlist serves both unusable lifecycle classes: a cancelled subscriber needs
// the self-identity call and the billing path for exactly the same reason an
// expired-trial user does, and two allowlists would drift apart.
//
// This is where the billing RPCs live, so an inactive user can still reach the
// calls that let them recover — without them, "fail all RPCs" would lock the user
// out of the only path back.
var exemptWhenInactive = map[string]bool{
	// WhoAmI stays callable when the tier is unusable: it is the read-only
	// self-identity call the console uses to detect the state (and the tier/trial
	// fields on its response) so it can render an upgrade prompt. Blocking it would
	// leave an inactive user unable to even learn why they are blocked.
	authpb.AuthService_WhoAmI_FullMethodName:                  true,
	authpb.AuthService_ListJoinableEnterprises_FullMethodName: true,
	authpb.AuthService_JoinEnterpriseByDomain_FullMethodName:  true,
	authpb.OAuthService_ListOAuthGrants_FullMethodName:        true,
	authpb.OAuthService_RevokeOAuthGrant_FullMethodName:       true,

	// Billing recovery. Reading the billing state tells a blocked caller which plan
	// they are on and who owns it; binding attaches the purchase that restores
	// access. Both must work while blocked, or a customer who just paid through AWS
	// Marketplace could not complete the very step that unblocks them — and a
	// cancelled subscriber could not resubscribe.
	//
	// The same allowlist governs both unusable lifecycle classes deliberately: a
	// caller on the terminal cancelled tier needs exactly the recovery surface an
	// expired-trial caller needs, and two allowlists would drift apart.
	//
	// ResolveMarketplaceRegistration is deliberately ABSENT: it is exempt from
	// authentication entirely (authmw's allowlist), so it never carries a caller
	// identity for this interceptor to evaluate and could not be reached by this
	// check either way.
	billingpb.BillingService_GetBillingState_FullMethodName:             true,
	billingpb.BillingService_BindMarketplaceRegistration_FullMethodName: true,

	// The approval DECISION surface, and the reasoning is worth stating because the
	// obvious answer is wrong. These two are already exempt from AUTHENTICATION
	// (authmw's allowlist), so they normally carry no identity for this interceptor
	// to evaluate and would pass through untouched — which makes listing them look
	// redundant, exactly as ResolveMarketplaceRegistration's absence above suggests.
	//
	// They are listed anyway, because unlike that method these CAN arrive
	// authenticated: an approver who is also a signed-in member decides through the
	// console with a live bearer token, and then this interceptor does see them.
	// Blocking that on an expired trial would strand an approval raised while the
	// trial was live — a human was asked a question, and the enterprise's billing
	// state lapsing afterwards must not make the question unanswerable. Fail-closed
	// expiry then resolves it as a denial nobody chose.
	//
	// Note what this does NOT exempt: creating an approval. An inactive enterprise
	// cannot raise new requests, only finish answering the ones it already raised.
	approvalpb.ApprovalService_DescribeApprovalByToken_FullMethodName: true,
	approvalpb.ApprovalService_SubmitApprovalDecision_FullMethodName:  true,
}

// Capability is a named boolean entitlement bound to an explicit set of gRPC
// methods. Grant reads the one Entitlements field the capability corresponds to,
// so the binding is compile-time checked rather than a string lookup, and Name is
// what the rejection reports to the caller.
type Capability struct {
	Name  string
	Grant func(entitlements.Entitlements) bool
}

// The capability catalog. A capability exists here only when something binds to
// it; see capabilityByMethod.
var capCustomRoles = Capability{
	Name:  "CustomRoles",
	Grant: func(e entitlements.Entitlements) bool { return e.CustomRoles },
}

// capDatasets gates creating and growing application datasets (add-free-tier).
// Every tier grants it except Free.
var capDatasets = Capability{
	Name:  "Datasets",
	Grant: func(e entitlements.Entitlements) bool { return e.Datasets },
}

// capByoFormationModel gates configuring the enterprise's own formation model
// (add-byo-formation-model, design D10). The paid tiers grant it; trial and Free
// do not.
var capByoFormationModel = Capability{
	Name:  "ByoFormationModel",
	Grant: func(e entitlements.Entitlements) bool { return e.ByoFormationModel },
}

// capGatewayGovernance gates configuring agent gateway governance
// (add-hybrid-gateway, design D4). The trial and the paid tiers grant it; Free
// does not (gateway-in-trial).
var capGatewayGovernance = Capability{
	Name:  "GatewayGovernance",
	Grant: func(e entitlements.Entitlements) bool { return e.GatewayGovernance },
}

// capDomainJoin gates registering and verifying enterprise email domains for
// explicit domain self-join (add-domain-team-join). Paid tiers only; listing
// and removing stay ungated so downgraded enterprises can clean up.
var capDomainJoin = Capability{
	Name:  "DomainJoin",
	Grant: func(e entitlements.Entitlements) bool { return e.DomainJoin },
}

// capabilityByMethod binds a full gRPC method name to the capability its caller's
// tier must grant. Binding is by explicit method name, not by service prefix:
// custom-role management shares AuthService with login and membership (the
// consolidated-auth-service decision), so prefix matching would gate login along
// with it. Completeness is restored by TestEveryRegisteredMethodIsClassified
// rather than by the matching rule — a new RPC fails that test until someone
// classifies it.
var capabilityByMethod = map[string]Capability{
	// The custom-role surface (jennah/services/roles.go). Every tier grants
	// CustomRoles today, so gating these changes who can call them not at all —
	// what it exercises is gating a *subset* of a shared service, which is the case
	// service-prefix matching could not have expressed. ListPermissions is included
	// because it exists to support authoring a custom role.
	authpb.AuthService_ListPermissions_FullMethodName: capCustomRoles,
	authpb.AuthService_CreateRole_FullMethodName:      capCustomRoles,
	authpb.AuthService_ListRoles_FullMethodName:       capCustomRoles,
	authpb.AuthService_GetRole_FullMethodName:         capCustomRoles,
	authpb.AuthService_UpdateRole_FullMethodName:      capCustomRoles,
	authpb.AuthService_DeleteRole_FullMethodName:      capCustomRoles,

	// The application datastore's CREATE-OR-GROW methods (add-free-tier, design
	// D6d). Free is the one tier without the datastore, so these three are withheld
	// from it; reading, querying, listing and deleting stay ungated (below), so an
	// enterprise that created datasets during its trial can still reach and remove
	// them on Free.
	datastorepb.DatasetService_CreateDataset_FullMethodName: capDatasets,
	datastorepb.SchemaService_DeclareTables_FullMethodName:  capDatasets,
	datastorepb.DataService_CommitData_FullMethodName:       capDatasets,

	// The enterprise's own formation model: preparing and setting one. Reading and
	// removing stay ungated (below), so an enterprise whose plan stops granting it
	// can still see its model and remove it, which is how it forms memory again.
	agentpb.MemoryService_PrepareFormationModel_FullMethodName: capByoFormationModel,
	agentpb.MemoryService_SetFormationModel_FullMethodName:     capByoFormationModel,

	// Gateway governance: writing policies, budgets, and prices, and creating
	// remote gateway tokens. Reading, deleting, and revoking stay ungated (below).
	gatewaypb.GatewayService_UpsertGatewayPolicy_FullMethodName: capGatewayGovernance,
	gatewaypb.GatewayService_UpsertGatewayBudget_FullMethodName: capGatewayGovernance,
	gatewaypb.GatewayService_SetGatewayPrice_FullMethodName:     capGatewayGovernance,
	gatewaypb.GatewayService_CreateGatewayToken_FullMethodName:  capGatewayGovernance,

	// Verified email domains (add-domain-team-join): adding and verifying require
	// the paid-only DomainJoin capability; listing and removing stay ungated below
	// so downgraded enterprises can inspect and clean up existing domains.
	authpb.AuthService_AddEnterpriseDomain_FullMethodName:    capDomainJoin,
	authpb.AuthService_VerifyEnterpriseDomain_FullMethodName: capDomainJoin,
}

// ungatedMethods are the methods that deliberately require no capability. It is
// an explicit list rather than "everything not in capabilityByMethod" so that a
// newly added RPC is unclassified — and therefore a test failure — instead of
// silently defaulting to ungated. Adding an RPC here is the deliberate act of
// declaring it available on every tier.
var ungatedMethods = map[string]bool{
	// Authentication and session lifecycle: available on every tier, and mostly
	// pre-authentication anyway (authmw's own allowlist).
	authpb.AuthService_WhoAmI_FullMethodName:                   true,
	authpb.AuthService_StartLogin_FullMethodName:               true,
	authpb.AuthService_CompleteLogin_FullMethodName:            true,
	authpb.AuthService_ExchangeCode_FullMethodName:             true,
	authpb.AuthService_StartDeviceLogin_FullMethodName:         true,
	authpb.AuthService_PollDeviceLogin_FullMethodName:          true,
	authpb.AuthService_RefreshToken_FullMethodName:             true,
	authpb.AuthService_Logout_FullMethodName:                   true,
	authpb.AuthService_RipplePasswordLogin_FullMethodName:      true,
	authpb.AuthService_RequestRippleEmailCode_FullMethodName:   true,
	authpb.OAuthService_RegisterOAuthClient_FullMethodName:     true,
	authpb.OAuthService_StartOAuthAuthorization_FullMethodName: true,
	authpb.OAuthService_DescribeOAuthRequest_FullMethodName:    true,
	authpb.OAuthService_ApproveOAuthRequest_FullMethodName:     true,
	authpb.OAuthService_DenyOAuthRequest_FullMethodName:        true,
	authpb.OAuthService_ExchangeOAuthToken_FullMethodName:      true,
	authpb.OAuthService_RevokeOAuthToken_FullMethodName:        true,
	authpb.OAuthService_ListOAuthGrants_FullMethodName:         true,
	authpb.OAuthService_RevokeOAuthGrant_FullMethodName:        true,

	// API keys: the credential every tier needs to use the platform
	// non-interactively. How MANY keys an enterprise may hold is a counted ceiling
	// checked in the handler, not a capability gate.
	authpb.AuthService_CreateApiKey_FullMethodName: true,
	authpb.AuthService_ListApiKeys_FullMethodName:  true,
	authpb.AuthService_RevokeApiKey_FullMethodName: true,

	// Membership and invitations: available on every tier. Seat count is a counted
	// ceiling, again not a capability.
	authpb.AuthService_InviteMember_FullMethodName:     true,
	authpb.AuthService_ListInvitations_FullMethodName:  true,
	authpb.AuthService_RevokeInvitation_FullMethodName: true,
	authpb.AuthService_AcceptInvitation_FullMethodName: true,
	authpb.AuthService_ListMembers_FullMethodName:      true,
	authpb.AuthService_ChangeMemberRole_FullMethodName: true,
	authpb.AuthService_RemoveMember_FullMethodName:     true,
	authpb.AuthService_UpdateEnterprise_FullMethodName: true,
	// Ownership transfer neither consumes a seat nor changes a tier — the member
	// count is identical before and after, only which membership is root moves.
	authpb.AuthService_TransferRoot_FullMethodName: true,

	// Domain join (add-domain-team-join): listing and removing existing domains
	// stay ungated for downgraded-tier cleanup. Discovery and self-join are also
	// ungated on the caller's own tier (and exempt when inactive) because
	// DomainJoin is enforced live against each target enterprise in authstore.
	authpb.AuthService_ListEnterpriseDomains_FullMethodName:   true,
	authpb.AuthService_RemoveEnterpriseDomain_FullMethodName:  true,
	authpb.AuthService_ListJoinableEnterprises_FullMethodName: true,
	authpb.AuthService_JoinEnterpriseByDomain_FullMethodName:  true,

	// Memory vocabulary (add-memory-ontology): ungated, for the same reason the
	// memory transport it steers is. Declaring a vocabulary does not unlock a
	// feature, it configures how formation classifies what it already extracts,
	// and a tier that could form memory but not say what the entities ARE would be
	// a strange product line to draw.
	//
	// There is also nothing here a ceiling would count. The vocabulary's own
	// bounds (class count, description length) are per-declaration limits enforced
	// at declaration time and are uniform across tiers, because their reason is
	// the extraction prompt's token budget rather than what a customer paid for.
	// Raising them for a higher tier would mean a longer prompt on every formation
	// for that tier, which is a cost, not a benefit.
	agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName: true,
	agentpb.MemoryService_RemoveMemoryVocabulary_FullMethodName:  true,
	agentpb.MemoryService_GetMemoryVocabulary_FullMethodName:     true,

	// Reading and removing the enterprise's own formation model (add-byo-formation-
	// model): ungated on purpose, so a downgraded enterprise is never stuck with a
	// model its formations are refused on and no way to remove it.
	agentpb.MemoryService_GetFormationModel_FullMethodName:    true,
	agentpb.MemoryService_RemoveFormationModel_FullMethodName: true,
	agentpb.MemoryService_CheckFormationModel_FullMethodName:  true,

	// Agent workspaces: every tier may manage agents. The agent count is a counted
	// ceiling; placement breadth is not gated (see the region-scope note in
	// internal/entitlements).
	platformpb.PlatformService_ListLocations_FullMethodName:   true,
	platformpb.PlatformService_GetCapabilities_FullMethodName: true,
	agentpb.AgentService_CreateAgent_FullMethodName:           true,
	agentpb.AgentService_GetAgent_FullMethodName:              true,
	agentpb.AgentService_ListAgents_FullMethodName:            true,
	agentpb.AgentService_DeleteAgent_FullMethodName:           true,

	// Memory scopes: the general form of the four RPCs above, ungated for the same
	// reason. A subject scope is a counted resource, not a capability: task 9.1
	// gives it its own ceiling dimension so it stops consuming the agent one.
	agentpb.ScopeService_CreateScope_FullMethodName: true,
	agentpb.ScopeService_GetScope_FullMethodName:    true,
	agentpb.ScopeService_ListScopes_FullMethodName:  true,
	agentpb.ScopeService_DeleteScope_FullMethodName: true,

	// The memory transport is the product: callable on every tier by design. Tiers
	// differ on how much a query returns (a parameter clamp), never on whether the
	// call is allowed.
	agentpb.MemoryService_CommitMemory_FullMethodName:   true,
	agentpb.MemoryService_QueryMemory_FullMethodName:    true,
	agentpb.MemoryService_InspectMemory_FullMethodName:  true,
	agentpb.MemoryService_SupersedeEdge_FullMethodName:  true,
	agentpb.MemoryService_SupersedeChunk_FullMethodName: true,

	// Memory formation (add-memory-cognition) is ungated HERE, and metered
	// elsewhere. It is the first data-plane operation whose marginal cost is model
	// inference rather than Spanner, so the obvious reading is that it should be a
	// capability a tier grants or withholds, but a boolean is the wrong shape for
	// it. What a tier needs to bound is HOW MUCH formation an enterprise does, which
	// is a counted ceiling in the control plane (see the formation dimension in
	// internal/entitlements), not whether the call exists. Gating it here as well
	// would give a refused caller two different refusals for one underlying limit,
	// and would take the surface away from a tier entirely rather than bounding it.
	agentpb.MemoryService_FormMemory_FullMethodName: true,
	// Submitted formations (add-remote-mcp): ungated for the same reason. The
	// formation ceiling is checked by the handler before a submission is accepted.
	agentpb.MemoryService_SubmitFormation_FullMethodName: true,
	agentpb.MemoryService_GetFormation_FullMethodName:    true,

	// Billing: never capability-gated. Gating the path by which a customer pays on
	// the tier they have not paid for yet would be circular, and reading your own
	// billing state is something every tier must be able to do — including the
	// terminal one.
	billingpb.BillingService_GetBillingState_FullMethodName:                true,
	billingpb.BillingService_BindMarketplaceRegistration_FullMethodName:    true,
	billingpb.BillingService_ResolveMarketplaceRegistration_FullMethodName: true,
	// The overage multiple is stored on every tier; whether it does anything is
	// decided at formation time (billability), not by gating the setting.
	billingpb.BillingService_SetFormationOverageCap_FullMethodName: true,
	// Reading your own token usage is available on every usable tier; tiers do not
	// differ on whether an enterprise may see what it spent.
	billingpb.BillingService_GetFormationTokenUsage_FullMethodName: true,

	// The application datastore's READ AND REMOVE methods stay ungated. On the paid
	// and trial tiers the datastore differs by how MUCH (counted ceilings, a result
	// clamp), and Free is the one tier withheld the datastore, through the
	// Datasets capability on the create-or-grow methods (capabilityByMethod). Those
	// below are what a Free enterprise keeps for datasets it made during its trial.
	//
	// DeclareTables is also the one datastore RPC withheld from the built-in member
	// role. That withholding is an AUTHORIZATION decision (who within an enterprise
	// may issue DDL), enforced by the permission registry, and it is independent of
	// the Datasets capability, which is a TIER decision. Conflating the two would mean
	// an enterprise could buy its way around its own RBAC.
	datastorepb.DatasetService_GetDataset_FullMethodName:    true,
	datastorepb.DatasetService_ListDatasets_FullMethodName:  true,
	datastorepb.DatasetService_DeleteDataset_FullMethodName: true,
	datastorepb.SchemaService_GetSchema_FullMethodName:      true,
	datastorepb.DataService_QueryData_FullMethodName:        true,

	// Human approvals (add-human-approvals): ungated, for the same reason the
	// memory and datastore transports are. Tiers differ on how MUCH — outstanding
	// approvals and monthly notifications are counted ceilings, and addressing a
	// NON-MEMBER is a boolean grant (ExternalApprovers) — never on whether a
	// customer may ask a human to approve something at all.
	//
	// The external-approver grant is deliberately NOT expressed as a capability on
	// CreateApproval, and that distinction matters: a capability gate would refuse
	// the whole method, including the ordinary case of asking your own colleague.
	// The grant applies to one INPUT to a creation, so it is enforced in the
	// handler alongside the addressing check, where the refusal can name the
	// address and the tier that would allow it.
	approvalpb.ApprovalService_CreateApproval_FullMethodName:             true,
	approvalpb.ApprovalService_GetApproval_FullMethodName:                true,
	approvalpb.ApprovalService_ListApprovals_FullMethodName:              true,
	approvalpb.ApprovalService_CancelApproval_FullMethodName:             true,
	approvalpb.ApprovalService_WaitApproval_FullMethodName:               true,
	approvalpb.ApprovalService_ResendApprovalNotification_FullMethodName: true,
	approvalpb.ApprovalService_DescribeApprovalByToken_FullMethodName:    true,
	approvalpb.ApprovalService_SubmitApprovalDecision_FullMethodName:     true,
	approvalpb.ApprovalService_ListApprovers_FullMethodName:              true,
	approvalpb.ApprovalService_AddApprover_FullMethodName:                true,
	approvalpb.ApprovalService_RemoveApprover_FullMethodName:             true,

	// Gateway governance reads, deletes, and revocation: ungated on purpose, so a
	// downgraded enterprise can still see its rules and remove them, and revoke a
	// gateway token. RBAC (gateway.* permissions) still applies.
	gatewaypb.GatewayService_GetGatewayStatus_FullMethodName:      true,
	gatewaypb.GatewayService_ListGatewayPolicies_FullMethodName:   true,
	gatewaypb.GatewayService_DeleteGatewayPolicy_FullMethodName:   true,
	gatewaypb.GatewayService_ListGatewayBudgets_FullMethodName:    true,
	gatewaypb.GatewayService_DeleteGatewayBudget_FullMethodName:   true,
	gatewaypb.GatewayService_ListGatewayPrices_FullMethodName:     true,
	gatewaypb.GatewayService_ResolveGatewayPrice_FullMethodName:   true,
	gatewaypb.GatewayService_DeleteGatewayPrice_FullMethodName:    true,
	gatewaypb.GatewayService_ListGatewayEvents_FullMethodName:     true,
	gatewaypb.GatewayService_GetGatewayUsage_FullMethodName:       true,
	gatewaypb.GatewayService_GetGatewayUsageSeries_FullMethodName: true,
	gatewaypb.GatewayService_ListGatewayTokens_FullMethodName:     true,
	gatewaypb.GatewayService_RevokeGatewayToken_FullMethodName:    true,
}

// Classification reports how a method is classified: the capability it requires
// (ok true) or, when ok is false, whether it is explicitly ungated. A method that
// is neither is unclassified — the condition the completeness test fails on.
func Classification(fullMethod string) (cap Capability, gated bool, classified bool) {
	if c, ok := capabilityByMethod[fullMethod]; ok {
		return c, true, true
	}
	return Capability{}, false, ungatedMethods[fullMethod]
}

// UnaryInterceptor resolves and enforces entitlement state. It runs after the
// auth interceptor: a request with no injected identity (an unauthenticated,
// allowlisted method such as login/refresh) passes through untouched. For an
// authenticated request it builds the caller State from the verified token claims
// (no DB lookup), resolves the tier's entitlements into it, injects it into the
// context, and applies two checks in order:
//
//  1. Is the tier usable? An inactive caller is rejected with FailedPrecondition
//     unless the method is on the inactive-caller exempt allowlist.
//  2. Does the tier grant the method's capability? A caller whose tier does not
//     is rejected with PermissionDenied.
//
// The order matters: an inactive caller is told the condition they must resolve
// first, rather than being sent to fix a capability gap that their expiry or
// cancellation would still block them on.
func UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		id, ok := authctx.From(ctx)
		if !ok {
			return handler(ctx, req)
		}
		// Resolve the tier's entitlements here, once, so handlers read their limits
		// off the state rather than consulting the catalog per read — one request
		// evaluates against one consistent set of grants.
		st, _ := entitlements.NewState(entitlements.Tier(id.Tier), id.TrialEndsAt)
		ctx = entitlements.With(ctx, &st)

		if !st.Active(time.Now()) && !exemptWhenInactive[info.FullMethod] {
			return nil, inactiveErr(st)
		}
		if cap, gated, _ := Classification(info.FullMethod); gated && !cap.Grant(st.Ent()) {
			return nil, entitlementRequiredErr(st, cap)
		}
		return handler(ctx, req)
	}
}

// inactiveErr builds the FailedPrecondition status for a caller whose tier is
// unusable, with a google.rpc.ErrorInfo detail the console keys on. The Reason
// comes from the tier's lifecycle class, so a former subscriber is told their
// subscription was cancelled rather than that their trial ended. If attaching the
// detail fails (it should not), it falls back to the bare status.
func inactiveErr(st entitlements.State) error {
	reason := st.InactiveReason()
	msg := "trial period has ended"
	if reason == entitlements.ReasonSubscriptionCancelled {
		msg = "the subscription for this enterprise has been cancelled"
	}
	base := status.New(codes.FailedPrecondition, msg)
	md := map[string]string{entitlements.MetadataTier: string(st.Tier)}
	if !st.TrialEndsAt.IsZero() {
		md[entitlements.MetadataTrialEndsAt] = st.TrialEndsAt.UTC().Format(time.RFC3339)
	}
	return withErrorInfo(base, reason, md)
}

// entitlementRequiredErr builds the PermissionDenied status for a caller whose
// tier does not grant the capability the invoked method requires, naming the
// required entitlement and the caller's tier so a client can render an accurate
// upgrade prompt rather than a generic denial.
func entitlementRequiredErr(st entitlements.State, cap Capability) error {
	msg := "your plan does not include " + cap.Name
	if plans := plansGranting(cap); len(plans) > 0 {
		msg += "; plans that include it: " + strings.Join(plans, ", ")
	}
	base := status.New(codes.PermissionDenied, msg)
	return withErrorInfo(base, entitlements.ReasonEntitlementRequired, map[string]string{
		entitlements.MetadataTier:        string(st.Tier),
		entitlements.MetadataEntitlement: cap.Name,
	})
}

// offeredTiers are the plans a refusal may point a caller at, in upgrade order.
// Cancelled is not one: nobody upgrades to it.
var offeredTiers = []entitlements.Tier{
	entitlements.TierTrial, entitlements.TierFree, entitlements.TierPro,
	entitlements.TierScale, entitlements.TierTeam, entitlements.TierEnterprise,
}

// plansGranting names the plans whose catalog entry grants cap, read from the
// catalog itself so a refusal cannot drift from what the plans actually include.
func plansGranting(cap Capability) []string {
	var out []string
	for _, t := range offeredTiers {
		if e, ok := entitlements.For(t); ok && cap.Grant(e) {
			out = append(out, string(t))
		}
	}
	return out
}

// withErrorInfo attaches the machine-readable ErrorInfo detail, falling back to
// the bare status if attaching fails (it should not).
func withErrorInfo(base *status.Status, reason string, md map[string]string) error {
	withDetail, err := base.WithDetails(&errdetails.ErrorInfo{
		Reason:   reason,
		Domain:   entitlements.Domain,
		Metadata: md,
	})
	if err != nil {
		return base.Err()
	}
	return withDetail.Err()
}
