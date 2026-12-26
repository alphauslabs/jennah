# Spec Delta

## ADDED Requirements

### Requirement: High-water budget usage invalidates peer caches and forces strong reads
When OTLP ingestion records usage for an enterprise that has any enabled budget at or above the configured high-water ratio (default `0.8`), or newly exhausted, the ingesting node SHALL broadcast a debounced `"usage"` invalidation carrying only the enterprise ID to cluster peers. When cached usage is at or above that threshold, or immediately after a usage invalidation, `ext_authz` SHALL read budget usage with strong consistency rather than bounded staleness.

#### Scenario: Approaching budget cap broadcasts coalesced usage invalidation
- **WHEN** an enterprise's enabled daily USD budget reaches `80%` utilization after OTLP spans persist on node A during a burst of requests
- **THEN** node A emits a coalesced `CTRL_BROADCAST_GATEWAY_INVALIDATE` broadcast with `kind = "usage"` and the enterprise ID, and node B drops its cached budget usage for that enterprise

#### Scenario: Exhausted or high-water usage bypasses bounded-staleness reads
- **WHEN** an enterprise has cached usage at or above the high-water threshold (or just received a `"usage"` invalidation) and `controlPlane.cache.readMaxStaleness` is set
- **THEN** `ext_authz` reloads budget usage using a strong store read rather than a bounded-staleness read

#### Scenario: Below-threshold traffic avoids cross-node invalidation storms
- **WHEN** an enterprise's enabled budgets are all below the high-water threshold
- **THEN** OTLP ingestion invalidates only the local node's usage cache and sends no cross-node `"usage"` broadcast

### Requirement: Rolling OTLP telemetry-gap detection alerts on missing usage spans
Jennah SHALL track per-enterprise and per-gateway-token rolling counts of allowed `ext_authz` LLM calls, ingested OTLP LLM spans, and OTLP persistence errors. When allowed LLM calls exceed the configured minimum within the rolling window (default 5 minutes) while ingested spans lag sharply or stay zero, Jennah SHALL emit structured warning logs and update gap counters. Operators MAY opt into failing closed on prolonged silence via configuration; default behavior SHALL be warn-only.

#### Scenario: Missing OTLP spans trigger structured warning after minimum sample
- **WHEN** a gateway token authorizes at least `telemetryGapMinCalls` LLM requests within `telemetryGapWindow` and zero OTLP LLM spans are ingested for that gateway token
- **THEN** Jennah logs a structured warning naming the enterprise ID, gateway token ID, allowed call count, ingested span count, and persistence error count, and increments the telemetry-gap counter

#### Scenario: Healthy telemetry stream triggers no gap alert
- **WHEN** OTLP LLM spans arrive continuously alongside allowed LLM calls for a gateway token
- **THEN** no telemetry-gap warning is emitted and the gap state remains clear

#### Scenario: Default warn-only mode never blocks requests
- **WHEN** `telemetryGapAction` is unset or `"warn"` and a gateway token is in a telemetry-gap state
- **THEN** `ext_authz` continues evaluating requests normally without returning an error caused by the gap detector

#### Scenario: Optional fail-closed action refuses requests during prolonged silence
- **WHEN** `telemetryGapAction` is explicitly configured to `"deny"` and a gateway token exceeds the configured silence threshold with zero ingested spans
- **THEN** `ext_authz` rejects subsequent LLM requests from that gateway token with HTTP `503` and reason `telemetry_unavailable`

## MODIFIED Requirements

### Requirement: Gateway mutations and token revocations invalidate peer caches over the cluster broadcast
When an enterprise administrator changes a gateway policy, budget, or price, or revokes a gateway token, the node SHALL invalidate locally and send a best-effort `CTRL_BROADCAST_GATEWAY_INVALIDATE` broadcast (`"config"`, `"prices"`, or `"token"`). For `"usage"` invalidations at or above the budget high-water threshold, peers SHALL drop only cached budget usage. Unknown kinds SHALL log a warning without error, and failed or unsupported broadcasts SHALL NOT fail originating writes or OTLP ingestion.

#### Scenario: Policy or budget change invalidates peer config caches
- **WHEN** an administrator updates or deletes a gateway policy or budget on node A
- **THEN** node A invalidates its local config cache immediately and broadcasts a `"config"` invalidation for that enterprise, causing node B to drop its cached config for that enterprise

#### Scenario: Usage invalidation drops only peer usage caches
- **WHEN** node B receives a `CTRL_BROADCAST_GATEWAY_INVALIDATE` broadcast with `kind = "usage"` and an enterprise ID
- **THEN** node B drops only that enterprise's cached budget usage and marks it for strong reload without evicting cached policies, budget definitions, or model prices

#### Scenario: Enterprise price change invalidates peer price caches
- **WHEN** an administrator sets or deletes an enterprise model price on node A
- **THEN** node A invalidates its local price cache immediately and broadcasts a `"prices"` invalidation for that enterprise, causing node B to drop its cached prices for that enterprise

#### Scenario: Gateway token revocation invalidates peer token caches
- **WHEN** an administrator revokes a `jennah_gw_` token on node A
- **THEN** node A invalidates that token locally immediately and broadcasts a `"token"` invalidation carrying the enterprise ID and token ID, causing node B to drop the token from its active cache so the next request on node B fails with gRPC `Unauthenticated`

#### Scenario: Unknown invalidation kind is ignored safely
- **WHEN** a node receives a `CTRL_BROADCAST_GATEWAY_INVALIDATE` broadcast with an unrecognized `kind`
- **THEN** the receiver logs a warning and returns without error or cache corruption

#### Scenario: Rolling upgrade with an older peer does not block mutations
- **WHEN** a mutation broadcasts `CTRL_BROADCAST_GATEWAY_INVALIDATE` and a peer running an older release rejects the event as an unsupported type
- **THEN** the sender logs the peer failure without failing the mutation RPC, and the older peer converges when its local cache TTL expires
