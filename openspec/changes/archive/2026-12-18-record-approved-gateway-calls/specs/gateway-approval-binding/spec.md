## ADDED Requirements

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
