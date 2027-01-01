# Spec Delta

## ADDED Requirements

### Requirement: Gateway CLI status displays event quota, pause, and redaction state
`jnh gateway status` SHALL display `monthlyGatewayEvents` (`<used> / <limit>` when a positive limit applies, or `<used>` when used is positive and limit is zero; omitted when both are zero), `auditStoragePaused` (when paused), and `bodyRedactionActive` alongside its existing status fields. Structured formats SHALL preserve the full `GetGatewayStatusResponse` verbatim.

#### Scenario: Status shows monthly event quota and paused storage
- **WHEN** a caller runs `jnh gateway status` and the server returns `monthly_gateway_events_used: 1000`, `monthly_gateway_events_limit: 1000`, and `audit_storage_paused: true`
- **THEN** the table output displays `1000 / 1000` for monthly gateway events, indicates audit storage is paused, and shows body redaction status

#### Scenario: Status omits unused quota fields when unmetered
- **WHEN** `monthly_gateway_events_limit` is `0`, `monthly_gateway_events_used` is `0`, and `audit_storage_paused` is `false`
- **THEN** the table omits the empty quota and pause columns while still showing body redaction status

### Requirement: Gateway CLI usage displays token splits, errors, and model and key breakdowns
In default summary mode (when none of `--by-user`, `--daily`, or `--monthly` is set), `jnh gateway usage` SHALL include `errorRequests`, `inputTokens`, `outputTokens`, and `cachedTokens` in its summary view. In table mode (without a projection), it SHALL render `TOP CALLERS` (`by_key`) above `TOP MODELS` (`by_model`) breakdown tables below the summary when non-empty, with matching metric columns (`REQUESTS`, `INPUT TOKENS`, `OUTPUT TOKENS`, `ESTIMATED USD`, and `UNPRICED`). In table mode, `TOP CALLERS` SHALL perform a best-effort API key lookup to show the key label (with ` (revoked)` when revoked), falling back silently to `keyId` when the lookup is unpermitted or the key is missing. A `--top` flag (default `10`, `0` for all) SHALL limit breakdown rows in table mode only. In `-o ndjson` (without a projection), it SHALL emit all entries as a `"usage"` record with nested breakdown slices omitted, followed by `"keyUsage"`, `"modelUsage"`, and (when present) `"gatewayUsage"`, `"actorUsage"`, and `"userUsage"` records. `-o json` SHALL return `GetGatewayUsageResponse` verbatim.

#### Scenario: Usage shows token splits and aligned Top callers and Top models tables
- **WHEN** a caller runs `jnh gateway usage` in default summary mode (without `--by-user`, `--daily`, or `--monthly`) and the response contains `error_requests`, token splits, `by_key`, and `by_model`
- **THEN** table output displays the summary with error count and input/output/cached tokens, followed by `TOP CALLERS` above `TOP MODELS`, each showing `REQUESTS`, `INPUT TOKENS`, `OUTPUT TOKENS`, `ESTIMATED USD`, and `UNPRICED`, capped at `--top` rows (default `10`; `0` for all)

#### Scenario: Top callers resolves API key labels and falls back on missing permissions
- **WHEN** `jnh gateway usage` renders `TOP CALLERS` in table mode
- **THEN** known API keys display their label (with ` (revoked)` if revoked), and if listing API keys is unpermitted or omits a key ID, the raw `keyId` is shown without failing the command

#### Scenario: Usage streams separate NDJSON records without duplication
- **WHEN** a caller runs `jnh gateway usage -o ndjson` in default summary mode (without `--by-user`, `--daily`, or `--monthly`)
- **THEN** the stream emits a `"usage"` record with nested breakdown slices omitted, followed by all `"keyUsage"`, `"modelUsage"`, `"gatewayUsage"`, `"actorUsage"`, and `"userUsage"` records
