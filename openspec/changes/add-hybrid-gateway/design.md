# Design

## Context

See `proposal.md` for motivation and scope, and `specs/{gateway-governance,web-console}/spec.md` for behavioral contracts.

Today `jennah` exposes Envoy v3 `ext_authz` and OTLP/gRPC `TraceService` on `:8085` (with `grpc.health.v1.Health` already registered and marked `SERVING` in `jennah/subcmds/run.go`). Both handlers authenticate callers with a single optional `gateway.sharedSecret` carried in gRPC metadata key `x-jennah-gateway-secret`. In `jennah-enterprise`, `lb-mig.sh` fronts `jennah-mig` with a single global external Application Load Balancer using the wildcard certificate `jennah-cert` (`*.alphaus.cloud` + `alphaus.cloud`), routing HTTP/JSON (`:8090`) by default and public gRPC (`:8080`) on `jennah-grpc.alphaus.cloud`.

## Goals / Non-Goals

**Goals:**
- Allow any entitled enterprise to connect one or more remote `agentgateway` instances running inside its own AWS or GCP VPC to a shared multi-tenant Jennah control plane without exposing another enterprise's policies, keys, or budget ledger.
- Reuse existing `agentgateway` metadata headers (`x-jennah-gateway-secret`) and existing GCP ALB resources (same IP, wildcard cert, forwarding rule, and target HTTPS proxy).
- Preserve full backward compatibility for single-tenant self-hosted deployments using `gateway.sharedSecret` or local dev with no secret.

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
- Enforcement and attribution:
  - In `ext_authz`: if `auth.EnterpriseID != ""` and `id.EnterpriseID != auth.EnterpriseID`, return HTTP `403` with error type `"enterprise_mismatch"` (do not evaluate `id.EnterpriseID`'s policies or budgets; record a warning log). On any recorded denial (`enqueueDenial`), stamp `ev.GatewayTokenID = auth.TokenID` server-side.
  - In `OTLPReceiver`: if `auth.EnterpriseID != ""` and span `orgID != auth.EnterpriseID`, increment `rejected` (`PartialSuccess.RejectedSpans`), log a warning, and skip `RecordEvent`. For accepted spans, stamp `ev.GatewayTokenID = auth.TokenID` server-side (never trusting client-supplied span attributes).

**Alternatives considered:**
- *Separate gRPC header for per-enterprise tokens:* Rejected because `agentgateway` already configures `x-jennah-gateway-secret` on both `extAuthz` and `tracing`; reusing the same header means identical `agentgateway.yaml` structure across self-hosted and hybrid setups.

### D3: Gemini and Vertex native URL-path model extraction
**Decision:** Extend `extractModelFromPath` in `pkg/gateway/extract.go`:
1. Keep existing `/model/<id>/...` matching for AWS Bedrock.
2. Add `/models/<id>` matching for Vertex AI and Gemini native endpoints: take the path segment after `/models/`, strip any trailing `:<action>` suffix (for example, `:generateContent`, `:streamGenerateContent`, `:countTokens`), and URL-unescape. Report the form as `gemini` in `RequestInfo.PathForm`.
3. In `ParseBody` (from `harden-gateway-request-extraction`), for the `gemini` form map a body `model` to `<id>` before the path and body agreement check: `models/<id>` and any full resource name ending in `/models/<id>` (Vertex `projects/<p>/locations/<l>/publishers/google/models/<id>`) both map to `<id>`, so bodies that repeat the path model in either spelling are accepted.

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
- Copyable `agentgateway.yaml` snippet pre-filled with `status.controlPlaneEndpoint` (defaulting to `http://jennah:8085` when unset in local Compose).
- On hosted Jennah Cloud (`app/src/app/page.tsx` + `app-overlay/src/extensions/enterprise.tsx`), check whether the active enterprise's tier grants `GatewayGovernance` (from `WhoAmI` / entitlement state, matching `FormationModel.tsx`). Unentitled tiers see the plan notice with `billingHref`; entitled tiers see the live Agent gateway dashboard and Remote gateways panel.

## Risks / Trade-offs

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
