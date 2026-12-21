# Tasks

## 1. API contract (`alphauslabs/jennah-api`)

- [ ] 1.1 Add the read-only per-gateway-token rolling-1h, UTC-day, and UTC-month spend summary RPC (or additive `gateway_token_id` filter) to `jennah.gateway.v1.GatewayService` with `gateway.events:read` authorization metadata.
- [ ] 1.2 Regenerate Go SDK (`github.com/alphauslabs/jennah-sdk-go`) and pin the new version in `jennah/go.mod`.

## 2. Backend and dual-storage conformance (`alphauslabs/jennah`)

- [ ] 2.1 Implement the per-gateway-token spend summary query in both PostgreSQL and Cloud Spanner `GatewayStore` backends, strictly scoped to the caller's active enterprise and returning `NotFound` for unknown or cross-enterprise token IDs.
- [ ] 2.2 Verify query plans on both backends; add an additive index or leverage `add-gateway-all-time-usage` rollups if needed for month-to-date scan latency.
- [ ] 2.3 Wire the RPC handler in `jennah` with `gateway.events:read` RBAC enforcement (allowing read-only API keys without granting mutation permissions) and expose the matching REST route via `jennah-proxy` if needed.
- [ ] 2.4 Add PostgreSQL and Spanner dual-storage conformance tests covering rolling-1h, UTC-day, and UTC-month boundaries, unpriced events, cross-enterprise `NotFound`, and `PermissionDenied` without `gateway.events:read`.

## 3. Web Console cross-linking (`alphauslabs/jennah/app`)

- [ ] 3.1 Update the **AWS Spend Guardrail** view in `app/` to read linked `gateway_token_id` entries from heartbeat data and render a link to `/` filtered to that remote gateway alongside its inline spend summary when the viewer holds `gateway.events:read`.
- [ ] 3.2 Ensure `/` accepts a `gateway` query parameter (or existing filter state) to pre-select the linked remote gateway.
- [ ] 3.3 Add unit tests covering linked accounts, unlinked accounts, and viewers lacking `gateway.events:read`.

## 4. Companion guardrail integration (`alphauslabs/aws-spend-guardrail`)

- [ ] 4.1 Add optional mapping from `ai.gateway_callers` role ARNs to Jennah `gateway_token_id` values, poll the new read-only RPC during the 5-minute pull using the reader key (with `gateway.events:read`), and alert on `NotFound`.
- [ ] 4.2 Skip CloudTrail USD pricing for mapped gateway callers to prevent double-counting, sum `(non-gateway CloudTrail USD + gateway USD)` against caps, and retain last-known gateway spend during Jennah outages.
- [ ] 4.3 Emit linked `gateway_token_id` values in the guardrail `heartbeat` event and update docs for both repos.
