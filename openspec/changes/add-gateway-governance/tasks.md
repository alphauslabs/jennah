# Tasks: Tier 2 Gateway Governance and LLM Proxy Console

## 1. Canonical API and SDKs (`jennah-api` and SDKs)

- [x] 1.1 Add `jennah/gateway/v1/gateway.proto` in `jennah-api` defining `GatewayService` (`GetGatewayStatus`, `ListGatewayPolicies`, `UpsertGatewayPolicy`, `DeleteGatewayPolicy`, `ListGatewayBudgets`, `UpsertGatewayBudget`, `DeleteGatewayBudget`, `ListGatewayEvents`, and `GetGatewayUsage`) with `google.api.http` REST bindings (design D8)
- [x] 1.2 Regenerate and release minor versions of `jennah-sdk-go`, `jennah-sdk-ts`, and `jennah-sdk-py`, and bump `go.mod` and `app/package.json` in `alphauslabs/jennah`

## 2. Dual-Storage `pkg/gatewaystore` (PostgreSQL + Cloud Spanner)

- [x] 2.1 Create `pkg/gatewaystore/backend.go` defining `Backend`, domain types (`Policy`, `Budget`, `BudgetUsage`, `Event`, `UsageSummary`, `EventFilter`, and `EventPage`), keyset cursor encoding, and typed sentinel errors (`ErrPolicyNotFound`, `ErrBudgetNotFound`, `ErrBudgetConflict`, and `ErrInvalidRule`) (design D1)
- [x] 2.2 Implement PostgreSQL backend in `pkg/gatewaystore/postgres/` (`ddl.go`, `store.go`, `policies.go`, `budgets.go`, `events.go`), including atomic `INSERT ... ON CONFLICT DO UPDATE` usage increments, `(enterprise_id, trace_id, span_id)` deduplication, and `SweepExpiredEvents`
- [x] 2.3 Add `pkg/gatewaystore/postgres/tenancy_guard_test.go` (`TestEveryPostgresStatementClampsEnterprise`) enforcing static SQL literals and `enterprise_id` clamping on every query
- [x] 2.4 Implement Cloud Spanner backend in `pkg/gatewaystore/` (`ddl.go`, `store.go`) with native row TTL on `GatewayEvents`
- [x] 2.5 Write shared conformance suite in `pkg/gatewaystore/conformance/` and wire both PostgreSQL (`store_test.go`) and Spanner emulator (`emulator_test.go`) test runners
- [x] 2.6 Wire `GatewayStore` into `pkg/storage`, `pkg/storage/postgres`, `pkg/storage/spanner`, `jennah/app/data.go`, `jennah migrate`, and `runTTLSweeper`

## 3. Dynamic `ext_authz` Policies and Budget Gate (`pkg/gateway`)

- [x] 3.1 Extend `jennah/app/config.go` (`GatewayConfig`) with `operatorEnforced` on static policy entries, `otlpAddr`, `eventRetentionDays`, `modelPricing`, and optional `auditS3`; add validation tests in `jennah/app/gateway_config_test.go`
- [x] 3.2 Upgrade `pkg/gateway/extauthz.go` with per-enterprise bounded LRU policy/budget cache (`5s` default TTL + `InvalidateEnterprise(entID)`), evaluation order (operator-enforced static -> enterprise DB -> fallback static -> default effect), and fail-closed `503` on store error (design D2)
- [x] 3.3 Add fail-closed daily/monthly token and USD budget checks in `Server.Check` returning HTTP `429` (`budget_exceeded`) for exhausted enterprise or API-key caps (design D3)
- [x] 3.4 Record denied `ext_authz` decisions asynchronously into `gateway_events` via a bounded non-blocking worker queue so database stalls cannot block `Check`
- [x] 3.5 Expand `pkg/gateway/extauthz_test.go` covering precedence, cache invalidation, store-error fail-closed, enterprise and API-key budget exhaustion, and async denial logging

## 4. OTLP/gRPC Ingestion, Pricing, `captureDataset`, and Optional S3 Sink

- [x] 4.1 Add `pkg/gateway/pricing.go` with integer micro-USD default pricing table (Bedrock Claude/Nova/Titan, Anthropic, and OpenAI), `config.yaml` override merging, `"unpriced"` handling for unknown models, and unit tests (design D5)
- [x] 4.2 Add `pkg/gateway/otlp.go` implementing `opentelemetry.proto.collector.trace.v1.TraceServiceServer` (`Export`), authenticating `x-jennah-gateway-secret`, parsing `agentgateway` `gen_ai.*` + `x-jennah-*` attributes, deduplicating retries, persisting `gateway_events`, and incrementing `gateway_budget_usage` (design D4)
- [x] 4.3 Add `pkg/gateway/capture.go` implementing opt-in `captureDataset` writes into `<dataset>.gateway_traces` scoped strictly to the same enterprise, defaulting `captureBodies` to `false`, and passing every captured text field through `pkg/redact.Scrubber` (design D6)
- [x] 4.4 Add `pkg/gateway/s3sink.go` implementing optional gzipped JSONL batching to S3 via ambient AWS SDK v2 credentials (`gateway.auditS3`), disabled by default (design D7)
- [x] 4.5 Register `TraceServiceServer` in `jennah/subcmds/run.go` (on `extAuthzAddr` or `otlpAddr`) and add unit tests with captured real `agentgateway` v1.8.1 OTLP span fixtures

## 5. RBAC, `GatewayService`, `jennah-proxy`, and `jnh gateway` CLI

- [x] 5.1 Add `gateway.policies:{read,manage}`, `gateway.budgets:{read,manage}`, and `gateway.events:read` to `pkg/authz` catalog, built-in role bundles, and method registry, marking `:manage` permissions management-class (refused for API keys) (design D8)
- [x] 5.2 Implement `jennah/services/gateway.go` (`GatewayService`), wire cache invalidation into `pkg/gateway.Server`, register in `jennah/subcmds/run.go` (`ServiceDescs`) and `jennah-proxy/main.go`, and update wire-coverage and gateway-route guards
- [x] 5.3 Add `jnh/subcmds/gateway.go` (`jnh gateway status`, `policies list|set|delete`, `budgets list|set|delete`, `events`, and `usage`) with unit tests and `TestNoCommandShadowsASharedFlag` verification

## 6. Web Console `/` ("LLM proxy") UI (`app/`)

- [x] 6.1 Update `app/src/lib/perms.ts`, `app/src/lib/backend.ts`, and add `app/src/lib/gateway.ts` (formatting USD micros, token counts, outcome badges, and budget progress helpers) with unit tests
- [x] 6.2 Add BFF routes `app/src/app/api/gateway/{policies,budgets,events,usage}/route.ts` with structural/unit tests
- [x] 6.3 Replace the `"Coming soon"` placeholder in `app/src/app/page.tsx` with `LlmProxy.tsx` (Overview & Traffic with 24h/7d/30d KPIs and "Load more", Policies editor with read-only operator guardrail badges and body-capture disclosure, Budgets progress & editor, Connect tab, and clean unconfigured setup card when `gateway.enabled` is false) (design D9)
- [x] 6.4 Verify `cd app && npm test && npx next typegen && npx tsc --noEmit && npm run build`

## 7. Local Docker Compose Wiring, Live Verification, and Docs

- [x] 7.1 Update `deploy/postgres/agentgateway.example.yaml` with `frontendPolicies.tracing` (OTLP/gRPC to `jennah:8085`) and `config.tracing.fields.add` mapping `ext_authz` dynamic metadata (`org_id`, `actor_id`, `key_id`, `policy_id`, `capture_dataset`)
- [x] 7.2 Update `deploy/postgres/config.example.yaml` (commented `auditS3` and `modelPricing` examples validated by `TestRepoConfigYAML_CommentedBlocksUseKnownFields`), `deploy/postgres/README.md`, and `docs/docs/self-hosting.md`
- [x] 7.3 Run `goimports`, `make`, full Go tests (PostgreSQL + Spanner emulator), `mkdocs build --strict`, and live `make dev-up` end-to-end verification (create a policy and budget in Console `/`, send governed LLM and MCP requests through `agentgateway:3000`, verify OTLP events, USD spend, budget `429`, and `captureDataset` rows in PostgreSQL)
