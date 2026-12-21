# Spec Delta

## ADDED Requirements

### Requirement: Console cross-links gateway-governed AWS accounts and remote gateways
When the **AWS Spend Guardrail** view displays an AWS account whose guardrail config or heartbeat links a `gateway_token_id`, the console SHALL render a link to `/` (**Agent gateway**) filtered to that remote gateway and show its inline spend summary when the viewer holds `gateway.events:read`. Accounts without a linked `gateway_token_id` SHALL render unchanged.

#### Scenario: Admin opens a gateway-linked AWS account
- **WHEN** an admin holding `gateway.events:read` opens the **AWS Spend Guardrail** page and views an account linked to remote gateway token `"aws-prod"`
- **THEN** the account row shows the remote gateway name and a link that navigates to `/` filtered to `"aws-prod"`

#### Scenario: Unlinked AWS account renders unchanged
- **WHEN** a viewer opens the **AWS Spend Guardrail** page and views an account with no linked `gateway_token_id`
- **THEN** no gateway link or gateway spend summary is rendered for that account

#### Scenario: Viewer without gateway read permission
- **WHEN** a user without `gateway.events:read` opens the **AWS Spend Guardrail** page
- **THEN** no gateway spend totals are requested or displayed, and no error banner appears
