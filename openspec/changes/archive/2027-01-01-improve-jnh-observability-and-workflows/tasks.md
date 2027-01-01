# Tasks

## 1. Approval decisions rendering

- [x] 1.1 Add `decisionView` and extend `printApproval` / `approvalGetCmd` in `jnh/subcmds/approvals.go` to render `GetApprovalResponse.decisions` below approvers in table mode (when non-empty) and emit `"decision"` NDJSON records after `"approver"`, while keeping `-o json` verbatim and `--fields`/`-o name` targeting `Approval`. Verify with unit tests in `jnh/subcmds/approvals_test.go`.

## 2. Gateway status and usage telemetry

- [x] 2.1 Extend `gatewayStatusView` in `jnh/subcmds/gateway.go` with `monthlyGatewayEvents`, `auditStoragePaused`, and `bodyRedactionActive` (omitting empty quota/pause fields when unmetered). Verify with unit tests in `jnh/subcmds/gateway_test.go`.
- [x] 2.2 Extend `gatewayUsageView` and add `printGatewayUsage` (`gatewayKeyUsageView`, `gatewayModelUsageView`) in `jnh/subcmds/gateway.go` for default summary mode (excluding `--by-user`, `--daily`, and `--monthly`): error count, token splits, `TOP CALLERS` above `TOP MODELS` with parity columns (`REQUESTS`, `INPUT TOKENS`, `OUTPUT TOKENS`, `ESTIMATED USD`, and `UNPRICED`), best-effort `ListAPIKeys` label resolution (with ` (revoked)` suffix and silent `keyId` fallback), `--top` (default `10`, `0` for all in table mode), and deduplicated NDJSON streaming (`"usage"`, `"keyUsage"`, `"modelUsage"`, `"gatewayUsage"`, `"actorUsage"`, and `"userUsage"`) without touching `--since`, `--until`, or `--all` flags (coordinating with `add-gateway-all-time-usage`). Verify with unit tests in `jnh/subcmds/gateway_test.go`.

## 3. Memory formation and commit receipt completeness

- [x] 3.1 Update `printFormReceipt` in `jnh/subcmds/memoryform.go` to print `formation_units` (when > 0), `summarized_structures` warnings, and `redactions` notices in table mode. Verify with unit tests in `jnh/subcmds/memoryform_test.go`.
- [x] 3.2 Update `printMemoryCommitReceipt` in `jnh/subcmds/memorywrite.go` to print `edge supersessions` and `chunk supersessions` rows when either count is greater than zero, leaving zero-supersession output unchanged. Verify with unit tests in `jnh/subcmds/memory_write_test.go`.

## 4. Scope and dataset create --wait polling

- [x] 4.1 Add `--wait` and `--wait-timeout` (default `5m`) and `waitForScope` to `jnh/subcmds/scopes.go`, mirroring `waitForAgent`. Verify with unit tests in `jnh/subcmds/scopes_test.go` covering immediate ACTIVE, PROVISIONING to ACTIVE, FAILED with detail, and transient 404 handling.
- [x] 4.2 Add `--wait` and `--wait-timeout` (default `5m`) and `waitForDataset` to `jnh/subcmds/datasets.go`, ensuring `--with-key` emits the one-time API key ID and secret even if waiting fails or times out. Verify with unit tests in `jnh/subcmds/datasets_test.go` covering PROVISIONING to ACTIVE, FAILED with detail, and `--with-key --wait` failure/timeout secret preservation.

## 5. Remote MCP connect helper and protocol-output guard

- [x] 5.1 Update `hasProtocolOutput` in `jnh/subcmds/output.go` to check only the executed command's annotations (not ancestors), and add tests in `jnh/subcmds/output_test.go` verifying `jnh mcp -o json` is still refused while a child command allows `-o json`.
- [x] 5.2 Implement `jnh mcp connect` in `jnh/subcmds/mcp.go` with selector/memory/approver/expiry flags, exact scope derivation matching `app/src/lib/mcpconnect.ts`, local refusals (missing selectors, uncovered `--memory`, `--quorum` without `--approver`, API-key caller, and projections), `--dry-run`, table output, and `-o json` `{url, secret, key}` output. Verify with unit tests in `jnh/subcmds/mcpbridge_test.go`.

## 6. Integration verification

- [x] 6.1 Run `go fmt ./jnh/...` (or `goimports` if installed), `go test ./jnh/...` (including `TestNoCommandShadowsASharedFlag`), and `make` (or `go build ./jnh`) to confirm formatting, tests, and compilation pass.
