# Spec Delta

## ADDED Requirements

### Requirement: Daily gateway usage rollups persist all-time metrics independently of event retention
Jennah SHALL maintain a persistent daily-bucketed usage rollup table keyed by enterprise, UTC day, model, and API key with no row deletion policy or TTL. `RecordEvent` SHALL atomically increment the rollup for non-admission events in the same transaction, and `RecordBudgetUsage` SHALL increment it when audit storage is paused.

#### Scenario: Recorded event increments daily rollup atomically
- **WHEN** an allowed event with `1000` input tokens, `500` output tokens, `200` cached tokens, and `10500` USD micros is inserted and is not an admission-only allow row
- **THEN** the matching `(enterprise, utc_day, model, key_id)` rollup row increments `total_requests` by `1`, `allowed_requests` by `1`, `input_tokens` by `1000`, `output_tokens` by `500`, `cached_tokens` by `200`, `total_tokens` by `1500`, and `usd_micros` by `10500` in the same transaction

#### Scenario: Duplicate trace/span retry does not double-count rollups
- **WHEN** an event sharing `(enterprise_id, trace_id, span_id)` with an already-recorded event is submitted again
- **THEN** no second event row is written and the daily rollup counters do not increment

#### Scenario: Admission-only allow rows are excluded from rollups
- **WHEN** an allowed event whose reason begins with the admission prefix is inserted
- **THEN** the raw event row is stored and the daily rollup counters are unchanged

#### Scenario: Rollups survive event retention expiry
- **WHEN** raw audit events expire and are deleted after `eventRetentionDays`
- **THEN** the corresponding daily rollup rows remain intact and continue contributing to all-time totals

#### Scenario: Paused audit storage still updates all-time rollups
- **WHEN** an enterprise's audit event storage is paused and telemetry calls `RecordBudgetUsage`
- **THEN** no raw event row is inserted and the matching daily rollup row increments its allowed request, token, USD, and unpriced counters

### Requirement: GetGatewayUsage supports all-time totals from daily rollups
`GetGatewayUsage` SHALL accept an additive `all_time` boolean. When `true`, it SHALL reject simultaneous `since` or `until` with `InvalidArgument` and otherwise aggregate the enterprise's full history from the daily rollup table using strong reads, matching rolling-window response fields. Omitted or `false` SHALL keep existing behavior.

#### Scenario: All-time query returns full KPI, model, and key parity
- **WHEN** an authenticated caller invokes `GetGatewayUsage` with `all_time = true` for an enterprise with allowed, denied, error, and unpriced usage across multiple UTC days and models (including days older than `eventRetentionDays`)
- **THEN** the response sums every day in the daily rollup table and returns matching `total_requests`, `allowed_requests`, `denied_requests`, `error_requests`, `unpriced_requests`, token totals, `usd_micros`, `by_model`, and `by_key`

#### Scenario: All-time query rejects explicit time bounds
- **WHEN** a caller invokes `GetGatewayUsage` with `all_time = true` together with `since` or `until`
- **THEN** the server rejects the request with `InvalidArgument`

#### Scenario: Omitted all_time preserves 24-hour default
- **WHEN** a caller invokes `GetGatewayUsage` with neither `all_time`, `since`, nor `until`
- **THEN** the server aggregates raw events over the 24 hours preceding now

### Requirement: Idempotent per-day reconciliation rebuilds rollups from retained events
The storage backend and operator CLI (`jennah gateway reconcile-usage`) SHALL support recomputing one or more UTC days for an enterprise (or all enterprises with retained events) from `GatewayEvents`, atomically replacing each target day's rollup rows so repeated runs are idempotent. Days older than `eventRetentionDays` whose source events have already expired SHALL NOT be deleted or overwritten when not explicitly targeted for reconciliation.

#### Scenario: Reconciling a UTC day eliminates drift without double-counting
- **WHEN** an operator runs `jennah gateway reconcile-usage` over a range of retained UTC days (including a rolling-upgrade cutover day written by both old and new servers)
- **THEN** each target day's rollup rows match the exact non-admission aggregate of `GatewayEvents` for that UTC day, and rerunning the command produces identical rows

#### Scenario: Dry-run or check mode reports drift without writing
- **WHEN** an operator runs `jennah gateway reconcile-usage --dry-run` on a day whose rollup counters differ from `GatewayEvents`
- **THEN** the command reports the mismatched day and counter deltas without modifying the rollup table

### Requirement: jnh gateway usage supports all-time totals via --all
The `jnh gateway usage` CLI command SHALL accept an `--all` flag that sends `all_time = true` to `GetGatewayUsage`. Combining `--all` with `--since` or `--until` SHALL fail locally with a usage error before calling the server.

#### Scenario: Operator fetches all-time spend from the CLI
- **WHEN** a signed-in user runs `jnh gateway usage --all`
- **THEN** the CLI requests `GetGatewayUsage` with `all_time = true` and prints the lifetime request, token, USD, and unpriced totals

#### Scenario: Combining --all with --since or --until fails locally
- **WHEN** a user runs `jnh gateway usage --all --since 7d` or `jnh gateway usage --all --until 2026-12-01T00:00:00Z`
- **THEN** the CLI exits non-zero with a clear flag-conflict error without calling the API
