# Proposal

## Why

A gateway rule with `requireApproval` accepts any approval ID in the caller's enterprise that is `APPROVED` and unexpired. It never compares the approval with the request, so an approval for a $42 refund also admits a $42,000 refund, a different gated tool, or the same refund fifty times. The agent also creates the approval, so the agent chooses who is asked and how the action is described. An approval rule should let the administrator decide both what needs approval and who gives it. This must be closed before the gateway is exposed publicly.

## What Changes

- **Policies name the approvers.** A gateway policy with `requireApproval` gains approvers, a quorum rule, and a lifetime, set through the API, `jnh`, the console, or static configuration. API keys still cannot change policies.
- **The gateway asks.** When a policy holds an MCP `tools/call` request, the gateway blocks the call and creates the approval itself, addressed to the policy's approvers and showing the exact host, path, tool, and arguments it received. The agent writes none of it.
- **The agent repeats the same call.** The gateway finds the approval by policy, caller, and action, so no approval ID or header is needed. A repeated call while the request is open does not notify anyone again.
- **The agent is told in a form it can read.** A held tool call is answered with HTTP `200` and an MCP tool result marked `isError`, saying that the call did not run and should be repeated after approval. MCP clients pass tool results to the model, while an HTTP `403` is commonly shown as a login or transport failure.
- **One approval admits one exact call.** Any change to the action, the caller, or the policy's approval settings is a different request. An approval is marked used in the same step that admits the call.
- **New requests are limited per caller**, so an agent that varies its arguments cannot flood approvers.
- **BREAKING**: tool calls held for approval are no longer answered with HTTP `403`. For tool calls, `x-jennah-approval-id` is ignored, and approvals created through the Approvals API no longer satisfy a policy. A policy that holds tool calls but names no approvers refuses them. There is no compatibility switch.
- **Other requests** held by a policy (for example, LLM calls gated by model) keep the `x-jennah-approval-id` check. If the policy names approvers, the approval must have been put to exactly those approvers under that quorum.

### Non-Goals

- Exact binding, or gateway-created requests, for LLM calls. Prompts differ on every call, so they need a different rule, tracked as a follow-up.
- Conditions on arguments, such as "only refunds over $100".
- Approvals valid for several uses or for a range of values.
- Escalation, reminders, roles as approvers, or N-of-M quorum.
- Reporting the used state in the Approvals API.

## Capabilities

### New Capabilities

- `gateway-approval-binding`: how a gateway approval rule holds a request, who is asked, what they are shown, and when their decision admits the request.

### Modified Capabilities

None. `gateway-governance` covers policy storage and evaluation and has no requirement describing approvals. Its existing requirements are unchanged.

## Impact

- **Remote gateways:** an MCP route whose tools need approval must forward the request body to Jennah, because approvers are shown the arguments. LLM routes are unaffected, and prompts stay in the client's network.
- **Depends on `harden-gateway-request-extraction` (archived, released in `v0.6.2`).** Binding needs the gateway and the MCP server to read the same tool name from the same body, and needs truncated bodies and JSON-RPC batches refused. That change is done.
- **Follows `add-hybrid-gateway` (archived), and precedes enabling the gateway in Jennah Cloud.**
- **API and SDKs (`jennah-api`, `jennah-sdk-{go,ts,py}`):** additive fields on the gateway policy messages, in `v0.86.0`.
- **Code:** `pkg/gateway`, `pkg/gatewaystore`, `pkg/approvals` (both storage backends and conformance suites), `jennah/services`, `jennah/app/config.go`, `jennah/subcmds/run.go`, `jnh`, and the console policy form in `app/`.
- **Storage:** additive nullable columns on the policy and approval tables, and one index. Run `jennah migrate` before rolling out the binary.
- **Docs:** `agentgateway` can cache `ext_authz` answers, which would let one approval admit several calls, so the docs must say to leave that cache off on routes with approval policies. `docs/docs/approvals.md` says Jennah does not intercept tool calls, which is no longer complete. `docs/docs/self-hosting.md` and `deploy/postgres/config.example.yaml` also need updating.
- **Hosted Jennah Cloud:** does not run the gateway today, so no hosted caller is affected.
