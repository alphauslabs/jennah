package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/golang/glog"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	oauthProtectedResourcePath    = "/.well-known/oauth-protected-resource"
	oauthProtectedResourceMCPPath = "/.well-known/oauth-protected-resource/mcp"
	oauthAuthServerMetaPath       = "/.well-known/oauth-authorization-server"
	oauthRegisterPath             = "/oauth/register"
	oauthAuthorizePath            = "/oauth/authorize"
	oauthTokenPath                = "/oauth/token"
	oauthRevokePath               = "/oauth/revoke"

	oauthMaxBodyBytes  = 16 << 10
	oauthErrorDomain   = "jennah.oauth"
	dcrRateLimitMax    = 10
	dcrRateLimitWindow = time.Minute
)

var oauthSupportedScopes = []string{
	"agent.agents:read",
	"agent.memory:read",
	"agent.memory:write",
	"datastore.datasets:read",
	"datastore.schema:read",
	"datastore.data:read",
	"approval.requests:create",
	"approval.requests:read",
	"gateway.policies:read",
	"gateway.budgets:read",
	"gateway.events:read",
}

type ipRateWindow struct {
	count int
	reset time.Time
}

type dcrRateLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	now    func() time.Time
	hits   map[string]ipRateWindow
}

func newDCRRateLimiter(max int, window time.Duration) *dcrRateLimiter {
	return &dcrRateLimiter{
		max:    max,
		window: window,
		now:    time.Now,
		hits:   make(map[string]ipRateWindow),
	}
}

func (l *dcrRateLimiter) allow(ip string) bool {
	if l == nil || l.max <= 0 {
		return true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.hits[ip]
	if !ok || !now.Before(w.reset) {
		if len(l.hits) > 4096 {
			for k, v := range l.hits {
				if !now.Before(v.reset) {
					delete(l.hits, k)
				}
			}
		}
		l.hits[ip] = ipRateWindow{count: 1, reset: now.Add(l.window)}
		return true
	}
	if w.count >= l.max {
		return false
	}
	w.count++
	l.hits[ip] = w
	return true
}

type oauthHandlers struct {
	client         authpb.OAuthServiceClient
	publicBaseURL  string
	consoleBaseURL string
	limiter        *dcrRateLimiter
}

func newOAuthHandlers(client authpb.OAuthServiceClient, publicBaseURL, consoleBaseURL string) *oauthHandlers {
	return &oauthHandlers{
		client:         client,
		publicBaseURL:  strings.TrimRight(strings.TrimSpace(publicBaseURL), "/"),
		consoleBaseURL: strings.TrimRight(strings.TrimSpace(consoleBaseURL), "/"),
		limiter:        newDCRRateLimiter(dcrRateLimitMax, dcrRateLimitWindow),
	}
}

func resolvePublicBaseURL(configured string, r *http.Request) string {
	if configured = strings.TrimRight(strings.TrimSpace(configured), "/"); configured != "" {
		return configured
	}
	if r == nil || r.Host == "" {
		return "https://jennah.alphaus.cloud"
	}
	scheme := "https"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
	} else if r.TLS == nil && isLoopbackHost(r.Host) {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

func isLoopbackHost(host string) bool {
	h := host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		h = parsed
	}
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
			return first
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func writeOAuthJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthErrorJSON(w http.ResponseWriter, code int, errCode, desc string) {
	writeOAuthJSON(w, code, map[string]string{
		"error":             errCode,
		"error_description": desc,
	})
}

func grpcOAuthError(err error) (errCode, desc string, httpStatus int) {
	st := status.Convert(err)
	desc = st.Message()
	for _, d := range st.Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok && ei.Domain == oauthErrorDomain {
			errCode = ei.Reason
			break
		}
	}
	if errCode == "" {
		switch st.Code() {
		case codes.Unauthenticated:
			errCode = "invalid_client"
		case codes.InvalidArgument:
			errCode = "invalid_request"
		default:
			errCode = "server_error"
		}
	}
	switch {
	case st.Code() == codes.Unauthenticated:
		httpStatus = http.StatusUnauthorized
	case st.Code() == codes.InvalidArgument:
		httpStatus = http.StatusBadRequest
	default:
		httpStatus = http.StatusInternalServerError
	}
	return errCode, desc, httpStatus
}

func setMetadataCORS(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
}

func (h *oauthHandlers) protectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	setMetadataCORS(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := resolvePublicBaseURL(h.publicBaseURL, r)
	meta := oauthex.ProtectedResourceMetadata{
		Resource:               base + mcpPath,
		AuthorizationServers:   []string{base},
		ScopesSupported:        oauthSupportedScopes,
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Jennah MCP Server",
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(meta)
}

func (h *oauthHandlers) authServerMetadata(w http.ResponseWriter, r *http.Request) {
	setMetadataCORS(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := resolvePublicBaseURL(h.publicBaseURL, r)
	meta := oauthex.AuthServerMeta{
		Issuer:                            base,
		AuthorizationEndpoint:             base + oauthAuthorizePath,
		TokenEndpoint:                     base + oauthTokenPath,
		RegistrationEndpoint:              base + oauthRegisterPath,
		RevocationEndpoint:                base + oauthRevokePath,
		ScopesSupported:                   oauthSupportedScopes,
		ResponseTypesSupported:            []string{"code"},
		GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported: []string{"none", "client_secret_basic", "client_secret_post"},
		CodeChallengeMethodsSupported:     []string{"S256"},
		ClientIDMetadataDocumentSupported: true,
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(meta)
}

func (h *oauthHandlers) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.limiter.allow(clientIP(r)) {
		writeOAuthErrorJSON(w, http.StatusTooManyRequests, "too_many_requests", "Rate limit exceeded for client registration.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, oauthMaxBodyBytes))
	if err != nil {
		writeOAuthErrorJSON(w, http.StatusBadRequest, "invalid_request", "Request body exceeds size limit or could not be read.")
		return
	}
	var reqMeta oauthex.ClientRegistrationMetadata
	if err := json.Unmarshal(body, &reqMeta); err != nil {
		writeOAuthErrorJSON(w, http.StatusBadRequest, "invalid_client_metadata", "Invalid JSON registration payload.")
		return
	}
	resp, err := h.client.RegisterOAuthClient(r.Context(), &authpb.RegisterOAuthClientRequest{
		ClientName:              reqMeta.ClientName,
		ClientUri:               reqMeta.ClientURI,
		RedirectUris:            reqMeta.RedirectURIs,
		TokenEndpointAuthMethod: reqMeta.TokenEndpointAuthMethod,
		GrantTypes:              reqMeta.GrantTypes,
		ResponseTypes:           reqMeta.ResponseTypes,
		Scope:                   reqMeta.Scope,
	})
	if err != nil {
		code, desc, httpStatus := grpcOAuthError(err)
		writeOAuthErrorJSON(w, httpStatus, code, desc)
		return
	}
	out := oauthex.ClientRegistrationResponse{
		ClientRegistrationMetadata: oauthex.ClientRegistrationMetadata{
			RedirectURIs:            resp.GetRedirectUris(),
			TokenEndpointAuthMethod: resp.GetTokenEndpointAuthMethod(),
			GrantTypes:              resp.GetGrantTypes(),
			ResponseTypes:           resp.GetResponseTypes(),
			ClientName:              resp.GetClientName(),
			ClientURI:               resp.GetClientUri(),
			Scope:                   resp.GetScope(),
		},
		ClientID:     resp.GetClientId(),
		ClientSecret: resp.GetClientSecret(),
	}
	if resp.GetClientIdIssuedAt() != nil {
		out.ClientIDIssuedAt = resp.GetClientIdIssuedAt().AsTime()
	}
	if resp.GetClientSecretExpiresAt() != nil {
		out.ClientSecretExpiresAt = resp.GetClientSecretExpiresAt().AsTime()
	}
	writeOAuthJSON(w, http.StatusCreated, out)
}

func (h *oauthHandlers) authorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	base := resolvePublicBaseURL(h.publicBaseURL, r)
	resp, err := h.client.StartOAuthAuthorization(r.Context(), &authpb.StartOAuthAuthorizationRequest{
		ClientId:            q.Get("client_id"),
		RedirectUri:         q.Get("redirect_uri"),
		ResponseType:        q.Get("response_type"),
		CodeChallenge:       q.Get("code_challenge"),
		CodeChallengeMethod: q.Get("code_challenge_method"),
		State:               q.Get("state"),
		Resource:            q.Get("resource"),
		Scope:               q.Get("scope"),
		ExpectedResource:    base + mcpPath,
	})
	if err != nil {
		code, desc, httpStatus := grpcOAuthError(err)
		glog.Infof("oauth authorize refused (%s): %s", code, desc)
		http.Error(w, fmt.Sprintf("%s: %s", code, desc), httpStatus)
		return
	}
	if resp.GetOauthError() != "" {
		u, err := url.Parse(resp.GetRedirectUri())
		if err != nil {
			http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
			return
		}
		rq := u.Query()
		rq.Set("error", resp.GetOauthError())
		if d := resp.GetOauthErrorDescription(); d != "" {
			rq.Set("error_description", d)
		}
		if s := resp.GetState(); s != "" {
			rq.Set("state", s)
		}
		u.RawQuery = rq.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
		return
	}
	consentURL := h.consoleBaseURL + "/oauth/consent?request_id=" + url.QueryEscape(resp.GetRequestId())
	http.Redirect(w, r, consentURL, http.StatusFound)
}

func extractClientCredentials(r *http.Request) (clientID, clientSecret string) {
	if u, p, ok := r.BasicAuth(); ok {
		if unescU, err := url.QueryUnescape(u); err == nil {
			clientID = unescU
		} else {
			clientID = u
		}
		if unescP, err := url.QueryUnescape(p); err == nil {
			clientSecret = unescP
		} else {
			clientSecret = p
		}
	}
	if clientID == "" {
		clientID = r.FormValue("client_id")
	}
	if clientSecret == "" {
		clientSecret = r.FormValue("client_secret")
	}
	return clientID, clientSecret
}

func (h *oauthHandlers) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthMaxBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthErrorJSON(w, http.StatusBadRequest, "invalid_request", "Invalid form-encoded token request.")
		return
	}
	clientID, clientSecret := extractClientCredentials(r)
	base := resolvePublicBaseURL(h.publicBaseURL, r)
	resp, err := h.client.ExchangeOAuthToken(r.Context(), &authpb.ExchangeOAuthTokenRequest{
		GrantType:        r.FormValue("grant_type"),
		Code:             r.FormValue("code"),
		CodeVerifier:     r.FormValue("code_verifier"),
		RedirectUri:      r.FormValue("redirect_uri"),
		RefreshToken:     r.FormValue("refresh_token"),
		ClientId:         clientID,
		ClientSecret:     clientSecret,
		Resource:         r.FormValue("resource"),
		ExpectedResource: base + mcpPath,
	})
	if err != nil {
		code, desc, httpStatus := grpcOAuthError(err)
		writeOAuthErrorJSON(w, httpStatus, code, desc)
		return
	}
	out := map[string]any{
		"access_token":  resp.GetAccessToken(),
		"refresh_token": resp.GetRefreshToken(),
		"token_type":    resp.GetTokenType(),
		"expires_in":    resp.GetExpiresIn(),
	}
	if resp.GetScope() != "" {
		out["scope"] = resp.GetScope()
	}
	writeOAuthJSON(w, http.StatusOK, out)
}

func (h *oauthHandlers) revoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthMaxBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthErrorJSON(w, http.StatusBadRequest, "invalid_request", "Invalid form-encoded revocation request.")
		return
	}
	clientID, clientSecret := extractClientCredentials(r)
	_, err := h.client.RevokeOAuthToken(r.Context(), &authpb.RevokeOAuthTokenRequest{
		Token:         r.FormValue("token"),
		TokenTypeHint: r.FormValue("token_type_hint"),
		ClientId:      clientID,
		ClientSecret:  clientSecret,
	})
	if err != nil {
		code, desc, httpStatus := grpcOAuthError(err)
		writeOAuthErrorJSON(w, httpStatus, code, desc)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}
