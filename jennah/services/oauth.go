package services

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// OAuth 2.1 domain and standard error codes attached via google.rpc.ErrorInfo.
const (
	OAuthErrorDomain = "jennah.oauth"

	OAuthErrInvalidRequest          = "invalid_request"
	OAuthErrInvalidClient           = "invalid_client"
	OAuthErrInvalidGrant            = "invalid_grant"
	OAuthErrInvalidRedirectURI      = "invalid_redirect_uri"
	OAuthErrInvalidTarget           = "invalid_target"
	OAuthErrUnsupportedGrantType    = "unsupported_grant_type"
	OAuthErrUnsupportedResponseType = "unsupported_response_type"
	OAuthErrAccessDenied            = "access_denied"
)

const (
	oauthAuthRequestTTL     = 10 * time.Minute
	oauthAuthCodeTTL        = 5 * time.Minute
	oauthAccessTokenTTL     = time.Hour
	oauthRefreshTokenTTL    = 30 * 24 * time.Hour
	oauthDCRPruneAge        = 24 * time.Hour
	oauthDCRPruneBatch      = 50
	oauthMaxApprovers       = 16
	oauthMaxApprovalTTLSecs = 30 * 24 * 3600

	cimdMaxBytes  = 64 << 10
	cimdTimeout   = 5 * time.Second
	cimdCacheTTL  = 5 * time.Minute
	cimdCacheMax  = 256
	clientPrefix  = "jennah_cli_"
	requestPrefix = "oar_"
	grantPrefix   = "og_"
)

var (
	oauthEmailRE = regexp.MustCompile(`^[^\s@,?&#/]+@[^\s@,?&#/]+\.[^\s@,?&#/]+$`)
	cgnatPrefix  = netip.MustParsePrefix("100.64.0.0/10")
	awsMetaV6    = netip.MustParseAddr("fd00:ec2::254")
	awsMetaV4    = netip.MustParseAddr("169.254.169.254")
)

type cimdCacheEntry struct {
	client    *authstore.OAuthClient
	expiresAt time.Time
}

type oauthService struct {
	authpb.UnimplementedOAuthServiceServer
	appdata    *app.Data
	httpClient *http.Client
	cimdMu     sync.Mutex
	cimdCache  map[string]cimdCacheEntry
	now        func() time.Time
}

// NewOAuth builds the OAuthService gRPC implementation.
func NewOAuth(_ context.Context, appdata *app.Data) authpb.OAuthServiceServer {
	return &oauthService{
		appdata:    appdata,
		httpClient: newCIMDHTTPClient(),
		cimdCache:  make(map[string]cimdCacheEntry),
		now:        time.Now,
	}
}

func (s *oauthService) nowUTC() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *oauthService) requireStore() (authstore.Backend, error) {
	if s.appdata == nil || s.appdata.AuthStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "OAuth store is not configured.")
	}
	return s.appdata.AuthStore, nil
}

func oauthStatus(code codes.Code, oauthErr, msg string) error {
	st := status.New(code, msg)
	withDetail, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: oauthErr,
		Domain: OAuthErrorDomain,
	})
	if err != nil {
		return st.Err()
	}
	return withDetail.Err()
}

func oauthGrantProto(g *authstore.OAuthGrant) *authpb.OAuthGrant {
	if g == nil {
		return nil
	}
	out := &authpb.OAuthGrant{
		GrantId:            g.GrantID,
		UserId:             g.UserID,
		EnterpriseId:       g.EnterpriseID,
		ClientId:           g.ClientID,
		ClientName:         g.ClientName,
		Scopes:             append([]string(nil), g.Scopes...),
		AgentSelectors:     append([]string(nil), g.AgentSelectors...),
		DatasetSelectors:   append([]string(nil), g.DatasetSelectors...),
		SubjectSelectors:   append([]string(nil), g.SubjectSelectors...),
		MemoryScope:        g.MemoryScope,
		Approvers:          append([]string(nil), g.Approvers...),
		Quorum:             g.Quorum,
		ApprovalTtlSeconds: g.ApprovalTTLSeconds,
		Resource:           g.Resource,
	}
	if !g.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(g.CreatedAt)
	}
	if !g.LastUsedAt.IsZero() {
		out.LastUsedAt = timestamppb.New(g.LastUsedAt)
	}
	if !g.RevokedAt.IsZero() {
		out.RevokedAt = timestamppb.New(g.RevokedAt)
	}
	return out
}

// validateOAuthRedirectURI enforces HTTPS or loopback HTTP with no wildcards or
// fragments.
func validateOAuthRedirectURI(raw string) (*url.URL, error) {
	if raw == "" || strings.Contains(raw, "*") {
		return nil, errors.New("redirect_uri must be an exact URL without wildcards")
	}
	if len(raw) > 2048 {
		return nil, errors.New("redirect_uri is too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("redirect_uri must be a valid absolute URL")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("redirect_uri must not contain a fragment")
	}
	if u.User != nil {
		return nil, errors.New("redirect_uri must not contain userinfo")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	switch scheme {
	case "https":
		return u, nil
	case "http":
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return u, nil
		}
		return nil, errors.New("http redirect_uri is allowed only for loopback addresses")
	default:
		return nil, fmt.Errorf("unsupported redirect_uri scheme %q", scheme)
	}
}

func isCIMDClientID(clientID string) bool {
	u, err := url.Parse(clientID)
	return err == nil && strings.EqualFold(u.Scheme, "https") && u.Hostname() != ""
}

// isBlockedCIMDIP reports whether addr must never be contacted when fetching a
// Client ID Metadata Document (SSRF protection).
func isBlockedCIMDIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() ||
		addr == awsMetaV4 || addr == awsMetaV6 || cgnatPrefix.Contains(addr) {
		return true
	}
	return false
}

func newCIMDHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: cimdTimeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, errors.New("cimd host resolved to no addresses")
			}
			var allowed []netip.Addr
			for _, ip := range ips {
				parsed, ok := netip.AddrFromSlice(ip.IP)
				if !ok || isBlockedCIMDIP(parsed) {
					return nil, fmt.Errorf("cimd host resolved to disallowed address %s", ip.IP)
				}
				allowed = append(allowed, parsed.Unmap())
			}
			var lastErr error
			for _, ip := range allowed {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Transport: transport,
		Timeout:   cimdTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type cimdDocument struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

func (s *oauthService) resolveClient(ctx context.Context, st authstore.Backend, clientID string) (*authstore.OAuthClient, error) {
	if clientID == "" {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "client_id is required.")
	}
	if isCIMDClientID(clientID) {
		return s.resolveCIMDClient(ctx, st, clientID)
	}
	c, err := st.GetOAuthClient(ctx, clientID)
	if errors.Is(err, authstore.ErrOAuthClientNotFound) {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "Unknown OAuth client.")
	}
	if err != nil {
		glog.Errorf("oauth: GetOAuthClient %s: %v", clientID, err)
		return nil, status.Error(codes.Internal, "Failed to load OAuth client.")
	}
	return c, nil
}

func (s *oauthService) resolveCIMDClient(ctx context.Context, st authstore.Backend, clientID string) (*authstore.OAuthClient, error) {
	u, err := url.Parse(clientID)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.Fragment != "" || u.User != nil {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "Invalid Client ID Metadata Document URL.")
	}
	now := s.nowUTC()
	s.cimdMu.Lock()
	if ent, ok := s.cimdCache[clientID]; ok && now.Before(ent.expiresAt) {
		s.cimdMu.Unlock()
		return ent.client, nil
	}
	s.cimdMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, nil)
	if err != nil {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "Invalid Client ID Metadata Document URL.")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		glog.Warningf("oauth: CIMD fetch %s failed: %v", clientID, err)
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "Could not fetch Client ID Metadata Document.")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, fmt.Sprintf("Client ID Metadata Document returned HTTP %d.", resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, cimdMaxBytes+1))
	if err != nil || len(body) > cimdMaxBytes {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "Client ID Metadata Document exceeds size limit.")
	}
	var doc cimdDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "Client ID Metadata Document is not valid JSON.")
	}
	if doc.ClientID != clientID {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "Client ID Metadata Document client_id mismatch.")
	}
	if len(doc.RedirectURIs) == 0 {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRedirectURI, "Client ID Metadata Document must declare redirect_uris.")
	}
	for _, ru := range doc.RedirectURIs {
		if _, err := validateOAuthRedirectURI(ru); err != nil {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRedirectURI, err.Error())
		}
	}
	method := doc.TokenEndpointAuthMethod
	if method == "" {
		method = "none"
	}
	if method != "none" {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidClient, "Unsupported token_endpoint_auth_method in metadata document.")
	}
	client := &authstore.OAuthClient{
		ClientID:        doc.ClientID,
		ClientName:      truncateStr(strings.TrimSpace(doc.ClientName), 256),
		ClientURI:       truncateStr(strings.TrimSpace(doc.ClientURI), 2048),
		RedirectURIs:    doc.RedirectURIs,
		TokenAuthMethod: method,
		IsCIMD:          true,
		LastUsedAt:      now,
	}
	if err := st.UpsertOAuthClient(ctx, client); err != nil {
		glog.Warningf("oauth: cache CIMD client %s in store: %v", clientID, err)
	}
	s.cimdMu.Lock()
	if len(s.cimdCache) >= cimdCacheMax {
		for k, v := range s.cimdCache {
			if !now.Before(v.expiresAt) {
				delete(s.cimdCache, k)
			}
		}
	}
	s.cimdCache[clientID] = cimdCacheEntry{client: client, expiresAt: now.Add(cimdCacheTTL)}
	s.cimdMu.Unlock()
	return client, nil
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func normalizeResource(r string) string {
	return strings.TrimRight(strings.TrimSpace(r), "/")
}

func matchesResource(resource, expected string) bool {
	if resource == "" {
		return true
	}
	return expected != "" && normalizeResource(resource) == normalizeResource(expected)
}

func authenticateClient(c *authstore.OAuthClient, secret string) bool {
	switch c.TokenAuthMethod {
	case "", "none":
		return true
	case "client_secret_basic", "client_secret_post":
		if secret == "" || c.ClientSecretHash == "" {
			return false
		}
		got := token.HashOAuthClientSecret(secret)
		return subtle.ConstantTimeCompare([]byte(got), []byte(c.ClientSecretHash)) == 1
	default:
		return false
	}
}

func appendQueryParams(rawURL string, params map[string]string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// RegisterOAuthClient implements RFC 7591 Dynamic Client Registration.
func (s *oauthService) RegisterOAuthClient(ctx context.Context, in *authpb.RegisterOAuthClientRequest) (*authpb.RegisterOAuthClientResponse, error) {
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if len(in.GetRedirectUris()) == 0 {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRedirectURI, "At least one redirect_uri is required.")
	}
	if len(in.GetRedirectUris()) > 16 {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRedirectURI, "At most 16 redirect_uris are allowed.")
	}
	for _, ru := range in.GetRedirectUris() {
		if _, err := validateOAuthRedirectURI(ru); err != nil {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRedirectURI, err.Error())
		}
	}
	method := strings.TrimSpace(in.GetTokenEndpointAuthMethod())
	if method == "" {
		method = "none"
	}
	switch method {
	case "none", "client_secret_basic", "client_secret_post":
	default:
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRequest, "Unsupported token_endpoint_auth_method.")
	}
	grantTypes := in.GetGrantTypes()
	if len(grantTypes) == 0 {
		grantTypes = []string{"authorization_code", "refresh_token"}
	}
	for _, gt := range grantTypes {
		if gt != "authorization_code" && gt != "refresh_token" {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRequest, fmt.Sprintf("Unsupported grant_type %q.", gt))
		}
	}
	respTypes := in.GetResponseTypes()
	if len(respTypes) == 0 {
		respTypes = []string{"code"}
	}
	for _, rt := range respTypes {
		if rt != "code" {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRequest, fmt.Sprintf("Unsupported response_type %q.", rt))
		}
	}

	now := s.nowUTC()
	clientID := clientPrefix + uuid.NewString()
	var secretRaw, secretHash string
	if method != "none" {
		secretRaw, secretHash, err = token.NewOAuthClientSecret()
		if err != nil {
			return nil, status.Error(codes.Internal, "Failed to generate client secret.")
		}
	}
	client := &authstore.OAuthClient{
		ClientID:         clientID,
		ClientSecretHash: secretHash,
		ClientName:       truncateStr(strings.TrimSpace(in.GetClientName()), 256),
		ClientURI:        truncateStr(strings.TrimSpace(in.GetClientUri()), 2048),
		RedirectURIs:     append([]string(nil), in.GetRedirectUris()...),
		TokenAuthMethod:  method,
		IsCIMD:           false,
		CreatedAt:        now,
		LastUsedAt:       now,
	}
	if err := st.UpsertOAuthClient(ctx, client); err != nil {
		glog.Errorf("oauth: UpsertOAuthClient: %v", err)
		return nil, status.Error(codes.Internal, "Failed to register OAuth client.")
	}
	// Opportunistically prune stale ungranted DCR clients.
	go func() {
		pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := st.PruneUnusedOAuthClients(pctx, now.Add(-oauthDCRPruneAge), oauthDCRPruneBatch); err != nil {
			glog.Warningf("oauth: PruneUnusedOAuthClients: %v", err)
		}
	}()
	return &authpb.RegisterOAuthClientResponse{
		ClientId:                client.ClientID,
		ClientSecret:            secretRaw,
		ClientIdIssuedAt:        timestamppb.New(now),
		ClientName:              client.ClientName,
		ClientUri:               client.ClientURI,
		RedirectUris:            client.RedirectURIs,
		TokenEndpointAuthMethod: client.TokenAuthMethod,
		GrantTypes:              grantTypes,
		ResponseTypes:           respTypes,
		Scope:                   in.GetScope(),
	}, nil
}

// StartOAuthAuthorization validates the authorization request and stores a
// short-lived pending request. Invalid client_id or redirect_uri returns an
// error directly so the proxy never redirects to an unverified URI.
func (s *oauthService) StartOAuthAuthorization(ctx context.Context, in *authpb.StartOAuthAuthorizationRequest) (*authpb.StartOAuthAuthorizationResponse, error) {
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	client, err := s.resolveClient(ctx, st, strings.TrimSpace(in.GetClientId()))
	if err != nil {
		return nil, err
	}
	redirectURI := strings.TrimSpace(in.GetRedirectUri())
	if redirectURI == "" || !slices.Contains(client.RedirectURIs, redirectURI) {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRedirectURI, "redirect_uri does not match any registered URI for this client.")
	}
	state := in.GetState()
	oauthErrResp := func(code, desc string) *authpb.StartOAuthAuthorizationResponse {
		return &authpb.StartOAuthAuthorizationResponse{
			OauthError:            code,
			OauthErrorDescription: desc,
			RedirectUri:           redirectURI,
			State:                 state,
		}
	}
	if in.GetResponseType() != "code" {
		return oauthErrResp(OAuthErrUnsupportedResponseType, "Only response_type=code is supported."), nil
	}
	if in.GetCodeChallenge() == "" || in.GetCodeChallengeMethod() != "S256" {
		return oauthErrResp(OAuthErrInvalidRequest, "PKCE with code_challenge_method=S256 is required."), nil
	}
	resource := strings.TrimSpace(in.GetResource())
	if !matchesResource(resource, in.GetExpectedResource()) {
		return oauthErrResp(OAuthErrInvalidTarget, "The requested resource does not match this server's /mcp endpoint."), nil
	}
	if resource == "" {
		resource = strings.TrimSpace(in.GetExpectedResource())
	}
	now := s.nowUTC()
	reqID := requestPrefix + uuid.NewString()
	req := &authstore.OAuthAuthRequest{
		RequestID:           reqID,
		ClientID:            client.ClientID,
		RedirectURI:         redirectURI,
		CodeChallenge:       in.GetCodeChallenge(),
		CodeChallengeMethod: "S256",
		State:               state,
		Resource:            resource,
		Scope:               strings.TrimSpace(in.GetScope()),
		ExpiresAt:           now.Add(oauthAuthRequestTTL),
	}
	if err := st.CreateOAuthAuthRequest(ctx, req); err != nil {
		glog.Errorf("oauth: CreateOAuthAuthRequest: %v", err)
		return nil, status.Error(codes.Internal, "Failed to start OAuth authorization.")
	}
	return &authpb.StartOAuthAuthorizationResponse{
		RequestId:   reqID,
		RedirectUri: redirectURI,
		State:       state,
	}, nil
}

// DescribeOAuthRequest returns pending request metadata for the consent page.
func (s *oauthService) DescribeOAuthRequest(ctx context.Context, in *authpb.DescribeOAuthRequestRequest) (*authpb.DescribeOAuthRequestResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot inspect OAuth authorization requests.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	reqID := strings.TrimSpace(in.GetRequestId())
	if reqID == "" {
		return nil, status.Error(codes.InvalidArgument, "request_id is required.")
	}
	req, err := st.GetOAuthAuthRequest(ctx, reqID)
	if errors.Is(err, authstore.ErrOAuthRequestNotFound) {
		return nil, status.Error(codes.NotFound, "OAuth authorization request not found.")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to load OAuth authorization request.")
	}
	if !req.ConsumedAt.IsZero() || req.CodeHash != "" {
		return nil, status.Error(codes.FailedPrecondition, "This OAuth authorization request has already been completed.")
	}
	if !s.nowUTC().Before(req.ExpiresAt) {
		return nil, status.Error(codes.FailedPrecondition, "This OAuth authorization request has expired.")
	}
	client, err := st.GetOAuthClient(ctx, req.ClientID)
	if err != nil && !errors.Is(err, authstore.ErrOAuthClientNotFound) {
		return nil, status.Error(codes.Internal, "Failed to load OAuth client.")
	}
	var clientName, clientURI string
	var isCIMD bool
	if client != nil {
		clientName = client.ClientName
		clientURI = client.ClientURI
		isCIMD = client.IsCIMD
	}
	var redirectHost string
	if u, err := url.Parse(req.RedirectURI); err == nil {
		redirectHost = u.Host
	}
	return &authpb.DescribeOAuthRequestResponse{
		RequestId:    req.RequestID,
		ClientId:     req.ClientID,
		ClientName:   clientName,
		ClientUri:    clientURI,
		RedirectUri:  req.RedirectURI,
		RedirectHost: redirectHost,
		IsCimd:       isCIMD,
		Resource:     req.Resource,
		Scope:        req.Scope,
		ExpiresAt:    timestamppb.New(req.ExpiresAt),
	}, nil
}

// ApproveOAuthRequest creates a scoped grant with pinned write targets after
// verifying the signed-in human holds every conferred permission and selector.
func (s *oauthService) ApproveOAuthRequest(ctx context.Context, in *authpb.ApproveOAuthRequestRequest) (*authpb.ApproveOAuthRequestResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot approve OAuth consent requests.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	reqID := strings.TrimSpace(in.GetRequestId())
	if reqID == "" {
		return nil, status.Error(codes.InvalidArgument, "request_id is required.")
	}
	req, err := st.GetOAuthAuthRequest(ctx, reqID)
	if errors.Is(err, authstore.ErrOAuthRequestNotFound) {
		return nil, status.Error(codes.NotFound, "OAuth authorization request not found.")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to load OAuth authorization request.")
	}
	now := s.nowUTC()
	if !req.ConsumedAt.IsZero() || req.CodeHash != "" {
		return nil, status.Error(codes.FailedPrecondition, "This OAuth authorization request has already been completed.")
	}
	if !now.Before(req.ExpiresAt) {
		return nil, status.Error(codes.FailedPrecondition, "This OAuth authorization request has expired.")
	}

	entID := strings.TrimSpace(in.GetEnterpriseId())
	if entID == "" {
		entID = id.EnterpriseID
	}
	liveGrant, err := st.ResolveForUser(ctx, id.UserID, entID)
	if errors.Is(err, authstore.ErrNotMember) {
		return nil, status.Error(codes.PermissionDenied, "You are not a member of that enterprise.")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "Could not verify enterprise permissions.")
	}

	// Validate requested permissions against catalog, management exclusion, and live grants.
	scopeSet := authz.NewSet()
	for _, raw := range in.GetScopes() {
		p := authz.Permission(strings.TrimSpace(raw))
		if !authz.IsKnown(p) {
			return nil, status.Errorf(codes.InvalidArgument, "Unknown permission %q.", p)
		}
		if authz.IsManagement(p) {
			return nil, status.Errorf(codes.InvalidArgument, "Management permission %q cannot be granted via OAuth.", p)
		}
		if !liveGrant.Permissions.Has(p) {
			return nil, status.Errorf(codes.PermissionDenied, "You do not hold the %q permission in this enterprise.", p)
		}
		scopeSet.Add(p)
	}
	if len(scopeSet) == 0 {
		return nil, status.Error(codes.InvalidArgument, "At least one permission scope must be granted.")
	}

	// Validate selectors per namespace against the user's live reach.
	agentSet, err := authz.ParseSelectorSet(authz.NamespaceAgent, in.GetAgentSelectors())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	datasetSet, err := authz.ParseSelectorSet(authz.NamespaceDataset, in.GetDatasetSelectors())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	subjectSet, err := authz.ParseSelectorSet(authz.NamespaceSubject, in.GetSubjectSelectors())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	for ns, selSet := range map[authz.Namespace]authz.SelectorSet{
		authz.NamespaceAgent:   agentSet,
		authz.NamespaceDataset: datasetSet,
		authz.NamespaceSubject: subjectSet,
	} {
		if !liveGrant.Selectors.For(ns).Contains(selSet) {
			return nil, status.Errorf(codes.PermissionDenied, "Your reach does not cover all requested %s selectors.", ns)
		}
	}

	memScope := strings.TrimSpace(in.GetMemoryScope())
	if memScope != "" {
		if !scopeSet.Has(authz.AgentMemoryWrite) {
			return nil, status.Error(codes.InvalidArgument, "Granting a memory write target requires agent.memory:write.")
		}
		if !agentSet.Match(memScope) && !subjectSet.Match(memScope) {
			return nil, status.Error(codes.InvalidArgument, "The memory write target must be covered by the granted agent or subject selectors.")
		}
	}

	var approvers []string
	for _, raw := range in.GetApprovers() {
		a := strings.ToLower(strings.TrimSpace(raw))
		if a == "" {
			continue
		}
		if !oauthEmailRE.MatchString(a) {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid approver email %q.", a)
		}
		if !slices.Contains(approvers, a) {
			approvers = append(approvers, a)
		}
	}
	if len(approvers) > oauthMaxApprovers {
		return nil, status.Errorf(codes.InvalidArgument, "At most %d approvers may be configured.", oauthMaxApprovers)
	}
	quorum := strings.ToLower(strings.TrimSpace(in.GetQuorum()))
	ttlSecs := in.GetApprovalTtlSeconds()
	if len(approvers) > 0 {
		if !scopeSet.Has(authz.ApprovalRequestsCreate) {
			return nil, status.Error(codes.InvalidArgument, "Granting approvers requires approval.requests:create.")
		}
		if quorum == "" {
			quorum = "any"
		}
		if quorum != "any" && quorum != "all" {
			return nil, status.Error(codes.InvalidArgument, "quorum must be any or all.")
		}
		if ttlSecs < 0 || ttlSecs > oauthMaxApprovalTTLSecs {
			return nil, status.Errorf(codes.InvalidArgument, "approval_ttl_seconds must be between 0 and %d.", oauthMaxApprovalTTLSecs)
		}
	} else {
		if quorum != "" || ttlSecs != 0 {
			return nil, status.Error(codes.InvalidArgument, "quorum and approval_ttl_seconds require at least one approver.")
		}
	}

	var clientName string
	if c, err := st.GetOAuthClient(ctx, req.ClientID); err == nil && c != nil {
		clientName = c.ClientName
	}
	codeRaw, codeHash, err := token.NewOAuthCode()
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to mint authorization code.")
	}
	scopeStrings := make([]string, 0, len(scopeSet))
	for _, p := range scopeSet.Slice() {
		scopeStrings = append(scopeStrings, string(p))
	}
	grant := &authstore.OAuthGrant{
		GrantID:            grantPrefix + uuid.NewString(),
		UserID:             id.UserID,
		EnterpriseID:       entID,
		ClientID:           req.ClientID,
		ClientName:         clientName,
		Scopes:             scopeStrings,
		AgentSelectors:     agentSet.Strings(),
		DatasetSelectors:   datasetSet.Strings(),
		SubjectSelectors:   subjectSet.Strings(),
		MemoryScope:        memScope,
		Approvers:          approvers,
		Quorum:             quorum,
		ApprovalTTLSeconds: ttlSecs,
		Resource:           req.Resource,
	}
	if err := st.ApproveOAuthAuthRequest(ctx, reqID, grant, codeHash, now.Add(oauthAuthCodeTTL), now); err != nil {
		switch {
		case errors.Is(err, authstore.ErrOAuthRequestNotFound):
			return nil, status.Error(codes.NotFound, "OAuth authorization request not found.")
		case errors.Is(err, authstore.ErrOAuthRequestConsumed):
			return nil, status.Error(codes.FailedPrecondition, "This OAuth authorization request has already been completed.")
		case errors.Is(err, authstore.ErrOAuthRequestExpired):
			return nil, status.Error(codes.FailedPrecondition, "This OAuth authorization request has expired.")
		default:
			glog.Errorf("oauth: ApproveOAuthAuthRequest %s: %v", reqID, err)
			return nil, status.Error(codes.Internal, "Failed to approve OAuth authorization request.")
		}
	}
	redirectURL, err := appendQueryParams(req.RedirectURI, map[string]string{
		"code":  codeRaw,
		"state": req.State,
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to build redirect URL.")
	}
	return &authpb.ApproveOAuthRequestResponse{
		RedirectUrl: redirectURL,
		Grant:       oauthGrantProto(grant),
	}, nil
}

// DenyOAuthRequest consumes the pending request and returns an access_denied redirect URL.
func (s *oauthService) DenyOAuthRequest(ctx context.Context, in *authpb.DenyOAuthRequestRequest) (*authpb.DenyOAuthRequestResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot deny OAuth consent requests.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	reqID := strings.TrimSpace(in.GetRequestId())
	if reqID == "" {
		return nil, status.Error(codes.InvalidArgument, "request_id is required.")
	}
	req, err := st.DenyOAuthAuthRequest(ctx, reqID, s.nowUTC())
	if err != nil {
		switch {
		case errors.Is(err, authstore.ErrOAuthRequestNotFound):
			return nil, status.Error(codes.NotFound, "OAuth authorization request not found.")
		case errors.Is(err, authstore.ErrOAuthRequestConsumed):
			return nil, status.Error(codes.FailedPrecondition, "This OAuth authorization request has already been completed.")
		case errors.Is(err, authstore.ErrOAuthRequestExpired):
			return nil, status.Error(codes.FailedPrecondition, "This OAuth authorization request has expired.")
		default:
			glog.Errorf("oauth: DenyOAuthAuthRequest %s: %v", reqID, err)
			return nil, status.Error(codes.Internal, "Failed to deny OAuth authorization request.")
		}
	}
	redirectURL, err := appendQueryParams(req.RedirectURI, map[string]string{
		"error": OAuthErrAccessDenied,
		"state": req.State,
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to build redirect URL.")
	}
	return &authpb.DenyOAuthRequestResponse{RedirectUrl: redirectURL}, nil
}

// ExchangeOAuthToken exchanges an authorization code or rotates a refresh token.
func (s *oauthService) ExchangeOAuthToken(ctx context.Context, in *authpb.ExchangeOAuthTokenRequest) (*authpb.ExchangeOAuthTokenResponse, error) {
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	clientID := strings.TrimSpace(in.GetClientId())
	client, err := s.resolveClient(ctx, st, clientID)
	if err != nil {
		return nil, err
	}
	if !authenticateClient(client, in.GetClientSecret()) {
		return nil, oauthStatus(codes.Unauthenticated, OAuthErrInvalidClient, "Invalid client credentials.")
	}
	if !matchesResource(strings.TrimSpace(in.GetResource()), in.GetExpectedResource()) {
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidTarget, "The requested resource does not match this server's /mcp endpoint.")
	}

	now := s.nowUTC()
	switch in.GetGrantType() {
	case "authorization_code":
		code := strings.TrimSpace(in.GetCode())
		verifier := in.GetCodeVerifier()
		redirectURI := strings.TrimSpace(in.GetRedirectUri())
		if code == "" || verifier == "" || redirectURI == "" {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidRequest, "code, code_verifier, and redirect_uri are required.")
		}
		req, grant, err := st.ConsumeOAuthCode(ctx, token.HashOAuthCode(code), clientID, redirectURI, now)
		if errors.Is(err, authstore.ErrOAuthCodeInvalid) {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidGrant, "Authorization code is invalid, expired, or already used.")
		}
		if err != nil {
			glog.Errorf("oauth: ConsumeOAuthCode: %v", err)
			return nil, status.Error(codes.Internal, "Failed to exchange authorization code.")
		}
		if !token.VerifyPKCES256(verifier, req.CodeChallenge) {
			_, _ = st.RevokeOAuthGrant(ctx, grant.EnterpriseID, grant.GrantID, now)
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidGrant, "PKCE verification failed.")
		}
		accessRaw, accessHash, err := token.NewOAuthAccessToken()
		if err != nil {
			return nil, status.Error(codes.Internal, "Failed to mint access token.")
		}
		refreshRaw, refreshHash, err := token.NewOAuthRefreshToken()
		if err != nil {
			return nil, status.Error(codes.Internal, "Failed to mint refresh token.")
		}
		familyID := uuid.NewString()
		accessTok := &authstore.OAuthToken{
			TokenHash: accessHash,
			GrantID:   grant.GrantID,
			Kind:      authstore.OAuthTokenKindAccess,
			FamilyID:  familyID,
			ExpiresAt: now.Add(oauthAccessTokenTTL),
		}
		refreshTok := &authstore.OAuthToken{
			TokenHash: refreshHash,
			GrantID:   grant.GrantID,
			Kind:      authstore.OAuthTokenKindRefresh,
			FamilyID:  familyID,
			ExpiresAt: now.Add(oauthRefreshTokenTTL),
		}
		if err := st.IssueOAuthTokens(ctx, accessTok, refreshTok); err != nil {
			glog.Errorf("oauth: IssueOAuthTokens: %v", err)
			return nil, status.Error(codes.Internal, "Failed to issue OAuth tokens.")
		}
		return &authpb.ExchangeOAuthTokenResponse{
			AccessToken:  accessRaw,
			RefreshToken: refreshRaw,
			TokenType:    "Bearer",
			ExpiresIn:    int64(oauthAccessTokenTTL / time.Second),
			Scope:        strings.Join(grant.Scopes, " "),
		}, nil

	case "refresh_token":
		rawRefresh := strings.TrimSpace(in.GetRefreshToken())
		if rawRefresh == "" || !strings.HasPrefix(rawRefresh, token.OAuthRefreshPrefix) {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidGrant, "Refresh token is invalid.")
		}
		accessRaw, accessHash, err := token.NewOAuthAccessToken()
		if err != nil {
			return nil, status.Error(codes.Internal, "Failed to mint access token.")
		}
		refreshRaw, refreshHash, err := token.NewOAuthRefreshToken()
		if err != nil {
			return nil, status.Error(codes.Internal, "Failed to mint refresh token.")
		}
		newAccess := &authstore.OAuthToken{
			TokenHash: accessHash,
			Kind:      authstore.OAuthTokenKindAccess,
			ExpiresAt: now.Add(oauthAccessTokenTTL),
		}
		newRefresh := &authstore.OAuthToken{
			TokenHash: refreshHash,
			Kind:      authstore.OAuthTokenKindRefresh,
			ExpiresAt: now.Add(oauthRefreshTokenTTL),
		}
		grant, err := st.RotateOAuthRefreshToken(ctx, token.HashOAuthRefreshToken(rawRefresh), clientID, newAccess, newRefresh, now)
		if errors.Is(err, authstore.ErrOAuthTokenReused) {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidGrant, "Refresh token was already used; the grant has been revoked.")
		}
		if errors.Is(err, authstore.ErrOAuthTokenInvalid) {
			return nil, oauthStatus(codes.InvalidArgument, OAuthErrInvalidGrant, "Refresh token is invalid or revoked.")
		}
		if err != nil {
			glog.Errorf("oauth: RotateOAuthRefreshToken: %v", err)
			return nil, status.Error(codes.Internal, "Failed to rotate refresh token.")
		}
		return &authpb.ExchangeOAuthTokenResponse{
			AccessToken:  accessRaw,
			RefreshToken: refreshRaw,
			TokenType:    "Bearer",
			ExpiresIn:    int64(oauthAccessTokenTTL / time.Second),
			Scope:        strings.Join(grant.Scopes, " "),
		}, nil

	default:
		return nil, oauthStatus(codes.InvalidArgument, OAuthErrUnsupportedGrantType, "Unsupported grant_type.")
	}
}

// RevokeOAuthToken implements RFC 7009 idempotent token revocation.
func (s *oauthService) RevokeOAuthToken(ctx context.Context, in *authpb.RevokeOAuthTokenRequest) (*authpb.RevokeOAuthTokenResponse, error) {
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if clientID := strings.TrimSpace(in.GetClientId()); clientID != "" {
		c, err := st.GetOAuthClient(ctx, clientID)
		if err == nil && c != nil && !authenticateClient(c, in.GetClientSecret()) {
			return nil, oauthStatus(codes.Unauthenticated, OAuthErrInvalidClient, "Invalid client credentials.")
		}
	}
	raw := strings.TrimSpace(in.GetToken())
	if raw == "" {
		return &authpb.RevokeOAuthTokenResponse{}, nil
	}
	var hash string
	switch {
	case strings.HasPrefix(raw, token.OAuthAccessPrefix):
		hash = token.HashOAuthAccessToken(raw)
	case strings.HasPrefix(raw, token.OAuthRefreshPrefix):
		hash = token.HashOAuthRefreshToken(raw)
	default:
		return &authpb.RevokeOAuthTokenResponse{}, nil
	}
	if err := st.RevokeOAuthToken(ctx, hash, s.nowUTC()); err != nil {
		glog.Errorf("oauth: RevokeOAuthToken: %v", err)
		return nil, status.Error(codes.Internal, "Failed to revoke OAuth token.")
	}
	return &authpb.RevokeOAuthTokenResponse{}, nil
}

func canManageEnterpriseGrants(ctx context.Context) bool {
	perms, ok := authz.FromContext(ctx)
	return ok && (perms.Has(authz.IAMApiKeysRevoke) || perms.Has(authz.IAMMembersManage))
}

// ListOAuthGrants lists OAuth grants for the caller, or for the active
// enterprise when include_enterprise is true and the caller is an admin.
func (s *oauthService) ListOAuthGrants(ctx context.Context, in *authpb.ListOAuthGrantsRequest) (*authpb.ListOAuthGrantsResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot list OAuth grants.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	includeEnterprise := in.GetIncludeEnterprise()
	if includeEnterprise && !canManageEnterpriseGrants(ctx) {
		return nil, status.Error(codes.PermissionDenied, "Admin permission is required to list enterprise OAuth grants.")
	}
	grants, err := st.ListOAuthGrants(ctx, id.UserID, id.EnterpriseID, includeEnterprise)
	if err != nil {
		glog.Errorf("oauth: ListOAuthGrants: %v", err)
		return nil, status.Error(codes.Internal, "Failed to list OAuth grants.")
	}
	out := make([]*authpb.OAuthGrant, 0, len(grants))
	for _, g := range grants {
		out = append(out, oauthGrantProto(g))
	}
	return &authpb.ListOAuthGrantsResponse{Grants: out}, nil
}

// RevokeOAuthGrant revokes a grant owned by the caller, or any grant in the
// active enterprise when called by an admin.
func (s *oauthService) RevokeOAuthGrant(ctx context.Context, in *authpb.RevokeOAuthGrantRequest) (*authpb.RevokeOAuthGrantResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot revoke OAuth grants.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	grantID := strings.TrimSpace(in.GetGrantId())
	if grantID == "" {
		return nil, status.Error(codes.InvalidArgument, "grant_id is required.")
	}
	g, err := st.GetOAuthGrant(ctx, grantID)
	if errors.Is(err, authstore.ErrOAuthGrantNotFound) || (err == nil && g.EnterpriseID != id.EnterpriseID) {
		return nil, status.Error(codes.NotFound, "OAuth grant not found.")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to load OAuth grant.")
	}
	if g.UserID != id.UserID && !canManageEnterpriseGrants(ctx) {
		return nil, status.Error(codes.PermissionDenied, "You can only revoke your own OAuth grants.")
	}
	revokedAt, err := st.RevokeOAuthGrant(ctx, id.EnterpriseID, grantID, s.nowUTC())
	if errors.Is(err, authstore.ErrOAuthGrantNotFound) {
		return nil, status.Error(codes.NotFound, "OAuth grant not found.")
	}
	if err != nil {
		glog.Errorf("oauth: RevokeOAuthGrant %s: %v", grantID, err)
		return nil, status.Error(codes.Internal, "Failed to revoke OAuth grant.")
	}
	return &authpb.RevokeOAuthGrantResponse{RevokedAt: timestamppb.New(revokedAt)}, nil
}
