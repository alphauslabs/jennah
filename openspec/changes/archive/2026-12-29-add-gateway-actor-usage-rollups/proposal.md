# Proposal

## Why

Passive OTLP telemetry sinks (such as Claude Code) and JWT callers populate `ActorId` and `AuthType` with an empty `KeyId`, so they appear in **Recent traffic**'s **Caller** column and caller filter, yet disappear from **Top callers**, **Gateway topology**'s `CALLERS` column, and MCP `get_gateway_usage`. Adding a disjoint daily actor usage rollup table and additive API breakdown fields makes caller attribution consistent across bounded windows, **All time**, topology, MCP, and CLI JSON output without modifying `GatewayUsageDaily`'s primary key.

## What Changes

- Add additive protobuf messages and fields in `alphauslabs/jennah-api`:
  - `GatewayActorUsage` (`actor_id`, `auth_type`, `request_count`, `total_tokens`, `usd_micros`, `input_tokens`, `output_tokens`, `cached_tokens`, `has_unpriced`, and `cache_write_tokens`).
  - `GatewayTokenActorRef` (`actor_id` and `auth_type`).
  - `GetGatewayUsageResponse.by_actor` (field `19`) and `GatewayTokenUsage.actors` (field `16`).
- Add a separate additive daily rollup table with no TTL on both Cloud Spanner (`GatewayActorUsageDaily`) and PostgreSQL / YugabyteDB (`gateway_actor_usage_daily`), keyed by `(enterprise_id, day, actor_id, auth_type)`, keeping `GatewayUsageDaily` untouched as the sole source of truth for KPI totals, `by_model`, `by_key`, and `GetGatewayUsageSeries`.
- Track non-API-key callers strictly under `ev.KeyID == "" && ev.ActorID != ""` across transactional writes (`RecordEvent` and `RecordBudgetUsage`), bounded-window event scans (`GetUsage` / `GetUsageHot`), and snapshot-consistent all-time reads (`GetUsageAllTime` / `GetUsageAllTimeHot`).
- Extend `ReconcileUsageDays` and `jennah gateway reconcile-usage` (both `--dry-run` and live repair) to detect drift in and backfill `GatewayActorUsageDaily` / `gateway_actor_usage_daily` alongside `GatewayUsageDaily` / `gateway_usage_daily` inside the same per-enterprise range scan.
- Populate `by_actor` and `by_gateway[].actors` in `GatewayService.GetGatewayUsage`, expose `byActor` and `moreActors` (bounded by `top`) in MCP `get_gateway_usage`, and cover `byActor` in `jnh gateway usage --json`.
- Update the Web Console so **Top callers** merges `byKey` and `byActor` for both bounded windows and **All time**, **Gateway topology** displays actor nodes in the `CALLERS` column and detail/overflow drawers for passive OTLP sinks, and **Recent traffic**'s **Observed callers** dropdown is also seeded from `usage.byActor`.

## Capabilities

### New Capabilities

None. All additions extend existing gateway governance, MCP read, and web console capabilities.

### Modified Capabilities

- `gateway-governance`: Add persistent daily actor usage rollups (`GatewayActorUsageDaily` / `gateway_actor_usage_daily`), extend `GetGatewayUsage` to return disjoint `by_actor` and `by_gateway[].actors` fields on bounded and all-time queries, and extend `jennah gateway reconcile-usage` to verify and backfill actor rollup rows alongside `GatewayUsageDaily`.
- `gateway-mcp-reads`: Extend `get_gateway_usage` to return `byActor` and `moreActors` bounded by `top`.
- `web-console`: Merge `byKey` and `byActor` in **Top callers**, render actor callers for passive OTLP sinks in **Gateway topology**, and seed **Recent traffic**'s `Observed callers` group from `usage.byActor` as well as `events` and `usage.byKey`.

## Impact

- **`alphauslabs/jennah-api`:** Additive proto updates in `jennah/gateway/v1/gateway.proto`, tagged release, and SDK publish (`jennah-sdk-go`, `jennah-sdk-ts`, and `jennah-sdk-py`).
- **`alphauslabs/jennah`:** Spanner and PostgreSQL DDL (`pkg/gatewaystore/ddl.go`, `pkg/gatewaystore/inventory.go`, and `pkg/gatewaystore/postgres/ddl.go`), `pkg/gatewaystore` backend/store/postgres/conformance/tests, `jennah/subcmds/gateway_reconcile.go`, `jennah/services/gateway.go`, `pkg/mcpsurface/gatewaytools.go`, `jnh/subcmds/gateway_test.go`, and Web Console (`app/src/lib/gateway.ts`, `app/src/components/AgentGateway.tsx`, `app/src/lib/gatewayTopology.ts`, `app/src/components/GatewayTopology.tsx`, and tests).
- **`alphauslabs/jennah-enterprise`:** Pin bumps (`go.mod` and `app-overlay/OSS_REF`), `jennah migrate` before cutting the server release tag, rolling upgrade, and one-time `jennah gateway reconcile-usage` backfill after rollout.
- **Compatibility:** Fully additive and N / N-1 safe across Spanner DDL, PostgreSQL DDL, gRPC/JSON wire payloads, and rolling upgrades. No breaking changes.
