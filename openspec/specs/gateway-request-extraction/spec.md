# gateway-request-extraction Specification

## Purpose

Defines how the gateway `ext_authz` check determines the model and MCP tool a request targets, which requests it rejects because they cannot be evaluated reliably, and how it handles client-supplied `x-jennah-*` headers.

## Requirements

### Requirement: The target model is resolved from the request path or body only
`ext_authz` SHALL resolve the target model from a recognized model path (Bedrock `/model/<id>/...`; other changes may add forms) or from the body's `model` field, and the MCP tool from `params.name` of a `tools/call` body, all matched exactly as written. It SHALL NOT read either from a client header. These body values come from the forwarded body, or from gateway-computed metadata when the gateway declares that source.

#### Scenario: Client header names an allowed model while the body names a denied one
- **WHEN** a request to `/v1/chat/completions` carries header `x-jennah-model: allowed-cheap-model` and body `{"model":"denied-expensive-model"}` under a policy that allows only `allowed-cheap-model`
- **THEN** `ext_authz` evaluates `denied-expensive-model` and rejects the request with HTTP `403` and `policy_denied`

#### Scenario: Differently cased model key
- **WHEN** a request body is `{"model":"denied-expensive-model","MODEL":"allowed-cheap-model"}` under a policy that allows only `allowed-cheap-model`
- **THEN** `ext_authz` evaluates `denied-expensive-model`, the key the provider reads, and rejects the request with HTTP `403`

#### Scenario: Differently cased tool name
- **WHEN** a `/mcp` request body is `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"shell:exec","NAME":"memory:query"}}` under a rule that denies tools matching `shell:*`
- **THEN** `ext_authz` evaluates `shell:exec`, the key the MCP server reads, and rejects the request with HTTP `403`

### Requirement: A path model and a body model must name the same model
When both the request path and the body name a model and the two name different models, `ext_authz` SHALL treat the request as invalid and reject it with HTTP `400` and `invalid_request_error` before any policy rule runs, with audit reason `model_mismatch`. The Bedrock form compares the two byte for byte; a later path form defines which body spellings name its model.

#### Scenario: Path model and body model disagree
- **WHEN** a request to `/model/allowed-cheap-model/converse` carries body `{"model":"denied-expensive-model"}`
- **THEN** `ext_authz` rejects the request with HTTP `400` and `invalid_request_error` before evaluating any policy rule, and records an audit event with reason `model_mismatch`

#### Scenario: Path and body differ only in case
- **WHEN** a request to `/model/anthropic.claude-sonnet-4/converse` carries body `{"model":"Anthropic.Claude-Sonnet-4"}`
- **THEN** `ext_authz` rejects the request with HTTP `400` and `invalid_request_error` before evaluating any policy rule, and records an audit event with reason `model_mismatch`

### Requirement: A request body that cannot be parsed is rejected before policy evaluation
When a request carries a non-empty body that is not one JSON object, repeats a top-level key, has a `tools/call` `params` that is not an object with unique keys, or has a `model`, `jsonrpc`, `method`, or `params.name` value that is not a string, `ext_authz` SHALL reject it with HTTP `400` and `invalid_request_error` after authentication and rate limiting, before any rule or default effect, and SHALL audit it as `unparseable_body`. An empty or whitespace-only body SHALL remain evaluable.

#### Scenario: Body truncated by the proxy
- **WHEN** the proxy forwards the first 65536 bytes of a 70 KiB request whose `model` field lies past the cut, under `gateway.defaultEffect: allow` and a deny rule on that model
- **THEN** `ext_authz` rejects the request with HTTP `400` and the deny rule is never bypassed by an empty model

#### Scenario: Same request forwarded intact
- **WHEN** the proxy forwards the complete 70 KiB body of that request
- **THEN** `ext_authz` evaluates the body model and rejects the request with HTTP `403` under the deny rule

#### Scenario: Non-string model
- **WHEN** a request body is `{"model":123}`
- **THEN** `ext_authz` rejects the request with HTTP `400` and records an audit event with reason `unparseable_body`

#### Scenario: Repeated model key
- **WHEN** a request body is `{"model":"allowed-cheap-model","model":"denied-expensive-model"}`
- **THEN** `ext_authz` rejects the request with HTTP `400` and records an audit event with reason `unparseable_body`

#### Scenario: Unauthenticated caller cannot probe body handling
- **WHEN** a request with an unparseable body carries no credential
- **THEN** `ext_authz` rejects it with HTTP `401`

### Requirement: Client-supplied governance headers never reach the upstream
On an allowed request, `ext_authz` SHALL overwrite every `x-jennah-*` header it injects and SHALL remove every other `x-jennah-*` header the client sent. `x-jennah-approval-id` is the only client-supplied `x-jennah-*` header the check reads, and it is not forwarded.

#### Scenario: Forged governance headers on an allowed request
- **WHEN** an allowed request carries `x-jennah-role: root`, `x-jennah-policy-id: forged`, `x-jennah-extra: forged`, and `x-jennah-approval-id: apr-1`
- **THEN** the upstream receives the role and policy ID that Jennah resolved, and `x-jennah-extra` and `x-jennah-approval-id` are listed in the headers to remove

### Requirement: The example proxy configuration forwards complete bodies
`deploy/postgres/agentgateway.example.yaml` SHALL set `allowPartialMessage: false` on every `ext_authz` route that includes the request body, and SHALL document how to size `maxRequestBytes`.

#### Scenario: Body over the configured limit
- **WHEN** a request body exceeds `maxRequestBytes` on a route configured from the example
- **THEN** the proxy rejects the request instead of forwarding a truncated prefix to `ext_authz`

### Requirement: A gateway can send request facts instead of the request body
`ext_authz` SHALL accept the target model, JSON-RPC version and method, and MCP tool from gateway-computed metadata (`jennah.request`) when the gateway's static context declares `jennah.request_source: metadata` and no body is forwarded. A forwarded body SHALL take precedence over metadata. A model from metadata SHALL follow the same path and body agreement rule as a model from the body.

#### Scenario: Remote gateway sends only the model name
- **WHEN** a remote gateway declares the metadata source and sends `{"body":"object","model":"denied-model"}` with no request body, under a policy that denies `denied-model`
- **THEN** `ext_authz` rejects the request with HTTP `403` and `policy_denied`, without having received any prompt text

#### Scenario: Remote gateway sends only the tool name
- **WHEN** the metadata names method `tools/call` and tool `shell:exec`, under a rule that denies tools matching `shell:*`
- **THEN** `ext_authz` rejects the request with HTTP `403`

#### Scenario: Request without a body
- **WHEN** the metadata reports `{"body":"empty"}`
- **THEN** `ext_authz` evaluates the request on its path, host, and caller, as it does for an empty forwarded body

#### Scenario: Path model disagrees with the metadata model
- **WHEN** a request to `/model/allowed-cheap-model/converse` arrives with metadata model `denied-expensive-model`
- **THEN** `ext_authz` rejects the request with HTTP `400` and records reason `model_mismatch`

#### Scenario: Both a body and metadata arrive
- **WHEN** the body names `denied-model` and the metadata names `allowed-model`
- **THEN** `ext_authz` evaluates `denied-model`

### Requirement: Missing or malformed request facts are rejected before policy evaluation
When the gateway declares the metadata source and forwards no body, `ext_authz` SHALL reject the request with HTTP `400`, `invalid_request_error`, and audit reason `unparseable_body` if the metadata is missing, reports a body that is not a JSON object, omits a field or carries a non-string one, or names a `tools/call` without a tool. The check SHALL run after authentication and rate limiting, and before any rule or default effect.

#### Scenario: Gateway could not read the body
- **WHEN** a prompt exceeds the gateway's buffer limit, so the declaration arrives without metadata, under `gateway.defaultEffect: allow`
- **THEN** `ext_authz` rejects the request with HTTP `400` and reason `unparseable_body`, and does not evaluate it as a request without a model

#### Scenario: JSON-RPC batch
- **WHEN** the metadata reports `{"body":"other"}`
- **THEN** `ext_authz` rejects the request with HTTP `400` and reason `unparseable_body`

#### Scenario: Tool call without a tool name
- **WHEN** the metadata names method `tools/call` and an empty tool
- **THEN** `ext_authz` rejects the request with HTTP `400` and reason `unparseable_body`

### Requirement: A remote gateway must supply request facts
When a call authenticated with a `jennah_gw_` token carries neither a body nor the metadata source declaration, and its HTTP method is not `GET`, `HEAD`, `DELETE`, or `OPTIONS`, `ext_authz` SHALL reject it with HTTP `400` and audit reason `request_source_missing`, after authentication and rate limiting and before any rule or default effect.

#### Scenario: Remote gateway configured with neither source
- **WHEN** a gateway authenticated with a `jennah_gw_` token sends a `POST` check with no body and no declared source
- **THEN** `ext_authz` rejects the request with HTTP `400` and reason `request_source_missing`, and the message names both settings
