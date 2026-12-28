# Proposal

## Why

In the web console's `/` (**Agent gateway**) **Recent traffic** section, the **All callers** filter frequently disagrees with the **Caller** column in the table:

1. `apiKeys` is loaded once during SSR (`app/src/app/page.tsx`) and passed as a static prop (`props.initialApiKeys`) to `AgentGateway.tsx`; **Refresh**, **Auto-refresh (30s)**, **Apply**, and **Load more** never refresh API key metadata.
2. The dropdown lists every enterprise API key (including revoked keys and keys with no gateway traffic) rather than prioritizing callers observed in gateway traffic.
3. Non-API-key callers (passive OTLP telemetry callers from Claude Code, Claude Platform, and generic OTLP exporters, as well as JWT callers) have an empty `key_id` and a non-empty `actor_id`. They appear in the table's **Caller** column, yet they are absent from the dropdown and cannot be filtered because `ListGatewayEventsRequest` only supports `key_id`, not `actor_id`.
4. Users holding `gateway.events:read` without `iam.apikeys:read` receive `apiKeys = []` (swallowed from the `ListApiKeys` error), collapsing the dropdown into a free-text `API key ID` input even when callers are present in `events` and `usage.byKey`.
5. Email-shaped `actor_id` values (for example, `user.email` on passive OTLP events) are truncated to 8 characters by `callerLabel`, producing unreadable labels such as `otlp_claude_code:alice@ex`.

Aligning the filter with observed table callers, refreshing API key metadata on live refresh, and adding `actor_id` filtering makes the **All callers** filter accurately reflect and filter the traffic operators actually see.

## What Changes

- Add an optional, additive `string actor_id = 11` field to `jennah.gateway.v1.ListGatewayEventsRequest` in `alphauslabs/jennah-api`.
- Implement `ActorID` filtering in `pkg/gatewaystore.EventFilter`, Cloud Spanner (`ListEvents` and `ListEventsHot`), PostgreSQL (`ListEvents`), and the dual-storage conformance suite (`pkg/gatewaystore/conformance/conformance.go`), with zero DDL changes.
- Wire `in.GetActorId()` in `jennah/services/gateway.go`, include `f.ActorID` in `eventsCacheKey` (`jennah/services/gateway_readcache.go`), and add `--actor-id` to `jnh gateway events` (`jnh/subcmds/gateway.go`).
- Add `GET /api/apikeys` in `app/src/app/api/apikeys/route.ts` so `AgentGateway.tsx` refreshes `apiKeys` during **Refresh** and **Auto-refresh (30s)**, latching off further requests for the session if the backend returns `403`.
- Forward `actorId` in `app/src/app/api/gateway/events/route.ts` and `backend.listGatewayEvents` (`app/src/lib/backend.ts`).
- Add pure helpers in `app/src/lib/gateway.ts` to encode/decode caller filter selections (`key:<keyId>` and `actor:<actorId>`) and build grouped dropdown options (**Observed callers** from loaded `events` and `usage.byKey`, retained cumulatively across active filtering, plus **Other API keys** for enterprise API keys with no observed traffic). Keep the `<select>` visible whenever any observed caller or API key exists.
- Preserve email-shaped `actorId` values (containing `@`) without 8-character truncation in `callerLabel`, while retaining 8-character truncation for UUIDs and opaque IDs.

## Capabilities

### New Capabilities

None. This change refines existing web console and gateway event-querying behavior.

### Modified Capabilities

- `web-console`: Add requirements for keeping the Recent traffic caller filter aligned with observed table callers, refreshing API key metadata on live refresh with `403` backoff, supporting `actorId` filtering, preserving the dropdown when `iam.apikeys:read` is absent, and preserving email-shaped `actorId` labels.
- `gateway-governance`: Add requirements for optional `actor_id` filtering on `ListGatewayEvents` across Cloud Spanner, PostgreSQL, read cache keys, and `jnh gateway events`, preserving N / N-1 rolling-upgrade compatibility with zero DDL changes.

## Impact

- **`alphauslabs/jennah-api`:** Additive proto field `string actor_id = 11` on `ListGatewayEventsRequest`, followed by SDK publication (`jennah-sdk-go`, `jennah-sdk-py`, and `jennah-sdk-ts`).
- **`alphauslabs/jennah`:** `pkg/gatewaystore/backend.go`, `pkg/gatewaystore/store.go`, `pkg/gatewaystore/postgres/events.go`, `pkg/gatewaystore/conformance/conformance.go`, `jennah/services/gateway.go`, `jennah/services/gateway_readcache.go`, `jnh/subcmds/gateway.go`, `pkg/mcpsurface/gatewaytools.go`, and console files under `app/src/`.
- **`jennah-enterprise`:** Downstream bump of `go.mod` (`github.com/alphauslabs/jennah` and `github.com/alphauslabs/jennah-sdk-go`) and `app-overlay/OSS_REF` once OSS CI passes.
- **Database and rolling upgrades:** Zero DDL or schema changes. Both Cloud Spanner (`GatewayEvents`) and PostgreSQL (`gateway_events`) already store `ActorId` / `actor_id`. Older N-1 servers ignore unknown proto field 11 without error, and an empty `actor_id` preserves existing behavior.
