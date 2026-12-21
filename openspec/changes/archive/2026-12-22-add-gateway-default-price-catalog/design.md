# Design

## Context

See `proposal.md` for motivation and scope, and `specs/gateway-governance/spec.md` for the behavioral contract.

Today in OSS `alphauslabs/jennah`:
- `pkg/gateway/pricing_defaults.go` builds `DefaultModelPricing` (~40 models) in Go code via `buildDefaultPricing()`.
- `pkg/gateway/pricing.go` stores `overrides` (from `gateway.modelPricing`) and `defaults` (`DefaultModelPricing`), matching the first entry in order.
- `pkg/gateway/pricesource.go` holds a fixed `*PricingTable` and caches per-enterprise `*EnterprisePrices` wrappers for `CacheTTL` (default 5s).
- `jennah/subcmds/run.go` runs plugin `SetupRuntime` before calling `appdata.Config.ResolveGateway()` and constructing `gateway.NewPriceSource(...)`.
- `jennah/services/gatewayprices.go` resolves prices in `ResolveGatewayPrice` using `s.resolvedConfig().PricingTable()`, rather than the live `PricingTable` held by `appdata.GatewayServer.Prices()`.
- `Makefile` discovers every `package main` directory outside `vendor/`, `examples/`, and `.terraform/` into `BINS`.

Key constraints:
- OSS Jennah must remain vendor-neutral, with zero runtime network I/O for default pricing and zero dependency on `aws-spend-guardrail` or any enterprise package (verified by `jennah/oss_boundary_test.go`).
- Zero protobuf (`jennah-api`), SDK (`jennah-sdk-go`), DDL, or cluster broadcast changes, preserving N / N-1 rolling-upgrade compatibility.

## Goals / Non-Goals

**Goals:**
- Replace manual bulk maintenance of `DefaultModelPricing` with an embedded vendor-neutral JSON catalog synced from `pydantic/genai-prices` via a reviewable PR workflow.
- Preserve existing curated behavior (including Bedrock global versus regional +10% rules, long-context tiers, and scheduled price changes) while ensuring newly released models still fail closed.
- Provide a clean, import-cycle-free, generic `GatewayPriceCatalog` seam in `pkg/extension` so downstream distributions (such as `jennah-enterprise`) can supply static or live-reloaded server-level overrides and fallbacks without modifying OSS core packages again.
- Keep `ext_authz`, OTLP ingestion, and `ResolveGatewayPrice` reading the exact same live `*PricingTable`.

**Non-Goals:**
- Fetching third-party pricing APIs directly from Jennah servers at runtime.
- Implementing `aws-spend-guardrail` integration or any enterprise-specific price loader inside OSS `alphauslabs/jennah`.
- Changing `jennah-api` protobuf definitions to introduce a separate `GATEWAY_PRICE_SOURCE_EXTENSION` enum value.
- Adding `(provider, model)` lookup keys in `ext_authz` or OTLP ingestion (tracked separately if regional/provider collisions require it).
- Modeling prompt-cache writes or service tiers (`flex`, `priority`, `ultrafast`) beyond `ModelPrice`'s existing `CachedInputMicrosPer1M` and `LongContextPrice`.

## Decisions

### D1: Split default pricing into `pricing_defaults.json` and `curatedModelPricing`

**Decision:** Embed `pkg/gateway/pricing_defaults.json` via `//go:embed pricing_defaults.json` and parse it inside `buildDefaultPricing()`, prepending a small Go slice `curatedModelPricing` ahead of the parsed entries.

JSON schema for `pkg/gateway/pricing_defaults.json`:
```json
{
  "schema_version": 1,
  "generated_at": "2026-12-22T00:00:00Z",
  "source": {
    "name": "pydantic/genai-prices",
    "url": "https://raw.githubusercontent.com/pydantic/genai-prices/main/prices/data.json",
    "ref": "<commit-sha-or-tag>",
    "providers": ["openai", "anthropic", "google", "aws", "azure"],
    "as_of_date": "2026-12-22"
  },
  "prices": [
    {
      "pattern": "*global.anthropic.claude-opus-4-6*",
      "provider": "aws",
      "input_micros_per_1m": 5000000,
      "output_micros_per_1m": 25000000,
      "cached_input_micros_per_1m": 500000,
      "long": {
        "above_input_tokens": 200000,
        "input_micros_per_1m": 10000000,
        "output_micros_per_1m": 37500000,
        "cached_input_micros_per_1m": 1000000
      },
      "retained": false
    }
  ]
}
```

**Why:** Keeping `curatedModelPricing` ahead of the embedded JSON preserves all existing `TestDefaultPricing` and `TestComputeCachedAndLongContext` assertions (including Bedrock global versus regional rules and scheduled future transitions such as `gemini-3.8-flash`), avoids rewriting Go ASTs in CI, and produces clean, diffable PRs. Keeping `DefaultModelPricing` as `[]ModelPrice` preserves compatibility with every existing caller in `pkg/gateway`.

**Alternative considered:** Code-generating `pricing_defaults_gen.go` instead of JSON. Rejected because JSON is easier for humans and downstream tools to inspect, validate, and diff without trusting generated Go code.

### D2: Normalize `pydantic/genai-prices` in `internal/pricesync` and `tools/syncprices`

**Decision:** Place the ingestion, translation, retention, validation, and Markdown diff logic in `internal/pricesync`, expose a thin CLI in `tools/syncprices/main.go`, and exclude `/tools/` from `BINS` discovery in `Makefile` (`| grep -v '/tools/'`) so `make` builds only `jennah`, `jennah-proxy`, and `jnh`.

Upstream `prices/data.json` shape observed directly:
- Top-level JSON array of provider objects (`id`, `models`).
- `prices` on each model is either a single object or an array of conditional objects with `constraint` keys (`start_date`, or `start_time` and `end_time`).
- Individual rate fields (`input_mtok`, `output_mtok`, `cache_read_mtok`) are either a numeric float64 or `{base, tiers: [{start, price}]}`.
- `match` trees use `equals`, `starts_with`, `contains`, `ends_with`, `regex`, and `or`.

Translation rules:
1. **Provider allowlist:** Default allowlist is `openai`, `anthropic`, `google`, `aws`, and `azure` (overridable via `--providers`). This covers direct APIs and major clouds without importing unvetted community proxy slugs.
2. **Active price selection:** When `prices` is an array, ignore entries whose `constraint` specifies `start_time` or `end_time` (off-peak discounts would let budgets underestimate peak spend). Among remaining entries with no `constraint` or `start_date <= asOfDate`, pick the entry with the latest `start_date` (or the unconstrained entry when no dated entry matches).
3. **Unit conversion and tiers:** Convert USD per 1M tokens to `int64` via `math.Round(v * 1e6)`. Map `cache_read_mtok` to `cached_input_micros_per_1m`. When `input_mtok` (and optionally `output_mtok` or `cache_read_mtok`) has exactly one tier with `start > 0`, populate `long` with `above_input_tokens = start` and the tier rates (falling back to base rate for any side without a tier). Multi-tier models use base plus the highest tier or are skipped with a note in the summary.
4. **Safe matcher translation:**
   - Translate `equals` literals directly (lowercase, trimmed).
   - For `starts_with` and `contains`, emit a pattern only when the literal identifies a specific model version (contains a digit and is not a bare family prefix like `claude-` or `gpt-`), emitting exact and date/version-suffixed forms (`""`, `-20*`, `@*`, `-v1*` as appropriate for the provider).
   - Skip `regex`, `ends_with`, and overly broad globs, logging them in the summary rather than risking a family-wide match that defeats fail-closed budgeting.
5. **Deterministic precedence ordering:** Sort generated entries into strict lookup tiers so first-match always selects the most specific rate:
   1. Cloud global profiles (for example, `*global.anthropic.*`).
   2. Cloud regional and vendor-prefixed IDs (for example, `*anthropic.*`, `*openai.*`, `*deepseek.*`).
   3. Vertex/slash-prefixed IDs (`*@*`, `*/*`).
   4. Direct exact and `-20*` dated patterns.
6. **Retention and safety gates:**
   - Load `--prev` (the existing `pkg/gateway/pricing_defaults.json`). Any pattern present in `--prev` that is absent from the newly generated output is carried forward with `"retained": true` and listed in the summary.
   - Deduplicate patterns (keeping the first entry in precedence order; if identical rates disagree across duplicate patterns for the same tier, keep the higher rate and note it in the summary).
   - Validate every entry against `[0, gatewaystore.MaxPriceMicrosPer1M]`, non-empty pattern containing a letter or digit, and valid `long` threshold rules (reusing `gatewaystore.ValidatePrice`).
   - Flag any input or output rate change of `>= 2x` (up or down) relative to `--prev` under an anomalies section of the Markdown diff summary.

**Alternative considered:** Calling `models.dev/api.json`. Rejected as the primary source because `pydantic/genai-prices` models exact tiered long-context thresholds, historical `start_date` transitions, and matcher expressions specifically for cost calculation.

### D3: Import-cycle-free `GatewayPriceCatalog` seam in `pkg/extension`

**Decision:** Define the extension hook in `pkg/extension/hooks.go`:

```go
type GatewayPriceEntry struct {
	Pattern string
	Terms   gatewaystore.PriceTerms
}

type GatewayPriceSnapshot struct {
	Version   string
	Overrides []GatewayPriceEntry
	Fallbacks []GatewayPriceEntry
}

type GatewayPriceCatalog interface {
	Snapshot() GatewayPriceSnapshot
}
```

Add `gatewayPriceCatalog GatewayPriceCatalog` to `extension.Registry` in `pkg/extension/extension.go` along with `SetGatewayPriceCatalog(c GatewayPriceCatalog)` and `GatewayPriceCatalog() GatewayPriceCatalog`.

Import check: `pkg/gatewaystore` does not import `pkg/extension` or `pkg/gateway`, while `pkg/gateway` already imports both `pkg/extension` and `pkg/gatewaystore`. Placing `GatewayPriceEntry` with `gatewaystore.PriceTerms` in `pkg/extension` introduces zero import cycles and zero new types duplicating `PriceTerms`.

Because existing protobuf `GatewayPriceSource` has `ENTERPRISE`, `SERVER`, and `BUILT_IN`, both `Overrides` and `Fallbacks` map to `PriceOriginServer` (and therefore `GATEWAY_PRICE_SOURCE_SERVER`), requiring zero `jennah-api` or SDK changes.

### D4: `PricingTable` fallbacks and version-keyed `PriceSource` reload

**Decision:**
1. In `pkg/gateway/pricing.go`:
   - Add `fallbacks []ModelPrice` to `PricingTable`.
   - Add `NewPricingTableWithFallbacks(overrides, fallbacks []ModelPrice) *PricingTable` and keep `NewPricingTable(overrides []ModelPrice) *PricingTable` delegating to it with `nil` fallbacks.
   - Update `lookup(lowerModel string)` order to: `t.overrides` (`PriceOriginServer`) -> `t.defaults` (`PriceOriginBuiltIn`) -> `t.fallbacks` (`PriceOriginServer`).
2. In `pkg/gateway/pricesource.go`:
   - Add `Catalog extension.GatewayPriceCatalog` to `PriceSourceConfig`.
   - Preserve `baseOverrides` copied from `cfg.Table.overrides` (or empty if `cfg.Table == nil`) so reloads never drop operator `gateway.modelPricing` rules.
   - Track `catalogVersion string` and `table *PricingTable` under `s.mu` (or a small read-fast path checking `catalog.Snapshot()` version). On `Table()` and `For(...)`, if `s.cfg.Catalog != nil`:
     - Call `snap := s.cfg.Catalog.Snapshot()`.
     - If `snap.Version == s.catalogVersion` (fast path under `mu.Lock()` or `RWMutex`), reuse the cached `s.table` with zero allocations and zero cache invalidation.
     - Otherwise validate every entry in `snap.Overrides` and `snap.Fallbacks` using `gatewaystore.ValidatePrice` (with a sentinel enterprise ID `"_catalog"` and normalized pattern). Log a warning and skip any invalid entry rather than rejecting the whole snapshot or panicking.
     - Build `mergedOverrides := append(baseOverrides, validOverrides...)` and `newTable := NewPricingTableWithFallbacks(mergedOverrides, validFallbacks)`.
     - Store `s.table = newTable`, `s.catalogVersion = snap.Version`, bump `s.generation++`, clear `s.cache`, and note that in-flight singleflight loads started with the old `gen` will not repopulate the cache with stale wrappers.
   - Note on `PriceSource.For`: when `s.cfg.Store == nil`, return `NewEnterprisePrices(s.Table(), nil)` so callers without a store still observe catalog reloads.
3. In `jennah/subcmds/run.go`:
   - Pass `Catalog: appdata.Extensions.GatewayPriceCatalog()` into `gateway.NewPriceSource(gateway.PriceSourceConfig{...})`.
4. In `jennah/services/gatewayprices.go`:
   - Add a helper `serverPricingTable()` returning `s.appdata.GatewayServer.Prices().Table()` when `s.appdata != nil && s.appdata.GatewayServer != nil`, and falling back to `s.resolvedConfig().PricingTable()` otherwise.
   - Use it in `ResolveGatewayPrice` so management RPCs always reflect the exact same live table as `ext_authz` and OTLP ingestion.

**Why version-string checking on `Snapshot()` instead of pushing invalidations:** Calling `Snapshot()` (typically returning a pre-built immutable value stored in an `atomic.Pointer` by the extension) keeps the interface tiny (one method), requires zero callback plumbing into `PriceSource`, handles both static startup catalogs (constant version such as `"static-v1"`) and background-polling live catalogs, and avoids allocations on steady-state lookups.

**Alternative considered:** Having `PriceSource` register a watcher callback on the extension. Rejected because a pull-based `Snapshot()` with a `Version` string avoids lifecycle/teardown coupling, works identically in tests and production, and guarantees `Table()` is never out of sync with `For()`.

### D5: Scheduled GitHub Actions PR workflow

**Decision:** Add `.github/workflows/sync-gateway-prices.yml` running weekly (`cron`) and on `workflow_dispatch`:
- Checks out `alphauslabs/jennah` and sets up Go matching `default.yml` (`go-version: "1.27"`).
- Resolves the current `main` commit SHA of `pydantic/genai-prices` and downloads `prices/data.json` from that exact SHA so `source.ref` is reproducible.
- Runs `go run ./tools/syncprices -in /tmp/genai-prices.json -ref "$REF" -prev pkg/gateway/pricing_defaults.json -out pkg/gateway/pricing_defaults.json -summary /tmp/price-diff.md`.
- Runs `go test ./pkg/gateway/... ./internal/pricesync/...`.
- Uses `peter-evans/create-pull-request` (or `gh pr create`/`edit`) to open or update a single PR on branch `chore/sync-gateway-prices` with `/tmp/price-diff.md` as the PR body when `pkg/gateway/pricing_defaults.json` changed.
- Requires zero cloud credentials and never auto-merges.

## Risks / Trade-offs

- **Risk: Upstream `genai-prices` contains a bad rate or typo.** -> Mitigation: PRs are never auto-merged, `syncprices` enforces `[0, MaxPriceMicrosPer1M]` and flags `>= 2x` jumps or drops, and `curatedModelPricing` lets maintainers override any incorrect entry immediately.
- **Risk: Upstream matcher changes silently drop a model.** -> Mitigation: Retention carries forward missing patterns from `--prev` marked `retained: true` and lists them in the PR summary so upgrades never unexpectedly fail closed on previously priced models.
- **Risk: Calling `catalog.Snapshot()` on every `ext_authz` / OTLP lookup adds lock contention.** -> Mitigation: Implementations return a pre-allocated immutable `GatewayPriceSnapshot` (usually via `atomic.Pointer`), and `PriceSource` only compiles a table or clears `s.cache` when `snap.Version` changes. Use `sync.RWMutex` or an `atomic.Pointer` for the compiled table check so steady-state reads stay contention-free.
- **Risk: Extension overrides shadowing curated long-context entries.** -> Mitigation: Extensions that only want to fill gaps use `Fallbacks`; `Overrides` is explicitly reserved for deployments that intentionally want to replace built-in entries (while still yielding to operator `gateway.modelPricing` and enterprise prices).
- **Risk: `tools/syncprices` picked up by `Makefile` `BINS`.** -> Mitigation: Add `| grep -v '/tools/'` to `BINS` discovery in `Makefile` and verify `make` builds the exact same binary set.

## Migration Plan

1. Zero DDL, zero protobuf, and zero wire-payload changes. Deploy normally via standard rolling upgrade (N and N-1 nodes interoperate without coordination).
2. Existing servers without a registered `GatewayPriceCatalog` keep identical lookup semantics (`gateway.modelPricing` -> `curatedModelPricing` -> embedded `pricing_defaults.json`).
3. Rollback simply reverts the release or PR; no data migrations or cleanup are required.
