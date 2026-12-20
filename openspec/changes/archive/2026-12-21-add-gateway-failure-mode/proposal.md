# Proposal

## Why

`ext_authz` in Jennah is currently hardcoded fail-closed (HTTP `503`) whenever storage lookups fail (enterprise policies and budgets, model prices, or plan grace state) or an extension policy evaluator errors. Operators who prioritize availability during a transient control-plane database outage currently have no control-plane option and would otherwise fall back to `failureMode: allow` on `agentgateway`, which bypasses caller authentication, operator guardrails, rate limits, and auth-header stripping (leaking the caller's Jennah API key to upstream providers).

## What Changes

- Add `gateway.failureMode` to `config.yaml`, accepting `"deny"` (default, fail-closed) or `"allow"` (fail-open on store and extension evaluator errors), and rejecting any other non-empty value at startup.
- Wire a typed `gateway.FailureMode` (`FailureModeDeny` zero-value default, `FailureModeAllow`) into `gateway.Config`, `app.GatewayConfig`, `app.ResolvedGatewayConfig`, and `jennah/subcmds/run.go`.
- Under `gateway.failureMode: "allow"`, degrade storage errors in `planStopped`, `loadEnterpriseSnapshot` (`ListPolicies` and `ListBudgets`), and `checkPriced`, as well as operational errors (`extErr != nil`) from `Extensions.EvaluatePolicy`, into allowed continuation with a warning log and an audit reason (`fail_open_store_unavailable` or `fail_open_extension_error`).
- Keep gateway authentication, caller authentication, cross-enterprise checks (`enterprise_mismatch`), rate limits, request-extraction validation, static YAML rules (including `operatorEnforced` guardrails and `defaultEffect`), explicit extension denials (`!extDec.Allowed` with `extErr == nil`), auth-header stripping (`stripAuthHeaders`), and `requireApproval` hold checks (`checkApproval`) strictly enforced and fail-closed even when `gateway.failureMode: "allow"`.
- Document `gateway.failureMode` in `deploy/postgres/config.example.yaml`, `docs/docs/gateway.md`, and `docs/docs/self-hosting.md`, keeping `agentgateway.yaml` templates and console snippets strictly at `failureMode: deny`.

## Non-goals

- No `GetGatewayStatus` proto field, `jennah-api` change, SDK bump, `jnh` CLI output change, or web console UI change (server-config-only, matching `gateway.unpricedModels`).
- No change to OTLP ingestion storage error handling (OTLP `Export` still returns errors on store failure so `agentgateway` retries).
- No change to `agentgateway.yaml` templates or console setup snippets (they remain `failureMode: deny`).

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-governance`: Adds configurable control-plane failure mode (`gateway.failureMode`), clarifying that default `"deny"` remains fail-closed while `"allow"` degrades transient store and extension evaluator errors without disabling authentication, static YAML guardrails, header stripping, or `requireApproval` holds.

## Impact

- `pkg/gateway`, `jennah/app` config, `jennah/subcmds/run.go`, `deploy/postgres/config.example.yaml`, `docs/docs/gateway.md`, and `docs/docs/self-hosting.md`.
- Backward compatible: leaving `gateway.failureMode` unset or setting `"deny"` preserves existing fail-closed behavior.
- No database migration, proto change, or SDK change.
