# Spec Delta

## MODIFIED Requirements

### Requirement: Enterprise prices are looked up before server prices
Jennah SHALL look up a model's price in the enterprise's own prices, then `gateway.modelPricing`, then extension catalog `Overrides`, then the built-in table, then extension catalog `Fallbacks`, and use the first match. Within the enterprise's prices, an exact name SHALL win, then the same name without a release date, then the pattern with the most literal characters. The `model_unpriced` refusal and cost recording SHALL use the same lookup.

#### Scenario: Negotiated rate replaces a list price
- **WHEN** an enterprise sets its own price for `gpt-6.2-sol` and a span reports usage of that model
- **THEN** the event's `usd_micros` is computed from the enterprise's price

#### Scenario: Enterprise price makes a new model usable under a USD budget
- **WHEN** an enterprise with a USD budget sets a price for a model that no server price matches
- **THEN** `ext_authz` stops refusing that model with `model_unpriced` within the policy cache lifetime on every node

#### Scenario: Exact name wins over a pattern
- **WHEN** an enterprise has prices for `gemini-*` and `gemini-4-neon`
- **THEN** usage of `gemini-4-neon` takes the second price

#### Scenario: Provider answers with a dated model name
- **WHEN** an enterprise sets a price for `gpt-5.5` and a span reports usage of `gpt-5.5-2026-04-23`
- **THEN** usage takes the enterprise's price and not the list price

#### Scenario: Prices do not cross enterprises
- **WHEN** enterprise `ent-a` sets a price for `my-model` and enterprise `ent-b` does not
- **THEN** usage of `my-model` in `ent-b` is `unpriced`

#### Scenario: Prices cannot be read
- **WHEN** the enterprise's prices cannot be loaded while recording a span
- **THEN** the span is rejected like any other storage failure, and no cost is recorded from a server price

#### Scenario: Extension override precedes built-in defaults but yields to operator and enterprise prices
- **WHEN** an extension catalog provides an entry in `Overrides` for a model also present in the built-in table
- **THEN** the extension override applies when neither the enterprise nor `gateway.modelPricing` prices the model
- **AND** `gateway.modelPricing` and enterprise prices still take precedence over the extension override

#### Scenario: Extension fallback prices only models absent from built-in defaults
- **WHEN** an extension catalog provides an entry in `Fallbacks` for a model already in the built-in table and another entry for a model absent from the built-in table
- **THEN** the built-in price continues to apply for the model already in the built-in table
- **AND** the extension fallback applies for the absent model

### Requirement: Admins can see which price a model gets
The platform SHALL return, for a model name and the caller's enterprise, the matching pattern, its rates, and whether it came from the enterprise, the server configuration, or the built-in table, or that no price matches. `ResolveGatewayPrice` SHALL read the same live pricing table used by `ext_authz` and OTLP ingestion, reporting extension-supplied prices with source `GATEWAY_PRICE_SOURCE_SERVER` and reflecting live catalog version updates without restarting.

#### Scenario: Model with a built-in price
- **WHEN** an admin checks `claude-opus-5-5` and neither the enterprise nor the server configuration prices it
- **THEN** the response has the built-in rates and names the built-in table as the source

#### Scenario: Model with no price
- **WHEN** an admin checks a model that nothing matches
- **THEN** the response says the model has no price

#### Scenario: Model priced by an extension catalog
- **WHEN** an extension catalog supplies an override or fallback matching a model and the enterprise has no own price for it
- **THEN** `ResolveGatewayPrice` returns that price with source `GATEWAY_PRICE_SOURCE_SERVER`
- **AND** after the extension catalog advances its version, `ResolveGatewayPrice` returns the updated rates without restarting the server

## ADDED Requirements

### Requirement: Built-in default model pricing is embedded from a vendor-neutral catalog
Jennah SHALL load `DefaultModelPricing` at process startup with zero runtime network I/O from `curatedModelPricing` ahead of an embedded `pricing_defaults.json` catalog. Every entry SHALL use deterministic `int64` micro-USD rates per 1,000,000 tokens in `[0, 1000000000]`, unique non-empty patterns containing a letter or digit, and exact or date/version-suffixed patterns rather than family-wide globs.

#### Scenario: Startup loads embedded defaults offline
- **WHEN** Jennah starts in an environment with no outbound internet access
- **THEN** `DefaultModelPricing` contains both `curatedModelPricing` and all entries from the embedded `pricing_defaults.json` catalog

#### Scenario: Curated override precedes embedded catalog entry
- **WHEN** both `curatedModelPricing` and `pricing_defaults.json` match the same model name
- **THEN** lookup selects the `curatedModelPricing` entry

#### Scenario: Unpriced newer model version still fails closed
- **WHEN** a request names a newer model version absent from both `curatedModelPricing` and `pricing_defaults.json` under a USD budget
- **THEN** lookup returns no match rather than falling back to a family-wide glob

### Requirement: Default pricing sync tool normalizes and validates upstream genai-prices data
The pricing sync tool SHALL ingest `pydantic/genai-prices` `prices/data.json` (from a local file or URL) for an explicit vendor-neutral provider allowlist, select the active price entry for the target date while ignoring time-of-day off-peak discounts, translate only exact and safe date/version-suffixed matchers, map cache reads and single-threshold long-context tiers, retain missing prior models, validate invariants, and emit a Markdown diff summary flagging `>= 2x` price changes.

#### Scenario: Tiered long-context model maps to LongContextPrice
- **WHEN** an upstream model defines a base rate and one higher tier starting at a positive input token threshold
- **THEN** the generated catalog entry records the base rates and populates `Long` with that threshold and tier rates

#### Scenario: Historical start_date selects the active rate and ignores off-peak discounts
- **WHEN** an upstream model provides conditional price entries with `start_date` values and a time-of-day discount window (`start_time` and `end_time`)
- **THEN** the sync tool selects the latest entry with `start_date <= asOfDate` and skips time-of-day discount entries

#### Scenario: Removed upstream model is retained from previous catalog
- **WHEN** a model pattern present in `--prev` is absent from the newly fetched upstream data
- **THEN** the sync tool keeps the previous entry marked as retained and lists it in the Markdown diff summary

#### Scenario: Anomalous price change is flagged in summary
- **WHEN** a model's input or output rate increases or decreases by a factor of `2x` or more compared to `--prev`
- **THEN** the sync tool reports the change under the anomaly section of the Markdown diff summary

### Requirement: Extensions can supply and live-reload server-level gateway price catalogs
`extension.Registry` SHALL expose `SetGatewayPriceCatalog` and `GatewayPriceCatalog` using `GatewayPriceCatalog.Snapshot() GatewayPriceSnapshot` (`Version`, `Overrides`, and `Fallbacks` of `GatewayPriceEntry`). `PriceSource` SHALL cache the compiled `PricingTable` by snapshot `Version`, validate entries on version change while skipping invalid entries with a warning, swap the compiled table atomically, and invalidate cached per-enterprise wrappers.

#### Scenario: Static extension fallback prices an additional model
- **WHEN** an extension registers a `GatewayPriceCatalog` returning a constant version with a valid entry in `Fallbacks` for a model absent from built-in defaults
- **THEN** `ext_authz` admits the model under a USD budget and OTLP ingestion prices spans using that fallback entry

#### Scenario: Live version bump updates enforcement, ingestion, and resolution without restart
- **WHEN** a registered `GatewayPriceCatalog` returns a new `Version` with updated rates or added patterns
- **THEN** `ext_authz`, OTLP ingestion, and `ResolveGatewayPrice` observe the new table on the next lookup without restarting the server

#### Scenario: Malformed extension entry is skipped without corrupting valid entries
- **WHEN** a catalog snapshot contains an entry with pattern `*`, a negative rate, or a rate exceeding `1000000000` micro-USD per 1M tokens alongside valid entries
- **THEN** `PriceSource` logs a warning, skips only the invalid entry, and continues serving all valid entries
