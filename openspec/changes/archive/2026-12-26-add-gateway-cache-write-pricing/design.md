# Design

## Context

See `proposal.md` for motivation and scope. Today:
- `ModelPrice` and `LongContextPrice` (`pkg/gateway/pricing.go`) store only input, output, and cached-read micro-USD rates.
- `OTLPReceiver.parseSpan` (`pkg/gateway/otlp.go`) reads `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`, and `gen_ai.usage.cache_read.input_tokens` only.
- `internal/pricesync/sync.go` reads `input_mtok`, `output_mtok`, and `cache_read_mtok` from `pydantic/genai-prices` `prices/data.json` into `pkg/gateway/pricing_defaults.json` (`schema_version: 1`).
- `pkg/gatewaystore/ddl.go` (Cloud Spanner) and `pkg/gatewaystore/postgres/ddl.go` (PostgreSQL 16+ / YugabyteDB) store rates on `GatewayPrices` (`gateway_prices`) and token counts on `GatewayEvents`, `GatewayBudgetUsage`, and `GatewayUsageDaily` (snake_case equivalents on PostgreSQL).
- Releases roll out via GCE surge replacement, so `N-1` and `N` binaries overlap on shared databases and wire payloads.

## Goals / Non-Goals

**Goals:**
- Capture and price prompt cache-write tokens accurately across Anthropic, Amazon Bedrock, and Vertex AI Claude traffic routed through `agentgateway`.
- Keep all DDL, JSON catalog, and protobuf additions strictly additive and `N / N-1` safe.
- Preserve backward compatibility when cache-write rates or span attributes are absent (zero means fall back to standard input rate).

**Non-Goals:**
- Distinguishing Anthropic 5-minute (1.25x) vs. 1-hour (2.0x) cache-write TTLs unless `agentgateway` exports separate TTL-specific token attributes.
- Backfilling or recalculating historical `GatewayEvents`, `GatewayBudgetUsage`, or `GatewayUsageDaily` rows.
- Changing how `gen_ai.usage.input_tokens` is counted toward token-only budgets (`TotalTokens` semantics stay unchanged once verified against live `agentgateway` v1.8.1 spans).

## Decisions

### 1. Verify live `agentgateway` v1.8.1 span attributes before coding the parser
- **Rationale:** OpenTelemetry GenAI conventions specify that `gen_ai.usage.input_tokens` includes both `cache_read` and `cache_creation` tokens, and public `agentgateway` docs describe that normalization. However, exact emitted attribute names can vary slightly across provider adapters (Anthropic direct, Bedrock Converse/Invoke, and Vertex Claude). Capturing real spans from `cr.agentgateway.dev/agentgateway:v1.8.1` first guarantees the parser keys and `uncached` subtraction match reality.
- **Alternative considered:** Hardcoding keys solely from docs. Rejected because getting the inclusion vs. exclusion semantics wrong would either double-charge or zero-charge cache-write tokens.
- **Verified v1.8.1 source findings (`agentgateway/agentgateway@v1.8.1`):**
  - `crates/agentgateway/src/telemetry/log.rs` (lines 2114 to 2135 and test `llm_span_uses_cache_inclusive_input_tokens` at line 4155), `crates/llm/src/lib.rs`, `crates/llm/src/conversion/bedrock.rs`, and `crates/llm/src/conversion/messages.rs` confirm:
    - `gen_ai.usage.input_tokens` is normalized to include both cache-read and cache-write tokens across Anthropic, Bedrock, and Vertex Claude (`input_tokens + cached_input_tokens + cache_creation_input_tokens`).
    - `gen_ai.usage.cache_read.input_tokens` carries cache-read tokens.
    - `gen_ai.usage.cache_creation.input_tokens` carries total cache-write tokens.
    - `v1.8.1` does not export separate 5-minute vs. 1-hour cache-write token-count attributes on OTLP spans, so defaulting to the standard 5-minute `cache_write_mtok` rate is appropriate.

### 2. Zero-value fallback for `CacheWriteInputMicrosPer1M`
- **Rationale:** Existing enterprise prices, `gateway.modelPricing` overrides, and models without cache-write pricing have `CacheWriteInputMicrosPer1M = 0`. Treating `0` as "use the effective input rate" matches the existing `CachedInputMicrosPer1M = 0` contract in `pkg/gateway/pricing.go` and prevents accidental `$0` cache-write charges.
- **Alternative considered:** Requiring explicit cache-write rates on all prices. Rejected because it breaks existing configs and forces non-caching providers (OpenAI, Gemini) to carry redundant rates.

### 3. Cost formula handling both normalized and separate token reporting
- **Formula (normalized, `uncached >= 0`):**
  - `uncached = inputTokens - cachedTokens - cacheWriteTokens`
  - `cost = (uncached*in + cachedTokens*cacheRead + cacheWriteTokens*cacheWrite + outputTokens*out) / 1_000_000`
- **Fallback (separately reported, `uncached < 0`):**
  - Treat `inputTokens` as `uncached` and `totalInput = inputTokens + cachedTokens + cacheWriteTokens` for long-context threshold checks.
- **Rationale:** Matches the existing `computeCost` defensive fallback for `cachedTokens` while keeping integer micro-USD arithmetic deterministic.

### 4. Default to standard 5-minute `cache_write_mtok` rate
- **Rationale:** `pydantic/genai-prices` publishes `cache_write_mtok` at the standard 5-minute write rate (1.25x input for Anthropic). Until `agentgateway` exports separate 5-minute and 1-hour cache-creation attributes, using `cache_write_mtok` eliminates the bulk of Claude Code under-costing without inventing TTL heuristics.
- **Limitation:** Workloads using explicit 1-hour ephemeral cache TTLs will still be under-costed at 1.25x instead of 2.0x; operators can override via enterprise prices if all traffic uses 1-hour TTL.

### 5. Strictly additive DDL (`N / N-1` rolling-upgrade safe)
- **Cloud Spanner (`pkg/gatewaystore/ddl.go`):**
  - `ALTER TABLE GatewayPrices ADD COLUMN IF NOT EXISTS CacheWriteInputMicros INT64` (nullable for Spanner online DDL; read as `0` when NULL)
  - `ALTER TABLE GatewayPrices ADD COLUMN IF NOT EXISTS LongCacheWriteInputMicros INT64`
  - `ALTER TABLE GatewayEvents ADD COLUMN IF NOT EXISTS CacheWriteTokens INT64`
  - `ALTER TABLE GatewayBudgetUsage ADD COLUMN IF NOT EXISTS CacheWriteTokens INT64`
  - `ALTER TABLE GatewayUsageDaily ADD COLUMN IF NOT EXISTS CacheWriteTokens INT64`
- **PostgreSQL 16+ / YugabyteDB (`pkg/gatewaystore/postgres/ddl.go`):**
  - Matching `ALTER TABLE ... ADD COLUMN IF NOT EXISTS ... BIGINT NOT NULL DEFAULT 0` statements on `gateway_prices`, `gateway_events`, `gateway_budget_usage`, and `gateway_usage_daily`.
- **Rationale:** Passes `ddlguard_test.go`, allows `N-1` nodes to keep reading/writing existing columns while `N` nodes adopt the new columns, and keeps `pkg/gatewaystore/inventory.go` aligned with live schema checks.
- **Alternative considered:** Creating new tables. Rejected as unnecessary complexity and extra join overhead on the hot path.

### 6. Retain `schema_version: 1` in `pricing_defaults.json`
- **Rationale:** Adding optional `cache_write_input_micros_per_1m` (`omitempty`) is backward compatible with existing readers and `internal/pricesync` tests.

## Risks / Trade-offs

- **Provider reports 1-hour cache TTL without distinguishing attribute** -> Mitigation: document the 5-minute default clearly in `docs/docs/gateway.md` and `jnh gateway prices set --help`, and revisit if `agentgateway` adds TTL-split attributes.
- **Spanner nullable columns on existing rows** -> Mitigation: scan with `spanner.NullInt64` and treat NULL as `0` across all read paths, covered by conformance tests.
- **Cross-repo sequencing (`jennah-api` -> `jennah-sdk-go` -> `jennah`)** -> Mitigation: land additive protobuf fields in `alphauslabs/jennah-api` first, regenerate `jennah-sdk-go`, bump `go.mod` in `jennah`, then wire services, CLI, and Web Console.
- **`RecordEvent` / `RecordBudgetUsage` from `N-1` nodes during rollout** -> Mitigation: new columns default to `0` on write from `N-1` nodes and are read as `0` by `N` nodes.

## Migration Plan

1. Verify live `agentgateway` v1.8.1 span attributes on Anthropic, Bedrock, and Vertex Claude routes.
2. Add additive protobuf fields in `alphauslabs/jennah-api` and tag/publish regenerated SDKs.
3. Implement additive DDL, `gatewaystore` backend + conformance tests, pricing calculation, OTLP parsing, `pricesync`, services, `jnh`, and `app/` changes in `alphauslabs/jennah`.
4. Run `jennah migrate` in each environment before rolling out the new server binary (`N`).
5. Rollback safety: if rolled back to `N-1`, all added columns remain ignored and harmless.
