# Proposal

## Why

Several `jnh` commands omit operational details that the API already returns or lack workflow conveniences available in the web console: `jnh approvals get` hides recorded decisions, `jnh gateway status` and `jnh gateway usage` omit quota, pause, and model/key breakdowns, `memory form` and `memory commit` omit billing and warning fields, `scopes create` and `datasets create` lack `--wait`, and remote MCP setup has no one-step CLI helper. Closing these P1 gaps improves day-to-day debugging, auditability, and scripted onboarding without forcing users to drop to `-o json` or the browser.

## What Changes

- Render `GetApprovalResponse.decisions` in `jnh approvals get` as a `DECISIONS` table section below approvers (and as `"decision"` records in `-o ndjson`).
- Expand `jnh gateway status` to display `monthlyGatewayEvents` (`used / limit` or `used`), `auditStoragePaused`, and `bodyRedactionActive`.
- Expand `jnh gateway usage` (in default summary mode, excluding `--by-user`, `--daily`, and `--monthly`) to display `errorRequests`, `inputTokens`, `outputTokens`, and `cachedTokens`, plus `TOP CALLERS` (`by_key`) above `TOP MODELS` (`by_model`) breakdown tables with matching columns (`REQUESTS`, `INPUT TOKENS`, `OUTPUT TOKENS`, `ESTIMATED USD`, and `UNPRICED`), best-effort API key label resolution (falling back to `keyId`), an optional `--top` flag (default `10`, `0` for all in table mode), and `"usage"` followed by `"keyUsage"`, `"modelUsage"`, `"gatewayUsage"`, `"actorUsage"`, and `"userUsage"` records in `-o ndjson`. Coordinate edits in `jnh/subcmds/gateway.go` with the open `add-gateway-all-time-usage` change.
- Print `formation_units`, `summarized_structures`, and `redactions` in `jnh agents memory form` table receipts, and print `edge_supersessions` and `chunk_supersessions` rows in `jnh agents|scopes memory commit` receipts when non-zero.
- Add `--wait` and `--wait-timeout` polling flags to `jnh scopes create` and `jnh datasets create`, mirroring `jnh agents create`, while ensuring `jnh datasets create --with-key --wait` never loses the one-time API key secret if polling fails or times out.
- Add `jnh mcp connect` to mint a least-privilege API key with exact MCP scopes and output the remote `/mcp?...` endpoint URL and `Authorization: Bearer` header, matching `app/`'s `/mcp` flow. Update `hasProtocolOutput` so `jnh mcp connect` supports normal structured and table output while `jnh mcp` continues refusing explicit `--output` flags.

## Capabilities

### New Capabilities

- `approvals-cli`: Renders recorded approval decisions (actor, decision, token vs. session origin, timestamp, comment, and question answer) in `jnh approvals get`.
- `agent-memory-cli`: Displays formation units, summarized-structure warnings, and redaction notices on `memory form` receipts, and supersession operation counts on `memory commit` receipts.
- `scope-cli`: Supports `--wait` and `--wait-timeout` readiness polling on `jnh scopes create`.
- `datastore-cli`: Supports `--wait` and `--wait-timeout` readiness polling on `jnh datasets create`, preserving one-time `--with-key` output even if polling fails or times out.
- `mcp-cli`: Adds `jnh mcp connect` for minting a scoped remote MCP API key and printing the configured `/mcp` URL without breaking `jnh mcp`'s protocol-output guard.

### Modified Capabilities

- `gateway-governance`: Adds quota, pause, and redaction visibility to `jnh gateway status`, and token-split, error-count, model, and API-key breakdowns to `jnh gateway usage`.

## Impact

- CLI files: `jnh/subcmds/approvals.go`, `jnh/subcmds/gateway.go`, `jnh/subcmds/memoryform.go`, `jnh/subcmds/memorywrite.go`, `jnh/subcmds/scopes.go`, `jnh/subcmds/datasets.go`, `jnh/subcmds/mcp.go`, and `jnh/subcmds/output.go`.
- Tests: `jnh/subcmds/approvals_test.go`, `jnh/subcmds/gateway_test.go`, `jnh/subcmds/memoryform_test.go`, `jnh/subcmds/memory_write_test.go`, `jnh/subcmds/scopes_test.go`, `jnh/subcmds/datasets_test.go`, `jnh/subcmds/mcpbridge_test.go`, and `jnh/subcmds/output_test.go`.
- Dependencies: None. All fields and RPCs are already in `github.com/alphauslabs/jennah-sdk-go v0.90.0` (including `input_tokens`, `output_tokens`, `cached_tokens`, and `has_unpriced` on `GatewayKeyUsage`).
- Coordination: `add-gateway-all-time-usage` also modifies `jnh/subcmds/gateway.go` to add `--all` to `jnh gateway usage`. Keep edits strictly additive and avoid touching `--all`, `--since`, or `--until` flag handling.
- Server and wire compatibility: No backend, schema, or protobuf changes.
