package gateway

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type fakeTokens struct {
	mu       sync.Mutex
	byHash   map[string]gatewaystore.GatewayToken
	err      error
	lookups  int
	onLookup func()
	touches  chan string
}

func (f *fakeTokens) GetTokenByHash(_ context.Context, hash string) (gatewaystore.GatewayToken, error) {
	f.mu.Lock()
	f.lookups++
	tok, ok := f.byHash[hash]
	err, hook := f.err, f.onLookup
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return gatewaystore.GatewayToken{}, err
	}
	if !ok {
		return gatewaystore.GatewayToken{}, gatewaystore.ErrTokenNotFound
	}
	return tok, nil
}

func (f *fakeTokens) TouchToken(_ context.Context, ent, id string, _ time.Time) error {
	f.touches <- ent + "/" + id
	return nil
}

func (f *fakeTokens) revoke(raw string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok := f.byHash[token.HashGatewayToken(raw)]
	tok.RevokedAt = at
	f.byHash[token.HashGatewayToken(raw)] = tok
}

func (f *fakeTokens) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

// newFakeTokens mints one token per "enterprise/tokenID" and returns the raw
// secrets in the same order.
func newFakeTokens(t *testing.T, ids ...string) (*fakeTokens, []string) {
	t.Helper()
	f := &fakeTokens{byHash: map[string]gatewaystore.GatewayToken{}, touches: make(chan string, 100)}
	var raws []string
	for _, id := range ids {
		raw, hash, last4, err := token.GenerateGatewayToken()
		if err != nil {
			t.Fatal(err)
		}
		ent, tokID, _ := strings.Cut(id, "/")
		f.byHash[hash] = gatewaystore.GatewayToken{EnterpriseID: ent, TokenID: tokID, TokenHash: hash, Last4: last4}
		raws = append(raws, raw)
	}
	return f, raws
}

func gwCtx(secret string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, secret))
}

func TestGatewayAuthenticatorModes(t *testing.T) {
	tokens, raws := newFakeTokens(t, "ent-a/tok-aws", "/tok-unbound")
	valid, unbound := raws[0], raws[1]
	unknown := token.GatewayTokenPrefix + "never-issued"
	bound := GatewayAuthResult{EnterpriseID: "ent-a", TokenID: "tok-aws", Kind: gatewaystore.TokenKindGateway}

	for _, tc := range []struct {
		name   string
		cfg    GatewayAuthConfig
		secret string
		want   GatewayAuthResult
		code   codes.Code
	}{
		{"local dev, no credential", GatewayAuthConfig{Tokens: tokens}, "", GatewayAuthResult{}, codes.OK},
		{"local dev, unknown token is still refused", GatewayAuthConfig{Tokens: tokens}, unknown, GatewayAuthResult{}, codes.Unauthenticated},
		{"token", GatewayAuthConfig{Tokens: tokens}, valid, bound, codes.OK},
		{"token without a store", GatewayAuthConfig{}, valid, GatewayAuthResult{}, codes.Unauthenticated},
		{"token without an enterprise", GatewayAuthConfig{Tokens: tokens}, unbound, GatewayAuthResult{}, codes.Unauthenticated},
		{"requireAuth, no credential", GatewayAuthConfig{Tokens: tokens, RequireAuth: true}, "", GatewayAuthResult{}, codes.Unauthenticated},
		{"requireAuth, wrong credential", GatewayAuthConfig{Tokens: tokens, RequireAuth: true}, "nope", GatewayAuthResult{}, codes.Unauthenticated},
		{"requireAuth, token", GatewayAuthConfig{Tokens: tokens, RequireAuth: true}, valid, bound, codes.OK},
		{"shared secret", GatewayAuthConfig{Tokens: tokens, SharedSecret: "op"}, "op", GatewayAuthResult{}, codes.OK},
		{"shared secret, no credential", GatewayAuthConfig{Tokens: tokens, SharedSecret: "op"}, "", GatewayAuthResult{}, codes.Unauthenticated},
		{"shared secret, wrong credential", GatewayAuthConfig{Tokens: tokens, SharedSecret: "op"}, "no", GatewayAuthResult{}, codes.Unauthenticated},
		{"shared secret set, token", GatewayAuthConfig{Tokens: tokens, SharedSecret: "op"}, valid, bound, codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewGatewayAuthenticator(tc.cfg).Authenticate(gwCtx(tc.secret))
			if status.Code(err) != tc.code || got != tc.want {
				t.Fatalf("Authenticate = (%+v, %v), want (%+v, %s)", got, err, tc.want, tc.code)
			}
		})
	}

	a := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true})
	if _, err := a.Authenticate(context.Background()); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no metadata err = %v, want Unauthenticated", err)
	}
}

func TestGatewayAuthenticatorCacheAndRevocation(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-1", "ent-a/tok-2")
	a := NewGatewayAuthenticator(GatewayAuthConfig{Tokens: tokens, Now: func() time.Time { return now }})
	check := func(step, raw string, want codes.Code, wantLookups int) {
		t.Helper()
		if _, err := a.Authenticate(gwCtx(raw)); status.Code(err) != want {
			t.Fatalf("%s: err = %v, want %s", step, err, want)
		}
		if n := tokens.lookupCount(); n != wantLookups {
			t.Fatalf("%s: lookups = %d, want %d", step, n, wantLookups)
		}
	}

	check("first use", raws[0], codes.OK, 1)
	check("cached", raws[0], codes.OK, 1)
	check("second token", raws[1], codes.OK, 2)

	// Revoked on this node: refused at once, and other tokens keep their entry.
	tokens.revoke(raws[0], now)
	a.InvalidateToken("ent-a", "tok-1")
	check("revoked here", raws[0], codes.Unauthenticated, 3)
	check("refusal is cached", raws[0], codes.Unauthenticated, 3)
	check("other token unaffected", raws[1], codes.OK, 3)

	// Revoked on another node: still trusted until the TTL lapses, then refused.
	tokens.revoke(raws[1], now)
	now = now.Add(defaultGatewayTokenCacheTTL - time.Millisecond)
	check("within TTL", raws[1], codes.OK, 3)
	now = now.Add(time.Millisecond)
	check("after TTL", raws[1], codes.Unauthenticated, 4)
}

func TestGatewayAuthenticatorStoreOutageIsNotCached(t *testing.T) {
	tokens, raws := newFakeTokens(t, "ent-a/tok-1")
	tokens.err = errors.New("database down")
	a := NewGatewayAuthenticator(GatewayAuthConfig{Tokens: tokens})
	if _, err := a.Authenticate(gwCtx(raws[0])); status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), "database down") {
		t.Fatalf("outage err = %v, want Unavailable without the cause", err)
	}
	tokens.mu.Lock()
	tokens.err = nil
	tokens.mu.Unlock()
	if _, err := a.Authenticate(gwCtx(raws[0])); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
}

// A lookup that read the token just before its revocation must not put it back
// in the cache after InvalidateToken ran.
func TestGatewayAuthenticatorRevocationDuringLookup(t *testing.T) {
	tokens, raws := newFakeTokens(t, "ent-a/tok-1")
	a := NewGatewayAuthenticator(GatewayAuthConfig{Tokens: tokens})
	tokens.onLookup = func() {
		tokens.revoke(raws[0], time.Now())
		a.InvalidateToken("ent-a", "tok-1")
	}
	if _, err := a.Authenticate(gwCtx(raws[0])); err != nil {
		t.Fatalf("call that raced the revocation: %v", err)
	}
	if _, err := a.Authenticate(gwCtx(raws[0])); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("next call err = %v, want Unauthenticated", err)
	}
}

func TestGatewayAuthenticatorUnknownTokensDoNotEvictValidOnes(t *testing.T) {
	tokens, raws := newFakeTokens(t, "ent-a/tok-1")
	a := NewGatewayAuthenticator(GatewayAuthConfig{Tokens: tokens})
	if _, err := a.Authenticate(gwCtx(raws[0])); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= defaultGatewayTokenCacheSize; i++ {
		_, _ = a.Authenticate(gwCtx(token.GatewayTokenPrefix + time.Duration(i).String()))
	}
	before := tokens.lookupCount()
	if _, err := a.Authenticate(gwCtx(raws[0])); err != nil || tokens.lookupCount() != before {
		t.Fatalf("valid token was evicted: err=%v lookups %d -> %d", err, before, tokens.lookupCount())
	}
}

func TestGatewayAuthenticatorTouchIsCoalesced(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-1", "ent-a/tok-recent")
	recentHash := token.HashGatewayToken(raws[1])
	recent := tokens.byHash[recentHash]
	recent.LastUsedAt = now.Add(-time.Minute) // another node just wrote it
	tokens.byHash[recentHash] = recent
	a := NewGatewayAuthenticator(GatewayAuthConfig{Tokens: tokens, Now: func() time.Time { return now }})

	use := func(raw string) {
		t.Helper()
		if _, err := a.Authenticate(gwCtx(raw)); err != nil {
			t.Fatal(err)
		}
	}
	wantTouch := func() {
		t.Helper()
		select {
		case got := <-tokens.touches:
			if got != "ent-a/tok-1" {
				t.Fatalf("touched %s, want ent-a/tok-1", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("token was not touched")
		}
	}
	use(raws[0])
	wantTouch()
	use(raws[0])
	use(raws[1])
	now = now.Add(gatewayTokenTouchInterval - time.Second)
	use(raws[0])
	now = now.Add(time.Second)
	use(raws[0])
	wantTouch()
	time.Sleep(50 * time.Millisecond)
	// tok-recent is not used again, so any further touch is a coalescing bug.
	if n := len(tokens.touches); n != 0 {
		t.Fatalf("%d extra touches", n)
	}
}

// twoEnterpriseConfig returns a server config whose callers belong to ent-a and
// ent-b, plus their raw keys.
func twoEnterpriseConfig(t *testing.T, st gatewaystore.Backend, auth *GatewayAuthenticator) (Config, string, string) {
	t.Helper()
	rawA, rawB := token.APIKeyPrefix+"caller-a", token.APIKeyPrefix+"caller-b"
	keys := &fakeKeys{
		byHash: map[string]*authstore.ResolvedAPIKey{
			token.HashAPIKey(rawA): {KeyID: "key-a", EnterpriseID: "ent-a", CreatedByUserID: "user-a", Tier: "paid"},
			token.HashAPIKey(rawB): {KeyID: "key-b", EnterpriseID: "ent-b", CreatedByUserID: "user-b", Tier: "paid"},
		},
		roles: map[string]string{"ent-a/user-a": authstore.RoleAdmin, "ent-b/user-b": authstore.RoleAdmin},
	}
	return Config{
		Auth: auth, Signer: testSigner(t), Keys: keys, Roles: keys, Store: st,
		Policy: PolicySet{DefaultEffect: EffectAllow},
	}, rawA, rawB
}

func TestExtAuthzGatewayTokenBindsEnterprise(t *testing.T) {
	st := newMemGatewayStore()
	for _, ent := range []string{"ent-a", "ent-b"} {
		st.policies[ent] = []gatewaystore.Policy{{
			EnterpriseID: ent, PolicyID: ent + "-deny", Enabled: true,
			Effect: gatewaystore.EffectDeny, Models: []string{"denied-*"},
		}}
	}
	tokens, raws := newFakeTokens(t, "ent-a/tok-aws")
	cfg, rawA, rawB := twoEnterpriseConfig(t, st, NewGatewayAuthenticator(GatewayAuthConfig{
		SharedSecret: "op", RequireAuth: true, Tokens: tokens,
	}))
	cfg.MaxRequestsPerMinute = 2
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	call := func(gwSecret, key, model string) (typev3.StatusCode, string) {
		t.Helper()
		// The client tries to name another gateway; only the credential counts.
		resp, err := srv.Check(gwCtx(gwSecret), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + key, "x-jennah-gateway-id": "tok-gcp",
		}, `{"model":"`+model+`"}`))
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if d := resp.GetDeniedResponse(); d != nil {
			return d.GetStatus().GetCode(), d.GetBody()
		}
		return typev3.StatusCode_OK, ""
	}

	// Another enterprise's caller, more often than its rate limit allows: refused
	// before any of ent-b's state is read, spent, or written.
	for range 3 {
		code, body := call(raws[0], rawB, "denied-x")
		if code != typev3.StatusCode_Forbidden || !strings.Contains(body, `"enterprise_mismatch"`) || strings.Contains(body, "ent-b") {
			t.Fatalf("cross-enterprise call = %s %s", code, body)
		}
	}
	if st.listCalls != 0 || st.budgetCalls != 0 {
		t.Fatalf("cross-enterprise call read policies %d and budgets %d times", st.listCalls, st.budgetCalls)
	}

	// Its own enterprise's caller is evaluated normally.
	if code, body := call(raws[0], rawA, "fine"); code != typev3.StatusCode_OK {
		t.Fatalf("same-enterprise call = %s %s", code, body)
	}
	if code, body := call(raws[0], rawA, "denied-x"); code != typev3.StatusCode_Forbidden || !strings.Contains(body, "policy_denied") {
		t.Fatalf("same-enterprise denied model = %s %s", code, body)
	}

	// The shared secret still serves every enterprise, and ent-b's rate limit was
	// not spent by the refused calls above.
	if code, body := call("op", rawB, "denied-x"); code != typev3.StatusCode_Forbidden || !strings.Contains(body, "policy_denied") {
		t.Fatalf("shared secret, ent-b = %s %s", code, body)
	}

	srv.Close()
	got := map[string]string{}
	for _, ev := range st.events {
		got[ev.EnterpriseID+"/"+ev.Reason] = ev.GatewayTokenID
	}
	if len(st.events) != 2 || got["ent-a/policy_denied"] != "tok-aws" || got["ent-b/policy_denied"] != "" {
		t.Fatalf("recorded denials = %v (%d events), want ent-a by tok-aws and ent-b unattributed", got, len(st.events))
	}

	if _, err := srv.Check(context.Background(), makeCheckReq("POST", "/", nil, "")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("requireAuth without a credential err = %v, want Unauthenticated", err)
	}
}

func TestOTLPGatewayTokenBindsEnterprise(t *testing.T) {
	tokens, raws := newFakeTokens(t, "ent-a/tok-aws")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "op", Tokens: tokens})
	span := func(id byte, org string) *tracepb.Span {
		return &tracepb.Span{TraceId: []byte{id}, SpanId: []byte{id}, Attributes: []*commonpb.KeyValue{
			strAttr(HeaderOrgID, org), strAttr("gateway_token_id", "tok-gcp"), strAttr("x-jennah-gateway-id", "tok-gcp"),
		}}
	}
	export := func(secret string) ([]gatewaystore.Event, int64, []string) {
		t.Helper()
		st := newMemGatewayStore()
		var updated []string
		rec := NewOTLPReceiver(OTLPConfig{Auth: auth, Store: st, OnUsageUpdated: func(e string) { updated = append(updated, e) }})
		resp, err := rec.Export(gwCtx(secret), &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{span(1, "ent-a"), span(2, "ent-b")}}},
		}}})
		if err != nil {
			t.Fatalf("Export: %v", err)
		}
		return st.events, resp.GetPartialSuccess().GetRejectedSpans(), updated
	}

	events, rejected, updated := export(raws[0])
	if len(events) != 1 || events[0].EnterpriseID != "ent-a" || events[0].GatewayTokenID != "tok-aws" {
		t.Fatalf("token export stored %+v, want one ent-a event from tok-aws", events)
	}
	if rejected != 1 || len(updated) != 1 || updated[0] != "ent-a" {
		t.Fatalf("token export rejected=%d updated=%v, want 1 and [ent-a]", rejected, updated)
	}

	events, rejected, _ = export("op")
	if len(events) != 2 || rejected != 0 || events[0].GatewayTokenID != "" || events[1].GatewayTokenID != "" {
		t.Fatalf("shared secret export stored %+v rejected=%d, want both unattributed", events, rejected)
	}

	// A revocation reaches OTLP through the shared authenticator.
	tokens.revoke(raws[0], time.Now())
	auth.InvalidateToken("ent-a", "tok-aws")
	if _, err := NewOTLPReceiver(OTLPConfig{Auth: auth}).Export(gwCtx(raws[0]), &coltracepb.ExportTraceServiceRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("revoked token err = %v, want Unauthenticated", err)
	}
}

func TestGatewayAuthenticatorBearerAndPrecedence(t *testing.T) {
	tokens, raws := newFakeTokens(t, "ent-a/tok-otlp")
	valid := raws[0]
	bound := GatewayAuthResult{EnterpriseID: "ent-a", TokenID: "tok-otlp", Kind: gatewaystore.TokenKindGateway}
	a := NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "op", RequireAuth: true, Tokens: tokens})

	for _, tc := range []struct {
		name string
		md   metadata.MD
		want GatewayAuthResult
		code codes.Code
	}{
		{"bearer gateway token", metadata.Pairs("authorization", "Bearer "+valid), bound, codes.OK},
		{"bearer lowercase and whitespace", metadata.Pairs("authorization", "  bearer   "+valid+"  "), bound, codes.OK},
		{"bearer shared secret", metadata.Pairs("authorization", "Bearer op"), GatewayAuthResult{}, codes.OK},
		{"header secret wins over invalid bearer", metadata.Pairs(HeaderGatewaySecret, valid, "authorization", "Bearer wrong"), bound, codes.OK},
		{"invalid header secret does not fall back to valid bearer", metadata.Pairs(HeaderGatewaySecret, "wrong", "authorization", "Bearer "+valid), GatewayAuthResult{}, codes.Unauthenticated},
		{"empty header secret falls back to bearer", metadata.Pairs(HeaderGatewaySecret, "", "authorization", "Bearer "+valid), bound, codes.OK},
		{"non-bearer scheme rejected", metadata.Pairs("authorization", "Basic "+valid), GatewayAuthResult{}, codes.Unauthenticated},
		{"empty bearer rejected", metadata.Pairs("authorization", "Bearer   "), GatewayAuthResult{}, codes.Unauthenticated},
		{"missing headers rejected", metadata.MD{}, GatewayAuthResult{}, codes.Unauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := metadata.NewIncomingContext(context.Background(), tc.md)
			got, err := a.Authenticate(ctx)
			if status.Code(err) != tc.code || got != tc.want {
				t.Fatalf("Authenticate = (%+v, %v), want (%+v, %s)", got, err, tc.want, tc.code)
			}
		})
	}
}

func TestGatewayAuthenticatorTokenKindAndExtAuthzScope(t *testing.T) {
	tokens, raws := newFakeTokens(t, "ent-a/tok-gw", "ent-a/tok-otlp")
	gwRaw, otlpRaw := raws[0], raws[1]
	otlpHash := token.HashGatewayToken(otlpRaw)
	otlpTok := tokens.byHash[otlpHash]
	otlpTok.Kind = gatewaystore.TokenKindOTLP
	tokens.byHash[otlpHash] = otlpTok

	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})

	// Empty Kind in storage normalizes to "gateway".
	gotGW, err := auth.Authenticate(gwCtx(gwRaw))
	if err != nil || gotGW.Kind != gatewaystore.TokenKindGateway {
		t.Fatalf("gateway token Authenticate = (%+v, %v), want kind=gateway", gotGW, err)
	}
	gotOTLP, err := auth.Authenticate(gwCtx(otlpRaw))
	if err != nil || gotOTLP.Kind != gatewaystore.TokenKindOTLP {
		t.Fatalf("otlp token Authenticate = (%+v, %v), want kind=otlp", gotOTLP, err)
	}

	// ext_authz rejects OTLP-only tokens with PermissionDenied before evaluating policies.
	srv, err := NewServer(Config{Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if _, err := srv.Check(gwCtx(otlpRaw), nil); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ext_authz with OTLP token err = %v, want PermissionDenied", err)
	}

	// InvalidateToken drops OTLP-kind entries too.
	tokens.revoke(otlpRaw, time.Now())
	auth.InvalidateToken("ent-a", "tok-otlp")
	if _, err := auth.Authenticate(gwCtx(otlpRaw)); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("revoked OTLP token err = %v, want Unauthenticated", err)
	}
}
