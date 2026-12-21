# Spec Delta

## ADDED Requirements

### Requirement: Per-gateway-token rolling-hour, daily, and monthly spend summaries are queryable read-only
The platform SHALL expose a read-only `jennah.gateway.v1.GatewayService` query returning exact rolling-1-hour, current UTC-day, and current UTC-month `usd_micros`, input/output/cached token counts, and request counts for a single `gateway_token_id` within the caller's active enterprise across both PostgreSQL and Cloud Spanner. Access SHALL require `gateway.events:read`, and an API key holding only `gateway.events:read` SHALL be allowed to call it without gaining mutation permissions.

#### Scenario: Reader queries spend for its enterprise's gateway token
- **WHEN** a caller holding `gateway.events:read` queries spend for an active `gateway_token_id` belonging to its enterprise
- **THEN** the platform returns exact rolling-1h, UTC-day, and UTC-month `usd_micros`, token counts, and request counts computed from `gateway_events`

#### Scenario: Cross-enterprise or unknown gateway token is refused
- **WHEN** a caller queries a `gateway_token_id` belonging to another enterprise or one that does not exist
- **THEN** the platform returns `NotFound` without disclosing any spend or metadata from the other enterprise

#### Scenario: Missing read permission is denied
- **WHEN** an API key or member without `gateway.events:read` calls the endpoint
- **THEN** the platform returns `PermissionDenied`

#### Scenario: Unpriced events still count tokens and requests
- **WHEN** a gateway token has ingested events with `pricing_status = "unpriced"`
- **THEN** the returned summaries include their token and request counts and treat their `usd_micros` as `0`, matching `GetGatewayUsage`
