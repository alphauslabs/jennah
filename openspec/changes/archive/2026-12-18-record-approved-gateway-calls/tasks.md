# Tasks

## 1. Record the admission

- [x] 1.1 In `pkg/gateway`, when a held tool call is admitted on its approval (`useApproval`) or a request on a presented approval, queue one event:
  - outcome `allow`
  - reason `approval_admitted <approval ID>`
  - the caller, role, gateway token, policy, method, path, model, MCP method, and tool
  - HTTP status 0, no tokens, and pricing not applicable

  Use the existing asynchronous event queue (the one denials use), and keep the arguments out.
- [x] 1.2 In `pkg/gatewaystore`, skip `allow` rows whose reason starts with `approval_admitted` when the usage summary counts requests, on Spanner and PostgreSQL. Add a conformance case.
- [x] 1.3 Tests:
  - one admission event per approved tool call, recorded even with no trace
  - one per presented approval
  - none for `approval_pending`, `approval_used`, or `approval_rejected`
  - no arguments in the event
  - the usage summary counts an admitted call with its trace once

## 2. Docs and release

- [x] 2.1 `approvals.md` (Gateway-enforced approvals) and `gateway.md` (traffic log): an approved call shows as an allowed row with `approval_admitted <ID>`, followed by the gateway's own row for the call's result.
- [x] 2.2 Run the full suite on fsys and the strict docs build. Bump the agentgateway module READMEs' `?ref=` to v0.7.5, since the release also carries the module scaling changes (6fcf4ab), which the release notes mention. With the user's OK, commit, push, and release v0.7.5. Then bump `jennah-enterprise`, release the server, and confirm on Jennah Cloud that an approved call shows its admission row.
