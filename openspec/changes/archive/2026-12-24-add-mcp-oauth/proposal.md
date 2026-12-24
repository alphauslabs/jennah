# Proposal

## Why

Hosted browser-based chat apps such as claude.ai and ChatGPT, as well as newer OAuth-capable IDE and desktop MCP hosts, cannot connect to Jennah's remote `/mcp` endpoint because they require the MCP Authorization specification (OAuth 2.1) rather than static `Authorization: Bearer jennah_sk_...` headers. Supporting MCP OAuth in OSS Jennah closes that protocol gap without turning Jennah into a general-purpose Identity Provider: users continue signing in through their existing upstream IdP (Google, GitHub, Microsoft, or OIDC), while Jennah issues short-lived, revocable, least-privilege OAuth tokens bound strictly to its own `/mcp` resource.

## What Changes

- Add OAuth 2.1 metadata discovery and challenge headers on `jennah-proxy` when `--console-base-url` is configured: `GET /.well-known/oauth-protected-resource`, `GET /.well-known/oauth-protected-resource/mcp`, `GET /.well-known/oauth-authorization-server`, and `resource_metadata` in `/mcp`'s `401 Unauthorized` `WWW-Authenticate` header (reusing `github.com/modelcontextprotocol/go-sdk/oauthex` types where applicable).
- Add OAuth 2.1 client registration, authorization, token, and revocation endpoints on `jennah-proxy`: `POST /oauth/register` (RFC 7591 Dynamic Client Registration with rate limits, HTTPS or loopback redirect rules, and pruning), Client ID Metadata Document support (`https://` URL `client_id` with SSRF-safe fetch and short cache), `GET /oauth/authorize` (PKCE `S256` and RFC 8707 `resource` required), `POST /oauth/token` (`authorization_code` and rotating `refresh_token` with reuse detection), and `POST /oauth/revoke` (RFC 7009).
- Add additive control-plane storage tables in Spanner (`pkg/authstore/ddl.go`) and PostgreSQL/YugabyteDB (`pkg/authstore/postgres/ddl.go`) with dual-storage conformance tests (`OAuthClients`, `OAuthAuthRequests`, `OAuthGrants`, and `OAuthTokens`), backed by a new control-plane `OAuthService` in `alphauslabs/jennah-api` and `jennah-sdk-go`.
- Introduce opaque OAuth token prefixes (`jennah_oat_` for short-lived access tokens and `jennah_ort_` for rotating refresh tokens) in `pkg/token` and `pkg/authmw`, resolving to a delegated `authctx.Identity` (`ViaOAuth: true`, `IsDelegated()` helper) whose effective permissions and selectors are the intersection of the consented grant and the user's live enterprise membership, with all management-class permissions stripped and human-only RPCs refused.
- Bind optional write targets (`memory` scope, `approver` addresses, `quorum`, and `approval_ttl`) directly to the OAuth grant during consent so bare `/mcp` connector URLs work without query parameters, while refusing conflicting query parameters on `/mcp` that would widen or alter write targets.
- Add an interactive `/oauth/consent` page and a Connected MCP apps revocation section in the Web Console (`app/`), reusing the **Connect via MCP** scoping model (agents, subjects, datasets, Agent Gateway read, optional write scope, and approvers).
- Keep static `jennah_sk_` API keys, `jnh mcp` (`jnh login` JWTs), and `/mcp` browser `Origin` (`403`) enforcement fully intact.
- Update `docs/docs/mcp.md` and `docs/docs/self-hosting.md` to document MCP OAuth setup for claude.ai, ChatGPT, and self-hosted `--console-base-url` deployments.

## Capabilities

### New Capabilities

- `mcp-oauth`: OAuth 2.1 authorization server for Jennah's `/mcp` endpoint, covering metadata discovery, DCR and Client ID Metadata Documents, PKCE consent flow, delegated scoped token enforcement, refresh rotation, and grant revocation.

### Modified Capabilities

<!-- None. -->

## Impact

- **Cross-repo API contract:** `alphauslabs/jennah-api` (new `jennah.auth.v1.OAuthService` and additive `oauth_grant` field on `WhoAmIResponse`) and `github.com/alphauslabs/jennah-sdk-go` pin update in `go.mod`.
- **Backend and storage:** `pkg/token/`, `pkg/authctx/`, `pkg/authmw/`, `pkg/authorizemw/`, `pkg/authstore/` (Spanner and PostgreSQL/YugabyteDB DDL, backend, and conformance tests), `jennah/services/` (OAuth service, `WhoAmI`, and delegated-caller guards on human-only RPCs), and `pkg/mcpsurface/` (`describe_reach` caller labeling for OAuth grants).
- **Edge proxy:** `jennah-proxy/main.go`, `jennah-proxy/oauthhttp.go` (new), `jennah-proxy/oauthhttp_test.go` (new), `jennah-proxy/mcphttp.go`, and `jennah-proxy/mcphttp_test.go`.
- **Web Console:** `app/src/app/oauth/consent/page.tsx`, `app/src/app/api/oauth/*`, `app/src/components/` (consent and connected-apps revocation UI), and `app/src/lib/` unit tests.
- **Deployment and docs:** `scripts/dev-up.sh`, `deploy/postgres/`, `docs/docs/mcp.md`, and `docs/docs/self-hosting.md`.
- **Compatibility:** Strictly additive DDL (`CREATE TABLE IF NOT EXISTS` and `CREATE INDEX IF NOT EXISTS`), N / N-1 rolling-upgrade safe, and zero breaking changes to static API keys or `jnh mcp`.
