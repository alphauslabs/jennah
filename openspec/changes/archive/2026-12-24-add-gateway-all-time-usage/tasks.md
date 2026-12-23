# Tasks

## 1. Upstream Proto and SDK (`alphauslabs/jennah-api`)

- [x] 1.1 Add `bool all_time = 3;` to `GetGatewayUsageRequest` in `alphauslabs/jennah-api` (`jennah/gateway/v1/gateway.proto`), regenerate bindings, release `jennah-sdk-go`, and verify `buf` / proto checks pass.
- [x] 1.2 Bump `github.com/alphauslabs/jennah-sdk-go` in `alphauslabs/jennah/go.mod` (`go mod tidy`) and verify `GetGatewayUsageRequest.GetAllTime()` compiles cleanly.

## 2. Schema and Inventory

- [x] 2.1 Add `GatewayUsageDaily` (`CREATE TABLE IF NOT EXISTS`, no row deletion policy) to `pkg/gatewaystore/ddl.go`, add `gateway_usage_daily` to `pkg/gatewaystore/postgres/ddl.go`, and register `GatewayUsageDaily` in `pkg/gatewaystore/inventory.go`. Verify `go test ./jennah/subcmds -run 'TestDDL|TestControlPlaneInventory'` passes (including `ddlguard_test.go`).

## 3. Storage Backend and Conformance

- [x] 3.1 Add `isAdmissionOnlyAllow`, `ReconcileUsageOptions`, `ReconcileUsageResult`, `GetUsageAllTime`, and `ReconcileUsageDays` to `pkg/gatewaystore/backend.go`, and implement atomic daily-rollup updates in `RecordEvent` (post-dedup, skipping admission-only allow rows) and `RecordBudgetUsage` (when audit storage is paused) plus `GetUsageAllTime` and `ReconcileUsageDays` on Cloud Spanner (`pkg/gatewaystore/store.go`). Verify Spanner unit and emulator conformance tests pass.
- [x] 3.2 Implement matching daily-rollup updates in `RecordEvent` and `RecordBudgetUsage` plus `GetUsageAllTime` and `ReconcileUsageDays` on PostgreSQL (`pkg/gatewaystore/postgres/events.go`). Verify PostgreSQL conformance tests pass.
- [x] 3.3 Extend `pkg/gatewaystore/conformance/conformance.go` with tests covering: atomic increment on allowed/denied/error/unpriced events, trace/span retry deduplication, admission-only allow exclusion, paused-storage `RecordBudgetUsage` rollup increments, survival past `SweepExpiredEvents`, `GetUsageAllTime` parity (`by_model` with `has_unpriced` and `by_key`), and idempotent `ReconcileUsageDays` (including `--dry-run` leaving rows untouched and preserving days outside the target range). Verify both Spanner emulator and PostgreSQL conformance suites pass.

## 4. Control-Plane RPC and Reconcile CLI

- [x] 4.1 Update `GetGatewayUsage` in `jennah/services/gateway.go` to reject `all_time = true` combined with `since` or `until` as `InvalidArgument`, delegate `all_time = true` to `st.GetUsageAllTime`, and leave omitted `all_time` behavior unchanged. Update fake store implementations and add unit tests in `jennah/services/gateway_test.go`; verify `go test ./jennah/services/...` passes.
- [x] 4.2 Add `jennah gateway reconcile-usage` in `jennah/subcmds/` supporting `--config`, `--enterprise` (optional), `--since`, `--until` (UTC dates), and `--dry-run`, printing per-day diff summaries and warning about paused-storage days and already-expired events. Add command tests and verify `go test ./jennah/subcmds/...` and `make` pass.

## 5. `jnh` CLI

- [x] 5.1 Add `--all` to `jnh gateway usage` in `jnh/subcmds/gateway.go`, rejecting `--all` combined with `--since` or `--until` locally before issuing the request, and sending `allTime = true` otherwise. Add unit tests covering flag validation and query serialization, and verify `go test ./jnh/...` passes.

## 6. Web Console (`app/`)

- [x] 6.1 Extend `GatewayWindowRange` with `"all"` in `app/src/lib/gateway.ts`, update `backend.getGatewayUsage` in `app/src/lib/backend.ts` to accept `allTime?: boolean`, and update `app/src/app/api/gateway/usage/route.ts` to forward `allTime=true` when requested.
- [x] 6.2 Add the `All` button alongside `24h`, `7d`, `30d`, and `90d` in `app/src/components/AgentGateway.tsx`, titling the model breakdown `Top models (all time)` when `All` is selected. Add unit tests in `app/src/lib/gateway.test.ts` (and route/BFF tests), and verify `npm test && npx tsc --noEmit && npm run build` pass in `app/`.

## 7. Documentation and Rollout Verification

- [x] 7.1 Document `jnh gateway usage --all`, the `All` console window, and the `jennah gateway reconcile-usage` backfill/drift-check workflow (including the paused-storage caveat) in `docs/docs/gateway.md` and `docs/docs/self-hosting.md`. Verify `zensical build --clean --strict` passes in `docs/`.
- [x] 7.2 Run `go test -p 1 -count=1 ./...` and `make` from repo root, confirming clean build and passing unit, guard, and storage conformance tests.

## Workflow follow-up

- Bump `github.com/alphauslabs/jennah` and `github.com/alphauslabs/jennah-sdk-go` in `jennah-enterprise`, run `jennah migrate` before cutting the `v*` tag, roll out `jennah-mig`, run `jennah gateway reconcile-usage --dry-run` and then live backfill across retained UTC days, and deploy `app-v*` once the server rollout completes.
- Archive `add-gateway-all-time-usage` after review and rollout verification.
