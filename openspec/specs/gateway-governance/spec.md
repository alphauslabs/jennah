# gateway-governance Specification

## Purpose

Defines per-enterprise LLM and MCP governance policies, fail-closed token and USD budgets, native OTLP/gRPC telemetry ingestion, deterministic cost attribution, opt-in dataset capture, and RBAC management RPCs for Jennah deployments running agentgateway.

## Requirements

### Requirement: Enterprise gateway policies are stored per enterprise and evaluated in priority order
The platform SHALL persist ordered gateway policies scoped to an enterprise across both PostgreSQL and Cloud Spanner storage backends. When `ext_authz` evaluates an authenticated request, it SHALL apply operator-enforced static YAML rules first, then enabled enterprise database rules ordered by `priority ASC, policy_id ASC`, then non-enforced static YAML fallback rules, and finally the configured default effect.

#### Scenario: Enterprise deny rule overrides default allow
- **WHEN** an enterprise configures an enabled `deny` policy at priority `10` matching model glob `*opus*` while `gateway.defaultEffect` is `allow`
- **THEN** `ext_authz` rejects requests for `anthropic.claude-opus-4` with HTTP `403` and `policy_denied`, and allows requests for `anthropic.claude-sonnet-4`

#### Scenario: Operator-enforced guardrail cannot be bypassed by an enterprise rule
- **WHEN** the deployment configures an operator-enforced static `deny` rule for path `/v1/admin/*` and an enterprise creates a priority `1` `allow` rule for `*`
- **THEN** `ext_authz` denies requests to `/v1/admin/reset` under the operator-enforced rule

#### Scenario: Database failure fails closed
- **WHEN** `GatewayStore` is configured, `gateway.failureMode` is unset or `"deny"`, and a cache-miss policy lookup returns a storage error
- **THEN** `ext_authz` denies the request with HTTP `503` rather than allowing traffic without policy evaluation

### Requirement: Enterprise and API-key token and USD budgets are enforced fail-closed
The platform SHALL allow administrators to configure `daily` and `monthly` token caps (`max_tokens`) and USD caps (`max_usd_micros`) scoped either to an entire enterprise or to a single API key. When an authenticated caller's current UTC window usage meets or exceeds any matching enabled budget, `ext_authz` SHALL reject the request with HTTP `429` (`budget_exceeded`) and record a denied audit event.

#### Scenario: API-key daily token budget is exhausted
- **WHEN** an API key has an enabled `daily` budget of `100000` tokens and its recorded UTC daily usage is `100500` tokens
- **THEN** `ext_authz` rejects subsequent requests from that key with HTTP `429` and error type `budget_exceeded`, while other keys in the enterprise remain unaffected

#### Scenario: Enterprise monthly USD budget blocks all callers in the enterprise
- **WHEN** an enterprise has an enabled `monthly` budget of `50000000` USD micros ($50) and its recorded UTC monthly spend is `50000000` USD micros
- **THEN** `ext_authz` rejects subsequent requests from any member or API key in that enterprise with HTTP `429` and error type `budget_exceeded`

### Requirement: OTLP/gRPC telemetry ingestion records audit events and atomic budget usage
Jennah SHALL serve `opentelemetry.proto.collector.trace.v1.TraceService` on its internal gateway gRPC listener, protected by `gateway.sharedSecret` when configured. For each incoming span carrying `x-jennah-org-id`, Jennah SHALL deduplicate retries by `(enterprise_id, trace_id, span_id)`, persist a `gateway_events` row, and atomically increment matching UTC `daily` and `monthly` `gateway_budget_usage` counters. Denied `ext_authz` calls SHALL also be recorded in `gateway_events`.

#### Scenario: Ingesting an agentgateway LLM span updates events and budgets once
- **WHEN** `agentgateway` exports an OTLP span for enterprise `ent-a` and API key `key-1` with model `gpt-4o-mini`, `1000` input tokens, and `500` output tokens, and retries the same `(trace_id, span_id)` once
- **THEN** exactly one `gateway_events` row is stored and both enterprise and `key-1` daily and monthly `gateway_budget_usage` counters increment by `1500` tokens once

#### Scenario: Shared secret protects OTLP ingestion
- **WHEN** `gateway.sharedSecret` is configured and an OTLP `Export` call omits or mismatches `x-jennah-gateway-secret`
- **THEN** the receiver rejects the call with gRPC `Unauthenticated` and stores nothing

### Requirement: Gateway cost attribution computes deterministic USD micros
For each ingested LLM span with token counts, Jennah SHALL compute `usd_micros` from its default pricing table merged with `gateway.modelPricing` overrides. Unknown models SHALL be recorded with `usd_micros = 0` and `pricing_status = "unpriced"` rather than fabricated spend, and non-LLM MCP calls SHALL record `pricing_status = "na"`.

#### Scenario: Priced model computes micro-USD spend
- **WHEN** an OTLP span reports `1000` input tokens and `500` output tokens for a model present in the pricing table
- **THEN** the stored event records the exact integer `usd_micros`, `pricing_status = "priced"`, and adds `usd_micros` to matching USD budget counters

#### Scenario: Unknown model is recorded without fabricated cost
- **WHEN** an OTLP span reports token usage for model `custom-internal-vllm-7b` that has no entry in the default or configured pricing table
- **THEN** the event is stored with `usd_micros = 0`, `pricing_status = "unpriced"`, and its full token counts applied to token budgets

#### Scenario: The response model has no price
- **WHEN** a span's response model has no price and its requested model does
- **THEN** the event is priced by the requested model with `pricing_status = "priced"`

#### Scenario: A new model does not take an older model's price
- **WHEN** a span reports a model released after the built-in table, such as a later version in a priced family
- **THEN** the event is stored as `unpriced` unless `gateway.modelPricing` matches it

### Requirement: Opt-in dataset capture writes scrubbed traces into the enterprise's dataset
When a matched policy names `capture_dataset`, OTLP ingestion SHALL write a trace row into the `gateway_traces` table of that dataset within the same enterprise. Prompt and response text SHALL be omitted unless the policy explicitly sets `capture_bodies = true`, and every captured text field SHALL pass through `pkg/redact.Scrubber` before storage. Missing datasets or dataset write errors SHALL be logged and SHALL NOT fail OTLP ingestion or drop the audit event.

#### Scenario: Metadata-only capture when capture_bodies is false
- **WHEN** a policy sets `capture_dataset = "llm-traces"` and `capture_bodies = false`, and an OTLP span arrives with prompt and completion text
- **THEN** a row is committed to `llm-traces.gateway_traces` carrying metadata, tokens, latency, and USD micros with empty `prompt_text` and `response_text`

#### Scenario: Body capture passes through redact.Scrubber
- **WHEN** a policy sets `capture_dataset = "llm-traces"` and `capture_bodies = true`, and a non-noop `redact.Scrubber` is wired
- **THEN** `prompt_text` and `response_text` are scrubbed before `CommitData` and `redaction_count` records the number of replacements

#### Scenario: Capture never crosses enterprise boundaries
- **WHEN** an event for `ent-a` names `capture_dataset = "shared-ds"` that exists only in `ent-b`
- **THEN** no row is written to `ent-b`'s dataset and the audit event for `ent-a` is still persisted

### Requirement: Gateway management RPCs enforce RBAC and refuse API-key mutations
The platform SHALL expose `jennah.gateway.v1.GatewayService` over gRPC and `jennah-proxy` REST, gated by `gateway.policies:read`, `gateway.policies:manage`, `gateway.budgets:read`, `gateway.budgets:manage`, and `gateway.events:read`. Policy and budget mutation RPCs (`Upsert*` and `Delete*`) SHALL be management-class permissions refused unconditionally for API-key callers.

#### Scenario: An API key cannot modify gateway policies or budgets
- **WHEN** a caller authenticated with a `jennah_sk_` API key invokes `UpsertGatewayPolicy`, `DeleteGatewayPolicy`, `UpsertGatewayBudget`, or `DeleteGatewayBudget`
- **THEN** the platform refuses the request with gRPC `PermissionDenied`

#### Scenario: An administrator manages policies and queries events via CLI and API
- **WHEN** a signed-in admin calls `jnh gateway policies set`, `jnh gateway budgets set`, `jnh gateway events`, or `jnh gateway usage`
- **THEN** the changes persist in `GatewayStore`, invalidate the local `ext_authz` cache immediately, and return structured results scoped strictly to the caller's active enterprise

### Requirement: Per-enterprise gateway tokens authenticate remote agentgateway instances
The platform SHALL allow enterprise administrators holding `gateway.policies:manage` to create, list, and revoke enterprise-scoped gateway tokens (`jennah_gw_` prefix) stored across both PostgreSQL and Cloud Spanner, each carrying a `kind` of `"gateway"` (default, inline `agentgateway`) or `"otlp"` (ingest-only passive OTLP sink). Only the SHA-256 hash and metadata (`token_id`, `name`, `last4`, `kind`, timestamps) SHALL be persisted; the raw token SHALL be returned once on creation. Token mutation RPCs SHALL be management-class and refused for API-key callers. `ext_authz` SHALL accept only `"gateway"` tokens and SHALL reject `"otlp"` tokens with gRPC `PermissionDenied`.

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

### Requirement: Models without a price are refused under a USD budget
When an enabled budget with a USD cap covers the caller and the requested model has no price in the built-in table or `gateway.modelPricing`, `ext_authz` SHALL reject the request with HTTP `403` (`model_unpriced`), name the model and the budget, and record a denied audit event. Operators SHALL be able to turn this off with `gateway.unpricedModels: "allow"`. Token caps and requests without a model SHALL NOT trigger it.

#### Scenario: Unpriced model under a USD budget
- **WHEN** an enterprise has an enabled USD budget and a member requests a model that has no price
- **THEN** `ext_authz` rejects the request with HTTP `403` and error type `model_unpriced`

#### Scenario: Budget covers another key
- **WHEN** only API key `key-1` has a USD budget and `key-2` requests a model that has no price
- **THEN** the request is not refused for its missing price

#### Scenario: Operator allows unpriced models
- **WHEN** `gateway.unpricedModels` is `"allow"` and a caller with a USD budget requests a model that has no price
- **THEN** the request is allowed and its usage is recorded as `unpriced`

### Requirement: Cached and long-prompt tokens are charged at their own rates
Jennah SHALL treat cache-read and cache-write input tokens as part of a span's normalized input tokens and charge each bucket once at its own rate, falling back to the input rate when a cache-read or cache-write rate is zero. If cache tokens exceed reported input tokens, Jennah SHALL treat input tokens as uncached. A model with long-prompt rates SHALL apply them to all buckets when total input exceeds its threshold.

#### Scenario: Cached tokens are charged once
- **WHEN** a span reports `1000` input tokens of which `900` were read from a cache and `0` were written to a cache
- **THEN** `100` tokens are charged at the input rate and `900` at the cache-read rate

#### Scenario: Cache-read and cache-write tokens are charged separately
- **WHEN** a span reports `1000` input tokens with `200` cache-read tokens and `500` cache-write tokens for a model priced at `$3` input, `$0.30` cache-read, and `$3.75` cache-write per 1M tokens
- **THEN** `300` tokens are charged at `$3`, `200` at `$0.30`, and `500` at `$3.75` per 1M tokens

#### Scenario: Missing cache-write rate falls back to input rate
- **WHEN** a model has a zero cache-write rate and a span reports `1000` input tokens with `400` cache-write tokens
- **THEN** those `400` cache-write tokens are charged at the model's input rate

#### Scenario: Separately reported cache tokens exceed input tokens
- **WHEN** a span reports `300` input tokens, `200` cache-read tokens, and `500` cache-write tokens
- **THEN** Jennah charges `300` tokens at the input rate, `200` at the cache-read rate, and `500` at the cache-write rate, and compares `1000` total input tokens against any long-context threshold

#### Scenario: Long prompt
- **WHEN** a model has higher rates above `272000` input tokens and a span reports `272001`
- **THEN** all of the span's token buckets (uncached input, cache-read, cache-write, and output) are charged at the long-context rates

### Requirement: Enterprise prices are looked up before server prices
Jennah SHALL look up a model's price in the enterprise's own prices, then `gateway.modelPricing`, then extension catalog `Overrides`, then the built-in table, then extension catalog `Fallbacks`, and use the first match. Within the enterprise's prices, an exact name SHALL win, then the same name without a release date, then the pattern with the most literal characters. The `model_unpriced` refusal and cost recording SHALL use the same lookup.

#### Scenario: Negotiated rate replaces a list price
- **WHEN** an enterprise sets its own price for `gpt-6.2-sol` and a span reports usage of that model
- **THEN** the event's `usd_micros` is computed from the enterprise's price

#### Scenario: Enterprise price makes a new model usable under a USD budget
- **WHEN** an enterprise with a USD budget sets a price for a model that no server price matches
- **THEN** `ext_authz` stops refusing that model with `model_unpriced` within the policy cache lifetime on every node

#### Scenario: Exact name wins over a pattern
- **WHEN** an enterprise has prices for `gemini-*` and `gemini-4-neon`
- **THEN** usage of `gemini-4-neon` takes the second price

#### Scenario: Provider answers with a dated model name
- **WHEN** an enterprise sets a price for `gpt-5.5` and a span reports usage of `gpt-5.5-2026-04-23`
- **THEN** usage takes the enterprise's price and not the list price

#### Scenario: Prices do not cross enterprises
- **WHEN** enterprise `ent-a` sets a price for `my-model` and enterprise `ent-b` does not
- **THEN** usage of `my-model` in `ent-b` is `unpriced`

#### Scenario: Prices cannot be read
- **WHEN** the enterprise's prices cannot be loaded while recording a span
- **THEN** the span is rejected like any other storage failure, and no cost is recorded from a server price

#### Scenario: Extension override precedes built-in defaults but yields to operator and enterprise prices
- **WHEN** an extension catalog provides an entry in `Overrides` for a model also present in the built-in table
- **THEN** the extension override applies when neither the enterprise nor `gateway.modelPricing` prices the model
- **AND** `gateway.modelPricing` and enterprise prices still take precedence over the extension override

#### Scenario: Extension fallback prices only models absent from built-in defaults
- **WHEN** an extension catalog provides an entry in `Fallbacks` for a model already in the built-in table and another entry for a model absent from the built-in table
- **THEN** the built-in price continues to apply for the model already in the built-in table
- **AND** the extension fallback applies for the absent model

### Requirement: Admins manage enterprise prices
The platform SHALL let callers list prices with `gateway.budgets:read`, and set or delete them with `gateway.budgets:manage`, which API keys never hold. Setting a price SHALL require `GatewayGovernance`. It SHALL require input and output rates, accept optional cache-read and cache-write rates (and long-context equivalents), accept zero, reject negative rates or rates above `1000000000` micro-USD per 1M tokens, reject patterns without a letter or digit, and enforce `500` prices per enterprise.

#### Scenario: Missing output rate
- **WHEN** an admin sets a price with an input rate and no output rate
- **THEN** the call fails with `InvalidArgument` and stores nothing

#### Scenario: Admin sets enterprise cache-write rate
- **WHEN** a signed-in admin sets a model price with `--cache-write-input-usd 3.75` (and optional `--long-cache-write-input-usd`)
- **THEN** the store persists both rates and subsequent spans and price-resolution calls reflect them

#### Scenario: Negative cache-write rate is rejected
- **WHEN** an admin sets a price with a negative cache-write rate
- **THEN** the call fails with `InvalidArgument` and stores nothing

#### Scenario: API key cannot change prices
- **WHEN** a caller with a `jennah_sk_` API key sets or deletes a price
- **THEN** the call fails with `PermissionDenied`

#### Scenario: A pattern that matches everything
- **WHEN** an admin sets a price for `*`
- **THEN** the call fails with `InvalidArgument`, because it would replace every built-in price

### Requirement: Admins can see which price a model gets
The platform SHALL return, for a model name and the caller's enterprise, the matching pattern, its rates, and whether it came from the enterprise, the server configuration, or the built-in table, or that no price matches. `ResolveGatewayPrice` SHALL read the same live pricing table used by `ext_authz` and OTLP ingestion, reporting extension-supplied prices with source `GATEWAY_PRICE_SOURCE_SERVER` and reflecting live catalog version updates without restarting.

#### Scenario: Model with a built-in price
- **WHEN** an admin checks `claude-opus-5-5` and neither the enterprise nor the server configuration prices it
- **THEN** the response has the built-in rates and names the built-in table as the source

#### Scenario: Model with no price
- **WHEN** an admin checks a model that nothing matches
- **THEN** the response says the model has no price

#### Scenario: Model priced by an extension catalog
- **WHEN** an extension catalog supplies an override or fallback matching a model and the enterprise has no own price for it
- **THEN** `ResolveGatewayPrice` returns that price with source `GATEWAY_PRICE_SOURCE_SERVER`
- **AND** after the extension catalog advances its version, `ResolveGatewayPrice` returns the updated rates without restarting the server

### Requirement: Built-in default model pricing is embedded from a vendor-neutral catalog
Jennah SHALL load `DefaultModelPricing` at process startup with zero runtime network I/O from `curatedModelPricing` ahead of an embedded `pricing_defaults.json` catalog. Every entry SHALL use deterministic `int64` micro-USD rates per 1,000,000 tokens in `[0, 1000000000]`, unique non-empty patterns containing a letter or digit, and exact or date/version-suffixed patterns rather than family-wide globs.

#### Scenario: Startup loads embedded defaults offline
- **WHEN** Jennah starts in an environment with no outbound internet access
- **THEN** `DefaultModelPricing` contains both `curatedModelPricing` and all entries from the embedded `pricing_defaults.json` catalog

#### Scenario: Curated override precedes embedded catalog entry
- **WHEN** both `curatedModelPricing` and `pricing_defaults.json` match the same model name
- **THEN** lookup selects the `curatedModelPricing` entry

#### Scenario: Unpriced newer model version still fails closed
- **WHEN** a request names a newer model version absent from both `curatedModelPricing` and `pricing_defaults.json` under a USD budget
- **THEN** lookup returns no match rather than falling back to a family-wide glob

### Requirement: Default pricing sync tool normalizes and validates upstream genai-prices data
The pricing sync tool SHALL ingest `pydantic/genai-prices` `prices/data.json` (from a local file or URL) for an explicit vendor-neutral provider allowlist, select the active price entry for the target date while ignoring time-of-day off-peak discounts, translate only exact and safe date/version-suffixed matchers, map cache reads and single-threshold long-context tiers, retain missing prior models, validate invariants, and emit a Markdown diff summary flagging `>= 2x` price changes.

#### Scenario: Tiered long-context model maps to LongContextPrice
- **WHEN** an upstream model defines a base rate and one higher tier starting at a positive input token threshold
- **THEN** the generated catalog entry records the base rates and populates `Long` with that threshold and tier rates

#### Scenario: Historical start_date selects the active rate and ignores off-peak discounts
- **WHEN** an upstream model provides conditional price entries with `start_date` values and a time-of-day discount window (`start_time` and `end_time`)
- **THEN** the sync tool selects the latest entry with `start_date <= asOfDate` and skips time-of-day discount entries

#### Scenario: Removed upstream model is retained from previous catalog
- **WHEN** a model pattern present in `--prev` is absent from the newly fetched upstream data
- **THEN** the sync tool keeps the previous entry marked as retained and lists it in the Markdown diff summary

#### Scenario: Anomalous price change is flagged in summary
- **WHEN** a model's input or output rate increases or decreases by a factor of `2x` or more compared to `--prev`
- **THEN** the sync tool reports the change under the anomaly section of the Markdown diff summary

### Requirement: Extensions can supply and live-reload server-level gateway price catalogs
`extension.Registry` SHALL expose `SetGatewayPriceCatalog` and `GatewayPriceCatalog` using `GatewayPriceCatalog.Snapshot() GatewayPriceSnapshot` (`Version`, `Overrides`, and `Fallbacks` of `GatewayPriceEntry`). `PriceSource` SHALL cache the compiled `PricingTable` by snapshot `Version`, validate entries on version change while skipping invalid entries with a warning, swap the compiled table atomically, and invalidate cached per-enterprise wrappers.

#### Scenario: Static extension fallback prices an additional model
- **WHEN** an extension registers a `GatewayPriceCatalog` returning a constant version with a valid entry in `Fallbacks` for a model absent from built-in defaults
- **THEN** `ext_authz` admits the model under a USD budget and OTLP ingestion prices spans using that fallback entry

#### Scenario: Live version bump updates enforcement, ingestion, and resolution without restart
- **WHEN** a registered `GatewayPriceCatalog` returns a new `Version` with updated rates or added patterns
- **THEN** `ext_authz`, OTLP ingestion, and `ResolveGatewayPrice` observe the new table on the next lookup without restarting the server

#### Scenario: Malformed extension entry is skipped without corrupting valid entries
- **WHEN** a catalog snapshot contains an entry with pattern `*`, a negative rate, or a rate exceeding `1000000000` micro-USD per 1M tokens alongside valid entries
- **THEN** `PriceSource` logs a warning, skips only the invalid entry, and continues serving all valid entries

### Requirement: Price changes are recorded
Every set or delete of an enterprise price SHALL add one history entry, in the same transaction, with the actor, the time, and the rates before and after. Entries SHALL NOT be changed or removed through the API.

#### Scenario: Price is lowered
- **WHEN** an admin lowers the price of `gpt-6.2-sol`
- **THEN** the history shows who changed it, when, and both the old and the new rates

#### Scenario: Price is set to the value it already has
- **WHEN** an admin sets a price to its current rates
- **THEN** no history entry is added

### Requirement: Gateway ext_authz resolves caller roles from the control-plane cache
When the control-plane cache is enabled, `ext_authz` SHALL resolve the caller's membership role from the cached membership replica within the configured staleness budget, falling back to the authoritative store on a cache miss or when the entry has not been recently re-validated. A membership reported as absent or removed by a bounded-staleness read SHALL be confirmed strongly before being memoized as absent. Token refresh (`RefreshToken`) and other control-plane callers that require an authoritative membership check SHALL continue to read strongly.

#### Scenario: Cache hit avoids a membership database read on ext_authz
- **WHEN** an authenticated caller's membership for an enterprise is present and recently re-validated in the control-plane cache
- **THEN** `ext_authz` evaluates gateway policies using that cached role without issuing a database read for the membership

#### Scenario: Stale or missing membership falls through and repopulates cache
- **WHEN** a caller's membership is absent from the control-plane cache or older than the staleness budget
- **THEN** `ext_authz` reads the membership from storage, updates the cache, and evaluates policies using the refreshed role

#### Scenario: Newly added member is not falsely memoized as absent
- **WHEN** a bounded-staleness read reports a caller's membership as absent right after the member was added
- **THEN** the resolver confirms the absence with a strong read before returning or memoizing not-a-member

#### Scenario: Token refresh keeps a strong membership check
- **WHEN** a client exchanges a refresh token via `RefreshToken`
- **THEN** the server verifies membership with a strong database read rather than the cached role lookup

### Requirement: Gateway policy and budget definitions are cached separately from usage with request coalescing
The gateway SHALL cache low-churn enterprise configuration (policies and budget definitions) independently from high-churn budget usage rollups, and SHALL coalesce concurrent cache misses per key so a burst of requests triggers at most one backing read per entry. OTLP telemetry ingestion that updates budget usage SHALL invalidate only the enterprise's cached usage and SHALL NOT evict cached policies or budget definitions. When an enterprise has zero enabled budgets, `ext_authz` SHALL NOT query budget usage.

#### Scenario: OTLP usage update preserves cached policies and budget definitions
- **WHEN** an enterprise has warm cached policies and budget definitions and OTLP ingestion records a new LLM span for that enterprise
- **THEN** only the enterprise's cached usage entry is invalidated, and the next `ext_authz` check reloads budget usage without re-reading policies or budget definitions

#### Scenario: Enterprise with no enabled budgets skips usage reads
- **WHEN** an enterprise has cached policies and zero enabled budgets
- **THEN** `ext_authz` evaluates policies without issuing a budget usage query

#### Scenario: Concurrent cache misses coalesce into one read
- **WHEN** multiple `ext_authz` requests, OTLP pricing lookups, or gateway token authentications miss the same uncached key simultaneously
- **THEN** the cache issues one backing store read for that key and shares the result across waiting callers

### Requirement: Gateway mutations and token revocations invalidate peer caches over the cluster broadcast
When an enterprise administrator changes a gateway policy, budget, or price, or revokes a gateway token, the node SHALL invalidate locally and send a best-effort `CTRL_BROADCAST_GATEWAY_INVALIDATE` broadcast (`"config"`, `"prices"`, or `"token"`). For `"usage"` invalidations at or above the budget high-water threshold, peers SHALL drop only cached budget usage. Unknown kinds SHALL log a warning without error, and failed or unsupported broadcasts SHALL NOT fail originating writes or OTLP ingestion.

#### Scenario: Policy or budget change invalidates peer config caches
- **WHEN** an administrator updates or deletes a gateway policy or budget on node A
- **THEN** node A invalidates its local config cache immediately and broadcasts a `"config"` invalidation for that enterprise, causing node B to drop its cached config for that enterprise

#### Scenario: Usage invalidation drops only peer usage caches
- **WHEN** node B receives a `CTRL_BROADCAST_GATEWAY_INVALIDATE` broadcast with `kind = "usage"` and an enterprise ID
- **THEN** node B drops only that enterprise's cached budget usage and marks it for strong reload without evicting cached policies, budget definitions, or model prices

#### Scenario: Enterprise price change invalidates peer price caches
- **WHEN** an administrator sets or deletes an enterprise model price on node A
- **THEN** node A invalidates its local price cache immediately and broadcasts a `"prices"` invalidation for that enterprise, causing node B to drop its cached prices for that enterprise

#### Scenario: Gateway token revocation invalidates peer token caches
- **WHEN** an administrator revokes a `jennah_gw_` token on node A
- **THEN** node A invalidates that token locally immediately and broadcasts a `"token"` invalidation carrying the enterprise ID and token ID, causing node B to drop the token from its active cache so the next request on node B fails with gRPC `Unauthenticated`

#### Scenario: Unknown invalidation kind is ignored safely
- **WHEN** a node receives a `CTRL_BROADCAST_GATEWAY_INVALIDATE` broadcast with an unrecognized `kind`
- **THEN** the receiver logs a warning and returns without error or cache corruption

#### Scenario: Rolling upgrade with an older peer does not block mutations
- **WHEN** a mutation broadcasts `CTRL_BROADCAST_GATEWAY_INVALIDATE` and a peer running an older release rejects the event as an unsupported type
- **THEN** the sender logs the peer failure without failing the mutation RPC, and the older peer converges when its local cache TTL expires

### Requirement: Enterprise gateway grace start is replicated in the control-plane cache
The control-plane cache's `Enterprises` record SHALL include `gatewayPlanEndedAt` so `GatewayGraceStart` can answer from memory when the control-plane cache is enabled and the enterprise row is present, falling back to storage on a cache miss. Live reads that repopulate the cached `Enterprises` row SHALL preserve `gatewayPlanEndedAt` alongside existing cached enterprise columns so updates never overwrite a populated value with a zero timestamp. Missing `gatewayPlanEndedAt` fields in payloads from older leaders SHALL decode as the zero time.

#### Scenario: Cached enterprise row serves gateway grace start with no database read
- **WHEN** an enterprise whose plan no longer includes the gateway is present in the control-plane cache
- **THEN** `ext_authz` plan enforcement and `WhoAmI` compute its gateway grace start from the cached row without issuing a database read

#### Scenario: Older leader payload missing gatewayPlanEndedAt remains compatible
- **WHEN** a newer node receives an `Enterprises` delta from an older leader that omits `gatewayPlanEndedAt`
- **THEN** the node applies the delta without error, treats `gatewayPlanEndedAt` as zero, and falls back to `trialEndsAt` until the enterprise row is reloaded or a newer delta arrives

### Requirement: Opt-in dataset capture reuses the schema catalog cache
When persisting a captured trace into `<capture_dataset>.gateway_traces`, dataset capture SHALL look up the `gateway_traces` table through the cached schema catalog keyed by the dataset's placement creation timestamp. Only when a cached catalog view omits `gateway_traces` SHALL capture confirm once against an authoritative table lookup before skipping the capture.

#### Scenario: Warm catalog cache avoids per-span catalog reads
- **WHEN** a policy enables dataset capture for a dataset whose schema is warm in the catalog cache and contains a ready `gateway_traces` table
- **THEN** OTLP ingestion commits the captured trace without issuing a schema catalog database read

#### Scenario: Newly created capture table is confirmed on cache miss
- **WHEN** a cached catalog view does not yet contain `gateway_traces` for a dataset where the table was just created
- **THEN** capture confirms with a single authoritative table lookup and writes the trace if the table is ready

### Requirement: Gateway hot-path store misses support bounded-staleness reads while management reads stay strong
When `controlPlane.cache.readMaxStaleness` is configured to a positive duration on Cloud Spanner, cache-miss reads made by `ext_authz`, OTLP pricing, and gateway token authentication SHALL use bounded-staleness reads. A `GetTokenByHash` miss from a bounded-staleness read SHALL be confirmed with a strong read before returning not-found so a newly created gateway token is never falsely cached as refused. Management RPCs (`ListGatewayPolicies`, `ListGatewayBudgets`, `ListGatewayPrices`, `ResolveGatewayPrice`, `ListGatewayTokens`, `ListGatewayEvents`, and `GetGatewayUsage`) SHALL continue to perform strong reads.

#### Scenario: Hot-path policy miss uses bounded staleness
- **WHEN** `readMaxStaleness` is configured to a positive duration and `ext_authz` misses the config cache for an enterprise
- **THEN** the backing reads for policies and budgets execute at bounded staleness rather than strong consistency

#### Scenario: Newly created gateway token is not falsely negative-cached
- **WHEN** `readMaxStaleness` is configured to a positive duration and a bounded-staleness `GetTokenByHash` lookup misses a token created moments earlier
- **THEN** the store confirms the miss with a strong read, finds the active token, and authenticates the gateway without adding the token to the refused cache

#### Scenario: Management RPCs remain strongly consistent
- **WHEN** an administrator creates or updates a policy, budget, price, or token and immediately calls the corresponding list or resolve RPC
- **THEN** the management RPC reads strongly and reflects the committed change immediately

### Requirement: Operators can configure control-plane gateway failure mode
The platform SHALL support `gateway.failureMode` in server configuration, accepting `"deny"` (default when omitted or empty) or `"allow"` (case-insensitive after trimming whitespace). Any other value SHALL fail startup with an error naming `gateway.failureMode`.

When `gateway.failureMode` is `"deny"`, storage errors during enterprise policy and budget lookup, plan grace lookup, or model price lookup SHALL deny the request with HTTP `503` (`gateway_store_unavailable`), and operational errors from an extension policy evaluator SHALL deny the request with HTTP `403`.

When `gateway.failureMode` is `"allow"`:
- Storage errors during enterprise policy and budget lookup, plan grace lookup, or model price lookup SHALL log a warning and allow evaluation to continue without returning HTTP `503`, recording `reason = "fail_open_store_unavailable"` on the emitted allow audit event when the request is admitted.
- Operational errors from an extension policy evaluator SHALL log a warning and allow evaluation to continue, recording `reason = "fail_open_extension_error"` on the emitted allow audit event when the request is admitted. Explicit denials returned by the extension policy evaluator without an error SHALL still deny the request with HTTP `403`.
- Static YAML policies (including operator-enforced guardrails and `gateway.defaultEffect`), auth-header stripping, gateway authentication, caller authentication, cross-enterprise isolation (`enterprise_mismatch`), rate limits, malformed-request rejections, and `requireApproval` hold checks (returning HTTP `503` on approval store failures) SHALL remain enforced and fail-closed regardless of `gateway.failureMode`.
- Default `agentgateway.yaml` deployment templates and console setup snippets SHALL remain `failureMode: deny`.

#### Scenario: Default or explicit deny fails closed on store error
- **WHEN** `gateway.failureMode` is unset or `"deny"` and a policy, budget, plan grace, or model price lookup returns a storage error
- **THEN** `ext_authz` rejects the request with HTTP `503` and `gateway_store_unavailable`

#### Scenario: Invalid failureMode fails startup
- **WHEN** `gateway.failureMode` is set to `"maybe"`
- **THEN** the server refuses to start with an error naming `gateway.failureMode`

#### Scenario: Allow mode admits request on policy or budget store error and strips credentials
- **WHEN** `gateway.failureMode` is `"allow"`, `gateway.defaultEffect` is `"allow"`, and a cache-miss policy or budget lookup returns a storage error
- **THEN** `ext_authz` allows the request, strips the caller's Jennah credential according to `gateway.stripAuthHeaders`, logs a warning, and emits an allow audit event with reason `"fail_open_store_unavailable"`

#### Scenario: Allow mode still enforces static YAML guardrails and default effect
- **WHEN** `gateway.failureMode` is `"allow"`, a policy store lookup returns a storage error, and either an operator-enforced static YAML deny rule matches or `gateway.defaultEffect` is `"deny"` with no matching allow rule
- **THEN** `ext_authz` rejects the request with HTTP `403` and `policy_denied`

#### Scenario: Allow mode degrades plan, pricing, and extension errors while honoring explicit extension denials
- **WHEN** `gateway.failureMode` is `"allow"` and a plan grace lookup or model price lookup returns a storage error, or an extension policy evaluator returns an error
- **THEN** `ext_authz` logs a warning, continues evaluation, and emits `"fail_open_store_unavailable"` (for store errors) or `"fail_open_extension_error"` (for extension errors) on the emitted allow audit event, while an explicit extension denial with no error still rejects with HTTP `403`

#### Scenario: Allow mode keeps approval holds, auth, isolation, and rate limits fail-closed
- **WHEN** `gateway.failureMode` is `"allow"` and either caller authentication fails, the caller belongs to another enterprise, the enterprise rate limit is exceeded, or an approval store lookup fails for a request matching a `requireApproval` rule
- **THEN** `ext_authz` still rejects the request with HTTP `401`, HTTP `403` (`enterprise_mismatch`), HTTP `429` (`rate_limited`), or HTTP `503` (`gateway_store_unavailable`) respectively

### Requirement: Daily gateway usage rollups persist all-time metrics independently of event retention
Jennah SHALL maintain a persistent daily-bucketed usage rollup table keyed by enterprise, UTC day, model, and API key with no row deletion policy or TTL. `RecordEvent` SHALL atomically increment the rollup for non-admission events in the same transaction, and `RecordBudgetUsage` SHALL increment it when audit storage is paused.

#### Scenario: Recorded event increments daily rollup atomically
- **WHEN** an allowed event with `1000` input tokens, `500` output tokens, `200` cached tokens, and `10500` USD micros is inserted and is not an admission-only allow row
- **THEN** the matching `(enterprise, utc_day, model, key_id)` rollup row increments `total_requests` by `1`, `allowed_requests` by `1`, `input_tokens` by `1000`, `output_tokens` by `500`, `cached_tokens` by `200`, `total_tokens` by `1500`, and `usd_micros` by `10500` in the same transaction

#### Scenario: Duplicate trace/span retry does not double-count rollups
- **WHEN** an event sharing `(enterprise_id, trace_id, span_id)` with an already-recorded event is submitted again
- **THEN** no second event row is written and the daily rollup counters do not increment

#### Scenario: Admission-only allow rows are excluded from rollups
- **WHEN** an allowed event whose reason begins with the admission prefix is inserted
- **THEN** the raw event row is stored and the daily rollup counters are unchanged

#### Scenario: Rollups survive event retention expiry
- **WHEN** raw audit events expire and are deleted after `eventRetentionDays`
- **THEN** the corresponding daily rollup rows remain intact and continue contributing to all-time totals

#### Scenario: Paused audit storage still updates all-time rollups
- **WHEN** an enterprise's audit event storage is paused and telemetry calls `RecordBudgetUsage`
- **THEN** no raw event row is inserted and the matching daily rollup row increments its allowed request, token, USD, and unpriced counters

### Requirement: GetGatewayUsage supports all-time totals from daily rollups
`GetGatewayUsage` SHALL accept an additive `all_time` boolean. When `true`, it SHALL reject simultaneous `since` or `until` with `InvalidArgument` and otherwise aggregate full history from `GatewayUsageDaily` and `GatewayActorUsageDaily` in one strong read-only snapshot. On bounded windows, it SHALL populate disjoint `by_actor` (`key_id == ""` and `actor_id != ""`) and `by_gateway[].actors` from `GatewayEvents`, sorting `by_actor` by USD descending, tokens descending, `actor_id` ascending, and `auth_type` ascending, and `actors` by `actor_id` and `auth_type` ascending.

#### Scenario: All-time query returns full KPI, model, and key parity
- **WHEN** an authenticated caller invokes `GetGatewayUsage` with `all_time = true` for an enterprise with allowed, denied, error, unpriced, and passive OTLP or JWT actor usage (`key_id == ""`) across multiple UTC days, including days older than `eventRetentionDays`
- **THEN** the response reads `GatewayUsageDaily` and `GatewayActorUsageDaily` from one read-only snapshot and returns matching `total_requests`, `allowed_requests`, `denied_requests`, `error_requests`, `unpriced_requests`, token totals, `usd_micros`, `by_model`, `by_key`, and disjoint `by_actor` without double-counting

#### Scenario: Bounded window query returns disjoint by_actor and per-gateway actors
- **WHEN** an authenticated caller invokes `GetGatewayUsage` over a bounded window containing an API-key event (`key_id = "k-1"`, `actor_id = "u-1"`), a passive OTLP event (`key_id = ""`, `actor_id = "alice@example.com"`, `auth_type = "otlp_claude_code"`), and an unidentified event (`key_id = ""`, `actor_id = ""`)
- **THEN** `by_key` contains only `k-1`, `by_actor` contains only `("alice@example.com", "otlp_claude_code")`, the passive sink entry in `by_gateway` includes `("alice@example.com", "otlp_claude_code")` in `actors` (and no entry for `k-1`), and KPI totals include all three events

#### Scenario: All-time query rejects explicit time bounds
- **WHEN** a caller invokes `GetGatewayUsage` with `all_time = true` together with `since` or `until`
- **THEN** the server rejects the request with `InvalidArgument`

#### Scenario: Omitted all_time preserves 24-hour default
- **WHEN** a caller invokes `GetGatewayUsage` with neither `all_time`, `since`, nor `until`
- **THEN** the server aggregates raw events over the 24 hours preceding now

### Requirement: Idempotent per-day reconciliation rebuilds rollups from retained events
`jennah gateway reconcile-usage` and the storage backend SHALL recompute targeted UTC days from `GatewayEvents` using one read-only range scan per enterprise and atomically replace mismatched `GatewayUsageDaily` and `GatewayActorUsageDaily` rows idempotently. Enterprise discovery SHALL include `GatewayActorUsageDaily`. Days older than `eventRetentionDays` SHALL NOT be overwritten unless targeted. Dry-run and apply outputs SHALL additively report actor rollup row changes.

#### Scenario: Reconciling a UTC day eliminates drift without double-counting
- **WHEN** an operator runs `jennah gateway reconcile-usage` over a range of retained UTC days containing both API-key events and passive OTLP actor events (including historical days written before `GatewayActorUsageDaily` existed)
- **THEN** each target day's `GatewayUsageDaily` and `GatewayActorUsageDaily` rows match the exact non-admission aggregate of `GatewayEvents` for that UTC day, and rerunning the command reports zero changes

#### Scenario: Dry-run or check mode reports drift without writing
- **WHEN** an operator runs `jennah gateway reconcile-usage --dry-run` on a day whose `GatewayUsageDaily` or `GatewayActorUsageDaily` counters differ from `GatewayEvents`
- **THEN** the command reports the mismatched day and row/counter deltas (including actor rollup deleted and upserted counts) without modifying either rollup table

### Requirement: jnh gateway usage supports all-time totals via --all
The `jnh gateway usage` CLI command SHALL accept an `--all` flag that sends `all_time = true` to `GetGatewayUsage`. Combining `--all` with `--since` or `--until` SHALL fail locally with a usage error before calling the server.

#### Scenario: Operator fetches all-time spend from the CLI
- **WHEN** a signed-in user runs `jnh gateway usage --all`
- **THEN** the CLI requests `GetGatewayUsage` with `all_time = true` and prints the lifetime request, token, USD, and unpriced totals

#### Scenario: Combining --all with --since or --until fails locally
- **WHEN** a user runs `jnh gateway usage --all --since 7d` or `jnh gateway usage --all --until 2026-12-01T00:00:00Z`
- **THEN** the CLI exits non-zero with a clear flag-conflict error without calling the API

### Requirement: GetGatewayUsageSeries returns contiguous UTC daily or monthly usage buckets
`GatewayService.GetGatewayUsageSeries` (`GET /v1/gateway/usage/series`) SHALL require `gateway.events:read` and read from the persistent daily usage rollup table without event-retention loss. It SHALL accept `granularity` (`DAILY` default or `MONTHLY`), optional `since`, `until`, `model`, and `key_id`, reject invalid bounds or excessive spans with `InvalidArgument`, and return ascending zero-filled UTC buckets with request, token, and micro-USD counters.

#### Scenario: Daily series defaults to 30 UTC days and zero-fills empty days
- **WHEN** a caller holding `gateway.events:read` invokes `GetGatewayUsageSeries` with `granularity = DAILY` (or unspecified) and no `since` or `until`
- **THEN** the response returns 30 ascending UTC daily buckets ending with the current UTC day, with zeroed counters for days that have no recorded usage

#### Scenario: Monthly series aggregates daily rollups across 12 UTC months past event retention
- **WHEN** a caller holding `gateway.events:read` invokes `GetGatewayUsageSeries` with `granularity = MONTHLY` and no `since` or `until` for an enterprise with daily rollup rows older than `eventRetentionDays`
- **THEN** the response returns 12 ascending UTC monthly buckets ending with the current UTC month, summing all daily rollup rows in each month

#### Scenario: Series supports optional model and API key filters
- **WHEN** a caller passes `model` and/or `key_id` to `GetGatewayUsageSeries`
- **THEN** each bucket sums only rollup rows matching those exact filters, keeping contiguous zero-filled buckets across the requested window

#### Scenario: Invalid window bounds or excessive span returns InvalidArgument
- **WHEN** a caller passes `since >= until`, a `DAILY` span exceeding 366 UTC days, or a `MONTHLY` span exceeding 60 UTC months
- **THEN** the server rejects the request with `InvalidArgument`

#### Scenario: Caller without gateway.events:read is refused
- **WHEN** a caller lacking `gateway.events:read` invokes `GetGatewayUsageSeries`
- **THEN** the server refuses the call with `PermissionDenied`

### Requirement: jnh gateway usage supports daily and monthly time series
The `jnh gateway usage` CLI command SHALL accept `--daily` and `--monthly` flags (mutually exclusive with each other and with `--all`) plus optional `--model`, `--key-id`, `--since`, and `--until`. When `--daily` or `--monthly` is set, it SHALL call `GetGatewayUsageSeries` and print a chronological UTC table (`DAY` or `MONTH`, `REQUESTS`, `ALLOWED`, `DENIED`, `ERRORS`, `TOKENS`, `USD`, `INPUT`, `OUTPUT`, `CACHED`, and `UNPRICED`) supporting `-o json`, `-o ndjson`, and `--fields`.

#### Scenario: Operator inspects daily usage series from the CLI
- **WHEN** a signed-in user runs `jnh gateway usage --daily`
- **THEN** the CLI requests `GetGatewayUsageSeries` with `granularity = DAILY` and prints one chronological row per UTC day

#### Scenario: Operator inspects filtered monthly usage series from the CLI
- **WHEN** a signed-in user runs `jnh gateway usage --monthly --model gpt-4o --key-id key_123`
- **THEN** the CLI forwards `granularity = MONTHLY`, `model = gpt-4o`, and `key_id = key_123` and prints one chronological row per UTC month

#### Scenario: Conflicting granularity or --all flags fail locally
- **WHEN** a user runs `jnh gateway usage --daily --monthly`, `--daily --all`, or `--monthly --all`
- **THEN** the CLI exits non-zero with a clear flag-conflict error without calling the API

### Requirement: Cache-write token counts are ingested from OTLP telemetry
Jennah SHALL parse prompt cache-write token counts from incoming OTLP LLM spans (including `gen_ai.usage.cache_creation.input_tokens` and `gen_ai.usage.cache_write.input_tokens`) and persist them on gateway audit events, budget usage rollups, and persistent daily usage rollups alongside existing input, output, and cache-read counts.

#### Scenario: Anthropic cache-creation span records cache-write tokens
- **WHEN** `agentgateway` exports an OTLP span carrying `gen_ai.usage.input_tokens = 1000`, `gen_ai.usage.cache_read.input_tokens = 200`, and `gen_ai.usage.cache_creation.input_tokens = 500`
- **THEN** the persisted event, budget usage rollup, and daily usage rollup record `cache_write_tokens = 500` alongside `input_tokens = 1000` and `cached_tokens = 200`

#### Scenario: Span without cache-write attribute defaults to zero
- **WHEN** an OTLP span omits cache-write token attributes
- **THEN** Jennah persists `cache_write_tokens = 0` without failing ingestion or changing existing cost calculation

### Requirement: Default pricing sync captures upstream cache-write rates
The pricing sync tool SHALL read `cache_write_mtok` (including single-threshold long-context tiers) from `pydantic/genai-prices` `prices/data.json` and emit additive `cache_write_input_micros_per_1m` fields in `pricing_defaults.json` while keeping `schema_version: 1`. Missing or omitted cache-write rates SHALL leave the field zero or omitted.

#### Scenario: Upstream model with cache-write rate syncs additively
- **WHEN** an upstream model defines `input_mtok = 3.0`, `output_mtok = 15.0`, `cache_read_mtok = 0.3`, and `cache_write_mtok = 3.75`
- **THEN** the generated catalog record stores `cache_write_input_micros_per_1m = 3750000` alongside the existing rates under `schema_version: 1`

#### Scenario: Upstream model without cache-write rate remains valid
- **WHEN** an upstream model omits `cache_write_mtok`
- **THEN** the sync tool omits or zeroes `cache_write_input_micros_per_1m` and validation succeeds

### Requirement: High-water budget usage invalidates peer caches and forces strong reads
When OTLP ingestion records usage for an enterprise that has any enabled budget at or above the configured high-water ratio (default `0.8`), or newly exhausted, the ingesting node SHALL broadcast a debounced `"usage"` invalidation carrying only the enterprise ID to cluster peers. When cached usage is at or above that threshold, or immediately after a usage invalidation, `ext_authz` SHALL read budget usage with strong consistency rather than bounded staleness.

#### Scenario: Approaching budget cap broadcasts coalesced usage invalidation
- **WHEN** an enterprise's enabled daily USD budget reaches `80%` utilization after OTLP spans persist on node A during a burst of requests
- **THEN** node A emits a coalesced `CTRL_BROADCAST_GATEWAY_INVALIDATE` broadcast with `kind = "usage"` and the enterprise ID, and node B drops its cached budget usage for that enterprise

#### Scenario: Exhausted or high-water usage bypasses bounded-staleness reads
- **WHEN** an enterprise has cached usage at or above the high-water threshold (or just received a `"usage"` invalidation) and `controlPlane.cache.readMaxStaleness` is set
- **THEN** `ext_authz` reloads budget usage using a strong store read rather than a bounded-staleness read

#### Scenario: Below-threshold traffic avoids cross-node invalidation storms
- **WHEN** an enterprise's enabled budgets are all below the high-water threshold
- **THEN** OTLP ingestion invalidates only the local node's usage cache and sends no cross-node `"usage"` broadcast

### Requirement: Rolling OTLP telemetry-gap detection alerts on missing usage spans
Jennah SHALL track per-enterprise and per-gateway-token rolling counts of allowed `ext_authz` LLM calls, ingested OTLP LLM spans, and OTLP persistence errors. When allowed LLM calls exceed the configured minimum within the rolling window (default 5 minutes) while ingested spans lag sharply or stay zero, Jennah SHALL emit structured warning logs and update gap counters. Operators MAY opt into failing closed on prolonged silence via configuration; default behavior SHALL be warn-only.

#### Scenario: Missing OTLP spans trigger structured warning after minimum sample
- **WHEN** a gateway token authorizes at least `telemetryGapMinCalls` LLM requests within `telemetryGapWindow` and zero OTLP LLM spans are ingested for that gateway token
- **THEN** Jennah logs a structured warning naming the enterprise ID, gateway token ID, allowed call count, ingested span count, and persistence error count, and increments the telemetry-gap counter

#### Scenario: Healthy telemetry stream triggers no gap alert
- **WHEN** OTLP LLM spans arrive continuously alongside allowed LLM calls for a gateway token
- **THEN** no telemetry-gap warning is emitted and the gap state remains clear

#### Scenario: Default warn-only mode never blocks requests
- **WHEN** `telemetryGapAction` is unset or `"warn"` and a gateway token is in a telemetry-gap state
- **THEN** `ext_authz` continues evaluating requests normally without returning an error caused by the gap detector

#### Scenario: Optional fail-closed action refuses requests during prolonged silence
- **WHEN** `telemetryGapAction` is explicitly configured to `"deny"` and a gateway token exceeds the configured silence threshold with zero ingested spans
- **THEN** `ext_authz` rejects subsequent LLM requests from that gateway token with HTTP `503` and reason `telemetry_unavailable`

### Requirement: ListGatewayEvents supports filtering by caller actor_id
`jennah.gateway.v1.ListGatewayEventsRequest` SHALL accept an optional, additive `string actor_id = 11` field. When `actor_id` is non-empty, both Cloud Spanner (`ListEvents` and `ListEventsHot`) and PostgreSQL (`ListEvents`) SHALL filter results to rows where `ActorId` / `actor_id` equals the requested value, combinable with `key_id`, `outcome`, `model`, `mcp_tool`, `gateway_token_id`, `since`, and `until`, with zero DDL or schema changes. The page-1 read cache key (`eventsCacheKey`) SHALL include `ActorID` so cached responses never cross-contaminate across different `actor_id` filters or between filtered and unfiltered queries. `jnh gateway events` SHALL expose `--actor-id` for CLI parity. For N / N-1 rolling-upgrade compatibility, older backends ignore unknown protobuf field 11 without error, and an empty `actor_id` preserves existing behavior.

#### Scenario: Filtering ListGatewayEvents by actor_id returns only matching passive OTLP or JWT events
- **WHEN** an enterprise stores passive OTLP or JWT events with empty `key_id` and distinct `actor_id` values (`"alice@example.com"` and `"bob@example.com"`) as well as API-key events, and a caller invokes `ListGatewayEvents` with `actor_id = "alice@example.com"`
- **THEN** the response returns only events whose `actor_id` equals `"alice@example.com"`, including events with an empty `key_id`

#### Scenario: Read cache keys separate filtered actor_id queries from unfiltered queries and other actor_id values
- **WHEN** a caller queries page 1 of `ListGatewayEvents` with no `actor_id`, then with `actor_id = "alice@example.com"`, and then with `actor_id = "bob@example.com"` while the read cache is warm
- **THEN** each query uses a distinct cache key and returns only the events matching its own `actor_id` filter

#### Scenario: Combining actor_id with outcome or gateway_token_id narrows results accurately across Spanner and PostgreSQL
- **WHEN** an enterprise has events for `"alice@example.com"` across outcomes (`allow` and `deny`) and remote gateways (`tok-aws` and `tok-gcp`), and a caller queries `ListGatewayEvents` with `actor_id = "alice@example.com"`, `outcome = deny`, and `gateway_token_id = "tok-aws"`
- **THEN** both Cloud Spanner and PostgreSQL return only the denied events for `"alice@example.com"` originating from `"tok-aws"`

### Requirement: Daily actor usage rollups persist non-API-key caller metrics independently of event retention
Jennah SHALL maintain a daily actor usage rollup table (`GatewayActorUsageDaily` / `gateway_actor_usage_daily`) keyed by `(enterprise_id, day, actor_id, auth_type)` with no TTL. `RecordEvent` (non-admission events) and `RecordBudgetUsage` SHALL upsert it in the same transaction as `GatewayUsageDaily` strictly when `ev.KeyID == ""` and `ev.ActorID != ""`. `GatewayUsageDaily` remains the sole source of truth for KPI totals, `by_model`, `by_key`, and `GetGatewayUsageSeries`.

#### Scenario: Passive OTLP or JWT event with empty KeyId increments actor rollup atomically
- **WHEN** an event with `key_id = ""`, `actor_id = "alice@example.com"`, `auth_type = "otlp_claude_code"`, `1000` input tokens, `500` output tokens, `200` cached tokens, `100` cache-write tokens, and `10500` USD micros is recorded and is not an admission-only allow row
- **THEN** the matching `(enterprise, utc_day, "alice@example.com", "otlp_claude_code")` actor rollup row increments `total_requests` by `1`, `allowed_requests` by `1`, `input_tokens` by `1000`, `output_tokens` by `500`, `cached_tokens` by `200`, `cache_write_tokens` by `100`, `total_tokens` by `1500`, and `usd_micros` by `10500` in the same transaction as `GatewayUsageDaily`

#### Scenario: API-key event does not write to the actor rollup table
- **WHEN** an event with a non-empty `key_id` is recorded (even if `actor_id` is also populated)
- **THEN** `GatewayUsageDaily` increments as before and no row is inserted or updated in the actor rollup table

#### Scenario: Duplicate trace/span retry does not double-count actor rollups
- **WHEN** an event sharing `(enterprise_id, trace_id, span_id)` with an already-recorded event is submitted again
- **THEN** no second event row is written and neither `GatewayUsageDaily` nor the actor rollup table increments

#### Scenario: Actor rollups survive event retention expiry
- **WHEN** raw audit events expire and are deleted after `eventRetentionDays`
- **THEN** the corresponding actor rollup rows remain intact and continue contributing to all-time `by_actor` breakdowns

### Requirement: Monthly, historical UTC-day, and per-user gateway usage rollups
`GatewayService.GetGatewayUsage` SHALL accept an additive `month` (`YYYY-MM`, UTC, mutually exclusive with `all_time`, `since`, and `until`), reject bounded requests where `since >= until`, route UTC-day-aligned requests whose `since` predates `eventRetentionDays` to `GetUsageDailyRange` across `GatewayUsageDaily` and `GatewayActorUsageDaily` (while keeping windows within retention on `GatewayEvents` to preserve `by_gateway`), return `earliest_month`, and compute `by_user` server-side by attributing API keys to `created_by_user_id` and merging non-key actors across `auth_type` by exact `user_id` or case-insensitive `email` (with graceful degradation when `AuthStore` is unavailable). `GetGatewayUsageSeries` SHALL accept additive `actor_id`, `key_ids`, `actor_ids`, and `user_id` filters (rejecting `model` combined with actor/user filters, `user_id` combined with explicit caller filters, and caller-supplied lists exceeding 100 entries). `jnh gateway usage` SHALL expose `--month`, `--range` (`24h`, `mtd`, `last-month`, `last-3m`, and `all`), bare `YYYY-MM-DD` UTC midnight parsing on `--since` and `--until`, `--by-user`, `--actor-id`, and `--user`, and MCP `get_gateway_usage` SHALL expose `month`, `byUser`, `moreUsers`, and `earliestMonth`.

#### Scenario: Historical month or custom UTC range survives event retention
- **WHEN** a caller requests `month = "2026-08"` or a UTC-midnight `since` predating `eventRetentionDays`
- **THEN** `GetGatewayUsage` aggregates `GatewayUsageDaily` and `GatewayActorUsageDaily` without TTL loss and returns `by_user` and `earliest_month`

#### Scenario: CLI preset ranges and bare UTC dates
- **WHEN** a user runs `jnh gateway usage --range mtd --by-user` or `jnh gateway usage --since 2026-06-01 --until 2026-06-16`
- **THEN** the CLI resolves the UTC midnight bounds cleanly without conflicting with the default `--since` flag and prints the requested table or series

### Requirement: Gateway CLI status displays event quota, pause, and redaction state
`jnh gateway status` SHALL display `monthlyGatewayEvents` (`<used> / <limit>` when a positive limit applies, or `<used>` when used is positive and limit is zero; omitted when both are zero), `auditStoragePaused` (when paused), and `bodyRedactionActive` alongside its existing status fields. Structured formats SHALL preserve the full `GetGatewayStatusResponse` verbatim.

#### Scenario: Status shows monthly event quota and paused storage
- **WHEN** a caller runs `jnh gateway status` and the server returns `monthly_gateway_events_used: 1000`, `monthly_gateway_events_limit: 1000`, and `audit_storage_paused: true`
- **THEN** the table output displays `1000 / 1000` for monthly gateway events, indicates audit storage is paused, and shows body redaction status

#### Scenario: Status omits unused quota fields when unmetered
- **WHEN** `monthly_gateway_events_limit` is `0`, `monthly_gateway_events_used` is `0`, and `audit_storage_paused` is `false`
- **THEN** the table omits the empty quota and pause columns while still showing body redaction status

### Requirement: Gateway CLI usage displays token splits, errors, and model and key breakdowns
In default summary mode (when none of `--by-user`, `--daily`, or `--monthly` is set), `jnh gateway usage` SHALL include `errorRequests`, `inputTokens`, `outputTokens`, and `cachedTokens` in its summary view. In table mode (without a projection), it SHALL render `TOP CALLERS` (`by_key`) above `TOP MODELS` (`by_model`) breakdown tables below the summary when non-empty, with matching metric columns (`REQUESTS`, `INPUT TOKENS`, `OUTPUT TOKENS`, `ESTIMATED USD`, and `UNPRICED`). In table mode, `TOP CALLERS` SHALL perform a best-effort API key lookup to show the key label (with ` (revoked)` when revoked), falling back silently to `keyId` when the lookup is unpermitted or the key is missing. A `--top` flag (default `10`, `0` for all) SHALL limit breakdown rows in table mode only. In `-o ndjson` (without a projection), it SHALL emit all entries as a `"usage"` record with nested breakdown slices omitted, followed by `"keyUsage"`, `"modelUsage"`, and (when present) `"gatewayUsage"`, `"actorUsage"`, and `"userUsage"` records. `-o json` SHALL return `GetGatewayUsageResponse` verbatim.

#### Scenario: Usage shows token splits and aligned Top callers and Top models tables
- **WHEN** a caller runs `jnh gateway usage` in default summary mode (without `--by-user`, `--daily`, or `--monthly`) and the response contains `error_requests`, token splits, `by_key`, and `by_model`
- **THEN** table output displays the summary with error count and input/output/cached tokens, followed by `TOP CALLERS` above `TOP MODELS`, each showing `REQUESTS`, `INPUT TOKENS`, `OUTPUT TOKENS`, `ESTIMATED USD`, and `UNPRICED`, capped at `--top` rows (default `10`; `0` for all)

#### Scenario: Top callers resolves API key labels and falls back on missing permissions
- **WHEN** `jnh gateway usage` renders `TOP CALLERS` in table mode
- **THEN** known API keys display their label (with ` (revoked)` if revoked), and if listing API keys is unpermitted or omits a key ID, the raw `keyId` is shown without failing the command

#### Scenario: Usage streams separate NDJSON records without duplication
- **WHEN** a caller runs `jnh gateway usage -o ndjson` in default summary mode (without `--by-user`, `--daily`, or `--monthly`)
- **THEN** the stream emits a `"usage"` record with nested breakdown slices omitted, followed by all `"keyUsage"`, `"modelUsage"`, `"gatewayUsage"`, `"actorUsage"`, and `"userUsage"` records
