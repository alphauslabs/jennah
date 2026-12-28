# Spec Delta

## ADDED Requirements

### Requirement: ListGatewayEvents supports filtering by caller actor_id
`jennah.gateway.v1.ListGatewayEventsRequest` SHALL accept an optional, additive `string actor_id = 11` field. When `actor_id` is non-empty, both Cloud Spanner (`ListEvents` and `ListEventsHot`) and PostgreSQL (`ListEvents`) SHALL filter results to rows where `ActorId` / `actor_id` equals the requested value, combinable with `key_id`, `outcome`, `model`, `mcp_tool`, `gateway_token_id`, `since`, and `until`, with zero DDL or schema changes. The page-1 read cache key (`eventsCacheKey`) SHALL include `ActorID` so cached responses never cross-contaminate across different `actor_id` filters or between filtered and unfiltered queries. `jnh gateway events` SHALL expose `--actor-id` for CLI parity. For N / N-1 rolling-upgrade compatibility, older backends ignore unknown protobuf field 11 without error, and an empty `actor_id` preserves existing behavior.

#### Scenario: Filtering ListGatewayEvents by actor_id returns only matching passive OTLP or JWT events
- **WHEN** an enterprise stores passive OTLP or JWT events with empty `key_id` and distinct `actor_id` values (`"alice@example.com"` and `"bob@example.com"`) as well as API-key events, and a caller invokes `ListGatewayEvents` with `actor_id = "alice@example.com"`
- **THEN** the response returns only events whose `actor_id` equals `"alice@example.com"`, including events with an empty `key_id`

#### Scenario: Read cache keys separate filtered actor_id queries from unfiltered queries and other actor_id values
- **WHEN** a caller queries page 1 of `ListGatewayEvents` with no `actor_id`, then with `actor_id = "alice@example.com"`, and then with `actor_id = "bob@example.com"` while the read cache is warm
- **THEN** each query uses a distinct cache key and returns only the events matching its own `actor_id` filter

#### Scenario: Combining actor_id with outcome or gateway_token_id narrows results accurately across Spanner and PostgreSQL
- **WHEN** an enterprise has events for `"alice@example.com"` across outcomes (`allow` and `deny`) and remote gateways (`tok-aws` and `tok-gcp`), and a caller queries `ListGatewayEvents` with `actor_id = "alice@example.com"`, `outcome = deny`, and `gateway_token_id = "tok-aws"`
- **THEN** both Cloud Spanner and PostgreSQL return only the denied events for `"alice@example.com"` originating from `"tok-aws"`
