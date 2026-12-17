# Design: Harden Gateway Request Extraction

## Context

`pkg/gateway.ExtractRequest` normalizes an Envoy `AttributeContext_HttpRequest` into `RequestInfo` (method, path, credential, approval ID, model, MCP method, and MCP tool). `Server.Check` authenticates the caller, applies the per-enterprise rate limit, builds `PolicyInput` from `RequestInfo`, evaluates `PolicySet`, and on allow injects `x-jennah-*` headers with `OVERWRITE_IF_EXISTS_OR_ADD` and removes a fixed set of headers.

`agentgateway` forwards the request body to `ext_authz` according to `includeRequestBody` (`maxRequestBytes`, `allowPartialMessage`). Nothing in the repository sets `x-jennah-model` or `x-jennah-mcp-tool` before `ext_authz` runs; those headers exist only as Jennah's own output to the upstream.

## Decisions

### D1. The model is resolved from the path or the body, never from a client header

`ExtractRequest` reads `x-jennah-approval-id` and nothing else under the `x-jennah-` prefix. The model is `extractModelFromPath` (the Bedrock `/model/<id>/...` form here; `add-hybrid-gateway` extends the same function for `/models/<model>:<action>` paths) or the body's `model` field. When both are present they must name the same model; otherwise `RequestInfo.Invalid` is `model_mismatch` and `Model` keeps the path value for the audit line. For the Bedrock form the comparison is byte-exact. `extractModelFromPath` also reports which form matched, kept in `RequestInfo.PathForm` (`bedrock` in this change, empty when no form matched), and `ParseBody` applies that form's equivalence when it compares the body model with the path model. A path form added by a later change registers its name and its body mapping in those two places (for example the Gemini convention of `models/<id>` in the body), so a client following the provider's documented body shape is never rejected.

Alternative considered: keep the header as a fallback when both path and body are empty. Rejected, because no component sets that header before the check, and a fallback keeps the spoof open for any route with no path model and no JSON body.

### D2. A present body that does not parse marks the request invalid, regardless of configured rules

`extractFromJSONBody` returns `(bodyModel, ok)`. `topLevelFields` walks the token stream into exact-key top-level fields: `ok` is false for anything other than one JSON object, for a repeated top-level key, for content after the object, or for a `model`, `jsonrpc`, or `method` value that is not a string. For `tools/call`, `params` is decoded with the same walk: a repeated key or a non-string `name` also fails. When `ok` is false and the body is non-empty after trimming whitespace, `RequestInfo.Invalid` is `unparseable_body`. An empty or whitespace-only body is still evaluable (GET routes, SSE streams).

String values are trimmed of surrounding whitespace before use, as the code did before this change; the byte-for-byte comparison of D1 is on the trimmed values, so a padded model name cannot slip past a deny rule that the provider would still serve. A path model that matched a form stays the model policy sees even when the body spells it differently.

Exact keys matter because `encoding/json` struct decoding matches keys case-insensitively and keeps the last duplicate, while `agentgateway`'s provider code reads the exact `model` key, and the MCP server behind `jennah-proxy` reads the exact `name` key. `{"model":"a","MODEL":"b"}` therefore names `a` to both sides, `{"name":"shell:exec","NAME":"memory:query"}` names `shell:exec`, and a repeated key is refused rather than guessed.

Alternative considered: deny only when at least one rule references `models` or `mcpTools`, so path-only policies keep accepting non-JSON bodies. Rejected, because the check would have to inspect static rules, the per-enterprise database rules that `add-gateway-governance` adds, and any extension `PolicyEvaluator` that reads the `model` attribute. A single branch in extraction survives that rewrite unchanged. The example routes (`/v1/`, `/mcp`) carry JSON bodies only; a route that must carry other bodies can drop `includeRequestBody`.

### D3. Invalid requests are denied after authentication and before policy

`Check` returns HTTP `400` with error type `invalid_request_error` and a message naming the reason, using gRPC code `InvalidArgument`. The denial is placed after `ResolveBearer` and the rate limiter so unauthenticated callers still get `401` and cannot probe body handling (the body is not parsed before authentication, D7), and before role lookup and policy evaluation so no rule ever sees an empty model from a cut body. The audit event carries `reason: unparseable_body` or `reason: model_mismatch`, and the denial is queued as a gateway store event like the other post-authentication denials.

### D4. Every client `x-jennah-*` header is stripped

`ExtractRequest` records the lowercase names of all inbound `x-jennah-*` headers in `RequestInfo.ClientHeaders`. `allowResponse` adds each one that is not among the headers Jennah injects to `HeadersToRemove`. Headers Jennah injects already overwrite the client copy. `x-jennah-approval-id` is consumed by the check and is not forwarded.

### D5. The example proxy configuration rejects oversize bodies at the edge

Both `includeRequestBody` blocks in `deploy/postgres/agentgateway.example.yaml` set `allowPartialMessage: false` and `maxRequestBytes: 4194304` (4 MiB, the same cap `jennah-proxy` applies to MCP bodies). A comment tells operators to size the limit for their longest prompt. With `allowPartialMessage: false`, a body over the limit is rejected by the proxy; D2 remains the backstop for any deployment that still forwards partial bodies.

### D6. The ext_authz gRPC server accepts 8 MiB messages

`runExtAuthzGrpc` passes `grpc.MaxRecvMsgSize(8 << 20)`. grpc-go's default receive limit is exactly 4 MiB, the same as the example `maxRequestBytes`, so a complete body near the cap plus headers and attributes would be refused as `ResourceExhausted`, which `agentgateway` turns into an unaudited `failureMode: deny`.

The OTLP `TraceService` shares that server when `otlpAddr` is empty or equal to `extAuthzAddr`, so it accepts 8 MiB exports too, and `runOTLPGrpc` gets the same option so a separate OTLP listener behaves the same. grpc-go decodes a message before the handler checks the shared secret, as it does today at 4 MiB; the limit doubles the bytes an unauthenticated caller can make the server read per call, and nothing else. Accepted as a trade-off: a deployment that exposes the port publicly (`add-hybrid-gateway`) relies on `requireAuth` and network policy, not on the frame size.

### D7. The body is parsed only after authentication

`ExtractRequest` reads the method, path, host, credential, approval ID, client `x-jennah-*` header names, and the path model. `ParseBody` fills the body model, MCP method, MCP tool, and `Invalid`, and `Check` calls it after `ResolveBearer` succeeds and before `allowRate`. An unauthenticated caller therefore never makes the server walk a 4 MiB body, while a rate-limited denial still records the model and tool it was throttled on. A throttled caller holds a valid credential, so the parse cost it can cause is bounded by its own key.

## Risks / Trade-offs

- **Oversize prompts.** Operators who keep a small `maxRequestBytes` will see edge rejections for long prompts or image-bearing bodies instead of silent default-effect evaluation. The comment in the example configuration states the behaviour.
- **JSON-RPC batches.** A JSON array body is not a JSON object and is now rejected with `400`. The MCP server behind `jennah-proxy` accepts a batch only from clients on protocol versions before 2025-06-18, so those clients lose batching through the gateway. Accepted.
- **Throttled callers still cost a parse.** Under D7 the body is parsed before `allowRate`, so an enterprise over its request limit still makes the server walk up to 4 MiB per call before the `429`. Accepted: the caller holds a valid credential for that enterprise, the proxy already buffered the same bytes, and the alternative (parse after `allowRate`) drops the model and tool from every `rate_limited` event, which the design chose to keep.
- **401 audit events carry no body fields.** Under D7 the body is parsed after `ResolveBearer`, so the `missing_credentials` and `invalid_credentials` audit lines record method and path only, with no model, MCP method, or MCP tool. These denials carry no identity either, and the body of an unauthenticated request is untrusted input, so the loss is accepted.
- **8 MiB frames for OTLP.** Unauthenticated callers can make the gRPC server decode 8 MiB per export call instead of 4 MiB before the secret check rejects them (D6).
- **Strict bodies.** A repeated top-level key, content after the object, or a non-string `model` is now `400`. Well-formed SDK clients send none of these.
