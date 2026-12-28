# Design

## Context

See `proposal.md` for motivation and scope. In the current codebase (`alphauslabs/jennah`):

- `pkg/gateway/otlp.go` implements only `coltracepb.TraceServiceServer` (`Export`), skips any span missing `x-jennah-org-id` / `jennah.org_id` / `org_id`, always passes `incrementBudgets = true` to `Store.RecordEvent`, and feeds every LLM span to `TelemetryGapTracker`.
- `pkg/gateway/auth.go` checks only the `x-jennah-gateway-secret` gRPC metadata key.
- `pkg/gateway/capture.go` writes opt-in trace rows into `<capture_dataset>.gateway_traces` through `dsstore.Backend` with the cached schema catalog (`ListTablesCached` + `dsstore.NewCatalog` + `Confirm` on miss) and `redact.Scrubber`.
- `pkg/gateway/s3sink.go` asynchronously batches gzipped JSONL audit events to S3.
- `jennah/subcmds/run.go` runs `OTLPReceiver` on `gateway.ExtAuthzAddr` (`:8085`) or a separate `gateway.OTLPAddr`, with `grpc.MaxRecvMsgSize(8 << 20)`.
- `jennah-proxy/main.go` serves HTTP/JSON (`:8090`, behind HTTPS `:443` in Jennah Cloud), mounts hand-written handlers (`/healthz`, `/auth/*`, `/billing/aws/register`, `/mcp`, and OAuth discovery) alongside `grpc-gateway`, and wraps routes in `withCORS` (`jennah-proxy/cors.go`).
- `go.opentelemetry.io/proto/otlp v1.12.0` is already in `go.mod`, so `collector/logs/v1`, `collector/metrics/v1`, `logs/v1`, and `metrics/v1` protobuf types are available with zero new module dependencies.

## Goals / Non-Goals

**Goals:**
- Reuse `OTLPReceiver`, `GatewayAuthenticator`, `PriceSource`, `DatasetCapturer`, `S3AuditSink`, and existing storage tables with zero DDL changes and full `N / N-1` rolling-upgrade compatibility.
- Share one OTLP/HTTP decoding, gzip decompression, size-limiting, and error-mapping implementation between `jennah` (direct self-hosted listener) and `jennah-proxy` (HTTPS port 443 forwarding).
- Keep inline `agentgateway` governance (`GatewayBudgetUsage` and `TelemetryGapTracker`) completely isolated from passive OTLP sink telemetry by default.
- Preserve strict per-enterprise isolation across both self-hosted and metered Cloud deployments.

**Non-Goals:**
- Agent Execution Memory routing (`MemoryService.AddStep`) for Claude Code or Managed Agents turns is deferred to a Phase 2 opt-in change with explicit workspace mapping rules.
- No general-purpose time-series database or metric query API in Jennah control-plane tables.
- No inline policy evaluation, approval holds, or budget denials on passive OTLP exports.
- No automatic downstream edits to `alphauslabs/jennah-enterprise` inside the OSS PR (Cloud overlay rollout steps are listed under Migration Plan).

## Decisions

### 1. Shared `OTLPHTTPHandler` over a 3-method `OTLPExporter` interface
Create `pkg/gateway/otlphttp.go` defining:
```go
type OTLPExporter interface {
    ExportTraces(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error)
    ExportLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error)
    ExportMetrics(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error)
}
```
- **Why:** Both `jennah`'s optional `gateway.otlpHTTPAddr` listener (in-process adapter calling `OTLPReceiver` methods directly) and `jennah-proxy` (gRPC client adapter dialing `-otlp-endpoint`) share identical parsing (`application/x-protobuf` via `proto.Unmarshal`, `application/json` via `protojson.UnmarshalOptions{DiscardUnknown: true}`), `Content-Encoding: gzip` decompression bounded by `io.LimitReader(gz, maxRequestBytes+1)` (default 8 MiB, matching gRPC `MaxRecvMsgSize`), response encoding mirroring the request content type, and gRPC-to-HTTP status mapping (`Unauthenticated` -> `401`, `PermissionDenied` -> `403`, `InvalidArgument` -> `400`, `ResourceExhausted` -> `429`, `Unavailable` -> `503`).
- **Alternative considered:** Adding `grpc-gateway` HTTP annotations for OTLP services. Rejected because OTLP/HTTP has strict protobuf/JSON/gzip content negotiation conventions that differ from `grpc-gateway`'s default JSON mapping, and `go.opentelemetry.io/proto/otlp` does not ship `google.api.http` annotations.

### 2. Header forwarding and CORS bypass on `jennah-proxy`
In `jennah-proxy`, mount `/v1/traces`, `/v1/logs`, and `/v1/metrics` unconditionally (matching the existing pattern for `/billing/aws/register` and `/mcp`). When `-otlp-endpoint` is unset, return HTTP `501 Not Implemented` with a plain error message. When set, forward only an explicit allowlist of headers into outgoing gRPC metadata:
- `authorization`
- `x-jennah-gateway-secret`
- `x-jennah-capture-dataset`
- `x-jennah-capture-bodies`

Exempt `/v1/traces`, `/v1/logs`, and `/v1/metrics` from browser CORS in `jennah-proxy/cors.go` alongside `/mcp`, because OTLP sinks are machine-to-machine endpoints and must not advertise browser cross-origin access.

### 3. Auth header precedence and zero-DDL provenance in `GatewayEvents`
Extend `GatewayAuthenticator.Authenticate` (`pkg/gateway/auth.go`) to read `x-jennah-gateway-secret` first, falling back to `authorization` when it starts with `"Bearer "` (case-insensitive scheme, trimmed token). Keeping `x-jennah-gateway-secret` ahead preserves exact compatibility with existing `agentgateway` deployments.

For each incoming span, log record, or metric data point:
1. Read explicit org attribute from `x-jennah-org-id`, `jennah.org_id`, or `org_id`.
2. **Active `agentgateway` path:** If an explicit org attribute is present and the item carries `agentgateway` provenance (for example, `x-jennah-org-id` or `x-jennah-auth-type` set by `ext_authz`), keep existing behavior (`incrementBudgets = true`, feed `TelemetryGapTracker`).
3. **Passive OTLP sink path:** If the org attribute is omitted, derive `EnterpriseID` from `gw.EnterpriseID` (or `gateway.otlpSink.defaultEnterpriseID` when `gw.EnterpriseID == ""`). If an explicit org attribute is present and disagrees with `gw.EnterpriseID`, reject the item via `PartialSuccess` and write nothing. Mark passive items with `incrementBudgets = cfg.OTLPSink.CountTowardBudgets` (default `false`), skip `TelemetryGapTracker`, and stamp `AuthType` within existing `STRING(32)`:
   - `"otlp_anthropic"` for Claude Platform spans (`anthropic.*`).
   - `"otlp_claude_code"` for Claude Code logs/events (`claude_code.*`) and spans.
   - `"otlp"` for generic GenAI spans and other passive OTLP items.

This requires zero DDL changes on either PostgreSQL or Cloud Spanner.

### 4. `LogsService` deterministic deduplication and pricing
Implement `collogspb.LogsServiceServer` in `pkg/gateway/otlp_logs.go`.
- Handle `claude_code.api_request`, `claude_code.api_error`, `claude_code.api_refusal`, and tool execution events as `GatewayEvents` + `GatewayUsageDaily` rows.
- Derive deterministic `TraceID` (32 lowercase hex chars) and `SpanID` (16 lowercase hex chars) using SHA-256 over:
  - `request_id` when present (namespaced with event name so distinct error/request records never collide), or
  - `(session.id, event.sequence, event.name, time_unix_nano)` otherwise.
  This reuses the existing unique indexes (`GatewayEventsByTraceSpan` on Spanner and `idx_gateway_events_trace_span` on PostgreSQL) to make OTLP log retries strictly idempotent with zero schema changes.
- Always compute `usd_micros` and `pricing_status` through `PriceSource` (never trust client-reported `cost_usd` to price an unknown model).
- Map `claude_code.api_error` and `claude_code.api_refusal` to `OutcomeError` / `OutcomeDeny` with error or refusal metadata in `Reason`.
- Route `claude_code.user_prompt` and other lifecycle events (session, hook, skill, plugin, and compaction events) only to opt-in Dataset capture (and `S3AuditSink` if configured), skipping `GatewayEvents` and `GatewayUsageDaily`.

### 5. `MetricsService` ingestion and `DatasetCapturer.CaptureMetric`
Implement `colmetricspb.MetricsServiceServer` in `pkg/gateway/otlp_metrics.go`.
- Always acknowledge valid authenticated exports with `200 OK` / gRPC `OK` so `OTEL_METRICS_EXPORTER=otlp` clients do not retry continuously or log export errors.
- Explicitly skip `GatewayBudgetUsage` and `GatewayUsageDaily` updates for `claude_code.token.usage` and `claude_code.cost.usage` to prevent double-counting alongside `claude_code.api_request` logs and `agentgateway` traces.
- Extend `pkg/gateway/capture.go` with `CaptureMetric(ctx, MetricRow)` writing into `<capture_dataset>.<metricsTable>` (default `otel_metrics`), reusing the cached schema catalog (`ListTablesCached` + `dsstore.NewCatalog` + `Confirm` on miss) and deterministic idempotency keys hashed from `(enterprise_id, metric_name, start_time, time, sorted_attributes)`.
- Suggested `otel_metrics` table columns (documented for operators creating the dataset): `metric_id`, `recorded_at`, `start_time`, `metric_name`, `metric_type`, `unit`, `value_double`, `value_int`, `session_id`, `user_email`, `model`, `attributes_json`.

### 6. `anthropic.test` health check and content capture precedence
- In `OTLPReceiver.Export` (traces), treat any span with `sp.GetName() == "anthropic.test"` as a valid no-op health check: return `200 OK` with zero rejected spans and write nothing to `GatewayEvents`, `GatewayUsageDaily`, `GatewayBudgetUsage`, or Datasets.
- Resolve capture settings in order:
  1. Item or resource attributes (`jennah.capture_dataset`, `jennah.capture_bodies`).
  2. Incoming gRPC metadata headers (`x-jennah-capture-dataset`, `x-jennah-capture-bodies`).
  3. Operator defaults (`gateway.otlpSink.captureDataset`, `gateway.otlpSink.captureBodies`).
- Require `capture_dataset != ""` whenever `capture_bodies == true` (validated at config load and enforced at ingest time). Pass all prompt, completion, and user-prompt strings through `redact.Scrubber` before `CommitData`. Missing datasets or write errors are logged and never fail OTLP ingestion.

### 7. Metered deployment hooks (`EnforcePlan` and `EventMeter`)
- Wire optional `EnforcePlan bool`, `Plans gateway.PlanLookup`, and `EventMeter extension.GatewayEventMeter` onto `OTLPConfig` (mirroring `gateway.Config` in `extauthz.go`).
- When `EnforcePlan` is true and the authenticated enterprise's gateway plan grace expired more than 14 days ago, reject the export with `codes.PermissionDenied` (mapped to HTTP `403`).
- When `EventMeter != nil && EventMeter.AuditPaused(ctx, enterpriseID)` is true:
  - Skip inserting `GatewayEvents` rows.
  - When `countTowardBudgets` is true (or for active `agentgateway` spans), continue calling `Store.RecordBudgetUsage`.
  - When `countTowardBudgets` is false (passive default), leave `GatewayBudgetUsage` untouched and still forward to optional `S3AuditSink` and opt-in `DatasetCapturer`.
- When `EnforcePlan` is false and `EventMeter` is nil (self-hosted default), no plan or monthly event cap is ever consulted.

### 8. Additive configuration and API discovery
Add to `jennah/app/config.go` (`GatewayConfig`):
```yaml
gateway:
  otlpHTTPAddr: ""            # Optional direct OTLP/HTTP listener on jennah (e.g., ":4318")
  publicOTLPHTTPURL: ""       # Public OTLP/HTTP base URL returned by GetGatewayStatus (requires requireAuth or sharedSecret)
  otlpSink:
    defaultEnterpriseID: ""   # Optional fallback for sharedSecret / unauthenticated local dev when org attr is absent
    countTowardBudgets: false # Keep passive OTLP isolated from inline GatewayBudgetUsage by default
    maxRequestBytes: 8388608  # Max raw or gzip-decompressed OTLP/HTTP body size (8 MiB)
    captureDataset: ""        # Optional operator default dataset name
    captureBodies: false      # Must pair with non-empty captureDataset
    metricsTable: "otel_metrics"
```
Add `string otlp_http_endpoint = 17;` to `GetGatewayStatusResponse` in `alphauslabs/jennah-api/jennah/gateway/v1/gateway.proto`.

## Risks / Trade-offs

- **Risk:** A customer reuses one `jennah_gw_` token for both inline `agentgateway` and a passive Claude Platform OTLP sink.
  -> Mitigation: Passive classification keys off the absence of `agentgateway` headers/attributes (`x-jennah-org-id` / `x-jennah-auth-type`), and docs strongly recommend minting a dedicated `jennah_gw_` token per sink so events and usage can be filtered cleanly by `gateway_token_id`.
- **Risk:** A team routes Claude Code through `agentgateway` AND enables Claude Code OTel export to Jennah at the same time, seeing entries from both in `GatewayEvents` and `GatewayUsageDaily`.
  -> Mitigation: `GatewayBudgetUsage` is never double-counted by default (`countTowardBudgets: false`). Docs clearly explain when to use inline `agentgateway` vs. passive OTel export and how to filter by `auth_type` or `gateway_token_id`.
- **Risk:** Decompression bomb on a public OTLP/HTTP endpoint.
  -> Mitigation: Wrap `gzip.NewReader` with `io.LimitReader(gz, maxRequestBytes+1)` and reject immediately with HTTP `413` if more than `maxRequestBytes` bytes are produced.
- **Risk:** Anthropic evolves Claude Platform or Claude Code OTel attribute names during beta.
  -> Mitigation: Use ordered alias lists (matching existing `firstString` / `firstInt64` helpers in `pkg/gateway/otlp.go`) and fixture-based unit tests covering current documented attributes.

## Migration Plan

1. **API & SDK (`alphauslabs/jennah-api`):** Add `string otlp_http_endpoint = 15;` to `GetGatewayStatusResponse`, verify `buf breaking` passes, tag and release `jennah-sdk-go`.
2. **OSS implementation (`alphauslabs/jennah`):** Bump `jennah-sdk-go`, implement the changes across `pkg/gateway`, `jennah`, `jennah-proxy`, `jnh`, `app`, `deploy/postgres`, and `docs/docs`. Zero DDL migrations required.
3. **Downstream Cloud rollout (`alphauslabs/jennah-enterprise`):**
   - Bump `go.mod` (`github.com/alphauslabs/jennah`) and `app-overlay/OSS_REF` once OSS CI is green.
   - Pass `-otlp-endpoint 127.0.0.1:8085` to `jennah-proxy` in `startup-mig.sh`.
   - Set `gateway.publicOTLPHTTPURL: "https://jennah.alphaus.cloud"` in `config.yaml`.
   - Document Cloud OTLP sink setup (including load-balancer rate limits and plan grace behavior) in `docs-overlay/docs/agent-gateway-cloud.md` and `openspec/specs/cloud-gateway/spec.md`.
- **Rollback:** Safe at any step; removing `-otlp-endpoint` returns `501 Not Implemented` on OTLP/HTTP routes without affecting gRPC, console, MCP, or existing `agentgateway` traffic. No schema rollback is needed.
