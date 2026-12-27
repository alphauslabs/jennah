# Spec Delta

## MODIFIED Requirements

### Requirement: Enterprise-bound gateway tokens strictly isolate ext_authz and OTLP traffic
Both `ext_authz` and `OTLPReceiver` SHALL accept an active `jennah_gw_` token in `x-jennah-gateway-secret` alongside `gateway.sharedSecret`. `OTLPReceiver` SHALL also accept `Authorization: Bearer <token>`, with `x-jennah-gateway-secret` taking precedence. `ext_authz` SHALL reject mismatched caller enterprises with HTTP `403` (`enterprise_mismatch`). For OTLP exports, omitted org attributes SHALL fall back to the token's enterprise as passive telemetry; mismatched explicit org attributes SHALL be rejected via `PartialSuccess`.

#### Scenario: Remote gateway authorizes a caller from its own enterprise
- **WHEN** a remote `agentgateway` presents a valid `jennah_gw_` token for `ent-a` alongside an API key belonging to `ent-a`
- **THEN** `ext_authz` evaluates `ent-a`'s policies and budgets normally and returns an allow or policy decision

#### Scenario: Remote gateway cannot authorize another enterprise's caller
- **WHEN** a remote `agentgateway` presents a valid `jennah_gw_` token for `ent-a` alongside a valid API key belonging to `ent-b`
- **THEN** `ext_authz` denies the request with HTTP `403` and error type `enterprise_mismatch`, and does not disclose `ent-b` policy details

#### Scenario: OTLP exporter authenticates with Authorization Bearer token
- **WHEN** an OTLP client sends `Authorization: Bearer jennah_gw_...` without `x-jennah-gateway-secret`
- **THEN** `OTLPReceiver` authenticates the token and attributes items lacking an org attribute to that token's enterprise

#### Scenario: Remote gateway cannot spoof OTLP spans for another enterprise
- **WHEN** a remote `agentgateway` presents a valid `jennah_gw_` token for `ent-a` and exports an OTLP span carrying `x-jennah-org-id: ent-b`
- **THEN** `OTLPReceiver` rejects that span, increments `PartialSuccess.RejectedSpans`, and writes no event or budget usage to `ent-b`

#### Scenario: Operator shared secret remains multi-tenant
- **WHEN** a local or operator-managed `agentgateway` presents the configured `gateway.sharedSecret`
- **THEN** `ext_authz` and `OTLPReceiver` authorize and ingest traffic for any enterprise as before

### Requirement: Gateway control plane supports fail-closed remote authentication and endpoint discovery
When `gateway.requireAuth` is true, `ext_authz` and `OTLPReceiver` SHALL require `gateway.sharedSecret` or an active `jennah_gw_` token, rejecting missing or invalid credentials with gRPC `Unauthenticated` even when `gateway.sharedSecret` is empty. `GetGatewayStatus` SHALL return `gateway.publicControlPlaneURL` as `control_plane_endpoint` and `gateway.publicOTLPHTTPURL` as `otlp_http_endpoint`. Startup SHALL fail if either URL is set without `requireAuth` or `sharedSecret`.

#### Scenario: Public endpoint without authentication
- **WHEN** `gateway.publicControlPlaneURL` or `gateway.publicOTLPHTTPURL` is set while `gateway.requireAuth` is false and `gateway.sharedSecret` is empty
- **THEN** the server refuses to start, and the error names the settings

#### Scenario: Unauthenticated call is rejected under requireAuth with no shared secret
- **WHEN** `gateway.requireAuth` is true, `gateway.sharedSecret` is empty, and a client calls `ext_authz` or OTLP `Export` without `x-jennah-gateway-secret` or `Authorization: Bearer`
- **THEN** the server rejects the call with gRPC `Unauthenticated`

#### Scenario: Gateway status reports public control-plane endpoint
- **WHEN** `gateway.publicControlPlaneURL` is set to `"https://jennah-gw.alphaus.cloud"` and an authenticated user calls `GetGatewayStatus`
- **THEN** the response includes `control_plane_endpoint = "https://jennah-gw.alphaus.cloud"`

#### Scenario: Gateway status reports public OTLP/HTTP endpoint
- **WHEN** `gateway.publicOTLPHTTPURL` is set to `"https://jennah.alphaus.cloud"` and an authenticated user calls `GetGatewayStatus`
- **THEN** the response includes `otlp_http_endpoint = "https://jennah.alphaus.cloud"`
