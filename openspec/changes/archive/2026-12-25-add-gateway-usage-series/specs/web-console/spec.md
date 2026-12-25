# Spec Delta

## ADDED Requirements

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
