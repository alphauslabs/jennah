# Design

## Context

See `proposal.md` for motivation and scope. The current codebase on `global1-internal` has these verified characteristics:

- `cpcache` (`pkg/cpcache`) already replicates `Enterprises`, `ApiKeys`, `AgentDirectory`, `Memberships`, `Roles`, and `DatasetDirectory` across every node via leader-only commit-timestamp polling and hedge broadcasts. `authstore.Store.ResolveForUser` already uses `cpcache` with `mbrCheck` re-validation (`pkg/authstore/cache.go`).
- `gateway.Server.Check` (`pkg/gateway/extauthz.go`) calls `s.cfg.Roles.RoleFor(ctx, id.UserID, id.EnterpriseID)` on every request (for both JWT and API-key callers, because `identityFromResolvedKey` sets `UserID: rk.CreatedByUserID`). `authstore.Store.RoleFor` (`pkg/authstore/store.go`) always performs a strong Spanner `ReadRow`.
- `gateway.Server` packs `policies` and `budgets` (including live usage) into one `entCache` entry with a 5s TTL. `jennah/subcmds/run.go` wires `OTLPConfig.OnUsageUpdated: gwSrv.InvalidateEnterprise`, so every ingested span batch evicts policies and budget definitions alongside usage, triggering 3 strong Spanner queries (`GatewayPolicies`, `GatewayBudgets`, and `GatewayBudgetUsage`) on the next `ext_authz` call with no `singleflight`.
- Policy, budget, price, and gateway-token writes (`jennah/services/gateway.go`, `jennah/services/gatewayprices.go`) only invalidate local in-process caches. This keeps `PolicyCacheTTL` at 5s and `TokenCacheTTL` at 15s, and leaves peer nodes trusting revoked `jennah_gw_` tokens until TTL expiry.
- `authstore.Store.GatewayGraceStart` (`pkg/authstore/tier.go`) reads `Enterprises.GatewayPlanEndedAt` and `TrialEndsAt` strongly from Spanner. `SetTier` already writes `UpdatedAt: spanner.CommitTimestamp` in the same transaction that updates `GatewayPlanEndedAt`, so `TableEnterprises` in `cpcache` already tracks those changes.
- `authstore.Store.cacheEnterprise` (`pkg/authstore/cache.go`) is called from `resolveAPIKeyLive` (`pkg/authstore/store.go:2586-2612`), which currently selects only `TrialEndsAt`, `Tier`, `AccessTokensInvalidBefore`, `DeletedAt`, and `UpdatedAt` (it omits `LexicalEnabledAt`, `LexicalReadyAt`, and `GatewayPlanEndedAt`).
- `DatasetCapturer.Capture` (`pkg/gateway/capture.go`) resolves placement through `cpcache` via `Resolve`, then calls `c.Datasets.GetTable`, bypassing `ListTablesCached` and `catalogCache` (`pkg/dsstore/catalog.go`).
- `gatewaystore.Store` (`pkg/gatewaystore/store.go`) has no `SetReadMaxStaleness`, unlike `authstore`, `agentstore`, and `dsstore`.
- `jennah/fleet/broadcast.go` and `jennah/fleet/catalogsync.go` already establish the pattern for best-effort key-only invalidation broadcasts over hedge (`CTRL_BROADCAST_CATALOG_INVALIDATE`).
- Rolling upgrades deploy via GCE surge replacement (`rolling-action replace`), so N and N-1 nodes overlap on shared Spanner databases and hedge groups.

## Goals / Non-Goals

**Goals:**
- Eliminate avoidable global Spanner RTTs from `ext_authz`, OTLP pricing, and dataset capture with zero DDL changes.
- Keep policies and budget definitions warm under steady OTLP traffic and skip usage reads for enterprises with zero enabled budgets.
- Deliver prompt cross-node invalidation over hedge for policy/budget config, enterprise prices, and gateway token revocations.
- Coalesce concurrent cache misses with `singleflight` on `configCache`, `usageCache`, `PriceSource.For`, and `GatewayAuthenticator.authenticateToken`.
- Preserve N / N-1 wire compatibility and strong read-your-writes for management RPCs and `RefreshToken`.

**Non-Goals:**
- Adding commit-timestamp `UpdatedAt` or `DeletedAt` columns to `GatewayTokens`, `GatewayPolicies`, `GatewayBudgets`, or `GatewayPrices` (full `cpcache` replication for those tables is deferred to a separate DDL change if ever needed for in-memory token counts).
- Caching `GatewayEvents`, `GatewayBudgetUsage`, or `Approvals` in `cpcache`.
- Changing `gateway.Server`'s fail-closed semantics on store errors.

## Decisions

### D1: `authstore.RoleForCached` for `ext_authz`
- Add `RoleForCached(ctx context.Context, userID, enterpriseID string) (string, error)` to `authstore.Backend`.
- On Spanner (`pkg/authstore/cache.go`), reuse the existing `s.cache.LookupMembership` + `s.mbrCheck` staleness-budget check and the existing `readMembership` helper with `readWeak` plus strong confirmation on absence/tombstone (the same pattern as `resolveForUserCache` and `resolveForUserLive`). When `s.cache == nil`, delegate directly to `s.RoleFor`.
- On PostgreSQL (`pkg/authstore/postgres/store.go`), delegate `RoleForCached` directly to `s.RoleFor`.
- Keep `RoleFor` strong for `RefreshToken` (`jennah/services/auth.go:528`) and other control-plane callers.
- In `jennah/subcmds/run.go`, pass a tiny adapter implementing `gateway.RoleLookup` that calls `appdata.AuthStore.RoleForCached` into `gateway.Config.Roles`.

**Alternative:** Making `RoleFor` itself cache-first. Rejected because `RefreshToken` (`pkg/authstore/store.go:1052` comment) explicitly relies on `RoleFor` as a strong membership gate.

### D2: Decoupled `configCache` and `usageCache` with `singleflight` in `pkg/gateway`
- Add `ListBudgetDefs(ctx context.Context, enterpriseID string) ([]Budget, error)` and `ListBudgetUsage(ctx context.Context, enterpriseID string, now time.Time) ([]BudgetUsage, error)` to `gatewaystore.Backend`, implemented for Spanner, PostgreSQL, and conformance tests. `ListBudgets` stays intact for management RPCs and existing callers.
- Split `gateway.Server`'s `entCache` into:
  - `configCache`: caches `enterpriseConfig{loadedAt, policies, budgets []gatewaystore.Budget, hasEnabledBudget bool}` for `ConfigCacheTTL`.
  - `usageCache`: caches `enterpriseUsage{loadedAt, byKey map[usageKey]gatewaystore.BudgetUsage}` for `PolicyCacheTTL` (default `5s`).
- `Config.ConfigCacheTTL`: if unset (`<= 0`), `NewServer` defaults it to `cfg.PolicyCacheTTL` so existing unit tests keep their exact TTL behavior. `jennah/subcmds/run.go` sets `ConfigCacheTTL` to `60s` by default (configurable via `gateway.configCacheTTL` in `jennah/app/config.go`).
- Add `singleflight.Group` instances (`configSF`, `usageSF`) using `golang.org/x/sync/singleflight` (already present via `golang.org/x/sync` in `go.mod`).
- Guard against invalidation-vs-fill races using a per-enterprise generation counter (or `Forget` plus generation check): an invalidation increments generation so an in-flight `singleflight` load started before the invalidation returns its result to waiters without writing stale data back into the LRU.
- Expose `InvalidateEnterpriseConfig(enterpriseID)` and `InvalidateEnterpriseUsage(enterpriseID)` on `*gateway.Server`. Keep `InvalidateEnterprise(enterpriseID)` evicting both for backward compatibility.
- Wire `OTLPConfig.OnUsageUpdated` in `jennah/subcmds/run.go` to `gwSrv.InvalidateEnterpriseUsage`.
- When `config.hasEnabledBudget` is `false`, `ext_authz` skips `usageCache` and `ListBudgetUsage` entirely.

**Alternative:** Replicating `GatewayBudgetUsage` in `cpcache`. Rejected because usage updates on every LLM span; replicating it would flood leader polling and hedge broadcasts.

### D3: Cross-node invalidation over hedge (`CtrlBroadcastGatewayInvalidate`)
- Add `CtrlBroadcastGatewayInvalidate = "CTRL_BROADCAST_GATEWAY_INVALIDATE"` to `jennah/fleet/broadcast.go` and register `doBroadcastGatewayInvalidate` in `fnBroadcast`.
- Add `jennah/fleet/gatewaysync.go` mirroring `jennah/fleet/catalogsync.go`, with:
  ```go
  type gatewayInvalidation struct {
      Kind         string `json:"kind"`                   // "config", "prices", or "token"
      EnterpriseID string `json:"enterpriseId"`
      TokenID      string `json:"tokenId,omitempty"`
  }
  ```
- Handler behavior in `doBroadcastGatewayInvalidate`:
  - `"config"`: if `EnterpriseID == ""`, return error; call `appdata.GatewayServer.InvalidateEnterpriseConfig(inv.EnterpriseID)` (no-op if nil).
  - `"prices"`: if `EnterpriseID == ""`, return error; call `appdata.GatewayServer.Prices().Invalidate(inv.EnterpriseID)` (no-op if nil).
  - `"token"`: if `EnterpriseID == ""` or `TokenID == ""`, return error; call `appdata.GatewayAuth.InvalidateToken(inv.EnterpriseID, inv.TokenID)` (no-op if nil).
  - Unknown `Kind`: log a warning and return `nil` (additive forward compatibility for future kinds).
- Expose an optional `InvalidatePublisher` callback (or helper on `*app.Data` / `fleet.PublishGatewayInvalidation`) invoked by write paths in `jennah/services/gateway.go` (`UpsertGatewayPolicy`, `DeleteGatewayPolicy`, `UpsertGatewayBudget`, `DeleteGatewayBudget`, `RevokeGatewayToken`) and `jennah/services/gatewayprices.go` (`SetGatewayPrice`, `DeleteGatewayPrice`) after local invalidation. Broadcasts use `SkipSelf: true` and log per-peer failures at Warning (matching `PublishCatalogInvalidation`, because N-1 peers return unsupported type during rollouts).
- Add `singleflight.Group` (with generation check against `Invalidate`) to `PriceSource.For` (`pkg/gateway/pricesource.go`) and to `GatewayAuthenticator.authenticateToken` (`pkg/gateway/auth.go`).
- In `jennah/subcmds/run.go`, default `ConfigCacheTTL` and `PriceSourceConfig.CacheTTL` to `60s` (configurable via `gateway.configCacheTTL` and `gateway.priceCacheTTL`, defaulting to `60s` when unset in `ResolveGateway` and keeping `5s` defaults in `NewServer` / `NewPriceSource`), and default `GatewayAuthConfig.TokenCacheTTL` to `30s` (configurable via `gateway.tokenCacheTTL`, keeping `15s` default in `NewGatewayAuthenticator`).

**Alternative:** Adding `UpdatedAt`/`DeletedAt` columns to `GatewayPolicies`, `GatewayBudgets`, `GatewayPrices`, and `GatewayTokens` for `cpcache` replication. Rejected for this change to keep it strictly zero-DDL and shippable without `jennah migrate`.

### D4: `GatewayPlanEndedAt` on `cpcache.Row` (`TableEnterprises`)
- Add `GatewayPlanEndedAt time.Time \`json:"gatewayPlanEndedAt"\`` to `cpcache.Row` (`pkg/cpcache/delta.go`).
- Append `"GatewayPlanEndedAt"` to `enterpriseCols` and scan it in `scanEnterprise` (`pkg/cpcache/delta.go`).
- Update `pkg/cpcache/emulator_test.go`'s `minimalDDL` fixture (guarded by `TestFixtureCoversEveryCachedColumn` in `fixturedrift_test.go`), and update `pkg/cpcache/wire_compat_test.go` to cover both N-1 payloads lacking `gatewayPlanEndedAt` and tag stability.
- **Preservation fix in `pkg/authstore`:** `resolveAPIKeyLive` (`pkg/authstore/store.go:2586-2612`) calls `s.cacheEnterprise(...)` after reading only 5 columns (`TrialEndsAt`, `Tier`, `AccessTokensInvalidBefore`, `DeletedAt`, `UpdatedAt`). If `cacheEnterprise` applies a `cpcache.Row` with zero `GatewayPlanEndedAt` (or zero `LexicalEnabledAt` / `LexicalReadyAt`) and an `UpdatedAt` equal to or newer than the cached entry, it can clobber fields populated by `LoadAll` or the leader puller. Update `resolveAPIKeyLive` and `cacheEnterprise` to select and carry `GatewayPlanEndedAt`, `LexicalEnabledAt`, and `LexicalReadyAt` so every live `Enterprises` cache write populates the full row shape. (Check `s.cacheEnterprise` callers across `pkg/authstore` during implementation; currently only `resolveAPIKeyLive` calls it.)
- Update `authstore.Store.GatewayGraceStart` (`pkg/authstore/tier.go`) to consult `s.cache.LookupEnterprise(enterpriseID)` first when `s.cache != nil`, returning `GatewayGraceStart(row.GatewayPlanEndedAt, row.TrialEndsAt)` on hit and falling through to Spanner on miss.
- Remove `graceCache` from `gateway.Server` (`pkg/gateway/extauthz.go`). `planStopped` runs only for enterprises whose plan lacks `GatewayGovernance` and now hits `cpcache` in memory on cache-enabled deployments.

**Alternative:** Keeping `graceCache` alongside `cpcache`. Rejected as redundant state with its own mutex and 5s staleness window.

### D5: `DatasetCapturer.Capture` using `ListTablesCached`
- In `pkg/gateway/capture.go`, replace `c.Datasets.GetTable(ctx, ev.EnterpriseID, ev.CaptureDataset, CaptureTableName)` with:
  1. Call `c.Datasets.ListTablesCached(ctx, ev.EnterpriseID, ev.CaptureDataset, placement.CreatedAt)`.
  2. Search the returned slice for `LogicalName == CaptureTableName`.
  3. If found, use it directly.
  4. If absent and `fromCache` is `true`, confirm once with `c.Datasets.GetTable(ctx, ev.EnterpriseID, ev.CaptureDataset, CaptureTableName)` (handling the case where `gateway_traces` was just created and an invalidation broadcast has not arrived yet).
  5. Keep the existing readiness check (`tbl == nil || tbl.Status != dsstore.SchemaReady`).

### D6: Bounded-staleness hot-path reads in `gatewaystore.Store`
- Mirror `authstore`/`agentstore`/`dsstore` by adding `readMaxStaleness time.Duration` and `SetReadMaxStaleness(d time.Duration)` on `*gatewaystore.Store` (`pkg/gatewaystore/store.go`), wired in `jennah/subcmds/run.go` from `appdata.CacheParams.ReadMaxStaleness`.
- Keep all existing management RPC methods (`ListPolicies`, `ListBudgets`, `ListPrices`, `ListTokens`, `ListEvents`, `GetUsage`) strongly consistent so admins see immediate read-your-writes.
- Provide hot-path read methods on `*gatewaystore.Store` (`ListPoliciesHot`, `ListBudgetDefsHot`, `ListBudgetUsageHot`, and `ListPricesHot`) backed by an internal `readClient(m readMode)` helper that uses `spanner.MaxStaleness(s.readMaxStaleness)` when `readMaxStaleness > 0`. In `pkg/gateway`, consume these through a small optional `hotReader` interface (falling back to the standard `Backend` methods when not implemented, such as on PostgreSQL or test fakes). This keeps `ListBudgetDefs` and `ListBudgetUsage` on `gatewaystore.Backend` (needed on both Spanner and PostgreSQL for D2) without forcing PostgreSQL to add Spanner-specific read-mode methods.
- For `GetTokenByHash`: read at bounded staleness when `readMaxStaleness > 0`; if it returns `ErrTokenNotFound`, re-read strongly once before returning `ErrTokenNotFound`. This prevents a newly created `jennah_gw_` token from being falsely cached in `GatewayAuthenticator.refused`.

**Alternative:** Making `ListPolicies`/`ListBudgets`/`ListPrices` themselves bounded-staleness. Rejected because management RPCs (`ListGatewayPolicies`, `ListGatewayBudgets`, `ListGatewayPrices`, `ResolveGatewayPrice`) require immediate read-your-writes after admin edits.

### D7: N / N-1 Rolling-Upgrade Compatibility
- **Zero DDL:** No schema statements change. `ddlguard_test.go` passes unchanged.
- **Additive JSON on `cpcache.Row`:** `gatewayPlanEndedAt` is ignored by N-1 nodes. N nodes receiving a delta from an N-1 leader decode `gatewayPlanEndedAt` as zero and fall back to `TrialEndsAt` until the leader upgrades or `LoadAll` runs.
- **Additive hedge event type:** `CTRL_BROADCAST_GATEWAY_INVALIDATE` triggers an `unsupported type` response from N-1 nodes (logged at Warning by the sender, never failing writes). N-1 nodes converge via their existing 5s/15s TTLs.

## Risks / Trade-offs

- **[Risk] Dropped invalidation broadcast extends staleness up to the raised TTL (60s for config/prices, 30s for token revocations).** → Mitigation: Local node invalidates inline immediately; hedge broadcasts invalidate peers in milliseconds during normal operation; TTLs stay explicitly configurable (`gateway.configCacheTTL`, `gateway.priceCacheTTL`, `gateway.tokenCacheTTL`) so operators can tighten them if needed.
- **[Risk] `singleflight` race where an invalidation arrives mid-load and the completed load repopulates stale data.** → Mitigation: Track a monotonic `generation` per cache (`GatewayAuthenticator` already does this); only store the loaded value in the LRU if the generation matches what was observed before starting the load.
- **[Risk] `resolveAPIKeyLive` clobbering `GatewayPlanEndedAt`, `LexicalEnabledAt`, or `LexicalReadyAt` with zero values in `cpcache`.** → Mitigation: Read all cached `Enterprises` columns in `resolveAPIKeyLive` and pass them through `cacheEnterprise`, verified by a unit/emulator test.
- **[Risk] Bounded-staleness `ListBudgetUsageHot` slightly lags behind a recent OTLP spend update, admitting an extra request or two near a budget cap.** → Mitigation: `OnUsageUpdated` invalidates `usageCache` immediately, and `readMaxStaleness` is bounded (default 15s, already used for `authstore`/`agentstore`/`dsstore`). For strict zero-staleness deployments, setting `controlPlane.cache.readMaxStaleness: "0s"` restores strong reads across `gatewaystore` as well.
- **[Risk] `GetTokenByHash` bounded-staleness read could briefly see an active token immediately after revocation on another node if a broadcast is dropped.** → Mitigation: The revocation itself broadcasts `CTRL_BROADCAST_GATEWAY_INVALIDATE` (`kind: "token"`) immediately, and `TokenCacheTTL` (30s) bounds the worst case. Operators needing zero staleness on misses set `readMaxStaleness: "0s"`.
- **[Risk] `jennah/services/gateway.go` does not currently have a test seam for hedge broadcasts.** → Mitigation: Follow `jennah/services/dsstore` / `fleet.PublishCatalogInvalidation` pattern with an optional publisher function injected in `run.go` so unit tests assert both local invalidation and broadcast calls cleanly.

## Migration Plan

1. Implement and test changes in `alphauslabs/jennah` (no DDL migration required).
2. Run formatting (`goimports` or `go fmt ./...`), build (`make`), unit tests, and Spanner emulator / PostgreSQL conformance tests.
3. Cut a new `alphauslabs/jennah` release tag.
4. Bump `github.com/alphauslabs/jennah` in `jennah-enterprise` and roll out via normal GCE surge replacement (no `jennah migrate` step needed).
5. Observe `ext_authz` latency, Spanner read counts on `global1-internal`, and warning logs for `gatewaycache:` during rollout.

**Rollback:**
- Revert config TTLs (`gateway.configCacheTTL: "5s"`, `gateway.priceCacheTTL: "5s"`, `gateway.tokenCacheTTL: "15s"`) and/or set `controlPlane.cache.readMaxStaleness: "0s"` if tighter bounds are desired, or roll back to the previous `alphauslabs/jennah` tag. Because no DDL or breaking wire changes exist, rollback is immediate and lossless.
