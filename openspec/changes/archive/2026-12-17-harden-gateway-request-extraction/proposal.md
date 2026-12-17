# Proposal: Harden Gateway Request Extraction

## Why

`pkg/gateway` decides which model or MCP tool a proxied request targets before it evaluates policy. Two gaps let a request reach the provider under a different identity than the one the policy and the audit line saw:

1. **Client header wins over the body.** `ExtractRequest` takes the model from a client-supplied `x-jennah-model` header first and reads the body only when that header is empty, so a caller can name an allowed model in the header and a different one in the body. Model allowlists, deny rules, and `requireApproval` rules evaluate the header while the provider runs the body. `allowResponse` already overwrites or removes the governance headers it knows, so the provider does not receive the client's value; the gaps are that the header is read for policy at all, and that `x-jennah-approval-id` and any unlisted `x-jennah-*` header pass through, although `SECURITY.md` says `pkg/gateway` strips client-supplied `x-jennah-*` headers before injecting verified identity headers.
2. **A truncated body evaluates as "no model".** The example `agentgateway` configuration forwards at most 64 KiB of the body with `allowPartialMessage: true`. A longer body arrives cut, `json.Unmarshal` fails, the error is discarded, and the request is evaluated with an empty model and tool. An empty value matches no rule, so the configured default effect applies (`allow` in the example), and a deny rule on an expensive model does not fire for any request over 64 KiB.

Both were reproduced with unit tests on `main` at `e67dcf19` and reported to the maintainer on 15 December 2026. The hosted Jennah Cloud deployment does not run the gateway; exposure is limited to self-hosted users of the public quickstart.

## What Changes

- **Model and tool come from the path or body only.** `ExtractRequest` no longer reads `x-jennah-model` or any other client `x-jennah-*` header except `x-jennah-approval-id`. A path model and a body model that disagree mark the request invalid. This change recognizes the Bedrock `/model/<id>/...` path form; `add-hybrid-gateway` adds the Vertex and Gemini form under the same rule.
- **Fail closed on an unparseable body.** A present body that is not a single JSON object with unique top-level keys marks the request invalid, as does a `model`, `jsonrpc`, or `method` value that is not a string. For `tools/call`, `params` is held to the same rule and its `name` must be a string. Keys are matched exactly as written, so Go's decoder and the provider's or MCP server's never disagree on which model or tool a body names. `Check` denies invalid requests with HTTP `400` (`invalid_request_error`) after authentication and rate limiting and before any policy rule, and records the denial as an audit event with the reason (`unparseable_body` or `model_mismatch`).
- **Strip every client `x-jennah-*` header.** The allow response removes each `x-jennah-*` header the client sent that Jennah does not set itself, so the `SECURITY.md` invariant becomes true as written.
- **Example proxy configuration.** `deploy/postgres/agentgateway.example.yaml` sets `allowPartialMessage: false` and raises `maxRequestBytes` to 4 MiB on both routes, so an oversize body is rejected at the edge instead of being truncated.
- **gRPC receive limit.** The ext_authz gRPC server, the OTLP trace service it hosts, and the separate OTLP listener all accept messages up to 8 MiB, so a complete 4 MiB body plus headers is not refused by grpc-go's default 4 MiB limit and both OTLP paths share one limit.
- **Documentation.** `SECURITY.md` describes the header and body handling the code performs.

## Non-Goals

- Changing `gateway.defaultEffect` in the example configuration (the `add-gateway-governance` change keeps `allow`).
- Denying on role lookup errors. `Server.Check` evaluates with an empty role when `RoleFor` fails, so a rule keyed on `roles` cannot match. To be tracked as a follow-up change (`deny-on-role-lookup-error`) that fails closed the way the store lookup does.

## Capabilities

### New Capabilities

- `gateway-request-extraction`: how `ext_authz` resolves the target model and MCP tool of a proxied request, and when it refuses to evaluate a request at all.

### Modified Capabilities

- None.

## Impact

- **Server (`alphauslabs/jennah`):** `pkg/gateway/extract.go`, `pkg/gateway/extauthz.go`, `pkg/gateway/extauthz_test.go`, and the gRPC server options for the ext_authz and OTLP listeners in `jennah/subcmds/run.go`. `RequestInfo` gains `ClientHeaders`, `PathForm`, and `Invalid`; `ParseBody` is a new exported function that fills the body model, MCP method, MCP tool, and `Invalid` on a `RequestInfo` after authentication (design D7). No gRPC API, SDK, or storage change.
- **Deployments:** Clients that relied on `x-jennah-model` to name a model with an empty body and no path model will now be evaluated as "no model". Audit events for `missing_credentials` and `invalid_credentials` no longer carry the body model or tool, because the body is parsed only after authentication (design D7). Requests whose body does not parse, repeats a top-level key, or disagrees with the path on the model now receive `400` instead of being evaluated against the default effect.
- **`add-gateway-governance` (archived 16 December):** nothing to do. Its per-enterprise rules consume the same `RequestInfo`, so they evaluate the body model and never see a truncated body.
- **`bind-gateway-approvals` (open, merged to main on 17 December as a proposal):** stops reading `x-jennah-approval-id` for MCP `tools/call` requests and keeps it for other held requests. Nothing here changes: that header stays the only client `x-jennah-*` header the check reads, and it is still stripped on allow.
- **`add-hybrid-gateway` (open):** its requirement "Request model extraction supports Gemini and Vertex native URL paths" is updated in this change to drop the `x-jennah-model` condition and to hold a `/models/<model>:<action>` path model to the path and body agreement rule of D1. Its task 3.2 extends the `extractModelFromPath` this change leaves in place and tests the `model_mismatch` rejection this change builds, so that task is implemented after this change is archived; the rest of `add-hybrid-gateway` is independent and already under way.
