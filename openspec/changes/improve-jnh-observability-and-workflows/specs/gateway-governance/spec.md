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
`jnh gateway usage` SHALL include `errorRequests`, `inputTokens`, `outputTokens`, and `cachedTokens` in its summary view. In table mode (without a projection), it SHALL render `BY MODEL` (`by_model`) and `BY KEY` (`by_key`) breakdown tables below the summary when non-empty. In `-o ndjson`, it SHALL emit a `"usage"` record without nested slices, followed by `"modelUsage"` and `"keyUsage"` records. `-o json` SHALL return `GetGatewayUsageResponse` verbatim.

#### Scenario: Usage shows token splits and breakdowns in table mode
- **WHEN** a caller runs `jnh gateway usage` and the response contains `error_requests`, token splits, `by_model`, and `by_key`
- **THEN** table output displays the summary with error count and input/output/cached tokens, followed by `BY MODEL` and `BY KEY` tables

#### Scenario: Usage streams separate NDJSON records without duplication
- **WHEN** a caller runs `jnh gateway usage -o ndjson`
- **THEN** the stream emits a `"usage"` record with `byModel` and `byKey` omitted, followed by one `"modelUsage"` record per model and one `"keyUsage"` record per key
