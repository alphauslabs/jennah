# Tasks

## 1. Fleet Broadcast Kind for Usage Invalidation

- [ ] 1.1 Add `GatewayInvalidateUsage = "usage"` to `jennah/fleet/broadcast.go` and handle it in `doBroadcastGatewayInvalidate` by calling a usage-only strong-reload invalidation hook on `appdata.GatewayServer` (requiring `enterpriseId` and leaving config and price caches untouched); extend `jennah/fleet/broadcast_compat_test.go` to cover valid `"usage"`, missing `enterpriseId`, nil `GatewayServer`, and unknown-kind forward compatibility, and verify `go test ./jennah/fleet/...` passes.

## 2. High-Water Usage Invalidation and Strong Reads Near Cap

- [ ] 2.1 Add additive gateway config fields `budgetHighWaterRatio` (default `0.8`, range `(0, 1]`) and `budgetInvalidationDebounce` (default `300ms`) in `jennah/app/config.go` with startup validation rejecting invalid values, and verify `go test ./jennah/app/...` passes.
- [ ] 2.2 Add high-water tracking and `InvalidateEnterpriseUsageStrong(enterpriseID)` in `pkg/gateway/extauthz.go` so enterprises at or above `budgetHighWaterRatio` (or freshly invalidated via peer `"usage"` broadcast) bypass `hotStoreReader.ListBudgetUsageHot` and call `ListBudgetUsage` strongly; add unit tests in `pkg/gateway/cache_test.go` confirming strong reads near/above threshold and hot reads below threshold, and verify `go test ./pkg/gateway/...` passes.
- [ ] 2.3 Add per-enterprise debounced high-water broadcast logic (with a one-time immediate bypass when transitioning from `<100%` to `>=100%` utilization) wired in `jennah/subcmds/run.go` from `OTLPReceiver.OnUsageUpdated` to `fleet.PublishGatewayInvalidation`; add unit tests verifying coalescing during bursts, zero broadcasts below threshold, and immediate exhaustion broadcast.

## 3. Rolling OTLP Telemetry-Gap Detection

- [ ] 3.1 Add additive config fields `telemetryGapWindow` (default `5m`), `telemetryGapMinCalls` (default `20`), and `telemetryGapAction` (default `"warn"`, allowing `"warn"` or `"deny"`) in `jennah/app/config.go` with startup validation, and verify `go test ./jennah/app/...` passes.
- [ ] 3.2 Implement a bounded-LRU rolling window telemetry-gap tracker in `pkg/gateway/` tracking per `(enterpriseID, gatewayTokenID)` allowed LLM calls, newly ingested OTLP LLM spans, duplicate spans, and OTLP persistence errors, emitting rate-limited structured warning logs and incrementing gap counters; add unit tests covering silent gateway detection, healthy traffic, persistence errors, LRU eviction safety, and warn-only vs. optional fail-closed (`503 telemetry_unavailable`) behavior.
- [ ] 3.3 Wire the telemetry-gap tracker into `ext_authz` (`pkg/gateway/extauthz.go`), `OTLPReceiver` (`pkg/gateway/otlp.go`), and `jennah/subcmds/run.go`, verifying `go test ./pkg/gateway/... ./jennah/...` passes with non-LLM MCP requests unaffected by `telemetryGapAction: "deny"`.

## 4. Documentation and Integration Checks

- [ ] 4.1 Update `docs/docs/gateway.md` to document `budgetHighWaterRatio`, `budgetInvalidationDebounce`, `telemetryGapWindow`, `telemetryGapMinCalls`, `telemetryGapAction`, the explicit non-goal on admission-time reservations, and the multi-node sticky-routing caveat for `telemetryGapAction: "deny"`; verify `make docs` succeeds cleanly.
- [ ] 4.2 Run `make`, `CGO_ENABLED=0 go test -count=1 ./...`, and confirm `jennah/fleet/broadcast_compat_test.go` passes under `N / N-1` payload compatibility rules.

## Workflow follow-up

- Run `openspec validate "harden-gateway-budget-enforcement" --strict` before opening the implementation PR.
- Archive the change after implementation and review are satisfied.
