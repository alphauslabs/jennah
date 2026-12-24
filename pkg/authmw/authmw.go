// Package authmw is the gRPC auth middleware: a unary interceptor that verifies
// the caller's bearer credential — either a jennah access JWT or an opaque
// API key — injects the resolved caller identity into the context via authctx,
// and enforces an allowlist of methods callable without a credential (the
// pre-login auth RPCs plus non-sensitive discovery such as ListLocations).
package authmw

import (
	"context"
	"errors"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// touchTimeout bounds the detached best-effort LastUsedAt write so a stuck
// Spanner call can't leak the goroutine.
const touchTimeout = 5 * time.Second

// APIKeyResolver validates an opaque API key and records its use. *authstore.Store
// satisfies it. It is separate from the JWT verifier so the interceptor can be
// built without a store (dev / auth-disabled), in which case API-key auth is
// simply unavailable.
type APIKeyResolver interface {
	ResolveAPIKey(ctx context.Context, keyHash string, now time.Time) (*authstore.ResolvedAPIKey, error)
	TouchAPIKey(ctx context.Context, keyID string)
	// AccessTokenSuperseded reports whether an access token for the enterprise
	// issued at issuedAt has been invalidated by a tier change. It is answered from
	// the in-process control-plane cache, never a Spanner read, so honoring an
	// invalidation costs the auth path nothing; see authstore.SetTier. Only the JWT
	// path consults it — an API key carries no issue time and reads the tier from the
	// enterprise row on every request, so it needs no invalidation at all.
	AccessTokenSuperseded(enterpriseID string, issuedAt time.Time) bool
}

// OAuthTokenResolver validates opaque jennah_oat_ OAuth 2.1 access tokens and
// records grant activity. *authstore.Store and postgres.Store satisfy it. It is
// a separate optional interface so existing APIKeyResolver fakes continue to
// compile unchanged.
type OAuthTokenResolver interface {
	ResolveOAuthAccessToken(ctx context.Context, tokenHash string, now time.Time) (*authstore.ResolvedOAuthAccessToken, error)
	TouchOAuthGrant(ctx context.Context, grantID string)
}

// unauthenticatedMethods are full gRPC method names exempt from bearer-token
// auth. Three kinds live here: the pre-login auth RPCs (a caller has no jennah
// token until it logs in), non-sensitive discovery RPCs that expose only
// operator topology identical for every tenant (e.g. ListLocations, so a signup
// or pre-login region picker can enumerate valid regions), and the load
// balancer's health probe. Everything else requires a valid token. Logout and
// WhoAmI are intentionally absent — they require auth. Do NOT add anything here
// that reads tenant-scoped data.
var unauthenticatedMethods = map[string]bool{
	authpb.AuthService_StartLogin_FullMethodName:       true,
	authpb.AuthService_CompleteLogin_FullMethodName:    true,
	authpb.AuthService_ExchangeCode_FullMethodName:     true,
	authpb.AuthService_StartDeviceLogin_FullMethodName: true,
	authpb.AuthService_PollDeviceLogin_FullMethodName:  true,
	authpb.AuthService_RefreshToken_FullMethodName:     true,
	// Ripple sign-in (add-ripple-login): the caller has no jennah token yet.
	authpb.AuthService_RipplePasswordLogin_FullMethodName:    true,
	authpb.AuthService_RequestRippleEmailCode_FullMethodName: true,

	// MCP OAuth 2.1 pre-auth protocol endpoints (add-mcp-oauth).
	authpb.OAuthService_RegisterOAuthClient_FullMethodName:     true,
	authpb.OAuthService_StartOAuthAuthorization_FullMethodName: true,
	authpb.OAuthService_ExchangeOAuthToken_FullMethodName:      true,
	authpb.OAuthService_RevokeOAuthToken_FullMethodName:        true,

	// Non-sensitive discovery: the region allowlist and storage capabilities are
	// operator topology, identical for every enterprise, so they need not sit
	// behind a token.
	platformpb.PlatformService_ListLocations_FullMethodName:   true,
	platformpb.PlatformService_GetCapabilities_FullMethodName: true,

	// Provider-driven: the caller is AWS, not a user. AWS posts the buyer's
	// BROWSER to the public registration endpoint with no cookie and no bearer
	// credential, and the buyer may have no jennah account at all — so requiring a
	// token here is not strict, it is impossible.
	//
	// Exemption from bearer-token auth is NOT exemption from authentication: the
	// method authenticates its caller by exchanging the provider-issued token with
	// AWS, and rejects the request when that exchange fails. It reads no
	// tenant-scoped data and injects no caller identity.
	billingpb.BillingService_ResolveMarketplaceRegistration_FullMethodName: true,

	// The standard gRPC health service, probed by the load balancer to decide
	// whether this instance receives gRPC traffic (see the grpc-transport spec).
	// The prober is Google's frontend, which holds no jennah credential and cannot
	// be given one, so requiring a token here does not harden anything — it makes
	// every instance permanently unhealthy and takes the endpoint down. The service
	// reports only whether this process is serving: no tenant data, no identity.
	healthpb.Health_Check_FullMethodName: true,
	healthpb.Health_List_FullMethodName:  true,
	healthpb.Health_Watch_FullMethodName: true,
}

// StreamInterceptor refuses every streaming RPC except the infrastructure ones
// named in allowed.
//
// It exists because the rest of this chain is UNARY-ONLY. A streaming method does
// not pass through UnaryInterceptor, entitlemw, authorizemw or aclmw — it reaches
// its handler having been authenticated by nothing, authorized by nothing, and
// scoped to nothing. Every completeness guard in the tree enumerates unary methods
// and asserts that ServiceDescs declares no streams, precisely so this situation
// cannot arise for a tenant-facing service.
//
// Infrastructure changed that: health declares Watch, and reflection is nothing
// BUT a stream. Both are safe ungoverned — they carry no tenant data and answer
// identically for every caller — but their presence means the server now has a
// working streaming path, and the next streaming method added would inherit it
// silently. This gate makes that failure loud instead: an unlisted stream is
// refused outright, so a tenant-facing streaming RPC cannot ship ungoverned. When
// one is genuinely wanted, the fix is to give the chain streaming equivalents, not
// to add its name here.
func StreamInterceptor(allowed map[string]bool) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if allowed[info.FullMethod] {
			return handler(srv, ss)
		}
		glog.Errorf("authmw: refusing streaming method %s: the interceptor chain is unary-only, so serving "+
			"it would bypass authentication, entitlement, permission and selector enforcement entirely", info.FullMethod)
		return status.Error(codes.Unimplemented, "streaming RPCs are not supported")
	}
}

// optionalAuthMethods accept EITHER an authenticated caller or none, and must be
// told apart from the list above: an unauthenticated method is passed through
// without ever looking at a credential, which silently DISCARDS one that is
// present.
//
// The approval render and decision surface needs both. An external approver at
// another company holds a capability token and no jennah account, so requiring a
// bearer is impossible; a member answering the same request from the console is
// signed in, and their identity is exactly what authorizes them. Putting these on
// the plain unauthenticated list made the second case unreachable — the console
// sent a valid session, this interceptor skipped it, and the handler saw an
// anonymous caller and refused. It also made the "an API key may never decide"
// rule unenforceable, since detecting a key requires an identity to inspect.
//
// Exemption from REQUIRING a credential is not exemption from CHECKING one. A
// bearer that is present and invalid is rejected here rather than ignored: a
// caller who offered a credential deserves to know it did not verify, and
// silently falling back to the anonymous path would make an expired session look
// like a bad approval link.
var optionalAuthMethods = map[string]bool{
	// Both take the capability token in the request BODY, never a path or query
	// parameter, because the emailed link carries it in a URL fragment — see the
	// approval proto's DescribeApprovalByToken comment. When no bearer is offered,
	// the handler authenticates the caller by resolving that token, and the
	// authority it confers is deliberately tiny: read and decide ONE approval as
	// ONE approver.
	approvalpb.ApprovalService_DescribeApprovalByToken_FullMethodName: true,
	approvalpb.ApprovalService_SubmitApprovalDecision_FullMethodName:  true,
}

// UnaryInterceptor authenticates the bearer credential and injects the caller
// identity into the context for downstream handlers. It accepts two credential
// types on the same "authorization: Bearer" header, branching on the reserved
// API-key prefix: a jennah_sk_ value is validated as an opaque API key (DB
// lookup via keys); anything else is verified as an EdDSA access JWT. Both
// converge on an equivalent authctx.Identity, so downstream interceptors and
// handlers never need to know which credential authenticated the call.
//
// Allowlisted methods pass through untouched. When both verifier and keys are
// nil, enforcement is disabled (dev/no-store). When keys is non-nil without a
// JWT verifier (self-hosted API-key-only mode via 'jennah bootstrap'), jennah_sk_
// API keys authenticate normally while JWT tokens are rejected as unauthenticated.
// A nil keys resolver (no store wired) makes API-key auth unavailable.
func UnaryInterceptor(verifier *token.Signer, keys APIKeyResolver) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if (verifier == nil && keys == nil) || unauthenticatedMethods[info.FullMethod] {
			return handler(ctx, req)
		}
		raw, err := bearerFromContext(ctx)
		if err != nil {
			// No credential offered. For an optional-auth method that is a legitimate
			// caller (a human holding an emailed capability token and no account), so
			// pass through with no identity and let the handler authenticate them.
			if optionalAuthMethods[info.FullMethod] {
				return handler(ctx, req)
			}
			return nil, err
		}
		// A credential WAS offered, so it is verified whichever class the method is
		// in. An optional-auth method does not mean "ignore what you were given".
		id, err := resolveIdentity(ctx, verifier, keys, raw)
		if err != nil {
			return nil, err
		}
		ctx = authctx.With(ctx, id)
		return handler(ctx, req)
	}
}

// ResolveBearer verifies a presented bearer credential (either a jennah_sk_
// opaque API key or an EdDSA access JWT) and returns the resolved caller
// identity, recording activity and checking access-token supersession. Shared
// by the gRPC interceptor and pkg/gateway ext_authz so both paths enforce the
// exact same credential rules.
func ResolveBearer(ctx context.Context, verifier *token.Signer, keys APIKeyResolver, raw string) (*authctx.Identity, error) {
	return resolveIdentity(ctx, verifier, keys, raw)
}

// resolveIdentity verifies one presented bearer credential and maps it to an
// Identity, branching on the reserved API-key prefix. Shared by the
// credential-required and optional-auth paths so the two cannot drift on what
// counts as a valid caller.
func resolveIdentity(ctx context.Context, verifier *token.Signer, keys APIKeyResolver, raw string) (*authctx.Identity, error) {
	var (
		id  *authctx.Identity
		err error
	)
	if strings.HasPrefix(raw, token.APIKeyPrefix) {
		id, err = identityFromAPIKey(ctx, keys, raw)
	} else if strings.HasPrefix(raw, token.OAuthAccessPrefix) {
		id, err = identityFromOAuthAccessToken(ctx, keys, raw)
	} else {
		id, err = identityFromJWT(verifier, raw)
		if err == nil {
			err = checkNotSuperseded(keys, id)
		}
	}
	if err != nil {
		return nil, err
	}
	recordActivity(keys, id.EnterpriseID)
	return id, nil
}

// ActivityRecorder records that an enterprise was active (add-free-tier).
// *authstore.Store satisfies it; a resolver that does not is simply not asked.
type ActivityRecorder interface {
	TouchEnterprise(ctx context.Context, enterpriseID string)
}

// recordActivity notes an authenticated request's enterprise as active, off the
// request path and bounded by touchTimeout, on either credential path. The store
// coalesces, so this is at most a few writes per enterprise per process per day.
func recordActivity(keys APIKeyResolver, enterpriseID string) {
	rec, ok := keys.(ActivityRecorder)
	if !ok || enterpriseID == "" {
		return
	}
	go func() {
		tctx, cancel := context.WithTimeout(context.Background(), touchTimeout)
		defer cancel()
		rec.TouchEnterprise(tctx, enterpriseID)
	}()
}

// identityFromJWT verifies an access token and maps its claims to an Identity.
func identityFromJWT(verifier *token.Signer, raw string) (*authctx.Identity, error) {
	if verifier == nil {
		return nil, status.Error(codes.Unauthenticated, "access token authentication is unavailable")
	}
	claims, err := verifier.Verify(raw)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "invalid access token")
	}
	id := &authctx.Identity{
		UserID:       claims.Subject,
		Email:        claims.Email,
		Provider:     claims.Provider,
		EnterpriseID: claims.EnterpriseID,
		Tier:         claims.Tier,
	}
	if claims.TrialEndsAt != nil {
		id.TrialEndsAt = claims.TrialEndsAt.Time
	}
	if claims.IssuedAt != nil {
		id.IssuedAt = claims.IssuedAt.Time
	}
	return id, nil
}

// checkNotSuperseded rejects an access token that a tier change has invalidated,
// so a client whose enterprise just changed plan re-obtains a token carrying the
// new tier instead of running on the old one until its natural expiry. Unauthenticated
// is the right code: it is the status a client already handles by exchanging its
// refresh token, so the recovery is the motion the console and CLI already make —
// no re-authentication, no new machinery.
//
// With no resolver wired (dev / auth-disabled) there is nothing to consult and the
// token stands.
func checkNotSuperseded(keys APIKeyResolver, id *authctx.Identity) error {
	if keys == nil || id == nil {
		return nil
	}
	if !keys.AccessTokenSuperseded(id.EnterpriseID, id.IssuedAt) {
		return nil
	}
	glog.Infof("authmw: access token superseded by a tier change: user=%s enterprise=%s issued=%s",
		id.UserID, id.EnterpriseID, id.IssuedAt.UTC().Format(time.RFC3339))
	return status.Error(codes.Unauthenticated, "access token superseded; refresh it")
}

// identityFromAPIKey resolves an opaque API key to an Identity equivalent to the
// JWT path's: EnterpriseID and UserID (the minting user, for attribution) come
// from the key row, and the entitlement fields — Tier and TrialEndsAt — are
// joined from the key's enterprise row at validation time, since an opaque key
// carries no claims of its own. That join is what makes the two credential paths
// equivalent: a key on a paid enterprise is entitled as that paid tier. Keys are
// long-lived, so no token refresh could carry a tier for them; the trade-off is
// that a tier change affects key traffic as soon as the row changes, with no TTL
// grace. It records the key's use off the request path (best-effort). ViaAPIKey
// marks the credential type so key-management RPCs can refuse a key acting as an
// admin.
func identityFromAPIKey(ctx context.Context, keys APIKeyResolver, raw string) (*authctx.Identity, error) {
	if keys == nil {
		return nil, status.Error(codes.Unauthenticated, "API key authentication is unavailable")
	}
	rk, err := keys.ResolveAPIKey(ctx, token.HashAPIKey(raw), time.Now())
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "invalid API key")
	}
	// Record last-use out of band: detached context so it survives the response,
	// and in a goroutine so a slow write never adds latency to the call.
	go func(keyID string) {
		tctx, cancel := context.WithTimeout(context.Background(), touchTimeout)
		defer cancel()
		keys.TouchAPIKey(tctx, keyID)
	}(rk.KeyID)
	glog.Infof("authmw: api key key=%s enterprise=%s", rk.KeyID, rk.EnterpriseID)
	return identityFromResolvedKey(rk), nil
}

// identityFromOAuthAccessToken resolves an opaque jennah_oat_ OAuth 2.1 access
// token to a delegated Identity carrying the grant's stored bounds and the
// enterprise's live tier state.
func identityFromOAuthAccessToken(ctx context.Context, keys APIKeyResolver, raw string) (*authctx.Identity, error) {
	oauthKeys, ok := keys.(OAuthTokenResolver)
	if !ok || keys == nil {
		return nil, status.Error(codes.Unauthenticated, "OAuth token authentication is unavailable")
	}
	resolved, err := oauthKeys.ResolveOAuthAccessToken(ctx, token.HashOAuthAccessToken(raw), time.Now())
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "invalid OAuth access token")
	}
	g := resolved.Grant
	go func(grantID string) {
		tctx, cancel := context.WithTimeout(context.Background(), touchTimeout)
		defer cancel()
		oauthKeys.TouchOAuthGrant(tctx, grantID)
	}(g.GrantID)
	glog.Infof("authmw: oauth grant=%s user=%s enterprise=%s", g.GrantID, g.UserID, g.EnterpriseID)
	return &authctx.Identity{
		UserID:           g.UserID,
		EnterpriseID:     g.EnterpriseID,
		Tier:             string(resolved.Tier),
		TrialEndsAt:      resolved.TrialEndsAt,
		ViaOAuth:         true,
		OAuthGrantID:     g.GrantID,
		Scopes:           g.Scopes,
		AgentSelectors:   g.AgentSelectors,
		DatasetSelectors: g.DatasetSelectors,
		SubjectSelectors: g.SubjectSelectors,
	}, nil
}

// identityFromResolvedKey maps a resolved key to the identity a request carries.
// Shared by the request path and IdentityForPrincipal, so a key is the same
// principal whether it presented its secret just now or submitted work earlier.
func identityFromResolvedKey(rk *authstore.ResolvedAPIKey) *authctx.Identity {
	return &authctx.Identity{
		UserID:       rk.CreatedByUserID,
		EnterpriseID: rk.EnterpriseID,
		Tier:         string(rk.Tier),
		TrialEndsAt:  rk.TrialEndsAt,
		ViaAPIKey:    true,
		APIKeyID:     rk.KeyID,
		Scopes:       rk.Scopes,
		// The key's OWN agent reach — never the creating user's. See
		// authorizemw.apiKeyGrant for why an absent set means "no agent".
		AgentSelectors:   rk.AgentSelectors,
		DatasetSelectors: rk.DatasetSelectors,
		SubjectSelectors: rk.SubjectSelectors,
	}
}

// PrincipalResolver re-resolves a principal that authenticated earlier, without
// its credential. *authstore.Store satisfies it.
type PrincipalResolver interface {
	ResolveAPIKeyByID(ctx context.Context, keyID string, now time.Time) (*authstore.ResolvedAPIKey, error)
	EntitlementFor(ctx context.Context, enterpriseID string) (authstore.EnterpriseEntitlement, error)
}

// Principal names who asked for work the platform runs later: the enterprise, the
// user, and the key when the user authenticated with one. It names WHO, never
// what they could do.
type Principal struct {
	EnterpriseID string
	UserID       string
	APIKeyID     string
}

// IdentityForPrincipal rebuilds the identity a principal's request would carry
// NOW (add-remote-mcp). A key is re-resolved by id, so a revoked or expired key
// fails with Unauthenticated and a narrowed one carries its narrowed reach. A user
// carries the enterprise's current tier; the user's permissions and reach are not
// part of an identity and are resolved by the authorization interceptors, as on
// any request, so a user removed from the enterprise is refused there.
//
// The result carries no IssuedAt, because no token was issued: nothing downstream
// treats it as a token that could be superseded.
func IdentityForPrincipal(ctx context.Context, r PrincipalResolver, p Principal) (*authctx.Identity, error) {
	if r == nil {
		return nil, status.Error(codes.Unauthenticated, "principal resolution is unavailable")
	}
	if p.APIKeyID != "" {
		rk, err := r.ResolveAPIKeyByID(ctx, p.APIKeyID, time.Now())
		if errors.Is(err, authstore.ErrAPIKeyInvalid) {
			return nil, status.Error(codes.Unauthenticated, "the API key is no longer valid")
		}
		if err != nil {
			return nil, err
		}
		if rk.EnterpriseID != p.EnterpriseID {
			return nil, status.Error(codes.Unauthenticated, "the API key is no longer valid")
		}
		return identityFromResolvedKey(rk), nil
	}
	if p.UserID == "" || p.EnterpriseID == "" {
		return nil, status.Error(codes.Unauthenticated, "no principal")
	}
	ent, err := r.EntitlementFor(ctx, p.EnterpriseID)
	if spanner.ErrCode(err) == codes.NotFound {
		return nil, status.Error(codes.Unauthenticated, "the enterprise no longer exists")
	}
	if err != nil {
		return nil, err
	}
	return &authctx.Identity{
		UserID:       p.UserID,
		EnterpriseID: p.EnterpriseID,
		Tier:         string(ent.Tier),
		TrialEndsAt:  ent.TrialEndsAt,
	}, nil
}

// bearerFromContext extracts the raw JWT from an "authorization: Bearer <jwt>"
// metadata header.
func bearerFromContext(ctx context.Context) (string, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "missing metadata")
	}
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return "", status.Error(codes.Unauthenticated, "missing authorization header")
	}
	const prefix = "bearer "
	h := vals[0]
	if len(h) < len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", status.Error(codes.Unauthenticated, "authorization must be a Bearer token")
	}
	return strings.TrimSpace(h[len(prefix):]), nil
}
