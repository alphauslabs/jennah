# Tasks

Prerequisite (met): `harden-gateway-request-extraction` is implemented and archived. Task 3.2 extends the `ParseBody` function it adds.

## 1. Policy API and storage

- [x] 1.1 In `alphauslabs/jennah-api`, add `approvers`, `approval_quorum`, and `approval_ttl_seconds` to the gateway policy message and its upsert request (design D1), release the next minor version, and bump `jennah-sdk-go` in `go.mod`. Verify `buf lint` and breaking-change checks pass and that the Go, TypeScript, and Python SDKs are published.
- [x] 1.2 Add the three fields to `gatewaystore.Policy`, the Spanner and PostgreSQL DDL (idempotent `ADD COLUMN IF NOT EXISTS`), reads, writes, and `ValidatePolicy`. Verify with conformance cases on both backends for round trip, defaults, each refusal in the spec, and a policy row written before the columns existed.
- [x] 1.3 Map the fields in `jennah/services/gateway.go`, checking addressability and the external-approver grant on upsert. Verify with service tests for a member, an allowlisted address, an unknown address, and a tier without external approvers.
- [x] 1.4 Add `approvers`, `approvalQuorum`, and `approvalTTL` to `GatewayPolicyConfig`, and `maxApprovalRequestsPerHour` to `GatewayConfig`, with startup validation and a commented example in `deploy/postgres/config.example.yaml`. Verify with config tests, including the existing check that commented blocks use known fields.

## 2. Approval lookup and use (`pkg/approvals`)

- [x] 2.1 Add the `GatewayActionDigest` and `GatewayUsedAt` columns and the index on both backends, and a `GatewayActionDigest` field on `CreateInput` that is written only when set (design D5). Verify DDL idempotency tests pass, that migrating a database created from the previous DDL succeeds, and that existing reads do not select the new columns.
- [x] 2.2 Add `LatestByGatewayAction`, `UseGatewayApproval`, and `ErrAlreadyUsed` to `approvals.Backend` on both backends. Verify with conformance cases: newest approval wins; other enterprises are not visible; pending, rejected, cancelled, expired, and used approvals are refused; `Status` and decisions are unchanged after use; and 20 concurrent uses produce exactly one success.
- [x] 2.3 Refuse request keys starting with `jennah-gateway/` in `CreateApproval`. Verify with a service test.

## 3. The action (`pkg/gateway`)

- [x] 3.1 Add `pkg/gateway/action.go` with the canonical JSON walk, its limits, and the digest (design D2 and D3). Verify with table tests covering key order, whitespace, string escapes, `1` against `1.0` and `1e0`, huge exponents, type differences, array order, nested repeated keys, unpaired surrogates, invalid UTF-8, integers beyond float64 precision, size and depth limits, and absent arguments; a test that changing each digest input changes the digest; and a fuzz test that canonical output is stable.
- [x] 3.2 Keep the raw `params.arguments`, the raw JSON-RPC `id`, and the untrimmed tool name on `RequestInfo` in `ParseBody`. Verify with unit tests that arguments and `id` are kept byte for byte and never reach a log line or a `gatewaystore.Event`, and that both are marked absent when the facts come from gateway metadata.

## 4. Asking and admitting

- [x] 4.1 Extract the shared creation path from `CreateApproval` into an `ApprovalRequester` in `jennah/services`, with entitlements resolved from the identity, platform-written title and summary, and the derived request key (design D4 and D6). Verify that existing approval service tests pass unchanged, and add tests for attribution to a key and to a user, a key without approval permissions, a tier without external approvers, and concurrent creation producing one approval.
- [x] 4.2 Add the bounded background delivery worker, releasing claims when its queue is full or the process stops. Verify with a mail sender that blocks: creation returns at once, the message is sent once, and a full queue leaves the message to the sweep.
- [x] 4.3 Replace the approval step in `Server.Check` with the flow in design D4 for `tools/call` requests, moved after the budget check, and wire the requester in `jennah/subcmds/run.go`. Verify with a test for each tool-call scenario in the spec, including store failures at lookup, create, and use.
- [x] 4.4 Add the per-caller creation limit. Verify that varied calls stop at the limit, that pending and approved calls do not count, and that `0` disables it.
- [x] 4.5 Apply the rule for other requests (design D7). Verify with the model-policy scenarios in the spec and that the existing model cases in `TestExtAuthzEndToEndPoliciesApprovalsAndRateLimit` still pass.
- [x] 4.6 Answer held tool calls with an `isError` tool result over HTTP `200`, and add `error.reason` to the HTTP `403` kept for other requests (design D8). Verify with a test for each reason, for integer, string, missing, and invalid `id` values, for a held call sent as metadata (design D10), that the gRPC status is non-zero, that the result decodes with the MCP Go SDK, and that the `403` type and `x-jennah-approval-required` header are unchanged.
- [x] 4.7 Record the specific reason on denial events with status `403` (design D9). Verify with a test that a held call produces one denial event, that its response carries no dynamic metadata, and that a span with HTTP status `200` and no `x-jennah-org-id` records no event and no usage.

## 5. CLI, console, and documentation

- [x] 5.1 Add `--approvers`, `--approval-quorum`, and `--approval-ttl` to `jnh gateway policies set`, show them in policy output, and correct the `--require-approval` help. Verify with `jnh` tests, including `--dry-run` output.
- [x] 5.2 Add approvers, quorum, and lifetime to the policy form and table in `app/src/components/AgentGateway.tsx`, `app/src/lib/gateway.ts`, `app/src/lib/backend.ts`, and the policies route, and flag tool policies that have no approvers. Verify `npm test`, `npx tsc --noEmit`, and `npm run build` pass.
- [x] 5.3 Update `docs/docs/approvals.md` (correct "Enforcement model", and add a section on gateway-enforced approvals covering the flow, the reasons, single use, rejection, and the limits in design "Risks"), `docs/docs/cli.md`, the gateway section of `docs/docs/self-hosting.md` (with an MCP route that forwards the body for remote gateways, in the console config too if it gains one), and a comment in `deploy/postgres/agentgateway.example.yaml` saying that the `extAuthz` cache must stay off on routes with approval policies. Verify `mkdocs build --strict` passes.

## 6. Integration verification

- [x] 6.1 Run `goimports`, `make`, and `go test ./...` against PostgreSQL 16 and the Spanner emulator, and confirm all pass.
- [x] 6.2 With `make dev-up`, Mailpit, and an approval policy on one MCP tool, send the call through `agentgateway` with a key that cannot create approvals: confirm that the caller receives the `isError` result and that the tool did not run, confirm one email showing the exact arguments, approve it, and confirm that the repeated call is admitted once, that a third call asks again, and that changed arguments and a second key are each asked for separately. Repeat with a remote gateway that uses a gateway token, metadata on its LLM route, and the body on its MCP route.
- [x] 6.3 Repeat 6.2 from at least two real MCP clients, and record for each whether the model sees the pending message and repeats the call after approval. If either does not, resolve it in the spec and design before release.
  - Claude Code 2.1.351 (Haiku and Sonnet) and Gemini CLI 0.74.0 (`gemini-3.8-flash`), through a remote gateway: the model saw the pending message, told the user, and after being told of the approval repeated the same call, which ran once. After a rejection, neither got it through or caused another email.
  - Claude at first took the UTC deadline for one that had passed, because it knew only the local date. The message now also says how long is left.

## Workflow follow-up

- Archive this change before enabling the gateway on `jennah-gw.alphaus.cloud`.
- Put the breaking changes and the policy update in the release notes.
- In `jennah-enterprise`, bump the `jennah` and SDK versions and run `jennah migrate` before the release.
