# Proposal

## Why

Operators using the Web Console (`/` **Agent gateway** Overview tab) and `jnh gateway usage` can inspect scalar totals (`24h`, `7d`, `30d`, `90d`, and `All`) and per-model or per-caller rankings, but have no daily or monthly trend graph to spot spend spikes, token growth, or denial bursts over time. Permanent per-UTC-day rollups already exist in `GatewayUsageDaily` (Cloud Spanner) and `gateway_usage_daily` (PostgreSQL) with no TTL, so adding daily and monthly time-series views requires zero DDL changes or migrations.

## What Changes

- Add `GatewayService.GetGatewayUsageSeries` (`GET /v1/gateway/usage/series`) in `../jennah-api/jennah/gateway/v1/gateway.proto` (regenerated into `jennah-sdk-go` and `jennah-sdk-ts`), gated on `gateway.events:read`, returning contiguous zero-filled UTC `DAILY` or `MONTHLY` buckets with optional `since`, `until`, `model`, and `key_id` filters.
- Add `GetUsageSeries` to `gatewaystore.Backend`, the Cloud Spanner store (`pkg/gatewaystore/store.go`), the PostgreSQL store (`pkg/gatewaystore/postgres/events.go`), and the dual-storage conformance suite (`pkg/gatewaystore/conformance/`), querying `GatewayUsageDaily` and `gateway_usage_daily` directly with zero DDL changes.
- Wire `GetGatewayUsageSeries` in `jennah/services/gateway.go` and map it to `GatewayEventsRead` in `pkg/authz/registry.go`.
- Add a zero-dependency SVG bar chart card (`app/src/components/GatewayUsageChart.tsx`) on the Web Console's `/` **Overview & traffic** tab between the KPI cards and Top callers, backed by `/api/gateway/usage/series` (`app/src/app/api/gateway/usage/series/route.ts`), with independent `[Daily | Monthly]` (30 UTC days and 12 UTC months) and `[USD | Tokens | Requests]` toggles (defaulting to `Daily` and `USD`), stacked `allowed`, `denied`, and `error` segments under `Requests`, and accessible hover/focus tooltips.
- Extend `jnh gateway usage` (`jnh/subcmds/gateway.go`) with `--daily` and `--monthly` flags (plus optional `--model` and `--key-id`, mutually exclusive with `--all` and with each other), rendering a chronological UTC table with `-o json`, `-o ndjson`, and `--fields` support.

## Capabilities

### New Capabilities

<!-- None. -->

### Modified Capabilities

- `gateway-governance`: Add requirements for `GetGatewayUsageSeries` (contiguous UTC daily and monthly rollups with bounds validation and optional filters) and `jnh gateway usage --daily` / `--monthly`.
- `web-console`: Add a requirement for rendering the independent daily and monthly usage bar chart card on the `/` **Agent gateway** Overview tab with rolling-upgrade degradation on `Unimplemented`.

## Impact

- **Upstream API and SDKs:** `../jennah-api/jennah/gateway/v1/gateway.proto`, `github.com/alphauslabs/jennah-sdk-go`, and `jennah-sdk-ts`.
- **Backend:** `pkg/gatewaystore/backend.go`, `pkg/gatewaystore/store.go`, `pkg/gatewaystore/postgres/events.go`, `pkg/gatewaystore/conformance/`, `pkg/authz/registry.go`, `jennah/services/gateway.go`, and `jennah/services/gateway_test.go`.
- **CLI:** `jnh/subcmds/gateway.go`, the `jnh` gateway REST client helper, and CLI tests.
- **Web Console:** `app/src/lib/gateway.ts`, `app/src/lib/gateway.test.ts`, `app/src/lib/backend.ts`, `app/src/app/api/gateway/usage/series/route.ts`, `app/src/app/page.tsx`, `app/src/components/GatewayUsageChart.tsx`, `app/src/components/AgentGateway.tsx`, `app/src/components/AgentGateway.test.ts`, and console CSS styles.
- **Compatibility:** Strictly additive RPC, CLI flags, and UI; zero DDL changes and full N / N-1 rolling-upgrade compatibility.
