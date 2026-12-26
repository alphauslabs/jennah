# Proposal

## Why

`ModelPrice` (`pkg/gateway/pricing.go`) and `OTLPReceiver.parseSpan` (`pkg/gateway/otlp.go`) currently track and price only input, output, and cache-read tokens. Anthropic and Amazon Bedrock charge a premium for prompt cache writes (1.25x input for 5-minute TTL and 2.0x input for 1-hour TTL), so heavy Claude Code and prompt-caching workloads are under-costed today and USD spend caps see less spend than providers actually bill.

## What Changes

- **Verify live `agentgateway` v1.8.1 span attributes** for Anthropic, Amazon Bedrock, and Vertex AI Claude routes before implementing parser changes, confirming whether `gen_ai.usage.input_tokens` includes cache-creation tokens and which attribute names carry cache-write counts (and whether TTL-specific counts are emitted).
- **Ingest cache-write token counts in OTLP telemetry** (`pkg/gateway/otlp.go`): parse `gen_ai.usage.cache_creation.input_tokens` (with fallback keys such as `gen_ai.usage.cache_write.input_tokens`) into `gatewaystore.Event.CacheWriteTokens`.
- **Add cache-write rates to pricing calculation and catalog sync**:
  - Add `CacheWriteInputMicrosPer1M` to `ModelPrice` and `LongContextPrice` (`pkg/gateway/pricing.go`), defaulting to the model's input rate when zero so existing prices remain backward compatible.
  - Update `computeCost` so normalized `inputTokens` subtracts both `cachedTokens` and `cacheWriteTokens`, with a safe fallback when a sender reports cache tokens separately.
  - Update `internal/pricesync/sync.go` to read `cache_write_mtok` (including tiered long-context rates) from `pydantic/genai-prices` `data.json`, write additive `cache_write_input_micros_per_1m` fields in `pkg/gateway/pricing_defaults.json` while keeping `schema_version: 1`, and update curated Claude entries in `pkg/gateway/pricing_defaults.go`.
- **Add strictly additive storage schema and dual-storage conformance coverage**:
  - Add `CacheWriteInputMicros` / `LongCacheWriteInputMicros` on `GatewayPrices` (`gateway_prices`) and `CacheWriteTokens` on `GatewayEvents` (`gateway_events`), `GatewayBudgetUsage` (`gateway_budget_usage`), and `GatewayUsageDaily` (`gateway_usage_daily`) using `ALTER TABLE ... ADD COLUMN IF NOT EXISTS`.
  - Keep all DDL changes additive with zero defaults for `N / N-1` rolling-upgrade compatibility (`ddlguard_test.go` compliant).
- **Expose cache-write rates and token counts across API, SDK, CLI, and Web Console**:
  - Add optional/additive protobuf fields in `alphauslabs/jennah-api` on `GatewayPriceRates`, `GatewayEvent`, and usage summaries.
  - Wire conversions in `jennah/services/gatewayprices.go` and `jennah/services/gateway.go`, add `--cache-write-input-usd` and `--long-cache-write-input-usd` to `jnh gateway prices set`, and surface cache-write rates in `app/`.
- **Document the 5-minute vs. 1-hour TTL limitation**: default to the standard 5-minute `cache_write_mtok` rate unless spans expose TTL-specific cache-write token counts.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-governance`: Extend deterministic gateway cost attribution, enterprise model price terms, OTLP telemetry ingestion, and usage reporting to capture and price prompt cache-write tokens separately from uncached input and cache-read tokens.

## Impact

- **External repos:**
  - `alphauslabs/jennah-api` (additive protobuf fields and regenerated SDKs, including `github.com/alphauslabs/jennah-sdk-go`).
  - Downstream `jennah-enterprise` rollout runs `jennah migrate` before cutting a release tag (no breaking DDL or wire changes).
- **Affected packages and files in `alphauslabs/jennah`:**
  - `pkg/gateway/otlp.go`, `pkg/gateway/pricing.go`, `pkg/gateway/pricesource.go`, `pkg/gateway/pricing_defaults.go`, `pkg/gateway/pricing_defaults.json`, and their unit tests.
  - `internal/pricesync/sync.go`, `internal/pricesync/catalog.go`, `internal/pricesync/diff.go`, and tests.
  - `pkg/gatewaystore/ddl.go`, `pkg/gatewaystore/postgres/ddl.go`, `pkg/gatewaystore/backend.go`, `pkg/gatewaystore/prices.go`, `pkg/gatewaystore/store.go`, `pkg/gatewaystore/inventory.go`, `pkg/gatewaystore/postgres/`, and `pkg/gatewaystore/conformance/`.
  - `jennah/services/gatewayprices.go`, `jennah/services/gateway.go`, and tests.
  - `jnh/subcmds/gatewayprices.go` and tests.
  - `app/` model prices components and tests.
  - `docs/docs/gateway.md` (remove the cache-write limitation note once implemented).
- **Rolling-upgrade compatibility:** All DDL, JSON catalog, and protobuf additions are additive and `N / N-1` safe. Historical events are not recalculated.
