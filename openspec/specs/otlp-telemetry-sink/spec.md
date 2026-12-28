# otlp-telemetry-sink Specification

## Purpose

Defines how Jennah accepts Anthropic (Claude Platform server-side traces, Claude Code logs, metrics, and traces) and generic GenAI OpenTelemetry telemetry directly over OTLP/gRPC and OTLP/HTTP, attributes items to the authenticated enterprise, isolates passive telemetry from inline budgets and telemetry-gap detection, and optionally writes scrubbed content and metrics into enterprise Datasets.

## Requirements

### Requirement: Multi-signal OTLP/gRPC and OTLP/HTTP endpoints are served
Jennah SHALL register OTLP `TraceService`, `LogsService`, and `MetricsService` on its gateway OTLP/gRPC listener and optionally serve `POST /v1/traces`, `POST /v1/logs`, and `POST /v1/metrics` on `gateway.otlpHTTPAddr`. `jennah-proxy` SHALL mount those paths unconditionally without browser CORS, forwarding to `-otlp-endpoint` or returning HTTP `501` when unset. OTLP/HTTP endpoints SHALL accept protobuf and JSON with `gzip`, bounded by `gateway.otlpSink.maxRequestBytes` (default 8 MiB).

#### Scenario: OTLP/HTTP protobuf and gzip traces are accepted
- **WHEN** an OTLP exporter sends a gzip-compressed `application/x-protobuf` `ExportTraceServiceRequest` to `POST /v1/traces` with a valid credential
- **THEN** Jennah decompresses the payload within the configured size bound, ingests the spans, and returns HTTP `200` with an `ExportTraceServiceResponse`

#### Scenario: OTLP/HTTP JSON logs are accepted
- **WHEN** an OTLP exporter sends an `application/json` `ExportLogsServiceRequest` to `POST /v1/logs` with a valid credential
- **THEN** Jennah decodes and ingests the log records and returns HTTP `200` with an `ExportLogsServiceResponse`

#### Scenario: Unconfigured proxy answers 501 instead of 404
- **WHEN** `jennah-proxy` runs without `-otlp-endpoint` and a client sends `POST /v1/traces`, `POST /v1/logs`, or `POST /v1/metrics`
- **THEN** `jennah-proxy` returns HTTP `501 Not Implemented` with a message indicating that OTLP ingestion is not configured

#### Scenario: Oversized decompressed payload is refused
- **WHEN** a client sends a request to `POST /v1/traces` whose raw or gzip-decompressed body exceeds `gateway.otlpSink.maxRequestBytes`
- **THEN** Jennah stops reading at the limit and responds with HTTP `413 Payload Too Large` without ingesting any data

#### Scenario: Unsupported media type is refused
- **WHEN** a client sends a request to `POST /v1/metrics` with `Content-Type: text/plain`
- **THEN** Jennah responds with HTTP `415 Unsupported Media Type`

#### Scenario: Browser CORS headers are omitted on OTLP/HTTP routes
- **WHEN** a client sends a request or `OPTIONS` preflight with an `Origin` header to `/v1/traces`, `/v1/logs`, or `/v1/metrics` on `jennah-proxy`
- **THEN** `jennah-proxy` does not emit `Access-Control-Allow-Origin` headers

### Requirement: Passive OTLP telemetry derives enterprise attribution from the credential and enforces isolation
When an OTLP span, log record, or metric omits an org attribute and uses a `jennah_gw_` token, Jennah SHALL attribute it to the token's enterprise as passive telemetry and stamp `gateway_token_id` from the token. Mismatched explicit org attributes SHALL be rejected via `PartialSuccess` with nothing written to the other enterprise. Under `gateway.sharedSecret` or unauthenticated local dev, missing org attributes SHALL fall back to `gateway.otlpSink.defaultEnterpriseID` when set, or be skipped.

#### Scenario: Claude Platform trace without org header attributes to token enterprise
- **WHEN** Claude Platform exports a trace carrying no `x-jennah-org-id` attribute and authenticates with `Authorization: Bearer jennah_gw_...` for `ent-a`
- **THEN** Jennah attributes the trace to `ent-a`, stamps `gateway_token_id` from that token, and classifies it as passive telemetry

#### Scenario: Explicit mismatched org attribute is rejected
- **WHEN** a client authenticates with a `jennah_gw_` token for `ent-a` and exports a log record or metric carrying `x-jennah-org-id: ent-b`
- **THEN** Jennah rejects that item, increments `PartialSuccess.RejectedLogRecords` or `PartialSuccess.RejectedDataPoints`, and writes nothing to `ent-b`

#### Scenario: Self-hosted shared secret uses defaultEnterpriseID fallback
- **WHEN** a self-hosted server configures `gateway.sharedSecret` and `gateway.otlpSink.defaultEnterpriseID: "ent-local"` and receives a Claude Code log export without an org attribute
- **THEN** Jennah attributes the log event to `"ent-local"` with an empty `gateway_token_id`

### Requirement: Claude Platform and generic GenAI traces are ingested cleanly
Jennah SHALL parse Claude Platform spans (`anthropic.messages.create`, `anthropic.model_request`, `anthropic.tool_use`, and `anthropic.session.turn`) and generic `gen_ai.*` spans into `GatewayEvents` and `GatewayUsageDaily` with deterministic pricing, cache-read and cache-write token accounting, `auth_type` provenance (`otlp_anthropic`, `otlp_claude_code`, or `otlp`), and `(enterprise_id, trace_id, span_id)` deduplication. Health-check spans named `anthropic.test` SHALL return `200 OK` without persisting rows.

#### Scenario: Claude Platform Messages API span records tokens and provenance
- **WHEN** Claude Platform exports an `anthropic.model_request` span with `gen_ai.request.model`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`, `gen_ai.usage.cache_read.input_tokens`, and `gen_ai.usage.cache_creation.input_tokens`
- **THEN** Jennah stores a `GatewayEvents` row with `auth_type = "otlp_anthropic"`, computes `usd_micros` using the configured price hierarchy, and updates `GatewayUsageDaily`

#### Scenario: Claude Console health check succeeds without polluting audit tables
- **WHEN** Claude Console sends a test trace containing only a span named `anthropic.test`
- **THEN** Jennah responds with HTTP `200` and zero rejected spans, and writes no row to `GatewayEvents` or `GatewayUsageDaily`

#### Scenario: Duplicate trace retry is ignored
- **WHEN** an exporter retries a Claude Platform or generic `gen_ai.*` span with the same `(trace_id, span_id)` for the same enterprise
- **THEN** exactly one `GatewayEvents` row exists and `GatewayUsageDaily` increments once

### Requirement: Claude Code OTel logs and events are ingested with deterministic deduplication and pricing
Jennah SHALL ingest Claude Code events (`claude_code.api_request`, `claude_code.api_error`, `claude_code.api_refusal`, and tool events) into `GatewayEvents` and `GatewayUsageDaily` with `auth_type = "otlp_claude_code"`, deterministic pricing (ignoring client `cost_usd`), and deterministic `(trace_id, span_id)` deduplication keys. `claude_code.user_prompt` and lifecycle events SHALL go only to opt-in Dataset capture and optional S3 export without inflating LLM request counts.

#### Scenario: Claude Code api_request retry is deduplicated
- **WHEN** Claude Code exports the same `claude_code.api_request` log event twice with identical `request_id`
- **THEN** Jennah derives the same `(trace_id, span_id)` pair, persists one `GatewayEvents` row, and increments `GatewayUsageDaily` once

#### Scenario: Client cost_usd does not override unpriced status
- **WHEN** Claude Code exports a `claude_code.api_request` event for an unknown model carrying `cost_usd: 1.25`
- **THEN** Jennah records `usd_micros = 0` and `pricing_status = "unpriced"` rather than marking the event as priced from the client attribute

#### Scenario: User prompt event does not inflate LLM request counts
- **WHEN** Claude Code exports a `claude_code.user_prompt` event with `OTEL_LOG_USER_PROMPTS=1`
- **THEN** Jennah writes no `GatewayEvents` or `GatewayUsageDaily` row for it, and writes it only to opt-in Dataset capture (scrubbed) when capture is enabled

### Requirement: OTLP metrics are accepted without double-counting and optionally captured to a Dataset
Jennah SHALL accept `MetricsService` and `POST /v1/metrics` exports with HTTP `200` / gRPC `OK` and SHALL NOT increment `GatewayBudgetUsage` or `GatewayUsageDaily` for `claude_code.token.usage` or `claude_code.cost.usage`. When a capture dataset with a ready metrics table (`gateway.otlpSink.metricsTable`, default `otel_metrics`) is configured, Jennah SHALL persist metric data points idempotently into that enterprise's Dataset.

#### Scenario: Claude Code token and cost metrics do not double-count usage
- **WHEN** Claude Code exports `claude_code.token.usage` and `claude_code.cost.usage` data points to `POST /v1/metrics`
- **THEN** Jennah responds with HTTP `200` and does not modify `GatewayBudgetUsage` or `GatewayUsageDaily`

#### Scenario: Productivity metrics persist to opt-in Dataset table
- **WHEN** a capture dataset with a ready `otel_metrics` table is configured for `ent-a` and Claude Code exports `claude_code.lines_of_code.count`
- **THEN** Jennah writes an idempotent metric row into `ent-a`'s `<capture_dataset>.otel_metrics` table

#### Scenario: Unconfigured metrics dataset still returns 200 OK
- **WHEN** no capture dataset is configured and Claude Code exports metrics to `POST /v1/metrics`
- **THEN** Jennah responds with HTTP `200` and zero errors without writing to any Dataset

### Requirement: Opt-in content and dataset capture scrubs payloads and respects precedence
For passive OTLP telemetry, Jennah SHALL resolve `capture_dataset` and `capture_bodies` in order from item or resource attributes, request headers or gRPC metadata, and `gateway.otlpSink` defaults. Bodies SHALL be omitted unless `capture_bodies` is explicitly `true` with a non-empty `capture_dataset`. Captured text SHALL pass through `redact.Scrubber`, writes SHALL stay scoped to the attributed enterprise, and missing datasets or write errors SHALL not fail ingestion.

#### Scenario: Capture headers enable scrubbed body capture into enterprise Dataset
- **WHEN** an exporter sends a Claude Platform full-content span with headers `x-jennah-capture-dataset: llm-traces` and `x-jennah-capture-bodies: true`
- **THEN** Jennah scrubs prompt and response text through `redact.Scrubber` and commits the row to the authenticated enterprise's `llm-traces.gateway_traces` table

#### Scenario: Missing capture dataset does not fail OTLP ingestion
- **WHEN** an exporter specifies `x-jennah-capture-dataset: missing-ds` and exports a valid span
- **THEN** Jennah logs a warning, skips the dataset write, persists the `GatewayEvents` row, and responds with HTTP `200`

### Requirement: Passive OTLP telemetry is isolated from inline budgets and gap tracking and respects metered plan controls
Passive OTLP events SHALL NOT increment `GatewayBudgetUsage` or emit high-water broadcasts unless `gateway.otlpSink.countTowardBudgets` is `true`, and SHALL NOT increment `TelemetryGapTracker`. On metered deployments, passive OTLP ingestion SHALL refuse traffic after the 14-day gateway plan grace (`PermissionDenied` / HTTP `403`) and pause new `GatewayEvents` writes while returning `200 OK` when audit storage is paused. Self-hosted deployments SHALL NOT consult plans or monthly caps.

#### Scenario: Passive OTLP span does not increment inline budgets by default
- **WHEN** `gateway.otlpSink.countTowardBudgets` is unset or `false` and a passive Claude Platform span is ingested for `ent-a`
- **THEN** `GatewayEvents` and `GatewayUsageDaily` record the span while `GatewayBudgetUsage` remains unchanged

#### Scenario: Passive OTLP span does not silence telemetry-gap detection
- **WHEN** an `agentgateway` token for `ent-a` allows LLM calls without exporting `agentgateway` spans while a passive Claude Platform sink exports spans for `ent-a`
- **THEN** `TelemetryGapTracker` still counts zero ingested `agentgateway` spans for that token

#### Scenario: Metered deployment pauses passive audit storage past monthly allowance
- **WHEN** a metered deployment's event meter reports audit storage paused for `ent-a` and a passive Claude Platform span arrives
- **THEN** Jennah responds with HTTP `200`, skips inserting a `GatewayEvents` row, and leaves `GatewayBudgetUsage` unchanged when `countTowardBudgets` is `false`

#### Scenario: Metered deployment refuses passive OTLP after plan grace expires
- **WHEN** a metered deployment receives a passive OTLP export for an enterprise whose gateway plan grace ended more than 14 days ago
- **THEN** Jennah rejects the export with gRPC `PermissionDenied` (HTTP `403`)

#### Scenario: Self-hosted deployment never checks plans for passive OTLP
- **WHEN** a self-hosted deployment receives a passive OTLP export
- **THEN** no commercial plan or monthly event allowance is consulted

### Requirement: Ingest-only OTLP sink tokens are least-privilege and do not overwrite agentgateway version
`OTLPReceiver` SHALL accept both `kind = "gateway"` and `kind = "otlp"` tokens, and SHALL skip updating `last_seen_version` when the authenticated token has `kind = "otlp"`. On metered deployments, active `kind = "otlp"` tokens SHALL be limited separately from inline gateway tokens (Trial 5, Pro 5, Scale 15, Team 50, and Enterprise 200) and reported on `GetGatewayStatus` via `max_otlp_tokens` and `active_otlp_tokens`.

#### Scenario: OTLP-only token exports telemetry without setting last_seen_version
- **WHEN** an exporter carrying `service.version = "2.1.0"` authenticates with a `kind = "otlp"` token
- **THEN** `OTLPReceiver` ingests the telemetry and leaves `last_seen_version` unchanged
