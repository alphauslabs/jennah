# Tasks

## 1. Control-Plane Cache and Auth Store (`pkg/cpcache`, `pkg/authstore`)

- [x] 1.1 Add `GatewayPlanEndedAt time.Time` (`json:"gatewayPlanEndedAt"`) to `cpcache.Row`, append `"GatewayPlanEndedAt"` to `enterpriseCols`, scan it in `scanEnterprise` (`pkg/cpcache/delta.go`), add the column to `minimalDDL` in `pkg/cpcache/emulator_test.go`, and update `pkg/cpcache/wire_compat_test.go` to verify N-1 payloads without `gatewayPlanEndedAt` decode as zero and tag stability holds; verify with `go test ./pkg/cpcache/...`.
- [x] 1.2 Update `resolveAPIKeyLive` (`pkg/authstore/store.go`) and `cacheEnterprise` (`pkg/authstore/cache.go`) to select and carry `GatewayPlanEndedAt`, `LexicalEnabledAt`, and `LexicalReadyAt` so live `Enterprises` cache writes never overwrite cached fields with zero values; verify with unit tests in `pkg/authstore`.
- [x] 1.3 Update `authstore.Store.GatewayGraceStart` (`pkg/authstore/tier.go`) to consult `s.cache.LookupEnterprise(enterpriseID)` when the cache is enabled and fall back to Spanner on a miss; add unit/emulator coverage for hit, miss, and absent-enterprise cases and verify with `go test ./pkg/authstore/...`.
- [x] 1.4 Add `RoleForCached(ctx context.Context, userID, enterpriseID string) (string, error)` to `authstore.Backend`, implement it on Spanner (`pkg/authstore/cache.go`) reusing `s.cache.LookupMembership`, `s.mbrCheck`, and `readMembership` (weak read with strong confirm on absence/tombstone), delegate to `RoleFor` on PostgreSQL (`pkg/authstore/postgres/store.go`), keep `RoleFor` strong for `RefreshToken`, and add tests covering cache hit, stale fallthrough, strong confirm-on-absence, and conformance; verify with `go test ./pkg/authstore/...`.

## 2. Gateway Store (`pkg/gatewaystore`)

- [x] 2.1 Add `ListBudgetDefs(ctx context.Context, enterpriseID string) ([]Budget, error)` and `ListBudgetUsage(ctx context.Context, enterpriseID string, now time.Time) ([]BudgetUsage, error)` to `gatewaystore.Backend`, implement them in Spanner (`pkg/gatewaystore/store.go`) and PostgreSQL (`pkg/gatewaystore/postgres/budgets.go`), and add shared conformance cases in `pkg/gatewaystore/conformance/`; verify with `go test ./pkg/gatewaystore/...`.
- [x] 2.2 Add `readMaxStaleness` and `SetReadMaxStaleness(d time.Duration)` plus internal `readClient(m readMode)` helper on `*gatewaystore.Store` (`pkg/gatewaystore/store.go`), implement `ListPoliciesHot`, `ListBudgetDefsHot`, `ListBudgetUsageHot`, and `ListPricesHot` using bounded staleness when configured, keep all management RPC methods strong, and update `GetTokenByHash` to confirm `ErrTokenNotFound` strongly when `readMaxStaleness > 0`; add Spanner emulator tests covering bounded-staleness hot reads, confirm-on-miss for newly created tokens, and strong management reads.

## 3. Gateway Caches and Dataset Capture (`pkg/gateway`)

- [x] 3.1 Split `gateway.Server`'s `entCache` (`pkg/gateway/extauthz.go`) into `configCache` (`ConfigCacheTTL`, defaulting to `PolicyCacheTTL` in `NewServer` when unset) and `usageCache` (`PolicyCacheTTL`), add `golang.org/x/sync/singleflight.Group` with per-cache invalidation generation counters to prevent stale repopulation, consume `*Hot` methods via an optional `hotReader` interface, skip `ListBudgetUsage` when `hasEnabledBudget` is false, expose `InvalidateEnterpriseConfig` and `InvalidateEnterpriseUsage` (keeping `InvalidateEnterprise` evicting both), and add unit tests covering OTLP usage invalidation preserving config, zero-budget bypass, `singleflight` coalescing, and invalidation-during-load races; verify with `go test ./pkg/gateway/...`.
- [x] 3.2 Remove `graceCache` from `gateway.Server` (`pkg/gateway/extauthz.go`) so `planStopped` calls `s.cfg.Plans.GatewayGraceStart` directly (served from `cpcache` when enabled); update existing `extauthz` plan-enforcement tests and verify with `go test ./pkg/gateway/...`.
- [x] 3.3 Add `singleflight.Group` with invalidation generation guard to `PriceSource.For` (`pkg/gateway/pricesource.go`) and `GatewayAuthenticator.authenticateToken` (`pkg/gateway/auth.go`), plus optional `hotReader` usage for `ListPricesHot` in `PriceSource.For`; add concurrency tests verifying coalesced misses and invalidation-during-load safety and verify with `go test ./pkg/gateway/...`.
- [x] 3.4 Update `DatasetCapturer.Capture` (`pkg/gateway/capture.go`) to resolve `gateway_traces` via `c.Datasets.ListTablesCached(ctx, ev.EnterpriseID, ev.CaptureDataset, placement.CreatedAt)`, confirming once against `c.Datasets.GetTable` only when `fromCache` is true and the table is absent; add unit tests covering warm cache hit, confirm-on-miss recovery, and missing/not-ready tables, and verify with `go test ./pkg/gateway/...`.

## 4. Fleet Broadcasts, Services, and Runtime Wiring (`jennah/`)

- [x] 4.1 Add `CtrlBroadcastGatewayInvalidate = "CTRL_BROADCAST_GATEWAY_INVALIDATE"` and `doBroadcastGatewayInvalidate` in `jennah/fleet/broadcast.go`, plus `jennah/fleet/gatewaysync.go` implementing `PublishGatewayInvalidation` (mirroring `jennah/fleet/catalogsync.go`) with kinds `"config"`, `"prices"`, and `"token"`, warning-and-ignore behavior for unknown kinds, and `Warning` logs on per-peer errors; add compatibility and handler unit tests in `jennah/fleet/broadcast_compat_test.go` and verify with `go test ./jennah/fleet/...`.
- [x] 4.2 Add optional gateway cache config fields `configCacheTTL` (default `60s`), `priceCacheTTL` (default `60s`), and `tokenCacheTTL` (default `30s`) in `jennah/app/config.go` (preserving `NewServer`, `NewPriceSource`, and `NewGatewayAuthenticator` defaults when unset), and add an optional invalidation publisher callback on `*app.Data` or gateway services; verify with `go test ./jennah/app/...`.
- [x] 4.3 Wire local invalidation plus `PublishGatewayInvalidation` after committed writes in `jennah/services/gateway.go` (`UpsertGatewayPolicy`, `DeleteGatewayPolicy`, `UpsertGatewayBudget`, `DeleteGatewayBudget`, `RevokeGatewayToken`) and `jennah/services/gatewayprices.go` (`SetGatewayPrice`, `DeleteGatewayPrice`); add service unit tests verifying both local invalidation and broadcast payloads and verify with `go test ./jennah/services/...`.
- [x] 4.4 Wire `RoleForCached` adapter into `gateway.Config.Roles`, `OnUsageUpdated: gwSrv.InvalidateEnterpriseUsage`, `spGateway.SetReadMaxStaleness(appdata.CacheParams.ReadMaxStaleness)`, the configured `ConfigCacheTTL`/`PriceCacheTTL`/`TokenCacheTTL` values, and the fleet invalidation publisher in `jennah/subcmds/run.go`; verify compilation with `go test ./jennah/subcmds/...`.

## 5. Integration Verification

- [x] 5.1 Format modified Go files (`goimports` if installed, otherwise `go fmt ./...`) and build all binaries with `make` from the repo root.
- [x] 5.2 Run unit tests across touched packages (`go test ./pkg/cpcache/... ./pkg/authstore/... ./pkg/gatewaystore/... ./pkg/gateway/... ./jennah/fleet/... ./jennah/app/... ./jennah/services/... ./jennah/subcmds/...`) and confirm all pass.
- [x] 5.3 Run Spanner emulator tests for `pkg/cpcache`, `pkg/authstore`, and `pkg/gatewaystore` (including `TestFixtureCoversEveryCachedColumn`) and PostgreSQL conformance tests for `pkg/authstore/postgres` and `pkg/gatewaystore/postgres` if available in the environment; record any skipped suite clearly.

## Workflow follow-up

- Review and archive `cache-gateway-hot-path` once implementation and verification complete.
- Cut a new `alphauslabs/jennah` release tag, bump `github.com/alphauslabs/jennah` in `jennah-enterprise`, and roll out via GCE surge replacement (no `jennah migrate` step required).
- Monitor `ext_authz` latency, `global1-internal` Spanner read counts, and `gatewaycache:` warning logs during rollout.
