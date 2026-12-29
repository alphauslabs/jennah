package subcmds

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// apiClient talks to the jennah proxy over HTTP. The CLI never speaks gRPC:
// every call is an HTTP request to the grpc-gateway, exactly as an outside
// integrator's would be.
//
// The /v1 surface is carried as PROTOJSON of the published request and response
// messages (see authedProto), matching what the runnable examples do. The
// gateway marshals with default protojson, so the wire bytes are identical to
// what hand-built JSON produced — what changes is that field names, enum values,
// and int64 encoding come from the generated types rather than from string
// literals the compiler cannot check.
//
// The /auth endpoints are the exception and stay hand-rolled (see postJSON):
// the browser-loopback and device-code flows are proxy-native and have no proto,
// so there is no message to marshal.
type apiClient struct {
	endpoint string
	http     *http.Client
	// formation is the client for memory formation alone (add-formation-cli). A
	// formation legitimately runs for minutes (two model calls, each bounded by its
	// region's configured timeout), and abandoning the request is expected to cancel
	// it on the platform, so it must not share the 30-second bound every other call
	// has. See formationTimeout.
	formation *http.Client
}

// generalTimeout bounds every request except formation: a read or a write that
// has not answered in this long is stuck, and should fail in seconds.
const generalTimeout = 30 * time.Second

// formationTimeout is how long a formation request may run before the CLI gives
// up: the platform's own request ceiling, which is also the load balancer's
// backend timeout for the API. The CLI cannot know a region's configured model
// timeout, and this is the true outer limit, so nothing on this side gives up on a
// formation the platform would still finish. A var only so tests can shorten it.
var formationTimeout = 30 * time.Minute

// schemaDeclareTimeout bounds a schema declaration. The server spends up to its
// declaration budget (50s, dsstore.DeclareWaitBudget) issuing and waiting on the
// schema change before answering, so the general 30-second bound abandoned slow but
// healthy declarations: the platform carried on and the caller saw a transport error
// instead of the PENDING answer the budget exists to give. This leaves room past the
// budget for settling the catalog and the trip through the proxy.
const schemaDeclareTimeout = 90 * time.Second

func newClient(endpoint string) *apiClient {
	return &apiClient{
		endpoint:  strings.TrimRight(endpoint, "/"),
		http:      &http.Client{Timeout: generalTimeout},
		formation: &http.Client{Timeout: formationTimeout},
	}
}

// formationClient returns the formation client, building one for an apiClient
// constructed without it (a test's literal, say).
func (c *apiClient) formationClient() *http.Client {
	if c.formation != nil {
		return c.formation
	}
	return &http.Client{Timeout: formationTimeout}
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

type deviceStartResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	Interval                int64  `json:"interval"`
	ExpiresIn               int64  `json:"expires_in"`
}

type devicePollResponse struct {
	Status       string `json:"status"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

// postJSON POSTs body as JSON to path and decodes the JSON response into out
// (out may be nil). A non-2xx response becomes an error carrying the body.
func (c *apiClient) postJSON(ctx context.Context, path string, body, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return newAPIError(resp)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// exchangeCode redeems the loopback one-time code for tokens (POST /auth/token).
func (c *apiClient) exchangeCode(ctx context.Context, code string) (*tokenResponse, error) {
	var out tokenResponse
	if err := c.postJSON(ctx, "/auth/token", map[string]string{"code": code}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// refresh re-mints an access token in place (POST /auth/refresh), keeping the
// session's current enterprise scope.
func (c *apiClient) refresh(ctx context.Context, refreshToken string) (*tokenResponse, error) {
	return c.refreshTo(ctx, refreshToken, "")
}

// refreshTo re-mints an access token (POST /auth/refresh). When enterpriseID is
// non-empty it switches the active enterprise: the re-minted token is scoped to
// that enterprise (which the caller must be a member of) instead of the
// session's current one. Empty enterpriseID refreshes in place.
func (c *apiClient) refreshTo(ctx context.Context, refreshToken, enterpriseID string) (*tokenResponse, error) {
	body := map[string]string{"refresh_token": refreshToken}
	if enterpriseID != "" {
		body["enterprise_id"] = enterpriseID
	}
	var out tokenResponse
	if err := c.postJSON(ctx, "/auth/refresh", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// deviceStart begins the device-code flow (POST /auth/device/start).
func (c *apiClient) deviceStart(ctx context.Context, provider string) (*deviceStartResponse, error) {
	var out deviceStartResponse
	if err := c.postJSON(ctx, "/auth/device/start", map[string]string{"provider": provider}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// devicePoll checks device-login progress (POST /auth/device/poll).
func (c *apiClient) devicePoll(ctx context.Context, deviceCode string) (*devicePollResponse, error) {
	var out devicePollResponse
	if err := c.postJSON(ctx, "/auth/device/poll", map[string]string{"device_code": deviceCode}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// whoami calls the authenticated WhoAmI endpoint, returning the response plus
// the HTTP status code so callers can detect a 401 and refresh.
func (c *apiClient) whoami(ctx context.Context, accessToken string) (*authpb.WhoAmIResponse, int, error) {
	var out authpb.WhoAmIResponse
	status, err := c.authedProto(ctx, http.MethodGet, "/v1/whoami", accessToken, nil, &out)
	if err != nil || status == http.StatusUnauthorized {
		return nil, status, err
	}
	return &out, status, nil
}

// logout revokes the refresh session (POST /auth/logout). Logout is
// authenticated, so the access token is sent as a bearer.
func (c *apiClient) logout(ctx context.Context, accessToken, refreshToken string) error {
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(map[string]string{"refresh_token": refreshToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/auth/logout", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return newAPIError(resp)
	}
	return nil
}

// protojsonUnmarshal is the decoder every /v1 response goes through.
//
// DiscardUnknown is deliberate and load-bearing: a backend newer than the CLI's
// vendored SDK will send fields the generated type has never heard of, and a
// strict decode would turn every such deployment into a hard failure. Ignoring
// them degrades to "the CLI shows what it knows about", which is the behavior the
// hand-built map decoding had for free and must not be lost in the move to typed
// messages.
var protojsonUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// requestUnmarshal is the decoder for a caller's own request file, and is strict
// where protojsonUnmarshal is lenient (fix-cli-request-unknown-fields). A field
// the CLI does not know is never sent, so tolerating one in a request only ever
// sent a different request than the file described. normalizeRequest refuses an
// unknown key first, with its path; this is the backstop for anything that walk
// does not enter.
var requestUnmarshal = protojson.UnmarshalOptions{}

// authedProto performs an authenticated /v1 request carrying protojson.
//
// in and out are the published request and response messages; either may be nil
// (a GET has no body, a DELETE may have no response the caller wants). It
// returns the HTTP status so callers can detect a 401 and refresh, mirroring
// whoami.
//
// Path parameters are NOT read from in: a route carries them, and the gateway
// overwrites the body's copy with the path's. Callers escape them into path and
// leave the field unset, so there is one place a dataset or agent id comes from.
func (c *apiClient) authedProto(ctx context.Context, method, path, accessToken string, in, out proto.Message) (int, error) {
	return c.authedProtoVia(ctx, c.http, method, path, accessToken, in, out)
}

// authedProtoVia is authedProto over a given HTTP client, for the one call
// (formation) whose latency does not fit the general request timeout.
func (c *apiClient) authedProtoVia(ctx context.Context, hc *http.Client, method, path, accessToken string, in, out proto.Message) (int, error) {
	// A dry run stops HERE, at the one place every versioned request passes
	// through, rather than at each command's call site: a per-command check is
	// something a new command can forget, and forgetting it would mean --dry-run
	// silently wrote.
	//
	// Only state-changing methods are intercepted. A read changes nothing, and
	// the reads a command makes before its write (the catalog, the current
	// schema) are what let it show the request it would have sent.
	if params.DryRun && method != http.MethodGet {
		return 0, printDryRun(method, path, in)
	}
	var body io.Reader
	if in != nil {
		b, err := protojson.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return resp.StatusCode, nil
	}
	if resp.StatusCode >= 300 {
		err := newAPIError(resp)
		if resp.StatusCode == http.StatusNotFound {
			if h := reachHint(path); h != "" {
				err = err.withHint("%s", h)
			}
		}
		return resp.StatusCode, err
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	return resp.StatusCode, protojsonUnmarshal.Unmarshal(raw, out)
}

// listLocations lists the places tenant resources can be created in
// (GET /v1/locations), and what each one is provisioned for. This is a public
// discovery endpoint (operator topology, no tenant data), so it is called without a
// credential and needs no login.
//
// It replaces the retired GET /v1/regions: a region and a location are the same
// kind of thing, and the platform now publishes both surfaces' places as one list.
func (c *apiClient) listLocations(ctx context.Context, out *platformpb.ListLocationsResponse) error {
	return c.getPublicProto(ctx, "/v1/locations", out)
}

func (c *apiClient) getCapabilities(ctx context.Context, out *platformpb.GetCapabilitiesResponse) error {
	return c.getPublicProto(ctx, "/v1/capabilities", out)
}

func (c *apiClient) healthz(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return newAPIError(resp)
	}
	return nil
}

func (c *apiClient) getPublicProto(ctx context.Context, path string, out proto.Message) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return newAPIError(resp)
	}
	if out == nil {
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	return protojsonUnmarshal.Unmarshal(raw, out)
}

// listPermissions reads the fixed RBAC permission catalog (GET /v1/permissions).
//
// Authenticated but grant-free: any member may read it, since it is discovery
// metadata describing what is grantable rather than anything about the caller.
// It IS entitlement-gated behind the custom-roles capability, so a tier without
// that capability cannot read the catalog even though it can still mint a scoped
// key. Callers must degrade rather than fail when this returns an error.
func (c *apiClient) listPermissions(ctx context.Context, accessToken string, out *authpb.ListPermissionsResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, "/v1/permissions", accessToken, nil, out)
}

// createApiKey mints an enterprise-scoped API key and returns its one-time
// secret (POST /v1/apikeys).
func (c *apiClient) createApiKey(ctx context.Context, accessToken string, in *authpb.CreateApiKeyRequest, out *authpb.CreateApiKeyResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/apikeys", accessToken, in, out)
}

// listApiKeys lists the active enterprise's keys as non-secret metadata
// (GET /v1/apikeys), with optional pagination query parameters.
//
// Today's backend ignores those parameters and returns every key with an empty
// continuation token. They are carried anyway so the caller's exhaustion walk has
// somewhere to put a token the day the server starts issuing one.
func (c *apiClient) listApiKeys(ctx context.Context, accessToken string, q url.Values, out *authpb.ListApiKeysResponse) (int, error) {
	path := "/v1/apikeys"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return c.authedProto(ctx, http.MethodGet, path, accessToken, nil, out)
}

// revokeApiKey revokes one key (POST /v1/apikeys/{key_id}:revoke). Revocation is
// a custom method rather than a DELETE because the row survives with RevokedAt
// set: the record that a key existed and was killed is the point.
func (c *apiClient) revokeApiKey(ctx context.Context, accessToken, keyID string, out *authpb.RevokeApiKeyResponse) (int, error) {
	path := "/v1/apikeys/" + url.PathEscape(keyID) + ":revoke"
	return c.authedProto(ctx, http.MethodPost, path, accessToken, &authpb.RevokeApiKeyRequest{}, out)
}

// agentPath builds a route under one agent workspace. The id is a path
// parameter, so it is escaped here and left unset on the request message.
func agentPath(id, suffix string) string {
	return "/v1/agents/" + url.PathEscape(id) + suffix
}

// scopePath builds a route under one memory scope of either kind, on the same
// terms as agentPath.
//
// This is the general form of agentPath: an agent workspace is a scope of kind
// `agent`, and the two route families reach one handler, so a scope of either kind
// is addressable here. Which selector namespace authorizes the call follows the
// scope's kind as the platform resolves it, never the family the path came from.
func scopePath(id, suffix string) string {
	return "/v1/scopes/" + url.PathEscape(id) + suffix
}

// routePath is one of the two memory route families, agentPath or scopePath. The
// memory calls take it rather than hard-coding a prefix, so one client method
// serves both spellings of a command and the two cannot drift apart.
type routePath func(id, suffix string) string

// datasetPath builds a route under one dataset, on the same terms as agentPath.
func datasetPath(id, suffix string) string {
	return "/v1/datasets/" + url.PathEscape(id) + suffix
}

// listMembers lists the active enterprise's members (GET /v1/members), with
// optional pagination query parameters. Gated by iam.members:read, which is
// DATA-plane class, so an API key may hold it.
func (c *apiClient) listMembers(ctx context.Context, accessToken string, q url.Values, out *authpb.ListMembersResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/members", q), accessToken, nil, out)
}

// listRoles lists the enterprise's CUSTOM roles (GET /v1/roles); the built-in
// three are not rows in it. Gated by iam.roles:read, also data-plane class.
func (c *apiClient) listRoles(ctx context.Context, accessToken string, q url.Values, out *authpb.ListRolesResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/roles", q), accessToken, nil, out)
}

// rolePath builds a route under one role, on the same terms as agentPath.
func rolePath(id string) string {
	return "/v1/roles/" + url.PathEscape(id)
}

// getRole reads one custom role (GET /v1/roles/{role_id}). Gated by
// iam.roles:read, data-plane class, so an API key may hold it.
func (c *apiClient) getRole(ctx context.Context, accessToken, roleID string, out *authpb.GetRoleResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, rolePath(roleID), accessToken, nil, out)
}

// createRole defines a custom role (POST /v1/roles). Gated by iam.roles:manage,
// which is management-class; a non-empty selector set additionally requires that
// namespace's access:manage, enforced by the handler against the caller's own
// reach.
func (c *apiClient) createRole(ctx context.Context, accessToken string, in *authpb.CreateRoleRequest, out *authpb.CreateRoleResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/roles", accessToken, in, out)
}

// updateRole rewrites a custom role (PATCH /v1/roles/{role_id}).
//
// PATCH IS A MISNOMER ON TWO OF ITS FIELDS. name and permissions have no
// presence and the platform writes both unconditionally, so a request omitting
// one empties it; only the two selector fields merge by presence. Every caller
// here must go through buildUpdateRoleRequest, which sends the complete intended
// state for the first two and omits the second two unless they are being changed.
func (c *apiClient) updateRole(ctx context.Context, accessToken, roleID string, in *authpb.UpdateRoleRequest, out *authpb.UpdateRoleResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPatch, rolePath(roleID), accessToken, in, out)
}

// deleteRole removes a custom role (DELETE /v1/roles/{role_id}). Gated by
// iam.roles:manage. The platform refuses with FailedPrecondition while any member
// still holds the role; nothing cascades.
func (c *apiClient) deleteRole(ctx context.Context, accessToken, roleID string, out *authpb.DeleteRoleResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, rolePath(roleID), accessToken, nil, out)
}

// inviteMember creates an invitation and returns its ONE-TIME token
// (POST /v1/invitations). Gated by iam.members:invite, which is management-class.
func (c *apiClient) inviteMember(ctx context.Context, accessToken string, in *authpb.InviteMemberRequest, out *authpb.InviteMemberResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/invitations", accessToken, in, out)
}

// listInvitations lists PENDING invitations (GET /v1/invitations). It never
// returns a token value. Gated by iam.members:invite — a read behind a
// management-class permission, which is why an API key cannot call it.
func (c *apiClient) listInvitations(ctx context.Context, accessToken string, q url.Values, out *authpb.ListInvitationsResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/invitations", q), accessToken, nil, out)
}

// revokeInvitation kills one pending invitation
// (POST /v1/invitations/{invitation_id}:revoke).
func (c *apiClient) revokeInvitation(ctx context.Context, accessToken, invitationID string, out *authpb.RevokeInvitationResponse) (int, error) {
	path := "/v1/invitations/" + url.PathEscape(invitationID) + ":revoke"
	return c.authedProto(ctx, http.MethodPost, path, accessToken, &authpb.RevokeInvitationRequest{}, out)
}

// acceptInvitation redeems an invite token, joining the caller to the inviting
// enterprise (POST /v1/invitations:accept). Carries NO catalog permission: it is
// self-service, and the token is the authorization.
func (c *apiClient) acceptInvitation(ctx context.Context, accessToken string, in *authpb.AcceptInvitationRequest, out *authpb.AcceptInvitationResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/invitations:accept", accessToken, in, out)
}

// changeMemberRole assigns a built-in or custom role to one member
// (POST /v1/members/{user_id}:setRole). Gated by iam.members:manage.
func (c *apiClient) changeMemberRole(ctx context.Context, accessToken, userID string, in *authpb.ChangeMemberRoleRequest, out *authpb.ChangeMemberRoleResponse) (int, error) {
	path := "/v1/members/" + url.PathEscape(userID) + ":setRole"
	return c.authedProto(ctx, http.MethodPost, path, accessToken, in, out)
}

func (c *apiClient) addEnterpriseDomain(ctx context.Context, accessToken string, in *authpb.AddEnterpriseDomainRequest, out *authpb.AddEnterpriseDomainResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/auth/v1/enterprise/domains", accessToken, in, out)
}

func (c *apiClient) verifyEnterpriseDomain(ctx context.Context, accessToken, domainID string, out *authpb.VerifyEnterpriseDomainResponse) (int, error) {
	path := "/auth/v1/enterprise/domains/" + url.PathEscape(domainID) + ":verify"
	return c.authedProto(ctx, http.MethodPost, path, accessToken, &authpb.VerifyEnterpriseDomainRequest{}, out)
}

func (c *apiClient) listEnterpriseDomains(ctx context.Context, accessToken string, out *authpb.ListEnterpriseDomainsResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, "/auth/v1/enterprise/domains", accessToken, nil, out)
}

func (c *apiClient) removeEnterpriseDomain(ctx context.Context, accessToken, domainID string, out *authpb.RemoveEnterpriseDomainResponse) (int, error) {
	path := "/auth/v1/enterprise/domains/" + url.PathEscape(domainID)
	return c.authedProto(ctx, http.MethodDelete, path, accessToken, nil, out)
}

func (c *apiClient) listJoinableEnterprises(ctx context.Context, accessToken string, out *authpb.ListJoinableEnterprisesResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, "/auth/v1/joinable-enterprises", accessToken, nil, out)
}

func (c *apiClient) joinEnterpriseByDomain(ctx context.Context, accessToken, enterpriseID string, out *authpb.JoinEnterpriseByDomainResponse) (int, error) {
	path := "/auth/v1/joinable-enterprises/" + url.PathEscape(enterpriseID) + ":join"
	return c.authedProto(ctx, http.MethodPost, path, accessToken, &authpb.JoinEnterpriseByDomainRequest{}, out)
}

// removeMember removes one member (DELETE /v1/members/{user_id}). Carries no
// static permission: authorization is DYNAMIC, decided in the handler, because
// self-removal is allowed without iam.members:manage.
func (c *apiClient) removeMember(ctx context.Context, accessToken, userID string, out *authpb.RemoveMemberResponse) (int, error) {
	path := "/v1/members/" + url.PathEscape(userID)
	return c.authedProto(ctx, http.MethodDelete, path, accessToken, nil, out)
}

// updateEnterprise updates the active enterprise's display name (PATCH /v1/org).
func (c *apiClient) updateEnterprise(ctx context.Context, accessToken string, in *authpb.UpdateEnterpriseRequest, out *authpb.UpdateEnterpriseResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPatch, "/v1/org", accessToken, in, out)
}

// transferRoot atomically transfers root ownership of the active enterprise to
// another member (POST /v1/org:transferRoot).
func (c *apiClient) transferRoot(ctx context.Context, accessToken string, in *authpb.TransferRootRequest, out *authpb.TransferRootResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/org:transferRoot", accessToken, in, out)
}

// memoryVocabularyPath addresses a memory vocabulary at one level.
//
// All three vocabulary operations reach ONE route, and the level is the scope id
// in the query string: an empty one means the enterprise-level default, which is
// the platform's own encoding of it (an empty path segment would be a malformed
// URL). The scope id is therefore query-escaped rather than path-escaped, and the
// enterprise form carries no query string at all rather than an empty parameter,
// so the two levels are distinguishable in a proxy log.
//
// The route is under /v1/memory rather than /v1/org: the vocabulary is memory
// configuration, not an enterprise setting, and it moved off the enterprise
// resource along with its permission (fix-vocabulary-permissions).
func memoryVocabularyPath(scopeID string) string {
	const base = "/v1/memory/vocabulary"
	if scopeID == "" {
		return base
	}
	return withQuery(base, url.Values{"scopeId": []string{scopeID}})
}

// getMemoryVocabulary reads what is DECLARED at one level and what RESOLVES for
// it (GET /v1/memory/vocabulary).
//
// Gated by agent.vocabulary:read, which is NOT management-class: learning what
// classifies a scope's memory is not the act of changing it, so an API key holding
// that permission may call this even though it can never call the other two.
func (c *apiClient) getMemoryVocabulary(ctx context.Context, accessToken, scopeID string, out *agentpb.GetMemoryVocabularyResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, memoryVocabularyPath(scopeID), accessToken, nil, out)
}

// declareMemoryVocabulary declares the vocabulary at one level
// (PUT /v1/memory/vocabulary), REPLACING whatever is declared there.
//
// Gated by agent.vocabulary:manage, which is management-class, so no API key
// can reach it: declaring a vocabulary changes how formation behaves for every
// scope it resolves for, and an agent must not retune the classification of its
// own memory.
//
// The request's scope_id MUST be set in the body. This route maps the whole body
// onto the request, so the gateway never reads the query string on PUT: a
// scopeId carried only there is dropped and the declaration lands at the
// enterprise level. The query string still carries it (memoryVocabularyPath is
// shared with GET and DELETE, where it is the only carrier), which is harmless.
func (c *apiClient) declareMemoryVocabulary(ctx context.Context, accessToken, scopeID string, in *agentpb.DeclareMemoryVocabularyRequest, out *agentpb.DeclareMemoryVocabularyResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPut, memoryVocabularyPath(scopeID), accessToken, in, out)
}

// removeMemoryVocabulary removes the declaration at one level
// (DELETE /v1/memory/vocabulary), restoring inheritance rather than turning
// classification off. Gated by agent.vocabulary:manage, as declaring is.
//
// A level that declares nothing answers NOT FOUND, which is reported as the
// platform expressed it: "there was nothing to remove" and "the removal happened"
// are different answers, and softening the first into the second would tell a
// caller their command did something it did not do.
func (c *apiClient) removeMemoryVocabulary(ctx context.Context, accessToken, scopeID string, out *agentpb.RemoveMemoryVocabularyResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, memoryVocabularyPath(scopeID), accessToken, nil, out)
}

// withQuery appends encoded query parameters to a path, if there are any.
func withQuery(path string, q url.Values) string {
	if enc := q.Encode(); enc != "" {
		return path + "?" + enc
	}
	return path
}

// getBillingState reads the active enterprise's plan: its tier, the source that
// owns it, and every subscription bound to it (GET /v1/billing).
//
// Gated by billing.plan:read, which a member holds, and exempt from the
// entitlement gate: a caller whose tier has become unusable must still be able to
// read the state that explains how to recover.
func (c *apiClient) getBillingState(ctx context.Context, accessToken string, out *billingpb.GetBillingStateResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, "/v1/billing", accessToken, nil, out)
}

// setFormationOverageCap sets the active enterprise's overage multiple (PUT
// /v1/billing/formation-overage-cap).
//
// No permission confers it: the server checks the caller's live role (root or
// admin) and refuses any API key first. The request field has no presence, so a
// multiple of 0 travels as an empty body, which the server reads as 0.
func (c *apiClient) setFormationOverageCap(ctx context.Context, accessToken string, in *billingpb.SetFormationOverageCapRequest, out *billingpb.SetFormationOverageCapResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPut, "/v1/billing/formation-overage-cap", accessToken, in, out)
}

// getFormationTokenUsage reads the active enterprise's formation token usage as
// aggregated buckets (GET /v1/billing/usage/formation-tokens). The filter travels
// as dotted query parameters (filter.scopeId and so on), mirroring the request's
// nested message.
func (c *apiClient) getFormationTokenUsage(ctx context.Context, accessToken string, q url.Values, out *billingpb.GetFormationTokenUsageResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/billing/usage/formation-tokens", q), accessToken, nil, out)
}

// createAgent creates an agent workspace (POST /v1/agents).
func (c *apiClient) createAgent(ctx context.Context, accessToken string, in *agentpb.CreateAgentRequest, out *agentpb.CreateAgentResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/agents", accessToken, in, out)
}

// getAgent reads a single agent workspace (GET /v1/agents/{id}).
func (c *apiClient) getAgent(ctx context.Context, accessToken, id string, out *agentpb.GetAgentResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, agentPath(id, ""), accessToken, nil, out)
}

// listAgents lists the caller's agent workspaces (GET /v1/agents), with optional
// pagination query parameters.
func (c *apiClient) listAgents(ctx context.Context, accessToken string, q url.Values, out *agentpb.ListAgentsResponse) (int, error) {
	path := "/v1/agents"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return c.authedProto(ctx, http.MethodGet, path, accessToken, nil, out)
}

// deleteAgent deletes an agent workspace and returns the deletion receipt
// (DELETE /v1/agents/{id}).
func (c *apiClient) deleteAgent(ctx context.Context, accessToken, id string, out *agentpb.DeleteAgentResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, agentPath(id, ""), accessToken, nil, out)
}

// createScope creates a memory scope of either kind (POST /v1/scopes). The kind
// is a required field of the request: the platform rejects an unspecified one
// rather than defaulting it, so nothing here supplies a default either.
func (c *apiClient) createScope(ctx context.Context, accessToken string, in *agentpb.CreateScopeRequest, out *agentpb.CreateScopeResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/scopes", accessToken, in, out)
}

// getScope reads a single memory scope of either kind (GET /v1/scopes/{id}).
func (c *apiClient) getScope(ctx context.Context, accessToken, id string, out *agentpb.GetScopeResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, scopePath(id, ""), accessToken, nil, out)
}

// listScopes lists the caller's scopes (GET /v1/scopes), with optional pagination
// and an optional `kind` filter. An absent filter returns both kinds.
func (c *apiClient) listScopes(ctx context.Context, accessToken string, q url.Values, out *agentpb.ListScopesResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/scopes", q), accessToken, nil, out)
}

// deleteScope destroys a scope of either kind and returns the erasure receipt
// (DELETE /v1/scopes/{id}). It is the same cascade that destroys an agent
// workspace, because both kinds are rows in one root table.
func (c *apiClient) deleteScope(ctx context.Context, accessToken, id string, out *agentpb.DeleteScopeResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, scopePath(id, ""), accessToken, nil, out)
}

// queryMemory runs a read-only memory query against one scope
// (POST /v1/{scopes|agents}/{id}/memory:query).
func (c *apiClient) queryMemory(ctx context.Context, accessToken string, rp routePath, id string, in *agentpb.QueryMemoryRequest, out *agentpb.QueryMemoryResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, rp(id, "/memory:query"), accessToken, in, out)
}

// inspectMemory lists a scope's stored memory rows without a query anchor
// (POST /v1/{scopes|agents}/{id}/memory:inspect), for debugging.
func (c *apiClient) inspectMemory(ctx context.Context, accessToken string, rp routePath, id string, in *agentpb.InspectMemoryRequest, out *agentpb.InspectMemoryResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, rp(id, "/memory:inspect"), accessToken, in, out)
}

// formMemory submits conversation turns for formation
// (POST /v1/{scopes|agents}/{id}/memory:form), returning the receipt that says
// what extraction decided about each candidate.
//
// The request's formation_key is what makes a re-issue idempotent: the platform
// returns the ORIGINAL receipt rather than re-running extraction when a key it
// has already seen arrives again. Callers that depend on that (the MCP server's
// write and outcome tools are one caller reaching this twice on purpose) must
// derive the key from the content alone, never from anything the caller holds.
func (c *apiClient) formMemory(ctx context.Context, accessToken string, rp routePath, id string, in *agentpb.FormMemoryRequest, out *agentpb.FormMemoryResponse) (int, error) {
	// The formation client, not the general one: see formationTimeout. Both the
	// `form` command and `jnh mcp` reach formation here.
	return c.authedProtoVia(ctx, c.formationClient(), http.MethodPost, rp(id, "/memory:form"), accessToken, in, out)
}

// submitFormation enqueues an asynchronous memory formation
// (POST /v1/{scopes|agents}/{id}/formations) and returns immediately with the
// accepted Formation record. Uses the general HTTP client rather than the
// formation client because submission does not wait for model calls.
func (c *apiClient) submitFormation(ctx context.Context, accessToken string, rp routePath, id string, in *agentpb.SubmitFormationRequest, out *agentpb.SubmitFormationResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, rp(id, "/formations"), accessToken, in, out)
}

// getFormation reads the current state of a submitted memory formation
// (GET /v1/{scopes|agents}/{id}/formations/{formation_id}).
func (c *apiClient) getFormation(ctx context.Context, accessToken string, rp routePath, id, formationID string, out *agentpb.GetFormationResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, rp(id, "/formations/"+url.PathEscape(formationID)), accessToken, nil, out)
}

// commitMemory writes one transactional batch across a scope's memory sections
// (POST /v1/{scopes|agents}/{id}/memory:commit).
func (c *apiClient) commitMemory(ctx context.Context, accessToken string, rp routePath, id string, in *agentpb.CommitMemoryRequest, out *agentpb.CommitMemoryResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, rp(id, "/memory:commit"), accessToken, in, out)
}

// supersedeChunk closes one vector chunk's validity window and inserts its
// replacement (POST /v1/{scopes|agents}/{id}/vectors/chunks:supersede).
func (c *apiClient) supersedeChunk(ctx context.Context, accessToken string, rp routePath, id string, in *agentpb.SupersedeChunkRequest, out *agentpb.SupersedeChunkResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, rp(id, "/vectors/chunks:supersede"), accessToken, in, out)
}

// supersedeEdge closes one graph edge's validity window and inserts its
// replacement (POST /v1/{scopes|agents}/{id}/graph/edges:supersede).
func (c *apiClient) supersedeEdge(ctx context.Context, accessToken string, rp routePath, id string, in *agentpb.SupersedeEdgeRequest, out *agentpb.SupersedeEdgeResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, rp(id, "/graph/edges:supersede"), accessToken, in, out)
}

// createDataset creates an application dataset (POST /v1/datasets).
func (c *apiClient) createDataset(ctx context.Context, accessToken string, in *datastorepb.CreateDatasetRequest, out *datastorepb.CreateDatasetResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/datasets", accessToken, in, out)
}

// getDataset reads a single dataset (GET /v1/datasets/{id}).
func (c *apiClient) getDataset(ctx context.Context, accessToken, id string, out *datastorepb.GetDatasetResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, datasetPath(id, ""), accessToken, nil, out)
}

// listDatasets lists the caller's datasets (GET /v1/datasets), with optional
// pagination query parameters.
func (c *apiClient) listDatasets(ctx context.Context, accessToken string, q url.Values, out *datastorepb.ListDatasetsResponse) (int, error) {
	path := "/v1/datasets"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return c.authedProto(ctx, http.MethodGet, path, accessToken, nil, out)
}

// deleteDataset deletes a dataset and returns the deletion receipt
// (DELETE /v1/datasets/{id}).
func (c *apiClient) deleteDataset(ctx context.Context, accessToken, id string, out *datastorepb.DeleteDatasetResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, datasetPath(id, ""), accessToken, nil, out)
}

// getSchema reads a dataset's logical table catalog
// (GET /v1/datasets/{id}/schema).
func (c *apiClient) getSchema(ctx context.Context, accessToken, id string, out *datastorepb.GetSchemaResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, datasetPath(id, "/schema"), accessToken, nil, out)
}

// declareTables declares or evolves a dataset's tables
// (POST /v1/datasets/{id}/schema:declare).
func (c *apiClient) declareTables(ctx context.Context, accessToken, id string, in *datastorepb.DeclareTablesRequest, out *datastorepb.DeclareTablesResponse) (int, error) {
	return c.authedProtoVia(ctx, c.declareClient(), http.MethodPost, datasetPath(id, "/schema:declare"), accessToken, in, out)
}

// declareClient is the general client with the declaration's longer timeout (see
// schemaDeclareTimeout). It shares the general client's transport.
func (c *apiClient) declareClient() *http.Client {
	hc := &http.Client{Timeout: schemaDeclareTimeout}
	if c.http != nil {
		hc.Transport = c.http.Transport
	}
	return hc
}

// queryData runs a structured read against one dataset
// (POST /v1/datasets/{id}/data:query).
func (c *apiClient) queryData(ctx context.Context, accessToken, id string, in *datastorepb.QueryDataRequest, out *datastorepb.QueryDataResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, datasetPath(id, "/data:query"), accessToken, in, out)
}

// commitData applies a transactional set of row operations to one dataset
// (POST /v1/datasets/{id}/data:commit).
func (c *apiClient) commitData(ctx context.Context, accessToken, id string, in *datastorepb.CommitDataRequest, out *datastorepb.CommitDataResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, datasetPath(id, "/data:commit"), accessToken, in, out)
}

// approvalPath builds a route under one approval, on the same terms as agentPath.
func approvalPath(id, suffix string) string {
	return "/v1/approvals/" + url.PathEscape(id) + suffix
}

// createApproval raises an approval request (POST /v1/approvals).
func (c *apiClient) createApproval(ctx context.Context, accessToken string, in *approvalpb.CreateApprovalRequest, out *approvalpb.CreateApprovalResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/approvals", accessToken, in, out)
}

// getApproval reads one approval with its approvers and decisions
// (GET /v1/approvals/{id}).
func (c *apiClient) getApproval(ctx context.Context, accessToken, id string, out *approvalpb.GetApprovalResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, approvalPath(id, ""), accessToken, nil, out)
}

// listApprovals lists the caller's approvals (GET /v1/approvals).
func (c *apiClient) listApprovals(ctx context.Context, accessToken string, q url.Values, out *approvalpb.ListApprovalsResponse) (int, error) {
	path := "/v1/approvals"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return c.authedProto(ctx, http.MethodGet, path, accessToken, nil, out)
}

// cancelApproval withdraws a pending approval (POST /v1/approvals/{id}:cancel).
func (c *apiClient) cancelApproval(ctx context.Context, accessToken, id string, out *approvalpb.CancelApprovalResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, approvalPath(id, ":cancel"), accessToken,
		&approvalpb.CancelApprovalRequest{}, out)
}

// waitApproval blocks server-side until the approval is terminal or the wait
// elapses (POST /v1/approvals/{id}:wait).
func (c *apiClient) waitApproval(ctx context.Context, accessToken, id string, in *approvalpb.WaitApprovalRequest, out *approvalpb.WaitApprovalResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, approvalPath(id, ":wait"), accessToken, in, out)
}

// resendApproval re-arms delivery for a pending approval's approvers
// (POST /v1/approvals/{approval_id}:resend).
//
// Gated by approval.requests:create rather than by a read permission: it sends
// mail, so it is a create-class act however much it looks like a retry. That
// permission is data-plane class, so an API key may hold it.
func (c *apiClient) resendApproval(ctx context.Context, accessToken, id string, in *approvalpb.ResendApprovalNotificationRequest, out *approvalpb.ResendApprovalNotificationResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, approvalPath(id, ":resend"), accessToken, in, out)
}

// listApprovers lists the enterprise's approver ALLOWLIST (GET /v1/approvers) —
// the addresses and domains this enterprise may name as approvers despite their
// not being members. Members are not on it and need no entry.
//
// Gated by approval.approvers:read, which is data-plane class, so an API key may
// hold it.
func (c *apiClient) listApprovers(ctx context.Context, accessToken string, q url.Values, out *approvalpb.ListApproversResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/approvers", q), accessToken, nil, out)
}

// addApprover admits one address or one domain (POST /v1/approvers).
//
// Gated by approval.approvers:manage, which is MANAGEMENT class: no API key can
// ever hold it, and the handler refuses a key-authenticated caller a second time
// on its own. Both exist because an agent that could widen who the platform will
// email on its behalf turns the platform into an unbranded phishing channel.
func (c *apiClient) addApprover(ctx context.Context, accessToken string, in *approvalpb.AddApproverRequest, out *approvalpb.AddApproverResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/approvers", accessToken, in, out)
}

// removeApprover withdraws one allowlist entry (DELETE /v1/approvers/{entry_id}).
// Same management-class gate as addApprover.
func (c *apiClient) removeApprover(ctx context.Context, accessToken, entryID string, out *approvalpb.RemoveApproverResponse) (int, error) {
	path := "/v1/approvers/" + url.PathEscape(entryID)
	return c.authedProto(ctx, http.MethodDelete, path, accessToken, nil, out)
}

// reachHint explains what a NOT-FOUND means on the paths where it covers two things.
//
// The platform answers a resource the caller cannot reach exactly as it answers one that
// does not exist, deliberately, so that a refusal discloses nobody's resource ids
// (fix-scope-existence-disclosure). That is right for the wire and unhelpful at a
// terminal: someone whose selectors were narrowed sees "not found" for a scope they
// were reading yesterday, and the honest reading is "gone, or not yours".
//
// It attaches HERE, at the one place every versioned request passes through, rather than
// at each command: a per-command hint is something a new command can forget, and
// forgetting it would leave the least obvious failure the least explained. The hint is
// advisory and never replaces the platform's own message.
func reachHint(path string) string {
	for prefix, noun := range map[string]string{
		"/v1/scopes/":   "scope",
		"/v1/agents/":   "agent workspace",
		"/v1/datasets/": "dataset",
	} {
		if strings.HasPrefix(path, prefix) && len(path) > len(prefix) {
			return fmt.Sprintf("no %s with that ID is readable: it may not exist, or your selectors may not "+
				"cover it (the platform answers both the same way on purpose)", noun)
		}
	}
	return ""
}
