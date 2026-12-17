# Tasks: Harden Gateway Request Extraction

## 1. Request extraction (`pkg/gateway/extract.go`)

- [x] 1.1 Remove the `x-jennah-model` header read; resolve the model from `extractModelFromPath` or the body only, record the matched form in `RequestInfo.PathForm`, and mark `model_mismatch` when both are present and name different models under that form's rule (design D1)
- [x] 1.2 Return `(bodyModel, ok)` from `extractFromJSONBody` and mark `unparseable_body` when a present body does not parse (design D2)
- [x] 1.5 Decode the body as one exact-key JSON object in `topLevelFields`; refuse repeated keys, trailing content, non-object bodies, and non-string `model`, `jsonrpc`, or `method` values; decode `tools/call` `params` with the same walk and require a string `name`; treat a whitespace-only body as empty (design D2)
- [x] 1.6 Move body parsing into `ParseBody`, called by `Check` after `ResolveBearer` succeeds and before `allowRate` (design D7)
- [x] 1.3 Record inbound `x-jennah-*` header names in `RequestInfo.ClientHeaders` (design D4)
- [x] 1.4 Reword the header-name comment to describe what the code does

## 2. Check and allow response (`pkg/gateway/extauthz.go`)

- [x] 2.1 Deny invalid requests with HTTP `400` (`invalid_request_error`) after authentication and rate limiting, before role lookup and policy evaluation, with an audit event carrying the reason (design D3)
- [x] 2.2 Strip every client `x-jennah-*` header that Jennah does not inject (design D4)
- [x] 2.3 `jennah/subcmds/run.go`: `grpc.MaxRecvMsgSize(8 << 20)` on the ext_authz server and on the separate OTLP server in `runOTLPGrpc` (design D6)

## 3. Tests (`pkg/gateway/extauthz_test.go`)

- [x] 3.1 `TestExtractRequestIgnoresClientModelHeader`: header never overrides body or path; path and body mismatch, including a case-only difference; truncated body; empty body. Body cases call `ExtractRequest` then `ParseBody` (design D7)
- [x] 3.2 `TestExtAuthzDeniesTruncatedBodyBeforePolicy`: intact body hits the deny rule, the same body cut at 64 KiB gets `400`, path and body mismatch gets `400`, audit reasons recorded
- [x] 3.3 `TestExtAuthzClientHeadersCannotSpoofPolicyOrUpstream`: spoofed model header is denied, forged governance headers are overwritten, unknown client `x-jennah-*` headers and `x-jennah-approval-id` are removed
- [x] 3.4 `TestParseBodyRejectsAmbiguousBodies`, through `ExtractRequest` then `ParseBody`: exact-case `model` key, repeated key, `null`, array, trailing content, non-string model, whitespace-only body; exact-case `params.name`, repeated `name`, non-string `name`; MCP params still read
- [x] 3.5 Unauthenticated requests return `401` without the body being parsed; a rate-limited request returns `429` with the body model and tool in its audit event
- [x] 3.6 Update the body assertions in the existing `TestGlobMatchAndExtractRequest` to go through `ParseBody` (design D7)

## 4. Configuration and documentation

- [x] 4.1 `deploy/postgres/agentgateway.example.yaml`: `allowPartialMessage: false`, `maxRequestBytes: 4194304`, and an operator comment on both routes (design D5)
- [x] 4.2 `SECURITY.md`: describe header and body handling as implemented
- [x] 4.3 Run `goimports`, `CGO_ENABLED=0 go test -count=1 ./pkg/gateway/`, and `make`
