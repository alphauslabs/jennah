# web-console Specification

## Purpose

Defines the Next.js Web Console views and permission-gated operator experiences, including the `/` Agent gateway page for monitoring traffic, policies, and budgets.

## Requirements

### Requirement: The `/` LLM proxy page renders live gateway governance when enabled
When `GetGatewayStatus` reports `enabled = true`, `/` (**Agent gateway**) SHALL show gateway status, `24h`/`7d`/`30d`/`90d`/`All` KPI summaries, a filterable traffic log, ordered policies, and budgets. Selecting `All` SHALL query `/api/gateway/usage?allTime=true` with full KPI and `Top models (all time)` parity. Edit controls SHALL require manage permissions.

#### Scenario: Admin views live traffic, spend, and policies on a gateway-enabled deployment
- **WHEN** an enterprise admin opens `/` on a deployment with `gateway.enabled = true`
- **THEN** the page displays the `24h`/`7d`/`30d`/`90d`/`All` request, token, and USD KPIs, recent governed events with "Load more" pagination, editable enterprise policies, and budget progress cards

#### Scenario: Admin switches overview totals to All
- **WHEN** an enterprise admin clicks `All` in the overview window selector on `/`
- **THEN** the console fetches `/api/gateway/usage?allTime=true`, updates all four KPI cards (`Total requests`, `Blocked requests`, `Total tokens`, and `Estimated USD spend`), and titles the model breakdown `Top models (all time)`

#### Scenario: Member without manage permissions sees read-only views
- **WHEN** a member holding `gateway.policies:read` and `gateway.events:read` (but not `gateway.policies:manage` or `gateway.budgets:manage`) opens `/`
- **THEN** the page displays traffic and policies read-only and renders no create, edit, or delete controls

#### Scenario: Opting into prompt and response body capture warns the admin
- **WHEN** an admin toggles `captureBodies` on while creating or editing a policy with a `captureDataset`
- **THEN** the form displays an explicit disclosure stating that prompt and response text will be stored in the target dataset (and whether a redaction engine is active) before saving

### Requirement: The `/` LLM proxy page renders setup guidance when gateway is unconfigured
When `GetGatewayStatus` reports `enabled = false` or `Unimplemented`, the console's `/` page SHALL render a clean unconfigured setup card explaining how to enable `agentgateway` and `gateway:` in `config.yaml`, with no error banner.

#### Scenario: Deployment without gateway enabled shows setup guidance cleanly
- **WHEN** any authenticated user opens `/` on a deployment where `gateway.enabled` is false
- **THEN** the page displays an informative setup card with self-hosting instructions and no error banner

### Requirement: The `/` Agent gateway page manages remote gateway tokens and setup snippets
When `gateway.enabled` is true and the enterprise is entitled, the `/` (**Agent gateway**) page SHALL provide a **Remote gateways** panel listing `jennah_gw_` tokens with their type (`Gateway` or `OTLP sink`), omit `agentgateway` version for `"otlp"` tokens, display both active token quotas, display originating source names (with an `OTLP` badge on passive rows and a `GW` badge on inline gateway rows) and normal-font `Model` / `Model / Tool` columns in the **Top models** and **Recent traffic** tables, and offer a grouped **Source** filter (`Gateways` and `OTLP sinks`). `GatewayTopology` SHALL use three equal-width columns in normal font, separate solid `enforced` inline `agentgateway` nodes from solid `OTLP only` passive sink nodes wired with solid edges to **Models & MCP tools** on the right and a straight vertical one-way OTLP flow to Jennah, and keep the diagram compact by capping visible models at 10 and collapsing more than 3 MCP tools into a clickable `MCP tools (N)` summary drawer (with full wrapping chip lists in the gateway detail panel). Admins holding `gateway.policies:manage` SHALL be able to choose token kind (`gateway` or `otlp`), copy the one-time raw secret and matching setup snippet, and revoke tokens. Clicking **Refresh** SHALL refetch gateway tokens alongside usage and events.

#### Scenario: Admin mints a token and copies the remote agentgateway snippet
- **WHEN** an admin holding `gateway.policies:manage` creates a gateway token named `"aws-vpc-prod"` on `/`
- **THEN** the page displays the one-time `jennah_gw_` secret with a copy warning and populates the `agentgateway.yaml` setup snippet with the deployment's `control_plane_endpoint`

#### Scenario: The setup snippet keeps prompts in the client's network
- **WHEN** an admin copies the `agentgateway.yaml` snippet
- **THEN** its LLM route declares the metadata request source, does not forward the request body, and the page states that only the model and tool names are sent to Jennah for policy checks

#### Scenario: Admin filters traffic by originating remote gateway
- **WHEN** an enterprise has remote gateway tokens `"aws-vpc-prod"` and `"gcp-vpc-prod"` and selects `"aws-vpc-prod"` in the traffic log gateway filter
- **THEN** the traffic table queries `ListGatewayEvents` with that token's `gateway_token_id` and displays the resolved gateway name for each matching row

#### Scenario: Read-only member inspects remote gateways without mutation controls
- **WHEN** a member holding `gateway.policies:read` without `gateway.policies:manage` opens `/`
- **THEN** the Remote gateways panel lists existing token metadata and renders no create or revoke controls

### Requirement: The `/` Agent gateway page reflects plan entitlements on hosted deployments
When `gateway.enabled` is true on a deployment where the caller's active enterprise tier does not grant `GatewayGovernance`, the `/` page SHALL render a clear plan availability notice (linking to `billingHref` when configured) instead of presenting broken create or edit actions, while still permitting read-only inspection or teardown of any previously created rules or tokens.

#### Scenario: Free or trial enterprise on hosted Jennah Cloud sees plan notice
- **WHEN** a user on the `free` or `trial` tier opens `/` on a deployment where `gateway.enabled` is true
- **THEN** the page states that Agent gateway governance is included in Pro, Scale, Team, and Enterprise plans with a link to `/billing` when configured, and disables policy, budget, and gateway token creation

### Requirement: Console manages enterprise model prices
The console's agent gateway page SHALL list the enterprise's model prices in USD per 1M tokens, and let admins add, edit, and delete them and see their change history. It SHALL show which price a typed model name gets and where that price comes from. Members without permission SHALL see prices without controls to change them.

#### Scenario: Add a price for an unpriced model
- **WHEN** usage shows a model as `unpriced` and an admin chooses to add its price
- **THEN** the form opens with that model name filled in

#### Scenario: Member views prices
- **WHEN** a member who cannot manage budgets opens the page
- **THEN** the prices are visible and no add, edit, or delete control is shown

### Requirement: The `/` Agent gateway overview renders daily and monthly usage graphs
When `gateway.enabled` is true and the caller holds `gateway.events:read`, the `/` **Overview & traffic** tab SHALL render a zero-dependency SVG usage bar chart card between the KPI cards and Top callers. The chart SHALL expose independent `[Daily | Monthly]` (30 UTC days and 12 UTC months) and `[USD | Tokens | Requests]` toggles (defaulting to `Daily` and `USD`), stacked `allowed`, `denied`, and `error` segments under `Requests`, hover/focus tooltips, and graceful hiding on `Unimplemented`.

#### Scenario: Overview tab loads daily USD bar chart independently of 24h KPI strip
- **WHEN** an operator opens `/` on a gateway-enabled deployment while the top KPI range selector defaults to `24h`
- **THEN** the console fetches `/api/gateway/usage/series?granularity=daily` and renders a 30-day UTC USD bar chart independent of the 24-hour KPI cards

#### Scenario: Operator switches between Daily and Monthly and across USD, Tokens, and Requests
- **WHEN** the operator switches the chart granularity to `Monthly` and the metric to `Requests`
- **THEN** the console fetches `/api/gateway/usage/series?granularity=monthly` and renders 12 monthly UTC bars stacked by `allowed`, `denied`, and `error` counts

#### Scenario: Hovering or focusing a bar displays exact bucket metrics
- **WHEN** the operator hovers over or keyboard-focuses a bar in the usage chart
- **THEN** a tooltip displays the UTC day or month along with exact USD spend, total tokens, and allowed, denied, error, and unpriced request counts

#### Scenario: Rolling-upgrade fallback hides chart cleanly when backend returns Unimplemented
- **WHEN** the backend responds with `Unimplemented` for `GetGatewayUsageSeries` during a rolling upgrade
- **THEN** the Overview tab omits the usage chart card without rendering an error banner or disrupting KPI cards, breakdowns, or recent traffic

### Requirement: Recent traffic caller filter stays aligned with table callers and refreshes live
In the `/` (**Agent gateway**) **Recent traffic** filter bar, the **All callers** selector SHALL list callers observed in loaded gateway events (both API-key callers with a non-empty `keyId` and non-API-key callers with an empty `keyId` and non-empty `actorId`), in `usage.byKey`, and in `usage.byActor` inside a primary `Observed callers` group, with labels consistent with the table's **Caller** column. Observed callers SHALL be retained cumulatively across filtered views during the page session so filtering to one caller does not remove the other options. Remaining enterprise API keys with no observed traffic in the current session SHALL appear in a secondary `Other API keys` group, omitted when empty. Selecting an API-key caller SHALL filter `/api/gateway/events` with `keyId`, and selecting a non-API-key caller SHALL filter `/api/gateway/events` with `actorId`. Live refresh (**Refresh** and 30-second **Auto-refresh**) SHALL fetch `GET /api/apikeys` to update key labels and revoked status, and SHALL stop calling `GET /api/apikeys` for the remainder of the session after receiving HTTP `403`. When `apiKeys` is empty (for example, when the member lacks `iam.apikeys:read`) but observed callers exist, the console SHALL still render the `<select>` caller dropdown instead of degrading to a raw text input. When rendering caller labels (`callerLabel`), email-shaped `actorId` values containing `@` SHALL be preserved without 8-character truncation, while non-email identifiers longer than 8 characters SHALL continue to be shortened to 8 characters.

#### Scenario: Passive OTLP or JWT caller visible in Recent traffic appears in the caller filter and filters events via actorId
- **WHEN** a non-API-key caller (`keyId = ""`, `actorId != ""`) appears in loaded **Recent traffic** events or in `usage.byActor` (even if not on the current page of events) and the operator selects that caller and clicks **Apply**
- **THEN** the caller appears in the `Observed callers` group with the same label shown in the table's **Caller** column, and the console fetches `/api/gateway/events` with `actorId` set to that caller's identifier

#### Scenario: Newly created or revoked API key updates in the caller filter and table on Refresh or Auto-refresh without a page reload
- **WHEN** an API key is created or revoked while `/` is open and the operator clicks **Refresh** or a 30-second **Auto-refresh** tick runs
- **THEN** the console calls `GET /api/apikeys`, refreshes the key list, updates the resolved label and `(revoked)` suffix in both the caller dropdown and the Recent traffic table, and requires no full page reload

#### Scenario: Filtering to one observed caller preserves the other observed callers in the dropdown
- **WHEN** the operator has observed callers A and B loaded in the session, selects caller A, and clicks **Apply** so the table contains only caller A's events
- **THEN** both caller A and caller B remain selectable inside the `Observed callers` group so the operator can switch directly back to caller B or **All callers**

#### Scenario: Enterprise API keys without observed traffic are separated under Other API keys
- **WHEN** an enterprise has API key `"unused-key"` with no traffic in the loaded `events` or `usage.byKey` alongside active callers with traffic
- **THEN** `"unused-key"` appears in the secondary `Other API keys` group rather than mixed into `Observed callers`, and `Other API keys` is omitted when every enterprise API key is already observed

#### Scenario: Member with gateway.events:read but without iam.apikeys:read still gets a working caller dropdown and avoids repeated 403 requests
- **WHEN** a member holds `gateway.events:read` without `iam.apikeys:read`, opens `/` with existing gateway events, and triggers **Refresh** or **Auto-refresh**
- **THEN** the caller dropdown remains a `<select>` populated from observed callers, the first `403` from `GET /api/apikeys` latches off further `/api/apikeys` requests for that session, and no repeated `403` polls are sent

#### Scenario: Email actorId values render cleanly without 8-character truncation while UUIDs remain shortened
- **WHEN** the table and caller filter render a passive OTLP event with `authType = "otlp_claude_code"` and `actorId = "alice@example.com"`, alongside a JWT event with `authType = "jwt"` and `actorId = "8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9"`
- **THEN** the email caller displays as `"otlp_claude_code:alice@example.com"` without truncation, and the UUID caller continues to display as `"jwt:8d0ee8fd"`

### Requirement: Top callers and Gateway topology include non-API-key actor callers
In the `/` (**Agent gateway**) console, **Top callers** SHALL render a unified ranked list merging `usage.byKey` and `usage.byActor` (for both bounded windows and **All time**), sorted by `usdMicros` descending, `totalTokens` descending, and display label ascending, showing the top `10` entries. Actor rows SHALL use the same `callerLabel` formatting as **Recent traffic** (for example `otlp_claude_code:alice@example.com` or `jwt:8d0ee8fd`), with an `OTLP` badge when `authType` starts with `"otlp"`. In **Gateway topology**, the `CALLERS` column and gateway detail/overflow drawers SHALL include distinct observed actors from `by_gateway[].actors` alongside API keys from `by_gateway[].key_ids`, labeled with `callerLabel` and connected to their originating gateway or OTLP sink nodes.

#### Scenario: Top callers merges API keys and passive OTLP actors without double-counting
- **WHEN** `usage` contains API-key entries in `byKey` and non-API-key entries in `byActor` (for either a bounded window or **All time**)
- **THEN** **Top callers** renders both sets together sorted by estimated USD then total tokens, preserves exact email `actorId` values, tags `otlp*` actor rows with an `OTLP` badge, and preserves `revoked` badges on revoked API keys

#### Scenario: Gateway topology renders incoming actor caller nodes for passive OTLP sinks
- **WHEN** an OTLP sink entry in `by_gateway` has an empty `keyIds` list and `actors: [{ actorId: "alice@example.com", authType: "otlp_claude_code" }]`
- **THEN** **Gateway topology** renders a caller node labeled `otlp_claude_code:alice@example.com` connected to that OTLP sink node, and hovering or clicking the node or sink highlights the edge and lists the actor in the detail panel

### Requirement: Compact UTC range-picker popover and Users roll-up tab on Agent gateway
The `/` (**Agent gateway**) console SHALL replace the Overview rolling range buttons with a single-button UTC range-picker popover (`GatewayRangePicker`) offering presets (`24h`, `MTD`, `Last month`, `Last 3 months`, and `All`) plus custom native UTC start and end date inputs with **Apply** and click-outside/`Escape` dismissal, migrating legacy `jennah_gateway_range` cookies (`30d` to `mtd`, `90d` to `last_3m`, and `7d` to `24h`). **Gateway topology** SHALL offer bounded quick ranges (`24h`, `MTD`, and `Last month`) with a retention notice for windows outside `eventRetentionDays`. The console SHALL also provide a **Users** tab (`GatewayUsers`) with `GatewayRangePicker`, a UTC month picker bounded by `earliestMonth`, a **By user** vs **By caller** toggle, search, sorting, pagination (no 10-row cap), a totals footer, expandable caller sources, CSV export, and a per-user **Daily** / **Monthly** drill-down drawer; **Usage over time** SHALL support user filtering and clickable monthly bars navigating to **Users**; and Overview **Top callers** SHALL render the top 10 `byUser` rows (falling back to `fallbackUsersFromCallers` on `N-1` servers) with a **View all users** link.

#### Scenario: Popover picker persists custom UTC ranges and migrates legacy cookies
- **WHEN** an operator picks a preset or applies a custom UTC date range in `GatewayRangePicker`
- **THEN** the console persists `jennah_gateway_range` (encoding custom ranges as `custom:YYYY-MM-DD:YYYY-MM-DD`), fetches matching usage totals, and keeps the toolbar compact

#### Scenario: Monthly chart bars navigate to the Users tab for that month
- **WHEN** an operator clicks a monthly bar in **Usage over time**
- **THEN** the console switches to the **Users** tab pre-selected to that UTC month
