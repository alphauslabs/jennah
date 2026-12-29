package entitlemw

import (
	"context"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// testMethod is a synthetic, non-exempt method name (deliberately not a real
// AuthService method, so it never collides with exemptWhenInactive entries).
const testMethod = "/test.v1.Service/DoThing"

// errorInfo extracts the google.rpc.ErrorInfo detail from err, or fails.
func errorInfo(t *testing.T, err error) *errdetails.ErrorInfo {
	t.Helper()
	for _, d := range status.Convert(err).Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok {
			return ei
		}
	}
	t.Fatalf("expected an ErrorInfo detail on %v", err)
	return nil
}

// run drives the interceptor against a recording handler, returning whether the
// handler ran, the entitlement state it saw, and any error.
func run(ctx context.Context, method string) (called bool, gotState *entitlements.State, err error) {
	handler := func(ctx context.Context, _ any) (any, error) {
		called = true
		gotState, _ = entitlements.From(ctx)
		return "ok", nil
	}
	_, err = UnaryInterceptor()(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, handler)
	return called, gotState, err
}

func withIdentity(id *authctx.Identity) context.Context {
	return authctx.With(context.Background(), id)
}

func TestPassThroughWithoutIdentity(t *testing.T) {
	called, st, err := run(context.Background(), testMethod)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Fatal("handler should run when there is no identity (allowlisted/unauthenticated method)")
	}
	if st != nil {
		t.Fatal("no state should be injected without an identity")
	}
}

func TestActiveTrialProceeds(t *testing.T) {
	ctx := withIdentity(&authctx.Identity{Tier: "trial", TrialEndsAt: time.Now().Add(time.Hour)})
	called, st, err := run(ctx, testMethod)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Fatal("handler should run for an active trial")
	}
	if st == nil || st.Tier != entitlements.TierTrial {
		t.Fatalf("state not injected for handler: %+v", st)
	}
}

// The injected state must carry the entitlements resolved for the identity's
// tier, since that is what handlers read their limits from. A paid caller and a
// trial caller must see different grants through the same accessor.
func TestInjectedStateCarriesTierEntitlements(t *testing.T) {
	for _, tier := range []entitlements.Tier{entitlements.TierTrial, entitlements.TierEnterprise} {
		ctx := withIdentity(&authctx.Identity{Tier: string(tier), TrialEndsAt: time.Now().Add(time.Hour)})
		_, st, err := run(ctx, testMethod)
		if err != nil {
			t.Fatalf("tier %q: unexpected error: %v", tier, err)
		}
		if st == nil {
			t.Fatalf("tier %q: no state injected", tier)
		}
		want, _ := entitlements.For(tier)
		if got := st.Ent(); got != want {
			t.Fatalf("tier %q: state entitlements = %+v, want %+v", tier, got, want)
		}
	}

	// And the same value is reachable through the handler-facing context accessor,
	// so a handler never needs its own catalog lookup.
	ctx := withIdentity(&authctx.Identity{Tier: string(entitlements.TierPro), TrialEndsAt: time.Now().Add(time.Hour)})
	var fromCtx entitlements.Entitlements
	var ok bool
	handler := func(ctx context.Context, _ any) (any, error) {
		fromCtx, ok = entitlements.LimitsFrom(ctx)
		return "ok", nil
	}
	if _, err := UnaryInterceptor()(ctx, nil, &grpc.UnaryServerInfo{FullMethod: testMethod}, handler); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want, _ := entitlements.For(entitlements.TierPro)
	if !ok || fromCtx != want {
		t.Fatalf("LimitsFrom = (%+v, %v), want (%+v, true)", fromCtx, ok, want)
	}
}

// An unknown tier string must reach the handler with the fallback tier's real
// limits, not a zero-valued Entitlements — the defect the fallback exists for.
func TestUnknownTierGetsFallbackLimits(t *testing.T) {
	ctx := withIdentity(&authctx.Identity{Tier: "not-a-tier"})
	called, st, err := run(ctx, testMethod)
	if err != nil || !called {
		t.Fatalf("unknown tier should not be blocked: called=%v err=%v", called, err)
	}
	if got := st.Ent(); got.MaxQueryResults <= 0 {
		t.Fatalf("unknown tier reached the handler with zero limits: %+v", got)
	}
}

func TestZeroDeadlineFailOpen(t *testing.T) {
	ctx := withIdentity(&authctx.Identity{Tier: "trial"}) // no deadline
	called, _, err := run(ctx, testMethod)
	if err != nil || !called {
		t.Fatalf("zero deadline should be treated as active: called=%v err=%v", called, err)
	}
}

// An expired trial is not blocked (add-free-tier): it reaches the handler on the
// free tier, with Free's entitlements and Free as the tier every decision uses, and
// the recorded trial tier alongside for display.
func TestExpiredTrialProceedsAsFree(t *testing.T) {
	ctx := withIdentity(&authctx.Identity{Tier: "trial", TrialEndsAt: time.Now().Add(-time.Hour)})
	called, st, err := run(ctx, testMethod)
	if err != nil {
		t.Fatalf("an expired trial must not be rejected: %v", err)
	}
	if !called {
		t.Fatal("handler must run for an expired trial")
	}
	if st.Tier != entitlements.TierFree || st.RecordedTier() != entitlements.TierTrial {
		t.Fatalf("state tier = %q recorded %q, want free / trial", st.Tier, st.RecordedTier())
	}
	if want, _ := entitlements.For(entitlements.TierFree); st.Ent() != want {
		t.Fatal("an expired trial must carry Free's entitlements")
	}
}

// A capability rejection names the EFFECTIVE tier: an expired trial is told it is
// on free, which is the plan it has to upgrade from.
func TestCapabilityRejectionNamesTheEffectiveTier(t *testing.T) {
	ctx := withIdentity(&authctx.Identity{Tier: "trial", TrialEndsAt: time.Now().Add(-time.Hour)})
	_, _, err := run(ctx, datastorepb.DatasetService_CreateDataset_FullMethodName)
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", got)
	}
	if got := errorInfo(t, err).Metadata[entitlements.MetadataTier]; got != string(entitlements.TierFree) {
		t.Fatalf("tier metadata = %q, want free", got)
	}
}

// Free has no application datastore (add-free-tier, design D6d): the three
// create-or-grow methods refuse with ENTITLEMENT_REQUIRED, while the five read and
// remove methods reach the handler, so a trial that moved to Free keeps access to
// its datasets. Trial and paid callers reach all eight.
func TestDatasetsCapability(t *testing.T) {
	gated := []string{
		datastorepb.DatasetService_CreateDataset_FullMethodName,
		datastorepb.SchemaService_DeclareTables_FullMethodName,
		datastorepb.DataService_CommitData_FullMethodName,
	}
	open := []string{
		datastorepb.DatasetService_GetDataset_FullMethodName,
		datastorepb.DatasetService_ListDatasets_FullMethodName,
		datastorepb.DatasetService_DeleteDataset_FullMethodName,
		datastorepb.SchemaService_GetSchema_FullMethodName,
		datastorepb.DataService_QueryData_FullMethodName,
	}
	free := []*authctx.Identity{
		{Tier: string(entitlements.TierFree)},
		{Tier: string(entitlements.TierTrial), TrialEndsAt: time.Now().Add(-time.Hour)}, // lapsed: free
	}
	for _, id := range free {
		for _, m := range gated {
			called, _, err := run(withIdentity(id), m)
			if called {
				t.Fatalf("tier %q deadline %v: %s must not run", id.Tier, id.TrialEndsAt, m)
			}
			if got := status.Code(err); got != codes.PermissionDenied {
				t.Fatalf("%s: want PermissionDenied, got %v", m, got)
			}
			info := errorInfo(t, err)
			if info.Reason != entitlements.ReasonEntitlementRequired ||
				info.Metadata[entitlements.MetadataEntitlement] != "Datasets" ||
				info.Metadata[entitlements.MetadataTier] != string(entitlements.TierFree) {
				t.Fatalf("%s: ErrorInfo = %+v, want ENTITLEMENT_REQUIRED / Datasets / free", m, info)
			}
		}
		for _, m := range open {
			if called, _, err := run(withIdentity(id), m); err != nil || !called {
				t.Fatalf("tier %q: %s must stay reachable on free (called=%v err=%v)", id.Tier, m, called, err)
			}
		}
	}
	for _, tier := range []entitlements.Tier{entitlements.TierTrial, entitlements.TierPro} {
		id := &authctx.Identity{Tier: string(tier), TrialEndsAt: time.Now().Add(time.Hour)}
		for _, m := range append(append([]string{}, gated...), open...) {
			if called, _, err := run(withIdentity(id), m); err != nil || !called {
				t.Fatalf("tier %q: %s must be reachable (called=%v err=%v)", tier, m, called, err)
			}
		}
	}
}

func TestWhoAmIExemptWhenExpired(t *testing.T) {
	ctx := withIdentity(&authctx.Identity{Tier: "trial", TrialEndsAt: time.Now().Add(-time.Hour)})
	called, _, err := run(ctx, authpb.AuthService_WhoAmI_FullMethodName)
	if err != nil {
		t.Fatalf("WhoAmI should stay callable with an expired trial: %v", err)
	}
	if !called {
		t.Fatal("WhoAmI must run despite an expired trial so the console can read the state")
	}
}

// A cancelled subscription must be reported as such, never as an expired trial:
// the console keys on the Reason to decide which recovery prompt to render, and
// telling a former annual subscriber their *trial* ended is wrong.
func TestCancelledTierBlockedWithOwnReason(t *testing.T) {
	ctx := withIdentity(&authctx.Identity{Tier: string(entitlements.TierCancelled)})
	called, _, err := run(ctx, testMethod)
	if called {
		t.Fatal("handler must not run for a cancelled subscription")
	}
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("want FailedPrecondition, got %v", got)
	}
	info := errorInfo(t, err)
	if info.Reason != entitlements.ReasonSubscriptionCancelled {
		t.Fatalf("Reason = %q, want %q", info.Reason, entitlements.ReasonSubscriptionCancelled)
	}
	if got := info.Metadata[entitlements.MetadataTier]; got != string(entitlements.TierCancelled) {
		t.Fatalf("tier metadata = %q, want %q", got, entitlements.TierCancelled)
	}
}

// One allowlist serves both unusable classes: a cancelled subscriber reaches the
// exempt methods by the same route an expired-trial user does.
func TestCancelledTierUsesTheSameExemptAllowlist(t *testing.T) {
	for _, tier := range []entitlements.Tier{entitlements.TierTrial, entitlements.TierCancelled} {
		id := &authctx.Identity{Tier: string(tier)}
		if tier == entitlements.TierTrial {
			id.TrialEndsAt = time.Now().Add(-time.Hour) // lapsed, so both are inactive
		}
		called, st, err := run(withIdentity(id), authpb.AuthService_WhoAmI_FullMethodName)
		if err != nil {
			t.Fatalf("tier %q: exempt method rejected: %v", tier, err)
		}
		if !called || st == nil {
			t.Fatalf("tier %q: exempt method must run with state injected (called=%v state=%+v)", tier, called, st)
		}
	}
}

// An inactive caller's blocking condition is reported ahead of a capability gap.
// Both conditions apply here, and the caller must be told the one they have to
// resolve first — fixing a plan's capabilities would not unblock a lapsed trial.
func TestInactiveReasonPrecedesEntitlementRequired(t *testing.T) {
	// Gate the synthetic method behind a capability no tier grants, so the caller
	// fails the capability check too.
	capabilityByMethod[testMethod] = Capability{
		Name:  "NobodyHasThis",
		Grant: func(entitlements.Entitlements) bool { return false },
	}
	defer delete(capabilityByMethod, testMethod)

	cases := []struct {
		id         *authctx.Identity
		wantReason string
	}{
		// A lapsed trial is no longer inactive (it is Free), so the terminal tier is
		// the case that exercises the precedence. The TRIAL_EXPIRED reason for a
		// time-bounded tier with no transition is pinned in the entitlements package.
		{&authctx.Identity{Tier: string(entitlements.TierCancelled)},
			entitlements.ReasonSubscriptionCancelled},
	}
	for _, tc := range cases {
		called, _, err := run(withIdentity(tc.id), testMethod)
		if called {
			t.Fatalf("tier %q: handler must not run", tc.id.Tier)
		}
		if got := status.Code(err); got != codes.FailedPrecondition {
			t.Fatalf("tier %q: want FailedPrecondition (the inactive gate), got %v", tc.id.Tier, got)
		}
		if got := errorInfo(t, err).Reason; got != tc.wantReason {
			t.Fatalf("tier %q: Reason = %q, want %q (reported ahead of ENTITLEMENT_REQUIRED)",
				tc.id.Tier, got, tc.wantReason)
		}
	}
}

// A missing capability on an otherwise-active caller is PermissionDenied, naming
// the required entitlement and the caller's tier.
func TestMissingCapabilityBlocksGatedMethod(t *testing.T) {
	capabilityByMethod[testMethod] = Capability{
		Name:  "NobodyHasThis",
		Grant: func(entitlements.Entitlements) bool { return false },
	}
	defer delete(capabilityByMethod, testMethod)

	ctx := withIdentity(&authctx.Identity{Tier: string(entitlements.TierEnterprise)})
	called, _, err := run(ctx, testMethod)
	if called {
		t.Fatal("handler must not run without the required capability")
	}
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", got)
	}
	info := errorInfo(t, err)
	if info.Reason != entitlements.ReasonEntitlementRequired || info.Domain != entitlements.Domain {
		t.Fatalf("ErrorInfo reason/domain = %q/%q", info.Reason, info.Domain)
	}
	if got := info.Metadata[entitlements.MetadataEntitlement]; got != "NobodyHasThis" {
		t.Fatalf("entitlement metadata = %q, want %q", got, "NobodyHasThis")
	}
	if got := info.Metadata[entitlements.MetadataTier]; got != string(entitlements.TierEnterprise) {
		t.Fatalf("tier metadata = %q, want %q", got, entitlements.TierEnterprise)
	}
}

// The custom-role methods are gated, but every current tier grants CustomRoles —
// so gating them changed who can call them not at all.
func TestCustomRoleMethodsReachableOnEveryTier(t *testing.T) {
	for _, tier := range entitlements.PurchasableTiers() {
		ctx := withIdentity(&authctx.Identity{Tier: string(tier), TrialEndsAt: time.Now().Add(time.Hour)})
		called, _, err := run(ctx, authpb.AuthService_CreateRole_FullMethodName)
		if err != nil || !called {
			t.Fatalf("tier %q: CreateRole should stay reachable (called=%v err=%v)", tier, called, err)
		}
	}
}

func TestExemptMethodProceedsDespiteExpiry(t *testing.T) {
	// Temporarily mark the method exempt (as the future billing RPC will be).
	exemptWhenInactive[testMethod] = true
	defer delete(exemptWhenInactive, testMethod)

	ctx := withIdentity(&authctx.Identity{Tier: "trial", TrialEndsAt: time.Now().Add(-time.Hour)})
	called, st, err := run(ctx, testMethod)
	if err != nil {
		t.Fatalf("exempt method should not be blocked: %v", err)
	}
	if !called {
		t.Fatal("handler should run for an exempt method even with an expired trial")
	}
	if st == nil {
		t.Fatal("state should still be injected for an exempt method")
	}
}

// The billing recovery surface must work while blocked. This is the case that
// makes the whole marketplace flow survivable: a buyer whose trial lapses between
// their AWS purchase and their sign-in has to be able to complete the bind, and a
// cancelled subscriber has to be able to resubscribe. Blocking either would mean
// taking someone's money and then refusing them the call that unblocks them.
func TestBillingRecoveryReachableWhileInactive(t *testing.T) {
	methods := []string{
		billingpb.BillingService_GetBillingState_FullMethodName,
		billingpb.BillingService_BindMarketplaceRegistration_FullMethodName,
	}
	// Both unusable lifecycle classes, through the one allowlist.
	for _, tier := range []entitlements.Tier{entitlements.TierTrial, entitlements.TierCancelled} {
		for _, m := range methods {
			id := &authctx.Identity{Tier: string(tier)}
			if tier == entitlements.TierTrial {
				id.TrialEndsAt = time.Now().Add(-time.Hour) // lapsed
			}
			called, st, err := run(withIdentity(id), m)
			if err != nil {
				t.Errorf("tier %q: %s rejected while inactive: %v", tier, m, err)
				continue
			}
			if !called || st == nil {
				t.Errorf("tier %q: %s must run with state injected (called=%v state=%+v)", tier, m, called, st)
			}
		}
	}
}

// The permission gate and the entitlement gate are independent, and the billing
// read now sits behind both: authorizemw requires billing.plan:read, and this
// interceptor exempts the method so a blocked caller still reaches it. Neither
// substitutes for the other, and dropping either one breaks a different customer —
// remove the exemption and a lapsed trial can no longer see how to recover; remove
// the gate and a scoped credential reads the enterprise's commercial state. This
// pins the pairing so a later "simplification" of one has to confront the other.
func TestBillingReadIsBothGatedAndExempt(t *testing.T) {
	m := billingpb.BillingService_GetBillingState_FullMethodName
	perm, gated := authz.RequiredPermission(m)
	if !gated {
		t.Errorf("%s is not registry-gated; any authenticated caller reads the plan", m)
	}
	if perm != authz.BillingPlanRead {
		t.Errorf("%s maps to %q, want %q", m, perm, authz.BillingPlanRead)
	}
	if !exemptWhenInactive[m] {
		t.Errorf("%s is not inactive-exempt; a blocked caller cannot reach the recovery state", m)
	}

	// The permission a blocked caller needs is one every built-in role holds, so
	// the pairing actually delivers recovery rather than merely permitting it.
	member, _ := authz.Expand(authz.RoleMember)
	if !member.Has(authz.BillingPlanRead) {
		t.Errorf("built-in member lacks %q, so an ordinary blocked member cannot recover", authz.BillingPlanRead)
	}
	id := &authctx.Identity{Tier: string(entitlements.TierCancelled)}
	called, st, err := run(withIdentity(id), m)
	if err != nil || !called || st == nil {
		t.Errorf("terminal-tier caller was not passed through to the billing read (called=%v err=%v)", called, err)
	}
}

// The provider-driven registration method is exempt from AUTHENTICATION, not from
// the trial check: it never carries a caller identity, so this interceptor passes
// it through before any allowlist is consulted. Listing it as inactive-exempt
// would imply it has a caller whose tier could be evaluated, which it does not.
func TestRegistrationMethodCarriesNoIdentity(t *testing.T) {
	called, st, err := run(context.Background(),
		billingpb.BillingService_ResolveMarketplaceRegistration_FullMethodName)
	if err != nil {
		t.Fatalf("the provider-driven method was rejected: %v", err)
	}
	if !called {
		t.Fatal("the provider-driven method must run; its caller is AWS, not a jennah user")
	}
	if st != nil {
		t.Fatalf("no entitlement state should be injected for a call with no identity, got %+v", st)
	}
}

// The enterprise's own formation model (add-byo-formation-model, design D10):
// trial and Free are refused preparing and setting one; reading and removing stay
// reachable on every tier, so a downgraded enterprise can still remove its model.
func TestByoFormationModelCapability(t *testing.T) {
	gated := []string{
		agentpb.MemoryService_PrepareFormationModel_FullMethodName,
		agentpb.MemoryService_SetFormationModel_FullMethodName,
	}
	open := []string{
		agentpb.MemoryService_GetFormationModel_FullMethodName,
		agentpb.MemoryService_RemoveFormationModel_FullMethodName,
	}
	for _, id := range []*authctx.Identity{
		{Tier: string(entitlements.TierTrial), TrialEndsAt: time.Now().Add(time.Hour)},
		{Tier: string(entitlements.TierFree)},
	} {
		for _, m := range gated {
			called, _, err := run(withIdentity(id), m)
			if called || status.Code(err) != codes.PermissionDenied {
				t.Fatalf("%s on %s: called=%v err=%v, want PermissionDenied", m, id.Tier, called, err)
			}
			if info := errorInfo(t, err); info.Metadata[entitlements.MetadataEntitlement] != "ByoFormationModel" {
				t.Fatalf("%s on %s: ErrorInfo = %+v", m, id.Tier, info)
			}
			if msg := status.Convert(err).Message(); !strings.Contains(msg, "pro, scale, team, enterprise") {
				t.Fatalf("%s on %s: message %q does not name the plans that include it", m, id.Tier, msg)
			}
		}
		for _, m := range open {
			if called, _, err := run(withIdentity(id), m); err != nil || !called {
				t.Fatalf("%s on %s must stay reachable (called=%v err=%v)", m, id.Tier, called, err)
			}
		}
	}
	for _, tier := range []entitlements.Tier{entitlements.TierPro, entitlements.TierScale, entitlements.TierTeam, entitlements.TierEnterprise} {
		for _, m := range append(append([]string{}, gated...), open...) {
			if called, _, err := run(withIdentity(&authctx.Identity{Tier: string(tier)}), m); err != nil || !called {
				t.Fatalf("%s on %s must be reachable (called=%v err=%v)", m, tier, called, err)
			}
		}
	}
}

// Gateway governance (gateway-in-trial, design D1): Free, and a trial past its
// end (which is Free), are refused writing policies and budgets and creating
// tokens; a running trial is not. Everything a downgraded enterprise needs to
// inspect and clean up stays reachable on every tier.
func TestGatewayGovernanceCapability(t *testing.T) {
	gated := []string{
		gatewaypb.GatewayService_UpsertGatewayPolicy_FullMethodName,
		gatewaypb.GatewayService_UpsertGatewayBudget_FullMethodName,
		gatewaypb.GatewayService_SetGatewayPrice_FullMethodName,
		gatewaypb.GatewayService_CreateGatewayToken_FullMethodName,
	}
	isGated := map[string]bool{}
	for _, m := range gated {
		isGated[m] = true
	}
	var open []string
	for _, m := range gatewaypb.GatewayService_ServiceDesc.Methods {
		if full := "/" + gatewaypb.GatewayService_ServiceDesc.ServiceName + "/" + m.MethodName; !isGated[full] {
			open = append(open, full)
		}
	}
	if len(open) != 13 {
		t.Fatalf("ungated gateway methods = %v, want 13: classify the new one here", open)
	}
	for _, id := range []*authctx.Identity{
		{Tier: string(entitlements.TierTrial), TrialEndsAt: time.Now().Add(-time.Hour)},
		{Tier: string(entitlements.TierFree)},
	} {
		for _, m := range gated {
			called, _, err := run(withIdentity(id), m)
			if called || status.Code(err) != codes.PermissionDenied {
				t.Fatalf("%s on %s: called=%v err=%v, want PermissionDenied", m, id.Tier, called, err)
			}
			info := errorInfo(t, err)
			if info.Reason != entitlements.ReasonEntitlementRequired || info.Metadata[entitlements.MetadataEntitlement] != "GatewayGovernance" {
				t.Fatalf("%s on %s: ErrorInfo = %+v", m, id.Tier, info)
			}
			// The refusal names the plans that include the gateway, the trial first.
			if msg := status.Convert(err).Message(); !strings.Contains(msg, "plans that include it: trial, pro, scale, team, enterprise") {
				t.Fatalf("%s on %s: message %q does not name the plans with the gateway", m, id.Tier, msg)
			}
		}
		for _, m := range open {
			if called, _, err := run(withIdentity(id), m); err != nil || !called {
				t.Fatalf("%s on %s must stay reachable (called=%v err=%v)", m, id.Tier, called, err)
			}
		}
	}
	for _, tier := range []entitlements.Tier{entitlements.TierTrial, entitlements.TierPro, entitlements.TierScale, entitlements.TierTeam, entitlements.TierEnterprise} {
		for _, m := range gated {
			id := &authctx.Identity{Tier: string(tier)}
			if tier == entitlements.TierTrial {
				id.TrialEndsAt = time.Now().Add(time.Hour)
			}
			if called, _, err := run(withIdentity(id), m); err != nil || !called {
				t.Fatalf("%s on %s must be reachable (called=%v err=%v)", m, tier, called, err)
			}
		}
	}
}

func TestDomainJoinCapabilityGating(t *testing.T) {
	gated := []string{
		authpb.AuthService_AddEnterpriseDomain_FullMethodName,
		authpb.AuthService_VerifyEnterpriseDomain_FullMethodName,
	}
	cleanup := []string{
		authpb.AuthService_ListEnterpriseDomains_FullMethodName,
		authpb.AuthService_RemoveEnterpriseDomain_FullMethodName,
	}
	userJoin := []string{
		authpb.AuthService_ListJoinableEnterprises_FullMethodName,
		authpb.AuthService_JoinEnterpriseByDomain_FullMethodName,
	}

	// Paid tiers allow add and verify.
	for _, tier := range []entitlements.Tier{entitlements.TierPro, entitlements.TierScale, entitlements.TierTeam, entitlements.TierEnterprise} {
		for _, m := range gated {
			id := &authctx.Identity{Tier: string(tier)}
			if called, _, err := run(withIdentity(id), m); err != nil || !called {
				t.Fatalf("%s on %s must be allowed (called=%v err=%v)", m, tier, called, err)
			}
		}
	}

	// Trial and free reject add and verify with ENTITLEMENT_REQUIRED naming DomainJoin.
	for _, tier := range []entitlements.Tier{entitlements.TierTrial, entitlements.TierFree} {
		for _, m := range gated {
			id := &authctx.Identity{Tier: string(tier)}
			if tier == entitlements.TierTrial {
				id.TrialEndsAt = time.Now().Add(time.Hour)
			}
			called, _, err := run(withIdentity(id), m)
			if called || err == nil {
				t.Fatalf("%s on %s must be rejected", m, tier)
			}
			st, ok := status.FromError(err)
			if !ok || st.Code() != codes.PermissionDenied {
				t.Fatalf("%s on %s: code = %v, want PermissionDenied", m, tier, err)
			}
			var found bool
			for _, d := range st.Details() {
				if ei, ok := d.(*errdetails.ErrorInfo); ok {
					found = ei.Reason == entitlements.ReasonEntitlementRequired && ei.Metadata[entitlements.MetadataEntitlement] == "DomainJoin"
				}
			}
			if !found {
				t.Fatalf("%s on %s: missing ErrorInfo DomainJoin detail: %v", m, tier, st.Details())
			}
		}
	}

	// Free and cancelled enterprises can still list and remove existing domains on free.
	for _, m := range cleanup {
		id := &authctx.Identity{Tier: string(entitlements.TierFree)}
		if called, _, err := run(withIdentity(id), m); err != nil || !called {
			t.Fatalf("%s on free must stay ungated (called=%v err=%v)", m, called, err)
		}
	}

	// Discovery and join stay exempt even when caller's own enterprise is free, trial, or cancelled.
	for _, tier := range []entitlements.Tier{entitlements.TierFree, entitlements.TierTrial, entitlements.TierCancelled} {
		for _, m := range userJoin {
			id := &authctx.Identity{Tier: string(tier)}
			if tier == entitlements.TierTrial {
				id.TrialEndsAt = time.Now().Add(time.Hour)
			}
			if called, _, err := run(withIdentity(id), m); err != nil || !called {
				t.Fatalf("%s on %s must be exempt (called=%v err=%v)", m, tier, called, err)
			}
		}
	}
}
