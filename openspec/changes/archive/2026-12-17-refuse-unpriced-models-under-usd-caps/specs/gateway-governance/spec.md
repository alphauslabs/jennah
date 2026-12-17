## ADDED Requirements

### Requirement: Models without a price are refused under a USD budget
When an enabled budget with a USD cap covers the caller and the requested model has no price in the built-in table or `gateway.modelPricing`, `ext_authz` SHALL reject the request with HTTP `403` (`model_unpriced`), name the model and the budget, and record a denied audit event. Operators SHALL be able to turn this off with `gateway.unpricedModels: "allow"`. Token caps and requests without a model SHALL NOT trigger it.

#### Scenario: Unpriced model under a USD budget
- **WHEN** an enterprise has an enabled USD budget and a member requests a model that has no price
- **THEN** `ext_authz` rejects the request with HTTP `403` and error type `model_unpriced`

#### Scenario: Budget covers another key
- **WHEN** only API key `key-1` has a USD budget and `key-2` requests a model that has no price
- **THEN** the request is not refused for its missing price

#### Scenario: Operator allows unpriced models
- **WHEN** `gateway.unpricedModels` is `"allow"` and a caller with a USD budget requests a model that has no price
- **THEN** the request is allowed and its usage is recorded as `unpriced`

### Requirement: Cached and long-prompt tokens are charged at their own rates
Jennah SHALL treat cached input tokens as part of a span's input tokens and charge them once, at the model's cached rate, or at its input rate when no cached rate is known. A model with long-prompt rates SHALL use them for the whole request when its input is above the model's threshold.

#### Scenario: Cached tokens are charged once
- **WHEN** a span reports `1000` input tokens of which `900` were read from a cache
- **THEN** `100` tokens are charged at the input rate and `900` at the cached rate

#### Scenario: Long prompt
- **WHEN** a model has higher rates above `272000` input tokens and a span reports `272001`
- **THEN** all of the span's tokens are charged at the higher rates

## MODIFIED Requirements

### Requirement: Gateway cost attribution computes deterministic USD micros
For each ingested LLM span with token counts, Jennah SHALL compute `usd_micros` from its default pricing table merged with `gateway.modelPricing` overrides. Unknown models SHALL be recorded with `usd_micros = 0` and `pricing_status = "unpriced"` rather than fabricated spend, and non-LLM MCP calls SHALL record `pricing_status = "na"`.

#### Scenario: Priced model computes micro-USD spend
- **WHEN** an OTLP span reports `1000` input tokens and `500` output tokens for a model present in the pricing table
- **THEN** the stored event records the exact integer `usd_micros`, `pricing_status = "priced"`, and adds `usd_micros` to matching USD budget counters

#### Scenario: Unknown model is recorded without fabricated cost
- **WHEN** an OTLP span reports token usage for model `custom-internal-vllm-7b` that has no entry in the default or configured pricing table
- **THEN** the event is stored with `usd_micros = 0`, `pricing_status = "unpriced"`, and its full token counts applied to token budgets

#### Scenario: The response model has no price
- **WHEN** a span's response model has no price and its requested model does
- **THEN** the event is priced by the requested model with `pricing_status = "priced"`

#### Scenario: A new model does not take an older model's price
- **WHEN** a span reports a model released after the built-in table, such as a later version in a priced family
- **THEN** the event is stored as `unpriced` unless `gateway.modelPricing` matches it
