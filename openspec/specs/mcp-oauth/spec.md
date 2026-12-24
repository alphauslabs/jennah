# mcp-oauth Specification

## Purpose

Adds an OAuth 2.1 authorization server for Jennah's `/mcp` endpoint so browser-based chat connectors (such as claude.ai and ChatGPT) and OAuth-capable MCP hosts can authenticate users via their existing IdP and receive short-lived, revocable, least-privilege tokens bound strictly to `/mcp`.

## Requirements

### Requirement: Protected resource and authorization server metadata discovery
When `--console-base-url` is configured, `jennah-proxy` SHALL serve RFC 9728 Protected Resource Metadata at `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp`, RFC 8414 Authorization Server Metadata at `/.well-known/oauth-authorization-server`, and include `resource_metadata` in `/mcp`'s `401` `WWW-Authenticate` header.

#### Scenario: Discovery endpoints advertise OAuth 2.1 endpoints and capabilities
- **WHEN** a client requests `/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/mcp`, or `/.well-known/oauth-authorization-server` on an OAuth-enabled proxy
- **THEN** the response returns JSON naming `resource`, `authorization_servers`, `authorization_endpoint`, `token_endpoint`, `registration_endpoint`, `revocation_endpoint`, `code_challenge_methods_supported: ["S256"]`, and `client_id_metadata_document_supported: true`

#### Scenario: Unauthenticated MCP request returns resource metadata challenge
- **WHEN** a client calls `POST /mcp` without a valid bearer credential on an OAuth-enabled proxy
- **THEN** the proxy responds with HTTP `401` and `WWW-Authenticate: Bearer realm="jennah", resource_metadata="<publicBaseURL>/.well-known/oauth-protected-resource/mcp"`

#### Scenario: OAuth endpoints remain disabled when console base URL is unset
- **WHEN** `jennah-proxy` runs without `--console-base-url`
- **THEN** the `.well-known` and `/oauth/*` routes return `404`, and `/mcp` `401` responses omit `resource_metadata`

### Requirement: Dynamic Client Registration with abuse controls
When OAuth is enabled, `POST /oauth/register` SHALL register OAuth clients (RFC 7591) with validated redirect URIs (HTTPS only, or `http://localhost` / `http://127.0.0.1` loopback), enforce request-size and per-IP rate limits, and store only hashed secrets for confidential clients.

#### Scenario: Public PKCE client registers successfully
- **WHEN** a client submits a valid RFC 7591 registration payload with an HTTPS `redirect_uri` and `token_endpoint_auth_method: "none"`
- **THEN** the endpoint returns HTTP `201` with a generated `client_id` and the registered metadata

#### Scenario: Unsafe or malformed redirect URI is rejected
- **WHEN** a registration payload includes a non-HTTPS non-loopback `redirect_uri`, a wildcard URI, or a `javascript:` URI
- **THEN** the endpoint rejects the request with HTTP `400` and `error: "invalid_redirect_uri"`

#### Scenario: Excessive registration attempts are rate-limited
- **WHEN** a single source IP exceeds the DCR rate limit
- **THEN** the endpoint responds with HTTP `429` without persisting a client record

### Requirement: Client ID Metadata Document resolution
The authorization and token endpoints SHALL accept an `https://` URL `client_id` by fetching its JSON metadata document over HTTPS with SSRF protections (blocking loopback, private, link-local, and cloud metadata IPs), capping response size, disabling redirects, and verifying that the document's `client_id` matches the requested URL.

#### Scenario: Valid HTTPS Client ID Metadata Document resolves
- **WHEN** a client initiates `/oauth/authorize` using an `https://` URL `client_id` whose JSON document matches that URL and lists the requested `redirect_uri`
- **THEN** the server accepts the client and proceeds to consent without requiring prior DCR

#### Scenario: Private-IP or mismatched metadata document is refused fail-closed
- **WHEN** a CIMD URL resolves to a private, loopback, link-local, or metadata IP, or returns a mismatched `client_id`
- **THEN** the server rejects the request with HTTP `400` and never forwards credentials or redirects to the client

### Requirement: Authorization endpoint enforces OAuth 2.1, PKCE S256, and resource binding
`GET /oauth/authorize` SHALL require `response_type=code`, a valid `client_id`, an exact registered `redirect_uri`, a `code_challenge` with `code_challenge_method=S256`, and a `resource` matching `<publicBaseURL>/mcp` (when supplied). Valid requests SHALL persist a 10-minute pending request and redirect to `<consoleBaseURL>/oauth/consent?request_id=...`.

#### Scenario: Valid authorization request redirects to Web Console consent
- **WHEN** a client calls `GET /oauth/authorize` with valid `client_id`, exact `redirect_uri`, `response_type=code`, `code_challenge`, `code_challenge_method=S256`, `state`, and matching `resource`
- **THEN** the proxy records a short-lived pending request and redirects the browser to `<consoleBaseURL>/oauth/consent?request_id=<id>`

#### Scenario: Missing PKCE or plain challenge method is rejected
- **WHEN** a client omits `code_challenge` or passes `code_challenge_method=plain`
- **THEN** the authorization endpoint rejects the request with `invalid_request`

#### Scenario: Mismatched redirect URI never triggers a redirect
- **WHEN** `redirect_uri` does not exactly match any URI registered for `client_id`
- **THEN** the endpoint renders an error response directly with HTTP `400` and does not redirect

#### Scenario: Non-matching resource parameter is rejected
- **WHEN** a client supplies a `resource` value other than `<publicBaseURL>/mcp`
- **THEN** the endpoint rejects the request with `invalid_target`

### Requirement: Interactive Web Console consent binds enterprise, reach, and write targets
The `/oauth/consent` page SHALL require a signed-in user session, display client identity and redirect host, let the user select enterprise, read reach (memory scopes, datasets, and Agent Gateway read), and optional write targets (`memory`, `approvers`, `quorum`, and `approval_ttl`), and verify the user holds everything conferred.

#### Scenario: Unauthenticated visitor signs in and returns to consent
- **WHEN** a signed-out user opens `/oauth/consent?request_id=<id>`
- **THEN** the console redirects through the existing login flow and returns to the same consent request

#### Scenario: Approving consent issues a single-use authorization code
- **WHEN** a signed-in user approves the request with valid reach and optional write targets they hold
- **THEN** the backend creates a grant, mints a single-use 5-minute authorization code, and redirects to `redirect_uri?code=<code>&state=<state>`

#### Scenario: Conferring unheld permissions or selectors is refused
- **WHEN** a user attempts to approve a grant containing a permission or selector outside their live enterprise reach
- **THEN** the backend rejects approval with `PermissionDenied` and issues no code

#### Scenario: Denying consent redirects with access denied
- **WHEN** the user clicks Deny on `/oauth/consent`
- **THEN** the backend consumes the pending request and redirects to `redirect_uri?error=access_denied&state=<state>`

### Requirement: Token endpoint issues opaque tokens with PKCE and refresh rotation
`POST /oauth/token` SHALL exchange a valid authorization code once (verifying PKCE `S256`, `client_id`, `redirect_uri`, and `resource`) for a 1-hour opaque access token (`jennah_oat_`) and a 30-day rotating opaque refresh token (`jennah_ort_`). Reusing an already-rotated refresh token SHALL revoke the entire grant family.

#### Scenario: Valid authorization code exchanges for opaque tokens
- **WHEN** a client posts `grant_type=authorization_code` with a valid `code`, matching `code_verifier`, `client_id`, `redirect_uri`, and `resource`
- **THEN** the endpoint returns `access_token` (`jennah_oat_...`), `refresh_token` (`jennah_ort_...`), `token_type: "Bearer"`, and `expires_in: 3600`

#### Scenario: Wrong PKCE verifier or replayed authorization code fails
- **WHEN** a client presents an incorrect `code_verifier` or reuses a previously consumed `code`
- **THEN** the endpoint returns HTTP `400` with `error: "invalid_grant"`

#### Scenario: Refreshing rotates tokens and reuse revokes the grant family
- **WHEN** a client exchanges a valid `refresh_token` and later replays that superseded `refresh_token`
- **THEN** the first refresh succeeds with a new token pair, and the replay fails with `invalid_grant` while immediately revoking the entire grant and all active tokens

### Requirement: Delegated OAuth access tokens intersect live membership and block admin actions
Bearer credentials prefixed with `jennah_oat_` SHALL resolve to a delegated identity (`ViaOAuth: true`) whose effective permissions and selectors are the intersection of the consented grant and the user's live enterprise membership. All management-class permissions SHALL be stripped, and human-only operations SHALL be refused.

#### Scenario: Valid OAuth access token reads consented resources
- **WHEN** a caller presents a valid `jennah_oat_` token on `/mcp` for resources covered by both the grant and live membership
- **THEN** the call succeeds with the intersected permissions and selectors

#### Scenario: Narrowing membership or removing the user takes effect immediately
- **WHEN** the user is removed from the enterprise or loses a role permission after consenting
- **THEN** the next request using the existing `jennah_oat_` token fails with `PermissionDenied` or `Unauthenticated`

#### Scenario: Management and human-only operations are denied
- **WHEN** a caller presents a `jennah_oat_` token to modify gateway policies, decide an approval, manage API keys, or approve OAuth consent
- **THEN** the server refuses the call with `PermissionDenied`

### Requirement: Grant-pinned write targets and backward compatibility on `/mcp`
For a `jennah_oat_` caller on bare `/mcp`, `jennah-proxy` SHALL apply the grant's consented `memory`, `approvers`, `quorum`, and `approval_ttl` settings, and SHALL refuse query parameters that name a different write target or approval policy. Static `jennah_sk_` API keys, `jnh mcp` JWTs, and browser `Origin` (`403`) rejection SHALL remain unchanged.

#### Scenario: Bare `/mcp` publishes write tools pinned to the grant
- **WHEN** a `jennah_oat_` token whose grant pins `memory: "support.bot-01"` calls `POST /mcp` with no query string
- **THEN** `remember_conversation` and `formation_outcome` are published and write only to `support.bot-01`

#### Scenario: Conflicting query parameters on `/mcp` are refused
- **WHEN** a `jennah_oat_` caller requests `/mcp?memory=other.agent` where the grant pins `support.bot-01` (or no write scope)
- **THEN** `jennah-proxy` refuses the request with HTTP `403`

#### Scenario: Existing authentication paths and origin refusal remain intact
- **WHEN** clients call `/mcp` with a `jennah_sk_` API key, via `jnh mcp`, or with a browser `Origin` header
- **THEN** API-key and `jnh mcp` flows behave identically to before, and browser `Origin` requests return HTTP `403`

### Requirement: Protocol and Web Console grant revocation
`POST /oauth/revoke` (RFC 7009) and the Web Console Connected MCP apps view SHALL allow revoking an OAuth grant or token, immediately invalidating associated `jennah_oat_` and `jennah_ort_` tokens.

#### Scenario: Revoking a connected app in the Web Console invalidates tokens immediately
- **WHEN** a user (or enterprise admin) revokes a connected MCP app in the Web Console
- **THEN** the next `/mcp` call carrying that grant's `jennah_oat_` token fails with HTTP `401`

#### Scenario: RFC 7009 revocation succeeds idempotently
- **WHEN** a client posts a valid or unknown token to `POST /oauth/revoke`
- **THEN** the endpoint returns HTTP `200` and, if the token belonged to an active grant, invalidates that grant and its token family
