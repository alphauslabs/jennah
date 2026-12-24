package services

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/token"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type memOAuthStore struct {
	authstore.Backend
	mu        sync.Mutex
	clients   map[string]*authstore.OAuthClient
	requests  map[string]*authstore.OAuthAuthRequest
	byCode    map[string]string
	grants    map[string]*authstore.OAuthGrant
	tokens    map[string]*authstore.OAuthToken
	liveGrant map[string]authz.Grant
}

func newMemOAuthStore() *memOAuthStore {
	return &memOAuthStore{
		clients:   map[string]*authstore.OAuthClient{},
		requests:  map[string]*authstore.OAuthAuthRequest{},
		byCode:    map[string]string{},
		grants:    map[string]*authstore.OAuthGrant{},
		tokens:    map[string]*authstore.OAuthToken{},
		liveGrant: map[string]authz.Grant{},
	}
}

func (m *memOAuthStore) key(userID, entID string) string { return userID + "\x00" + entID }

func (m *memOAuthStore) UserInfo(_ context.Context, userID string) (*authstore.UserInfo, error) {
	return &authstore.UserInfo{Email: userID + "@example.com", EmailVerified: true, Provider: "google"}, nil
}

func (m *memOAuthStore) MembershipsFor(context.Context, string) ([]authstore.Membership, error) {
	return nil, nil
}

func (m *memOAuthStore) ResolveForUser(_ context.Context, userID, entID string) (authz.Grant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.liveGrant[m.key(userID, entID)]
	if !ok {
		return authz.Grant{}, authstore.ErrNotMember
	}
	return g, nil
}

func (m *memOAuthStore) UpsertOAuthClient(_ context.Context, c *authstore.OAuthClient) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *c
	cp.RedirectURIs = append([]string(nil), c.RedirectURIs...)
	m.clients[c.ClientID] = &cp
	return nil
}

func (m *memOAuthStore) GetOAuthClient(_ context.Context, clientID string) (*authstore.OAuthClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clients[clientID]
	if !ok {
		return nil, authstore.ErrOAuthClientNotFound
	}
	cp := *c
	cp.RedirectURIs = append([]string(nil), c.RedirectURIs...)
	return &cp, nil
}

func (m *memOAuthStore) PruneUnusedOAuthClients(_ context.Context, olderThan time.Time, _ int) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for id, c := range m.clients {
		if c.IsCIMD {
			continue
		}
		ref := c.CreatedAt
		if !c.LastUsedAt.IsZero() {
			ref = c.LastUsedAt
		}
		if !ref.Before(olderThan) {
			continue
		}
		used := false
		for _, g := range m.grants {
			if g.ClientID == id {
				used = true
				break
			}
		}
		if !used {
			delete(m.clients, id)
			n++
		}
	}
	return n, nil
}

func (m *memOAuthStore) CreateOAuthAuthRequest(_ context.Context, r *authstore.OAuthAuthRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *r
	m.requests[r.RequestID] = &cp
	return nil
}

func (m *memOAuthStore) GetOAuthAuthRequest(_ context.Context, requestID string) (*authstore.OAuthAuthRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.requests[requestID]
	if !ok {
		return nil, authstore.ErrOAuthRequestNotFound
	}
	cp := *r
	return &cp, nil
}

func (m *memOAuthStore) ApproveOAuthAuthRequest(_ context.Context, requestID string, g *authstore.OAuthGrant, codeHash string, codeExpiresAt, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.requests[requestID]
	if !ok {
		return authstore.ErrOAuthRequestNotFound
	}
	if !r.ConsumedAt.IsZero() || r.CodeHash != "" {
		return authstore.ErrOAuthRequestConsumed
	}
	if !now.Before(r.ExpiresAt) {
		return authstore.ErrOAuthRequestExpired
	}
	gcp := *g
	m.grants[g.GrantID] = &gcp
	r.CodeHash = codeHash
	r.GrantID = g.GrantID
	r.ExpiresAt = codeExpiresAt
	m.byCode[codeHash] = requestID
	return nil
}

func (m *memOAuthStore) DenyOAuthAuthRequest(_ context.Context, requestID string, now time.Time) (*authstore.OAuthAuthRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.requests[requestID]
	if !ok {
		return nil, authstore.ErrOAuthRequestNotFound
	}
	if !r.ConsumedAt.IsZero() || r.CodeHash != "" {
		return nil, authstore.ErrOAuthRequestConsumed
	}
	if !now.Before(r.ExpiresAt) {
		return nil, authstore.ErrOAuthRequestExpired
	}
	r.ConsumedAt = now
	cp := *r
	return &cp, nil
}

func (m *memOAuthStore) revokeGrantLocked(grantID string, now time.Time) {
	if g, ok := m.grants[grantID]; ok && g.RevokedAt.IsZero() {
		g.RevokedAt = now
	}
	for _, t := range m.tokens {
		if t.GrantID == grantID && t.RevokedAt.IsZero() {
			t.RevokedAt = now
		}
	}
}

func (m *memOAuthStore) ConsumeOAuthCode(_ context.Context, codeHash, clientID, redirectURI string, now time.Time) (*authstore.OAuthAuthRequest, *authstore.OAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reqID, ok := m.byCode[codeHash]
	if !ok {
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	r := m.requests[reqID]
	if r.GrantID == "" {
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	if !r.ConsumedAt.IsZero() {
		m.revokeGrantLocked(r.GrantID, now)
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	if !now.Before(r.ExpiresAt) || r.ClientID != clientID || r.RedirectURI != redirectURI {
		r.ConsumedAt = now
		if r.ClientID != clientID || r.RedirectURI != redirectURI {
			m.revokeGrantLocked(r.GrantID, now)
		}
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	g, ok := m.grants[r.GrantID]
	if !ok || !g.RevokedAt.IsZero() {
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	r.ConsumedAt = now
	rcp, gcp := *r, *g
	return &rcp, &gcp, nil
}

func (m *memOAuthStore) IssueOAuthTokens(_ context.Context, access, refresh *authstore.OAuthToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range []*authstore.OAuthToken{access, refresh} {
		if t != nil {
			cp := *t
			m.tokens[t.TokenHash] = &cp
		}
	}
	return nil
}

func (m *memOAuthStore) ResolveOAuthAccessToken(_ context.Context, tokenHash string, now time.Time) (*authstore.ResolvedOAuthAccessToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[tokenHash]
	if !ok || t.Kind != authstore.OAuthTokenKindAccess || !t.RevokedAt.IsZero() || !now.Before(t.ExpiresAt) {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	g, ok := m.grants[t.GrantID]
	if !ok || !g.RevokedAt.IsZero() {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	gcp := *g
	return &authstore.ResolvedOAuthAccessToken{Grant: &gcp, Tier: entitlements.TierPro}, nil
}

func (m *memOAuthStore) TouchOAuthGrant(context.Context, string) {}

func (m *memOAuthStore) RotateOAuthRefreshToken(_ context.Context, oldHash, clientID string, newAccess, newRefresh *authstore.OAuthToken, now time.Time) (*authstore.OAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[oldHash]
	if !ok || t.Kind != authstore.OAuthTokenKindRefresh {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	g, ok := m.grants[t.GrantID]
	if !ok || g.ClientID != clientID {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	if !t.RotatedAt.IsZero() {
		m.revokeGrantLocked(t.GrantID, now)
		return nil, authstore.ErrOAuthTokenReused
	}
	if !t.RevokedAt.IsZero() || !g.RevokedAt.IsZero() || !now.Before(t.ExpiresAt) {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	t.RotatedAt = now
	for _, nt := range []*authstore.OAuthToken{newAccess, newRefresh} {
		if nt != nil {
			nt.GrantID = g.GrantID
			nt.FamilyID = t.FamilyID
			cp := *nt
			m.tokens[nt.TokenHash] = &cp
		}
	}
	gcp := *g
	return &gcp, nil
}

func (m *memOAuthStore) RevokeOAuthToken(_ context.Context, tokenHash string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[tokenHash]
	if !ok {
		return nil
	}
	m.revokeGrantLocked(t.GrantID, now)
	return nil
}

func (m *memOAuthStore) GetOAuthGrant(_ context.Context, grantID string) (*authstore.OAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[grantID]
	if !ok {
		return nil, authstore.ErrOAuthGrantNotFound
	}
	cp := *g
	return &cp, nil
}

func (m *memOAuthStore) ListOAuthGrants(_ context.Context, userID, enterpriseID string, includeEnterprise bool) ([]*authstore.OAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*authstore.OAuthGrant
	for _, g := range m.grants {
		if g.EnterpriseID != enterpriseID {
			continue
		}
		if includeEnterprise || g.UserID == userID {
			cp := *g
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (m *memOAuthStore) RevokeOAuthGrant(_ context.Context, enterpriseID, grantID string, now time.Time) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[grantID]
	if !ok || g.EnterpriseID != enterpriseID {
		return time.Time{}, authstore.ErrOAuthGrantNotFound
	}
	if !g.RevokedAt.IsZero() {
		return g.RevokedAt, nil
	}
	m.revokeGrantLocked(grantID, now)
	return g.RevokedAt, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func errorInfoReason(err error) string {
	st := status.Convert(err)
	for _, d := range st.Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok {
			return ei.Reason
		}
	}
	return ""
}

func newTestOAuthSvc(st *memOAuthStore) *oauthService {
	svc := NewOAuth(context.Background(), &app.Data{AuthStore: st}).(*oauthService)
	svc.now = func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) }
	return svc
}

func TestOAuth_DCRValidation(t *testing.T) {
	st := newMemOAuthStore()
	svc := newTestOAuthSvc(st)
	ctx := context.Background()

	// Valid public client registration.
	reg, err := svc.RegisterOAuthClient(ctx, &authpb.RegisterOAuthClientRequest{
		ClientName:              "Claude",
		RedirectUris:            []string{"https://claude.ai/api/mcp/auth_callback"},
		TokenEndpointAuthMethod: "none",
	})
	if err != nil {
		t.Fatalf("RegisterOAuthClient: %v", err)
	}
	if reg.GetClientId() == "" || reg.GetClientSecret() != "" {
		t.Fatalf("unexpected public client registration: %+v", reg)
	}

	// Loopback HTTP allowed.
	if _, err := svc.RegisterOAuthClient(ctx, &authpb.RegisterOAuthClientRequest{
		RedirectUris: []string{"http://127.0.0.1:4321/callback"},
	}); err != nil {
		t.Fatalf("loopback redirect failed: %v", err)
	}

	// Unsafe redirect URIs rejected.
	for _, bad := range []string{
		"http://evil.example/cb",
		"https://claude.ai/*",
		"javascript:alert(1)",
		"https://claude.ai/cb#frag",
	} {
		_, err := svc.RegisterOAuthClient(ctx, &authpb.RegisterOAuthClientRequest{RedirectUris: []string{bad}})
		if status.Code(err) != codes.InvalidArgument || errorInfoReason(err) != OAuthErrInvalidRedirectURI {
			t.Fatalf("bad redirect %q: got (%v, %q), want invalid_redirect_uri", bad, err, errorInfoReason(err))
		}
	}
}

func TestOAuth_CIMDValidationAndSSRF(t *testing.T) {
	for _, blocked := range []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.10",
		"169.254.169.254",
		"100.64.0.1",
		"::1",
		"fc00::1",
		"fe80::1",
		"fd00:ec2::254",
	} {
		if !isBlockedCIMDIP(netip.MustParseAddr(blocked)) {
			t.Fatalf("expected IP %s to be blocked for CIMD", blocked)
		}
	}
	if isBlockedCIMDIP(netip.MustParseAddr("93.184.216.34")) {
		t.Fatal("expected public IP to be allowed")
	}

	// Real DialContext rejects loopback URL.
	st := newMemOAuthStore()
	svc := newTestOAuthSvc(st)
	if _, err := svc.resolveCIMDClient(context.Background(), st, "https://127.0.0.1/client.json"); err == nil {
		t.Fatal("expected loopback CIMD URL to be rejected by DialContext")
	}

	// Mismatched client_id refused.
	svc.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := json.Marshal(cimdDocument{
				ClientID:     "https://other.example/client.json",
				RedirectURIs: []string{"https://app.example/cb"},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(b))),
				Header:     make(http.Header),
			}, nil
		}),
	}
	if _, err := svc.resolveCIMDClient(context.Background(), st, "https://app.example/client.json"); errorInfoReason(err) != OAuthErrInvalidClient {
		t.Fatalf("mismatched CIMD err = %v, want invalid_client", err)
	}

	// Unsupported token_endpoint_auth_method (private_key_jwt) refused.
	svc.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := json.Marshal(cimdDocument{
				ClientID:                "https://badauth.example/client.json",
				RedirectURIs:            []string{"https://badauth.example/cb"},
				TokenEndpointAuthMethod: "private_key_jwt",
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(b))),
				Header:     make(http.Header),
			}, nil
		}),
	}
	if _, err := svc.resolveCIMDClient(context.Background(), st, "https://badauth.example/client.json"); errorInfoReason(err) != OAuthErrInvalidClient {
		t.Fatalf("private_key_jwt CIMD err = %v, want invalid_client", err)
	}

	// Valid CIMD resolves cleanly.
	svc.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := json.Marshal(cimdDocument{
				ClientID:     "https://good.example/client.json",
				ClientName:   "Good App",
				RedirectURIs: []string{"https://good.example/cb"},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(b))),
				Header:     make(http.Header),
			}, nil
		}),
	}
	c, err := svc.resolveCIMDClient(context.Background(), st, "https://good.example/client.json")
	if err != nil || !c.IsCIMD || c.ClientName != "Good App" {
		t.Fatalf("valid CIMD = (%+v, %v)", c, err)
	}
}

func TestOAuth_FullFlowReplayAndReuseRevocation(t *testing.T) {
	st := newMemOAuthStore()
	st.liveGrant[st.key("u1", "ent-1")] = authz.Grant{
		Permissions: authz.NewSet(authz.AgentAgentsRead, authz.AgentMemoryRead, authz.AgentMemoryWrite),
		Selectors: authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
			authz.NamespaceAgent: authz.NewSelectorSet(authz.Selector("support.*")),
		}),
	}
	svc := newTestOAuthSvc(st)
	ctx := context.Background()
	userCtx := authctx.With(ctx, &authctx.Identity{UserID: "u1", EnterpriseID: "ent-1"})

	reg, err := svc.RegisterOAuthClient(ctx, &authpb.RegisterOAuthClientRequest{
		ClientName:   "Claude",
		RedirectUris: []string{"https://claude.ai/cb"},
	})
	if err != nil {
		t.Fatal(err)
	}

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := pkceChallenge(verifier)
	start, err := svc.StartOAuthAuthorization(ctx, &authpb.StartOAuthAuthorizationRequest{
		ClientId:            reg.GetClientId(),
		RedirectUri:         "https://claude.ai/cb",
		ResponseType:        "code",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
		State:               "xyz",
		Resource:            "https://jennah.example/mcp",
		ExpectedResource:    "https://jennah.example/mcp",
	})
	if err != nil || start.GetOauthError() != "" {
		t.Fatalf("StartOAuthAuthorization = (%+v, %v)", start, err)
	}

	// Conferring unheld permission or selector is denied.
	if _, err := svc.ApproveOAuthRequest(userCtx, &authpb.ApproveOAuthRequestRequest{
		RequestId:      start.GetRequestId(),
		EnterpriseId:   "ent-1",
		Scopes:         []string{"datastore.data:read"},
		AgentSelectors: []string{"support.bot-01"},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unheld perm err = %v, want PermissionDenied", err)
	}
	if _, err := svc.ApproveOAuthRequest(userCtx, &authpb.ApproveOAuthRequestRequest{
		RequestId:      start.GetRequestId(),
		EnterpriseId:   "ent-1",
		Scopes:         []string{"agent.agents:read"},
		AgentSelectors: []string{"sales.bot-02"},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unheld selector err = %v, want PermissionDenied", err)
	}

	// Valid approval returns code.
	appr, err := svc.ApproveOAuthRequest(userCtx, &authpb.ApproveOAuthRequestRequest{
		RequestId:      start.GetRequestId(),
		EnterpriseId:   "ent-1",
		Scopes:         []string{"agent.agents:read", "agent.memory:read", "agent.memory:write"},
		AgentSelectors: []string{"support.bot-01"},
		MemoryScope:    "support.bot-01",
	})
	if err != nil {
		t.Fatalf("ApproveOAuthRequest: %v", err)
	}
	u, err := url.Parse(appr.GetRedirectUrl())
	if err != nil {
		t.Fatal(err)
	}
	code := u.Query().Get("code")
	if code == "" || u.Query().Get("state") != "xyz" {
		t.Fatalf("unexpected redirect url: %s", appr.GetRedirectUrl())
	}

	// Token exchange succeeds.
	tok1, err := svc.ExchangeOAuthToken(ctx, &authpb.ExchangeOAuthTokenRequest{
		GrantType:        "authorization_code",
		Code:             code,
		CodeVerifier:     verifier,
		RedirectUri:      "https://claude.ai/cb",
		ClientId:         reg.GetClientId(),
		Resource:         "https://jennah.example/mcp",
		ExpectedResource: "https://jennah.example/mcp",
	})
	if err != nil || !strings.HasPrefix(tok1.GetAccessToken(), token.OAuthAccessPrefix) || !strings.HasPrefix(tok1.GetRefreshToken(), token.OAuthRefreshPrefix) {
		t.Fatalf("ExchangeOAuthToken = (%+v, %v)", tok1, err)
	}

	// Refresh rotates tokens.
	tok2, err := svc.ExchangeOAuthToken(ctx, &authpb.ExchangeOAuthTokenRequest{
		GrantType:        "refresh_token",
		RefreshToken:     tok1.GetRefreshToken(),
		ClientId:         reg.GetClientId(),
		ExpectedResource: "https://jennah.example/mcp",
	})
	if err != nil || tok2.GetRefreshToken() == tok1.GetRefreshToken() {
		t.Fatalf("refresh rotation = (%+v, %v)", tok2, err)
	}

	// Replaying superseded refresh token revokes the entire grant family.
	if _, err := svc.ExchangeOAuthToken(ctx, &authpb.ExchangeOAuthTokenRequest{
		GrantType:        "refresh_token",
		RefreshToken:     tok1.GetRefreshToken(),
		ClientId:         reg.GetClientId(),
		ExpectedResource: "https://jennah.example/mcp",
	}); errorInfoReason(err) != OAuthErrInvalidGrant {
		t.Fatalf("replayed refresh err = %v, want invalid_grant", err)
	}
	if _, err := st.ResolveOAuthAccessToken(ctx, token.HashOAuthAccessToken(tok2.GetAccessToken()), svc.nowUTC()); !errors.Is(err, authstore.ErrOAuthTokenInvalid) {
		t.Fatalf("tok2 access token should be revoked after refresh reuse, got %v", err)
	}

	// Wrong PKCE verifier fails and revokes grant.
	start2, _ := svc.StartOAuthAuthorization(ctx, &authpb.StartOAuthAuthorizationRequest{
		ClientId:            reg.GetClientId(),
		RedirectUri:         "https://claude.ai/cb",
		ResponseType:        "code",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
		ExpectedResource:    "https://jennah.example/mcp",
	})
	appr2, _ := svc.ApproveOAuthRequest(userCtx, &authpb.ApproveOAuthRequestRequest{
		RequestId:      start2.GetRequestId(),
		EnterpriseId:   "ent-1",
		Scopes:         []string{"agent.agents:read"},
		AgentSelectors: []string{"support.bot-01"},
	})
	u2, _ := url.Parse(appr2.GetRedirectUrl())
	if _, err := svc.ExchangeOAuthToken(ctx, &authpb.ExchangeOAuthTokenRequest{
		GrantType:    "authorization_code",
		Code:         u2.Query().Get("code"),
		CodeVerifier: "wrong-verifier-0123456789abcdefghijklmnopqrstuvwxyz",
		RedirectUri:  "https://claude.ai/cb",
		ClientId:     reg.GetClientId(),
	}); errorInfoReason(err) != OAuthErrInvalidGrant {
		t.Fatalf("wrong PKCE err = %v, want invalid_grant", err)
	}
}

func TestOAuth_DelegatedCallersRefusedAndWhoAmIGrant(t *testing.T) {
	st := newMemOAuthStore()
	svc := newTestOAuthSvc(st)
	authSvc := &service{appdata: &app.Data{AuthStore: st}}

	for _, tc := range []struct {
		name string
		id   *authctx.Identity
	}{
		{"api key", &authctx.Identity{UserID: "u1", EnterpriseID: "ent-1", ViaAPIKey: true, APIKeyID: "k1"}},
		{"oauth token", &authctx.Identity{UserID: "u1", EnterpriseID: "ent-1", ViaOAuth: true, OAuthGrantID: "g1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := authctx.With(context.Background(), tc.id)
			if _, err := svc.DescribeOAuthRequest(ctx, &authpb.DescribeOAuthRequestRequest{RequestId: "r1"}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("DescribeOAuthRequest: %v", err)
			}
			if _, err := svc.ApproveOAuthRequest(ctx, &authpb.ApproveOAuthRequestRequest{RequestId: "r1"}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("ApproveOAuthRequest: %v", err)
			}
			if _, err := svc.DenyOAuthRequest(ctx, &authpb.DenyOAuthRequestRequest{RequestId: "r1"}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("DenyOAuthRequest: %v", err)
			}
			if _, err := svc.ListOAuthGrants(ctx, &authpb.ListOAuthGrantsRequest{}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("ListOAuthGrants: %v", err)
			}
			if _, err := svc.RevokeOAuthGrant(ctx, &authpb.RevokeOAuthGrantRequest{GrantId: "g1"}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("RevokeOAuthGrant: %v", err)
			}
		})
	}

	// WhoAmI populates oauth_grant for jennah_oat_ callers.
	st.grants["g-who"] = &authstore.OAuthGrant{
		GrantID:            "g-who",
		UserID:             "u1",
		EnterpriseID:       "ent-1",
		ClientID:           "c1",
		ClientName:         "Claude",
		Scopes:             []string{"agent.agents:read", "agent.memory:read"},
		MemoryScope:        "support.bot-01",
		Approvers:          []string{"lead@example.com"},
		Quorum:             "all",
		ApprovalTTLSeconds: 7200,
	}
	whoCtx := authctx.With(context.Background(), &authctx.Identity{
		UserID:       "u1",
		EnterpriseID: "ent-1",
		ViaOAuth:     true,
		OAuthGrantID: "g-who",
		Tier:         "pro",
	})
	resp, err := authSvc.WhoAmI(whoCtx, &authpb.WhoAmIRequest{})
	if err != nil {
		t.Fatalf("WhoAmI oauth: %v", err)
	}
	g := resp.GetOauthGrant()
	if g == nil || g.GetGrantId() != "g-who" || g.GetMemoryScope() != "support.bot-01" || g.GetQuorum() != "all" || g.GetApprovalTtlSeconds() != 7200 {
		t.Fatalf("WhoAmI oauth_grant mismatch: %+v", g)
	}
}
