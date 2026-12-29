package authz_test

// EVERY PERMISSION-FREE METHOD MUST DECIDE WHETHER AN API KEY MAY CALL IT.
//
// The no-permission allowlist is the set of methods authorizemw waves through
// without consulting a single catalog permission. For those, authorization lives
// in the handler — or nowhere. That makes this list exactly the set whose access
// control no coverage guard can see, which is why it needs one of its own.
//
// The specific failure this exists to prevent, found in production code rather
// than imagined: BindMarketplaceRegistration is permission-free, and its
// authorization was the store's live RoleFor(ActorUserID, EnterpriseID) admin
// check. That lookup is keyed on a USER id, and an API key's identity carries the
// id of the user who CREATED it. So a key minted by an administrator passed the
// administrator check while holding no such authority itself. Three sibling
// methods — AcceptInvitation, RemoveMember, TransferRoot — had refused keys for
// exactly this reason since they were written. It was the eleventh hand-written
// ViaAPIKey check in the tree, and the first one anybody forgot.
//
// A hand-written check is forgettable; a classification that fails the build is
// not. Adding a method to the no-permission allowlist now requires saying which
// half it belongs to, and claiming the refusing half requires actually refusing.

import (
	"os"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jennah/subcmds"
	"github.com/alphauslabs/jennah/pkg/authz"
)

// keyRefusing: the handler explicitly refuses an API-key principal. Each is an
// act that shapes the enterprise — its ownership, its membership, its commercial
// commitments — or renders a decision a named human was asked for.
var keyRefusing = map[string]string{
	"AcceptInvitation":            "joining an enterprise is a person's act; a key has no membership to gain",
	"ListJoinableEnterprises":     "discovering joinable teams is a signed-in human action; a key has no VerifiedDomain",
	"JoinEnterpriseByDomain":      "joining an enterprise by domain is a person's act; a key has no membership to gain",
	"RemoveMember":                "self-removal is identity-based, and a key's identity is its creator's",
	"TransferRoot":                "ownership transfer is authorized by being the live root, which a key would borrow",
	"BindMarketplaceRegistration": "committing to a paid agreement must be attributable to a person",
	"SetFormationOverageCap":      "raising the overage limit commits the enterprise to more spend, which must be a person's act",
	"PrepareFormationModel":       "issuing the values that grant access to the enterprise's own account is an administrator's act",
	"SetFormationModel":           "choosing which model reads every conversation the enterprise forms must be a person's act",
	"GetFormationModel":           "the setup values it returns grant access to the enterprise's account, so only a live administrator reads them",
	"RemoveFormationModel":        "changing which model every later formation runs on must be a person's act",
	"CheckFormationModel":         "it spends the enterprise's own model tokens, and its failures describe the enterprise's account",
	"DescribeApprovalByToken":     "a capability token addresses a human approver, not a service",
	"SubmitApprovalDecision":      "a key may request a human decision but never render one",
	"GetApproval":                 "without approval.requests:read only a listed approver reads, and a key is never one",
	"ListApprovals":               "without approval.requests:read the listing is the caller's queue, which a key would borrow from its creator",
	"WaitApproval":                "without approval.requests:read only a listed approver waits, and a key is never one",
	"DescribeOAuthRequest":        "reading a pending OAuth consent request is a signed-in human action",
	"ApproveOAuthRequest":         "approving an OAuth grant must be performed by a signed-in human, never a delegated credential",
	"DenyOAuthRequest":            "denying an OAuth grant must be performed by a signed-in human, never a delegated credential",
	"ListOAuthGrants":             "listing connected OAuth apps is restricted to signed-in human users",
	"RevokeOAuthGrant":            "revoking connected OAuth apps is restricted to signed-in human users",
}

// keySafe: deliberately callable by a key, or unreachable by one. The pre-login
// and provider-driven methods are authmw-exempt — they arrive with NO identity
// injected at all, so ViaAPIKey can never be true for them and a refusal there
// would be dead code rather than protection.
var keySafe = map[string]string{
	"WhoAmI":                         "reports the caller; a key reading its own identity is the point",
	"Logout":                         "the refresh token in the request is the capability, not the caller's role",
	"ListPermissions":                "the catalog is non-sensitive and identical for every caller",
	"StartLogin":                     "authmw-exempt: no identity is injected, so no key can be present",
	"CompleteLogin":                  "authmw-exempt",
	"ExchangeCode":                   "authmw-exempt",
	"StartDeviceLogin":               "authmw-exempt",
	"PollDeviceLogin":                "authmw-exempt",
	"RefreshToken":                   "authmw-exempt",
	"RipplePasswordLogin":            "authmw-exempt",
	"RequestRippleEmailCode":         "authmw-exempt",
	"RegisterOAuthClient":            "authmw-exempt: RFC 7591 dynamic client registration",
	"StartOAuthAuthorization":        "authmw-exempt: initiates browser OAuth authorization",
	"ExchangeOAuthToken":             "authmw-exempt: authenticates via code or refresh token",
	"RevokeOAuthToken":               "authmw-exempt: RFC 7009 token revocation",
	"ListLocations":                  "authmw-exempt; operator topology, identical for every tenant",
	"GetCapabilities":                "authmw-exempt; storage backend capabilities, identical for every tenant",
	"ResolveMarketplaceRegistration": "authmw-exempt: the caller is the marketplace provider, not a user",
}

func TestEveryPermissionFreeMethodIsClassifiedForAPIKeys(t *testing.T) {
	var checked int
	for _, d := range subcmds.ServiceDescs() {
		for _, m := range d.Methods {
			full := "/" + d.ServiceName + "/" + m.MethodName
			if !authz.RequiresNoPermission(full) {
				continue
			}
			checked++
			_, refusing := keyRefusing[m.MethodName]
			_, safe := keySafe[m.MethodName]
			switch {
			case refusing && safe:
				t.Errorf("%s is classified both key-refusing and key-safe", m.MethodName)
			case !refusing && !safe:
				t.Errorf("%s requires no catalog permission, so nothing in the interceptor chain "+
					"limits what an API key may do with it — its authorization lives in the handler or "+
					"nowhere. Decide: does it refuse API keys (add to keyRefusing and implement the "+
					"refusal) or is it deliberately callable by one (add to keySafe with the reason)?",
					m.MethodName)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no permission-free methods found; this guard is checking nothing")
	}
	t.Logf("classified %d permission-free method(s)", checked)
}

// Claiming a method refuses keys is not the same as refusing them. A source scan
// rather than a runtime assertion for the same reason the gateway-handler guard
// uses one: the defect is an ABSENCE, and no request against a handler that never
// got the check can demonstrate the line that was never written.
func TestKeyRefusingHandlersActuallyRefuse(t *testing.T) {
	var src strings.Builder
	for _, f := range []string{"auth.go", "domains.go", "approval.go", "billing.go", "formationmodel.go", "oauth.go"} {
		b, err := os.ReadFile("../../jennah/services/" + f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		src.Write(b)
		src.WriteString("\n")
	}
	bodies := handlerBodies(src.String())

	for method, why := range keyRefusing {
		body, ok := bodies[method]
		if !ok {
			t.Errorf("%s is classified key-refusing but no handler for it was found; was it renamed?", method)
			continue
		}
		if !strings.Contains(body, "ViaAPIKey") && !strings.Contains(body, "IsDelegated") {
			t.Errorf("%s is classified key-refusing (%s) but its handler contains no ViaAPIKey or IsDelegated check. "+
				"It requires no catalog permission, so without that check an API key reaches it with "+
				"whatever authority its CREATOR holds", method, why)
		}
	}
}

// handlerBodies maps a method name to the source of the func that implements it,
// for any `func (s *someService) Name(ctx context.Context, ...)` in the input.
func handlerBodies(src string) map[string]string {
	out := map[string]string{}
	const marker = "\nfunc (s *"
	for i := strings.Index(src, marker); i >= 0; {
		rest := src[i+1:]
		end := strings.Index(rest, marker)
		body := rest
		if end >= 0 {
			body = rest[:end]
		}
		// "func (s *service) TransferRoot(ctx ..." -> "TransferRoot"
		if p := strings.Index(body, ") "); p >= 0 {
			if q := strings.Index(body[p+2:], "("); q >= 0 {
				out[body[p+2:p+2+q]] = body
			}
		}
		if end < 0 {
			break
		}
		i = i + 1 + end
	}
	return out
}
