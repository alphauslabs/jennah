# Spec Delta

## MODIFIED Requirements

### Requirement: Enterprise and API-key token and USD budgets are enforced fail-closed
The platform SHALL enforce `daily` and `monthly` token caps (`max_tokens`) and USD caps (`max_usd_micros`) scoped to an enterprise, an API key, or a `rule` with glob matchers (`roles`, `user_ids`, `key_ids`, `gateway_token_ids`, and `models`) and `group_by` (`enterprise`, `user`, `api_key`, `gateway`, or `model`). Matching enabled budgets apply additively; any exhausted budget returns HTTP `429` (`budget_exceeded`), naming `budget_id` and group key, and records a denied audit event.

#### Scenario: API-key daily token budget is exhausted
- **WHEN** an API key has an enabled `daily` budget of `100000` tokens and its recorded UTC daily usage is `100500` tokens
- **THEN** `ext_authz` rejects subsequent requests from that key with HTTP `429` and error type `budget_exceeded`, while other keys in the enterprise remain unaffected

#### Scenario: Enterprise monthly USD budget blocks all callers in the enterprise
- **WHEN** an enterprise has an enabled `monthly` budget of `50000000` USD micros ($50) and its recorded UTC monthly spend is `50000000` USD micros
- **THEN** `ext_authz` rejects subsequent requests from any member or API key in that enterprise with HTTP `429` and error type `budget_exceeded`

#### Scenario: Default per-user daily USD budget caps each user independently
- **WHEN** an enterprise enables a `rule` budget with no matchers, `group_by = user`, `period = daily`, and `max_usd_micros = 20000000` ($20), and user `alice` spends $20 across her API keys and JWT sessions while user `bob` has spent $2
- **THEN** `ext_authz` rejects `alice`'s next request with HTTP `429` (`budget_exceeded`) naming the `budget_id` and `alice`'s group key, while `bob`'s requests remain allowed without creating per-user budget rows

#### Scenario: Per-gateway budget isolates edge and VPC gateways
- **WHEN** an enterprise enables a `rule` budget matching `gateway_token_ids = ["tok-edge"]` with `group_by = gateway` and `max_usd_micros = 100000000` ($100), and combined usage on `tok-edge` reaches $100
- **THEN** `ext_authz` rejects requests arriving via `tok-edge` with HTTP `429` (`budget_exceeded`), while requests arriving via `tok-aws` remain allowed

#### Scenario: Per-model budget caps expensive models without blocking cheaper models or MCP calls
- **WHEN** an enterprise enables a `rule` budget matching `models = ["*opus*"]` with `group_by = model` and `max_tokens = 500000`, and usage for `claude-opus-4` reaches `500000` tokens
- **THEN** `ext_authz` rejects `claude-opus-4` requests with HTTP `429` (`budget_exceeded`), while `claude-sonnet-4` and non-LLM MCP tool calls remain allowed

#### Scenario: Compound rule budget stacks with enterprise-wide budget
- **WHEN** an enterprise has a generic `$500/day` `enterprise` budget and a `rule` budget matching `gateway_token_ids = ["tok-edge"]` and `models = ["*opus*"]` with `group_by = user` at `$10/day`
- **THEN** each user's Opus spend on `tok-edge` is capped at `$10/day` independently, and all traffic is also capped by the shared `$500/day` enterprise budget

#### Scenario: Missing grouping dimension skips the rule budget
- **WHEN** a JWT caller with an empty `key_id` hits a `rule` budget with `group_by = api_key`, a non-LLM MCP call with an empty `model` hits a `rule` budget with `group_by = model`, or a shared-secret gateway with an empty `gateway_token_id` hits a `rule` budget with `group_by = gateway`
- **THEN** that rule budget does not match the request and is neither enforced nor incremented for that call

### Requirement: OTLP/gRPC telemetry ingestion records audit events and atomic budget usage
Jennah SHALL serve `TraceService` on its internal gateway gRPC listener, guarded by `gateway.sharedSecret` when set. Governed spans with `x-jennah-org-id` deduplicate by `(enterprise_id, trace_id, span_id)`, write `gateway_events`, and increment UTC `daily` and `monthly` `gateway_budget_usage` and matching `gateway_rule_budget_usage` buckets atomically. Passive `--kind otlp` spans SHALL NOT increment either table. Denied `ext_authz` calls record in `gateway_events`.

#### Scenario: Ingesting an agentgateway LLM span updates events and budgets once
- **WHEN** `agentgateway` exports an OTLP span for enterprise `ent-a` and API key `key-1` with model `gpt-4o-mini`, `1000` input tokens, and `500` output tokens, and retries the same `(trace_id, span_id)` once
- **THEN** exactly one `gateway_events` row is stored and both enterprise and `key-1` daily and monthly `gateway_budget_usage` counters increment by `1500` tokens once

#### Scenario: Governed agentgateway span updates legacy and matching rule buckets once
- **WHEN** `agentgateway` exports an OTLP span for enterprise `ent-a`, user `u-1`, role `member`, API key `key-1`, gateway token `tok-edge`, and model `claude-opus-4` with `1000` input tokens and `500` output tokens, and retries the same `(trace_id, span_id)` once
- **THEN** exactly one `gateway_events` row is stored, and legacy enterprise/API-key buckets plus each matching enabled rule budget bucket increment by `1500` tokens once

#### Scenario: Passive OTLP sink telemetry does not increment inline budgets
- **WHEN** a client authenticated with a `--kind otlp` token exports a passive OTLP span for `ent-a` with `1000` input tokens and `500` output tokens
- **THEN** the span is stored in `gateway_events` and daily usage rollups as passive telemetry, and zero rows in `gateway_budget_usage` or `gateway_rule_budget_usage` are created or incremented

#### Scenario: Shared secret protects OTLP ingestion
- **WHEN** `gateway.sharedSecret` is configured and an OTLP `Export` call omits or mismatches `x-jennah-gateway-secret`
- **THEN** the receiver rejects the call with gRPC `Unauthenticated` and stores nothing

### Requirement: Models without a price are refused under a USD budget
When an enabled legacy or matching `rule` USD budget covers the request (`user_id`, `role`, `key_id`, `gateway_token_id`, and `model`) and the model lacks a price in the built-in table or `gateway.modelPricing`, `ext_authz` SHALL reject with HTTP `403` (`model_unpriced`), naming the model and budget, and record a denied event. Operators may disable this via `gateway.unpricedModels: "allow"`. Token caps and model-less calls SHALL NOT trigger it.

#### Scenario: Unpriced model under a USD budget
- **WHEN** an enterprise has an enabled USD budget and a member requests a model that has no price
- **THEN** `ext_authz` rejects the request with HTTP `403` and error type `model_unpriced`

#### Scenario: Budget covers another key
- **WHEN** only API key `key-1` has a USD budget and `key-2` requests a model that has no price
- **THEN** the request is not refused for its missing price

#### Scenario: Operator allows unpriced models
- **WHEN** `gateway.unpricedModels` is `"allow"` and a caller with a USD budget requests a model that has no price
- **THEN** the request is allowed and its usage is recorded as `unpriced`

#### Scenario: Unpriced model matching a USD rule budget is refused
- **WHEN** an enterprise has only a `rule` USD budget matching `gateway_token_ids = ["tok-edge"]` and a caller on `tok-edge` requests a model that has no price
- **THEN** `ext_authz` rejects the request with HTTP `403` and error type `model_unpriced`, naming the model and rule `budget_id`

#### Scenario: Unpriced model outside a USD rule budget is not refused for missing price
- **WHEN** an enterprise has only a `rule` USD budget matching `gateway_token_ids = ["tok-edge"]` and a caller on `tok-aws` requests a model that has no price
- **THEN** the request is not refused with `model_unpriced`

## ADDED Requirements

### Requirement: Policy-style gateway budgets are managed through API, CLI, and Web Console
The platform SHALL accept additive `jennah.gateway.v1` `rule` budget fields, reject matchers or `group_by` on legacy scopes with `InvalidArgument`, require a valid `group_by` on `rule` budgets, cap total budgets per enterprise at `128`, enforce `gateway.budgets:manage` (refusing API keys) and `GatewayGovernance`, and expose rule management and top active group usage in `jnh gateway budgets` and the Web Console.

#### Scenario: Admin creates and inspects a compound rule budget via CLI
- **WHEN** a signed-in admin runs `jnh gateway budgets set edge-opus-per-user --scope rule --group-by user --gateway tok-edge --model '*opus*' --period daily --max-usd 10` and then `jnh gateway budgets list`
- **THEN** the rule budget persists, local and peer config caches invalidate, and `list` displays the rule filters and active top group usage buckets

#### Scenario: Legacy scope rejects rule matcher fields
- **WHEN** an admin calls `UpsertGatewayBudget` with `scope_kind = ENTERPRISE` or `API_KEY` together with any matcher list or `group_by`
- **THEN** the server rejects the request with `InvalidArgument` and stores nothing

#### Scenario: API key caller cannot mutate rule budgets
- **WHEN** a caller authenticated with a `jennah_sk_` API key invokes `UpsertGatewayBudget` for a `rule` budget
- **THEN** the server refuses the call with `PermissionDenied`

#### Scenario: Enterprise budget limit is enforced
- **WHEN** an enterprise already has `128` configured budgets and an admin attempts to create a `129th` budget
- **THEN** the server rejects the request with `InvalidArgument` (or resource limit error) without inserting a new budget
