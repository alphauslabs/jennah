# Proposal

## Why

`GetGatewayUsage` aggregates directly over `GatewayEvents`, which expires rows after `gateway.eventRetentionDays` (default 90 days), so enterprises lose historical totals once events are pruned and wide-window queries grow more expensive as event volume rises. Adding a daily-bucketed rollup table provides true all-time totals with full KPI, model, and API-key parity while staying safe across `N-1` to `N` rolling upgrades and verifiable against retained source events.

## What Changes

- Add an additive daily-bucketed rollup table, `GatewayUsageDaily` (Cloud Spanner) and `gateway_usage_daily` (PostgreSQL), with no row deletion policy or TTL, keyed by `(EnterpriseId, Day, Model, KeyId)` and storing `TotalRequests`, `AllowedRequests`, `DeniedRequests`, `ErrorRequests`, `UnpricedRequests`, `InputTokens`, `OutputTokens`, `CachedTokens`, `TotalTokens`, `UsdMicros`, and `UpdatedAt`.
- Update `RecordEvent` (both Spanner and PostgreSQL) to increment `GatewayUsageDaily` atomically in the same transaction when an event is inserted and is not an admission-only allow row (`AdmissionReasonPrefix`), matching `GetUsage` semantics and trace/span deduplication.
- Update `RecordBudgetUsage` (both Spanner and PostgreSQL) to increment `GatewayUsageDaily` when audit event storage is paused (`auditStoragePaused`) so all-time spend and token totals remain accurate even while `GatewayEvents` inserts are skipped.
- Add `GetUsageAllTime` and `ReconcileUsageDays` (idempotent per-UTC-day rebuild from `GatewayEvents`) to `gatewaystore.Backend`, implement both on Cloud Spanner and PostgreSQL, and add dual-storage conformance tests.
- Add a `jennah gateway reconcile-usage` operator command to backfill historical UTC days after `N-1` to `N` rollouts and to verify or repair drift for any day still within `GatewayEvents` retention.
- Add additive `bool all_time = 3` to `GetGatewayUsageRequest` in `alphauslabs/jennah-api` (rejecting `all_time = true` combined with `since` or `until` as `InvalidArgument`, while keeping the existing 24-hour default when omitted).
- Add `--all` to `jnh gateway usage` (mutually exclusive with `--since` and `--until`).
- Add an `All` window button alongside `24h`, `7d`, `30d`, and `90d` in the web console (`app/`), backed by `/api/gateway/usage?allTime=true`, rendering full KPI parity and `Top models (all time)`.

## Non-goals

- No cross-enterprise global rollup across tenants.
- No per-model budget enforcement (separate future change).
- No removal or behavioral change to `GatewayBudgetUsage`.
- No retroactive recovery of `GatewayEvents` rows that already expired before backfill.
- No change to `GetGatewayUsage` rolling-window queries (`since`/`until`) in this change; accelerating `30d`/`90d` reads from `GatewayUsageDaily` can follow separately once the rollup is live and reconciled.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-governance`: Adds persistent daily gateway usage rollups, `GetGatewayUsage` `all_time = true` support, idempotent per-day reconciliation against `GatewayEvents`, and `jnh gateway usage --all`.
- `web-console`: Extends the `/` (**Agent gateway**) overview window selector to include `90d` and `All`, querying `/api/gateway/usage?allTime=true` with full KPI and `Top models` parity.

## Impact

- Upstream proto and SDK: `alphauslabs/jennah-api` (`jennah/gateway/v1/gateway.proto`) and `github.com/alphauslabs/jennah-sdk-go`.
- Storage and schema: `pkg/gatewaystore` (`ddl.go`, `inventory.go`, `backend.go`, `store.go`, `conformance/`), `pkg/gatewaystore/postgres` (`ddl.go`, `events.go`), and `jennah/subcmds/ddlguard_test.go`.
- Server and CLI: `jennah/services/gateway.go`, `jennah/subcmds/`, and `jnh/subcmds/gateway.go`.
- Web console: `app/src/lib/gateway.ts`, `app/src/lib/backend.ts`, `app/src/app/api/gateway/usage/route.ts`, `app/src/components/AgentGateway.tsx`, and unit tests.
- Rolling-upgrade compatibility: Additive DDL only (`CREATE TABLE IF NOT EXISTS`) and additive protobuf field (`all_time = 3`). `jennah migrate` runs before releasing `v(N)`, and `jennah gateway reconcile-usage` runs after `N-1` VMs finish draining to backfill retained UTC days cleanly without double-counting.
