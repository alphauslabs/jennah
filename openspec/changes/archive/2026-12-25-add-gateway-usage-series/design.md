# Design

## Context

See `proposal.md` for motivation and scope. Existing pieces constrain how daily and monthly usage graphs fit into Jennah:

- **Permanent daily rollup table already exists:** Cloud Spanner (`GatewayUsageDaily` in `pkg/gatewaystore/ddl.go`) and PostgreSQL (`gateway_usage_daily` in `pkg/gatewaystore/postgres/ddl.go`) already store UTC-day counters keyed by `(EnterpriseId, Day, Model, KeyId)` with no row deletion policy or TTL. Both `RecordEvent` (skipping admission-only allow rows and duplicate trace/span retries) and `RecordBudgetUsage` (when audit storage is paused) already update these rows atomically.
- **Current scalar usage API:** `GatewayService.GetGatewayUsage` (`GET /v1/gateway/usage`) returns window totals plus `by_model` and `by_key` lists, with `all_time = true` reading `GatewayUsageDaily` / `gateway_usage_daily`. It does not return time-bucketed series.
- **Zero-dependency Web Console:** `app/package.json` has no charting library; existing visualizations (such as `app/src/components/GraphCanvas.tsx`) use React and inline SVG styled with CSS variables and tested with `node:test`.
- **N / N-1 rolling upgrades:** `jennah` deploys via GCE surge replacement. All API additions must be strictly additive with zero DDL changes, and the Web Console must tolerate an older backend returning `Unimplemented` during rollout.

## Goals / Non-Goals

**Goals:**
- Expose fast, zero-DDL daily and monthly usage time series across Spanner and PostgreSQL.
- Give Web Console operators an immediate trend view on `/` **Overview & traffic** decoupled from the default `24h` KPI window.
- Support daily and monthly time-series inspection in `jnh gateway usage` with consistent table, `-o ndjson`, `--fields`, and `-o json` formatting.

**Non-Goals:**
- Adding hourly or sub-day buckets (would require a new rollup table or raw-event scan past retention).
- Adding third-party charting dependencies to `app/`.
- Adding MCP tools for time-series usage in this change (can be added as a small follow-up on `pkg/mcpsurface`).
- Changing any database schema, DDL, or rollup write path.

## Decisions

### 1. Dedicated `GetGatewayUsageSeries` RPC instead of extending `GetGatewayUsage`

**Decision:** Add `GatewayService.GetGatewayUsageSeries` (`GET /v1/gateway/usage/series`), gated on existing `gateway.events:read` (`GatewayEventsRead` in `pkg/authz/registry.go`).

**Rationale:** The Overview tab defaults its KPI strip to `24h`, where a daily or monthly chart would show only 1 or 2 bars. A dedicated RPC cleanly decouples the chart window (30 UTC days or 12 UTC months) from the KPI window, avoids inflating `GetGatewayUsage` payloads for existing callers (including MCP and `jnh gateway usage`), and supports `model` and `key_id` filters natively.

**Alternatives considered:**
- *Extending `GetGatewayUsage` with `granularity` and `repeated series`:* Rejected because it couples the chart window to the KPI window and complicates `all_time` semantics.

### 2. Protobuf contract in `../jennah-api/jennah/gateway/v1/gateway.proto`

```protobuf
enum GatewayUsageGranularity {
  GATEWAY_USAGE_GRANULARITY_UNSPECIFIED = 0;
  GATEWAY_USAGE_GRANULARITY_DAILY = 1;
  GATEWAY_USAGE_GRANULARITY_MONTHLY = 2;
}

message GatewayUsageBucket {
  google.protobuf.Timestamp bucket_start = 1;
  int64 total_requests = 2;
  int64 allowed_requests = 3;
  int64 denied_requests = 4;
  int64 error_requests = 5;
  int64 unpriced_requests = 6;
  int64 input_tokens = 7;
  int64 output_tokens = 8;
  int64 cached_tokens = 9;
  int64 total_tokens = 10;
  int64 usd_micros = 11;
}

message GetGatewayUsageSeriesRequest {
  GatewayUsageGranularity granularity = 1;
  google.protobuf.Timestamp since = 2;
  google.protobuf.Timestamp until = 3;
  string model = 4;
  string key_id = 5;
}

message GetGatewayUsageSeriesResponse {
  GatewayUsageGranularity granularity = 1;
  google.protobuf.Timestamp since = 2;
  google.protobuf.Timestamp until = 3;
  repeated GatewayUsageBucket buckets = 4;
}
```

### 3. Shared UTC bucketing, bounds, and zero-filling in `pkg/gatewaystore`

**Decision:** Add `GetUsageSeries(ctx context.Context, enterpriseID string, q UsageSeriesQuery) (UsageSeries, error)` to `gatewaystore.Backend`, implemented on Spanner (`pkg/gatewaystore/store.go`) and PostgreSQL (`pkg/gatewaystore/postgres/events.go`) using strong reads over `GatewayUsageDaily` and `gateway_usage_daily`:
- `DAILY` default (when `since` and `until` are omitted): 30 UTC days ending with the current UTC day (`[today - 29d, today + 1d)`). Maximum span: 366 UTC days.
- `MONTHLY` default (when `since` and `until` are omitted): 12 UTC months ending with the current UTC month (`[firstOfMonth - 11m, nextFirstOfMonth)`). Maximum span: 60 UTC months.
- When `since` or `until` is provided explicitly, truncate to UTC day (for `DAILY`) or UTC month start (for `MONTHLY`), reject `since >= until`, and reject spans above the maximum with `ErrInvalidRule` (mapped to `codes.InvalidArgument`).
- Filter exact `model` and `key_id` in SQL when non-empty.
- Use a shared helper in `pkg/gatewaystore` to materialize contiguous zero-filled ascending buckets across `[since, until)` so charts and CLI tables never hide quiet days or months.

**Rationale:** Centralizing window normalization and zero-filling guarantees identical Spanner and PostgreSQL behavior, verified by a shared conformance test in `pkg/gatewaystore/conformance/`.

### 4. Zero-dependency SVG chart in `app/src/components/GatewayUsageChart.tsx`

**Decision:** Render a single card titled **Usage over time** between the KPI cards and Top callers on the `/` **Overview & traffic** tab:
- Independent `[Daily | Monthly]` toggle (30 UTC days / 12 UTC months) and `[USD | Tokens | Requests]` metric switcher, defaulting to `Daily` and `USD`.
- Pure TypeScript helpers in `app/src/lib/gateway.ts` compute bar heights, stacked segment proportions (`allowed`, `denied`, and `error` under `Requests`), Y-axis ticks, X-axis labels, and tooltip strings, all unit-tested with `node:test`.
- Theme-aware inline SVG using existing CSS custom properties (`var(--...)`), responsive `viewBox`, and subtle styling for the partial current UTC day/month bar.
- Accessible keyboard focus (`tabIndex={0}`) and pointer hover tooltip showing the UTC date/month, exact formatted USD (`formatUsdMicros`), token counts (`formatTokenCount`), and request breakdown (`allowed`, `denied`, `error`, and `unpriced`).
- Server-side initial load in `app/src/app/page.tsx` and live refresh in `AgentGateway.tsx` via `/api/gateway/usage/series` (`app/src/app/api/gateway/usage/series/route.ts`). If the backend returns `Unimplemented`, hide the chart card cleanly without showing an error banner.

**Alternatives considered:**
- *Recharts / Chart.js / ECharts:* Rejected because `app/` intentionally ships zero charting dependencies and pure SVG matches `GraphCanvas.tsx`, dark/light tokens, and fast `node:test` testing.

### 5. `jnh gateway usage --daily` and `--monthly`

**Decision:** Extend `jnh gateway usage` in `jnh/subcmds/gateway.go` with `--daily`, `--monthly`, `--model`, and `--key-id`.
- Refuse `--daily --monthly`, `--daily --all`, and `--monthly --all` locally before calling the API.
- Reuse existing `parseGatewayTimeFlag`, `formatUSDMicros`, and `view`/`printListing` helpers so `-o json`, `-o ndjson`, and `--fields` work identically to other `jnh gateway` commands.
- Columns: `DAY` (`YYYY-MM-DD`) or `MONTH` (`YYYY-MM`), `REQUESTS`, `ALLOWED`, `DENIED`, `ERRORS`, `TOKENS`, `USD`, `INPUT`, `OUTPUT`, `CACHED`, and `UNPRICED`.

## Risks / Trade-offs

- **[Risk] Cross-repo release ordering (`jennah-api` -> SDKs -> `jennah` -> `jennah-enterprise`)** -> Mitigation: Roll out `jennah-api` and generated SDKs first, then `jennah` backend, then Web Console and `jnh`. The console hides the chart card cleanly when an `N-1` backend returns `Unimplemented`.
- **[Risk] UTC bucket boundaries vs. operator local timezone** -> Mitigation: Label the chart and CLI columns clearly as UTC (`UTC day` / `UTC month`) and match `GatewayUsageDaily` and `GatewayBudgetUsage` conventions.
- **[Risk] Current UTC day or month is partially elapsed** -> Mitigation: Mark the latest bar with a subtle note/label (`in progress` in tooltip) so operators do not misread a partial day or month as a sudden drop.
- **[Risk] Large enterprises with many days and models queried in `GetUsageSeries`** -> Mitigation: Primary key prefix `(EnterpriseId, Day)` narrows scans directly to the requested range; explicit span caps (366 days for `DAILY`, 60 months for `MONTHLY`) bound query cost and payload size.

## Migration Plan

Zero DDL changes or migrations are required. Deploy sequence:
1. Update `../jennah-api/jennah/gateway/v1/gateway.proto` and release updated `jennah-sdk-go` and `jennah-sdk-ts`.
2. Implement and release `jennah` backend (`pkg/gatewaystore`, `pkg/authz`, `jennah/services`), `app/`, and `jnh/`.
3. Bump pins in `jennah-enterprise` (`go.mod`, `app-overlay/OSS_REF`) and rebuild `lp/docs/`.

Rollback is simply reverting the console/CLI or backend tag; no database state changes are introduced.
