# gateway-approval-binding Specification

## Purpose

Defines how a gateway approval rule holds a request, who is asked, what they are shown, and when their decision admits it, so that an administrator's policy, not the agent, decides what needs approval and who gives it.

## Requirements

### Requirement: Approval policies name who is asked
A gateway policy that requires approval SHALL accept a list of approver email addresses, a quorum of `any one` or `all`, and a lifetime. Quorum SHALL default to `any one` and lifetime to 72 hours. The platform SHALL refuse to save approvers on a policy that does not require approval, a policy that requires approval for named MCP tools without approvers, and an approver the enterprise may not address.

#### Scenario: Administrator creates an approval policy
- **WHEN** an administrator saves a policy for tools `refund:*` that requires approval from `dana@acme.example`
- **THEN** the policy is stored and returned with that approver, quorum `any one`, and a lifetime of 72 hours

#### Scenario: Tool policy without approvers
- **WHEN** an administrator saves a policy for tools `refund:*` that requires approval and lists no approvers
- **THEN** the platform refuses it with an invalid-argument error naming the missing approvers

#### Scenario: Address outside the enterprise
- **WHEN** an administrator lists an address that is neither a member nor on the approver allowlist
- **THEN** the platform refuses the policy and names the address

### Requirement: The gateway requests approval for a held tool call
When an approval policy holds an MCP `tools/call` request and no current approval exists for it, `ext_authz` SHALL create an approval addressed to the policy's approvers under its quorum and lifetime, and SHALL reject the call with reason `approval_pending` and the `approval_id`. The response SHALL NOT wait for notifications to be sent.

#### Scenario: First attempt
- **WHEN** an agent calls `refund:create` under a policy whose approver is Dana
- **THEN** the call is rejected with reason `approval_pending` and an `approval_id`, and Dana is sent one approval request

#### Scenario: Caller cannot create approvals itself
- **WHEN** the calling API key lacks permission to create approval requests
- **THEN** the gateway still creates the approval, attributed to that key

#### Scenario: Mail provider is slow
- **WHEN** the mail provider takes 20 seconds to respond
- **THEN** the rejection is returned without waiting for it, and the notification is still delivered or retried

#### Scenario: Request cannot be created
- **WHEN** the store fails while the approval is being looked up, created, or marked used
- **THEN** `ext_authz` rejects the call with HTTP `503` and does not admit it

### Requirement: A held tool call is answered with a tool result the model can read
When `ext_authz` rejects an MCP `tools/call` with a reason defined by this capability, the response SHALL be HTTP `200` with content type `application/json` and a JSON-RPC result carrying the request's `id`, `isError` set to true, and text content stating that the tool did not run, the reason, and what to do next. The call SHALL NOT reach the MCP server.

#### Scenario: Pending approval
- **WHEN** an agent sends a held `tools/call` with `id` `7`
- **THEN** it receives HTTP `200` with a JSON-RPC result for `id` `7`, `isError` true, and text saying that the call was not executed, that approval is pending under the given `approval_id`, and that the same call should be repeated after approval

#### Scenario: String request ID
- **WHEN** the held call's `id` is the string `"7"`
- **THEN** the result's `id` is the string `"7"`, not a number

#### Scenario: Call without a usable ID
- **WHEN** a held `tools/call` has no `id`, or an `id` that is neither a string nor an integer
- **THEN** `ext_authz` rejects it with HTTP `400`, does not create or use an approval, and the call does not reach the MCP server

#### Scenario: Gateway does not forward the call
- **WHEN** a remote gateway sends only the tool's name from its metadata for a tool call that a policy holds
- **THEN** `ext_authz` rejects it with HTTP `400` and a message to forward the request body on that route, and does not create or use an approval

#### Scenario: Other denials keep their HTTP status
- **WHEN** a tool call is rejected by a deny policy, an exhausted budget, or a store failure
- **THEN** the response is HTTP `403`, `429`, or `503` as it would be without an approval policy

### Requirement: Approvers are shown the action the gateway received
The approval the gateway creates SHALL carry the request's host, path, tool name, and complete arguments in its payload. Its title and summary SHALL be written by the platform, and SHALL contain no text chosen by the caller other than the tool name.

#### Scenario: Approver reads the request
- **WHEN** an agent calls `refund:create` with arguments `{"order_id":"9012","amount_cents":4200000}`
- **THEN** the email and the decision page show tool `refund:create` and `amount_cents` as `4200000`

### Requirement: Repeating the call admits it once approved
`ext_authz` SHALL find the approval for a held tool call from the policy, the caller, and the action, without an approval ID, and SHALL admit the call when that approval is approved, unexpired, and unused. An `x-jennah-approval-id` header on a tool call SHALL have no effect.

#### Scenario: Approved and repeated
- **WHEN** Dana approves the request and the agent sends the same call again
- **THEN** `ext_authz` admits it

#### Scenario: Repeated while pending
- **WHEN** the agent repeats the call ten times before Dana decides
- **THEN** each call is rejected with reason `approval_pending` and the same `approval_id`, and Dana is not notified again

#### Scenario: Two replicas receive the first attempt together
- **WHEN** identical first calls reach two Jennah replicas at the same time
- **THEN** one approval is created and one notification is sent to each approver

#### Scenario: Agent supplies its own approval
- **WHEN** an agent creates an approval through the Approvals API naming an approver of its choice, has it approved, and sends its ID on a held tool call
- **THEN** the call is not admitted by that approval

### Requirement: An approval covers only the exact action, caller, and policy
A held tool call SHALL match an approval only when the host, path, tool name, arguments, authenticated API key or user, policy, approvers, quorum, and lifetime are all the same. Absent arguments SHALL equal an empty object. A call that differs in any of these SHALL be treated as a new request.

#### Scenario: Different amount
- **WHEN** a refund of `4200` is approved and the agent calls with `4200000`
- **THEN** the call is rejected with reason `approval_pending` for a new approval, and the approval for `4200` remains unused

#### Scenario: Another API key
- **WHEN** API key B sends the call that was approved for API key A
- **THEN** the call is not admitted by that approval

#### Scenario: Same tool on another MCP route
- **WHEN** a call was approved on path `/mcp/staging` and is sent on `/mcp/production`
- **THEN** the call is not admitted by that approval

#### Scenario: Administrator changes the approvers
- **WHEN** Dana has approved a call that has not been repeated yet and an administrator replaces Dana with Lee on the policy
- **THEN** the repeated call is not admitted, and Lee is asked

### Requirement: Arguments are compared by JSON value
`ext_authz` SHALL compare arguments as JSON values: object key order, whitespace, string escaping, and numeric notation SHALL NOT make two calls differ, while array order, letter case, value type, and any numeric difference SHALL.

#### Scenario: Equivalent encodings
- **WHEN** a call with arguments `{"a":1,"b":100}` is approved and the agent repeats it as `{ "b": 1e2, "a": 1.0 }`
- **THEN** `ext_authz` admits it

#### Scenario: Type differs
- **WHEN** a call with `{"amount":42}` is approved and the agent sends `{"amount":"42"}`
- **THEN** the call is not admitted by that approval

### Requirement: Actions that cannot be shown faithfully are refused
`ext_authz` SHALL reject a held tool call with reason `action_unbindable`, without creating an approval, when its arguments are not a JSON object, repeat an object key at any depth, contain invalid Unicode, contain a number that cannot be displayed exactly, or exceed 64 KiB, or when its tool name exceeds 128 characters or contains control characters.

#### Scenario: Repeated nested key
- **WHEN** a held call sends arguments `{"refund":{"amount":42,"amount":42000}}`
- **THEN** `ext_authz` rejects it with reason `action_unbindable`, and nobody is notified

#### Scenario: Integer that would be shown rounded
- **WHEN** a held call sends arguments `{"order_id":9007199254740993}`
- **THEN** `ext_authz` rejects it with reason `action_unbindable` and a message advising that the value be sent as a string

#### Scenario: Calls no policy holds are unaffected
- **WHEN** the same arguments are sent to a tool that no approval policy holds
- **THEN** this requirement does not reject the call

### Requirement: An approval admits one call
`ext_authz` SHALL atomically mark an approval used when it admits a held tool call. When identical calls compete for one approval, exactly one SHALL be admitted and the others SHALL be rejected with reason `approval_used` without creating an approval. A later identical call SHALL be treated as a new request. The approval's status and decisions SHALL NOT change.

#### Scenario: Concurrent calls on different replicas
- **WHEN** many identical calls for one approved request are checked at the same time by different Jennah replicas
- **THEN** exactly one is admitted

#### Scenario: Same action again later
- **WHEN** an approved call was admitted and the agent sends the identical call a minute later
- **THEN** it is rejected with reason `approval_pending` for a new approval

### Requirement: A refused request is not asked again before its deadline
When the current approval for a held tool call was rejected or cancelled, `ext_authz` SHALL reject identical calls with reason `approval_rejected`, without creating an approval, until that approval's deadline. After the deadline of an approval that was not used, an identical call SHALL be treated as a new request.

#### Scenario: Agent retries after a rejection
- **WHEN** Dana rejects a refund and the agent sends the identical call again before the deadline
- **THEN** it is rejected with reason `approval_rejected` and Dana is not notified

#### Scenario: Nobody answered
- **WHEN** a request passes its deadline undecided and the agent sends the identical call again
- **THEN** a new approval is created

### Requirement: Other checks run before anyone is asked
`ext_authz` SHALL evaluate deny policies, extension policies, and budgets before it looks up, creates, or uses an approval, so a call that would be rejected anyway neither notifies an approver nor uses an approval.

#### Scenario: Budget exhausted
- **WHEN** a held tool call arrives from a caller whose budget is exhausted
- **THEN** it is rejected with HTTP `429`, nobody is notified, and any existing approval for it remains unused

### Requirement: New approval requests are limited per caller
`ext_authz` SHALL limit how many approvals one caller can cause to be created per hour on each replica, with a configurable limit that defaults to 60. Over the limit, a held call that needs a new approval SHALL be rejected with reason `approval_rate_limited`. Calls that match an existing approval SHALL NOT count.

#### Scenario: Agent varies its arguments in a loop
- **WHEN** an agent sends 1,000 held calls with different arguments to one replica within a few minutes
- **THEN** approvals are created only up to the limit and the rest are rejected with reason `approval_rate_limited`

#### Scenario: Approved call while limited
- **WHEN** a caller over the limit repeats a call that has been approved
- **THEN** `ext_authz` admits it

### Requirement: A tool call held by a policy without approvers is refused
When an approval policy that names no approvers holds a tool call, or its approvers can no longer be addressed, `ext_authz` SHALL reject the call with reason `approval_not_configured`.

#### Scenario: Policy created before approvers existed
- **WHEN** an existing policy requires approval on path `/mcp*` and lists no approvers, and an agent sends a tool call
- **THEN** the call is rejected with reason `approval_not_configured` and a message telling the administrator to add approvers to that policy

### Requirement: Requests other than tool calls need an approval from the policy's approvers
For a held request that is not an MCP `tools/call`, `ext_authz` SHALL require `x-jennah-approval-id` to name an approved, unexpired approval in the caller's enterprise. When the policy names approvers, that approval SHALL have the same approvers and quorum. An approval the gateway created for a tool call SHALL NOT be accepted.

#### Scenario: Model policy with approvers
- **WHEN** a model policy names Dana and the caller presents an approval that was put to another member
- **THEN** `ext_authz` rejects the request with reason `approval_mismatch`

#### Scenario: Model policy without approvers
- **WHEN** a model policy names no approvers and the caller presents an approved, unexpired approval
- **THEN** `ext_authz` admits the request

#### Scenario: Denial format
- **WHEN** a held LLM request carries no approval ID
- **THEN** it is rejected with HTTP `403`, error type `approval_required`, and reason `approval_missing`

#### Scenario: Tool approval presented for a model
- **WHEN** the caller presents an approval that the gateway created for a refund
- **THEN** `ext_authz` rejects the request with reason `approval_mismatch`

### Requirement: Denials are recorded as denials, without arguments
Every rejection under this capability SHALL record one denial event carrying its specific reason, whatever HTTP status the caller receives, and SHALL NOT be recorded as an allowed request or add to budget usage. Tool arguments SHALL NOT appear in denial events or logs.

#### Scenario: Pending call in the traffic log
- **WHEN** a held tool call is rejected with reason `approval_pending`
- **THEN** its denial event shows the tool name, the policy, and that reason, and does not contain the arguments

#### Scenario: Trace of a held call answered with HTTP 200
- **WHEN** `agentgateway` exports the trace span of a held tool call that was answered with HTTP `200`
- **THEN** no allowed event is recorded for that call and the caller's budget usage does not change

### Requirement: Admitting a call on an approval is recorded
When `ext_authz` admits a request on an approval, it SHALL record one allowed event at that moment with the reason `approval_admitted <approval ID>`, the caller, the gateway, the policy, the model or tool, and no tokens or cost. This SHALL NOT depend on `agentgateway` exporting a trace. Admission events SHALL NOT be counted as requests in the gateway usage summary and SHALL NOT add to budget usage. The event SHALL NOT contain tool arguments.

#### Scenario: Approved tool call
- **WHEN** an approved, unused approval admits a repeated tool call
- **THEN** the traffic log has an allowed event for that tool with the reason `approval_admitted` followed by the approval's ID

#### Scenario: Call fails after it is admitted
- **WHEN** an approval admits a tool call and the gateway then cannot reach the MCP server
- **THEN** the admission event is still recorded, and the approval cannot admit another call

#### Scenario: Request with a presented approval
- **WHEN** a held model request presents an approved, unexpired approval in `x-jennah-approval-id` and is admitted
- **THEN** an allowed event with the reason `approval_admitted` and that approval's ID is recorded

#### Scenario: Counted once
- **WHEN** an admitted call completes and `agentgateway` exports its trace
- **THEN** the usage summary counts one allowed request for it, and its tokens and cost come from the trace

#### Scenario: Call not admitted
- **WHEN** a held call is rejected with `approval_pending`, `approval_used`, or `approval_rejected`
- **THEN** no admission event is recorded for it
