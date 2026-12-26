# Tasks

## 1. Verify Live `agentgateway` v1.8.1 Span Attributes

- [x] 1.1 Capture real OTLP spans from `cr.agentgateway.dev/agentgateway:v1.8.1` across Anthropic Messages, Amazon Bedrock Claude, and Vertex AI Claude prompt-caching calls, confirming exact cache-write attribute names, whether `gen_ai.usage.input_tokens` includes cache-read and cache-write tokens, and whether 5-minute vs. 1-hour TTL counts are exported separately; record findings in `design.md`.

## 2. Additive API and Storage Schema

- [x] 2.1 Add optional, additive cache-write fields in `alphauslabs/jennah-api` on `GatewayPriceRates` (including long-context reuse), `GatewayEvent`, and usage summaries, regenerate SDKs (`github.com/alphauslabs/jennah-sdk-go`), and verify protobuf lint/compatibility checks pass.
- [x] 2.2 Bump `github.com/alphauslabs/jennah-sdk-go` in `go.mod` / `go.sum` and verify `go build ./...` compiles cleanly.
- [x] 2.3 Add strictly additive `ALTER TABLE ... ADD COLUMN IF NOT EXISTS` statements for `CacheWriteInputMicros` / `LongCacheWriteInputMicros` on `GatewayPrices` (`gateway_prices`) and `CacheWriteTokens` on `GatewayEvents` (`gateway_events`), `GatewayBudgetUsage` (`gateway_budget_usage`), and `GatewayUsageDaily` (`gateway_usage_daily`) in `pkg/gatewaystore/ddl.go` and `pkg/gatewaystore/postgres/ddl.go`, update `pkg/gatewaystore/inventory.go`, and verify `ddlguard_test.go` and schema inventory tests pass.
- [x] 2.4 Thread `CacheWriteInputMicrosPer1M`, `LongCacheWriteInputMicrosPer1M`, and `CacheWriteTokens` through `pkg/gatewaystore/backend.go`, `pkg/gatewaystore/prices.go`, `pkg/gatewaystore/store.go` (treating Spanner NULL as `0`), and `pkg/gatewaystore/postgres/`; extend `pkg/gatewaystore/conformance/` and verify both PostgreSQL and Cloud Spanner emulator conformance suites pass.

## 3. Pricing, OTLP Ingestion, and Catalog Sync

- [x] 3.1 Add `CacheWriteInputMicrosPer1M` to `ModelPrice` and `LongContextPrice` in `pkg/gateway/pricing.go` and `pkg/gateway/pricesource.go`, update `computeCost` with normalized subtraction plus separate-reporting fallback and zero-rate fallback to input rate, and verify unit tests in `pkg/gateway/pricing_test.go` and `pkg/gateway/pricesource_test.go` pass.
- [x] 3.2 Update `OTLPReceiver.parseSpan` and pricing calls in `pkg/gateway/otlp.go` to extract the verified cache-write attribute keys into `gatewaystore.Event.CacheWriteTokens`, and verify new unit tests in `pkg/gateway/otlp_test.go` cover present, absent, and separately reported token counts.
- [x] 3.3 Update `internal/pricesync/` (`sync.go`, `catalog.go`, `diff.go`) to parse `cache_write_mtok` (including long-context tiers) from `pydantic/genai-prices` `data.json`, emit additive `cache_write_input_micros_per_1m` into `pkg/gateway/pricing_defaults.json` under `schema_version: 1`, update curated Claude entries in `pkg/gateway/pricing_defaults.go`, and verify `go test ./internal/pricesync/... ./pkg/gateway/...` passes.

## 4. Services, CLI, Web Console, and Docs

- [x] 4.1 Wire cache-write rates and token counts in `jennah/services/gatewayprices.go` and `jennah/services/gateway.go`, including validation rejecting negative or `> 1000000000` micro-USD rates, and verify `go test ./jennah/services/...` passes.
- [x] 4.2 Add `--cache-write-input-usd` and `--long-cache-write-input-usd` flags to `jnh gateway prices set` in `jnh/subcmds/gatewayprices.go` (documenting the 5-minute TTL default in help text), update `jnh/subcmds/gatewayprices_test.go`, and verify `go test ./jnh/...` passes.
- [x] 4.3 Surface cache-write rates in `app/src/components/ModelPrices.tsx` (and matching tests), and verify `cd app && npm test && npx next typegen && npx tsc --noEmit && npm run build` passes.
- [x] 4.4 Update `docs/docs/gateway.md` to document cache-write pricing, the 5-minute vs. 1-hour TTL caveat, and remove the temporary limitation note; verify `make docs` succeeds cleanly.

## 5. Integration Checks

- [x] 5.1 Run `make`, `CGO_ENABLED=0 go test -count=1 ./...`, PostgreSQL conformance (`./scripts/postgres-test.sh`), and Cloud Spanner emulator conformance (`./scripts/spanner-emulator.sh`), confirming all pass with zero regressions.
- [x] 5.2 Confirm rolling-upgrade readiness: `jennah migrate` applies cleanly against an existing schema created before this change, and `N-1` rows read back with `cache_write_tokens = 0` and zero cache-write rate fallback.

## Workflow follow-up

- Run `openspec validate "add-gateway-cache-write-pricing" --strict` before opening the implementation PR.
- Archive the change after implementation, review, and `jennah migrate` rollout requirements are satisfied.
