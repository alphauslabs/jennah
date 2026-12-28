# Design

## Context

See `proposal.md` for the problem statement and scope. The current data flow spans three layers:

- **Proto / API (`alphauslabs/jennah-api`):** `jennah/gateway/v1/gateway.proto` defines `ListGatewayEventsRequest` with fields 1 through 10 (`page_size`, `page_token`, `outcome`, `model`, `mcp_tool`, `key_id`, `since`, `until`, `gateway_token_id`, and `bypass_cache`). There is no `actor_id` field yet.
- **Backend storage and service (`alphauslabs/jennah`):**
  - `pkg/gatewaystore/backend.go` defines `EventFilter` without `ActorID`.
  - Both Cloud Spanner (`GatewayEvents` in `pkg/gatewaystore/store.go`, `ListEvents` and `ListEventsHot`) and PostgreSQL (`gateway_events` in `pkg/gatewaystore/postgres/events.go`, `ListEvents`) already persist `ActorId` / `actor_id` on every event row.
  - `jennah/services/gateway.go` builds `gatewaystore.EventFilter` from `ListGatewayEventsRequest`, and `jennah/services/gateway_readcache.go` computes `eventsCacheKey` for page-1 LRU caching.
  - `jnh/subcmds/gateway.go` implements `jnh gateway events` and `pkg/mcpsurface/gatewaytools.go` implements the `listGatewayEvents` MCP tool.
- **Web console (`alphauslabs/jennah/app`):**
  - `app/src/app/page.tsx` fetches `backend.listApiKeys(token)` once during SSR (swallowing errors into `[]`) and passes `initialApiKeys` to `AgentGateway.tsx`.
  - `app/src/app/api/apikeys/route.ts` currently exports only `POST`, with no `GET` handler.
  - `app/src/app/api/gateway/events/route.ts` and `app/src/lib/backend.ts` (`listGatewayEvents`) do not accept or forward `actorId`.
  - `app/src/components/AgentGateway.tsx` reads `const apiKeys = props.initialApiKeys;`, never refreshes `apiKeys` in `refreshLive`, renders the caller `<select>` solely from `apiKeys`, and falls back to a free-text `API key ID` input when `apiKeys.length === 0`.
  - `app/src/lib/gateway.ts` defines `callerLabel`, which truncates any `actorId` longer than 8 characters regardless of format.

## Goals / Non-Goals

**Goals:**

- Keep the Recent traffic **All callers** filter aligned with the table's **Caller** column for API-key, passive OTLP, and JWT callers.
- Refresh API key labels and revoked status during **Refresh** and 30-second **Auto-refresh** without full page reloads or repeated `403` polling.
- Support optional `actor_id` filtering end to end across protobuf, dual-storage backends, read cache, CLI, BFF, and UI with zero DDL changes and N / N-1 compatibility.
- Preserve readable email-shaped `actorId` values in `callerLabel` while keeping UUID truncation unchanged.

**Non-Goals:**

- No DDL changes, schema migrations, or new secondary indexes on `GatewayEvents` / `gateway_events`.
- No changes to `GatewayUsageDaily` aggregation to break down usage by `actor_id` (only `Top callers` from `usage.byKey` continues to aggregate by `key_id`).
- No change to the explicit **Apply** button model for the Recent traffic filter bar; all four filters (outcome, model, caller, and gateway) continue to apply together on **Apply** or live refresh.

## Decisions

### 1. Composite caller filter value (`""`, `key:<keyId>`, and `actor:<actorId>`)

- **Choice:** Encode each `<option>` value as `""` (**All callers**), `key:<keyId>` (API-key caller), or `actor:<actorId>` (non-API-key caller with empty `keyId` and non-empty `actorId`). Provide pure helpers `parseCallerFilterValue` and `buildCallerFilterOptions` in `app/src/lib/gateway.ts`.
- **Rationale:** A bare string cannot unambiguously distinguish whether to send `keyId` or `actorId` to `/api/gateway/events`. API-key events carry both `keyId` and the creating user's `actorId`, so prefixing cleanly prevents accidentally filtering API-key traffic by `actor_id` or vice versa.
- **Alternatives considered:** Separate dropdowns for API keys and actors were rejected because the table presents a single **Caller** column and operators expect a single caller filter.

### 2. Cumulative observed-caller registry in `AgentGateway.tsx`

- **Choice:** Maintain a client-side observed-caller map in state, seeded from `props.initialEvents` and `props.initialUsage?.byKey` and updated by merging whenever `events` or `usage` changes.
- **Rationale:** If the dropdown were derived solely from the currently displayed `events` array, filtering to caller A would replace `events` with only caller A's rows and make caller B vanish from the dropdown. Merging cumulatively guarantees previously observed callers stay selectable until a full reload.
- **Alternatives considered:** Adding a dedicated backend RPC to list distinct callers across `GatewayEvents` was rejected as unnecessarily heavy for this fix; it can be revisited if operators need server-side discovery beyond loaded events and `usage.byKey`.

### 3. Two-group dropdown (`Observed callers` and `Other API keys`)

- **Choice:** Render `<optgroup label="Observed callers">` for callers seen in loaded `events` and `usage.byKey` (sorted deterministically by label), and `<optgroup label="Other API keys">` for remaining enterprise API keys not yet observed (omitted when empty). Render the `<select>` whenever either group is non-empty, falling back to the text input only when both `observedCallers` and `apiKeys` are empty.
- **Rationale:** Separating observed callers from zero-traffic keys eliminates the apparent mismatch with the table while preserving the ability to filter historical API-key traffic older than page 1 or outside the selected KPI window. Showing the `<select>` whenever observed callers exist also fixes the UX for members without `iam.apikeys:read`.
- **Alternatives considered:** Hiding API keys with no observed traffic completely was rejected because operators investigating older events beyond the first 50 rows still need a way to select a known API key.

### 4. `GET /api/apikeys` BFF route with session-scoped `403` latch

- **Choice:** Add `GET` to `app/src/app/api/apikeys/route.ts` following the existing gateway BFF pattern (`freshAccessToken(session)`, `401` on missing token, `403` relay on forbidden, and `502` on upstream failure), returning `{ keys: [{ keyId, label, revokedAt }] }`. In `AgentGateway.tsx`, make `apiKeys` stateful, call `GET /api/apikeys` inside `refreshLive` on the `overview` tab unless an `apiKeysForbidden` ref/state is set, and latch that flag on HTTP `403`.
- **Rationale:** Keeps access tokens server-side (consistent with every other BFF route), refreshes labels and revoked status alongside live traffic, and prevents 30-second auto-refresh from generating repeated `403` requests and log noise for members lacking `iam.apikeys:read`.
- **Alternatives considered:** Re-fetching the entire RSC page via `router.refresh()` on every tick was rejected because it would duplicate `usage`, `usageSeries`, `policies`, `budgets`, `tokens`, and `prices` fetches.

### 5. Preserve email-shaped `actorId` values in `callerLabel`

- **Choice:** In `callerLabel` (`app/src/lib/gateway.ts`), format non-key `actorId` as `ev.actorId.includes("@") ? ev.actorId : (ev.actorId.length > 8 ? ev.actorId.slice(0, 8) : ev.actorId)`.
- **Rationale:** Passive OTLP telemetry (such as Claude Code and Claude Platform) commonly sets `actor_id` from `user.email`. Truncating `"alice@example.com"` to `"alice@ex"` makes both the table and dropdown unreadable, while preserving 8-character truncation for UUIDs keeps existing tests in `app/src/lib/gateway.test.ts` and compact table layout intact.
- **Alternatives considered:** Showing full UUIDs was rejected because it widens the **Caller** column unnecessarily and breaks existing `callerLabel` expectations.

### 6. Additive `actor_id = 11` proto field and zero-DDL store filter

- **Choice:** Add `string actor_id = 11;` to `ListGatewayEventsRequest` in `alphauslabs/jennah-api`. Add `ActorID string` to `gatewaystore.EventFilter`, append `AND (@actor_id = '' OR ActorId = @actor_id)` in Spanner (`ListEvents` and `ListEventsHot`) and `AND ($N = '' OR actor_id = $N)` in PostgreSQL (`ListEvents`), and include `f.ActorID` in `eventsCacheKey` (`jennah/services/gateway_readcache.go`).
- **Rationale:** Both stores already store `ActorId` / `actor_id` on every row, so filtering requires no schema migration and stays fully N / N-1 rolling-upgrade compatible. Including `ActorID` in `eventsCacheKey` prevents page-1 cache cross-contamination.
- **Alternatives considered:** Filtering `actorId` client-side over the first 50 rows was rejected because it misses matching older events and breaks **Load more** pagination.

## Risks / Trade-offs

- **Query latency without a dedicated `ActorId` secondary index:** `ListEvents` already scans enterprise events ordered by `OccurredAt DESC` with `LIMIT pageSize + 1` (the same pattern used by `Model`, `MCPTool`, and `GatewayTokenID` filters). Mitigation: accept the existing scan pattern for now; if high-volume enterprises heavily filter by `actor_id`, add an additive composite index in a follow-up migration.
- **Transient N / N-1 rolling-upgrade behavior:** While old N-1 `jennah` instances are still serving behind the load balancer, they ignore unknown protobuf field `actor_id = 11` and return unfiltered rows until all instances roll over to N. Mitigation: document this transient overlap; it self-resolves once the rolling replace completes and never errors.
- **Cross-repo release sequencing:** `alphauslabs/jennah-api` must be released and SDKs published before `alphauslabs/jennah` bumps `jennah-sdk-go` and `jennah-sdk-ts`, and `jennah-enterprise` must wait for green OSS CI before bumping `go.mod` and `app-overlay/OSS_REF`. Mitigation: sequence tasks strictly in dependency order.
- **Email truncation width in narrow viewports:** Full email addresses are wider than 8-character prefixes. Mitigation: rely on the existing `.gw-table-wrap` horizontal scroll container and `title` attribute; no fixed column width is violated in the **Recent traffic** table.
- **Stale `403` latch after live RBAC grant:** If an admin grants `iam.apikeys:read` to a member while `/` is already open, the session-scoped `403` latch stays active until page reload. Mitigation: acceptable trade-off to avoid repeated `403` polling; reloading the page resets the latch.

## Migration Plan

1. Commit and tag `alphauslabs/jennah-api` with additive field `actor_id = 11` on `ListGatewayEventsRequest`, and wait for SDK publication.
2. Bump `jennah-sdk-go` and `jennah-sdk-ts` in `alphauslabs/jennah`, implement store, service, read cache, CLI, MCP surface, and console changes, verify tests and OSS CI, and cut an OSS release tag.
3. Verify the OSS tag with `./scripts/check-oss-ci.sh <tag>` in `jennah-enterprise`, bump `go.mod` (`github.com/alphauslabs/jennah` and `github.com/alphauslabs/jennah-sdk-go`) and `app-overlay/OSS_REF`, wait for `default.yml` CI, and cut release tags.
4. Rollback requires no database rollback because there are zero DDL changes; reverting the console or backend tag cleanly restores prior behavior.
