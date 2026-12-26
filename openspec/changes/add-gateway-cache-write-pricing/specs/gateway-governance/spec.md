# Spec Delta

## ADDED Requirements

### Requirement: Cache-write token counts are ingested from OTLP telemetry
Jennah SHALL parse prompt cache-write token counts from incoming OTLP LLM spans (including `gen_ai.usage.cache_creation.input_tokens` and `gen_ai.usage.cache_write.input_tokens`) and persist them on gateway audit events, budget usage rollups, and persistent daily usage rollups alongside existing input, output, and cache-read counts.

#### Scenario: Anthropic cache-creation span records cache-write tokens
- **WHEN** `agentgateway` exports an OTLP span carrying `gen_ai.usage.input_tokens = 1000`, `gen_ai.usage.cache_read.input_tokens = 200`, and `gen_ai.usage.cache_creation.input_tokens = 500`
- **THEN** the persisted event, budget usage rollup, and daily usage rollup record `cache_write_tokens = 500` alongside `input_tokens = 1000` and `cached_tokens = 200`

#### Scenario: Span without cache-write attribute defaults to zero
- **WHEN** an OTLP span omits cache-write token attributes
- **THEN** Jennah persists `cache_write_tokens = 0` without failing ingestion or changing existing cost calculation

### Requirement: Default pricing sync captures upstream cache-write rates
The pricing sync tool SHALL read `cache_write_mtok` (including single-threshold long-context tiers) from `pydantic/genai-prices` `prices/data.json` and emit additive `cache_write_input_micros_per_1m` fields in `pricing_defaults.json` while keeping `schema_version: 1`. Missing or omitted cache-write rates SHALL leave the field zero or omitted.

#### Scenario: Upstream model with cache-write rate syncs additively
- **WHEN** an upstream model defines `input_mtok = 3.0`, `output_mtok = 15.0`, `cache_read_mtok = 0.3`, and `cache_write_mtok = 3.75`
- **THEN** the generated catalog record stores `cache_write_input_micros_per_1m = 3750000` alongside the existing rates under `schema_version: 1`

#### Scenario: Upstream model without cache-write rate remains valid
- **WHEN** an upstream model omits `cache_write_mtok`
- **THEN** the sync tool omits or zeroes `cache_write_input_micros_per_1m` and validation succeeds

## MODIFIED Requirements

### Requirement: Cached and long-prompt tokens are charged at their own rates
Jennah SHALL treat cache-read and cache-write input tokens as part of a span's normalized input tokens and charge each bucket once at its own rate, falling back to the input rate when a cache-read or cache-write rate is zero. If cache tokens exceed reported input tokens, Jennah SHALL treat input tokens as uncached. A model with long-prompt rates SHALL apply them to all buckets when total input exceeds its threshold.

#### Scenario: Cached tokens are charged once
- **WHEN** a span reports `1000` input tokens of which `900` were read from a cache and `0` were written to a cache
- **THEN** `100` tokens are charged at the input rate and `900` at the cache-read rate

#### Scenario: Cache-read and cache-write tokens are charged separately
- **WHEN** a span reports `1000` input tokens with `200` cache-read tokens and `500` cache-write tokens for a model priced at `$3` input, `$0.30` cache-read, and `$3.75` cache-write per 1M tokens
- **THEN** `300` tokens are charged at `$3`, `200` at `$0.30`, and `500` at `$3.75` per 1M tokens

#### Scenario: Missing cache-write rate falls back to input rate
- **WHEN** a model has a zero cache-write rate and a span reports `1000` input tokens with `400` cache-write tokens
- **THEN** those `400` cache-write tokens are charged at the model's input rate

#### Scenario: Separately reported cache tokens exceed input tokens
- **WHEN** a span reports `300` input tokens, `200` cache-read tokens, and `500` cache-write tokens
- **THEN** Jennah charges `300` tokens at the input rate, `200` at the cache-read rate, and `500` at the cache-write rate, and compares `1000` total input tokens against any long-context threshold

#### Scenario: Long prompt
- **WHEN** a model has higher rates above `272000` input tokens and a span reports `272001`
- **THEN** all of the span's token buckets (uncached input, cache-read, cache-write, and output) are charged at the long-context rates

### Requirement: Admins manage enterprise prices
The platform SHALL let callers list prices with `gateway.budgets:read`, and set or delete them with `gateway.budgets:manage`, which API keys never hold. Setting a price SHALL require `GatewayGovernance`. It SHALL require input and output rates, accept optional cache-read and cache-write rates (and long-context equivalents), accept zero, reject negative rates or rates above `1000000000` micro-USD per 1M tokens, reject patterns without a letter or digit, and enforce `500` prices per enterprise.

#### Scenario: Missing output rate
- **WHEN** an admin sets a price with an input rate and no output rate
- **THEN** the call fails with `InvalidArgument` and stores nothing

#### Scenario: Admin sets enterprise cache-write rate
- **WHEN** a signed-in admin sets a model price with `--cache-write-input-usd 3.75` (and optional `--long-cache-write-input-usd`)
- **THEN** the store persists both rates and subsequent spans and price-resolution calls reflect them

#### Scenario: Negative cache-write rate is rejected
- **WHEN** an admin sets a price with a negative cache-write rate
- **THEN** the call fails with `InvalidArgument` and stores nothing

#### Scenario: API key cannot change prices
- **WHEN** a caller with a `jennah_sk_` API key sets or deletes a price
- **THEN** the call fails with `PermissionDenied`

#### Scenario: A pattern that matches everything
- **WHEN** an admin sets a price for `*`
- **THEN** the call fails with `InvalidArgument`, because it would replace every built-in price
