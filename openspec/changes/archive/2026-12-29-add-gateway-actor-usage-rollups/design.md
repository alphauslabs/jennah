# Design

## Context

See `proposal.md` for motivation and scope. Today:
- `GatewayUsageDaily` (`PRIMARY KEY (EnterpriseId, Day, Model, KeyId)`) and `gateway_usage_daily` persist all-time metrics with no `ActorId` or `AuthType` column.
- `GetUsage` scans `GatewayEvents` (which already stores `ActorId` and `AuthType`), yet only aggregates `ByKey` and `GatewayTokenUsage.KeyIDs` where `KeyId != ""`.
- `GetUsageAllTime` reads `GatewayUsageDaily` only, returning `ByModel` and `ByKey` with no actor breakdown.
- `ReconcileUsageDays` scans each enterprise's `[sinceDay, untilDay]` window once in a read-only snapshot (Spanner `InlinedBeginTransaction` and PostgreSQL `RepeatableRead`, `ReadOnly`), only opening per-day write transactions for drifted days during live repairs.
- Cloud Spanner does not allow altering an existing primary key in place, and releases roll out via surge replacement where `N-1` and `N` VMs overlap on shared databases.

## Goals / Non-Goals

**Goals:**
- Provide exact, disjoint caller breakdowns across API keys (`by_key`) and non-API-key actors (`by_actor`, including passive OTLP sinks and JWT callers) on both bounded windows and **All time**.
- Keep `GatewayUsageDaily` untouched as the single source of truth for KPI totals, `by_model`, `by_key`, and `GetGatewayUsageSeries`.
- Ship all DDL and wire changes additively within a single release (N / N-1 safe).
- Prevent read skew between `GatewayUsageDaily` and `GatewayActorUsageDaily` by reading both tables inside the same read-only snapshot transaction.
- Reuse the single-range-scan `ReconcileUsageDays` flow to check drift and backfill `GatewayActorUsageDaily` alongside `GatewayUsageDaily`.

**Non-Goals:**
- Altering `GatewayUsageDaily`'s primary key or adding `ActorId` to `GetGatewayUsageSeries` filters.
- Adding a new `jnh gateway usage` table-column flag (JSON output automatically carries `byActor` via the protobuf response; default human table output remains KPI summary).
- Changing `GatewayEvents` retention or adding actor attribution to OTLP metrics.
- Breaking down API-key events by both `key_id` and `actor_id` in `by_actor` (API-key events belong strictly to `by_key`).

## Decisions

### 1. Separate additive rollup table (`GatewayActorUsageDaily` / `gateway_actor_usage_daily`)
- **Spanner DDL (`pkg/gatewaystore/ddl.go` and `pkg/gatewaystore/inventory.go`):**
  ```sql
  CREATE TABLE IF NOT EXISTS GatewayActorUsageDaily (
    EnterpriseId     STRING(64)  NOT NULL,
    Day              TIMESTAMP   NOT NULL,
    ActorId          STRING(128) NOT NULL,
    AuthType         STRING(32)  NOT NULL,
    TotalRequests    INT64       NOT NULL,
    AllowedRequests  INT64       NOT NULL,
    DeniedRequests   INT64       NOT NULL,
    ErrorRequests    INT64       NOT NULL,
    UnpricedRequests INT64       NOT NULL,
    InputTokens      INT64       NOT NULL,
    OutputTokens     INT64       NOT NULL,
    CachedTokens     INT64       NOT NULL,
    CacheWriteTokens INT64       NOT NULL,
    TotalTokens      INT64       NOT NULL,
    UsdMicros        INT64       NOT NULL,
    UpdatedAt        TIMESTAMP   NOT NULL,
  ) PRIMARY KEY (EnterpriseId, Day, ActorId, AuthType)
  ```
- **PostgreSQL / YugabyteDB DDL (`pkg/gatewaystore/postgres/ddl.go`):** Matching `gateway_actor_usage_daily` table with `PRIMARY KEY (enterprise_id, day, actor_id, auth_type)`.
- **Alternative considered (modifying `GatewayUsageDaily`'s primary key):** Rejected because Spanner forbids adding columns to an existing primary key, which would force a multi-release expand-and-contract migration across `GetUsageAllTime`, `GetUsageSeries`, and `reconcile-usage`.
- **Alternative considered (prefixing actor IDs into `GatewayUsageDaily.KeyId`):** Rejected because it violates `KeyId`'s API-key contract, breaks `GetUsageSeries --key-id` assumptions, and splits rows against existing `KeyId = ""` rows during N / N-1 overlap.

### 2. Mutual exclusivity rule: `ev.KeyID == "" && ev.ActorID != ""`
- Write path: `RecordEvent` (when `!isAdmissionOnlyAllow(ev)`) and `RecordBudgetUsage` upsert `GatewayActorUsageDaily` / `gateway_actor_usage_daily` inside the same ACID transaction as `GatewayUsageDaily`, strictly when `ev.KeyID == "" && ev.ActorID != ""`.
- Read path (bounded): `GetUsage` / `GetUsageHot` adds `ev.ActorID` and `ev.AuthType` to `ByActor` and `GatewayTokenUsage.Actors` under the same `keyID == "" && actorID != ""` predicate.
- Rationale: Matches `callerLabel`'s existing `keyId`-first precedence. Inline API-key traffic incurs zero extra rollup writes, and merging `byKey` and `byActor` in the UI never double-counts. Events with both `KeyId == ""` and `ActorId == ""` remain in KPI totals and `by_model` only.

### 3. Additive protobuf additions (`alphauslabs/jennah-api`)
- In `jennah/gateway/v1/gateway.proto`:
  - `GatewayActorUsage`: `actor_id = 1`, `auth_type = 2`, `request_count = 3`, `total_tokens = 4`, `usd_micros = 5`, `input_tokens = 6`, `output_tokens = 7`, `cached_tokens = 8`, `has_unpriced = 9`, `cache_write_tokens = 10`.
  - `GatewayTokenActorRef`: `actor_id = 1`, `auth_type = 2`.
  - `GetGatewayUsageResponse`: `repeated GatewayActorUsage by_actor = 19;` (after `cached_at = 18`).
  - `GatewayTokenUsage`: `repeated GatewayTokenActorRef actors = 16;` (after `cache_write_tokens = 15`).
- Rationale: Including `auth_type` on both messages ensures **Top callers**, **Gateway topology**, and **Recent traffic** render identical labels (`${authType}:${short}`) and `OTLP` badges, and lets **Recent traffic** filter by `actorId`.

### 4. Snapshot-consistent reads and ordering
- `GetUsageAllTime` / `GetUsageAllTimeHot` executes two queries (`GatewayUsageDaily` and `GatewayActorUsageDaily`) on the **same** read-only transaction (`ro` in Spanner; `RepeatableRead`, `ReadOnly` tx in PostgreSQL). Even under bounded staleness, both tables come from the exact same commit timestamp.
- `ByActor` sorts by `USDMicros DESC`, `TotalTokens DESC`, `ActorID ASC`, `AuthType ASC`.
- `GatewayTokenUsage.Actors` sorts by `ActorID ASC`, `AuthType ASC`.

### 5. Extending `ReconcileUsageDays` and `jennah gateway reconcile-usage`
- `listUsageEnterprises` unions `EnterpriseId` from `GatewayActorUsageDaily` / `gateway_actor_usage_daily` as well as `GatewayEvents` and `GatewayUsageDaily`.
- `scanUsageRange` adds `ActorId` and `AuthType` to its existing `GatewayEvents` query and adds one query for `GatewayActorUsageDaily` on the same read-only snapshot transaction (still one snapshot and three queries per enterprise total, keeping dry runs fast).
- `diffActorUsageDay` computes `ActorRowsDeleted`, `ActorRowsUpserted`, and counter deltas using the same semantics as `diffUsageDay`.
- If either `GatewayUsageDaily` or `GatewayActorUsageDaily` drifted on a given day:
  - In `--dry-run`, record the combined `ReconcileUsageDayDiff` without opening any write transaction.
  - In live mode, `reconcileUsageDay` re-reads and atomically repairs both tables inside one `ReadWriteTransaction` (Spanner) or transaction (PostgreSQL).
- `ReconcileUsageDayDiff` and `ReconcileUsageResult` gain additive `ActorRowsDeleted` and `ActorRowsUpserted` fields, and `runReconcileUsage` prints them.

### 6. Web Console and MCP surface
- `app/src/lib/gateway.ts`: Parse `byActor` (default `[]`) and `byGateway[].actors` (default `[]`); add a pure helper `mergeTopCallers(byKey, byActor, apiKeys)` returning sorted caller rows; extend `mergeObservedCallers` to also accept `byActor`.
- `app/src/components/AgentGateway.tsx`: Render **Top callers** from `mergeTopCallers(...)` (top `10`), preserving `revoked` badges on API keys and showing `OTLP` badges on actors whose `authType` starts with `"otlp"`. Pass `usage.byActor` into `mergeObservedCallers`.
- `app/src/lib/gatewayTopology.ts` and `app/src/components/GatewayTopology.tsx`: Include `by_gateway[].actors` alongside `by_gateway[].keyIds` in the `CALLERS` column and detail/overflow drawers, using `actor:${authType}:${actorId}` node IDs to avoid collisions with `caller:${keyId}` IDs.
- `pkg/mcpsurface/gatewaytools.go`: Add `GatewayActorUsageInfo`, `ByActor`, and `MoreActors` (truncated by `top`), always returning `[]` rather than `null` when empty.

## Risks / Trade-offs

- [Pre-rollout actor history past `eventRetentionDays` cannot be reconstructed] -> Mitigation: Run `jennah gateway reconcile-usage --dry-run` then live repair after rollout; passive OTLP sinks are recent, so retained events cover current history.
- [Brief N / N-1 overlap where old VMs write only `GatewayUsageDaily` while new VMs write both tables] -> Mitigation: `GatewayUsageDaily` stays authoritative for KPI totals and charts; running `reconcile-usage` once after surge replacement completes heals any gap from the overlap window.
- [Live `reconcile-usage` on a day that had `auditStoragePaused` traffic would overwrite paused-period `GatewayUsageDaily` totals] -> Mitigation: Always run `--dry-run` first and inspect `days_changed` before running live repair; document this warning as `gateway_reconcile.go` already does.
- [Existing `TestEveryPostgresStatementClampsEnterprise` guard] -> Mitigation: Keep every new PostgreSQL query a static string literal clamping `enterprise_id = $1`.

## Migration Plan

1. Commit, tag, and publish `alphauslabs/jennah-api` proto additions (`jennah-sdk-go`, `jennah-sdk-ts`, and `jennah-sdk-py`).
2. Implement storage, gRPC, MCP, CLI test, and Web Console changes in `alphauslabs/jennah`, verify CI (all seven checks), and tag a minor release.
3. Bump `go.mod` (`jennah` and `jennah-sdk-go`) and `app-overlay/OSS_REF` in `alphauslabs/jennah-enterprise`.
4. Run `jennah migrate` in `jennah-enterprise` to create `GatewayActorUsageDaily` before cutting the server release tag.
5. Roll out the new server and web console releases.
6. Run `jennah gateway reconcile-usage --dry-run`, verify expected actor backfill counts (with zero unexpected `GatewayUsageDaily` drift), and run live `jennah gateway reconcile-usage` to populate `GatewayActorUsageDaily` from retained `GatewayEvents`.
7. **Rollback:** Rolling back server binaries leaves `GatewayActorUsageDaily` unused and harmless; old binaries continue reading and writing `GatewayUsageDaily` and ignoring unknown protobuf fields.
