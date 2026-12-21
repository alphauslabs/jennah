# Proposal

## Why

OSS Jennah's built-in gateway default pricing in `pkg/gateway/pricing_defaults.go` is hand-maintained for roughly 40 models. Because USD budgets fail closed on unpriced models (`model_unpriced`), newly released models and broader multi-cloud catalogs are rejected until someone edits Go code and cuts a release. At the same time, downstream distributions (such as `jennah-enterprise`) need a clean way to layer or live-reload server-level model prices (for example, from an enterprise-managed cloud price feed) without introducing any vendor-specific or downstream dependency into OSS Jennah.

## What Changes

- Split OSS built-in default pricing into an embedded vendor-neutral JSON catalog (`pkg/gateway/pricing_defaults.json`, loaded via `//go:embed`) and a small `curatedModelPricing` slice in `pkg/gateway/pricing_defaults.go` for curated overrides, regional markup rules, and scheduled price transitions.
- Add a standalone Go sync library and CLI (`internal/pricesync` and `tools/syncprices/main.go`, excluding `/tools/` from `Makefile` `BINS` discovery) that ingests `pydantic/genai-prices` (`prices/data.json`) for an explicit vendor-neutral multi-cloud provider allowlist (`openai`, `anthropic`, `google`, `aws`, and `azure`), converts rates to deterministic `int64` micro-USD per 1M tokens (including `cache_read_mtok` and single-threshold long-context tiers), retains previously priced models when upstream drops them, validates bounds and pattern invariants, and writes a Markdown diff summary flagging `>= 2x` price jumps or drops.
- Add a scheduled GitHub Actions workflow (`.github/workflows/sync-gateway-prices.yml`, weekly cron plus `workflow_dispatch`) that runs `tools/syncprices`, executes package tests, and opens or updates a reviewable pull request when `pkg/gateway/pricing_defaults.json` changes.
- Add a generic, vendor-neutral `GatewayPriceCatalog` extension seam in `pkg/extension/hooks.go` (and `extension.Registry` in `pkg/extension/extension.go`) carrying `GatewayPriceEntry`, `GatewayPriceSnapshot` (`Version`, `Overrides`, and `Fallbacks`), and `GatewayPriceCatalog` (`Snapshot() GatewayPriceSnapshot`).
- Wire `GatewayPriceCatalog` into `pkg/gateway/pricing.go` (`NewPricingTableWithFallbacks`) and `pkg/gateway/pricesource.go` (version-checked validation, atomic table swap, and cache invalidation on version change), pass `appdata.Extensions.GatewayPriceCatalog()` in `jennah/subcmds/run.go`, and update `ResolveGatewayPrice` in `jennah/services/gatewayprices.go` to read the live `PricingTable` from `appdata.GatewayServer.Prices().Table()` so management RPCs match `ext_authz` and OTLP ingestion.

## Capabilities

### New Capabilities

None. All gateway pricing requirements already live under `gateway-governance`.

### Modified Capabilities

- `gateway-governance`: Extend the server price lookup order with optional extension catalog `Overrides` and `Fallbacks`, update `ResolveGatewayPrice` to read the live `PricingTable` and report extension-supplied prices as `GATEWAY_PRICE_SOURCE_SERVER`, add requirements for the embedded vendor-neutral default pricing catalog, add requirements for the `genai-prices` sync tool and its validation invariants, and add requirements for extension-supplied live-reloaded server-level price catalogs.

## Impact

- Affected code: `pkg/extension/extension.go`, `pkg/extension/hooks.go`, `pkg/extension/extension_test.go`, `pkg/gateway/pricing.go`, `pkg/gateway/pricing_defaults.go`, `pkg/gateway/pricing_defaults.json`, `pkg/gateway/pricing_test.go`, `pkg/gateway/pricesource.go`, `pkg/gateway/pricesource_test.go`, `jennah/subcmds/run.go`, `jennah/services/gatewayprices.go`, `jennah/services/gatewayprices_test.go`, `internal/pricesync/`, `tools/syncprices/`, `Makefile`, and `.github/workflows/sync-gateway-prices.yml`.
- Zero protobuf (`jennah-api`), SDK (`jennah-sdk-go`), DDL, or cluster broadcast changes. Fully compatible with N / N-1 rolling upgrades.
- Zero runtime network I/O for OSS default pricing, zero cloud credentials required in CI, and zero dependency on `aws-spend-guardrail` or any enterprise repository.
