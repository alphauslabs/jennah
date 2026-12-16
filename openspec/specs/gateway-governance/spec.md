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
- **WHEN** `GatewayStore` is configured and a cache-miss policy lookup returns a storage error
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
