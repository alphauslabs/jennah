## ADDED Requirements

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

## MODIFIED Requirements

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
