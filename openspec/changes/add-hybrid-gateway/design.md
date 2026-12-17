# Design

## Context

See `proposal.md` for motivation and scope, and `specs/{gateway-governance,gateway-request-extraction,web-console}/spec.md` for behavioral contracts.

Today `jennah` exposes Envoy v3 `ext_authz` and OTLP/gRPC `TraceService` on `:8085` (with `grpc.health.v1.Health` already registered and marked `SERVING` in `jennah/subcmds/run.go`). Both handlers authenticate callers with a single optional `gateway.sharedSecret` carried in gRPC metadata key `x-jennah-gateway-secret`. In `jennah-enterprise`, `lb-mig.sh` fronts `jennah-mig` with a single global external Application Load Balancer using the wildcard certificate `jennah-cert` (`*.alphaus.cloud` + `alphaus.cloud`), routing HTTP/JSON (`:8090`) by default and public gRPC (`:8080`) on `jennah-grpc.alphaus.cloud`.

## Goals / Non-Goals

**Goals:**
- Allow any entitled enterprise to connect one or more remote `agentgateway` instances running inside its own AWS or GCP VPC to a shared multi-tenant Jennah control plane without exposing another enterprise's policies, keys, or budget ledger.
- Reuse existing `agentgateway` metadata headers (`x-jennah-gateway-secret`) and existing GCP ALB resources (same IP, wildcard cert, forwarding rule, and target HTTPS proxy).
- Preserve full backward compatibility for single-tenant self-hosted deployments using `gateway.sharedSecret` or local dev with no secret.

- Keep prompt text inside the client's network by default, without reopening the truncated-body bypass closed in `v0.6.2`.

**Non-Goals:**
- mTLS client certificate CA management per customer (token-over-TLS via `jennah_gw_` keeps onboarding self-serve; mTLS can layer on later if required).
- Multi-node cache invalidation broadcast over hedge for revoked gateway tokens (a short 15s negative/positive cache TTL bounds revocation propagation across MIG nodes without adding cluster RPC coupling; the local node invalidates immediately).

## Decisions

### D1: Dedicated `jennah_gw_` token type and `GatewayTokens` / `gateway_tokens` table
**Decision:** Introduce a dedicated token prefix `jennah_gw_` (32 random bytes, base64url, SHA-256 hex stored in `token_hash`) in a new `GatewayTokens` (Spanner) / `gateway_tokens` (PostgreSQL) table owned by `pkg/gatewaystore`.
- Columns: `(enterprise_id, token_id)` PK, `name`, `token_hash` (unique index on `token_hash` for O(1) lookup), `last4`, `created_by`, `created_at`, `last_used_at`, `revoked_at`.
- Coalesce `last_used_at` updates (at most once per 5 minutes per token, asynchronously, non-blocking on the hot path) matching `authstore` API key touch coalescing.
- Add an additive nullable `GatewayTokenId STRING(128)` column to Cloud Spanner `GatewayEvents` and `gateway_token_id TEXT NOT NULL DEFAULT ''` to PostgreSQL `gateway_events` (both via idempotent `ALTER TABLE ... ADD COLUMN IF NOT EXISTS` statements alongside `CREATE TABLE IF NOT EXISTS` so existing databases migrate cleanly), and support filtering by `GatewayTokenID` in `EventFilter` / `ListEvents`.

**Alternatives considered:**
- *Reusing `jennah_sk_` API keys with a special scope:* Rejected because API keys carry caller identity (`user_id`, RBAC role) and could be confused with agent credentials, whereas a gateway token identifies a *data-plane proxy* bound only to an enterprise and must never be accepted by public `AuthService`/`MemoryService` RPCs.

### D2: Unified `GatewayAuthenticator` shared by `ext_authz` and `OTLPReceiver`
**Decision:** Add a small `GatewayAuthenticator` helper in `pkg/gateway` holding `SharedSecret`, `RequireAuth`, `Store` (or `TokenLookup` interface), and a bounded LRU cache (default 4096 entries, 15s TTL) keyed by SHA-256 hash.
- `Authenticate(ctx) (GatewayAuthResult{EnterpriseID, TokenID string}, err error)`:
  1. Read `x-jennah-gateway-secret` from incoming gRPC metadata.
  2. If `SharedSecret != ""` and constant-time equals presented secret: return `(GatewayAuthResult{}, nil)` (operator multi-tenant mode).
  3. If presented secret starts with `jennah_gw_` and `TokenLookup != nil`: check LRU cache, else look up `GetTokenByHash(ctx, hash)` in `gatewaystore`. If missing or `revoked_at` is set, return `codes.Unauthenticated`. Otherwise cache and return `(GatewayAuthResult{EnterpriseID: tok.EnterpriseID, TokenID: tok.TokenID}, nil)`.
  4. If `RequireAuth` or `SharedSecret != ""`: return `codes.Unauthenticated`.
  5. Otherwise (local dev, neither `RequireAuth` nor `SharedSecret` set): return `(GatewayAuthResult{}, nil)`.
- Refused tokens are cached in a separate LRU, so unknown tokens cannot evict valid ones. A token store error returns `codes.Unavailable` and is not cached.
- Enforcement and attribution:
  - In `ext_authz`: if `auth.EnterpriseID != ""` and `id.EnterpriseID != auth.EnterpriseID`, return HTTP `403` with error type `"enterprise_mismatch"` (do not evaluate `id.EnterpriseID`'s policies or budgets; record a warning log). On any recorded denial (`enqueueDenial`), stamp `ev.GatewayTokenID = auth.TokenID` server-side.
  - In `OTLPReceiver`: if `auth.EnterpriseID != ""` and span `orgID != auth.EnterpriseID`, increment `rejected` (`PartialSuccess.RejectedSpans`), log a warning, and skip `RecordEvent`. For accepted spans, stamp `ev.GatewayTokenID = auth.TokenID` server-side (never trusting client-supplied span attributes).

**Alternatives considered:**
- *Separate gRPC header for per-enterprise tokens:* Rejected because `agentgateway` already configures `x-jennah-gateway-secret` on both `extAuthz` and `tracing`; reusing the same header means identical `agentgateway.yaml` structure across self-hosted and hybrid setups. Checked on `agentgateway` 1.8.1: `extAuthz.policies.requestHeaderModifier.set` adds it to every `Check` call.

### D3: Gemini and Vertex native URL-path model extraction
**Decision:** Extend `extractModelFromPath` in `pkg/gateway/extract.go`:
1. Keep existing `/model/<id>/...` matching for AWS Bedrock.
2. Add `/models/<id>:<action>` matching for Vertex AI and Gemini native endpoints: URL-unescape the path, take the segment after the last `/models/`, and strip its `:<action>` suffix (for example, `:generateContent`, `:streamGenerateContent`, `:countTokens`). A segment without an action is not this form: other APIs use `/models/` differently, such as Azure AI Foundry's `/models/chat/completions`, whose model is in the body. Report the form as `gemini` in `RequestInfo.PathForm`.
3. In `sameModel`, which the body and metadata sources share, for the `gemini` form map a body `model` to `<id>` before the path and body agreement check: `models/<id>` and any full resource name ending in `/models/<id>` (Vertex `projects/<p>/locations/<l>/publishers/google/models/<id>`) both map to `<id>`, so bodies that repeat the path model in either spelling are accepted.

Gemini SDKs send their key in `x-goog-api-key`, so it is also read as the Jennah credential, after `authorization` and `x-api-key`. It is stripped only when it holds that credential: a caller may already send a Jennah key in `authorization` next to its own Google key.

**Alternatives considered:**
- *Requiring callers to send a model header:* Not available; after `harden-gateway-request-extraction` no client header is a model source, and standard `google.golang.org/genai` clients do not emit custom headers anyway.

### D4: `GatewayGovernance` entitlement capability mirroring `ByoFormationModel`
**Decision:** Add `GatewayGovernance bool` to `entitlements.Entitlements` (true on `pro`, `scale`, `team`, and `enterprise`; false on `free` and `trial`) and bind `capGatewayGovernance` in `pkg/entitlemw` to `UpsertGatewayPolicy`, `UpsertGatewayBudget`, and `CreateGatewayToken`.
- Leave `GetGatewayStatus`, `List*`, `Delete*`, and `RevokeGatewayToken` unbound so:
  - `/` can always load status and show a clean plan notice without surfacing raw gRPC errors, and
  - a downgraded enterprise can inspect and revoke its tokens or delete old rules.
- Self-hosted OSS deployments running on `TierEnterprise` (or without billing restrictions) are unaffected.

### D5: Hosted Jennah Cloud ALB front door (`jennah-gw.alphaus.cloud`)
**Decision:** Extend `jennah-enterprise/lb-mig.sh` with a third host-routed H2C backend on the existing ALB:
- Hostname: `jennah-gw.alphaus.cloud` (single-level subdomain covered by the existing `*.alphaus.cloud` wildcard cert `jennah-cert`; a two-level name like `gw.jennah.alphaus.cloud` would fail wildcard TLS validation).
- Named port: `gw8085` -> port `8085`, protocol `HTTP2`, health check `jennah-gw-hc` (`GRPC` on port `8085`, hitting the `grpc.health.v1.Health` server already registered in `jennah/subcmds/run.go`).
- `jennah-enterprise/config.yaml`: set `gateway.enabled: true`, `gateway.extAuthzAddr: ":8085"`, `gateway.requireAuth: true`, `gateway.publicControlPlaneURL: "https://jennah-gw.alphaus.cloud"`, `gateway.defaultEffect: "allow"`, `gateway.eventRetentionDays: 90`, and leave `sharedSecret` empty (or set from Secret Manager only if an internal Alphaus gateway uses it).

### D6: Console Remote Gateways UX
**Decision:** Add a **Remote gateways** card inside `app/src/components/AgentGateway.tsx` (and Next.js API routes `app/src/app/api/gateway/tokens/route.ts` and `[tokenId]/route.ts`):
- Lists active and revoked tokens (name, `jennah_gw_...<last4>`, created, last used, status).
- Traffic log resolves `event.gatewayTokenId` to the token's display name (falling back to the ID or `"local"` when empty) and exposes a gateway filter dropdown when tokens exist.
- Admin form to mint a token, showing the raw secret once in a copyable banner.
- Copyable `agentgateway.yaml` snippet pre-filled with `status.controlPlaneEndpoint` (defaulting to `http://jennah:8085` when unset in local Compose). Its LLM route uses the metadata source from D7 and has no `includeRequestBody`.
- On hosted Jennah Cloud (`app/src/app/page.tsx` + `app-overlay/src/extensions/enterprise.tsx`), check whether the active enterprise's tier grants `GatewayGovernance` (from `WhoAmI` / entitlement state, matching `FormationModel.tsx`). Unentitled tiers see the plan notice with `billingHref`; entitled tiers see the live Agent gateway dashboard and Remote gateways panel.

### D7: Request facts as metadata, so the body stays in the client's network
**Decision:** `ext_authz` accepts the facts it evaluates from gateway-computed metadata, as an alternative to the body. `agentgateway` computes them with a CEL expression over the body it already holds:

```yaml
frontendPolicies:
  http:
    maxBufferSize: 4194304
# per LLM route:
extAuthz:
  protocol:
    grpc:
      context:
        jennah.request_source: metadata
      metadata:
        jennah.request: |
          size(request.body) == 0 ? {"body": "empty"} :
          type(json(request.body)) != map ? {"body": "other"} : {
            "body": "object",
            "model": has(json(request.body).model) ? json(request.body).model : "",
            "jsonrpc": has(json(request.body).jsonrpc) ? json(request.body).jsonrpc : "",
            "method": has(json(request.body).method) ? json(request.body).method : "",
            "tool": has(json(request.body).params) && has(json(request.body).params.name) ? json(request.body).params.name : ""
          }
  failureMode: deny
```

How `Check` picks the source, after authentication and in the place `ParseBody` runs today:
1. A body is present: `ParseBody` reads it, as today. Metadata is ignored, because the body check is stricter.
2. `context_extensions["jennah.request_source"]` is `metadata`: read `metadata_context.filter_metadata["jennah.request"]`. `empty` is evaluable. `object` fills the same `RequestInfo` fields as `ParseBody`, then follows the same path and body agreement rule. Anything else is `unparseable_body`: missing metadata, `other`, an unknown `body` value, an absent or non-string field, or a `tools/call` with no tool name.
3. Neither is present, the call authenticated with a `jennah_gw_` token, and the method is not `GET`, `HEAD`, `DELETE`, or `OPTIONS`: reject with reason `request_source_missing` and a message naming the two settings. This catches a remote gateway configured with neither source.
4. Otherwise the request has no body facts, as today.

The marker is a static value in the proxy configuration, so it arrives even when the CEL expression fails. Without it, an unreadable body and an empty one look the same to Jennah: no body, and no metadata.

The metadata is trusted from any caller `GatewayAuthenticator` admits. Agents cannot set it, because it travels in the gateway's own gRPC call and not in HTTP headers. A gateway operator could misreport it, but an operator can also route around the gateway, so this grants nothing new.

Checked against `agentgateway` v1.8.1 with a recording `ext_authz` server:

| Request | Received by `ext_authz` |
| --- | --- |
| Model request, tool call, and 3 MiB prompt | `object` with the right names, and no body |
| No body (`GET`, and `POST`) | `empty` |
| Batch array, and bare string | `other` |
| Cut-off JSON, trailing content, whitespace only, and 5 MiB (over `maxBufferSize`) | Marker only, no metadata |
| `{"model":null}` | `model` is null, so rejected as a non-string |
| `tools/call` with `params` as a list | Empty `tool`, so rejected |

**Alternatives considered:**
- *CEL `default(expr, "")`:* Rejected. It also swallows read errors: a 3 MiB body over the default buffer limit produced an empty model and no error, which is the `v0.6.2` bypass again.
- *Model and tool in `x-jennah-*` request headers:* Rejected, because clients can set headers.
- *Full body in hybrid as well:* Still supported, but not the default, because every prompt would leave the client's network.

## Risks / Trade-offs

- **[Risk] A repeated JSON key is resolved by the gateway's parser (last one wins) and cannot be reported to Jennah** -> An upstream that keeps the first key could run a different model than the one evaluated. Accepted for the metadata source and documented. Routes that need the strict check can forward the body.
- **[Risk] A client edits the CEL expression into a form that hides read errors** -> The console and docs provide the exact snippet and warn against `default(...)`.
- **[Risk] Jennah Cloud is unreachable from the client's network** -> The snippet uses `failureMode: deny`, so AI calls on governed routes stop until it recovers. `failureMode: allow` keeps them running without policies or budgets, and it also does so when the gateway's token is revoked, because `ext_authz` refuses the gateway with a gRPC error. The docs state this choice, and the client makes it.
- **[Risk] Approvals for tool calls need the call's arguments, which the metadata source does not send** -> `bind-gateway-approvals` binds and shows arguments. MCP routes that use approvals forward the body, which holds the tool call and not a prompt. LLM routes are unaffected, because the source is chosen per route.

- **[Risk] Revoked token remains accepted on sibling MIG instances for up to 15s** -> Mitigation: 15s cache TTL is short enough to bound abuse while avoiding Spanner lookups on every `ext_authz` call; local node invalidates immediately on `RevokeGatewayToken`.
- **[Risk] Public `:8085` exposure on `jennah-gw.alphaus.cloud` attracts unauthenticated probes** -> Mitigation: `gateway.requireAuth: true` fails closed with `codes.Unauthenticated` on missing or non-matching metadata before touching policy/budget tables; unknown `jennah_gw_` hashes can be negative-cached briefly or rate-limited per IP at Cloud Armor / ALB if needed.
- **[Risk] Cross-network latency between a client's AWS VPC and GCP `jennah-mig`** -> Mitigation: `ext_authz` hits in-memory 5s policy/budget cache and 15s token cache (sub-millisecond server time); same-region RTT (for example, `ap-northeast-1` to `asia-northeast1`) is ~10 to 30 ms, small relative to LLM inference.
- **[Risk] Enterprise deletion leaves orphaned `GatewayTokens` rows** -> Mitigation: Include `GatewayTokens` / `gateway_tokens` cleanup in enterprise erasure or confirm foreign-key/teardown coverage in `jennah-enterprise/internal/dormancy/erase.go` during rollout.

## Migration Plan

1. **Proto & SDKs (`v0.84.0`)**: Add token RPCs and `control_plane_endpoint` to `alphauslabs/jennah-api`, tag `v0.84.0`, and verify Go/TS/Python SDK builds.
2. **OSS (`alphauslabs/jennah`)**: Land DDL, PostgreSQL + Spanner conformance tests, `GatewayAuthenticator`, Gemini path extraction, `GatewayGovernance` entitlement, `GatewayService` RPCs, `jnh` CLI, and `app/` UI; release next minor version (`v0.7.0`).
3. **Spanner migration (`jennah-enterprise`)**: Run `jennah migrate` against `projects/jennah-hq/instances/global1-internal/databases/main` to create `GatewayPolicies`, `GatewayBudgets`, `GatewayBudgetUsage`, `GatewayEvents`, and `GatewayTokens` (`IF NOT EXISTS`, zero downtime).
4. **ALB & DNS (`jennah-enterprise`)**: Update and run `lb-mig.sh` to add `gw8085` named port, `jennah-gw-hc`, `jennah-gw-bes`, and `jennah-gw.alphaus.cloud` host rule, and add DNS A record pointing `jennah-gw.alphaus.cloud` to `jennah-lb-ip`.
5. **Rollout & rollback**: Enable `gateway:` in `jennah-enterprise/config.yaml`, bump `go.mod` + `app-overlay/OSS_REF`, and cut `v*`, `proxy-v*`, `app-v*`, and `lp-v*`. Rollback is setting `gateway.enabled: false` in `config.yaml` and re-releasing `v*` (DDL tables stay harmlessly in place).
