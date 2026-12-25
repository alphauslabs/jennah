package subcmds

// EVERY PUBLICLY ROUTED RPC IS DRIVEN BY A WIRE CASE, OR IS RECORDED AS ONE THAT
// CANNOT BE.
//
// This is the third guard over the same denominator, and it asks the question the
// other two do not. `TestRegistryCoversEveryRegisteredMethod` asks whether a served
// method is GOVERNED. `TestEveryServedServiceHasAGatewayHandler` asks whether it is
// REACHABLE. Neither asks whether anyone has ever reached it, and the answer for
// most of the surface was no: the suite drove 12 of 54 routed methods, and nothing
// said so, so the ratio fell with every proto addition.
//
// A source scan rather than a runtime assertion, for the same reason the gateway
// guard is one: the defect is an ABSENCE, and no request issued against a correctly
// wired deployment can demonstrate the case that was never written.
//
// Routed-ness comes from the DESCRIPTOR rather than from the generated gateway
// source. The fact is in the `google.api.http` option, and reading it there means
// the guard also notices a method that LOSES its annotation, which is a method
// that has silently left the public surface, and which no amount of scanning the
// current gateway file would show.

import (
	"sort"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/internal/wiresmoke"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// The reasons an RPC may be exempt. Constants rather than free text where the same
// reason applies to many methods, so the set can be counted and so the archive gate
// below can ask a mechanical question of the list.
const (
	// reasonNoRoute is the structural exemption: a method with no `google.api.http`
	// option has no URL for a wire case to request. gRPC-level verification of these
	// is out of scope here and belongs with the public gRPC endpoint work.
	reasonNoRoute = "no public HTTP route to drive; gRPC-level verification belongs to a later grpc-smoke"

	// reasonNotYetWritten marks coverage a change intends to add and has not yet.
	// It is a change's own progress ledger, and the archive gate is that no exemption
	// still carries it. See TestNoExemptionIsStillUnwritten, which is now a hard
	// failure because add-wire-smoke-suite left none behind.
	reasonNotYetWritten = "not yet written, planned in add-wire-smoke-suite"

	// reasonDeferredApprovals marks the approval surface, which is out of scope for
	// add-wire-smoke-suite and needs its own change.
	//
	// A DIFFERENT marker from reasonNotYetWritten deliberately. That one is a promise
	// a change makes and the archive gate holds it to; parking work it is not doing
	// under the same string would let the gate be met by a change that quietly
	// dropped what it promised.
	reasonDeferredApprovals = "the approval surface is deferred out of add-wire-smoke-suite and needs its own change: several of its methods send real mail, so a wire case has to be gated on an address the operator names, and settling that gate is the design question the deferral exists to leave open"

	// reasonDeferredBilling marks the billing surface, deferred on the same terms.
	reasonDeferredBilling = "the billing surface is deferred out of add-wire-smoke-suite and needs its own change: what GetBillingState reports depends on the enterprise's plan and trial state, so a case asserting anything specific about it asserts a fact about the account rather than about the platform, and deciding what IS assertable there is the question the deferral leaves open"

	// reasonDeferredGateway marks the gateway governance surface, which is
	// covered by unit, conformance, and local Compose smoke tests and deferred
	// from the shared remote wire-smoke suite because gateway.enabled is optional.
	reasonDeferredGateway = "the gateway governance surface depends on optional agentgateway ext_authz/OTLP deployment configuration; it is covered by gatewaystore conformance, pkg/gateway unit tests, and local Compose smoke tests rather than the remote wire-smoke suite"
)

// wireExempt is the routed methods no case claims, each with the reason why.
//
// An entry here is a claim that the method SHOULD NOT be driven, or NOT YET is.
// The guard can only require that a reason exists, not judge it, so the reasons
// carry their own argument and are reviewed like any other code.
var wireExempt = map[string]string{
	// -- No public HTTP route (8) --------------------------------------------
	//
	// The interactive login and token-exchange flow. These are driven by the CLI
	// and the console over gRPC; none of them carries an HTTP annotation, so there
	// is nothing for a wire case to request.
	"/jennahapi.auth.v1.AuthService/StartLogin":                           reasonNoRoute,
	"/jennahapi.auth.v1.AuthService/CompleteLogin":                        reasonNoRoute,
	"/jennahapi.auth.v1.AuthService/ExchangeCode":                         reasonNoRoute,
	"/jennahapi.auth.v1.AuthService/StartDeviceLogin":                     reasonNoRoute,
	"/jennahapi.auth.v1.AuthService/PollDeviceLogin":                      reasonNoRoute,
	"/jennahapi.auth.v1.AuthService/RefreshToken":                         reasonNoRoute,
	"/jennahapi.auth.v1.AuthService/Logout":                               reasonNoRoute,
	"/jennahapi.auth.v1.AuthService/RipplePasswordLogin":                  reasonNoRoute,
	"/jennahapi.auth.v1.AuthService/RequestRippleEmailCode":               reasonNoRoute,
	"/jennahapi.auth.v1.OAuthService/RegisterOAuthClient":                 reasonNoRoute,
	"/jennahapi.auth.v1.OAuthService/StartOAuthAuthorization":             reasonNoRoute,
	"/jennahapi.auth.v1.OAuthService/ExchangeOAuthToken":                  reasonNoRoute,
	"/jennahapi.auth.v1.OAuthService/RevokeOAuthToken":                    reasonNoRoute,
	"/jennahapi.auth.v1.OAuthService/DescribeOAuthRequest":                "requires an interactive OAuth authorization request; covered by OAuthService and proxy unit tests",
	"/jennahapi.auth.v1.OAuthService/ApproveOAuthRequest":                 "requires a human-only session and pending OAuth request; covered by OAuthService and proxy unit tests",
	"/jennahapi.auth.v1.OAuthService/DenyOAuthRequest":                    "requires a human-only session and pending OAuth request; covered by OAuthService and proxy unit tests",
	"/jennahapi.auth.v1.OAuthService/ListOAuthGrants":                     "requires a human-only session; covered by OAuthService unit tests",
	"/jennahapi.auth.v1.OAuthService/RevokeOAuthGrant":                    "requires a human-only session; covered by OAuthService unit tests",
	"/jennahapi.billing.v1.BillingService/ResolveMarketplaceRegistration": reasonNoRoute,

	// -- Deliberately not driven by a wire case (8) --------------------------
	//
	// Permanent exemptions, recorded here rather than left as unexplained gaps so a
	// reader can tell a deliberate limit from an unwritten test.
	//
	// Two are UNDRIVABLE: no wire case can produce their input. The other six are
	// DRIVABLE and deliberately not driven, because each one writes state the run
	// does not own (who holds root, what the enterprise is called, another person's
	// membership, the enterprise's overage limit), and what that costs on the run where it goes wrong is worse than
	// the coverage is worth. A case that must put back what it changed is a case
	// that has already changed it once.
	"/jennahapi.approval.v1.ApprovalService/DescribeApprovalByToken":   "its only input is a capability token the platform deliberately never returns to an API caller: the token reaches the world inside the URL fragment of an emailed link and the create response omits it. Driving this from a wire case would require the platform to start returning the raw token, which is the one thing it must not do. The token-authenticated paths stay with the store-level approval-smoke, which can read the minted token",
	"/jennahapi.auth.v1.AuthService/AcceptInvitation":                  "needs a SECOND real identity to accept, and the suite must not fabricate one: signup is an interactive identity-provider flow, so a smoke able to mint members would be a smoke holding powers no API caller has. Supplying one as a flag was rejected with ChangeMemberRole and RemoveMember, for the reason recorded on those",
	"/jennahapi.auth.v1.AuthService/ChangeMemberRole":                  "changes ANOTHER PERSON'S role, and the platform will not let a caller change their own, so there is no version of this a case can drive against a resource the run owns. Against a live enterprise it would move a real member and depend on putting them back",
	"/jennahapi.auth.v1.AuthService/RemoveMember":                      "removes ANOTHER PERSON'S membership, on the same reasoning as ChangeMemberRole, and the failure is worse: a run that removed a member and died before restoring them has taken someone's access away, and only a re-invite they must accept puts it back",
	"/jennahapi.auth.v1.AuthService/TransferRoot":                      "rewrites who owns the enterprise. A wire case would have to hand ownership to a second identity and take it back, and a failure between those two calls leaves an operator who ran a smoke test no longer owning their enterprise. No opt-in flag makes that a good trade for a post-rollout check: the RPC is covered by TestTransferRoot_E2E at the store level, where a failed transfer costs a test fixture",
	"/jennahapi.auth.v1.AuthService/UpdateEnterprise":                  "rewrites the display name every member of the enterprise sees, and the effect outlives the run. Restoring it depends on the prior name being non-blank, which the platform does not guarantee, so a case cannot promise to put back what it changed",
	"/jennahapi.billing.v1.BillingService/BindMarketplaceRegistration": "needs a registration token only AWS can mint, delivered by the marketplace redirect; a wire case cannot produce one. Covered by mp-smoke at the store level",
	"/jennahapi.agent.v1.MemoryService/PrepareFormationModel":          "refuses the API key a run normally holds, and on vertex creates a service account in the platform's project that nothing deletes. Covered by the store, handler and identity tests",
	"/jennahapi.agent.v1.MemoryService/SetFormationModel":              "refuses the API key a run normally holds, and its probe spends tokens in a customer's own model account. Covered by the handler tests with fake providers",
	"/jennahapi.agent.v1.MemoryService/GetFormationModel":              "refuses the API key a run normally holds. Covered by the handler tests",
	"/jennahapi.agent.v1.MemoryService/CheckFormationModel":            "refuses the API key a run normally holds, and its check spends tokens in a customer's own model account. Covered by the handler tests with fake providers",
	"/jennahapi.agent.v1.MemoryService/RemoveFormationModel":           "refuses the API key a run normally holds, and would remove a model the enterprise configured. Covered by the store and handler tests",
	"/jennahapi.billing.v1.BillingService/SetFormationOverageCap":      "changes how much overage the enterprise commits to paying for, and refuses the API key a run normally holds. Restoring it is not possible either: an unset multiple reads back as the default, so a case cannot put back the unset state it found. Covered by the store and handler tests",

	// -- Deferred: the approval surface (10) ---------------------------------
	//
	// Out of scope for add-wire-smoke-suite. ApprovalService has 11 routed methods
	// and no wire coverage, which is a real gap: it is the service that shipped a
	// production 404 because one Register...Handler line was missing while every
	// coverage guard passed. The gap is recorded here rather than closed, so the
	// next change to touch approvals starts from a written statement of it.
	//
	// Questions (add-approval-questions) share this surface: a question is created
	// by CreateApproval with kind QUESTION, read by GetApproval and WaitApproval,
	// and answered by SubmitApprovalDecision. Whatever closes this gap must include
	// a question case: create one, read it back with its choices, and, where a
	// decision can be driven, show WaitApproval returning the answer.

	// -- Deferred: the billing surface (1) -----------------------------------
	"/jennahapi.billing.v1.BillingService/GetBillingState": reasonDeferredBilling,

	"/jennahapi.approval.v1.ApprovalService/CreateApproval":             reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/GetApproval":                reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/ListApprovals":              reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/CancelApproval":             reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/WaitApproval":               reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/ResendApprovalNotification": reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/SubmitApprovalDecision":     reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/ListApprovers":              reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/AddApprover":                reasonDeferredApprovals,
	"/jennahapi.approval.v1.ApprovalService/RemoveApprover":             reasonDeferredApprovals,

	// -- Deferred: the gateway governance surface (17) -----------------------
	"/jennahapi.gateway.v1.GatewayService/GetGatewayStatus":      reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/ListGatewayPolicies":   reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/UpsertGatewayPolicy":   reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/DeleteGatewayPolicy":   reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/ListGatewayBudgets":    reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/UpsertGatewayBudget":   reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/DeleteGatewayBudget":   reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/ListGatewayPrices":     reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/SetGatewayPrice":       reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/DeleteGatewayPrice":    reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/ResolveGatewayPrice":   reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/ListGatewayEvents":     reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/GetGatewayUsage":       reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/GetGatewayUsageSeries": reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/CreateGatewayToken":    reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/ListGatewayTokens":     reasonDeferredGateway,
	"/jennahapi.gateway.v1.GatewayService/RevokeGatewayToken":    reasonDeferredGateway,
}

// wireMethod is one served method and whether the public gateway routes it. The
// guard's logic works on these rather than on descriptors directly, so the failure
// modes below can be driven by a synthetic surface rather than by breaking a real
// case to see the guard notice.
type wireMethod struct {
	full   string
	routed bool
}

// auditWireCoverage is the guard's rule, stated once. It returns one complaint per
// method that is in neither place it should be, and nothing when the surface is
// fully accounted for.
func auditWireCoverage(methods []wireMethod, claimed map[string][]string, exempt map[string]string) []string {
	var problems []string
	seen := map[string]bool{}
	for _, m := range methods {
		seen[m.full] = true
		cases, isClaimed := claimed[m.full]
		reason, isExempt := exempt[m.full]

		switch {
		case !m.routed && isClaimed:
			// A case cannot be driving over the wire something the wire cannot reach.
			// Either the method lost its annotation and the case is now failing for a
			// reason nobody has read, or the claim was copied from a neighbour.
			problems = append(problems, m.full+" carries no google.api.http option but is claimed by wire case(s) "+
				strings.Join(cases, ", ")+"; a case cannot drive a method the gateway does not route. "+
				"If the annotation was removed deliberately, drop the claim and exempt the method")

		case !m.routed && !isExempt:
			problems = append(problems, m.full+" carries no google.api.http option and is not in wireExempt; "+
				"record it there with the reason it cannot be driven, so its absence from the suite is a "+
				"deliberate limit rather than an unexplained gap")

		case m.routed && !isClaimed && !isExempt:
			problems = append(problems, m.full+" is a publicly routed RPC that no wire case claims. Write a case "+
				"in internal/wiresmoke declaring it in Covers, or add it to wireExempt here with a reason")

		case m.routed && isClaimed && isExempt:
			problems = append(problems, m.full+" is BOTH claimed by wire case(s) "+strings.Join(cases, ", ")+
				" and exempt as "+reason+"; delete the exemption, which is what a case landing is supposed to do")
		}
	}
	// A stale entry is a claim about a method that is no longer served, and it hides
	// the fact that coverage was withdrawn along with the method.
	for full := range exempt {
		if !seen[full] {
			problems = append(problems, "wireExempt names "+full+", which is not served by any descriptor in "+
				"ServiceDescs(); delete the stale entry")
		}
	}
	// Same, for a claim. A case declaring a method that no longer exists cannot be
	// driving it, and the Covers constants are generated, so this only fires when a
	// literal was used instead.
	for full, cases := range claimed {
		if !seen[full] {
			problems = append(problems, "wire case(s) "+strings.Join(cases, ", ")+" claim "+full+
				", which is not served; Covers must be the generated *_FullMethodName constants, not literals")
		}
	}
	sort.Strings(problems)
	return problems
}

// servedWireMethods is every method of every served service, with its routed-ness
// read from the descriptor.
func servedWireMethods(t *testing.T) []wireMethod {
	t.Helper()
	descs := ServiceDescs()
	if len(descs) == 0 {
		t.Fatal("no registered services to enumerate; the coverage guarantee would be vacuous")
	}
	var out []wireMethod
	for _, d := range descs {
		sd, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(d.ServiceName))
		if err != nil {
			t.Fatalf("service %s has no registered proto descriptor: %v", d.ServiceName, err)
		}
		svc, ok := sd.(protoreflect.ServiceDescriptor)
		if !ok {
			t.Fatalf("%s resolved to a %T, not a service descriptor", d.ServiceName, sd)
		}
		methods := svc.Methods()
		for i := 0; i < methods.Len(); i++ {
			m := methods.Get(i)
			rule, _ := proto.GetExtension(m.Options(), annotations.E_Http).(*annotations.HttpRule)
			out = append(out, wireMethod{
				// The same "/pkg.Service/Method" form the generated
				// *_FullMethodName constants take, which is what a case's Covers holds.
				full:   "/" + d.ServiceName + "/" + string(m.Name()),
				routed: rule != nil,
			})
		}
	}
	return out
}

func TestEveryRoutedMethodIsClaimedOrExempt(t *testing.T) {
	methods := servedWireMethods(t)
	claimed := wiresmoke.Coverage()
	if len(claimed) == 0 {
		t.Fatal("no wire case claims any RPC; the guard would pass by exempting everything")
	}
	for _, p := range auditWireCoverage(methods, claimed, wireExempt) {
		t.Error(p)
	}

	routed, covered := 0, 0
	for _, m := range methods {
		if !m.routed {
			continue
		}
		routed++
		if _, ok := claimed[m.full]; ok {
			covered++
		}
	}
	t.Logf("wire coverage: %d of %d routed methods claimed by a case, %d exempt (%d of them not yet written)",
		covered, routed, len(wireExempt), countReason(reasonNotYetWritten))
}

// TestEveryExemptionCarriesAReason is the one thing the guard can check about an
// exemption's reason. It cannot judge whether a reason is a good one (that is a
// code review, like any other argument in a comment), but an entry with no reason
// at all is an exemption nobody has had to defend.
func TestEveryExemptionCarriesAReason(t *testing.T) {
	for full, reason := range wireExempt {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s is exempt with no reason; state why a wire case cannot or should not drive it", full)
		}
	}
}

// TestGuardFailsOnAnUnclaimedRoutedMethod drives the guard's failure modes with a
// SYNTHETIC surface rather than by deleting a real case's Covers entry.
//
// Breaking a real case to watch the guard notice would prove the same thing once,
// in a working tree nobody commits. This asserts the rule itself, which means the
// guard's own correctness is checked on every run rather than the day someone last
// tried it by hand.
func TestGuardFailsOnAnUnclaimedRoutedMethod(t *testing.T) {
	const (
		routedClaimed = "/synthetic.v1.Service/Claimed"
		routedExempt  = "/synthetic.v1.Service/Exempted"
		routedNaked   = "/synthetic.v1.Service/Unclaimed"
		unroutedOK    = "/synthetic.v1.Service/NoRoute"
		unroutedNaked = "/synthetic.v1.Service/NoRouteUnrecorded"
		unroutedBoth  = "/synthetic.v1.Service/NoRouteButClaimed"
	)
	methods := []wireMethod{
		{full: routedClaimed, routed: true},
		{full: routedExempt, routed: true},
		{full: routedNaked, routed: true},
		{full: unroutedOK},
		{full: unroutedNaked},
		{full: unroutedBoth},
	}
	claimed := map[string][]string{
		routedClaimed:                {"synthetic-case"},
		unroutedBoth:                 {"synthetic-case"},
		"/synthetic.v1.Service/Gone": {"stale-case"},
	}
	exempt := map[string]string{
		routedExempt:                 "synthetic",
		unroutedOK:                   reasonNoRoute,
		"/synthetic.v1.Service/Also": "stale entry",
	}

	problems := auditWireCoverage(methods, claimed, exempt)
	// Each of these is a distinct way coverage can be lost, and the guard is only
	// worth having if it reports every one of them rather than the first.
	for _, want := range []string{
		routedNaked,                  // routed, nobody claims it, not exempt
		unroutedNaked,                // no route, no recorded reason
		unroutedBoth,                 // claimed by a case that cannot be reaching it
		"/synthetic.v1.Service/Gone", // claimed but not served
		"/synthetic.v1.Service/Also", // exempt but not served
	} {
		if !mentions(problems, want) {
			t.Errorf("the guard did not complain about %s; it reported %v", want, problems)
		}
	}
	// And it must stay quiet about the two that are properly accounted for, or a
	// green run would mean nothing.
	for _, quiet := range []string{routedClaimed, routedExempt} {
		if mentions(problems, quiet) {
			t.Errorf("the guard complained about %s, which is correctly accounted for: %v", quiet, problems)
		}
	}
	if len(problems) != 5 {
		t.Errorf("expected exactly 5 complaints, got %d: %v", len(problems), problems)
	}
}

// TestNoExemptionIsStillUnwritten holds the line add-wire-smoke-suite finished on.
//
// The exemption list doubled as that change's progress ledger: every routed method
// the suite had not reached yet sat in it under one marker, and the change was done
// when none did. While it was in flight this was a LOG, because a test that stays
// red for the whole middle of a change trains people to ignore it.
//
// It is now an assertion. The ledger is empty, and the marker exists so the next
// change that adds coverage in stages can use it the same way: park what it owes
// under `reasonNotYetWritten`, watch this go red, and clear it before archiving.
// Work a change decides NOT to do gets its own marker instead (see
// reasonDeferredApprovals), so this can never be satisfied by quietly abandoning
// what was promised.
func TestNoExemptionIsStillUnwritten(t *testing.T) {
	remaining := unwrittenMethods()
	if len(remaining) == 0 {
		return
	}
	sort.Strings(remaining)
	t.Errorf("%d routed methods are exempt as %q, which is a ledger entry rather than a decision. "+
		"Write the case and delete the entry, or record why the method is not being driven under a "+
		"reason of its own:\n  %s", len(remaining), reasonNotYetWritten, strings.Join(remaining, "\n  "))
}

func unwrittenMethods() []string {
	var out []string
	for full, reason := range wireExempt {
		if reason == reasonNotYetWritten {
			out = append(out, full)
		}
	}
	return out
}

func countReason(reason string) int {
	n := 0
	for _, r := range wireExempt {
		if r == reason {
			n++
		}
	}
	return n
}

func mentions(problems []string, want string) bool {
	for _, p := range problems {
		if strings.Contains(p, want) {
			return true
		}
	}
	return false
}
