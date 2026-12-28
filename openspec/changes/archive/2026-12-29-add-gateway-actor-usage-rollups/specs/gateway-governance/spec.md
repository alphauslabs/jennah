# Spec Delta

## ADDED Requirements

### Requirement: Daily actor usage rollups persist non-API-key caller metrics independently of event retention
Jennah SHALL maintain a daily actor usage rollup table (`GatewayActorUsageDaily` / `gateway_actor_usage_daily`) keyed by `(enterprise_id, day, actor_id, auth_type)` with no TTL. `RecordEvent` (non-admission events) and `RecordBudgetUsage` SHALL upsert it in the same transaction as `GatewayUsageDaily` strictly when `ev.KeyID == ""` and `ev.ActorID != ""`. `GatewayUsageDaily` remains the sole source of truth for KPI totals, `by_model`, `by_key`, and `GetGatewayUsageSeries`.

#### Scenario: Passive OTLP or JWT event with empty KeyId increments actor rollup atomically
- **WHEN** an event with `key_id = ""`, `actor_id = "alice@example.com"`, `auth_type = "otlp_claude_code"`, `1000` input tokens, `500` output tokens, `200` cached tokens, `100` cache-write tokens, and `10500` USD micros is recorded and is not an admission-only allow row
- **THEN** the matching `(enterprise, utc_day, "alice@example.com", "otlp_claude_code")` actor rollup row increments `total_requests` by `1`, `allowed_requests` by `1`, `input_tokens` by `1000`, `output_tokens` by `500`, `cached_tokens` by `200`, `cache_write_tokens` by `100`, `total_tokens` by `1500`, and `usd_micros` by `10500` in the same transaction as `GatewayUsageDaily`

#### Scenario: API-key event does not write to the actor rollup table
- **WHEN** an event with a non-empty `key_id` is recorded (even if `actor_id` is also populated)
- **THEN** `GatewayUsageDaily` increments as before and no row is inserted or updated in the actor rollup table

#### Scenario: Duplicate trace/span retry does not double-count actor rollups
- **WHEN** an event sharing `(enterprise_id, trace_id, span_id)` with an already-recorded event is submitted again
- **THEN** no second event row is written and neither `GatewayUsageDaily` nor the actor rollup table increments

#### Scenario: Actor rollups survive event retention expiry
- **WHEN** raw audit events expire and are deleted after `eventRetentionDays`
- **THEN** the corresponding actor rollup rows remain intact and continue contributing to all-time `by_actor` breakdowns

## MODIFIED Requirements

### Requirement: GetGatewayUsage supports all-time totals from daily rollups
`GetGatewayUsage` SHALL accept an additive `all_time` boolean. When `true`, it SHALL reject simultaneous `since` or `until` with `InvalidArgument` and otherwise aggregate full history from `GatewayUsageDaily` and `GatewayActorUsageDaily` in one strong read-only snapshot. On bounded windows, it SHALL populate disjoint `by_actor` (`key_id == ""` and `actor_id != ""`) and `by_gateway[].actors` from `GatewayEvents`, sorting `by_actor` by USD descending, tokens descending, `actor_id` ascending, and `auth_type` ascending, and `actors` by `actor_id` and `auth_type` ascending.

#### Scenario: All-time query returns full KPI, model, and key parity
- **WHEN** an authenticated caller invokes `GetGatewayUsage` with `all_time = true` for an enterprise with allowed, denied, error, unpriced, and passive OTLP or JWT actor usage (`key_id == ""`) across multiple UTC days, including days older than `eventRetentionDays`
- **THEN** the response reads `GatewayUsageDaily` and `GatewayActorUsageDaily` from one read-only snapshot and returns matching `total_requests`, `allowed_requests`, `denied_requests`, `error_requests`, `unpriced_requests`, token totals, `usd_micros`, `by_model`, `by_key`, and disjoint `by_actor` without double-counting

#### Scenario: Bounded window query returns disjoint by_actor and per-gateway actors
- **WHEN** an authenticated caller invokes `GetGatewayUsage` over a bounded window containing an API-key event (`key_id = "k-1"`, `actor_id = "u-1"`), a passive OTLP event (`key_id = ""`, `actor_id = "alice@example.com"`, `auth_type = "otlp_claude_code"`), and an unidentified event (`key_id = ""`, `actor_id = ""`)
- **THEN** `by_key` contains only `k-1`, `by_actor` contains only `("alice@example.com", "otlp_claude_code")`, the passive sink entry in `by_gateway` includes `("alice@example.com", "otlp_claude_code")` in `actors` (and no entry for `k-1`), and KPI totals include all three events

#### Scenario: All-time query rejects explicit time bounds
- **WHEN** a caller invokes `GetGatewayUsage` with `all_time = true` together with `since` or `until`
- **THEN** the server rejects the request with `InvalidArgument`

#### Scenario: Omitted all_time preserves 24-hour default
- **WHEN** a caller invokes `GetGatewayUsage` with neither `all_time`, `since`, nor `until`
- **THEN** the server aggregates raw events over the 24 hours preceding now

### Requirement: Idempotent per-day reconciliation rebuilds rollups from retained events
`jennah gateway reconcile-usage` and the storage backend SHALL recompute targeted UTC days from `GatewayEvents` using one read-only range scan per enterprise and atomically replace mismatched `GatewayUsageDaily` and `GatewayActorUsageDaily` rows idempotently. Enterprise discovery SHALL include `GatewayActorUsageDaily`. Days older than `eventRetentionDays` SHALL NOT be overwritten unless targeted. Dry-run and apply outputs SHALL additively report actor rollup row changes.

#### Scenario: Reconciling a UTC day eliminates drift without double-counting
- **WHEN** an operator runs `jennah gateway reconcile-usage` over a range of retained UTC days containing both API-key events and passive OTLP actor events (including historical days written before `GatewayActorUsageDaily` existed)
- **THEN** each target day's `GatewayUsageDaily` and `GatewayActorUsageDaily` rows match the exact non-admission aggregate of `GatewayEvents` for that UTC day, and rerunning the command reports zero changes

#### Scenario: Dry-run or check mode reports drift without writing
- **WHEN** an operator runs `jennah gateway reconcile-usage --dry-run` on a day whose `GatewayUsageDaily` or `GatewayActorUsageDaily` counters differ from `GatewayEvents`
- **THEN** the command reports the mismatched day and row/counter deltas (including actor rollup deleted and upserted counts) without modifying either rollup table
