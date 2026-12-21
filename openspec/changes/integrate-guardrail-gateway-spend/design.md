# Design

## Context

Today, `aws-spend-guardrail` polls Jennah every 5 minutes using a least-privilege reader API key. Meanwhile, Jennah's Agent Gateway stores every allowed LLM event (with `gateway_token_id`, exact token counts, cache read/write counts, and `usd_micros`) in `gateway_events` across both PostgreSQL and Cloud Spanner.

When `aws-spend-guardrail` exempts `ai.gateway_callers` from `unmeasured_call` (`add-ai-gateway-callers`), streamed Bedrock `Messages` and `ChatCompletions` calls routed through `jennah-agentgateway` no longer trigger cutoffs, but their USD spend is missing from CloudTrail. Exposing a lightweight read-only per-token spend summary in Jennah lets `aws-spend-guardrail` reconcile exact gateway spend against its hourly, daily, and monthly account caps without double-counting or sacrificing offline enforcement.

## Goals / Non-Goals

**Goals:**
- Provide an additive, RBAC-gated (`gateway.events:read`), dual-storage query for rolling-1h, UTC-day, and UTC-month spend by `gateway_token_id`.
- Define a deterministic, deduplicated reconciliation rule for `aws-spend-guardrail` that degrades gracefully when Jennah is unreachable.
- Cross-link gateway-governed AWS accounts and remote gateways in the Jennah Web Console (`app/`).
- Preserve `N / N-1` rolling-upgrade compatibility (additive proto/API changes, no destructive DDL).

**Non-Goals:**
- Making `aws-spend-guardrail`'s SCP cutoffs depend synchronously on Jennah.
- Changing how `agentgateway` sends `ext_authz` or OTLP telemetry.

## Decisions

### 1. Additive RPC vs extending `GetGatewayUsage`
Add an optional `gateway_token_id` field (new protobuf field number, preserving wire compatibility) to `GetGatewayUsage` OR introduce `GetGatewayTokenSpend(gateway_token_id)` returning three fixed windows (`last_hour`, `utc_day`, `utc_month`). A dedicated `GetGatewayTokenSpend` RPC keeps `GetGatewayUsage`'s existing window semantics untouched and returns all three guardrail cap windows in one round trip. Final proto naming will be confirmed in `alphauslabs/jennah-api` before implementation.

### 2. Dual-storage query bounds and indexing
Query `gateway_events` filtered by `enterprise_id = @ent AND gateway_token_id = @tok AND occurred_at >= @month_start` (with `outcome = 'allow'` or `pricing_status != 'na'`), computing `last_hour`, `utc_day`, and `utc_month` aggregates in one scan. Verify both PostgreSQL and Cloud Spanner execution plans against the existing `(enterprise_id, occurred_at DESC)` index; if a busy token makes a month scan slow, add an additive composite index `(enterprise_id, gateway_token_id, occurred_at DESC)` or reuse the rollup strategy from `add-gateway-all-time-usage`.

### 3. Least-privilege reader key scope
Grant `gateway.events:read` to `aws-spend-guardrail`'s reader API key (no `gateway.policies:manage`, no `gateway.budgets:manage`). Return `NotFound` when `gateway_token_id` does not exist in the caller's active enterprise so token existence cannot leak across enterprises.

### 4. Companion `aws-spend-guardrail` deduplication contract
In `aws-spend-guardrail` (separate companion change once this RPC ships):
- Allow mapping an `ai.gateway_callers` role ARN to a Jennah `gateway_token_id` (for example `ai.gateway_sources`).
- For a mapped gateway role, skip CloudTrail USD pricing (preventing double-counting) and record the gateway's exact `last_hour`, `utc_day`, and `utc_month` `usd_micros` fetched during the 5-minute pull.
- Evaluate caps against `(non-gateway CloudTrail USD + mapped gateway USD)`.
- If Jennah is unreachable, retain the last fetched gateway spend values for the active window (never reset to zero mid-window) and continue enforcing local CloudTrail and AWS Budgets offline.
- Include the linked `gateway_token_id` values in the guardrail `heartbeat` event so the console can cross-link automatically.

### 5. Web Console cross-link
In `app/`, read linked `gateway_token_id` entries from the guardrail heartbeat payload (when present). For each linked account, render the resolved gateway name and a link to `/?gateway=<token_id>` (matching the existing remote gateway filter on `/`). Guard spend fetches with `gateway.events:read` so viewers lacking that permission see no errors.

## Risks / Trade-offs

- **Risk:** Clock skew or a 5-minute polling interval could delay a guardrail cutoff for gateway traffic by up to 5 minutes compared with inline gateway budgets.
  - **Mitigation:** Recommend setting inline `jnh gateway budgets` equal to or slightly below the guardrail caps for immediate real-time blocking, with guardrail acting as the account-wide backstop across gateway and non-gateway callers.
- **Risk:** Month-to-date `gateway_events` scans on very high-volume gateways could add Spanner CPU load.
  - **Mitigation:** Coordinate with the rollup tables proposed in `add-gateway-all-time-usage`, and bound polling to once every 5 minutes per payer org.
- **Risk:** A stale gateway token ID in guardrail config after token rotation would stop spend updates.
  - **Mitigation:** Emit an alert and inbox event in `aws-spend-guardrail` when Jennah returns `NotFound` for a configured `gateway_token_id`.
