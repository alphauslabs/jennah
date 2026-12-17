# Design

## Context

See `proposal.md` for motivation. The current state that shapes the approach:

- `Server.verifyApproval` (`pkg/gateway/extauthz.go`) takes only an enterprise ID and an approval ID, and runs before the budget check.
- `gatewaystore.Policy`, `gateway.Rule`, and `GatewayPolicyConfig` have `RequireApproval` and no approvers. `approvals.Create` refuses a request with none.
- `approvals.Create` is idempotent on `(enterprise, agent, request_key)` through a unique index, and returns `AlreadyExisted` with no tokens on a replay.
- Creation, ceilings, external-approver grants, and inline mail live in `approvalService` (`jennah/services`). Ceilings and grants read entitlements from the request context, and treat a context without them as unrestricted. The gateway listener has no entitlements interceptor. The approval ceilings are report-only today.
- Inline delivery can take up to 20 seconds per message. New approver rows are committed with a claim hold, and the sweep sends whatever was released or not sent.
- Email and console decode the payload through float64.
- A remote gateway can send request facts as metadata instead of the body (`add-hybrid-gateway` D7). They hold the tool name, but not its arguments or the JSON-RPC `id`.
- `harden-gateway-request-extraction` refuses repeated keys in the body and in `params`, but does not look inside `params.arguments`.

## Goals / Non-Goals

**Goals:**
- Nothing the agent sends chooses who is asked or how the action is described.
- Fail closed on every ambiguous input and every store error.
- Work across replicas and on both storage backends.
- Work for MCP clients that cannot set a header on one call.

**Non-Goals:**
- Protecting calls that do not pass through the gateway.
- Holding the HTTP request open until a person decides.

## Decisions

### D1. Approval settings live on the policy

`Policy` and `Rule` gain `Approvers []string`, `ApprovalQuorum`, and `ApprovalTTL`. The proto fields are `approvers`, `approval_quorum` (a `GatewayApprovalQuorum` of `ANY_ONE` or `ALL`; `approval.v1.Quorum` also holds a rule for questions that a policy cannot use, and importing it would tie the two API packages together), and `approval_ttl_seconds`; static configuration uses `approvers`, `approvalQuorum`, and `approvalTTL`. The limits are those of the Approvals API: at most 25 approvers and 30 days. Emails are stored trimmed and lowercased.

`UpsertGatewayPolicy` checks that each approver is addressable and that the tier allows external ones. `approvals.Create` checks again when the gateway asks, because membership and the allowlist can change; that failure becomes `approval_not_configured`. Static rules are checked for syntax at startup, must have an `id` when they name approvers, and are checked for addressability only when used.

Alternative considered: the agent creates the approval and the gateway verifies that its approvers match the policy. Rejected for tool calls because the agent would still write the title and summary, would need permission to create approvals, and would have to copy the action exactly. It is the rule kept for other requests (D7), where the gateway cannot build the request.

### D2. The approval is found by an action digest

The digest is SHA-256 over length-prefixed fields: a version, the policy ID, sorted approvers, quorum, lifetime, caller kind and ID, host, path, tool name, and canonical arguments (D3). It is stored in a new `GatewayActionDigest` column that only the gateway can set; the public API has no field for it. An approval created through the API therefore can never satisfy a tool policy, whatever its content.

Including the policy's approval settings means a decision by people the administrator has since replaced does not count.

`host` and `path` are the values `ext_authz` receives, with the query string removed. The tool name is used exactly as sent. The caller is the API key ID, or the user ID for a session; an identity without one is refused.

Alternative considered: returning an ID that the agent sends back in `x-jennah-approval-id`. Rejected because the gateway must look up by action anyway to avoid asking twice, MCP clients generally configure headers per server rather than per call, and an ID adds ways to fail without adding security. The ID is still returned so that a client can wait on it.

### D3. Arguments have one canonical form

A new `pkg/gateway/action.go` walks `arguments` as a token stream with numbers kept as text, and writes sorted keys and numbers reduced to sign, digits, and exponent without expanding the exponent (so `1e1000000000` costs nothing).

The walk refuses, as `action_unbindable`:
- a repeated key at any depth, because parsers disagree on which value wins;
- invalid UTF-8 or an unpaired surrogate escape, because Go replaces both with U+FFFD and different strings would become equal;
- a number whose exact value differs from its float64 round trip, because the approver would be shown a different number;
- arguments over 64 KiB or nested deeper than 64 levels, because they are stored and emailed.

These checks apply only to held tool calls.

Alternative considered: `encoding/json` with `reflect.DeepEqual`. Rejected because it silently keeps the last repeated key and rounds large integers.

### D4. One open request per action, using existing idempotency

For a held tool call, `Check` reads the newest approval with the digest and acts on its state:

| Newest approval for the digest | Result |
| --- | --- |
| None, used, or past its deadline | Create, then reject with `approval_pending` |
| Pending | Reject with `approval_pending` |
| Rejected or cancelled | Reject with `approval_rejected` |
| Approved | Mark used and admit |

The request key is `jennah-gateway/` plus a hash of the digest and the previous approval's ID (empty for the first). Replicas that race see the same previous approval, derive the same key, and the unique index leaves one approval and one set of emails. `CreateApproval` refuses caller-supplied keys with that prefix, so a caller cannot occupy one.

Blocking after a rejection until the deadline stops an agent from asking until someone says yes. The same rule covers cancellation, so a caller cannot cancel and ask again in a loop.

Requests are created with kind `APPROVAL` and expiry disposition `EXPIRE`, so "nobody answered" is distinct from "rejected".

### D5. Use is a conditional write, made last

`approvals.Backend` gains `LatestByGatewayAction` and `UseGatewayApproval`. The second, in one transaction, checks that the approval is `APPROVED`, unexpired, and unused, then sets `GatewayUsedAt`; it returns a new `ErrAlreadyUsed` when it loses a race. The caller that loses gets `approval_used` and does not trigger a new request, so a client that sends a call twice does not ask twice.

Storage is `GatewayActionDigest STRING(64)` and `GatewayUsedAt TIMESTAMP` on `Approvals` (`gateway_action_digest`, `gateway_used_at` in PostgreSQL), with a null-filtered index on enterprise, digest, and creation time. The used time is separate from `Status` because `WaitApproval` callers and list filters treat `APPROVED` as final. Existing approval reads do not select the new columns.

The budget and price checks move ahead of the approval step, which then runs last. A call that will be rejected anyway neither asks nor uses anything.

### D6. The service layer creates and delivers

`gateway.Config` gains an `ApprovalRequester` interface, implemented in `jennah/services` by extracting the shared part of `CreateApproval`. `pkg/gateway` keeps no knowledge of mail, entitlements, or templates.

- Entitlements are resolved from the authenticated identity and attached to the context before ceilings and the external-approver grant are evaluated. Without this they would be treated as unrestricted. A self-hosted server without plans grants the enterprise tier here, because the gateway reads the stored trial tier from the key.
- Delivery runs on a bounded background worker after the create commits, and never inside `Check`. When the worker queue is full or the process stops, claims are released and the sweep sends them. A batch that waited until it can no longer finish within its claim is released too, so that a message is not sent twice.
- The title is `Approve tool call: <tool>`. The summary names the policy and states that the payload is the exact call received. The payload is `{"gateway_action": {host, path, tool, arguments}}`.
- The email and the console write characters that are invisible or reorder text as `\uXXXX`, so that arguments cannot look like something else to the approver. This applies to every approval payload.
- The approval is attributed to the caller, so the existing email opening identifies the API key or member. The caller needs no approval permission, because the policy, not the caller, decided to ask.

Because the approval ceilings are report-only, `gateway.maxApprovalRequestsPerHour` (default 60 per caller, 0 for unlimited) limits creation on each replica. It counts the last hour exactly in memory, because a bucket that refills would allow almost twice the limit in the first hour.

### D7. Requests that are not tool calls

These keep the header check, now with the approver and quorum comparison when the policy names approvers. Approvals with a `GatewayActionDigest` are refused. This closes the "who" gap for model policies without changing how those requests are raised. They are still neither single use nor bound to content.

### D8. Held tool calls are answered with a tool result

For `tools/call`, every reason defined by this capability is returned as HTTP `200`, `application/json`:

```json
{"jsonrpc": "2.0", "id": 7, "result": {"isError": true, "content": [{"type": "text", "text": "Not executed: waiting for human approval (apr-1), which can be given for another 72 hours (until 2026-12-21T09:00:00Z). Repeat this exact call after it is approved."}]}}
```

The MCP specification directs clients to give tool execution errors to the model so that it can act on them. HTTP `403` does not do that: the MCP Go SDK (v1.9.0) starts its OAuth flow when one is configured, and otherwise returns an error holding only the status text unless the body is a JSON-RPC error.

`agentgateway` v1.8.1 forwards the status, headers, and body of a denied `ext_authz` response as given, so this needs no change or extra configuration there. The gRPC status in `CheckResponse` stays non-zero, which is what stops the request; only the HTTP status shown to the client is `200`.

- `ParseBody` keeps the raw JSON-RPC `id`, which is echoed unchanged. A held call without a string or integer `id` cannot be answered this way and gets HTTP `400`.
- The text is written by the platform. It includes the reason, the approval ID, and the deadline with the time left until it, and never includes arguments. The same values are placed in the result's `_meta` under `jennah/approval` for clients that want them as data.
- The two HTTP `400` answers are recorded as `tool_call_id_invalid` and `tool_call_not_forwarded` (D10).
- Deny policies, budgets, and store failures keep their HTTP status. They have the same visibility problem, but changing them affects every gateway caller and is left to a follow-up.

Requests that are not tool calls keep HTTP `403`, type `approval_required`, and the `x-jennah-approval-required` header, with `error.reason` added.

Alternatives considered:
- *A JSON-RPC error with HTTP `200`.* Rejected because clients commonly treat protocol errors as failures and do not show them to the model.
- *MCP URL elicitation.* Rejected because it prompts the person using the agent, who is not the approver.
- *Holding the call open until a decision.* Rejected because approvals take hours and clients and proxies time out.
- *The `agentgateway` MCP guardrail hook (`ExtMcp`).* Rejected because it can only return JSON-RPC errors, and it would be a second integration beside `ext_authz`.

### D9. Held calls are still recorded as denials

Denial events are written by `Check`, independent of the HTTP status, and store `403` as the event's status so existing filters and views keep working. The OTLP receiver derives an outcome from the span's HTTP status, so a span for a held call would look allowed. It is not recorded today because denied responses carry no dynamic metadata, so the span has no `x-jennah-org-id` and is skipped. This change keeps denied responses free of metadata and adds a test that fails if that changes.

### D10. Remote gateways forward the body on MCP routes that need approvals

The approver must see the arguments, so they have to reach Jennah. A gateway chooses its source per route: an MCP route with approvals uses `includeRequestBody`, and LLM routes keep the metadata source, so prompts stay in the client's network. This was settled in `add-hybrid-gateway`.

A held tool call that arrives as metadata has no `id` to answer and nothing to bind, so it is rejected with HTTP `400` and a message naming the setting to change. Tool calls that no policy holds work with either source.

Alternatives considered:
- *Send the arguments in the metadata.* Rejected because the gateway's JSON parser keeps the last of a repeated key and may round numbers, so Jennah would bind and show something other than what the MCP server receives.
- *Send only a hash of the arguments.* Rejected because the approver could not see what they approve.

## Risks / Trade-offs

- [`agentgateway` can cache `ext_authz` answers (`cache` in the `extAuthz` policy, off by default). A cached allow would admit repeated calls on one approval, and a cached denial would hide an approval] → Jennah cannot detect this. The docs and the example configuration state that the cache must stay off on routes with approval policies.
- [Some MCP clients may not show tool errors to the model either, or newer protocol versions may require more fields in a result] → Task 6.3 tests real clients before release.
- [Blocked calls appear as HTTP `200` in proxy access logs] → Documented. Jennah's traffic log is the record of denials.
- [An approved call that fails upstream, or a `Check` that times out after marking use, spends the approval] → Accepted. The gateway cannot tell whether the tool ran, and allowing a retry could run it twice. The next call asks again.
- [Arguments that change on every attempt, such as a timestamp or generated ID, never match] → Documented: gated tools need stable arguments. Ignoring named fields would hide them from the binding and is left out.
- [A signed-in user who is also an approver can approve their own call] → Accepted, because the administrator chose the approvers. API keys can never decide.
- [A supervisor that holds one key and a worker that holds another do not share approvals] → Accepted. The worker's call is asked for under its own key.
- [Arguments may contain secrets, and are emailed to approvers] → Documented next to the policy setting.
- [`params` members other than `name` and `arguments`, and the URL query string, are neither bound nor shown] → Documented. A server that takes action parameters from either should not rely on approval policies.
- [The creation limit is per replica] → The total is bounded by the limit times the number of replicas. A shared limit can follow once the ceilings are enforced.

## Migration Plan

1. On remote gateways, forward the request body on MCP routes whose tools need approval (D10).
2. Release the API and SDKs with the new policy fields.
3. Run `jennah migrate`. The columns are nullable and safe with the old binary running.
4. Before rolling out, add approvers to policies that hold tool calls. With the old binary the fields cannot be set, so deployments using such policies should expect `approval_not_configured` between rollout and the policy update, or disable the policies for that window only if they accept the calls being ungated.
5. Roll out the new binary. During a rolling update, old replicas still accept unbound approvals, so the guarantee starts when the last old replica stops.

Rollback is deploying the previous binary, which restores the unbound check and ignores the new columns.
