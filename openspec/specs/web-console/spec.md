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
When `gateway.enabled` is true and the enterprise is entitled, the `/` (**Agent gateway**) page SHALL provide a **Remote gateways** panel listing `jennah_gw_` tokens, display originating gateway names in the traffic log, and offer a gateway filter when tokens exist. Admins holding `gateway.policies:manage` SHALL be able to create tokens, copy the one-time raw secret and pre-filled `agentgateway.yaml` snippet, and revoke tokens.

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
