# Proposal

## Why

On multi-region Cloud Spanner (`global1-internal`), Jennah's agent gateway hot paths (`ext_authz` and OTLP ingestion) bypass existing caches (`cpcache` and `catalogCache`), thrash cached policies and budget definitions on every ingested span, lack cross-node invalidation over hedge, lack `singleflight` request coalescing on cache misses, and issue strong Spanner reads on every `gatewaystore` miss. Fixing these bottlenecks removes avoidable global Spanner round trips from every proxied LLM and MCP call, enables longer cache TTLs without widening staleness, and delivers immediate fleet-wide gateway token revocation, all with zero DDL migrations.

## What Changes

- **Cache-first caller role lookup (`ext_authz`):** Add `RoleForCached` to `authstore.Backend`, backed by `cpcache` (`TableMemberships`) with the existing `mbrCheck` staleness budget and strong confirmation on absence, and route `gateway.Config.Roles` through it. Keep `RoleFor` strong for `RefreshToken` and other control-plane callers that require an authoritative read.
- **Decoupled gateway config and usage caching with `singleflight`:** Split `gateway.Server`'s single `entCache` into separate `configCache` (`GatewayPolicies` and `GatewayBudgets` definitions) and `usageCache` (`GatewayBudgetUsage`), each coalescing concurrent misses with `singleflight`. Wire `OTLPConfig.OnUsageUpdated` to invalidate only `usageCache`, leaving cached policies and budget definitions warm. Skip `GatewayBudgetUsage` reads entirely when an enterprise has zero enabled budgets.
- **Cross-node gateway cache invalidation over hedge:** Introduce `CTRL_BROADCAST_GATEWAY_INVALIDATE` (`jennah/fleet`) mirroring `CTRL_BROADCAST_CATALOG_INVALIDATE`, carrying `{kind, enterpriseId, tokenId}` for `"config"`, `"prices"`, and `"token"`. Policy, budget, and price mutations and gateway token revocations invalidate locally inline and broadcast best-effort to peer nodes. Add `singleflight` to `PriceSource.For` and `GatewayAuthenticator.authenticateToken`, raise config and price TTLs in `run.go` to `60s` (configurable), and raise gateway token TTL in `run.go` to `30s` (configurable).
- **Cached gateway grace start on `TableEnterprises`:** Add `GatewayPlanEndedAt` as an additive JSON field on `cpcache.Row` and `enterpriseCols` so `authstore.Store.GatewayGraceStart` serves from `cpcache` on hit and falls back to Spanner on miss. Remove `graceCache` from `gateway.Server`. Ensure live enterprise reads that call `cacheEnterprise` fetch and preserve `GatewayPlanEndedAt` (alongside `LexicalEnabledAt` and `LexicalReadyAt`) so LWW updates never overwrite cached fields with zero values.
- **Cached schema catalog lookup for dataset capture:** Update `DatasetCapturer.Capture` to resolve `gateway_traces` via `dsstore.ListTablesCached` using `placement.CreatedAt`, confirming once against `dsstore.GetTable` only when a cached catalog view omits the table.
- **Bounded-staleness hot-path reads in `gatewaystore`:** Add `SetReadMaxStaleness` on `*gatewaystore.Store` and wire it in `jennah/subcmds/run.go`. Use bounded-staleness reads for hot-path resolution misses (`ext_authz`, OTLP pricing, and `GetTokenByHash` with strong confirmation on `ErrTokenNotFound` so newly minted tokens are never falsely negative-cached). Keep management RPC reads strong for read-your-writes.
- **Non-goals (out of scope):** No DDL migrations (no `ALTER TABLE` on `GatewayTokens`, `GatewayPolicies`, `GatewayBudgets`, or `GatewayPrices`). `GatewayEvents`, `GatewayBudgetUsage`, and `Approvals` remain outside `cpcache`.

## Capabilities

### New Capabilities
<!-- None. This change extends existing gateway governance caching and invalidation behavior. -->

### Modified Capabilities
- `gateway-governance`: Adds requirements for cache-first caller role resolution on `ext_authz`, decoupled gateway config and usage caching with `singleflight`, cross-node hedge invalidation broadcasts for config, prices, and token revocations, cached `GatewayPlanEndedAt` on `TableEnterprises`, cached catalog lookup during dataset capture, and bounded-staleness hot-path reads in `gatewaystore` (with strong confirm-on-miss for token lookups).

## Impact

- **Packages affected:** `pkg/cpcache`, `pkg/authstore` (Spanner, PostgreSQL, and conformance tests), `pkg/gateway`, `pkg/gatewaystore` (Spanner, PostgreSQL, and conformance tests), `jennah/fleet`, `jennah/services`, `jennah/app`, and `jennah/subcmds`.
- **Database schema:** Zero DDL changes. No `jennah migrate` step is required.
- **Wire and rolling-upgrade compatibility (N / N-1):** All wire additions are additive. Older nodes ignore the new `gatewayPlanEndedAt` JSON field on `cpcache.Row`. New nodes treat a missing `gatewayPlanEndedAt` from older leaders as zero (falling back to `TrialEndsAt` until the leader upgrades or reloads). Older peers without the `CTRL_BROADCAST_GATEWAY_INVALIDATE` handler respond with unsupported type (logged as a warning by the sender) and converge via their existing TTLs.
- **Dependencies:** Uses `golang.org/x/sync/singleflight`, which is already in `go.mod` via `golang.org/x/sync`.
- **Downstream consumers:** `jennah-enterprise` picks up these improvements by bumping its `github.com/alphauslabs/jennah` module version once tagged; no enterprise code changes are required.
