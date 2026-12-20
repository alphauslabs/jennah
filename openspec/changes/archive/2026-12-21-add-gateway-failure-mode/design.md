# Design

## Context

See [proposal.md](proposal.md) for motivation. Jennah's gateway governance has two separate failure-mode layers:

1. **Data plane (`agentgateway.yaml`)**: `agentgateway`'s `extAuthz.failureMode` controls what happens when `agentgateway` cannot reach Jennah at all. It is already configurable, and Jennah's templates and docs keep it at `failureMode: deny` because failing open there skips caller authentication, operator guardrails, rate limits, and auth-header stripping.
2. **Control plane (Jennah `config.yaml`)**: When `agentgateway` reaches Jennah's `ext_authz` listener (`pkg/gateway/extauthz.go`), `Server.Check` is currently hardcoded fail-closed. Storage errors in `planStopped`, `loadEnterpriseSnapshot`, `checkPriced`, and `checkApproval` all return HTTP `503` via `storeUnavailable`, and any error from `Extensions.EvaluatePolicy` returns HTTP `403`.

The configuration pattern follows `gateway.unpricedModels` in `jennah/app/config.go` (`TestResolveGatewayUnpricedModels` in `jennah/app/gateway_config_test.go`), wired through `jennah/subcmds/run.go` into `gateway.Config`.

## Goals / Non-Goals

**Goals:**
- Provide an operator-controlled `gateway.failureMode` option (`"deny"` default, optional `"allow"`) for Jennah's control plane without weakening data-plane defaults.
- Preserve caller authentication, cross-enterprise isolation, rate limits, request-extraction validation, static YAML policies (`operatorEnforced` and `defaultEffect`), auth-header stripping, explicit extension denials, and `requireApproval` hold enforcement even when `gateway.failureMode` is `"allow"`.
- Make degraded decisions observable through warning logs and emitted audit reasons.

**Non-Goals:**
- Adding a `GetGatewayStatus` proto field, changing `jennah-api`, bumping SDKs, modifying `jnh gateway status`, or adding web console UI controls.
- Changing OTLP ingestion error handling (`OTLPReceiver` continues returning errors on store failure so `agentgateway` retries).
- Changing `agentgateway.yaml` templates or console snippets away from `failureMode: deny`.

## Decisions

### D1: Typed `FailureMode` with fail-closed zero value
Define `type FailureMode string` in `pkg/gateway` with constants `FailureModeDeny FailureMode = "deny"` and `FailureModeAllow FailureMode = "allow"`, a `ParseFailureMode(raw string) (FailureMode, error)` helper (trimming whitespace, lowercasing, treating `""` as `FailureModeDeny`, and rejecting all other values), and `(m FailureMode) IsAllow() bool`.

- **Rationale**: A zero-value `gateway.Config{}` constructed in tests or callers always defaults safely to fail-closed (`IsAllow()` returns `false`), matching `gateway.ParseEffect`.
- **Alternatives considered**: A bare `bool` (`FailOpen bool`) was rejected because `FailureMode` matches `agentgateway`'s and `config.yaml`'s `"deny"` / `"allow"` vocabulary and mirrors `gateway.Effect`.

### D2: Degradation flow inside `Server.Check`
Track `failOpenReason string` locally inside `Server.Check` (`pkg/gateway/extauthz.go`). Add a small helper to record the first non-empty fail-open reason without overwriting an earlier one. Check `s.cfg.FailureMode.IsAllow()` at four points:

1. `planStopped` error: in `"allow"` mode, log with `glog.Warningf`, set `failOpenReason = "fail_open_store_unavailable"`, and continue.
2. `loadEnterpriseSnapshot` error (`ListPolicies` / `ListBudgets`): in `"allow"` mode, log with `glog.Warningf`, set `failOpenReason = "fail_open_store_unavailable"`, leave `snap` nil / `entRules` empty, and continue into `s.cfg.Policy.EvaluateWithDynamic(pIn, entRules)`.
3. `Extensions.EvaluatePolicy` returning `extErr != nil`: in `"allow"` mode, log with `glog.Warningf`, set `failOpenReason = "fail_open_extension_error"`, and continue. When `extErr == nil && !extDec.Allowed`, always return HTTP `403` regardless of `FailureMode`.
4. `checkPriced` error: in `"allow"` mode, log with `glog.Warningf`, set `failOpenReason = "fail_open_store_unavailable"`, and continue.

On final allow, pass `failOpenReason` as the `reason` argument to `s.emitAudit(ctx, id, info, "allow", failOpenReason, dec.PolicyID)`. Do not enqueue fail-open allow events into `s.denials`: the store may be unavailable, and OTLP spans already record allowed traffic when the store recovers.

- **Rationale**: Centralizes fail-open handling inside `Server.Check`, keeps auth, rate limits, static YAML guardrails, `defaultEffect`, and `allowResponse` header stripping on the exact same code path, and emits clear audit metadata without risking feedback loops against an unhealthy database.
- **Alternatives considered**: Returning early on store error with a bare allow response was rejected because it would bypass static YAML `operatorEnforced` rules, `defaultEffect: deny`, `requireApproval`, and `stripAuthHeaders`.

### D3: `requireApproval` stays fail-closed
Even when `s.cfg.FailureMode.IsAllow()` is true, errors from `s.checkApproval` continue to call `s.storeUnavailable` and return HTTP `503` (and enqueue `gateway_store_unavailable`).

- **Rationale**: Per `gateway-approval-binding`, held actions exist specifically to prevent high-risk operations (such as MCP tool calls) from running without human sign-off. Failing open on an approval lookup would violate that contract.

### D4: Server-config-only surface
Expose `gateway.failureMode` solely in `config.yaml`, `deploy/postgres/config.example.yaml`, `docs/docs/gateway.md`, and `docs/docs/self-hosting.md`, matching `gateway.unpricedModels`. Keep `agentgateway.yaml` templates and console snippets at `failureMode: deny`.

- **Rationale**: Avoids cross-repo proto (`jennah-api`) and SDK churn for a deployment-level operator setting that tenant admins cannot change.

## Risks / Trade-offs

- **Loss of DB-backed governance during outage**: Under `gateway.failureMode: "allow"`, once `PolicyCacheTTL` expires during a database outage, DB-stored enterprise deny rules, DB-stored `requireApproval` rules, and DB-stored budgets cannot be loaded. Only static YAML `config.yaml` policies (including `operatorEnforced` guardrails) and `defaultEffect` continue to apply. -> Mitigation: document this explicitly in `docs/docs/gateway.md` and `deploy/postgres/config.example.yaml`, keep `"deny"` as default, and recommend encoding critical invariants as static `operatorEnforced` YAML rules.
- **Single reason field on multi-fault requests**: If both a store lookup and an extension evaluator fail on the same request, only the first fail-open reason is placed in `emitAudit`'s `reason` metadata. -> Mitigation: log every degraded error individually via `glog.Warningf`.
- **In-flight cache masks outage briefly**: When an enterprise snapshot is still within `PolicyCacheTTL`, requests continue using cached DB rules and budgets without triggering fail-open until the cache entry expires. This is desirable and avoids unnecessary degradation on brief blips.
