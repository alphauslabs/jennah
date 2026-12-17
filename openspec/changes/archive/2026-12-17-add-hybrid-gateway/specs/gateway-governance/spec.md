## ADDED Requirements

### Requirement: Per-enterprise gateway tokens authenticate remote agentgateway instances
The platform SHALL allow enterprise administrators holding `gateway.policies:manage` to create, list, and revoke enterprise-scoped gateway tokens (`jennah_gw_` prefix) stored across both PostgreSQL and Cloud Spanner. Only the SHA-256 hash and metadata (`token_id`, `name`, `last4`, timestamps) SHALL be persisted; the raw token SHALL be returned once on creation. Token mutation RPCs SHALL be management-class and refused for API-key callers.

#### Scenario: Admin mints a remote gateway token
- **WHEN** an enterprise admin calls `CreateGatewayToken` with name `"aws-prod-vpc"`
- **THEN** the platform stores only the SHA-256 hash, returns a `jennah_gw_` raw token once, and subsequent `ListGatewayTokens` calls return metadata without the raw secret

#### Scenario: API key cannot mint or revoke gateway tokens
- **WHEN** a caller authenticated with a `jennah_sk_` API key calls `CreateGatewayToken` or `RevokeGatewayToken`
- **THEN** the platform refuses the request with gRPC `PermissionDenied`

#### Scenario: Revoked gateway token is rejected promptly
- **WHEN** an enterprise admin revokes an active gateway token via `RevokeGatewayToken`
- **THEN** the local token cache is invalidated immediately and subsequent `ext_authz` or OTLP calls presenting that token fail with gRPC `Unauthenticated`

### Requirement: Enterprise-bound gateway tokens strictly isolate ext_authz and OTLP traffic
Both `ext_authz` and `OTLPReceiver` SHALL accept an active `jennah_gw_` token in `x-jennah-gateway-secret` alongside the operator `gateway.sharedSecret`. When authenticated with a `jennah_gw_` token, `ext_authz` SHALL reject any caller credential belonging to a different enterprise with HTTP `403` (`enterprise_mismatch`), and `OTLPReceiver` SHALL reject any span whose `x-jennah-org-id` does not match the token's enterprise.

#### Scenario: Remote gateway authorizes a caller from its own enterprise
- **WHEN** a remote `agentgateway` presents a valid `jennah_gw_` token for `ent-a` alongside an API key belonging to `ent-a`
- **THEN** `ext_authz` evaluates `ent-a`'s policies and budgets normally and returns an allow or policy decision

#### Scenario: Remote gateway cannot authorize another enterprise's caller
- **WHEN** a remote `agentgateway` presents a valid `jennah_gw_` token for `ent-a` alongside a valid API key belonging to `ent-b`
- **THEN** `ext_authz` denies the request with HTTP `403` and error type `enterprise_mismatch`, and does not disclose `ent-b` policy details

#### Scenario: Remote gateway cannot spoof OTLP spans for another enterprise
- **WHEN** a remote `agentgateway` presents a valid `jennah_gw_` token for `ent-a` and exports an OTLP span carrying `x-jennah-org-id: ent-b`
- **THEN** `OTLPReceiver` rejects that span, increments `PartialSuccess.RejectedSpans`, and writes no event or budget usage to `ent-b`

#### Scenario: Operator shared secret remains multi-tenant
- **WHEN** a local or operator-managed `agentgateway` presents the configured `gateway.sharedSecret`
- **THEN** `ext_authz` and `OTLPReceiver` authorize and ingest traffic for any enterprise as before

### Requirement: Gateway audit events record and filter by originating gateway token
When an `ext_authz` denial or OTLP span arrives authenticated by a `jennah_gw_` token, Jennah SHALL stamp that token's `token_id` as `gateway_token_id` on the persisted `gateway_events` row directly from the authenticated credential, ignoring any client-supplied span attribute. `ListGatewayEvents` SHALL support filtering by `gateway_token_id`. Calls authenticated by `gateway.sharedSecret` or unauthenticated local development SHALL record an empty `gateway_token_id`.

#### Scenario: Multi-gateway enterprise attributes and filters events per gateway
- **WHEN** `ent-a` runs two remote gateways (`tok-aws` and `tok-gcp`), each exports OTLP spans and triggers an `ext_authz` denial, and an admin calls `ListGatewayEvents` with `gateway_token_id = "tok-aws"`
- **THEN** persisted events carry their respective `gateway_token_id` values and the filtered query returns only events originating from `tok-aws`

#### Scenario: Span attributes cannot spoof another gateway token ID
- **WHEN** a gateway authenticated with `tok-aws` exports an OTLP span containing attribute `x-jennah-gateway-id: tok-gcp`
- **THEN** Jennah stamps `gateway_token_id = "tok-aws"` on the stored event

#### Scenario: Operator shared secret leaves gateway_token_id empty
- **WHEN** a local `agentgateway` authenticates with `gateway.sharedSecret` and exports an OTLP span
- **THEN** the stored event records `gateway_token_id = ""`

### Requirement: Gateway control plane supports fail-closed remote authentication and endpoint discovery
When `gateway.requireAuth` is true, `ext_authz` and `OTLPReceiver` SHALL require either a valid `gateway.sharedSecret` or an active `jennah_gw_` token, rejecting missing or invalid credentials with gRPC `Unauthenticated` even when `gateway.sharedSecret` is empty. `GetGatewayStatus` SHALL return the configured `gateway.publicControlPlaneURL` as `control_plane_endpoint`. Startup SHALL fail when that URL is set without `requireAuth` or `sharedSecret`.

#### Scenario: Public endpoint without authentication
- **WHEN** `gateway.publicControlPlaneURL` is set while `gateway.requireAuth` is false and `gateway.sharedSecret` is empty
- **THEN** the server refuses to start, and the error names the settings

#### Scenario: Unauthenticated call is rejected under requireAuth with no shared secret
- **WHEN** `gateway.requireAuth` is true, `gateway.sharedSecret` is empty, and a client calls `ext_authz` or OTLP `Export` without `x-jennah-gateway-secret`
- **THEN** the server rejects the call with gRPC `Unauthenticated`

#### Scenario: Gateway status reports public control-plane endpoint
- **WHEN** `gateway.publicControlPlaneURL` is set to `"https://jennah-gw.alphaus.cloud"` and an authenticated user calls `GetGatewayStatus`
- **THEN** the response includes `control_plane_endpoint = "https://jennah-gw.alphaus.cloud"`

### Requirement: Request model extraction supports Gemini and Vertex native URL paths
When no Bedrock `/model/<id>/...` path matches, request extraction SHALL parse plural `/models/<model>:<action>` URL paths (Vertex AI and Gemini native endpoints such as `generateContent`), strip the `:<action>` suffix, and URL-unescape the model identifier before policy evaluation. Such a path model follows the path and body agreement rule; a body `model` of `models/<id>` or a resource name ending in `/models/<id>` names the path's model. A client header is never a model source.

#### Scenario: Vertex AI Gemini streaming call matches model policy
- **WHEN** an agent sends a request to `/vertex/v1/projects/p/locations/global/publishers/google/models/gemini-2.5-flash:streamGenerateContent` with no `"model"` field in the JSON body
- **THEN** `ext_authz` extracts `model = "gemini-2.5-flash"` and evaluates enterprise `models` policy patterns against it

#### Scenario: Gemini embedContent body repeats the path model with the models/ prefix
- **WHEN** an agent sends a request to `/v1beta/models/gemini-embedding-001:embedContent` with body `{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"hi"}]}}`
- **THEN** `ext_authz` extracts `model = "gemini-embedding-001"` and evaluates policy against it without a mismatch rejection

#### Scenario: Vertex body names the model by its full resource name
- **WHEN** an agent sends a request to `/vertex/v1/projects/p/locations/global/publishers/google/models/gemini-2.5-flash:generateContent` with body `{"model":"projects/p/locations/global/publishers/google/models/gemini-2.5-flash","contents":[]}`
- **THEN** `ext_authz` extracts `model = "gemini-2.5-flash"` and evaluates policy against it without a mismatch rejection

#### Scenario: A models path without an action is not a model path
- **WHEN** an agent sends a request to `/models/chat/completions` with body `{"model":"gpt-4o","messages":[]}`
- **THEN** `ext_authz` evaluates the body model `gpt-4o`, and does not read a model from the path

#### Scenario: Vertex path model disagrees with the body model
- **WHEN** an agent sends a request to `/vertex/v1/projects/p/locations/global/publishers/google/models/allowed-model:generateContent` with body `{"model":"denied-model"}`
- **THEN** `ext_authz` rejects the request with HTTP `400` and `invalid_request_error` before evaluating any policy rule, and records an audit event with reason `model_mismatch`

#### Scenario: Bedrock singular model path continues to work
- **WHEN** an agent sends a request to `/bedrock/model/anthropic.claude-sonnet-4/converse`
- **THEN** `ext_authz` extracts `model = "anthropic.claude-sonnet-4"`

### Requirement: Gemini clients can authenticate with their API key header
When a request carries neither an `authorization` bearer token nor `x-api-key`, `ext_authz` SHALL read the caller's Jennah credential from `x-goog-api-key`. When `stripAuthHeaders` applies, it SHALL remove `x-goog-api-key` before the request goes upstream if that header holds the Jennah credential, and SHALL leave it in place otherwise.

#### Scenario: Gemini SDK sends a Jennah key
- **WHEN** a Gemini client sends its Jennah API key in `x-goog-api-key` and no other credential
- **THEN** `ext_authz` authenticates the caller, and removes the header so the key does not reach Google

#### Scenario: Caller brings its own Google key
- **WHEN** a request carries a Jennah key in `authorization` and a Google key in `x-goog-api-key`
- **THEN** `ext_authz` authenticates the Jennah key, removes `authorization`, and leaves `x-goog-api-key` in place

### Requirement: Gateway governance mutations are gated by the GatewayGovernance entitlement
The entitlement catalog SHALL define a boolean `GatewayGovernance` capability granted on `pro`, `scale`, `team`, and `enterprise` tiers and omitted on `free` and `trial`. `UpsertGatewayPolicy`, `UpsertGatewayBudget`, and `CreateGatewayToken` SHALL require `GatewayGovernance`; read RPCs, deletions, and token revocation SHALL remain callable without it so downgraded enterprises can inspect and clean up existing configuration.

#### Scenario: Paid tier creates a gateway token and policy
- **WHEN** an admin in an enterprise on the `pro` tier calls `CreateGatewayToken` or `UpsertGatewayPolicy`
- **THEN** the entitlement interceptor admits the call

#### Scenario: Free or trial tier is refused gateway mutations with structured error
- **WHEN** an admin in an enterprise on the `free` or `trial` tier calls `CreateGatewayToken`, `UpsertGatewayPolicy`, or `UpsertGatewayBudget`
- **THEN** the entitlement interceptor rejects the call with gRPC `PermissionDenied` carrying reason `ENTITLEMENT_REQUIRED` and metadata `entitlement = "GatewayGovernance"`

#### Scenario: Downgraded enterprise can still inspect and revoke gateway tokens
- **WHEN** an enterprise on the `free` tier calls `GetGatewayStatus`, `ListGatewayTokens`, `RevokeGatewayToken`, `DeleteGatewayPolicy`, or `DeleteGatewayBudget`
- **THEN** the entitlement interceptor does not block the call on `GatewayGovernance`
