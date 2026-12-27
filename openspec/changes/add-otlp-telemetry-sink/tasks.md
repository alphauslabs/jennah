# Tasks

## 1. API and SDK (`alphauslabs/jennah-api`)

- [ ] 1.1 Add `string otlp_http_endpoint = 15;` to `GetGatewayStatusResponse` in `alphauslabs/jennah-api/jennah/gateway/v1/gateway.proto`, run `buf breaking` and code generation, and verify generated Go, Python, and TypeScript artifacts compile cleanly.
- [ ] 1.2 Tag and release the updated `jennah-sdk-go` module, bump `go.mod` in `alphauslabs/jennah`, and verify `go build ./...` passes.

## 2. Gateway Auth and Configuration

- [ ] 2.1 Extend `GatewayAuthenticator.Authenticate` in `pkg/gateway/auth.go` to accept `Authorization: Bearer <token>` with `x-jennah-gateway-secret` taking precedence when both are present, and verify unit tests in `pkg/gateway/auth_test.go` cover Bearer tokens, shared-secret precedence, and invalid/missing credentials.
- [ ] 2.2 Add additive `otlpHTTPAddr`, `publicOTLPHTTPURL`, and `otlpSink` (`defaultEnterpriseID`, `countTowardBudgets`, `maxRequestBytes`, `captureDataset`, `captureBodies`, and `metricsTable`) fields and validation rules to `jennah/app/config.go` (fail startup when `publicOTLPHTTPURL` is set without `requireAuth` or `sharedSecret`, or when `captureBodies` is true without `captureDataset`), and verify unit tests in `jennah/app/gateway_config_test.go` pass.

## 3. TraceService Enhancements (`pkg/gateway/otlp.go`)

- [ ] 3.1 Implement token-derived `EnterpriseID` fallback, passive vs. active `agentgateway` classification, `defaultEnterpriseID` fallback for shared-secret/local setups, and strict mismatched-org rejection via `PartialSuccess`, and verify unit tests in `pkg/gateway/otlp_test.go` cover each attribution path.
- [ ] 3.2 Add `anthropic.test` health-check no-op handling, Claude Platform (`anthropic.*`) and generic `gen_ai.*` span attribute parsing (`auth_type` values `otlp_anthropic`, `otlp_claude_code`, and `otlp`, actor, tool, cache-read, and cache-write tokens), and capture-setting precedence (attributes, metadata headers, and operator defaults) scrubbed through `redact.Scrubber`, and verify fixture-based unit tests pass.
- [ ] 3.3 Isolate passive OTLP spans from `GatewayBudgetUsage`, high-water usage broadcasts, and `TelemetryGapTracker` unless `countTowardBudgets` is explicitly enabled, and wire optional `EnforcePlan` (14-day grace refusal with `PermissionDenied`) and `EventMeter` audit-storage pause checks; verify unit tests cover both self-hosted (unmetered) and metered modes.

## 4. LogsService Ingestion (`pkg/gateway/otlp_logs.go`)

- [ ] 4.1 Implement `collogspb.LogsServiceServer` on `OTLPReceiver` for `claude_code.api_request`, `claude_code.api_error`, `claude_code.api_refusal`, and tool execution events with `auth_type = "otlp_claude_code"`, deterministic `(trace_id, span_id)` deduplication keys, deterministic `PriceSource` pricing (never trusting client `cost_usd` to mark unknown models priced), and opt-in `claude_code.user_prompt` and lifecycle event routing to Dataset capture and `S3AuditSink` without inflating `GatewayEvents` or `GatewayUsageDaily`.
- [ ] 4.2 Add unit tests in `pkg/gateway/otlp_logs_test.go` covering retries, deduplication, unpriced models with `cost_usd`, user-prompt exclusion from request counts, cross-tenant rejection, and metered plan/pause behavior; verify `go test ./pkg/gateway/...` passes.

## 5. MetricsService and Metrics Dataset Capture

- [ ] 5.1 Extend `pkg/gateway/capture.go` with `DatasetCapturer.CaptureMetric` writing idempotent rows into `<capture_dataset>.<metricsTable>` (default `otel_metrics`) using the cached schema catalog (`ListTablesCached`, `dsstore.NewCatalog`, and `Confirm` on miss), strictly scoped to the attributed enterprise, and verify unit tests cover warm cache, cache miss, missing dataset, and cross-enterprise isolation.
- [ ] 5.2 Implement `colmetricspb.MetricsServiceServer` on `OTLPReceiver` in `pkg/gateway/otlp_metrics.go` returning `OK` cleanly, skipping `GatewayBudgetUsage` and `GatewayUsageDaily` updates for `claude_code.token.usage` and `claude_code.cost.usage`, and forwarding metrics (including productivity metrics) to `CaptureMetric` when configured; verify unit tests in `pkg/gateway/otlp_metrics_test.go` pass.

## 6. Shared OTLP/HTTP Handler and Server Wiring

- [ ] 6.1 Implement `pkg/gateway/otlphttp.go` with the `OTLPExporter` interface and HTTP handler serving `POST /v1/traces`, `POST /v1/logs`, and `POST /v1/metrics` (`application/x-protobuf` and `application/json`, bounded `gzip` decompression up to `maxRequestBytes`, `413` on overflow, `415` on unsupported media type, and gRPC-to-HTTP status mapping), and verify unit tests in `pkg/gateway/otlphttp_test.go` cover every encoding, limit, and error status.
- [ ] 6.2 Register `LogsService` and `MetricsService` (and their gRPC health statuses) in `runExtAuthzGrpc` and `runOTLPGrpc` in `jennah/subcmds/run.go`, start an optional direct HTTP listener when `gateway.otlpHTTPAddr` is set, wire `EnforcePlan`, `Plans`, `EventMeter`, and `OTLPSink` into `OTLPConfig`, and verify server wiring tests pass.
- [ ] 6.3 Populate `OtlpHttpEndpoint` in `GetGatewayStatus` (`jennah/services/gateway.go`) from `gateway.publicOTLPHTTPURL`, and verify `jennah/services/gateway_test.go` covers populated and empty values.

## 7. `jennah-proxy` OTLP/HTTP Forwarding

- [ ] 7.1 Add `-otlp-endpoint` flag in `jennah-proxy/main.go`, implement `jennah-proxy/otlphttp.go` using `pkg/gateway.OTLPHTTPHandler` over gRPC (`501 Not Implemented` when `-otlp-endpoint` is unset), forward only the allowlisted auth and capture headers (`authorization`, `x-jennah-gateway-secret`, `x-jennah-capture-dataset`, and `x-jennah-capture-bodies`), and exempt `/v1/traces`, `/v1/logs`, and `/v1/metrics` from browser CORS in `jennah-proxy/cors.go`.
- [ ] 7.2 Add tests in `jennah-proxy/otlphttp_test.go` covering `501` when unconfigured, header allowlist forwarding, CORS omission, and protobuf/JSON/gzip forwarding to a stub gRPC OTLP server; verify `go test ./jennah-proxy/...` passes.

## 8. Deployment Templates, Console, CLI, and Docs

- [ ] 8.1 Update `deploy/postgres/config.example.yaml` and `deploy/postgres/README.md` with commented `otlpHTTPAddr`, `publicOTLPHTTPURL`, and `otlpSink` examples, and verify YAML parses cleanly.
- [ ] 8.2 Surface `otlpHttpEndpoint` in `jnh gateway status` and `app/` (`src/lib/gateway.ts` and `RemoteGateways.tsx` / `AgentGateway.tsx`), including Anthropic OTel sink setup snippets, and verify `go test ./jnh/...` and `npm test` in `app/` pass.
- [ ] 8.3 Document Claude Platform Console, Claude Code (`OTEL_EXPORTER_OTLP_*`), and generic GenAI OTel sink setup in `docs/docs/` (including `gateway_traces` and `otel_metrics` Dataset table schemas, dedicated token recommendation, and double-counting guidance when combined with `agentgateway`), and verify links and examples match the implemented flags and config keys.

## 9. Integration Verification

- [ ] 9.1 Format Go code with `goimports` (or `go fmt ./...` fallback), build all binaries with `make`, and verify zero warnings or errors.
- [ ] 9.2 Run `go test ./...`, PostgreSQL and Spanner gateway/conformance tests, and frontend tests (`npm test` in `app/`), and verify all suites pass.

## Workflow follow-up

- Downstream `alphauslabs/jennah-enterprise` rollout (separate repo, after OSS CI is green): bump `go.mod` and `app-overlay/OSS_REF`, pass `-otlp-endpoint 127.0.0.1:8085` to `jennah-proxy` in `startup-mig.sh`, set `gateway.publicOTLPHTTPURL: "https://jennah.alphaus.cloud"` in `config.yaml`, document Cloud OTLP sink setup in `docs-overlay/docs/agent-gateway-cloud.md`, and extend `openspec/specs/cloud-gateway/spec.md` with Cloud rate-limit and plan-grace scenarios.
- Archive `add-otlp-telemetry-sink` in `alphauslabs/jennah` after implementation and review are complete.
