# Tasks

## 1. Extension price catalog seam (`pkg/extension`)

- [ ] 1.1 Add `GatewayPriceEntry`, `GatewayPriceSnapshot`, and `GatewayPriceCatalog` to `pkg/extension/hooks.go`, and add `gatewayPriceCatalog`, `SetGatewayPriceCatalog`, and `GatewayPriceCatalog` to `extension.Registry` in `pkg/extension/extension.go` (matching nil-receiver semantics used by `GatewayRetentionResolver` and `GatewayEventMeter`); verify with `go test ./pkg/extension/...`
- [ ] 1.2 Add unit tests in `pkg/extension/extension_test.go` covering nil receiver, register, read, and clear (`SetGatewayPriceCatalog(nil)`), verifying with `go test -race ./pkg/extension/...`

## 2. Gateway lookup fallbacks and live catalog reload (`pkg/gateway`)

- [ ] 2.1 Add `fallbacks []ModelPrice` and `NewPricingTableWithFallbacks(overrides, fallbacks []ModelPrice) *PricingTable` to `pkg/gateway/pricing.go` (keeping `NewPricingTable` backward-compatible) with lookup order `overrides` (`PriceOriginServer`) -> `defaults` (`PriceOriginBuiltIn`) -> `fallbacks` (`PriceOriginServer`); verify existing tests pass with `go test ./pkg/gateway/...`
- [ ] 2.2 Add `Catalog extension.GatewayPriceCatalog` to `PriceSourceConfig` in `pkg/gateway/pricesource.go`, preserving `baseOverrides`, compiling and caching the merged `*PricingTable` keyed by `Snapshot().Version`, validating entries via `gatewaystore.ValidatePrice` (skipping invalid entries with a warning), atomically swapping the table, bumping `generation`, and clearing `s.cache` on version changes; verify `For()` without a store also uses the live `Table()`
- [ ] 2.3 Add unit tests in `pkg/gateway/pricesource_test.go` verifying lookup precedence (enterprise > `gateway.modelPricing` > extension `Overrides` > built-in defaults > extension `Fallbacks`), live version bumps updating `ext_authz` and OTLP ingestion without restart, no-op fast path when version is unchanged, and invalid extension entry skipping (`*`, negative rate, and overflow rate)

## 3. Server and management RPC wiring (`jennah/subcmds`, `jennah/services`)

- [ ] 3.1 Pass `Catalog: appdata.Extensions.GatewayPriceCatalog()` into `gateway.NewPriceSource(gateway.PriceSourceConfig{...})` in `jennah/subcmds/run.go`; verify `go build ./jennah` succeeds
- [ ] 3.2 Update `ResolveGatewayPrice` in `jennah/services/gatewayprices.go` to read from `s.appdata.GatewayServer.Prices().Table()` when `s.appdata != nil && s.appdata.GatewayServer != nil` (falling back to `s.resolvedConfig().PricingTable()` otherwise) and add tests in `jennah/services/gatewayprices_test.go` verifying extension overrides and fallbacks return `GATEWAY_PRICE_SOURCE_SERVER` and reflect version bumps immediately

## 4. Embedded default pricing catalog (`pkg/gateway`)

- [ ] 4.1 Create `pkg/gateway/pricing_defaults.json` with the versioned schema from `design.md` (`schema_version`, `generated_at`, `source`, and `prices`), refactor `pkg/gateway/pricing_defaults.go` to load it via `//go:embed pricing_defaults.json` behind `curatedModelPricing`, and keep `DefaultModelPricing` as `[]ModelPrice`; verify `TestDefaultPricing` and `TestComputeCachedAndLongContext` pass unchanged
- [ ] 4.2 Add unit tests in `pkg/gateway/pricing_test.go` checking embedded JSON schema invariants (non-empty unique patterns containing a letter or digit, rates in `[0, gatewaystore.MaxPriceMicrosPer1M]`, valid long-context thresholds, and curated precedence over embedded entries)

## 5. `genai-prices` sync tool and Makefile exclusion (`internal/pricesync`, `tools/syncprices`)

- [ ] 5.1 Implement `internal/pricesync` covering `pydantic/genai-prices` `prices/data.json` parsing, provider allowlist filtering (`openai`, `anthropic`, `google`, `aws`, and `azure`), active `start_date` selection while ignoring time-of-day discount constraints, single-threshold long-context tier mapping, safe exact and date/version-suffixed matcher translation, deterministic precedence sorting, `--prev` retention (`retained: true`), `gatewaystore.ValidatePrice` validation, and Markdown diff summary generation flagging `>= 2x` price changes
- [ ] 5.2 Add unit tests in `internal/pricesync/` using recorded fixture JSON covering tiered long-context conversion, `start_date` selection and off-peak discount skipping, unsafe regex and family-wide matcher rejection, `--prev` retention, duplicate precedence resolution, bounds validation failure, and `>= 2x` anomaly reporting; verify with `go test ./internal/pricesync/...`
- [ ] 5.3 Add the thin CLI in `tools/syncprices/main.go` (`-in`, `-ref`, `-providers`, `-as-of`, `-prev`, `-out`, and `-summary` flags), exclude `/tools/` from `BINS` discovery in `Makefile`, generate the initial `pkg/gateway/pricing_defaults.json` from upstream `pydantic/genai-prices`, and verify `go run ./tools/syncprices -help` and `make` build only `jennah`, `jennah-proxy`, and `jnh`

## 6. Scheduled PR workflow

- [ ] 6.1 Add `.github/workflows/sync-gateway-prices.yml` (weekly `cron` plus `workflow_dispatch`) that resolves the `pydantic/genai-prices` `main` commit SHA, downloads `prices/data.json` at that SHA, runs `go run ./tools/syncprices`, runs `go test ./pkg/gateway/... ./internal/pricesync/...`, and opens or updates a PR on branch `chore/sync-gateway-prices` with the generated Markdown diff summary; verify the YAML syntax is valid

## 7. Integration verification

- [ ] 7.1 Format all modified Go files with `goimports` (or `go fmt ./...` if `goimports` is unavailable), run `make`, and run `go test ./pkg/extension/... ./pkg/gateway/... ./internal/pricesync/... ./jennah/services/... ./jennah` (including `TestOSSPackagesHaveNoProprietaryImports` and `TestOSSBuildTagExcludesProprietaryPackages`), verifying zero errors and zero dependencies on `aws-spend-guardrail` or enterprise packages

## Workflow follow-up

- Archive the change after implementation, review, and CI checks pass.
- Cut a `alphauslabs/jennah` release and bump `go.mod` in `jennah-enterprise` before implementing the Layer 2 enterprise override plugin.
