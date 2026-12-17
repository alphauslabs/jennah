# Proposal

## Why

Jennah `v0.6.0` supports Tier 2 gateway governance (`ext_authz`, OTLP/gRPC telemetry, dynamic policies, and fail-closed token/USD budgets), but authenticating `agentgateway` to Jennah currently relies on a single deployment-wide `gateway.sharedSecret`. That works for a single-tenant self-hosted stack, yet it blocks the hybrid deployment model (Model 2) where clients run stateless `agentgateway` inside their own AWS or GCP VPC and connect to Alphaus-hosted Jennah Cloud: a single shared secret cannot bind a remote gateway to one enterprise, Gemini native `/models/<id>:<action>` paths are not parsed for model policies, and hosted Jennah Cloud has no TLS front door for `:8085` or entitlement gate for paid plans.

## What Changes

- **Per-enterprise gateway tokens (`jennah_gw_`) and event attribution**: Add SHA-256-hashed, enterprise-bound gateway tokens stored in `GatewayTokens` (Cloud Spanner) and `gateway_tokens` (PostgreSQL), managed through `GatewayService` (`CreateGatewayToken`, `ListGatewayTokens`, and `RevokeGatewayToken`), `jnh gateway tokens`, and the Web Console. Stamp the authenticated token's `gateway_token_id` server-side onto `GatewayEvents` (OTLP events and `ext_authz` denials) and allow filtering `ListGatewayEvents` by `gateway_token_id` so multi-gateway enterprises can attribute and filter traffic per gateway.
- **Tenant-bound `ext_authz` and OTLP/gRPC authentication**: Extend `ext_authz` and `OTLPReceiver` to accept per-enterprise `jennah_gw_` tokens in `x-jennah-gateway-secret` alongside the existing operator `gateway.sharedSecret`. When a call authenticates via a per-enterprise token, `ext_authz` rejects caller credentials from any other enterprise (`403 enterprise_mismatch`) and OTLP ingestion rejects spans whose `x-jennah-org-id` does not match the token's enterprise.
- **Fail-closed remote auth mode and public control-plane endpoint**: Add `gateway.requireAuth` (refusing unauthenticated `ext_authz` and OTLP calls even when `sharedSecret` is empty) and `gateway.publicControlPlaneURL` (returned in `GetGatewayStatusResponse.control_plane_endpoint` so clients can copy ready-to-run `agentgateway.yaml` snippets).
- **Prompts stay in the client's network**: Let a gateway read the request body itself and send Jennah only the model, JSON-RPC version and method, and MCP tool name, as `ext_authz` metadata. This is the documented default for LLM routes in hybrid deployments. Jennah rejects a request whose facts are missing or malformed, so an unreadable body never evaluates as "no model". Self-hosted deployments can keep forwarding the full body.
- **Gemini and Vertex native path model extraction**: Extend `pkg/gateway/extract.go` to parse plural `/models/<model>:<action>` URL paths (such as `/v1/projects/.../publishers/google/models/gemini-2.5-flash:streamGenerateContent`) so `google.golang.org/genai` agents can be governed by `models` policies without a `model` field in the body.
- **Entitlement gating (`GatewayGovernance`)**: Add a `GatewayGovernance` boolean capability in `pkg/entitlements` and `pkg/entitlemw` (granted on `pro`, `scale`, `team`, and `enterprise` tiers; omitted on `free` and `trial`) gating gateway mutation RPCs and remote gateway token creation, while keeping read-only status/listing accessible so the console can render clear plan messaging.
- **Console remote gateway setup UX and hosted Jennah Cloud rollout**: Add a "Remote gateways" management panel and copyable `agentgateway.yaml` snippet to `/`, update `jennah-enterprise`'s `lb-mig.sh` to route `jennah-gw.alphaus.cloud` (H2C) to `jennah-mig:8085` under the existing `*.alphaus.cloud` TLS cert, run `jennah migrate` on Spanner, and enable `gateway:` in `jennah-enterprise/config.yaml`.

### Non-goals

- Hosting a shared multi-tenant `agentgateway` data plane or injecting customer BYOK upstream LLM keys (Model 1).
- Prompt-cache token pricing, regional Bedrock pricing tables, hourly budgets, or dry-run (`audit`) policy mode (tracked as a separate follow-up).
- Helm charts and AWS VPC Terraform deployment templates (tracked separately under Step D1).

## Capabilities

### New Capabilities

None. All requirements extend existing capabilities.

### Modified Capabilities

- `gateway-governance`: Add per-enterprise `jennah_gw_` gateway tokens, strict tenant binding on `ext_authz` and OTLP/gRPC, server-side `gateway_token_id` attribution and filtering on audit events, fail-closed `gateway.requireAuth`, `control_plane_endpoint` status reporting, Gemini `/models/<id>:<action>` path extraction, and `GatewayGovernance` entitlement gating.
- `gateway-request-extraction`: Accept the model, JSON-RPC version and method, and MCP tool from gateway-computed metadata when no body is forwarded, and reject requests whose facts are missing or malformed.
- `web-console`: Add remote `agentgateway` token management, setup snippet rendering, and per-gateway traffic attribution/filtering on `/`, plus entitlement-aware plan gating for hosted deployments when `gateway.enabled` is true.

## Impact

- **Proto & SDKs (`alphauslabs/jennah-api`, `jennah-sdk-{go,ts,py}`)**: Additive RPCs (`CreateGatewayToken`, `ListGatewayTokens`, `RevokeGatewayToken`), `control_plane_endpoint` on `GetGatewayStatusResponse`, and `gateway_token_id` on `GatewayEvent` and `ListGatewayEventsRequest` (minor version bump `v0.84.0`, backward-compatible).
- **Depends on `harden-gateway-request-extraction` for task 3.2 only**: the Vertex path parsing, its body-model mapping, and the mismatch scenario rely on the `model_mismatch` rejection and the `ParseBody` split that change builds, so task 3.2 is implemented after that change is archived. Every other task is independent and can proceed.
- **OSS backend & storage (`alphauslabs/jennah`)**: New `GatewayTokens` / `gateway_tokens` DDL and conformance tests across PostgreSQL and Cloud Spanner, `pkg/gateway` auth/extraction updates, `pkg/entitlements` + `pkg/entitlemw` capability binding, `jennah/services/gateway.go`, `jennah/app/config.go`, `jnh/subcmds/gateway.go`, and `app/` console components and API routes.
- **Hosted deployment (`alphauslabs/jennah-enterprise`)**: `lb-mig.sh` third H2C backend (`jennah-gw.alphaus.cloud` -> `:8085`), `config.yaml` `gateway:` block, one-time `jennah migrate` on Spanner `mainDB`, and `app-overlay/src/extensions/enterprise.tsx` plan-aware copy.
