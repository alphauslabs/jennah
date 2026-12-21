# Proposal

## Why

Once `aws-spend-guardrail` exempts `ai.gateway_callers` from `unmeasured_call` (in `add-ai-gateway-callers`), streamed Bedrock `Messages` and `ChatCompletions` calls routed through `jennah-agentgateway` count as `$0` in CloudTrail-based guardrail totals, even though Jennah's Agent Gateway records their exact input, output, cached token, and USD spend inline. Operators also have no cross-link in the Jennah Web Console between gateway-governed AWS accounts on the **AWS Spend Guardrail** page and their corresponding remote gateways on the **Agent gateway** page.

## What Changes

- Add an additive, read-only per-gateway-token spend summary RPC (`GetGatewayTokenSpend` or an additive `gateway_token_id` filter on `GetGatewayUsage`) in `jennah.gateway.v1.GatewayService` returning exact rolling-hour, current UTC day, and current UTC month `usd_micros`, token counts, and request counts for a specified `gateway_token_id`, gated by `gateway.events:read`.
- Implement the query across both PostgreSQL and Cloud Spanner storage backends with strict enterprise scoping (returning `NotFound` for unknown or cross-enterprise token IDs) and dual-storage conformance tests.
- Define the companion `aws-spend-guardrail` reconciliation contract: optional mapping from an `ai.gateway_callers` role to a Jennah `gateway_token_id`, where the guard polls Jennah on its 5-minute cycle, sums `(gateway USD spend + non-gateway CloudTrail USD spend)` against account hourly, daily, and monthly caps while skipping CloudTrail pricing for mapped gateway callers (preventing double-counting), and degrades cleanly to local CloudTrail and AWS Budgets when Jennah is unreachable.
- Update the Jennah Web Console (`app/`) so AWS accounts on the **AWS Spend Guardrail** view that reference a `gateway_token_id` link directly to `/` (**Agent gateway**) filtered to that remote gateway and show its inline spend summary.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-governance`: Expose read-only per-gateway-token rolling-hour, UTC-day, and UTC-month spend summaries gated by `gateway.events:read` across PostgreSQL and Cloud Spanner.
- `web-console`: Cross-link gateway-governed AWS accounts on the **AWS Spend Guardrail** page with their matching remote gateway view and inline spend summary on `/`.

## Impact

- Affected repos and components:
  - `alphauslabs/jennah-api`: additive protobuf request/response field or RPC on `jennah.gateway.v1.GatewayService`.
  - `alphauslabs/jennah`: gateway store query methods in PostgreSQL and Cloud Spanner, service handler with `gateway.events:read` RBAC check, dual-storage conformance tests, and Web Console (`app/`) cross-link updates.
  - `alphauslabs/aws-spend-guardrail`: companion config field mapping `ai.gateway_callers` entries to `gateway_token_id`, 5-minute polling client using the existing reader key (granted `gateway.events:read`), and deduplication against CloudTrail spend.
- Rolling-upgrade compatibility: all protobuf and schema changes are additive (`N / N-1` safe).
- Out of scope: making `aws-spend-guardrail`'s offline SCP enforcement depend synchronously on Jennah availability.
