# Tasks

## 1. Protobuf API and SDKs (`alphauslabs/jennah-api` and SDK repos)

- [ ] 1.1 Add `GatewayToken`, `CreateGatewayToken` (`POST /v1/gateway/tokens`), `ListGatewayTokens` (`GET /v1/gateway/tokens`), `RevokeGatewayToken` (`DELETE /v1/gateway/tokens/{token_id}`), and `GetGatewayStatusResponse.control_plane_endpoint` to `jennah/gateway/v1/gateway.proto` in `alphauslabs/jennah-api`, and verify `buf lint` and codegen pass cleanly.
- [ ] 1.2 Tag `v0.84.0` on `alphauslabs/jennah-api`, verify CI publishes `jennah-sdk-go`, `jennah-sdk-ts`, and `jennah-sdk-py` plus the `openapi.yaml` release asset, and bump `github.com/alphauslabs/jennah-sdk-go` to `v0.84.0` in `alphauslabs/jennah/go.mod`.

## 2. Gateway Token Storage (`pkg/gatewaystore`)

- [ ] 2.1 Add `GatewayTokenPrefix` (`"jennah_gw_"`) and `GenerateGatewayToken` helper in `pkg/token` (matching `GenerateAPIKey` with SHA-256 hashing and `last4`), and verify with unit tests in `pkg/token`.
- [ ] 2.2 Add `GatewayToken` model and `CreateToken`, `ListTokens`, `RevokeToken`, `GetTokenByHash`, and `TouchToken` methods to `gatewaystore.Backend` plus DDL for `GatewayTokens` (Cloud Spanner) and `gateway_tokens` (PostgreSQL). Verify both implementations pass new shared conformance tests in `pkg/gatewaystore/conformance` against the Spanner emulator and PostgreSQL 16, and verify tenancy guard tests in `pkg/gatewaystore/postgres/tenancy_guard_test.go` pass.

## 3. Control-Plane Auth, Tenant Binding, and Gemini Path Extraction (`pkg/gateway`)

- [ ] 3.1 Implement `GatewayAuthenticator` in `pkg/gateway` supporting operator `SharedSecret`, per-enterprise `jennah_gw_` tokens (with 15s LRU cache, immediate invalidation on revoke, and async coalesced `TouchToken`), and fail-closed `RequireAuth` mode. Wire it into both `Server` (`ext_authz`) and `OTLPReceiver` (`Export`), enforcing `403 enterprise_mismatch` on cross-enterprise `ext_authz` calls and rejecting mismatched `x-jennah-org-id` spans in OTLP ingestion. Verify with unit tests covering valid same-enterprise, cross-enterprise rejection, revoked token rejection, `RequireAuth` with empty `SharedSecret`, and multi-tenant `SharedSecret` compatibility.
- [ ] 3.2 Extend `extractModelFromPath` in `pkg/gateway/extract.go` to parse Vertex AI and Gemini native `/models/<model>:<action>` paths (stripping `:<action>` and URL-unescaping) while keeping Bedrock `/model/<id>/...` intact. Verify with unit tests covering Vertex Gemini `generateContent`, `streamGenerateContent`, URL-encoded model IDs, and Bedrock paths.

## 4. Entitlements, Service Wiring, Config, and CLI

- [ ] 4.1 Add `GatewayGovernance bool` capability to `pkg/entitlements` (true on `pro`, `scale`, `team`, and `enterprise`; false on `free` and `trial`) and bind `capGatewayGovernance` in `pkg/entitlemw` to `UpsertGatewayPolicy`, `UpsertGatewayBudget`, and `CreateGatewayToken` (leaving reads, deletes, and revocations unbound). Verify `go test ./pkg/entitlements/... ./pkg/entitlemw/...` passes, including tier and completeness tests.
- [ ] 4.2 Add `requireAuth` and `publicControlPlaneURL` to `GatewayConfig` in `jennah/app/config.go` and `deploy/postgres/config.example.yaml`, wire `GatewayAuthenticator` into `jennah/subcmds/run.go`, and implement `CreateGatewayToken`, `ListGatewayTokens`, `RevokeGatewayToken`, and `control_plane_endpoint` in `jennah/services/gateway.go` (RBAC gated on `gateway.policies:read` and management-class `gateway.policies:manage`, invalidating local token cache on revoke). Verify with `go test ./jennah/... ./pkg/authz/...` including `wirecoverage_test.go` and `TestRepoConfigYAML_CommentedBlocksUseKnownFields`.
- [ ] 4.3 Add `jnh gateway tokens create`, `jnh gateway tokens list`, and `jnh gateway tokens revoke` subcommands in `jnh/subcmds/gateway.go` and verify with unit tests in `jnh/subcmds/gateway_test.go`.

## 5. Web Console (`app/`) and Self-Hosting Documentation

- [ ] 5.1 Add gateway token types and client helpers in `app/src/lib/gateway.ts` and `app/src/lib/backend.ts`, plus Next.js API routes `app/src/app/api/gateway/tokens/route.ts` and `app/src/app/api/gateway/tokens/[tokenId]/route.ts`. Verify with unit tests in `app/src/lib/gateway.test.ts` and `app/src/app/api/gateway/gateway.test.ts`.
- [ ] 5.2 Add the **Remote gateways** panel (token list, admin create/revoke with one-time raw secret reveal, and copyable `agentgateway.yaml` snippet pre-filled with `controlPlaneEndpoint`) to `app/src/components/LlmProxy.tsx`, and add entitlement-aware plan gating on `app/src/app/page.tsx` when `gateway.enabled` is true but the caller's tier lacks `GatewayGovernance`. Verify `npm test`, `npx next typegen`, `npx tsc --noEmit`, and `npm run build` pass in `app/`.
- [ ] 5.3 Document hybrid remote `agentgateway` setup (token minting, TLS endpoint, and `agentgateway.yaml` example) in `docs/docs/self-hosting.md` and `deploy/postgres/README.md`, and verify `mkdocs build --strict` succeeds.

## 6. Integration Verification

- [ ] 6.1 Run full OSS verification: `goimports` formatting, `make`, `go test ./...` against PostgreSQL 16 and the Cloud Spanner emulator, `app/` tests and production build, and `mkdocs build --strict`, plus an end-to-end check proving a remote `agentgateway` authenticating with a `jennah_gw_` token passes same-enterprise `ext_authz` + OTLP spans and fails cross-enterprise calls.

## Workflow follow-up

- Release `alphauslabs/jennah` `v0.7.0` after CI passes and archive `add-hybrid-gateway`.
- In `alphauslabs/jennah-enterprise`:
  - Run `jennah migrate` against `projects/jennah-hq/instances/global1-internal/databases/main` to create the gateway Spanner tables (`GatewayPolicies`, `GatewayBudgets`, `GatewayBudgetUsage`, `GatewayEvents`, and `GatewayTokens`).
  - Update `lb-mig.sh` to add named port `gw8085` (`:8085`), `jennah-gw-hc` (`GRPC` health check), `jennah-gw-bes` (H2C), and host rule `jennah-gw.alphaus.cloud`, run `lb-mig.sh`, and create DNS A record `jennah-gw.alphaus.cloud` -> `jennah-lb-ip`.
  - Enable `gateway:` in `jennah-enterprise/config.yaml` (`enabled: true`, `extAuthzAddr: ":8085"`, `requireAuth: true`, `publicControlPlaneURL: "https://jennah-gw.alphaus.cloud"`).
  - Bump `go.mod` (`jennah v0.7.0`, `jennah-sdk-go v0.84.0`) and `app-overlay/OSS_REF` (`v0.7.0`), verify `app-overlay` tests/build and Spanner emulator tests, rebuild `lp/docs/`, and cut `v*`, `proxy-v*`, `app-v*`, and `lp-v*` releases.
