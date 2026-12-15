# Design: Tier 2 Gateway Governance and LLM Proxy Console

## Context

Today's Tier 1 gateway (`pkg/gateway`) serves `envoy.service.auth.v3.Authorization/Check` on `gateway.extAuthzAddr` (`:8085`). It resolves callers via `authmw.ResolveBearer`, evaluates static rules parsed from `config.yaml` (`gateway.policies`), checks an approved `x-jennah-approval-id` when `requireApproval: true`, enforces an in-memory per-enterprise requests-per-minute limiter, injects `x-jennah-*` headers (and `DynamicMetadata`), and emits `glog` + optional `extension.AuditEvent` lines.

`agentgateway` (v1.8.1) is a stateless Apache 2.0 Rust proxy configured via YAML (`deploy/postgres/agentgateway.example.yaml`). It natively exports OpenTelemetry (OTLP/gRPC) spans containing `gen_ai.*` attributes (model, input/output/cached tokens, status, and latency) and custom span attributes populated from `ext_authz` dynamic metadata (`frontendPolicies.tracing` + `config.tracing.fields.add`).

All six existing stores (`authstore`, `agentstore`, `dsstore`, `approvals`, `lifecycle`, and `querygate`) follow the dual-storage architecture: domain `Backend` interface in `pkg/<name>`, Cloud Spanner implementation in `pkg/<name>`, PostgreSQL 16+ implementation in `pkg/<name>/postgres` with a static tenancy guard (`TestEveryPostgresStatementClampsEnterprise`), and a shared conformance suite in `pkg/<name>/conformance`.

## Goals / Non-Goals

**Goals:**
- Persist per-enterprise gateway policies, daily and monthly token/USD budgets, usage rollups, and audit events across PostgreSQL 16+ (including YugabyteDB YSQL) and Cloud Spanner.
- Enforce enterprise policies and token/USD budgets in `ext_authz` with low latency and fail-closed budget semantics.
- Ingest `agentgateway` OTLP/gRPC traces directly in `jennah` (no mandatory external collector required for single-node or small VPC setups, while staying standard OTLP so an OTel Collector can sit in front in large deployments).
- Execute opt-in `captureDataset` writes through `pkg/redact.Scrubber` into Jennah Datasets without ever blocking proxied LLM traffic.
- Provide a canonical `jennah/gateway/v1` API, RBAC permissions, `jnh gateway` CLI, and a live `/` (**LLM proxy**) console experience.

**Non-Goals:**
- Dynamic Kubernetes CRD / `HTTPRoute` / `InferencePool` reconciliation (Step D1 / Step D3).
- Writing a built-in secret or PII regex detector inside `pkg/redact` (per `pkg/redact/redact.go`, wiring a real detector is a separate explicit decision; this change enforces the `redact.Scrubber` interface seam and defaults body capture to off).
- Multi-currency billing or invoice generation (cost attribution is internal USD microcents for governance and visibility).

## Decisions

### D1. Dual-Storage `pkg/gatewaystore` Package

Add `pkg/gatewaystore` following the same layout as `pkg/approvals`:

- `pkg/gatewaystore/backend.go`: `Backend` interface and domain types (`Policy`, `Budget`, `BudgetUsage`, `Event`, `UsageSummary`, and cursor/filter types).
- `pkg/gatewaystore/store.go` + `ddl.go`: Cloud Spanner control-plane implementation (interleaved under `Enterprises` or keyed by `EnterpriseId`, using native row TTL on `GatewayEvents`).
- `pkg/gatewaystore/postgres/`: PostgreSQL 16+ (`pgx/v5`) implementation with `ControlPlaneDDL`, static `TestEveryPostgresStatementClampsEnterprise` AST guard, and `SweepExpiredEvents` wired into `runTTLSweeper`.
- `pkg/gatewaystore/conformance/`: shared conformance suite run by both PostgreSQL and Spanner emulator CI jobs.

**Tables (logical schema, PostgreSQL names shown):**

1. `gateway_policies`:
   - PK: `(enterprise_id, policy_id)`
   - Columns: `priority INT NOT NULL`, `enabled BOOLEAN NOT NULL DEFAULT TRUE`, `effect TEXT NOT NULL` (`allow` or `deny`), `description TEXT`, `roles TEXT[]`, `key_ids TEXT[]`, `models TEXT[]`, `mcp_tools TEXT[]`, `paths TEXT[]`, `require_approval BOOLEAN NOT NULL DEFAULT FALSE`, `capture_dataset TEXT`, `capture_bodies BOOLEAN NOT NULL DEFAULT FALSE`, `created_by TEXT`, `created_at TIMESTAMPTZ`, `updated_at TIMESTAMPTZ`.
2. `gateway_budgets`:
   - PK: `(enterprise_id, budget_id)`
   - Columns: `scope_kind TEXT NOT NULL` (`enterprise` or `api_key`), `scope_id TEXT NOT NULL` (empty or `enterprise_id` for enterprise-wide, `key_id` for API key), `period TEXT NOT NULL` (`daily` or `monthly`), `max_tokens BIGINT` (nullable, `> 0`), `max_usd_micros BIGINT` (nullable, `> 0`, where `1 USD = 1,000,000` micros), `enabled BOOLEAN NOT NULL DEFAULT TRUE`, `created_at TIMESTAMPTZ`, `updated_at TIMESTAMPTZ`.
   - Unique index on `(enterprise_id, scope_kind, scope_id, period)` so one active daily and one active monthly cap exist per target.
3. `gateway_budget_usage`:
   - PK: `(enterprise_id, scope_kind, scope_id, period, window_start)` where `window_start` is UTC midnight (`daily`) or UTC 1st-of-month (`monthly`).
   - Columns: `input_tokens BIGINT NOT NULL DEFAULT 0`, `output_tokens BIGINT NOT NULL DEFAULT 0`, `cached_tokens BIGINT NOT NULL DEFAULT 0`, `total_tokens BIGINT NOT NULL DEFAULT 0`, `usd_micros BIGINT NOT NULL DEFAULT 0`, `request_count BIGINT NOT NULL DEFAULT 0`, `updated_at TIMESTAMPTZ NOT NULL`.
   - Updated atomically via `INSERT ... ON CONFLICT DO UPDATE SET ... = current + EXCLUDED....` (Postgres) / `ReadWriteTransaction` increment (Spanner).
4. `gateway_events`:
   - PK: `(enterprise_id, occurred_at DESC, event_id)` (keyset-paginated newest-first).
   - Columns: `event_id TEXT`, `trace_id TEXT`, `span_id TEXT`, `actor_id TEXT`, `auth_type TEXT`, `key_id TEXT`, `role TEXT`, `method TEXT`, `path TEXT`, `model TEXT`, `mcp_method TEXT`, `mcp_tool TEXT`, `policy_id TEXT`, `outcome TEXT` (`allow`, `deny`, or `error`), `reason TEXT`, `http_status INT`, `latency_ms INT`, `input_tokens BIGINT`, `output_tokens BIGINT`, `cached_tokens BIGINT`, `usd_micros BIGINT`, `pricing_status TEXT` (`priced`, `unpriced`, or `na`), `capture_dataset TEXT`, `expires_at TIMESTAMPTZ NOT NULL`.
   - Default retention: 90 days (configurable via `gateway.eventRetentionDays`).

### D2. Policy Precedence and Short-TTL Cache in `pkg/gateway`

`ext_authz` sits on the hot path of every proxied LLM and MCP call, so it cannot hit PostgreSQL cold on every request without caching, nor can enterprise rules override operator-level safety blocks.

- **Evaluation order:**
  1. Operator-enforced static YAML rules (`gateway.policies` entries with `operatorEnforced: true`) run first so platform operators can globally block models or paths across every tenant.
  2. Enterprise database rules (`enabled = true`, ordered by `priority ASC, policy_id ASC`) run next.
  3. Non-enforced static YAML rules run as fallback defaults when no enterprise DB rule matched, followed by `gateway.defaultEffect` (`allow` or `deny`).
- **Caching:** `pkg/gateway` holds a bounded per-enterprise LRU cache (`policyCacheTTL`, default `5s`) for policies and budget snapshots. `GatewayService` mutations invalidate the local cache immediately, and bounded TTL guarantees cross-node convergence without requiring a separate pub/sub channel.
- **Fail-closed on store error:** If `GatewayStore` is configured and a cache-miss policy lookup fails with a database error, `ext_authz` denies the request (`503 Service Unavailable`, `gateway_store_unavailable`) rather than failing open.

### D3. Budget Accounting and Fail-Closed Gate

- On every `ext_authz` `Check` (after auth and policy allow, before upstream forwarding), `pkg/gateway` checks active `gateway_budgets` matching `(enterprise_id, 'enterprise', '')` and (when `id.ViaAPIKey`) `(enterprise_id, 'api_key', id.APIKeyID)` for the current UTC `daily` and `monthly` windows.
- If `total_tokens >= max_tokens` or `usd_micros >= max_usd_micros` for any matching enabled budget, `ext_authz` returns HTTP `429 Too Many Requests` (`codes.ResourceExhausted`) with JSON error `{"error":{"type":"budget_exceeded","message":"...","budget_id":"..."}}` and records a `deny` (`reason: "budget_exceeded"`) event.
- **Concurrency trade-off:** Token counts are only known after the LLM responds (via OTLP), so in-flight requests running concurrently right at the boundary can slightly overshoot a cap by the size of those in-flight responses. This is standard for token/USD proxies and is explicitly documented under Risks.

### D4. Native OTLP/gRPC Telemetry Receiver on `jennah`

- Register `opentelemetry.proto.collector.trace.v1.TraceServiceServer` (`go.opentelemetry.io/proto/otlp/collector/trace/v1`) on Jennah's internal gateway gRPC listener (`gateway.extAuthzAddr`, `:8085`, or an optional dedicated `gateway.otlpAddr` if an operator prefers `:4317`).
- Authenticate `Export` calls with the same optional `x-jennah-gateway-secret` gRPC metadata used by `ext_authz`.
- **Span extraction:** For each incoming span carrying `x-jennah-org-id` (populated by `agentgateway` from `ext_authz` `DynamicMetadata` via `config.tracing.fields.add`), extract:
  - Identity and governance: `org_id`, `actor_id`, `auth_type`, `key_id`, `role`, `policy_id`, `capture_dataset`.
  - Target: `gen_ai.request.model` (fallback `x-jennah-model`), `mcp.method.name` / `x-jennah-mcp-tool`, `http.request.method`, `url.path`.
  - Outcome and metrics: `http.response.status_code`, span duration (`latency_ms`), `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`, `gen_ai.usage.cache_read.input_tokens` (fallback provider-specific cache token attributes).
  - Optional bodies (only when present in span events/attributes and allowed by policy): `gen_ai.prompt` / `gen_ai.completion` (or `gen_ai.input.messages` / `gen_ai.output.messages`).
- **Denied requests:** Requests rejected by `ext_authz` never reach upstream and may not emit `gen_ai.*` spans. `Server.Check` records denied decisions asynchronously (bounded non-blocking worker queue with drop counter on saturation) directly into `gateway_events` so the Console traffic log shows both allowed calls (with tokens/cost) and blocked calls (with policy/budget/approval reason).
- **Idempotency:** Deduplicate OTLP retries by `(enterprise_id, trace_id, span_id)` (where `span_id` is non-empty) so collector retries never double-count budget usage.

### D5. Deterministic USD Cost Attribution

- Ship a versioned, in-binary default pricing table in `pkg/gateway/pricing.go` storing `input_micros_per_1m`, `output_micros_per_1m`, and `cached_input_micros_per_1m` (integer micro-USD, avoiding float drift) for common Bedrock (Claude, Nova, Titan), Anthropic, and OpenAI models, matched by exact name or glob pattern.
- Allow operators to add or override entries via `gateway.modelPricing` in `config.yaml` (including custom self-hosted vLLM/SGLang models with `0` or internal chargeback rates).
- When no pricing entry matches a model, record `usd_micros = 0` and `pricing_status = "unpriced"` (and `"na"` for non-LLM MCP calls). Never fabricate a cost.

### D6. Opt-In `captureDataset` Through `pkg/redact.Scrubber`

- A policy may specify `captureDataset: "<dataset-id>"` and `captureBodies: bool` (default `false`).
- During OTLP ingestion, when `capture_dataset` is non-empty and the policy allows capture:
  1. Look up the dataset under the SAME `enterprise_id` in `dsstore.Backend`. Never cross enterprise boundaries.
  2. Ensure the dataset has a `gateway_traces` table with fixed columns (`event_id` PK, `occurred_at` TIMESTAMP, `trace_id`, `actor_id`, `key_id`, `model`, `policy_id`, `http_status` INT64, `latency_ms` INT64, `input_tokens` INT64, `output_tokens` INT64, `usd_micros` INT64, `prompt_text`, `response_text`, `redaction_count` INT64). If the dataset does not exist or lacks a compatible `gateway_traces` table, log a warning and skip capture (never fail OTLP ingestion or auto-create datasets an admin did not create).
  3. Always pass `prompt_text` and `response_text` (empty when `captureBodies` is false) through `s.cfg.Scrubber.Scrub(...)` (defaulting to `redact.None{}` and visibly greppable, or an extension-provided `redact.Scrubber`), recording the total `redaction_count`.
  4. Commit the row using `dsstore.Backend.CommitData` with idempotency key `gw-trace-<event_id>`.
- **Privacy posture:** `captureBodies` defaults to `false` (metadata-only capture) so raw prompts and completions are never persisted into Datasets unless an enterprise admin explicitly opts in on a specific policy.

### D7. Optional S3 Immutable Audit Batcher

- Add optional `gateway.auditS3` config (`bucket`, `prefix`, `region`, `flushInterval`, `maxBatchSize`) using AWS SDK v2 default ambient credentials (IRSA / EKS Pod Identity / EC2 instance role).
- Batches serialized `GatewayEvent` JSONL lines (gzipped, partitioned by `prefix/dt=YYYY-MM-DD/hr=HH/ent=<enterprise_id>/<uuid>.jsonl.gz`) asynchronously on a background worker.
- Disabled by default (`gateway.auditS3 == nil`), keeping local Docker Compose zero-dependency.

### D8. Canonical `jennah/gateway/v1` API, RBAC, and `jnh gateway` CLI

- Define `jennah/gateway/v1/gateway.proto` in `jennah-api` with HTTP annotations (`google.api.http`) for `jennah-proxy`:
  - `GetGatewayStatus` (`GET /v1/gateway/status`): reports whether `gateway.enabled` is true, whether OTLP ingestion is active, default effect, global RPM limit, and active static operator rule count.
  - `ListGatewayPolicies` (`GET /v1/gateway/policies`)
  - `UpsertGatewayPolicy` (`PUT /v1/gateway/policies/{policy_id}`)
  - `DeleteGatewayPolicy` (`DELETE /v1/gateway/policies/{policy_id}`)
  - `ListGatewayBudgets` (`GET /v1/gateway/budgets`)
  - `UpsertGatewayBudget` (`PUT /v1/gateway/budgets/{budget_id}`)
  - `DeleteGatewayBudget` (`DELETE /v1/gateway/budgets/{budget_id}`)
  - `ListGatewayEvents` (`GET /v1/gateway/events`, keyset-paginated with filters: `outcome`, `model`, `mcp_tool`, `key_id`, `since`, `until`)
  - `GetGatewayUsage` (`GET /v1/gateway/usage`, aggregated tokens, USD micros, request counts, denied counts, and top models/keys over a window such as `24h`, `7d`, or `30d`)
- **RBAC permissions in `pkg/authz`:**
  - `gateway.policies:read` / `gateway.policies:manage` (management-class: root and admin; `:manage` refused for API keys, so a compromised agent key can never relax its own guardrails)
  - `gateway.budgets:read` / `gateway.budgets:manage` (management-class; `:manage` refused for API keys)
  - `gateway.events:read` (root, admin, and delegable to custom roles / audit keys)
- Register `GatewayService` on `jennah` gRPC (`:8080`), `jennah-proxy` grpc-gateway (`:8090`), and `pkg/authz` method registry (covered by `TestEveryServedServiceHasAGatewayHandler` and `TestEveryRoutedMethodIsClaimedOrExempt`).
- Add `jnh gateway` CLI subcommands (`status`, `policies list|set|delete`, `budgets list|set|delete`, `events`, and `usage`) with `-o json` / `table` output.

### D9. Web Console `/` ("LLM proxy") Page

- Replace the static `"Coming soon"` card in `app/src/app/page.tsx` with a server component loading `GetGatewayStatus`, `GetGatewayUsage`, `ListGatewayPolicies`, `ListGatewayBudgets`, and the first page of `ListGatewayEvents` (gated cleanly by the caller's `caps` from `lib/perms.ts`).
- **When `gateway.enabled` is false** (for example, on a deployment running without `agentgateway`): render an informative setup card explaining how to enable `gateway:` and `agentgateway` with a link to self-hosting docs, rather than showing an error banner or empty broken tables.
- **When `gateway.enabled` is true:** render `LlmProxy.tsx` with four clear sections/tabs:
  1. **Overview & Traffic:** 24h/7d/30d KPI strip (total requests, blocked requests, total tokens, estimated USD spend), top models breakdown, and filterable recent events table with "Load more" pagination.
  2. **Policies:** ordered rule table (showing operator-enforced static guardrails as read-only badges above editable enterprise rules), create/edit/toggle/delete rule form (effect, priority, roles, API keys, model globs, MCP tool globs, path globs, require approval, and capture dataset + opt-in body capture toggle).
  3. **Budgets:** enterprise and per-API-key daily/monthly budget cards showing live progress bars against `max_tokens` and `max_usd_micros`, plus create/edit/delete controls.
  4. **Connect:** copy-pasteable `agentgateway` base URL, `curl` example, and OpenAI/Anthropic SDK `baseURL` snippet using a Jennah API key.
- Add Next.js BFF routes under `app/src/app/api/gateway/{policies,budgets,events,usage}/route.ts` with corresponding unit and structural tests.

## Risks / Trade-offs

- **Concurrent budget overshoot at cap boundary:** Because token counts arrive asynchronously via OTLP after upstream completion, concurrent requests admitted just before the cap can exceed the budget by the size of those in-flight responses. Acceptable for soft/governance budgets; documented in the API and UI.
- **OTLP span attribute drift across `agentgateway` releases:** `agentgateway` follows OpenTelemetry `gen_ai.*` semantic conventions, which evolve across versions. Mitigation: parse both current (`gen_ai.usage.input_tokens`) and legacy (`gen_ai.usage.prompt_tokens`) attribute keys, pin `agentgateway` version in Compose, and cover real `agentgateway` v1.8.1 span payloads with unit fixtures and a live Compose smoke test.
- **High-volume event write load on PostgreSQL:** Writing one row per proxied LLM call is well within PostgreSQL capacity for typical VPC workloads (hundreds of req/s), and OTLP batches arrive already grouped; we insert spans in batched `pgx.Batch` writes and keep `ext_authz` denial logging off the critical path via a bounded async channel so database slowness never stalls `ext_authz` beyond policy lookup.
- **PII in `captureDataset`:** Without a concrete detector in `pkg/redact`, enabling `captureBodies: true` stores raw prompt/response text in the enterprise's own Dataset. Mitigation: `captureBodies` defaults to `false`, the Console displays an explicit warning when toggling it on, and every write passes through `redact.Scrubber` so plugging in a detector requires zero call-site changes.
