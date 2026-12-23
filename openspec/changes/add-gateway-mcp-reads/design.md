# Design

## Context

See `proposal.md` for motivation and scope. Existing pieces in `alphauslabs/jennah` constrain how Agent Gateway reads fit into MCP:

- **Single surface ("read wide, write narrow"):** `pkg/mcpsurface` is the sole MCP implementation. `jennah-proxy/mcphttp.go` builds a stateless `mcpsurface.Server` per request over `jennah-proxy/mcpbackend.go`, attaching the caller's bearer token to gRPC metadata. `jnh mcp` is a pure stdio relay to `/mcp`, so new tools published by `pkg/mcpsurface` automatically reach stdio hosts with no `jnh` release.
- **Authorization is already API-key-ready:** In `pkg/authz/authz.go`, `gateway.policies:read`, `gateway.budgets:read`, and `gateway.events:read` are classified as data-plane permissions (eligible for API keys), while `gateway.policies:manage` and `gateway.budgets:manage` are management-class (blocked from API keys). `pkg/authz/registry.go` already maps all 8 read RPCs in `jennah/services/gateway.go` and `jennah/services/gatewayprices.go`:
  - `gateway.policies:read`: `GetGatewayStatus`, `ListGatewayPolicies`, and `ListGatewayTokens`
  - `gateway.budgets:read`: `ListGatewayBudgets`, `ListGatewayPrices`, and `ResolveGatewayPrice`
  - `gateway.events:read`: `GetGatewayUsage` and `ListGatewayEvents`
- **Write-target pinning does not apply to reads:** Only write tools (`remember_conversation` and `request_approval`) depend on URL query parameters (`memory` and `approver`). All read tools (`list_datasets`, `describe_dataset`, `query_rows`, `list_approvals`, and `get_approval`) are always published and enforced server-side by the caller's credential.
- **Existing conventions:** `jnh/subcmds/gateway.go` formats micro-USD amounts as `$%.4f` via `formatUSDMicros`. `pkg/mcpsurface/descriptions.go` treats tool descriptions as behavior tested by `TestToolDescriptionsStateWhenToCall`, closing each description with `docsurl.Base + "mcp/#<tool_name>"`.

## Goals / Non-Goals

**Goals:**
- Expose complete, read-only visibility into Agent Gateway across OSS `/mcp` and `jnh mcp`.
- Keep every response strictly read-only, bounded for model context windows, and unambiguous about monetary units and permission denials.
- Surface exact gateway read reach inside `describe_reach` so a model can diagnose missing permissions without guessing.
- Offer an opt-in, least-privilege **Read Agent Gateway** toggle in the Web Console's **Connect via MCP** form (including gateway-only keys).

**Non-Goals:**
- Adding any gateway write or mutation tool to MCP (policies, budgets, prices, and gateway tokens stay human/API-only).
- Adding OAuth for browser-based MCP connectors.
- Adding CLI flags to `jnh mcp` (the stdio relay forwards to `/mcp` unchanged).
- Changing backend gRPC handlers, protobuf schemas, DDL, or `jennah-sdk-go`.

## Decisions

### 1. Always publish on the OSS surface without feature gating or query parameters

**Decision:** Publish all 8 gateway tools unconditionally in `Published(cfg)` and `addTools`, with `ReadOnlyHint: true` and no URL query parameter or `IncludeManagedAgents`-style gate.

**Rationale:** Agent Gateway is Jennah OSS's primary feature, matching datasets and approvals (which are also always published on the OSS surface). Gating read tools behind a query parameter would force every host config to opt in twice (once on the API key and once in the URL) for zero security gain, because authorization is already enforced per-RPC by the caller's credential.

**Alternatives considered:**
- *Enterprise-gating behind a proxy flag:* Rejected because Agent Gateway is core OSS functionality.
- *Adding a `?gateway=1` query parameter:* Rejected because query parameters pin write targets (`memory`, `approver`); read access belongs solely on the credential.

### 2. Map 8 focused tools 1-to-1 to the 8 `GatewayService` read RPCs

**Decision:** Expose one tool per read RPC in a new `pkg/mcpsurface/gatewaytools.go`:

| Tool | RPC | Permission |
|------|-----|------------|
| `get_gateway_status` | `GetGatewayStatus` | `gateway.policies:read` |
| `list_gateway_policies` | `ListGatewayPolicies` | `gateway.policies:read` |
| `list_gateway_tokens` | `ListGatewayTokens` | `gateway.policies:read` |
| `list_gateway_budgets` | `ListGatewayBudgets` | `gateway.budgets:read` |
| `list_gateway_prices` | `ListGatewayPrices` | `gateway.budgets:read` |
| `resolve_gateway_price` | `ResolveGatewayPrice` | `gateway.budgets:read` |
| `get_gateway_usage` | `GetGatewayUsage` | `gateway.events:read` |
| `list_gateway_events` | `ListGatewayEvents` | `gateway.events:read` |

**Rationale:** Each RPC answers a distinct operator question with different input parameters and permission boundaries. In particular, `resolve_gateway_price` cannot be replaced by `list_gateway_prices` because resolution evaluates enterprise overrides, the server catalog, and built-in defaults, and `list_gateway_tokens` lets a model map `gatewayTokenId` values on audit events to human-readable remote gateway names without exposing secrets.

**Alternatives considered:**
- *A single multiplexed `query_gateway(kind=...)` tool:* Rejected because weak union schemas degrade tool selection and obscure per-tool `when to call` instructions and error reporting.

### 3. Return both exact micro-USD integers and formatted USD strings

**Decision:** Every monetary field in gateway tool outputs carries both the raw integer (`usdMicros`, `maxUsdMicros`, `inputMicrosPerMillion`, `outputMicrosPerMillion`, `cachedInputMicrosPerMillion`) and a formatted USD string (`usd`, `maxUsd`, `inputUsdPerMillion`, `outputUsdPerMillion`, `cachedInputUsdPerMillion`) formatted as `$%.4f` (mirroring `formatUSDMicros` in `jnh/subcmds/gateway.go`).

**Rationale:** Language models frequently misplace decimal points when dividing millionths of a dollar mentally, while programmatic MCP clients and scripts need exact `int64` values without floating-point rounding. Providing both keeps human-facing answers accurate and preserves exactness.

### 4. Bound list/breakdown sizes and validate inputs locally

**Decision:**
- `list_gateway_events`: default `limit` to `20`, cap at `100` (matching `query_rows`), return `more` (true when `nextPageToken != ""`) and `nextPageToken`. Validate `outcome` (`allow`, `deny`, `error`) and RFC 3339 `since`/`until` before calling the backend.
- `get_gateway_usage`: default `top` to `20`, cap at `100`, truncate `byKey` and `byModel` to `top` entries, and set `moreKeys`/`moreModels` when truncated. Reject `allTime: true` combined with `since` or `until`, and validate RFC 3339 `since`/`until` before calling the backend.
- `resolve_gateway_price`: reject empty or whitespace-only `model` before calling the backend.
- `list_gateway_tokens`: default `includeRevoked` to `false`.
- `list_gateway_prices`: default `includeHistory` to `false`.

**Rationale:** Unbounded event logs or high-cardinality key/model breakdowns would waste host context windows. Local validation produces clear, immediate errors for invalid inputs before issuing gRPC calls.

### 5. Extend `describe_reach` and keep `Connect via MCP` opt-in

**Decision:**
- In `pkg/mcpsurface/reachtools.go`, add `Gateway []string` to `ReachOutput`. Compute effective permissions using `who.GetPermissions()` (intersected with `key.GetScopes()` when `who.GetApiKey() != nil`, matching the existing `approval.requests:read` logic). Populate `"policies"`, `"budgets"`, and `"events"` in order when the matching `gateway.*:read` permission is held, and append one concise `Notes` entry listing any missing `gateway.*:read` permissions.
- In `app/src/lib/mcpconnect.ts`, add `MCP_GATEWAY_SCOPES = ["gateway.policies:read", "gateway.budgets:read", "gateway.events:read"]` and optional `gatewayRead: boolean` (default `false`) to `McpConnect`. Update `mcpConnectable` so `gatewayRead: true` alone satisfies connectability without forcing users to select an agent, subject, or dataset. In `app/src/components/ConnectMcp.tsx`, render an unchecked-by-default **Read Agent Gateway** checkbox.

**Rationale:** Existing MCP keys minted by **Connect via MCP** stay unchanged (least privilege by default). Operators connecting a gateway-auditing agent can mint a single key with zero unrelated memory or dataset reach.

### 6. Coordination with `improve-jnh-observability-and-workflows`

The open `improve-jnh-observability-and-workflows` change specifies `jnh mcp connect` (not yet implemented). This change deliberately leaves `jnh/subcmds/mcp.go` untouched to avoid conflicting edits; `jnh mcp connect` can add an additive `--gateway` flag mirroring `gatewayRead` when implemented or as a small follow-up.

## Risks / Trade-offs

- **[Risk] Larger always-published tool list (11 -> 19 tools in OSS)** -> Mitigation: Modern MCP hosts load tools on demand, and crisp `Instructions` plus per-tool descriptions keep model routing accurate. All 8 tools are read-only and cleanly grouped under Agent Gateway.
- **[Risk] Deployments with `GatewayStore == nil` fail store-backed RPCs** -> Mitigation: `get_gateway_status` returns `enabled: false` cleanly; store-backed tools surface the backend's `FailedPrecondition` error via `toolError` so models report "not configured" instead of "no data".
- **[Risk] `list_gateway_tokens` or `list_gateway_events` on a busy enterprise** -> Mitigation: `list_gateway_tokens` defaults `includeRevoked` to `false` and omits secrets/hashes; `list_gateway_events` defaults to `20` rows and caps at `100`.
- **[Risk] Rolling upgrades (N / N-1) and existing `jnh mcp` binaries** -> Mitigation: Strictly additive surface with zero DDL, protobuf, or gRPC wire changes. Existing `jnh mcp` binaries automatically relay all 8 new tools once `jennah-proxy` is upgraded.
