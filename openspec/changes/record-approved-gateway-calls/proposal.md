# Proposal

## Why

When an approved tool call goes through the gateway, the traffic log shows the held calls but makes the approved one hard to find. Jennah records an allowed call only when `agentgateway` later sends its trace. That row carries no approval ID and no MCP method, and it sits among the held rows of the repeat calls. When the call fails at the gateway after Jennah let it through (for example, the MCP server cannot be reached), no row is recorded at all, although the approval was used.

## What Changes

- When `ext_authz` lets a call through on an approval, it records an allowed event itself, at that moment, with the reason `approval_admitted <approval ID>`. This applies to both kinds of approval: a held tool call admitted on the approval the gateway asked for, and a request admitted on an approval named in `x-jennah-approval-id`.
- The event carries no tokens and no cost, and it is not counted as an allowed request in the gateway usage summary. The gateway's trace still records the call's result (HTTP status, latency, and usage) as before, so each approved call is counted once.
- Docs: the traffic log and approvals docs explain the row.
- No API change and no schema change: the reason is an existing field, already shown by the console and `jnh gateway events`.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-approval-binding`: admitting a call on an approval is recorded by Jennah, with the approval's ID, and is not counted twice.

## Impact

- `pkg/gateway`:
  - `hold.go` and `extauthz.go`: record the admission through the existing asynchronous event queue.
- `pkg/gatewaystore`: the usage summary (Spanner and PostgreSQL) skips admission rows when counting requests. Conformance tests cover both stores.
- `docs/docs/gateway.md` and `docs/docs/approvals.md`.
- Release as v0.7.5. `jennah-enterprise` bumps to it. No migration.
