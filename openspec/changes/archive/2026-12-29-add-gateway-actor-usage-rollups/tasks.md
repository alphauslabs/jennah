# Tasks

## 1. `alphauslabs/jennah-api` Protobuf Additions

- [x] 1.1 Add `GatewayActorUsage` (`actor_id = 1`, `auth_type = 2`, `request_count = 3`, `total_tokens = 4`, `usd_micros = 5`, `input_tokens = 6`, `output_tokens = 7`, `cached_tokens = 8`, `has_unpriced = 9`, and `cache_write_tokens = 10`), `GatewayTokenActorRef` (`actor_id = 1` and `auth_type = 2`), `GetGatewayUsageResponse.by_actor = 19`, and `GatewayTokenUsage.actors = 16` in `jennah/gateway/v1/gateway.proto`; verify with `buf lint` and proto generation checks.
- [x] 1.2 Commit, push, tag a minor `vMAJOR.MINOR.0` release in `alphauslabs/jennah-api`, wait for `main.yml` (`Publish`) to publish `jennah-sdk-go`, `jennah-sdk-py`, and `jennah-sdk-ts`, and verify the published package versions are available.

## 2. `alphauslabs/jennah` Storage Layer and Reconciliation

- [x] 2.1 Bump `github.com/alphauslabs/jennah-sdk-go` in `go.mod` and `jennah-sdk-ts` in `app/package.json` (plus `app/package-lock.json`); verify with `go mod tidy` and `npm install` in `app/`.
- [x] 2.2 Add `CREATE TABLE IF NOT EXISTS GatewayActorUsageDaily` in `pkg/gatewaystore/ddl.go`, register it in `pkg/gatewaystore/inventory.go`, add matching `CREATE TABLE IF NOT EXISTS gateway_actor_usage_daily` in `pkg/gatewaystore/postgres/ddl.go`, and verify `ddlguard_test.go` and inventory agreement tests pass.
- [x] 2.3 Add `ActorUsage`, `TokenActorRef`, `UsageSummary.ByActor`, `GatewayTokenUsage.Actors`, `ReconcileUsageDayDiff.ActorRowsDeleted` / `ActorRowsUpserted`, and `ReconcileUsageResult.ActorRowsDeleted` / `ActorRowsUpserted` in `pkg/gatewaystore/backend.go`, update `GatewayUsageAccumulator.Add` and `Sorted` to track distinct `(actorID, authType)` pairs strictly when `keyID == "" && actorID != ""`, and verify `go test ./pkg/gatewaystore/...` passes.
- [x] 2.4 Update Cloud Spanner (`pkg/gatewaystore/store.go`) and PostgreSQL (`pkg/gatewaystore/postgres/events.go`) `RecordEvent`, `RecordBudgetUsage`, `GetUsage`, and `GetUsageAllTime` to upsert `GatewayActorUsageDaily` / `gateway_actor_usage_daily` strictly when `ev.KeyID == "" && ev.ActorID != ""` in the same transaction as `GatewayUsageDaily`, populate `ByActor` and `ByGateway[].Actors` on bounded reads, and read both rollup tables in the same read-only snapshot transaction on all-time reads; verify `TestEveryPostgresStatementClampsEnterprise` passes.
- [x] 2.5 Extend `listUsageEnterprises`, `scanUsageRange`, `diffActorUsageDay`, `reconcileUsageDay`, and `jennah/subcmds/gateway_reconcile.go` to check drift in and backfill `GatewayActorUsageDaily` / `gateway_actor_usage_daily` alongside `GatewayUsageDaily` / `gateway_usage_daily` inside the same per-enterprise read-only range scan; add unit tests covering `diffActorUsageDay` and conformance assertions in `pkg/gatewaystore/conformance/conformance.go` covering transactional actor rollup writes, mutual exclusivity with `KeyId`, retention survival, all-time snapshot parity, and reconciliation backfill/dry-run; verify `go test ./pkg/gatewaystore/... ./jennah/subcmds/...` passes (including Spanner and PostgreSQL conformance suites when available).

## 3. gRPC Service, MCP Surface, and CLI JSON

- [x] 3.1 Map `sum.ByActor` to `GetGatewayUsageResponse.ByActor` and `g.Actors` to `GatewayTokenUsage.Actors` in `jennah/services/gateway.go`, add service test coverage in `jennah/services/gateway_test.go`, and verify `go test ./jennah/services/...` passes.
- [x] 3.2 Add `GatewayActorUsageInfo`, `ByActor`, and `MoreActors` (truncated by `top`, defaulting to empty slice) to `get_gateway_usage` in `pkg/mcpsurface/gatewaytools.go`, update tests in `pkg/mcpsurface/tools_test.go`, and verify `go test ./pkg/mcpsurface/...` passes.
- [x] 3.3 Add test coverage in `jnh/subcmds/gateway_test.go` confirming `jnh gateway usage --json` preserves `byActor` from the response payload, and verify `go test ./jnh/...` passes.

## 4. Web Console

- [x] 4.1 Update `app/src/lib/gateway.ts` to parse `byActor` and `byGateway[].actors`, add `mergeTopCallers(byKey, byActor, apiKeys)` (sorted by `usdMicros` descending, `totalTokens` descending, and display label ascending), and extend `mergeObservedCallers` to include `byActor`; add unit tests in `app/src/lib/gateway.test.ts`.
- [x] 4.2 Update `app/src/components/AgentGateway.tsx` to render **Top callers** from `mergeTopCallers(...)` (top `10`, preserving `revoked` badges on API keys and adding `OTLP` badges for `authType` starting with `"otlp"`) and pass `usage.byActor` into `mergeObservedCallers`; update unit tests in `app/src/components/AgentGateway.test.ts`.
- [x] 4.3 Update `app/src/lib/gatewayTopology.ts` and `app/src/components/GatewayTopology.tsx` to include `by_gateway[].actors` alongside `by_gateway[].keyIds` in the `CALLERS` column and detail/overflow drawers (using `actor:${authType}:${actorId}` node IDs and `callerLabel` formatting); add unit tests in `app/src/lib/gatewayTopology.test.ts`.
- [x] 4.4 Run `npm test` and `npm run build` in `app/` and verify all tests pass with zero TypeScript or build errors.

## 5. Formatting, Release, and Backfill

- [x] 5.1 Format all modified `.go` files with `goimports -w`, run `make` from the `alphauslabs/jennah` repo root, commit and push `main`, verify all seven `default.yml` CI checks are green, and cut a minor release tag via `./scripts/release-tag.sh <tag>`.
- [x] 5.2 In `alphauslabs/jennah-enterprise`, verify the OSS tag with `./scripts/check-oss-ci.sh <tag>`, bump `go.mod` (`jennah` and `jennah-sdk-go`) and `app-overlay/OSS_REF`, run `jennah migrate` to create `GatewayActorUsageDaily`, commit and push `main`, verify `default.yml` CI is green, and cut and roll out release tags via `./scripts/release-tag.sh <tag>`.
- [x] 5.3 After rollout completes, run `jennah gateway reconcile-usage --config <config> --dry-run` to confirm expected actor backfill counts and zero unexpected `GatewayUsageDaily` drift, then run live `jennah gateway reconcile-usage` and verify `--dry-run` reports `days_changed=0`.

## Workflow follow-up

- Archive the change in `alphauslabs/jennah` after implementation and review are complete.
- Verify the archived specs (`gateway-governance`, `gateway-mcp-reads`, and `web-console`).
