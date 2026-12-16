## ADDED Requirements

### Requirement: The `/` Agent gateway page manages remote gateway tokens and setup snippets
When `gateway.enabled` is true and the enterprise is entitled to gateway governance, the `/` (**Agent gateway**) page SHALL provide a **Remote gateways** panel listing existing `jennah_gw_` tokens (name, last4, created time, last used time, and status). Admins holding `gateway.policies:manage` SHALL be able to create a new token, view and copy its one-time raw secret, revoke existing tokens, and copy an `agentgateway.yaml` snippet pre-filled with `control_plane_endpoint`.

#### Scenario: Admin mints a token and copies the remote agentgateway snippet
- **WHEN** an admin holding `gateway.policies:manage` creates a gateway token named `"aws-vpc-prod"` on `/`
- **THEN** the page displays the one-time `jennah_gw_` secret with a copy warning and populates the `agentgateway.yaml` setup snippet with the deployment's `control_plane_endpoint`

#### Scenario: Read-only member inspects remote gateways without mutation controls
- **WHEN** a member holding `gateway.policies:read` without `gateway.policies:manage` opens `/`
- **THEN** the Remote gateways panel lists existing token metadata and renders no create or revoke controls

### Requirement: The `/` Agent gateway page reflects plan entitlements on hosted deployments
When `gateway.enabled` is true on a deployment where the caller's active enterprise tier does not grant `GatewayGovernance`, the `/` page SHALL render a clear plan availability notice (linking to `billingHref` when configured) instead of presenting broken create or edit actions, while still permitting read-only inspection or teardown of any previously created rules or tokens.

#### Scenario: Free or trial enterprise on hosted Jennah Cloud sees plan notice
- **WHEN** a user on the `free` or `trial` tier opens `/` on a deployment where `gateway.enabled` is true
- **THEN** the page states that Agent gateway governance is included in Pro, Scale, Team, and Enterprise plans with a link to `/billing` when configured, and disables policy, budget, and gateway token creation
