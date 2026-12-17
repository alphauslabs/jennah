## ADDED Requirements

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
