# gateway-mcp-reads Specification

## Purpose

Exposes read-only Agent Gateway inspection tools on Jennah's Model Context Protocol (MCP) surface so operators and AI hosts can inspect gateway health, policies, remote gateway tokens, budgets, model pricing, usage analytics, and audit events without write authority.

## Requirements

### Requirement: Eight read-only Agent Gateway tools are published on the OSS MCP surface
The MCP surface SHALL always publish eight read-only Agent Gateway tools in `Published(cfg)` regardless of `IncludeManagedAgents`, `Memory`, or `Approvers`: `get_gateway_status`, `list_gateway_policies`, `list_gateway_tokens`, `list_gateway_budgets`, `list_gateway_prices`, `resolve_gateway_price`, `get_gateway_usage`, and `list_gateway_events`. Every gateway tool SHALL declare `ReadOnlyHint: true`. No gateway mutation tool (creating, updating, deleting, or revoking policies, budgets, prices, or gateway tokens) SHALL be published on the MCP surface.

#### Scenario: Default OSS read-only configuration publishes all gateway read tools
- **WHEN** an MCP client lists tools on a server built with the default OSS configuration (no `memory`, no `approver`, and `IncludeManagedAgents: false`)
- **THEN** the response includes all eight gateway read tools alongside `describe_reach`, memory reads, dataset reads, and approval reads, each annotated with `readOnlyHint: true`, and includes no gateway write tool

#### Scenario: Permission refusal and unconfigured gateway storage remain distinguishable from empty results
- **WHEN** a credential lacks the required `gateway.*:read` permission or the deployment returns `FailedPrecondition` because gateway storage is not configured
- **THEN** the tool returns an explicit error naming the refusal or failure rather than an empty list or zeroed summary

### Requirement: Gateway status, policies, and remote gateway token metadata tools
The MCP surface SHALL expose `get_gateway_status`, `list_gateway_policies`, and `list_gateway_tokens`, authorized by `gateway.policies:read`.
- `get_gateway_status` SHALL take no required arguments and return `enabled`, `otlpEnabled`, `defaultEffect`, `maxRequestsPerMinute`, `operatorPolicyCount`, `eventRetentionDays`, `bodyRedactionActive`, `controlPlaneEndpoint`, `activeGatewayTokens`, `maxGatewayTokens`, `monthlyGatewayEventsUsed`, `monthlyGatewayEventsLimit`, and `auditStoragePaused`. It SHALL succeed even when gateway storage is unconfigured by returning the server's reported `enabled: false` state.
- `list_gateway_policies` SHALL take no required arguments and return `defaultEffect`, `operatorPolicies`, and enterprise `policies`, including each rule's `policyId`, `priority`, `enabled`, `effect`, `description`, matchers (`roles`, `keyIds`, `models`, `mcpTools`, and `paths`), approval settings (`requireApproval`, `approvers`, `approvalQuorum`, and `approvalTtlSeconds`), capture settings (`captureDataset` and `captureBodies`), and `operatorEnforced`.
- `list_gateway_tokens` SHALL accept optional `includeRevoked` (boolean, default `false`) and return token metadata only (`tokenId`, `name`, `last4`, `createdBy`, `createdAt`, `lastUsedAt`, and `revokedAt`). It SHALL never expose raw tokens or token hashes.

#### Scenario: Active gateway status and quota metadata are returned
- **WHEN** a caller holding `gateway.policies:read` calls `get_gateway_status`
- **THEN** the tool returns the gateway enablement flags, default effect, rate limit, retention days, body redaction status, control-plane endpoint, token counts, and monthly event quota and pause state

#### Scenario: Unconfigured gateway status returns enabled false
- **WHEN** a caller calls `get_gateway_status` on a deployment where gateway governance is disabled and storage is unconfigured
- **THEN** the tool succeeds with `enabled: false` rather than failing

#### Scenario: Policy listing includes operator guardrails and enterprise rules
- **WHEN** a caller holding `gateway.policies:read` calls `list_gateway_policies`
- **THEN** the tool returns `defaultEffect`, all `operatorPolicies` with `operatorEnforced: true`, and all enterprise `policies` with their matchers, approval rules, and capture settings

#### Scenario: Remote gateway token listing excludes secrets
- **WHEN** a caller holding `gateway.policies:read` calls `list_gateway_tokens` with `includeRevoked: true`
- **THEN** the tool returns active and revoked token metadata including `tokenId`, `name`, `last4`, and lifecycle timestamps, with no raw token or hash field

### Requirement: Gateway budgets and model pricing tools
The MCP surface SHALL expose `list_gateway_budgets`, `list_gateway_prices`, and `resolve_gateway_price`, authorized by `gateway.budgets:read`.
- `list_gateway_budgets` SHALL take no required arguments and return each budget's `budgetId`, `scopeKind` (`enterprise` or `api_key`), `scopeId`, `period` (`daily` or `monthly`), `maxTokens`, `maxUsdMicros`, formatted `maxUsd` (when positive), `enabled`, and `currentUsage` (`inputTokens`, `outputTokens`, `cachedTokens`, `totalTokens`, `usdMicros`, formatted `usd`, `requestCount`, `windowStart`, and `updatedAt`).
- `list_gateway_prices` SHALL accept optional `includeHistory` (boolean, default `false`) and return enterprise price overrides (`pattern`, `terms`, `updatedBy`, `createdAt`, and `updatedAt`) and, when `includeHistory` is `true`, recent price change entries (`changeId`, `pattern`, `before`, `after`, `changedBy`, and `changedAt`). Price terms SHALL include exact micro-USD per 1M token values and formatted USD per 1M token strings, plus optional long-context tier thresholds and rates.
- `resolve_gateway_price` SHALL require non-empty `model`, validate it locally before calling the backend, and return `priced`, `source` (`enterprise`, `server`, or `built_in` when priced), `pattern`, `terms`, optional `serverTerms` (when overridden by an enterprise price), and a `note` when `priced` is `false` explaining that USD budgets fail closed on unpriced models.

#### Scenario: Budget listing includes live window usage and formatted USD
- **WHEN** a caller holding `gateway.budgets:read` calls `list_gateway_budgets`
- **THEN** each returned budget reports its scope, period, token and USD limits (including exact `maxUsdMicros` and formatted `maxUsd`), and current window consumption (`usdMicros`, formatted `usd`, tokens, and request count)

#### Scenario: Price listing includes change history when requested
- **WHEN** a caller holding `gateway.budgets:read` calls `list_gateway_prices` with `includeHistory: true`
- **THEN** the tool returns both enterprise price overrides and recent change records with `before` and `after` rate terms

#### Scenario: Resolving a priced model reports origin and effective terms
- **WHEN** a caller calls `resolve_gateway_price` with a model overridden by an enterprise price
- **THEN** the tool returns `priced: true`, `source: "enterprise"`, the matched `pattern`, the effective `terms`, and `serverTerms` when a server or built-in baseline exists

#### Scenario: Resolving an unpriced model explains fail-closed behavior
- **WHEN** a caller calls `resolve_gateway_price` with a model matching no enterprise, server, or built-in price
- **THEN** the tool returns `priced: false` with a note stating that USD budgets fail closed on unpriced models

#### Scenario: Empty model is refused locally
- **WHEN** a caller calls `resolve_gateway_price` with an empty or whitespace-only `model`
- **THEN** the tool returns a validation error without calling the backend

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

### Requirement: Reach reporting and server instructions cover Agent Gateway
`describe_reach` SHALL inspect the caller's effective permissions from `WhoAmI` (intersecting `who.GetPermissions()` with `key.GetScopes()` when the caller is an API key) and populate `gateway` as a subset of `["policies", "budgets", "events"]` corresponding to `gateway.policies:read`, `gateway.budgets:read`, and `gateway.events:read`. When none or only a subset of those permissions are held, `describe_reach` SHALL append a `notes` entry naming the missing `gateway.*:read` permission(s). Server `Instructions(cfg)` and every gateway tool description SHALL state when to call the gateway tools and SHALL end with the published documentation anchor (`mcp/#<tool_name>`).

#### Scenario: Full gateway reach reports all three groups
- **WHEN** a caller holds `gateway.policies:read`, `gateway.budgets:read`, and `gateway.events:read`
- **THEN** `describe_reach` returns `gateway: ["policies", "budgets", "events"]` and adds no missing-gateway-permission note

#### Scenario: API key with partial or no gateway permissions reports exact reach and missing notes
- **WHEN** an API key holds `gateway.events:read` (in both enterprise permissions and key scopes) but lacks `gateway.policies:read` and `gateway.budgets:read`
- **THEN** `describe_reach` returns `gateway: ["events"]` and includes a note naming `gateway.policies:read` and `gateway.budgets:read`

#### Scenario: Server instructions guide models to gateway tools
- **WHEN** an MCP client initializes or discovers the server
- **THEN** the returned server `Instructions` mention inspecting Agent Gateway status, policies, budgets, prices, usage, and audit events with the gateway tools

### Requirement: Remote endpoint forwarding and Connect via MCP gateway opt-in
The remote MCP endpoint (`jennah-proxy`) SHALL forward the caller's per-request bearer credential to `GatewayService` for all eight gateway read methods, isolating credentials across concurrent requests. The Web Console's **Connect via MCP** helper SHALL accept an optional `gatewayRead` boolean (defaulting to `false`). When `gatewayRead` is `true`, the helper SHALL grant `gateway.policies:read`, `gateway.budgets:read`, and `gateway.events:read` on the minted API key and SHALL allow minting a gateway-only key with no agent, subject, or dataset selectors. When `gatewayRead` is omitted or `false`, existing scopes, selectors, and connectability rules SHALL remain unchanged.

#### Scenario: Remote endpoint isolates bearer credentials on gateway calls
- **WHEN** two concurrent requests with different bearer tokens invoke gateway read tools on `/mcp`
- **THEN** each backend `GatewayService` gRPC call carries only its own request's bearer token

#### Scenario: Gateway-only MCP key is minted without memory or dataset selectors
- **WHEN** a user submits **Connect via MCP** with `gatewayRead: true` and no agents, subjects, or datasets
- **THEN** the request passes validation and mints an API key scoped to `gateway.policies:read`, `gateway.budgets:read`, and `gateway.events:read`

#### Scenario: Combined memory, dataset, and gateway MCP key includes all requested scopes
- **WHEN** a user submits **Connect via MCP** with `agents: ["support.bot-01"]`, `datasets: ["orders"]`, and `gatewayRead: true`
- **THEN** the minted key carries the memory read scopes, dataset read scopes, and all three gateway read scopes

#### Scenario: Omitting gatewayRead preserves existing behavior
- **WHEN** a caller submits **Connect via MCP** without `gatewayRead` (or with `gatewayRead: false`)
- **THEN** no `gateway.*:read` scopes are added and at least one agent, subject, or dataset selector is still required
