# Spec Delta

## MODIFIED Requirements

### Requirement: Gateway usage analytics and audit event tools
The MCP surface SHALL expose `get_gateway_usage` and `list_gateway_events`, authorized by `gateway.events:read`.
- `get_gateway_usage` SHALL accept optional `allTime` (boolean), RFC 3339 `since` and `until`, and optional `top` (integer, default `20`, max `100`, bounding `byKey`, `byActor`, and `byModel`). It SHALL refuse `allTime: true` combined with `since` or `until`, and SHALL refuse malformed RFC 3339 timestamps locally before calling the backend. It SHALL return window bounds (`since`, `until`, and `allTime`), totals (`totalRequests`, `allowedRequests`, `deniedRequests`, `errorRequests`, `unpricedRequests`, `inputTokens`, `outputTokens`, `cachedTokens`, `totalTokens`, `usdMicros`, and formatted `usd`), `byKey`, `byActor` (each entry containing `actorId`, `authType`, `requestCount`, `inputTokens`, `outputTokens`, `cachedTokens`, `cacheWriteTokens`, `totalTokens`, `usdMicros`, formatted `usd`, and `hasUnpriced`), and `byModel` breakdowns (each with exact `usdMicros` and formatted `usd`), plus `moreKeys`, `moreActors`, and `moreModels` flags when truncated by `top`.
- `list_gateway_events` SHALL accept optional `outcome` (`allow`, `deny`, or `error`), `model`, `mcpTool`, `keyId`, `gatewayTokenId`, RFC 3339 `since` and `until`, `limit` (integer, default `20`, max `100`), and `pageToken`. It SHALL refuse invalid `outcome` values or malformed RFC 3339 timestamps locally before calling the backend. It SHALL return newest-first events (including `eventId`, `occurredAt`, `traceId`, `spanId`, `actorId`, `authType`, `keyId`, `role`, `method`, `path`, `model`, `mcpMethod`, `mcpTool`, `policyId`, `outcome`, `reason`, `httpStatus`, `latencyMs`, `inputTokens`, `outputTokens`, `cachedTokens`, `usdMicros`, formatted `usd`, `pricingStatus`, `captureDataset`, and `gatewayTokenId`), `more`, and `nextPageToken`.

#### Scenario: All-time usage returns rollup totals and formatted breakdowns
- **WHEN** a caller holding `gateway.events:read` calls `get_gateway_usage` with `allTime: true`
- **THEN** the tool forwards `all_time: true` to the backend and returns aggregate totals, `byKey`, `byActor`, and `byModel` with both `usdMicros` and formatted `usd`

#### Scenario: Default usage query leaves window bounds unset for the backend 24-hour default
- **WHEN** a caller calls `get_gateway_usage` with no arguments
- **THEN** the tool sends neither `all_time` nor explicit `since`/`until` bounds and applies the default `top` limit of `20`

#### Scenario: Combining allTime with explicit bounds is refused locally
- **WHEN** a caller calls `get_gateway_usage` with `allTime: true` and either `since` or `until`
- **THEN** the tool returns a validation error without calling the backend

#### Scenario: Usage breakdowns respect top limit and set truncation flags
- **WHEN** the backend returns more than `top` key, actor, or model entries
- **THEN** `byKey`, `byActor`, or `byModel` is truncated to `top` entries and `moreKeys`, `moreActors`, or `moreModels` is set to `true`

#### Scenario: Filtered audit event listing returns bounded newest-first results
- **WHEN** a caller calls `list_gateway_events` with `outcome: "deny"`, `mcpTool: "delete_*"`, `limit: 50`, and RFC 3339 `since`
- **THEN** the tool forwards those filters and page size to the backend and returns matching events with `more` and `nextPageToken` when additional pages exist

#### Scenario: Invalid outcome or timestamp is refused locally
- **WHEN** a caller calls `list_gateway_events` with `outcome: "blocked"` or a non-RFC-3339 `since` value
- **THEN** the tool returns a validation error without calling the backend
