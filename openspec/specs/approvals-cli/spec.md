# approvals-cli Specification

## Purpose
Defines the terminal surface for raising, inspecting, waiting on, and managing human approval requests and allowlists through `jnh approvals`.

## Requirements

### Requirement: Approval inspection renders recorded decisions
`jnh approvals get` SHALL render `GetApprovalResponse.decisions` below the approvers section in table mode when decisions exist, showing decision ID, approver ID, decision, actor, origin (`token` or `session`), timestamp, truncated comment, and answer. In `-o ndjson`, it SHALL emit `"decision"` records after `"approver"`. `-o json` SHALL stay verbatim, and projections SHALL keep targeting the `Approval` record.

#### Scenario: Approval with recorded decisions in table mode
- **WHEN** a caller runs `jnh approvals get apr-1` and the response contains decisions
- **THEN** the table output displays the approval, its approvers, and a decisions section with actor, origin (`token` or `session`), decision value, timestamp, and comment

#### Scenario: Decisions stream as NDJSON records
- **WHEN** a caller runs `jnh approvals get apr-1 -o ndjson`
- **THEN** the stream emits the `"approval"` record, each `"approver"` record, and each `"decision"` record

#### Scenario: Projection continues targeting the approval record
- **WHEN** a caller runs `jnh approvals get apr-1 --fields approvalId,status`
- **THEN** the command succeeds and prints only the selected approval fields without refusing across sections
