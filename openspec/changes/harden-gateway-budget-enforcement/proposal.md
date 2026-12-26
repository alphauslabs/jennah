# Proposal

## Why

The 2026-12-26 OSS review highlighted that Jennah's `ext_authz` budget check compares requests only against persisted post-hoc OTLP usage. Even after updating the README and docs to describe budgets accurately as post-usage spend caps, two practical enforcement gaps remain: multi-node fleets wait up to `PolicyCacheTTL` (default 5 seconds) to learn about usage recorded on another node (plus optional Cloud Spanner bounded-staleness lag), and Jennah has no built-in way to detect when a gateway stops exporting OTLP spans or drops them during persistence.

## What Changes

- **Explicit non-goal (no admission-time DB reservations):** Document the architectural decision to exclude synchronous DB-backed cost reservations and permanent billing of expired reservations from this change, because VPC prompt-residency mode hides prompt bodies and `max_tokens`, synchronous writes add hot-path latency and contention across PostgreSQL, YugabyteDB, and Cloud Spanner, and permanently charging expired reservations turns upstream errors or cancellations into self-inflicted lockouts.
- **Threshold-based cross-node usage invalidation and strong reads near cap:**
  - Add `GatewayInvalidateUsage = "usage"` to `CtrlBroadcastGatewayInvalidate` (`jennah/fleet/broadcast.go` and `jennah/fleet/gatewaysync.go`). Unknown kinds are already ignored cleanly by `doBroadcastGatewayInvalidate`, preserving `N / N-1` rolling-upgrade compatibility.
  - When `OTLPReceiver` persists usage for an enterprise that has any enabled budget at or above a configurable high-water threshold (default 80% utilization, or newly exhausted), publish a per-enterprise debounced/coalesced `GatewayInvalidateUsage` broadcast (for example, 250ms to 500ms) so peer nodes refresh promptly instead of waiting up to `PolicyCacheTTL`.
  - Bypass Cloud Spanner bounded-staleness `ListBudgetUsageHot` and use strong `ListBudgetUsage` when an enterprise's cached usage is at or above the high-water threshold, or immediately after a usage invalidation.
- **OTLP telemetry-gap detection and observability:**
  - Track per-enterprise and per-gateway-token rolling counters comparing `ext_authz` allowed LLM calls against ingested OTLP LLM spans and OTLP persistence failures (`RecordEvent` / `RecordBudgetUsage` errors).
  - Emit structured warning logs, counters/metrics, and an optional operator-configurable alert hook (warn-only by default, with an explicit config knob for operators who later opt into fail-closed behavior on prolonged silence) when a gateway exceeds a minimum sample of allowed LLM calls within a rolling window (default 5 minutes) with zero or sharply lagging OTLP spans.
- **Additive configuration:** Expose optional, additive `gateway.*` YAML settings (`budgetHighWaterRatio`, `budgetInvalidationDebounce`, `telemetryGapWindow`, `telemetryGapMinCalls`, and `telemetryGapAction`) with safe defaults so existing configs continue to work unchanged.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-governance`: Add threshold-based cross-node budget usage invalidation, strong usage reads near or above budget exhaustion, and rolling OTLP telemetry-gap detection across `ext_authz` and `OTLPReceiver`.

## Impact

- **Affected packages and files in `alphauslabs/jennah`:**
  - `jennah/fleet/broadcast.go`, `jennah/fleet/gatewaysync.go`, and `jennah/fleet/broadcast_compat_test.go`.
  - `jennah/app/config.go` and `jennah/subcmds/run.go`.
  - `pkg/gateway/extauthz.go`, `pkg/gateway/otlp.go`, a new focused telemetry-gap tracker in `pkg/gateway/`, and unit tests.
  - `docs/docs/gateway.md` (document high-water invalidation and telemetry-gap configuration once implemented).
- **Schema and API impact:** No DDL or protobuf changes required.
- **Rolling-upgrade compatibility:** Cluster broadcast payloads and YAML config keys are strictly additive and `N / N-1` safe.
