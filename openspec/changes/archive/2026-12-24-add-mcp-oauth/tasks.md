# Tasks

## 1. API contract (`alphauslabs/jennah-api` and `jennah-sdk-go`)

- [x] 1.1 Define `jennah.auth.v1.OAuthService` (`RegisterOAuthClient`, `StartOAuthAuthorization`, `DescribeOAuthRequest`, `ApproveOAuthRequest`, `DenyOAuthRequest`, `ExchangeOAuthToken`, `RevokeOAuthToken`, `ListOAuthGrants`, and `RevokeOAuthGrant`) and additive `WhoAmIResponse.oauth_grant` in `alphauslabs/jennah-api`, verify proto lint/generation passes, and cut a new `jennah-sdk-go` release.
- [x] 1.2 Bump `github.com/alphauslabs/jennah-sdk-go` in `go.mod` and verify `go test ./pkg/authz/...` compiles against the new contract.

## 2. Token prefixes and dual-storage persistence (`pkg/token`, `pkg/authstore`)

- [x] 2.1 Add `OAuthAccessPrefix = "jennah_oat_"`, `OAuthRefreshPrefix = "jennah_ort_"`, opaque token generation/hashing helpers, and PKCE `S256` verification in `pkg/token/`, and verify with `go test -v ./pkg/token/...`.
- [x] 2.2 Add additive DDL for `OAuthClients`, `OAuthAuthRequests`, `OAuthGrants`, and `OAuthTokens` in `pkg/authstore/ddl.go` and `pkg/authstore/postgres/ddl.go`, and verify with `ddlguard_test.go`.
- [x] 2.3 Implement OAuth client, pending authorization request, grant, and token persistence methods (including atomic single-use code consumption, rotating refresh tokens, and token-family reuse revocation) in both Spanner and PostgreSQL/YugabyteDB backends of `pkg/authstore/`, with dual-storage conformance tests in `pkg/authstore/conformance/`. Verify with `go test ./pkg/authstore/...`.

## 3. Delegated OAuth identity and authorization (`pkg/authctx`, `pkg/authmw`, `pkg/authorizemw`, `jennah/services`)

- [x] 3.1 Add `ViaOAuth`, `OAuthGrantID`, and `IsDelegated()` to `authctx.Identity`, branch on `jennah_oat_` in `pkg/authmw/authmw.go`, and implement live-membership permission/selector intersection plus management-class stripping in `pkg/authorizemw/authorizemw.go`. Verify with unit tests in `pkg/authmw/` and `pkg/authorizemw/`.
- [x] 3.2 Update human-only guards across `jennah/services/` (API key creation/revocation, gateway mutations, approval decisions, and OAuth consent approval) to check `id.IsDelegated()`, populate `WhoAmIResponse.oauth_grant` for `jennah_oat_` callers, and update `describe_reach` caller labeling in `pkg/mcpsurface/reachtools.go`. Verify with `go test ./jennah/services/... ./pkg/mcpsurface/...`.

## 4. Backend OAuth service (`jennah/services/oauth.go`)

- [x] 4.1 Implement `OAuthService` in `jennah/services/oauth.go` covering DCR validation and unused-client pruning, SSRF-safe CIMD resolution (blocking loopback, private, link-local, and metadata IPs with redirects disabled and 64 KiB/5s limits), pending authorization request lifecycle, user permission/selector conferral checks on consent, PKCE `S256` code exchange, rotating refresh with family revocation, RFC 7009 revocation, and grant listing/revocation. Register allowlisted/gated methods in `pkg/authmw/authmw.go` and `pkg/authz/registry.go`.
- [x] 4.2 Add unit tests for `OAuthService` covering DCR rejections, SSRF/mismatched CIMD failures, PKCE mismatch, code replay, refresh reuse revocation, unheld scope conferral denial, and delegated caller refusals. Verify with `go test -v ./jennah/services/... -run TestOAuth`.

## 5. Proxy OAuth endpoints and `/mcp` integration (`jennah-proxy`)

- [x] 5.1 Add `--console-base-url` flag in `jennah-proxy/main.go`, implement `/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/mcp`, `/.well-known/oauth-authorization-server`, and `/oauth/{register,authorize,token,revoke}` in `jennah-proxy/oauthhttp.go` (reusing `oauthex` metadata types and adding per-IP DCR rate limiting), and mount them conditionally when `--console-base-url` is set.
- [x] 5.2 Add unit tests in `jennah-proxy/oauthhttp_test.go` covering metadata discovery, disabled-by-default behavior when `--console-base-url` is unset, DCR validation and rate limiting, CIMD error paths, `redirect_uri` open-redirect refusal, PKCE `plain` rejection, and `resource` validation. Verify with `go test -v ./jennah-proxy/... -run TestOAuth`.
- [x] 5.3 Update `jennah-proxy/mcphttp.go` to emit `resource_metadata` in `401` `WWW-Authenticate` when OAuth is enabled, load grant-pinned `memory`, `approver`, `quorum`, and `approval_ttl` settings for `jennah_oat_` callers on bare `/mcp`, and return `403` for conflicting query parameters. Verify `jennah_sk_`, `jnh mcp`, and browser `Origin` (`403`) behavior remain unchanged via `go test -v ./jennah-proxy/... -run TestMCP`.

## 6. Web Console consent and connected apps UI (`app/`)

- [x] 6.1 Add `/oauth/consent` page (`app/src/app/oauth/consent/page.tsx`) and Next.js API routes (`app/src/app/api/oauth/`), reusing `mcpconnect.ts` selector and scope logic (including Agent Gateway read) so signed-in users can pick enterprise, read reach, and optional write targets, or deny the request. Add unit tests for consent helpers and verify with `npm --prefix app test`.
- [x] 6.2 Add a Connected MCP apps listing and one-click revocation section on `/mcp` (or Settings) backed by `ListOAuthGrants` and `RevokeOAuthGrant`, with unit tests verifying revocation wiring and error handling. Verify with `npm --prefix app test`.

## 7. Deployment wiring, documentation, and integration verification

- [x] 7.1 Wire `--console-base-url` in `scripts/dev-up.sh` and `deploy/postgres/`, and document MCP OAuth setup for claude.ai, ChatGPT, and self-hosted deployments in `docs/docs/mcp.md` and `docs/docs/self-hosting.md`.
- [x] 7.2 Run Go formatting (`goimports` if installed, else `go fmt ./...`), `go test ./...`, `npm --prefix app test`, and `make` from the repository root, then verify an end-to-end OAuth 2.1 PKCE authorization, bare `/mcp` tool call, refresh rotation, and revocation cycle against `make dev-up`.
