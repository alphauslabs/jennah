# web-console Specification

## Purpose

Defines the Next.js Web Console views and permission-gated operator experiences, including the `/` Agent gateway page for monitoring traffic, policies, and budgets.

## Requirements

### Requirement: The `/` LLM proxy page renders live gateway governance when enabled
When `GetGatewayStatus` reports `enabled = true`, the console's `/` (**Agent gateway**) page SHALL display gateway status, `24h`/`7d`/`30d` request, token, and USD summaries, a filterable and paginated traffic log (allowed and denied calls), ordered enterprise policies (with operator-enforced static rules shown read-only), and enterprise/API-key budgets. Policy and budget edit controls SHALL render only for members holding `gateway.policies:manage` or `gateway.budgets:manage`.

#### Scenario: Admin views live traffic, spend, and policies on a gateway-enabled deployment
- **WHEN** an enterprise admin opens `/` on a deployment with `gateway.enabled = true`
- **THEN** the page displays the 24h/7d/30d request, token, and USD KPIs, recent governed events with "Load more" pagination, editable enterprise policies, and budget progress cards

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
