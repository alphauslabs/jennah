# Design

## Context

See `proposal.md` for motivation and scope. All target RPCs and fields are already published in `github.com/alphauslabs/jennah-sdk-go v0.90.0`.

Key constraints in `jnh/subcmds/`:
- `add-gateway-all-time-usage` is an open change in this repository that also edits `jnh/subcmds/gateway.go` to add `--all` to `jnh gateway usage`.
- `MCPCmd()` in `jnh/subcmds/mcp.go` currently carries `Annotations: protocolOutput()`, and `hasProtocolOutput(cmd)` in `jnh/subcmds/output.go` walks `cmd.Parent()`. Leaving that inheritance unchanged would make `jnh mcp connect` refuse `-o json` and `-o table`.
- `printApproval` in `jnh/subcmds/approvals.go` already supports multi-section table and NDJSON output while allowing `--fields` and `-o name` to project the primary `Approval` record.
- `jnh agents create` already implements `--wait` and `--wait-timeout` polling against `GetAgent`; `scopes create` and `datasets create` can follow the same pattern.

## Goals / Non-Goals

**Goals:**
- Surface operational fields the platform already returns (approval decisions, gateway quotas/breakdowns, formation units/warnings, and commit supersession counts) in default table and NDJSON output without altering `-o json`.
- Add `--wait` parity to `scopes create` and `datasets create` without ever losing a one-time API key secret.
- Provide `jnh mcp connect` matching `app/src/lib/mcpconnect.ts` without breaking `jnh mcp`'s protocol-output guard.

**Non-Goals:**
- Modifying server RPCs, protobuf schemas, or SDK versions.
- Changing `--all`, `--since`, or `--until` behavior in `jnh gateway usage` (owned by `add-gateway-all-time-usage`).
- Adding an interactive or automated approval decision command (`approvals decide` remains intentionally console/link-only).

## Decisions

### 1. Approval decisions rendered as a third detail section

**Decision:** Pass `out.GetDecisions()` into `printApproval` (or a sibling helper called from `approvalGetCmd`).

- Columns in `decisionView`: `decisionId`, `approverId`, `decision` (`approve`, `reject`, `answer`), `actor` (user ID, or `"-"` when `actor_user_id` is empty, since token decisions do not record a user ID), `via` (`"token"` if `via_token` else `"session"`), `decidedAt`, `comment` (truncated to 48 chars in table mode), and `answer` (`omitEmpty: true`, via `answerLabel`).
- Table mode prints the decisions section only when `len(decisions) > 0` so pending approvals stay unchanged.
- `-o ndjson` emits `streamTagged("decision", decisions)` after `"approver"`.
- `--fields` and `-o name` continue targeting `approvalView` only, preserving existing script compatibility.

### 2. Additive gateway status and usage views coordinated with `add-gateway-all-time-usage`

**Decision:** Extend `gatewayStatusView` and `gatewayUsageView` and add `gatewayModelUsageView` and `gatewayKeyUsageView` in `jnh/subcmds/gateway.go`, without touching `--since`, `--until`, or `--all` flag handling.

- `gatewayStatusView` adds: `monthlyGatewayEvents` (`omitEmpty: true`: `fmt.Sprintf("%d / %d", used, limit)` when `limit > 0`, `strconv.FormatInt(used, 10)` when `used > 0 && limit == 0`), `auditStoragePaused` (`omitEmpty: true`: `"yes"` when true), and `bodyRedactionActive` (`yesNo`).
- `gatewayUsageView` adds `errorRequests`, `inputTokens`, `outputTokens`, and `cachedTokens`.
- In default summary mode (when none of `--by-user`, `--daily`, or `--monthly` is set), `gatewayUsageCmd` uses a `printGatewayUsage(out, keyLabels, top)` helper: `-o json` prints `out` verbatim; `-o ndjson` clones `out`, clears `ByModel`, `ByKey`, `ByGateway`, `ByActor`, and `ByUser`, and streams all entries as `"usage"`, `"keyUsage"`, `"modelUsage"`, `"gatewayUsage"`, `"actorUsage"`, and `"userUsage"`; table mode (when not projecting) prints the summary record followed by `TOP CALLERS` (`byKey`) above `TOP MODELS` (`byModel`) when non-empty, both using identical metric columns (`CALLER`/`MODEL`, `REQUESTS`, `INPUT TOKENS`, `OUTPUT TOKENS`, `ESTIMATED USD`, and `UNPRICED`).
- Best-effort API key label resolution in table mode calls `ListAPIKeys` to display `<label>` (plus ` (revoked)` when `revoked_at` is set) in `TOP CALLERS`, silently falling back to raw `keyId` if the caller lacks permission to list keys or if a key is missing.
- `--top` (default `10`, `0` for all) limits breakdown rows in table mode only, leaving `-o json`, `-o ndjson`, `--since`, `--until`, and `--all` behavior untouched.

### 3. Formation warnings and commit supersession rows

**Decision:**
- In `printFormReceipt` (`jnh/subcmds/memoryform.go`): print `Formation units: <n>` when `resp.GetFormationUnits() > 0`; print a warning block for `resp.GetSummarizedStructures()` naming turn index, description, and summarized count and suggesting `memory commit` for verbatim retention; print a notice block for `resp.GetRedactions()` naming turn index and masked count.
- In `printMemoryCommitReceipt` (`jnh/subcmds/memorywrite.go`): append `edge supersessions` and `chunk supersessions` rows to the section table only when `resp.GetEdgeSupersessions() > 0 || resp.GetChunkSupersessions() > 0`, keeping non-superseding receipts byte-identical.

### 4. Readiness polling on `scopes create` and `datasets create`

**Decision:** Mirror `waitForAgent` (`2s` poll interval, default `--wait-timeout 5m`, tolerating transient 404 responses).

- `waitForScope` polls `GetScope` until `AGENT_STATUS_ACTIVE` or `AGENT_STATUS_FAILED` (returning error with `status_detail`).
- `waitForDataset` polls `GetDataset` until `DATASET_STATUS_ACTIVE` or `DATASET_STATUS_FAILED` (returning error with `status_detail`).
- **Key preservation on `datasets create --with-key --wait`:** Because `CreateDataset` returns the one-time API key secret before polling begins, print the one-time key ID and secret via `printOneTimeKey` immediately after `CreateDataset` succeeds (in table mode, before entering `waitForDataset`) and in `-o json` emit the full `CreateDatasetResponse` even if waiting later fails or times out (reporting the wait error clearly to stderr/exit code without discarding the secret).

**Alternatives considered:**
- *Wait first, print key after*: Loses the only copy of an already-minted API key if provisioning fails or `--wait-timeout` expires.

### 5. `jnh mcp connect` and leaf-scoped `protocolOutput`

**Decision:** Add `jnh mcp connect` as a subcommand of `MCPCmd()` in `jnh/subcmds/mcp.go`, and scope `hasProtocolOutput(cmd)` in `jnh/subcmds/output.go` to check only `cmd.Annotations[annotationProtocolOutput]` on the executed leaf command (not parent commands).

- Exact scope derivation mirrors `app/src/lib/mcpconnect.ts`:
  - `agents` or `subjects` present: `agent.agents:read`, `agent.memory:read`
  - `memory` present: `agent.memory:write`
  - `datasets` present: `datastore.datasets:read`, `datastore.schema:read`, `datastore.data:read`
  - `approver` present: `approval.requests:create`, `approval.requests:read`
- Reuse selector matching logic (exact id, `prefix.*`, or `*`), `parseExpiresIn`/`parseExpiresAt`, `refuseManagementByKey`, and `pres.projecting()` refusal before minting.
- Resolve base endpoint from `--endpoint` (if explicitly changed), else `creds.Endpoint`, matching how `newMCPBridge` resolves the `/mcp` URL.
- Build the remote URL with query parameters `memory`, repeated `approver`, and `quorum` (only when `approver` is set).
- In `-o json`, marshal `{url, secret, key}` using `protojson` for `key` (or a small struct embedding `json.RawMessage` from `protojson.Marshal(out.GetKey())`) so the key metadata matches the published proto shape.
- In table mode, print `URL`, `Authorization: Bearer <secret>`, `API key id`, reach summary, and the one-time secret warning.

**Alternatives considered:**
- *Keep `hasProtocolOutput` inheriting and add a separate top-level `jnh mcp-connect`*: Breaks CLI hierarchy and leaks an internal cobra annotation constraint into command naming.
- *Add an opt-out annotation*: Checking only the executed command for `protocolOutput` is simpler because protocol-on-stdout is inherently a property of the command that writes stdout (`jnh mcp`), never of its child setup helpers.

## Risks / Trade-offs

- **Risk: Changing `hasProtocolOutput` could accidentally drop the guard on a hypothetical child of a protocol command** -> Mitigation: Only `jnh mcp` sets `protocolOutput()`, and unit tests verify both `jnh mcp -o json` (refused) and `jnh mcp connect -o json` (allowed).
- **Risk: Merge conflict with `add-gateway-all-time-usage` in `jnh/subcmds/gateway.go`** -> Mitigation: Keep edits strictly in view declarations and `printGatewayUsage`, avoiding `gatewayUsageCmd`'s flag setup.
- **Risk: Selector matching helper duplication** -> Mitigation: Extract or write a concise pure helper matching `prefix.*`, `*`, and exact match, with unit tests covering all three cases.
