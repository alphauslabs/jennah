# Tasks

## 1. Upstream API and SDKs

- [x] 1.1 Add `GatewayUsageGranularity`, `GatewayUsageBucket`, `GetGatewayUsageSeriesRequest`, `GetGatewayUsageSeriesResponse`, and `rpc GetGatewayUsageSeries` (`GET /v1/gateway/usage/series`) to `../jennah-api/jennah/gateway/v1/gateway.proto`, and verify proto linting/generation succeeds cleanly.
- [x] 1.2 Generate and release updated `github.com/alphauslabs/jennah-sdk-go` and `jennah-sdk-ts` packages, bump `go.mod` and `app/package.json` in `alphauslabs/jennah`, and verify `go build ./...` resolves the new types.

## 2. Dual-storage time-series queries

- [x] 2.1 Add `UsageGranularity`, `UsageSeriesQuery`, `UsageBucket`, `UsageSeries`, shared UTC window normalization/span validation (30-day and 12-month defaults, 366-day and 60-month caps), and contiguous zero-fill helpers to `pkg/gatewaystore/backend.go` (or a sibling helper file), and add `GetUsageSeries` to `gatewaystore.Backend`. Verify package compilation once store implementations are updated.
- [x] 2.2 Implement `GetUsageSeries` over `GatewayUsageDaily` in `pkg/gatewaystore/store.go` (Cloud Spanner) and over `gateway_usage_daily` in `pkg/gatewaystore/postgres/events.go` (PostgreSQL) with exact optional `model` and `key_id` filters and strong reads. Verify both backends compile with zero DDL changes.
- [x] 2.3 Add dual-storage conformance tests in `pkg/gatewaystore/conformance/` covering default 30-day daily zero-fill, 12-month monthly aggregation past event retention, exact `model`/`key_id` filtering, and `ErrInvalidRule` on `since >= until` or excessive spans. Verify with `go test ./pkg/gatewaystore/...` (and PostgreSQL/Spanner conformance suites where configured).

## 3. Gateway gRPC service and RBAC

- [x] 3.1 Map `gatewaypb.GatewayService_GetGatewayUsageSeries_FullMethodName` to `GatewayEventsRead` in `pkg/authz/registry.go` and implement `GetGatewayUsageSeries` in `jennah/services/gateway.go`, mapping `ErrInvalidRule` to `codes.InvalidArgument`.
- [x] 3.2 Add unit tests in `jennah/services/gateway_test.go` covering `DAILY` default, `MONTHLY` aggregation, `model`/`key_id` forwarding, `InvalidArgument` validation, and `PermissionDenied` without `gateway.events:read`. Verify with `go test -v ./pkg/authz/... ./jennah/services/... -run 'Test.*GatewayUsageSeries'`.

## 4. `jnh` CLI

- [x] 4.1 Add the `getGatewayUsageSeries` REST client helper (hitting `GET /v1/gateway/usage/series`) and extend `jnh gateway usage` in `jnh/subcmds/gateway.go` with `--daily`, `--monthly`, `--model`, and `--key-id`, refusing conflicting `--daily`/`--monthly`/`--all` flags locally and rendering a chronological UTC table supporting `-o json`, `-o ndjson`, and `--fields`.
- [x] 4.2 Add CLI unit tests in `jnh/subcmds/` covering `--daily`, `--monthly`, `--model`/`--key-id`, `-o json`, table columns, and local flag-conflict refusals, and update CLI docs in `docs/docs/cli.md` (or gateway CLI reference) if `jnh gateway usage` flags are documented there. Verify with `go test -v ./jnh/subcmds/... -run 'Test.*GatewayUsage'`.

## 5. Web Console

- [x] 5.1 Add `GatewayUsageGranularity`, `GatewayUsageMetric`, `GatewayUsageBucket`, `GatewayUsageSeries`, wire normalizer, and pure SVG bar chart scaling/tooltip helpers in `app/src/lib/gateway.ts`, plus comprehensive unit tests in `app/src/lib/gateway.test.ts`. Verify with `npm --prefix app test -- gateway`.
- [x] 5.2 Add `getGatewayUsageSeries` in `app/src/lib/backend.ts`, create `app/src/app/api/gateway/usage/series/route.ts`, and wire initial SSR load in `app/src/app/page.tsx` (gracefully returning `null` when the backend responds with `Unimplemented` during a rolling upgrade). Verify with `npm --prefix app test -- gateway`.
- [x] 5.3 Implement `app/src/components/GatewayUsageChart.tsx` (zero-dependency inline SVG bar chart with CSS theme variables, independent `[Daily | Monthly]` and `[USD | Tokens | Requests]` toggles, stacked `allowed`/`denied`/`error` bars under `Requests`, and accessible hover/focus tooltips showing exact UTC date/month, USD, tokens, and request counts), integrate it between the KPI cards and Top callers on `app/src/components/AgentGateway.tsx` with auto-refresh support, and add component tests in `app/src/components/AgentGateway.test.ts`. Verify with `npm --prefix app test`.

## 6. Integration verification

- [x] 6.1 Run Go formatting (`goimports` if installed, else `go fmt ./...`), `go test ./pkg/gatewaystore/... ./pkg/authz/... ./jennah/services/... ./jnh/subcmds/...`, `npm --prefix app test`, `npm --prefix app run build`, and `make` from the repository root, confirming zero errors.
