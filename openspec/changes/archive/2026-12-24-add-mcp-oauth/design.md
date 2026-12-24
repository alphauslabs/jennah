# Design

## Context

See `proposal.md` for motivation and scope. Existing architecture in `alphauslabs/jennah` shapes the OAuth design:

- **Edge proxy and separate Web Console:** `jennah-proxy` serves `/auth/*`, `/mcp`, and REST gateway routes with zero local state. The Next.js Web Console (`app/`) runs on its own origin (`--console-base-url` when configured) and manages authenticated user sessions.
- **Credential branching in `pkg/authmw`:** `ResolveBearer` inspects the `Authorization: Bearer` header, routing `jennah_sk_` opaque API keys to `authstore.ResolveAPIKey` and everything else to EdDSA JWT verification. Both produce an `authctx.Identity`.
- **Grant resolution in `pkg/authorizemw`:** API keys use their stored scopes and selectors with management-class permissions stripped twice (at mint and at use). User JWTs resolve live permissions and selectors via `Resolver.ResolveForUser`.
- **Dual storage and rolling upgrades:** Control-plane auth tables live in both Spanner (`pkg/authstore/ddl.go`) and PostgreSQL/YugabyteDB (`pkg/authstore/postgres/ddl.go`), validated by `ddlguard_test.go` and `pkg/authstore/conformance/`. All schema changes must be additive for N / N-1 GCE surge deployments.
- **SDK helpers:** `github.com/modelcontextprotocol/go-sdk v1.9.0` already ships `oauthex` types for Protected Resource Metadata and Authorization Server Metadata.

## Goals / Non-Goals

**Goals:**
- Provide standards-compliant MCP OAuth 2.1 in OSS so claude.ai, ChatGPT, and OAuth-capable MCP hosts connect directly to `/mcp`.
- Reuse Jennah's existing upstream IdPs (Google, GitHub, Microsoft, and OIDC) and **Connect via MCP** least-privilege scoping model.
- Enforce instant revocation, refresh-token reuse detection, and live enterprise membership intersection on every request.
- Keep static `jennah_sk_` API keys, `jnh mcp`, and `/mcp` browser `Origin` (`403`) rejection completely unchanged.

**Non-Goals:**
- Turning Jennah into a general-purpose Identity Provider (no passwords, MFA, SAML/SCIM directory sync, or tokens for third-party APIs).
- Enabling browser JavaScript CORS calls directly to `/mcp`.
- Enterprise admin OAuth client allowlists or org-wide mandatory TTL caps (deferred as potential Enterprise/paid governance extensions).

## Decisions

### 1. Built-in lightweight Authorization Server instead of external Auth0 or Keycloak

**Decision:** Implement OAuth 2.1 authorization server endpoints on `jennah-proxy`, consent and revocation UI in `app/`, and persistence in `pkg/authstore` + `jennah/services/oauth.go`. Login stays delegated to Jennah's existing upstream providers.

**Rationale:** External IdPs do not know Jennah's multi-enterprise memberships, agent/subject/dataset selectors, or pinned `memory`/`approver` write targets, so they cannot render a meaningful consent screen. Building the thin authorization layer inside OSS Jennah keeps self-hosted deployments zero-dependency and avoids splitting bearer validation across two repos.

**Alternatives considered:**
- *Delegating to Auth0 or Keycloak:* Rejected because it breaks zero-dependency self-hosting and cannot enforce Jennah-specific reach selectors during consent.
- *Gating MCP OAuth to Enterprise/Cloud only:* Rejected because OAuth 2.1 is part of the core remote MCP specification; paid tiers monetize hosted infrastructure, quotas, and future governance controls (such as client allowlists) instead.

### 2. Opaque prefixed tokens (`jennah_oat_` and `jennah_ort_`) stored hashed

**Decision:** Use `jennah_oat_` for short-lived access tokens (1h TTL) and `jennah_ort_` for rotating refresh tokens (30d TTL). Store only SHA-256 hashes in `OAuthTokens`.

**Rationale:** Opaque tokens give instant revocation (unlike stateless JWTs), keep selector sets out of token payloads, and read the enterprise's live tier and invalidation state on every lookup, matching `jennah_sk_` API keys.

**Alternatives considered:**
- *Signed JWT access tokens:* Rejected because instant revocation and large selector lists complicate JWT design, and MCP tool calls already tolerate a single indexed DB lookup.

### 3. Delegated identity (`ViaOAuth: true`, `IsDelegated()`) with live-membership intersection

**Decision:** Extend `authctx.Identity` with `ViaOAuth bool`, `OAuthGrantID string`, and `IsDelegated() bool` (returning `id.ViaAPIKey || id.ViaOAuth`). In `pkg/authorizemw`, resolve a `jennah_oat_` caller's live `authz.Grant` via `ResolveForUser`, intersect both `Permissions` and each namespace's `Selectors` with the grant's stored bounds, and strip all management-class permissions. Update human-only guards across `jennah/services/` (API key creation/revocation, gateway mutations, approval decisions, and OAuth consent approval) to check `id.IsDelegated()`.

**Rationale:** Intersecting with live membership guarantees that demoting or removing a user immediately narrows or revokes every connected MCP app without waiting for token expiry. Unifying `ViaAPIKey` and `ViaOAuth` under `IsDelegated()` prevents a subtle gap where an OAuth token could bypass a `ViaAPIKey`-only guard.

### 4. Pin write targets on the grant for bare `/mcp` URLs

**Decision:** Store `MemoryScope`, `Approvers`, `Quorum`, and `ApprovalTTLSeconds` on `OAuthGrants`. Add an additive `oauth_grant` message to `WhoAmIResponse`. When `jennah-proxy/mcphttp.go` receives a `jennah_oat_` bearer token, it fetches `WhoAmI`, populates `mcpsurface.Config` from `oauth_grant`, and refuses any query parameter that names a conflicting `memory`, `approver`, `quorum`, or `approval_ttl`.

**Rationale:** Connectors like claude.ai and ChatGPT expect users to paste a bare URL (`https://jennah.alphaus.cloud/mcp`) without hand-crafted query strings. Pinning write targets on the grant keeps Jennah's "read wide, write narrow" prompt-injection guarantee intact on bare `/mcp`.

### 5. Support both RFC 7591 DCR and Client ID Metadata Documents (CIMD)

**Decision:** Support both `POST /oauth/register` (for current claude.ai and ChatGPT connectors) and HTTPS URL `client_id` metadata documents (per the latest MCP Authorization spec).
- **DCR abuse controls:** 16 KiB body limit, per-IP rate limiter, HTTPS-only or loopback (`localhost`/`127.0.0.1`) `redirect_uri` validation, hashed secrets for confidential clients, and periodic cleanup of unused clients with zero grants.
- **CIMD SSRF protections:** HTTPS-only, custom `DialContext` blocking loopback, private (RFC 1918 / ULA), link-local, and cloud metadata IPs after DNS resolution, redirects disabled, 64 KiB body limit, 5s timeout, 5m in-memory cache, and exact `client_id` match check.

### 6. Additive dual-storage schema

Add four tables in both `pkg/authstore/ddl.go` (Spanner) and `pkg/authstore/postgres/ddl.go` (PostgreSQL/YugabyteDB) using `CREATE TABLE IF NOT EXISTS` and `CREATE INDEX IF NOT EXISTS`:

- **`OAuthClients`:** `ClientId` (PK), `ClientSecretHash`, `ClientName`, `ClientUri`, `RedirectUris` (array/JSON), `TokenAuthMethod`, `IsCIMD`, `CreatedAt`, `LastUsedAt`.
- **`OAuthAuthRequests`:** `RequestId` (PK), `ClientId`, `RedirectUri`, `CodeChallenge`, `CodeChallengeMethod`, `State`, `Resource`, `Scope`, `CodeHash` (unique index when set), `GrantId`, `ExpiresAt`, `ConsumedAt`, `CreatedAt`.
- **`OAuthGrants`:** `GrantId` (PK), `UserId`, `EnterpriseId`, `ClientId`, `ClientName`, `Scopes`, `AgentSelectors`, `DatasetSelectors`, `SubjectSelectors`, `MemoryScope`, `Approvers`, `Quorum`, `ApprovalTTLSeconds`, `Resource`, `CreatedAt`, `LastUsedAt`, `RevokedAt` (indexed by `(UserId, EnterpriseId)` and `(EnterpriseId)`).
- **`OAuthTokens`:** `TokenHash` (PK), `GrantId`, `Kind` (`access` or `refresh`), `FamilyId`, `ExpiresAt`, `RotatedAt`, `RevokedAt`, `CreatedAt` (indexed by `GrantId` and `FamilyId`).

### 7. Cross-repo protobuf contract (`alphauslabs/jennah-api`)

Add `jennah.auth.v1.OAuthService` (and additive `oauth_grant` field on `WhoAmIResponse`) in `alphauslabs/jennah-api`:
- Pre-auth / protocol RPCs (authmw allowlisted): `RegisterOAuthClient`, `StartOAuthAuthorization`, `ExchangeOAuthToken`, and `RevokeOAuthToken`.
- Human-only authenticated RPCs (refuse `IsDelegated()`): `DescribeOAuthRequest`, `ApproveOAuthRequest`, `DenyOAuthRequest`, `ListOAuthGrants`, and `RevokeOAuthGrant`.

`jennah-proxy` handles all HTTP formatting, PKCE challenge checks, rate limits, and `.well-known` discovery, keeping stateful logic strictly inside `jennah` + `authstore`.

## Risks / Trade-offs

- **[Risk] DCR endpoint abuse and table bloat** -> Mitigation: Per-IP rate limiting in `jennah-proxy`, 16 KiB body cap, strict `redirect_uri` checks, and pruning of unused DCR clients with no grants.
- **[Risk] SSRF via CIMD URL `client_id`** -> Mitigation: Custom `DialContext` blocking private, loopback, link-local, and metadata IPs after DNS resolution, no redirects, HTTPS-only, 64 KiB cap, and 5s timeout.
- **[Risk] Refresh token theft** -> Mitigation: Mandatory refresh rotation with token-family reuse detection revoking the entire grant immediately on replay.
- **[Risk] Per-request DB lookup for `jennah_oat_`** -> Mitigation: Single indexed primary-key lookup matching `jennah_sk_` API keys; existing control-plane cache serves membership and enterprise rows.
- **[Risk] Cross-repo rollout order and N / N-1 rolling upgrades** -> Mitigation: Ship `alphauslabs/jennah-api` + `jennah-sdk-go` first, run `jennah migrate` before cutting `v*`, and keep OAuth routes inactive unless `--console-base-url` is explicitly configured.

## Migration Plan

1. Merge `OAuthService` and `WhoAmIResponse.oauth_grant` in `alphauslabs/jennah-api` and tag a new `jennah-sdk-go` release.
2. Bump `go.mod` in `alphauslabs/jennah`, implement store, backend, proxy, and console changes, and run `jennah migrate` (additive DDL only).
3. Configure `--console-base-url` on `jennah-proxy` to activate discovery and `/oauth/*` routes. Rollback is removing `--console-base-url` (new tables remain harmlessly in place).
