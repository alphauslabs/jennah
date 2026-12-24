package authmw_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jennah/subcmds"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authmw"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/token"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const testAudience = "jennah"

func testSigner(t *testing.T) *token.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	s, err := token.NewSigner(pemKey, "https://jennah.example.com", testAudience, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// invoker runs an interceptor against a recording handler and reports whether
// the handler was reached and the identity it saw.
type invoker struct {
	interceptor grpc.UnaryServerInterceptor
	called      bool
	gotID       *authctx.Identity
}

func (iv *invoker) run(ctx context.Context, method string) error {
	iv.called, iv.gotID = false, nil
	handler := func(ctx context.Context, _ any) (any, error) {
		iv.called = true
		iv.gotID, _ = authctx.From(ctx)
		return "ok", nil
	}
	_, err := iv.interceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, handler)
	return err
}

func bearerIncoming(tok string) context.Context {
	return metadata.NewIncomingContext(context.Background(),
		metadata.Pairs("authorization", "Bearer "+tok))
}

func TestUnaryInterceptor_MissingToken(t *testing.T) {
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
	err := iv.run(context.Background(), authpb.AuthService_WhoAmI_FullMethodName)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
	if iv.called {
		t.Fatal("handler must not run when auth fails")
	}
}

func TestUnaryInterceptor_InvalidToken(t *testing.T) {
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
	err := iv.run(bearerIncoming("garbage"), authpb.AuthService_WhoAmI_FullMethodName)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
	if iv.called {
		t.Fatal("handler must not run when auth fails")
	}
}

func TestUnaryInterceptor_ValidTokenInjectsIdentity(t *testing.T) {
	signer := testSigner(t)
	iv := &invoker{interceptor: authmw.UnaryInterceptor(signer, nil)}
	tok, err := signer.Mint("user-9", "x@y.com", "google", "ent-42", "trial", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := iv.run(bearerIncoming(tok), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !iv.called {
		t.Fatal("handler should run for a valid token")
	}
	if iv.gotID == nil || iv.gotID.UserID != "user-9" || iv.gotID.Provider != "google" || iv.gotID.EnterpriseID != "ent-42" {
		t.Fatalf("identity not injected correctly: %+v", iv.gotID)
	}
	if iv.gotID.APIKeyID != "" {
		t.Fatalf("a user token must carry no API key id, got %q", iv.gotID.APIKeyID)
	}
}

// A paid-tier enterprise must yield a paid-tier identity on BOTH credential
// paths, or a paying customer is entitled as a trial user. The JWT path carries
// the tier in its claims; the key path joins it from the enterprise row. Before
// this change both sites hardcoded the trial tier, so these two tests are the
// regression guard for the whole point of persisting a tier.
func TestUnaryInterceptor_PaidTierViaJWT(t *testing.T) {
	signer := testSigner(t)
	iv := &invoker{interceptor: authmw.UnaryInterceptor(signer, nil)}
	tok, err := signer.Mint("user-9", "x@y.com", "google", "ent-42", string(entitlements.TierPro), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := iv.run(bearerIncoming(tok), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if iv.gotID == nil || iv.gotID.Tier != string(entitlements.TierPro) {
		t.Fatalf("want tier=%q, got %+v", entitlements.TierPro, iv.gotID)
	}
}

func TestUnaryInterceptor_PaidTierViaAPIKey(t *testing.T) {
	raw := token.APIKeyPrefix + "paid-secret"
	rk := &authstore.ResolvedAPIKey{KeyID: "key-2", EnterpriseID: "ent-8", CreatedByUserID: "user-4",
		Tier: entitlements.TierEnterprise}
	res := &fakeResolver{
		byHash:  map[string]*authstore.ResolvedAPIKey{token.HashAPIKey(raw): rk},
		touched: make(chan string, 1),
	}
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), res)}
	if err := iv.run(bearerIncoming(raw), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if iv.gotID == nil || iv.gotID.Tier != string(entitlements.TierEnterprise) {
		t.Fatalf("want tier=%q, got %+v", entitlements.TierEnterprise, iv.gotID)
	}
	if !iv.gotID.ViaAPIKey {
		t.Fatal("key path must mark the credential type")
	}
}

// A tier change invalidates the enterprise's outstanding access tokens, so a
// client running on a pre-change token is told to refresh rather than continuing at
// its old tier until the token expires. Invalidation must be scoped to the affected
// enterprise: a token for a different enterprise is untouched, which is what keeps
// a user's other memberships working.
func TestUnaryInterceptor_TierChangeSupersedesAccessToken(t *testing.T) {
	signer := testSigner(t)
	res := &fakeResolver{touched: make(chan string, 1), invalidBefore: map[string]time.Time{}}
	iv := &invoker{interceptor: authmw.UnaryInterceptor(signer, res)}

	mint := func(t *testing.T, ent, tier string) string {
		t.Helper()
		tok, err := signer.Mint("user-1", "a@b.com", "google", ent, tier, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	// A token in hand, then the enterprise changes tier: the watermark lands after
	// the token was issued, so the token is superseded.
	preChange := mint(t, "ent-upgraded", string(entitlements.TierTrial))
	res.invalidBefore["ent-upgraded"] = time.Now().Add(time.Minute)
	if got := status.Code(iv.run(bearerIncoming(preChange), authpb.AuthService_WhoAmI_FullMethodName)); got != codes.Unauthenticated {
		t.Fatalf("pre-change token: want Unauthenticated so the client refreshes, got %v", got)
	}
	if iv.called {
		t.Fatal("handler must not run on a superseded token")
	}

	// The user's OTHER enterprise has no watermark of its own, so a token for it
	// minted at the same time still works: invalidation is enterprise-scoped, and a
	// tier change in one membership does not interrupt another.
	if err := iv.run(bearerIncoming(mint(t, "ent-other", string(entitlements.TierTrial))),
		authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("a tier change in one enterprise must not interrupt another: %v", err)
	}
	if !iv.called {
		t.Fatal("handler should run for the unaffected enterprise")
	}

	// What RefreshToken produces: a token issued after the change, carrying the new
	// tier. It is accepted, and no re-authentication was involved — the refresh token
	// itself was never touched by the invalidation.
	res.invalidBefore["ent-upgraded"] = time.Now().Add(-time.Minute)
	postChange := mint(t, "ent-upgraded", string(entitlements.TierPro))
	if err := iv.run(bearerIncoming(postChange), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("post-change token should be accepted: %v", err)
	}
	if !iv.called || iv.gotID.Tier != string(entitlements.TierPro) {
		t.Fatalf("refreshed token should carry the new tier: called=%v id=%+v", iv.called, iv.gotID)
	}
}

// The API-key path is not subject to invalidation: a key carries no issue time and
// joins the tier from the enterprise row on every request, so it is never stale.
// The watermark must not accidentally lock keys out.
func TestUnaryInterceptor_APIKeyUnaffectedByInvalidation(t *testing.T) {
	raw := token.APIKeyPrefix + "still-valid"
	res := &fakeResolver{
		byHash: map[string]*authstore.ResolvedAPIKey{
			token.HashAPIKey(raw): {KeyID: "k9", EnterpriseID: "ent-upgraded", CreatedByUserID: "u1",
				Tier: entitlements.TierPro},
		},
		touched:       make(chan string, 1),
		invalidBefore: map[string]time.Time{"ent-upgraded": time.Now().Add(time.Hour)},
	}
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), res)}
	if err := iv.run(bearerIncoming(raw), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("API key must not be superseded by a tier change: %v", err)
	}
	if !iv.called || iv.gotID.Tier != string(entitlements.TierPro) {
		t.Fatalf("key should resolve at the current tier: called=%v id=%+v", iv.called, iv.gotID)
	}
}

func TestUnaryInterceptor_AllowlistedMethodBypasses(t *testing.T) {
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
	// No token on an allowlisted pre-login RPC: must reach the handler.
	if err := iv.run(context.Background(), authpb.AuthService_RefreshToken_FullMethodName); err != nil {
		t.Fatalf("allowlisted method should bypass auth, got %v", err)
	}
	if !iv.called {
		t.Fatal("handler should run for an allowlisted method")
	}
}

func TestUnaryInterceptor_ExchangeCodeBypasses(t *testing.T) {
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
	// ExchangeCode is pre-login (the one-time code is the credential): no bearer,
	// but it must reach the handler.
	if err := iv.run(context.Background(), authpb.AuthService_ExchangeCode_FullMethodName); err != nil {
		t.Fatalf("ExchangeCode should bypass auth, got %v", err)
	}
	if !iv.called {
		t.Fatal("handler should run for the allowlisted ExchangeCode method")
	}
}

func TestUnaryInterceptor_ListLocationsBypasses(t *testing.T) {
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
	// ListLocations is public discovery (operator topology, no tenant data): no
	// bearer, but it must reach the handler. It replaced AgentService.ListRegions,
	// and the bypass has to move with it or a pre-login location picker breaks.
	if err := iv.run(context.Background(), platformpb.PlatformService_ListLocations_FullMethodName); err != nil {
		t.Fatalf("ListLocations should bypass auth, got %v", err)
	}
	if !iv.called {
		t.Fatal("handler should run for the allowlisted ListLocations method")
	}
}

// The load balancer's probe carries no credential and cannot be given one. If
// this bypass is ever removed, every instance fails its gRPC health check, the
// backend drains to empty, and the public gRPC endpoint goes dark — a failure that
// presents as a load-balancer or protocol problem rather than as an auth change,
// which is why it is pinned here.
func TestUnaryInterceptor_HealthProbeBypasses(t *testing.T) {
	for _, m := range []string{
		healthpb.Health_Check_FullMethodName,
		healthpb.Health_List_FullMethodName,
		healthpb.Health_Watch_FullMethodName,
	} {
		iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
		if err := iv.run(context.Background(), m); err != nil {
			t.Fatalf("%s should bypass auth, got %v", m, err)
		}
		if !iv.called {
			t.Fatalf("handler should run for the allowlisted method %s", m)
		}
		if iv.gotID != nil {
			t.Fatalf("%s must inject no caller identity, got %+v", m, iv.gotID)
		}
	}
}

// The explicit test above pins today's intent; this one keeps the two lists tied
// together. A service registered outside ServiceDescs is served but governed by
// none of the coverage guards, so if a second one is ever added, its methods must
// reach the allowlist in the same commit or its probes fail closed.
func TestInfraServiceMethodsAreReachable(t *testing.T) {
	descs := subcmds.InfraServiceDescs()
	if len(descs) == 0 {
		t.Fatal("no infra services to enumerate; this guard would pass vacuously")
	}
	var unary, streams int
	for _, d := range descs {
		if len(d.Methods)+len(d.Streams) == 0 {
			t.Errorf("infra service %s declares no methods", d.ServiceName)
		}
		// Unary infra methods traverse the unary chain, so they must be on the
		// bearer-token allowlist or every call is rejected.
		for _, m := range d.Methods {
			full := "/" + d.ServiceName + "/" + m.MethodName
			iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
			if err := iv.run(context.Background(), full); err != nil {
				t.Errorf("%s is served outside ServiceDescs but not allowlisted: %v", full, err)
				continue
			}
			if !iv.called {
				t.Errorf("handler should run for infra method %s", full)
			}
			unary++
		}
		// Streaming infra methods never reach the unary chain at all. What decides
		// whether they are served is the stream gate, so that is what this asserts —
		// checking the unary allowlist for them would be testing a code path they
		// cannot take.
		for _, sm := range d.Streams {
			full := "/" + d.ServiceName + "/" + sm.StreamName
			if err := runStream(authmw.StreamInterceptor(infraStreamSet(t)), full); err != nil {
				t.Errorf("infra stream %s is served but refused by the stream gate: %v", full, err)
			}
			streams++
		}
	}
	if unary == 0 || streams == 0 {
		t.Fatalf("expected both unary and streaming infra methods, got unary=%d streams=%d; "+
			"the two halves of this guard cover different code paths", unary, streams)
	}
}

// infraStreamSet is what run.go passes the stream gate: every infra method name.
func infraStreamSet(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, d := range subcmds.InfraServiceDescs() {
		for _, m := range d.Methods {
			out["/"+d.ServiceName+"/"+m.MethodName] = true
		}
		for _, s := range d.Streams {
			out["/"+d.ServiceName+"/"+s.StreamName] = true
		}
	}
	return out
}

func runStream(ic grpc.StreamServerInterceptor, method string) error {
	return ic(nil, nil, &grpc.StreamServerInfo{FullMethod: method},
		func(any, grpc.ServerStream) error { return nil })
}

// THE STREAM GATE IS WHAT KEEPS A STREAMING RPC FROM SHIPPING UNGOVERNED.
//
// The whole interceptor chain is unary-only, so a streaming method reaches its
// handler authenticated by nothing and authorized by nothing. Every completeness
// guard in the tree enumerates unary methods and rejects streams in ServiceDescs
// for exactly that reason. Now that infrastructure services have made the
// streaming path real, this is what stops the next stream inheriting it silently.
func TestStreamGateRefusesEverythingButInfra(t *testing.T) {
	gate := authmw.StreamInterceptor(infraStreamSet(t))
	for _, m := range []string{
		"/jennahapi.agent.v1.MemoryService/StreamMemory",
		"/jennahapi.auth.v1.AuthService/WhoAmI",
		"/grpc.reflection.v1.NotTheRealService/ServerReflectionInfo",
	} {
		err := runStream(gate, m)
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("stream %s: got %v, want Unimplemented — an unlisted streaming method must be "+
				"refused, not served past a chain that cannot govern it", err, m)
		}
	}
}

// A nil set refuses everything rather than allowing everything: a gate that fails
// open is worse than no gate, because it reads like protection.
func TestStreamGateWithNoAllowlistRefusesAll(t *testing.T) {
	if err := runStream(authmw.StreamInterceptor(nil), "/grpc.health.v1.Health/Watch"); status.Code(err) != codes.Unimplemented {
		t.Errorf("nil allowlist: got %v, want Unimplemented", err)
	}
}

func TestUnaryInterceptor_NilVerifierDisablesEnforcement(t *testing.T) {
	iv := &invoker{interceptor: authmw.UnaryInterceptor(nil, nil)}
	// Protected method, no token, and neither verifier nor keys => enforcement off.
	if err := iv.run(context.Background(), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("nil verifier and keys should disable enforcement, got %v", err)
	}
	if !iv.called {
		t.Fatal("handler should run when enforcement is disabled")
	}
}

func TestUnaryInterceptor_APIKeyOnlyWithoutVerifier(t *testing.T) {
	raw, hash, _, err := token.NewAPIKey()
	if err != nil {
		t.Fatalf("NewAPIKey: %v", err)
	}
	res := &fakeResolver{
		byHash: map[string]*authstore.ResolvedAPIKey{
			hash: {
				KeyID:           "key-1",
				EnterpriseID:    "ent-1",
				CreatedByUserID: "usr-1",
			},
		},
		touched: make(chan string, 1),
	}

	// Valid jennah_sk_ key succeeds even when JWT verifier is nil.
	iv := &invoker{interceptor: authmw.UnaryInterceptor(nil, res)}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+raw))
	if err := iv.run(ctx, authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("API key auth without verifier failed: %v", err)
	}
	if !iv.called || iv.gotID == nil || !iv.gotID.ViaAPIKey || iv.gotID.EnterpriseID != "ent-1" {
		t.Fatalf("unexpected identity: called=%v id=%+v", iv.called, iv.gotID)
	}

	// Non-API-key JWT fails closed cleanly when verifier is nil.
	iv2 := &invoker{interceptor: authmw.UnaryInterceptor(nil, res)}
	jwtCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer eyJhbGciOiJFZERTQSJ9.e30.sig"))
	if err := iv2.run(jwtCtx, authpb.AuthService_WhoAmI_FullMethodName); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("JWT without verifier: got %v, want Unauthenticated", err)
	}

	// Missing credential fails closed cleanly when keys resolver is wired.
	iv3 := &invoker{interceptor: authmw.UnaryInterceptor(nil, res)}
	if err := iv3.run(context.Background(), authpb.AuthService_WhoAmI_FullMethodName); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing bearer with keys resolver: got %v, want Unauthenticated", err)
	}
}

// fakeResolver is a stand-in APIKeyResolver: it maps a key hash to a resolved
// key (or returns an error), and records touches on a buffered channel so a
// test can await the detached best-effort touch without racing.
type fakeResolver struct {
	byHash  map[string]*authstore.ResolvedAPIKey
	err     error
	touched chan string
	// invalidBefore is the per-enterprise access-token invalidation watermark a tier
	// change stamps; a token for that enterprise issued earlier is superseded.
	invalidBefore map[string]time.Time
}

func (f *fakeResolver) AccessTokenSuperseded(enterpriseID string, issuedAt time.Time) bool {
	wm, ok := f.invalidBefore[enterpriseID]
	if !ok || issuedAt.IsZero() {
		return false
	}
	return issuedAt.Before(wm)
}

func (f *fakeResolver) ResolveAPIKey(_ context.Context, keyHash string, _ time.Time) (*authstore.ResolvedAPIKey, error) {
	if f.err != nil {
		return nil, f.err
	}
	rk, ok := f.byHash[keyHash]
	if !ok {
		return nil, authstore.ErrAPIKeyInvalid
	}
	return rk, nil
}

func (f *fakeResolver) TouchAPIKey(_ context.Context, keyID string) {
	select {
	case f.touched <- keyID:
	default:
	}
}

func TestUnaryInterceptor_ValidAPIKeyInjectsIdentity(t *testing.T) {
	raw := token.APIKeyPrefix + "test-secret"
	rk := &authstore.ResolvedAPIKey{KeyID: "key-1", EnterpriseID: "ent-7", CreatedByUserID: "user-3",
		Tier: entitlements.TierTrial}
	res := &fakeResolver{
		byHash:  map[string]*authstore.ResolvedAPIKey{token.HashAPIKey(raw): rk},
		touched: make(chan string, 1),
	}
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), res)}
	if err := iv.run(bearerIncoming(raw), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !iv.called {
		t.Fatal("handler should run for a valid API key")
	}
	if iv.gotID == nil || iv.gotID.EnterpriseID != "ent-7" || iv.gotID.UserID != "user-3" || !iv.gotID.ViaAPIKey {
		t.Fatalf("api-key identity not injected correctly: %+v", iv.gotID)
	}
	// The key's OWN id, not its creator's user id: formation token usage records
	// this as the caller, and naming the creator would attribute every key's spend
	// to whoever minted it.
	if iv.gotID.APIKeyID != "key-1" {
		t.Fatalf("want APIKeyID=key-1 (the key, not creator user-3), got %q", iv.gotID.APIKeyID)
	}
	// The minting user's role must not leak in; a key is member-equivalent, and
	// the entitlement tier is the one joined from the enterprise row.
	if iv.gotID.Tier != "trial" {
		t.Fatalf("want tier=trial, got %q", iv.gotID.Tier)
	}
	select {
	case got := <-res.touched:
		if got != "key-1" {
			t.Fatalf("touched wrong key: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected the key's use to be recorded (TouchAPIKey)")
	}
}

func TestUnaryInterceptor_InvalidAPIKeyRejected(t *testing.T) {
	// An unknown/revoked/expired key all surface from the store as
	// ErrAPIKeyInvalid; the interceptor maps that to Unauthenticated.
	res := &fakeResolver{err: authstore.ErrAPIKeyInvalid, touched: make(chan string, 1)}
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), res)}
	err := iv.run(bearerIncoming(token.APIKeyPrefix+"nope"), authpb.AuthService_WhoAmI_FullMethodName)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
	if iv.called {
		t.Fatal("handler must not run for an invalid API key")
	}
}

func TestUnaryInterceptor_APIKeyWithNilResolverRejected(t *testing.T) {
	// A jennah_sk_ credential with no resolver wired (dev/no store) is rejected
	// rather than falling through to the JWT path.
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
	err := iv.run(bearerIncoming(token.APIKeyPrefix+"anything"), authpb.AuthService_WhoAmI_FullMethodName)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
	if iv.called {
		t.Fatal("handler must not run when API-key auth is unavailable")
	}
}

// ── Optional auth ────────────────────────────────────────────────────────
//
// The approval decision surface takes EITHER an authenticated caller or none, and
// the distinction from the plain allowlist is the whole point: an allowlisted
// method is passed through without ever looking at a credential, which silently
// DISCARDS one that is present.
//
// These are regression tests for a production failure. Both methods were on the
// plain unauthenticated list, so a member answering an approval from the console
// sent a perfectly valid session, this interceptor skipped it, and the handler saw
// an anonymous caller and returned Unauthenticated. Every existing test passed,
// because the handler tests built their own context and never ran this interceptor.

func TestUnaryInterceptor_OptionalAuthWithoutCredential(t *testing.T) {
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
	// An external approver holding only an emailed capability token: no bearer at
	// all. The handler must be reached, with no identity, so it can authenticate
	// the caller by resolving that token itself.
	for _, m := range []string{
		approvalpb.ApprovalService_SubmitApprovalDecision_FullMethodName,
		approvalpb.ApprovalService_DescribeApprovalByToken_FullMethodName,
	} {
		if err := iv.run(context.Background(), m); err != nil {
			t.Fatalf("%s with no credential: %v, want pass-through", m, err)
		}
		if !iv.called {
			t.Fatalf("%s: handler not reached without a credential", m)
		}
		if iv.gotID != nil {
			t.Errorf("%s: an identity was injected for an anonymous caller: %+v", m, iv.gotID)
		}
	}
}

func TestUnaryInterceptor_OptionalAuthInjectsIdentityWhenPresent(t *testing.T) {
	signer := testSigner(t)
	iv := &invoker{interceptor: authmw.UnaryInterceptor(signer, nil)}
	tok, err := signer.Mint("user-approver", "a@b.com", "google", "ent-1", "trial", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	// A member answering from the console. Their identity IS the authorization, so
	// dropping it makes the signed-in path unreachable.
	if err := iv.run(bearerIncoming(tok), approvalpb.ApprovalService_SubmitApprovalDecision_FullMethodName); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !iv.called {
		t.Fatal("handler should run for a valid token")
	}
	if iv.gotID == nil || iv.gotID.UserID != "user-approver" {
		t.Fatalf("identity not injected on the optional-auth path: %+v", iv.gotID)
	}
}

// Exemption from REQUIRING a credential is not exemption from CHECKING one. A
// bearer that is present and invalid is rejected rather than ignored: silently
// falling back to the anonymous path would make an expired console session present
// itself as a bad approval link, sending the approver to fix the wrong thing.
func TestUnaryInterceptor_OptionalAuthRejectsBadCredential(t *testing.T) {
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), nil)}
	err := iv.run(bearerIncoming("not-a-jwt"), approvalpb.ApprovalService_SubmitApprovalDecision_FullMethodName)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("invalid bearer on an optional-auth method = %v, want Unauthenticated", err)
	}
	if iv.called {
		t.Error("handler ran with an unverified credential")
	}
}

// An API-key principal must ARRIVE at the handler on this path, or the rule that a
// key may never decide an approval cannot be enforced: detecting a key requires an
// identity to inspect. This is the second half of the same production failure.
func TestUnaryInterceptor_OptionalAuthInjectsAPIKeyIdentity(t *testing.T) {
	raw := token.APIKeyPrefix + "approver-key"
	keys := &fakeResolver{
		byHash: map[string]*authstore.ResolvedAPIKey{
			token.HashAPIKey(raw): {
				KeyID: "k1", EnterpriseID: "ent-1", CreatedByUserID: "u1",
				Tier: entitlements.TierTrial,
			},
		},
		touched: make(chan string, 1),
	}
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), keys)}
	if err := iv.run(bearerIncoming(raw),
		approvalpb.ApprovalService_SubmitApprovalDecision_FullMethodName); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if iv.gotID == nil || !iv.gotID.ViaAPIKey {
		t.Fatalf("api-key identity not injected, so the handler cannot refuse a key: %+v", iv.gotID)
	}
}

// activityResolver is a fakeResolver that also records enterprise activity.
type activityResolver struct {
	fakeResolver
	active chan string
}

func (a *activityResolver) TouchEnterprise(_ context.Context, enterpriseID string) {
	select {
	case a.active <- enterpriseID:
	default:
	}
}

// Both credential paths record the caller's enterprise as active, off the request
// path (add-free-tier): an API key and a JWT alike.
func TestUnaryInterceptor_RecordsEnterpriseActivity(t *testing.T) {
	signer := testSigner(t)
	raw := token.APIKeyPrefix + "activity-secret"
	res := &activityResolver{
		fakeResolver: fakeResolver{
			byHash: map[string]*authstore.ResolvedAPIKey{token.HashAPIKey(raw): {
				KeyID: "key-a", EnterpriseID: "ent-key", CreatedByUserID: "u", Tier: entitlements.TierFree}},
			touched:       make(chan string, 1),
			invalidBefore: map[string]time.Time{},
		},
		active: make(chan string, 4),
	}
	iv := &invoker{interceptor: authmw.UnaryInterceptor(signer, res)}
	await := func(want string) {
		t.Helper()
		select {
		case got := <-res.active:
			if got != want {
				t.Fatalf("recorded activity for %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no activity recorded for %q", want)
		}
	}
	if err := iv.run(bearerIncoming(raw), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatal(err)
	}
	await("ent-key")
	tok, err := signer.Mint("user-1", "x@y.com", "google", "ent-jwt", "free", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := iv.run(bearerIncoming(tok), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatal(err)
	}
	await("ent-jwt")
	// A failed authentication records nothing.
	_ = iv.run(bearerIncoming("garbage"), authpb.AuthService_WhoAmI_FullMethodName)
	select {
	case got := <-res.active:
		t.Fatalf("a failed authentication recorded activity for %q", got)
	case <-time.After(100 * time.Millisecond):
	}
}

type oauthFakeResolver struct {
	fakeResolver
	byOAuth map[string]*authstore.ResolvedOAuthAccessToken
	touched chan string
}

func (o *oauthFakeResolver) ResolveOAuthAccessToken(_ context.Context, hash string, _ time.Time) (*authstore.ResolvedOAuthAccessToken, error) {
	if r, ok := o.byOAuth[hash]; ok {
		return r, nil
	}
	return nil, authstore.ErrOAuthTokenInvalid
}

func (o *oauthFakeResolver) TouchOAuthGrant(_ context.Context, grantID string) {
	select {
	case o.touched <- grantID:
	default:
	}
}

func TestUnaryInterceptor_OAuthAccessToken(t *testing.T) {
	raw := token.OAuthAccessPrefix + "secret-token-value"
	res := &oauthFakeResolver{
		fakeResolver: fakeResolver{invalidBefore: map[string]time.Time{}},
		byOAuth: map[string]*authstore.ResolvedOAuthAccessToken{
			token.HashOAuthAccessToken(raw): {
				Grant: &authstore.OAuthGrant{
					GrantID:        "grant-1",
					UserID:         "user-9",
					EnterpriseID:   "ent-9",
					Scopes:         []string{"agent.agents:read", "agent.memory:read"},
					AgentSelectors: []string{"support.bot-01"},
				},
				Tier: entitlements.TierPro,
			},
		},
		touched: make(chan string, 1),
	}
	iv := &invoker{interceptor: authmw.UnaryInterceptor(testSigner(t), res)}
	if err := iv.run(bearerIncoming(raw), authpb.AuthService_WhoAmI_FullMethodName); err != nil {
		t.Fatalf("valid oauth token failed: %v", err)
	}
	if iv.gotID == nil || !iv.gotID.ViaOAuth || !iv.gotID.IsDelegated() || iv.gotID.ViaAPIKey {
		t.Fatalf("unexpected oauth identity: %+v", iv.gotID)
	}
	if iv.gotID.OAuthGrantID != "grant-1" || iv.gotID.UserID != "user-9" || iv.gotID.EnterpriseID != "ent-9" || iv.gotID.Tier != "pro" {
		t.Fatalf("oauth identity fields mismatch: %+v", iv.gotID)
	}
	select {
	case gid := <-res.touched:
		if gid != "grant-1" {
			t.Fatalf("touched grant = %q, want grant-1", gid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected TouchOAuthGrant call")
	}

	// Unknown OAuth token returns Unauthenticated.
	err := iv.run(bearerIncoming(token.OAuthAccessPrefix+"missing"), authpb.AuthService_WhoAmI_FullMethodName)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unknown oauth token err = %v, want Unauthenticated", err)
	}
}
