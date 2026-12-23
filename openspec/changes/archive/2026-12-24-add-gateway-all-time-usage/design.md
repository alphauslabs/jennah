# Design

## Context

See `proposal.md` for motivation and scope.

Today, `GetUsage` in both `pkg/gatewaystore/store.go` (Cloud Spanner) and `pkg/gatewaystore/postgres/events.go` (PostgreSQL) aggregates raw rows from `GatewayEvents` / `gateway_events` over `[since, until)`, excluding admission-only allow rows (`Outcome = 'allow'` with reason prefix `AdmissionReasonPrefix`). Raw events carry an `ExpiresAt` timestamp stamped from `gateway.eventRetentionDays` (default 90 days) and are deleted by Spanner's `ROW DELETION POLICY` or PostgreSQL's `SweepExpiredEvents`.

`GatewayBudgetUsage` / `gateway_budget_usage` already survives past 90 days, but it only tracks allowed OTLP telemetry for budget enforcement (`ScopeKind`, `ScopeId`, `Period`, `WindowStart`), with no `Model` dimension and no denied, error, or unpriced counts.

The web console (`app/src/components/AgentGateway.tsx`) now exposes `24h`, `7d`, `30d`, and `90d` rolling windows via `app/src/lib/gateway.ts`, `app/src/lib/backend.ts`, and `app/src/app/api/gateway/usage/route.ts`.

## Goals / Non-Goals

**Goals:**
- Persist all-time enterprise gateway metrics with full KPI (`total`, `allowed`, `denied`, `error`, `unpriced`), token, USD, `by_model`, and `by_key` parity past `eventRetentionDays`.
- Keep normal ingestion zero-drift by updating the rollup inside the same ACID transaction as `RecordEvent` (respecting `(enterprise_id, trace_id, span_id)` and primary-key deduplication) and inside `RecordBudgetUsage` when audit storage is paused.
- Make `N-1` to `N` rolling upgrades and future drift repair safe and idempotent via UTC-day bucketing and `ReconcileUsageDays`.
- Keep schema and wire changes strictly additive.

**Non-Goals:**
- Changing `GatewayBudgetUsage` semantics or removing it.
- Replacing rolling-window (`24h`/`7d`/`30d`/`90d`) queries over `GatewayEvents` in this change.
- Cross-enterprise global rollups or per-model budget enforcement.
- Recovering raw events that already expired before backfill.

## Decisions

### 1. Daily-bucketed rollup table keyed by `(EnterpriseId, Day, Model, KeyId)`

**Decision:** Introduce a dedicated table `GatewayUsageDaily` (Cloud Spanner) and `gateway_usage_daily` (PostgreSQL) with no row deletion policy or TTL.

Cloud Spanner (`pkg/gatewaystore/ddl.go`):
```sql
CREATE TABLE IF NOT EXISTS GatewayUsageDaily (
	EnterpriseId     STRING(64)  NOT NULL,
	Day              TIMESTAMP   NOT NULL,
	Model            STRING(256) NOT NULL,
	KeyId            STRING(128) NOT NULL,
	TotalRequests    INT64       NOT NULL,
	AllowedRequests  INT64       NOT NULL,
	DeniedRequests   INT64       NOT NULL,
	ErrorRequests    INT64       NOT NULL,
	UnpricedRequests INT64       NOT NULL,
	InputTokens      INT64       NOT NULL,
	OutputTokens     INT64       NOT NULL,
	CachedTokens     INT64       NOT NULL,
	TotalTokens      INT64       NOT NULL,
	UsdMicros        INT64       NOT NULL,
	UpdatedAt        TIMESTAMP   NOT NULL,
) PRIMARY KEY (EnterpriseId, Day, Model, KeyId)
```

PostgreSQL (`pkg/gatewaystore/postgres/ddl.go`):
```sql
CREATE TABLE IF NOT EXISTS gateway_usage_daily (
	enterprise_id     TEXT        NOT NULL,
	day               DATE        NOT NULL,
	model             TEXT        NOT NULL DEFAULT '',
	key_id            TEXT        NOT NULL DEFAULT '',
	total_requests    BIGINT      NOT NULL DEFAULT 0,
	allowed_requests  BIGINT      NOT NULL DEFAULT 0,
	denied_requests   BIGINT      NOT NULL DEFAULT 0,
	error_requests    BIGINT      NOT NULL DEFAULT 0,
	unpriced_requests BIGINT      NOT NULL DEFAULT 0,
	input_tokens      BIGINT      NOT NULL DEFAULT 0,
	output_tokens     BIGINT      NOT NULL DEFAULT 0,
	cached_tokens     BIGINT      NOT NULL DEFAULT 0,
	total_tokens      BIGINT      NOT NULL DEFAULT 0,
	usd_micros        BIGINT      NOT NULL DEFAULT 0,
	updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (enterprise_id, day, model, key_id)
)
```

**Why:**
- UTC-day granularity matches `WindowStart(ev.OccurredAt, PeriodDaily)` (Spanner stores UTC midnight `TIMESTAMP`; PostgreSQL stores UTC `DATE`) and allows atomic per-day recomputation from `GatewayEvents` for any retained day without touching expired days.
- Non-null empty string (`""`) sentinels for `Model` and `KeyId` keep primary keys simple and portable across Spanner and PostgreSQL (avoiding NULL key quirks), while `GetUsageAllTime` omits empty `Model` / `KeyId` entries from `ByModel` and `ByKey`, matching `GetUsage`.
- Adding `ControlPlaneInventory` entry in `pkg/gatewaystore/inventory.go` satisfies startup schema checking (`pkg/schemachk`) and keeps `jennah/subcmds/ddlguard_test.go` happy.

**Alternatives considered:**
- *Single lifetime row per `(EnterpriseId, Model, KeyId)`*: Cannot be cleanly backfilled or reconciled during or after `N-1` to `N` rolling upgrades without risking missed writes or double-counting.
- *Reusing `GatewayBudgetUsage`*: Lacks `Model`, `DeniedRequests`, `ErrorRequests`, and `UnpricedRequests`, so it cannot match the overview UI's KPI cards or `Top models` table.

### 2. Dual-write atomicity and paused-storage handling

**Decision:**
- Add a shared helper `isAdmissionOnlyAllow(ev Event) bool` matching `ev.Outcome == OutcomeAllow && strings.HasPrefix(ev.Reason, AdmissionReasonPrefix)`.
- Inside `RecordEvent`, after confirming the event row is newly inserted (post trace/span and primary-key dedup), increment `GatewayUsageDaily` in the same transaction whenever `!isAdmissionOnlyAllow(ev)`. (Unlike `incrementBudgets`, this runs for allowed, denied, and error events alike.)
- Inside `RecordBudgetUsage` (used only when `auditStoragePaused` skips `GatewayEvents`), increment `GatewayUsageDaily` in the same transaction as `GatewayBudgetUsage` with `AllowedRequests + 1` (and `UnpricedRequests + 1` if `ev.PricingStatus == PricingUnpriced`).
- `RecordEvent` keeps `UpdatedAt = now` and increments `TotalTokens` by `ev.InputTokens + ev.OutputTokens` (matching `GetUsage` and `GatewayBudgetUsage`).

**Why:** Zero drift on all normal inserts and retries, and continued spend tracking even while audit event storage is paused.

### 3. `GetUsageAllTime` and `ReconcileUsageDays` on `gatewaystore.Backend`

**Decision:**
- Add `GetUsageAllTime(ctx context.Context, enterpriseID string) (UsageSummary, error)`:
  - Uses strong reads (matching `GetUsage` and existing management RPC semantics).
  - Aggregates all rows for `enterpriseID` in `GatewayUsageDaily` / `gateway_usage_daily` (returning `Since` as the earliest `Day` when rows exist, or zero time when empty, and `Until` as `s.now()`).
  - Computes `ByModel` (setting `HasUnpriced = true` whenever any row for that model has `UnpricedRequests > 0`) and `ByKey` using the existing `sortedModelUsage` and `sortedKeyUsage` helpers.
- Add `ReconcileUsageDays(ctx context.Context, opts ReconcileUsageOptions) (ReconcileUsageResult, error)`:
  - Accepts `EnterpriseID` (optional; empty iterates enterprises present in `GatewayEvents` within the window), `SinceDay` and `UntilDay` (inclusive UTC days), and `DryRun bool`.
  - For each `(enterpriseID, day)`, runs a single read-write transaction that:
    1. Aggregates `GatewayEvents` in `[day, day + 24h)` excluding admission-only allow rows, grouped by `(Model, KeyId)`.
    2. Reads existing `GatewayUsageDaily` rows for `(enterpriseID, day)` and computes diffs.
    3. When `!DryRun` and diffs exist, deletes obsolete rows for that `(enterpriseID, day)` and upserts the exact recomputed rows.
  - Exposes this via a `jennah gateway reconcile-usage` subcommand (`--config`, `--enterprise`, `--since`, `--until`, `--dry-run`).

**Why:** Handles initial backfill after rollout (including the cutover day where `N-1` and `N` overlap), provides an ongoing drift detector (`--dry-run`), and never modifies days outside the requested range (so expired days >90d are preserved).

### 4. Additive wire, CLI, and web console changes

**Decision:**
- Proto (`alphauslabs/jennah-api` `jennah/gateway/v1/gateway.proto`): add `bool all_time = 3;` to `GetGatewayUsageRequest`.
- Server (`jennah/services/gateway.go`): in `GetGatewayUsage`, if `in.GetAllTime()` is true and either `in.GetSince() != nil` or `in.GetUntil() != nil`, return `codes.InvalidArgument`; if `in.GetAllTime()` is true, call `st.GetUsageAllTime`; otherwise call `st.GetUsage` unchanged.
- CLI (`jnh/subcmds/gateway.go`): add `--all` flag; if combined with explicitly changed `--since` or `--until` flags (`cmd.Flags().Changed(...)`), return an error locally before calling the API.
- Console (`app/`):
  - Extend `GatewayWindowRange` with `"all"` (UI label `"All"`, model breakdown header `"Top models (all time)"`).
  - Update `app/src/app/api/gateway/usage/route.ts` to forward `allTime=true` when requested.
  - Update `backend.getGatewayUsage` in `app/src/lib/backend.ts` to accept `allTime?: boolean` and send `{ allTime: true }` (omitting `since` and `until`).

## Risks / Trade-offs

- **High-QPS single-row contention on Spanner:** An enterprise running very high concurrency on one `(model, key_id)` within the same UTC day writes the same `GatewayUsageDaily` row. → Mitigation: keying by `(EnterpriseId, Day, Model, KeyId)` already distributes writes across models and API keys; if a single key/model later exceeds Spanner single-row write throughput, an additive `Shard` column or write batching can be introduced in a follow-up.
- **Paused audit storage cannot be reconciled from `GatewayEvents`:** While `auditStoragePaused` is active, `RecordBudgetUsage` updates `GatewayUsageDaily` without writing raw events. Running `reconcile-usage` on a day that had paused traffic would overwrite those paused-period totals with only the stored events. → Mitigation: `jennah gateway reconcile-usage` documents this warning and defaults to `--dry-run` reporting before operators apply repairs on days that hit monthly event limits.
- **Events expired before backfill:** Raw `GatewayEvents` already TTL-deleted prior to rollout cannot be reconstructed from `GatewayEvents`. → Mitigation: call this out clearly in the CLI output and rollout notes; going forward, every new day is retained indefinitely.
- **Cross-repo coordination (`jennah-api`):** Adding `all_time = 3` requires a `jennah-api` release and `jennah-sdk-go` bump before `jennah` can wire the RPC field. → Mitigation: land the proto/SDK release first, then storage/server/CLI/console in `alphauslabs/jennah`.

## Migration Plan

1. Release `alphauslabs/jennah-api` with `bool all_time = 3` on `GetGatewayUsageRequest` and publish the new `jennah-sdk-go`.
2. Merge the `alphauslabs/jennah` implementation (DDL, `ControlPlaneInventory`, store methods, RPC, reconcile CLI, `jnh`, and `app/`).
3. In `jennah-enterprise`, bump `jennah` and `jennah-sdk-go`, run `jennah migrate` BEFORE cutting the `v*` tag (creating `GatewayUsageDaily` additively while `N-1` VMs continue running safely).
4. Roll out `v(N)` across `jennah-mig` (`rolling-action replace` + `verify-mig.sh`).
5. After `N-1` VMs finish draining, run `jennah gateway reconcile-usage --since <oldest-retained-day> --until <today-utc> --dry-run` to inspect, then run without `--dry-run` to backfill all retained UTC days including the cutover day atomically with zero double-counting.
6. Deploy `app-v*` web console once the control-plane rollout is live so `All` never hits an older server.
7. Rollback: safe at any point because `GatewayUsageDaily` and `all_time` are purely additive; rolling back binaries leaves existing `GatewayEvents` and `GatewayBudgetUsage` untouched.
