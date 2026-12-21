# Spec Delta

## MODIFIED Requirements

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
