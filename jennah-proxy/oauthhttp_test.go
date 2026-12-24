package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeOAuthClient struct {
	authpb.OAuthServiceClient
	registerFn  func(context.Context, *authpb.RegisterOAuthClientRequest) (*authpb.RegisterOAuthClientResponse, error)
	authorizeFn func(context.Context, *authpb.StartOAuthAuthorizationRequest) (*authpb.StartOAuthAuthorizationResponse, error)
	tokenFn     func(context.Context, *authpb.ExchangeOAuthTokenRequest) (*authpb.ExchangeOAuthTokenResponse, error)
	revokeFn    func(context.Context, *authpb.RevokeOAuthTokenRequest) (*authpb.RevokeOAuthTokenResponse, error)
}

func (f *fakeOAuthClient) RegisterOAuthClient(ctx context.Context, in *authpb.RegisterOAuthClientRequest, _ ...grpc.CallOption) (*authpb.RegisterOAuthClientResponse, error) {
	return f.registerFn(ctx, in)
}

func (f *fakeOAuthClient) StartOAuthAuthorization(ctx context.Context, in *authpb.StartOAuthAuthorizationRequest, _ ...grpc.CallOption) (*authpb.StartOAuthAuthorizationResponse, error) {
	return f.authorizeFn(ctx, in)
}

func (f *fakeOAuthClient) ExchangeOAuthToken(ctx context.Context, in *authpb.ExchangeOAuthTokenRequest, _ ...grpc.CallOption) (*authpb.ExchangeOAuthTokenResponse, error) {
	return f.tokenFn(ctx, in)
}

func (f *fakeOAuthClient) RevokeOAuthToken(ctx context.Context, in *authpb.RevokeOAuthTokenRequest, _ ...grpc.CallOption) (*authpb.RevokeOAuthTokenResponse, error) {
	return f.revokeFn(ctx, in)
}

func oauthErrStatus(c codes.Code, reason, msg string) error {
	st := status.New(c, msg)
	with, _ := st.WithDetails(&errdetails.ErrorInfo{Domain: oauthErrorDomain, Reason: reason})
	return with.Err()
}

func TestOAuthDisabledWhenConsoleBaseURLUnset(t *testing.T) {
	mcph := &mcpHandler{logf: func(string, ...any) {}}
	mux := newMux(&authHandlers{}, newBillingHandlers(nil), mcph, http.NotFoundHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, path := range []string{
		oauthProtectedResourcePath,
		oauthProtectedResourceMCPPath,
		oauthAuthServerMetaPath,
		oauthRegisterPath,
		oauthAuthorizePath,
		oauthTokenPath,
		oauthRevokePath,
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s returned %d, want 404 when OAuth is disabled", path, resp.StatusCode)
		}
	}

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/mcp returned %d, want 401", resp.StatusCode)
	}
	if www := resp.Header.Get("WWW-Authenticate"); strings.Contains(www, "resource_metadata") {
		t.Fatalf("disabled OAuth should omit resource_metadata, got %q", www)
	}
}

func TestOAuthMetadataDiscovery(t *testing.T) {
	oh := newOAuthHandlers(&fakeOAuthClient{}, "https://api.example.com", "https://app.example.com")
	mcph := &mcpHandler{oauthEnabled: true, publicBaseURL: "https://api.example.com", logf: func(string, ...any) {}}
	mux := newMuxWithOAuth(&authHandlers{}, newBillingHandlers(nil), oh, mcph, http.NotFoundHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, path := range []string{oauthProtectedResourcePath, oauthProtectedResourceMCPPath} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var prm oauthex.ProtectedResourceMetadata
		err = json.NewDecoder(resp.Body).Decode(&prm)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s = (%d, %v)", path, resp.StatusCode, err)
		}
		if prm.Resource != "https://api.example.com/mcp" || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != "https://api.example.com" {
			t.Fatalf("unexpected PRM on %s: %+v", path, prm)
		}
	}

	resp, err := http.Get(srv.URL + oauthAuthServerMetaPath)
	if err != nil {
		t.Fatal(err)
	}
	var meta oauthex.AuthServerMeta
	err = json.NewDecoder(resp.Body).Decode(&meta)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("AS metadata = (%d, %v)", resp.StatusCode, err)
	}
	if meta.AuthorizationEndpoint != "https://api.example.com/oauth/authorize" ||
		meta.TokenEndpoint != "https://api.example.com/oauth/token" ||
		meta.RegistrationEndpoint != "https://api.example.com/oauth/register" ||
		meta.RevocationEndpoint != "https://api.example.com/oauth/revoke" ||
		!meta.ClientIDMetadataDocumentSupported ||
		len(meta.CodeChallengeMethodsSupported) != 1 ||
		meta.CodeChallengeMethodsSupported[0] != "S256" {
		t.Fatalf("unexpected AS metadata: %+v", meta)
	}
}

func TestOAuthDCRValidationAndRateLimit(t *testing.T) {
	fc := &fakeOAuthClient{
		registerFn: func(_ context.Context, in *authpb.RegisterOAuthClientRequest) (*authpb.RegisterOAuthClientResponse, error) {
			if len(in.GetRedirectUris()) > 0 && strings.HasPrefix(in.GetRedirectUris()[0], "javascript:") {
				return nil, oauthErrStatus(codes.InvalidArgument, "invalid_redirect_uri", "unsupported scheme")
			}
			return &authpb.RegisterOAuthClientResponse{
				ClientId:                "jennah_cli_1",
				ClientName:              in.GetClientName(),
				RedirectUris:            in.GetRedirectUris(),
				TokenEndpointAuthMethod: "none",
			}, nil
		},
	}
	oh := newOAuthHandlers(fc, "https://api.example.com", "https://app.example.com")
	oh.limiter = newDCRRateLimiter(2, dcrRateLimitWindow)
	mux := newMuxWithOAuth(&authHandlers{}, newBillingHandlers(nil), oh, http.NotFoundHandler(), http.NotFoundHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Unsafe redirect URI -> 400 invalid_redirect_uri.
	resp, err := http.Post(srv.URL+oauthRegisterPath, "application/json", strings.NewReader(`{"redirect_uris":["javascript:alert(1)"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var errBody map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || errBody["error"] != "invalid_redirect_uri" {
		t.Fatalf("bad DCR = (%d, %v), want (400, invalid_redirect_uri)", resp.StatusCode, errBody)
	}

	// Valid registration -> 201.
	resp2, err := http.Post(srv.URL+oauthRegisterPath, "application/json", strings.NewReader(`{"client_name":"Claude","redirect_uris":["https://claude.ai/cb"]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("valid DCR status = %d, want 201", resp2.StatusCode)
	}

	// Third attempt from same IP -> 429 rate limited.
	resp3, err := http.Post(srv.URL+oauthRegisterPath, "application/json", strings.NewReader(`{"redirect_uris":["https://claude.ai/cb"]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate-limited DCR status = %d, want 429", resp3.StatusCode)
	}
}

func TestOAuthAuthorizeErrorHandlingAndConsentRedirect(t *testing.T) {
	fc := &fakeOAuthClient{
		authorizeFn: func(_ context.Context, in *authpb.StartOAuthAuthorizationRequest) (*authpb.StartOAuthAuthorizationResponse, error) {
			if in.GetClientId() == "bad-cimd" {
				return nil, oauthErrStatus(codes.InvalidArgument, "invalid_client", "SSRF blocked")
			}
			if in.GetRedirectUri() == "https://evil.example/cb" {
				return nil, oauthErrStatus(codes.InvalidArgument, "invalid_redirect_uri", "mismatch")
			}
			if in.GetCodeChallengeMethod() == "plain" || in.GetCodeChallenge() == "" {
				return &authpb.StartOAuthAuthorizationResponse{
					OauthError:  "invalid_request",
					RedirectUri: in.GetRedirectUri(),
					State:       in.GetState(),
				}, nil
			}
			if in.GetResource() != "" && in.GetResource() != in.GetExpectedResource() {
				return &authpb.StartOAuthAuthorizationResponse{
					OauthError:  "invalid_target",
					RedirectUri: in.GetRedirectUri(),
					State:       in.GetState(),
				}, nil
			}
			return &authpb.StartOAuthAuthorizationResponse{RequestId: "oar_123"}, nil
		},
	}
	oh := newOAuthHandlers(fc, "https://api.example.com", "https://app.example.com")
	mux := newMuxWithOAuth(&authHandlers{}, newBillingHandlers(nil), oh, http.NotFoundHandler(), http.NotFoundHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Open-redirect refusal: direct 400 with no Location header.
	resp, _ := noRedirect.Get(srv.URL + oauthAuthorizePath + "?client_id=c1&redirect_uri=https://evil.example/cb&response_type=code")
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
		t.Fatalf("mismatched redirect = (%d, %q), want 400 with no Location", resp.StatusCode, resp.Header.Get("Location"))
	}

	// CIMD error -> direct 400.
	resp, _ = noRedirect.Get(srv.URL + oauthAuthorizePath + "?client_id=bad-cimd&redirect_uri=https://claude.ai/cb")
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("CIMD error status = %d, want 400", resp.StatusCode)
	}

	// PKCE plain rejected via error redirect.
	resp, _ = noRedirect.Get(srv.URL + oauthAuthorizePath + "?client_id=c1&redirect_uri=https://claude.ai/cb&response_type=code&code_challenge=abc&code_challenge_method=plain&state=s1")
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "error=invalid_request") {
		t.Fatalf("plain PKCE = (%d, %q), want redirect with invalid_request", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Non-matching resource rejected via invalid_target.
	resp, _ = noRedirect.Get(srv.URL + oauthAuthorizePath + "?client_id=c1&redirect_uri=https://claude.ai/cb&response_type=code&code_challenge=abc&code_challenge_method=S256&resource=https://other.example/mcp")
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "error=invalid_target") {
		t.Fatalf("bad resource = (%d, %q), want redirect with invalid_target", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Valid request redirects to Web Console consent page.
	resp, _ = noRedirect.Get(srv.URL + oauthAuthorizePath + "?client_id=c1&redirect_uri=https://claude.ai/cb&response_type=code&code_challenge=abc&code_challenge_method=S256&resource=https://api.example.com/mcp")
	resp.Body.Close()
	want := "https://app.example.com/oauth/consent?request_id=oar_123"
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != want {
		t.Fatalf("valid authorize = (%d, %q), want (302, %q)", resp.StatusCode, resp.Header.Get("Location"), want)
	}
}

func TestOAuthTokenAndRevoke(t *testing.T) {
	fc := &fakeOAuthClient{
		tokenFn: func(_ context.Context, in *authpb.ExchangeOAuthTokenRequest) (*authpb.ExchangeOAuthTokenResponse, error) {
			if in.GetClientId() != "c1" || in.GetClientSecret() != "s1" {
				return nil, oauthErrStatus(codes.Unauthenticated, "invalid_client", "bad secret")
			}
			return &authpb.ExchangeOAuthTokenResponse{
				AccessToken:  "jennah_oat_abc",
				RefreshToken: "jennah_ort_def",
				TokenType:    "Bearer",
				ExpiresIn:    3600,
			}, nil
		},
		revokeFn: func(_ context.Context, _ *authpb.RevokeOAuthTokenRequest) (*authpb.RevokeOAuthTokenResponse, error) {
			return &authpb.RevokeOAuthTokenResponse{}, nil
		},
	}
	oh := newOAuthHandlers(fc, "https://api.example.com", "https://app.example.com")
	mux := newMuxWithOAuth(&authHandlers{}, newBillingHandlers(nil), oh, http.NotFoundHandler(), http.NotFoundHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Basic auth client credentials extracted on /oauth/token.
	form := url.Values{"grant_type": {"authorization_code"}, "code": {"code1"}}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+oauthTokenPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("c1", "s1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tok map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || tok["access_token"] != "jennah_oat_abc" {
		t.Fatalf("token response = (%d, %v)", resp.StatusCode, tok)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
	}

	// Revocation returns 200.
	rresp, err := http.PostForm(srv.URL+oauthRevokePath, url.Values{"token": {"jennah_oat_abc"}})
	if err != nil {
		t.Fatal(err)
	}
	rresp.Body.Close()
	if rresp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200", rresp.StatusCode)
	}
}
