# Spec Delta

## ADDED Requirements

### Requirement: Gateway ext_authz resolves caller roles from the control-plane cache
When the control-plane cache is enabled, `ext_authz` SHALL resolve the caller's membership role from the cached membership replica within the configured staleness budget, falling back to the authoritative store on a cache miss or when the entry has not been recently re-validated. A membership reported as absent or removed by a bounded-staleness read SHALL be confirmed strongly before being memoized as absent. Token refresh (`RefreshToken`) and other control-plane callers that require an authoritative membership check SHALL continue to read strongly.

#### Scenario: Cache hit avoids a membership database read on ext_authz
- **WHEN** an authenticated caller's membership for an enterprise is present and recently re-validated in the control-plane cache
- **THEN** `ext_authz` evaluates gateway policies using that cached role without issuing a database read for the membership

#### Scenario: Stale or missing membership falls through and repopulates cache
- **WHEN** a caller's membership is absent from the control-plane cache or older than the staleness budget
- **THEN** `ext_authz` reads the membership from storage, updates the cache, and evaluates policies using the refreshed role

#### Scenario: Newly added member is not falsely memoized as absent
- **WHEN** a bounded-staleness read reports a caller's membership as absent right after the member was added
- **THEN** the resolver confirms the absence with a strong read before returning or memoizing not-a-member

#### Scenario: Token refresh keeps a strong membership check
- **WHEN** a client exchanges a refresh token via `RefreshToken`
- **THEN** the server verifies membership with a strong database read rather than the cached role lookup

### Requirement: Gateway policy and budget definitions are cached separately from usage with request coalescing
The gateway SHALL cache low-churn enterprise configuration (policies and budget definitions) independently from high-churn budget usage rollups, and SHALL coalesce concurrent cache misses per key so a burst of requests triggers at most one backing read per entry. OTLP telemetry ingestion that updates budget usage SHALL invalidate only the enterprise's cached usage and SHALL NOT evict cached policies or budget definitions. When an enterprise has zero enabled budgets, `ext_authz` SHALL NOT query budget usage.

#### Scenario: OTLP usage update preserves cached policies and budget definitions
- **WHEN** an enterprise has warm cached policies and budget definitions and OTLP ingestion records a new LLM span for that enterprise
- **THEN** only the enterprise's cached usage entry is invalidated, and the next `ext_authz` check reloads budget usage without re-reading policies or budget definitions

#### Scenario: Enterprise with no enabled budgets skips usage reads
- **WHEN** an enterprise has cached policies and zero enabled budgets
- **THEN** `ext_authz` evaluates policies without issuing a budget usage query

#### Scenario: Concurrent cache misses coalesce into one read
- **WHEN** multiple `ext_authz` requests, OTLP pricing lookups, or gateway token authentications miss the same uncached key simultaneously
- **THEN** the cache issues one backing store read for that key and shares the result across waiting callers

### Requirement: Gateway mutations and token revocations invalidate peer caches over the cluster broadcast
When an enterprise administrator creates, updates, or deletes a gateway policy, budget, or enterprise model price, or revokes a gateway token, the handling node SHALL invalidate its local cache inline and send a best-effort invalidation broadcast (`CTRL_BROADCAST_GATEWAY_INVALIDATE`) carrying only the invalidation kind (`"config"`, `"prices"`, or `"token"`), enterprise ID, and token ID (when applicable) to peer nodes in its cluster group. Peer nodes SHALL drop the matching cache entry idempotently. A broadcast containing an unknown kind SHALL be ignored with a warning rather than failing the receiver, and dropped broadcasts or older peers without the handler SHALL NOT fail the originating write and SHALL converge via TTL expiration.

#### Scenario: Policy or budget change invalidates peer config caches
- **WHEN** an administrator updates or deletes a gateway policy or budget on node A
- **THEN** node A invalidates its local config cache immediately and broadcasts a `"config"` invalidation for that enterprise, causing node B to drop its cached config for that enterprise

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

### Requirement: Enterprise gateway grace start is replicated in the control-plane cache
The control-plane cache's `Enterprises` record SHALL include `gatewayPlanEndedAt` so `GatewayGraceStart` can answer from memory when the control-plane cache is enabled and the enterprise row is present, falling back to storage on a cache miss. Live reads that repopulate the cached `Enterprises` row SHALL preserve `gatewayPlanEndedAt` alongside existing cached enterprise columns so updates never overwrite a populated value with a zero timestamp. Missing `gatewayPlanEndedAt` fields in payloads from older leaders SHALL decode as the zero time.

#### Scenario: Cached enterprise row serves gateway grace start with no database read
- **WHEN** an enterprise whose plan no longer includes the gateway is present in the control-plane cache
- **THEN** `ext_authz` plan enforcement and `WhoAmI` compute its gateway grace start from the cached row without issuing a database read

#### Scenario: Older leader payload missing gatewayPlanEndedAt remains compatible
- **WHEN** a newer node receives an `Enterprises` delta from an older leader that omits `gatewayPlanEndedAt`
- **THEN** the node applies the delta without error, treats `gatewayPlanEndedAt` as zero, and falls back to `trialEndsAt` until the enterprise row is reloaded or a newer delta arrives

### Requirement: Opt-in dataset capture reuses the schema catalog cache
When persisting a captured trace into `<capture_dataset>.gateway_traces`, dataset capture SHALL look up the `gateway_traces` table through the cached schema catalog keyed by the dataset's placement creation timestamp. Only when a cached catalog view omits `gateway_traces` SHALL capture confirm once against an authoritative table lookup before skipping the capture.

#### Scenario: Warm catalog cache avoids per-span catalog reads
- **WHEN** a policy enables dataset capture for a dataset whose schema is warm in the catalog cache and contains a ready `gateway_traces` table
- **THEN** OTLP ingestion commits the captured trace without issuing a schema catalog database read

#### Scenario: Newly created capture table is confirmed on cache miss
- **WHEN** a cached catalog view does not yet contain `gateway_traces` for a dataset where the table was just created
- **THEN** capture confirms with a single authoritative table lookup and writes the trace if the table is ready

### Requirement: Gateway hot-path store misses support bounded-staleness reads while management reads stay strong
When `controlPlane.cache.readMaxStaleness` is configured to a positive duration on Cloud Spanner, cache-miss reads made by `ext_authz`, OTLP pricing, and gateway token authentication SHALL use bounded-staleness reads. A `GetTokenByHash` miss from a bounded-staleness read SHALL be confirmed with a strong read before returning not-found so a newly created gateway token is never falsely cached as refused. Management RPCs (`ListGatewayPolicies`, `ListGatewayBudgets`, `ListGatewayPrices`, `ResolveGatewayPrice`, `ListGatewayTokens`, `ListGatewayEvents`, and `GetGatewayUsage`) SHALL continue to perform strong reads.

#### Scenario: Hot-path policy miss uses bounded staleness
- **WHEN** `readMaxStaleness` is configured to a positive duration and `ext_authz` misses the config cache for an enterprise
- **THEN** the backing reads for policies and budgets execute at bounded staleness rather than strong consistency

#### Scenario: Newly created gateway token is not falsely negative-cached
- **WHEN** `readMaxStaleness` is configured to a positive duration and a bounded-staleness `GetTokenByHash` lookup misses a token created moments earlier
- **THEN** the store confirms the miss with a strong read, finds the active token, and authenticates the gateway without adding the token to the refused cache

#### Scenario: Management RPCs remain strongly consistent
- **WHEN** an administrator creates or updates a policy, budget, price, or token and immediately calls the corresponding list or resolve RPC
- **THEN** the management RPC reads strongly and reflects the committed change immediately
