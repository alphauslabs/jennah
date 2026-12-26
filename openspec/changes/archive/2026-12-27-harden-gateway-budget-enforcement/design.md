# Design

## Context

See `proposal.md` for motivation and scope. Current behavior in `alphauslabs/jennah`:
- `ext_authz` (`pkg/gateway/extauthz.go`) caches budget usage per enterprise for `PolicyCacheTTL` (default 5 seconds) and uses `ListBudgetUsageHot` (Cloud Spanner bounded-staleness read when configured) on cache misses.
- `jennah/subcmds/run.go` wires `OTLPReceiver`'s `OnUsageUpdated` callback only to local `gwSrv.InvalidateEnterpriseUsage`; peer nodes do not receive usage invalidations over `CTRL_BROADCAST_GATEWAY_INVALIDATE` (`jennah/fleet/broadcast.go`).
- `doBroadcastGatewayInvalidate` already ignores unknown `kind` values with a warning and returns `nil`, making new invalidation kinds `N / N-1` safe.
- `OTLPReceiver.Export` (`pkg/gateway/otlp.go`) logs persistence failures and returns `PartialSuccess`, but nothing compares allowed LLM calls against ingested OTLP spans over time.

## Goals / Non-Goals

**Goals:**
- Shrink multi-node overshoot lag near and above budget exhaustion without introducing cluster-wide broadcast storms during normal traffic.
- Eliminate bounded-staleness read lag once an enterprise is near or above any enabled budget cap.
- Surface silent telemetry loss (dropped spans, broken OTLP exporters, or storage write failures) per enterprise and per gateway token with structured warnings and optional operator-chosen fail-closed enforcement.

**Non-Goals (and explicit decision on admission-time reservations):**
- **Admission-time DB-backed budget reservations and permanent billing of expired reservations are explicitly excluded.** Reasons:
  1. In VPC prompt-residency mode (`jennah.request_source=metadata`), `ext_authz` sees only `{body, model, jsonrpc, method, tool}`, not prompt text, prompt length, or `max_tokens`.
  2. Synchronous reservation writes on every allowed LLM `ext_authz` check turn a read-only, heavily cached hot path into a write-heavy transaction, adding tail latency and hot-row contention across PostgreSQL, YugabyteDB, and Cloud Spanner.
  3. Requiring span-level correlation IDs adds coupling to every `agentgateway.yaml` `tracing.attributes` config.
  4. Permanently charging expired reservations converts upstream `5xx` errors, client cancellations, and transient telemetry hiccups into self-inflicted budget exhaustion.
  - **Revisit condition:** A separate future spec (for example, per-budget max in-flight concurrency or opt-in admission reservations for non-residency routes) may be considered only if users demonstrate workloads that require strict sub-dollar hard caps despite those trade-offs.
- No database DDL changes or protobuf/API changes.

## Decisions

### 1. Threshold-based, debounced `GatewayInvalidateUsage` broadcast
- **Constant:** Add `GatewayInvalidateUsage = "usage"` in `jennah/fleet/broadcast.go`.
- **Trigger:** After `OTLPReceiver` persists usage for an enterprise, evaluate the enterprise's cached (or freshly loaded) enabled budgets against current usage. Publish `GatewayInvalidateUsage` only if at least one enabled token or USD budget is at or above `budgetHighWaterRatio` (default `0.8`, configurable in `(0, 1]`).
- **Debouncing:** Maintain a per-enterprise timer/last-sent timestamp (`budgetInvalidationDebounce`, default `300ms`). Repeated spans during a burst coalesce into at most one broadcast per debounce window, except when a budget transitions from below 100% to exhausted (`>= 100%`), which bypasses the debounce once so exhaustion propagates immediately.
- **Alternative considered:** Broadcasting on every OTLP span. Rejected because it creates `O(spans * peers)` broadcast traffic on high-throughput enterprises even when budgets are at 1% utilization.

### 2. Strong usage reads when near cap or after invalidation
- **Mechanism:** Track a short-lived `forceStrongUsage` flag (or TTL map entry) per enterprise inside `pkg/gateway/extauthz.go`, set whenever:
  - A loaded budget snapshot shows any enabled budget at or above `budgetHighWaterRatio`.
  - `InvalidateEnterpriseUsage` is called with `strong = true` (or from a peer `"usage"` broadcast).
- When set, `loadEnterpriseUsage` calls `s.cfg.Store.ListBudgetUsage` instead of `hotStoreReader.ListBudgetUsageHot`.
- **Alternative considered:** Always reading strongly for all budget checks. Rejected because it increases Spanner tail latency for enterprises nowhere near their caps.

### 3. In-memory rolling telemetry-gap tracker
- **Scope:** Track per `(enterpriseID, gatewayTokenID)` rolling buckets (for example, 10-second or 30-second ring-buffer slots spanning `telemetryGapWindow`, default `5m`) inside a bounded LRU (`defaultEnterpriseCacheSize` style) in `pkg/gateway/`.
- **Counters tracked:**
  - `allowedLLMCalls`: incremented in `ext_authz` when an LLM request (`info.Model != ""`) is allowed.
  - `ingestedLLMSpans`: incremented in `OTLPReceiver.Export` when a span with `ev.Model != ""` (or token counts > 0) is recorded (including duplicates? No: count newly persisted spans and separately track duplicates so retries do not mask silence).
  - `otlpPersistErrors`: incremented when `OTLPReceiver.Export` fails pricing lookup, `RecordEvent`, or `RecordBudgetUsage`.
- **Gap evaluation:** Emit a structured warning log (rate-limited per `(enterpriseID, gatewayTokenID)` to avoid log spam) and increment an exposed counter when `allowedLLMCalls >= telemetryGapMinCalls` (default `20`) within `telemetryGapWindow` and either `ingestedLLMSpans == 0` or `otlpPersistErrors > 0`.
- **Optional fail-closed mode:** `telemetryGapAction` defaults to `"warn"`. When set explicitly to `"deny"`, `ext_authz` refuses new LLM calls from a gateway token that has remained at `allowedLLMCalls >= telemetryGapMinCalls` with `ingestedLLMSpans == 0` across the full window, returning HTTP `503` (`telemetry_unavailable`). Non-LLM MCP calls are unaffected.
- **Alternative considered:** Persisting telemetry-gap state in the database. Rejected because DB writes per allowed call recreate the hot-path contention this design avoids, and per-node observation matches each node's local traffic view (for multi-node fleets where `ext_authz` and OTLP may land on different nodes, the warning log clearly notes that check traffic is per-node; operators using `"deny"` should route OTLP from each gateway to the same control-plane deployment or tune `telemetryGapWindow`).

### 4. Multi-node caveat for `telemetryGapAction: "deny"`
- Because `ext_authz` and OTLP may hit different nodes behind a load balancer, a single node could observe `ext_authz` allows while another node receives the OTLP spans. Therefore:
  - Keep `"warn"` as the default.
  - Optionally document that `"deny"` is safe only when a node receives both `ext_authz` and OTLP for a given gateway (for example, single-node deployments or session-pinned gRPC routing).

### 5. Additive configuration keys (`jennah/app/config.go`)
- `gateway.budgetHighWaterRatio` (`float64`, default `0.8`, must be in `(0, 1]`).
- `gateway.budgetInvalidationDebounce` (`duration`, default `300ms`).
- `gateway.telemetryGapWindow` (`duration`, default `5m`).
- `gateway.telemetryGapMinCalls` (`int`, default `20`).
- `gateway.telemetryGapAction` (`"warn"` default or `"deny"`).
- Invalid values fail startup with an error naming the setting, matching `gateway.failureMode`.

## Risks / Trade-offs

- **Load-balanced OTLP landing on a different node than `ext_authz`** -> Mitigation: default `telemetryGapAction` to `"warn"`, log clearly that counts are node-local, and document the single-node/sticky-routing precondition for `"deny"`.
- **Burst of spans triggering frequent broadcasts near 80%** -> Mitigation: per-enterprise debounce timer (`300ms` default) coalesces broadcasts, with a single immediate bypass on the `<100% -> >=100%` transition.
- **Bounded LRU eviction under many tenants** -> Mitigation: evicting cold tenants simply resets their gap window safely without failing requests.

## Migration Plan

1. Implement `GatewayInvalidateUsage` and compatibility tests in `jennah/fleet/`.
2. Implement strong-read-on-high-water and debounced invalidation wiring in `pkg/gateway/` and `jennah/subcmds/run.go`.
3. Implement the telemetry-gap tracker and additive YAML config fields in `pkg/gateway/` and `jennah/app/config.go`.
4. Update `docs/docs/gateway.md` to document the new settings and the multi-node caveat for `telemetryGapAction: "deny"`.
5. No `jennah migrate` step required; deploy via standard rolling upgrade.
