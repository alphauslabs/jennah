# Design

## Context

See [proposal.md](proposal.md) for motivation and [specs/gateway-governance/spec.md](specs/gateway-governance/spec.md) for the behavioral contract.

Current state and constraints:
- `GatewayBudgets` (Spanner) and `gateway_budgets` (PostgreSQL) enforce uniqueness via `GatewayBudgetsByTarget (EnterpriseId, ScopeKind, ScopeId, Period)` and `idx_gateway_budgets_target (enterprise_id, scope_kind, scope_id, period)`.
- `GatewayBudgetUsage` and `gateway_budget_usage` key usage by `(EnterpriseId, ScopeKind, ScopeId, Period, WindowStart)` with `ScopeId STRING(128)` on Spanner.
- `pkg/gateway/extauthz.go` caches enterprise configuration separately from usage and uses `BudgetHighWaterRatio` (default `0.8`) to switch from bounded-staleness reads to strong reads near exhaustion.
- `pkg/gateway/otlp.go` already separates governed inline `agentgateway` spans (`incrementBudgets = true`) from passive OTLP sink telemetry (`--kind otlp`, `passive = true`). Governed `agentgateway` configs already attach `x-jennah-org-id`, `x-jennah-actor-id`, `x-jennah-key-id`, `x-jennah-role`, and `x-jennah-model` on trace spans, and `OTLPReceiver` stamps `GatewayTokenID` from the authenticated gateway token.
- All static DDL changes must be additive and pass `jennah/subcmds/ddlguard_test.go` (`TestNoDestructiveStaticDDL`) for N/N-1 GCE rolling upgrades.

## Goals / Non-Goals

**Goals:**
- Support generic, per-user, per-gateway, per-model, and compound inline hard budgets using policy-style glob matchers and a `group_by` dimension.
- Keep legacy `enterprise` and `api_key` budgets 100% backward compatible with zero destructive DDL and safe N/N-1 rolling upgrades.
- Share one pure matcher and group-key evaluator across `ext_authz`, Spanner OTLP ingestion, and PostgreSQL OTLP ingestion so pre-request checks and post-request accounting cannot drift.
- Keep OTLP write amplification bounded and strictly preserve passive `--kind otlp` isolation.

**Non-Goals:**
- Passive OTLP soft spend alerting (deferred to a separate change).
- Hourly windows or sliding-window RPM/TPM rate caps.
- Priority or override precedence between budgets. Budgets remain strictly additive so the tightest matching cap always wins.

## Decisions

### 1. Store rule budgets in `GatewayBudgets` with `ScopeKind = "rule"` and `ScopeId = BudgetId`
- Add additive nullable/defaulted columns to `GatewayBudgets` / `gateway_budgets`:
  - `Description` (`STRING(MAX)` / `TEXT NOT NULL DEFAULT ''`)
  - `GroupBy` (`STRING(16)` / `TEXT NOT NULL DEFAULT ''`)
  - `Roles`, `UserIds`, `KeyIds`, `GatewayTokenIds`, and `Models` (`ARRAY<STRING(MAX)>` / `TEXT[] NOT NULL DEFAULT '{}'`)
- Set `ScopeKind = "rule"` and `ScopeId = BudgetId` for rule budgets.
- **Rationale:** Preserves `GatewayBudgetsByTarget` without dropping or altering the unique index, keeps legacy `(enterprise, "", period)` and `(api_key, key_id, period)` uniqueness untouched, and causes N-1 nodes (whose `budgetCovers` has `default: return false`) to ignore rule budget rows safely during rolling upgrades.
- **Alternative considered:** Creating a separate `GatewayRuleBudgets` table. Rejected because it splits listing, caching, invalidation, entitlement checks, and `budget_id` collision handling across two tables.

### 2. Add a dedicated `GatewayRuleBudgetUsage` / `gateway_rule_budget_usage` table
- Primary key: `(EnterpriseId, BudgetId, GroupKey, Period, WindowStart)` with `GroupKey STRING(256)` on Spanner (and `TEXT` on PostgreSQL).
- Columns match `GatewayBudgetUsage`: `InputTokens`, `OutputTokens`, `CachedTokens`, `CacheWriteTokens`, `TotalTokens`, `UsdMicros`, `RequestCount`, and `UpdatedAt`.
- **Rationale:** Avoids `ScopeId STRING(128)` truncation when combining a budget ID with long model identifiers, avoids polluting legacy `GatewayBudgetUsage` rows read by N-1 nodes, and cleanly ties usage rows to their parent `BudgetId` (so `DeleteBudget` can delete rule usage rows by prefix or let them expire naturally without touching other budgets).
- **Alternative considered:** Packing `budget_id:group_key` into `GatewayBudgetUsage.ScopeId`. Rejected due to the 128-character limit, separator escaping hazards, and harder per-budget listing/deletion.

### 3. Shared pure matcher and group-key evaluator (`pkg/gatewaystore/budget_match.go`)
- Define `BudgetMatchInput` (`UserID`, `Role`, `KeyID`, `GatewayTokenID`, and `Model`).
- Match semantics mirror `GatewayPolicies`: every non-empty matcher slice (`Roles`, `UserIDs`, `KeyIDs`, `GatewayTokenIDs`, and `Models`) must match at least one pattern using `*` glob matching (case-insensitive for `Roles` and exact glob matching consistent with `pkg/gateway/policy.go` for identifiers/models).
- `ResolveBudgetGroupKey(b Budget, in BudgetMatchInput) (string, bool)`:
  - `GroupEnterprise` -> `("", true)`
  - `GroupUser` -> `(in.UserID, in.UserID != "")`
  - `GroupAPIKey` -> `(in.KeyID, in.KeyID != "")`
  - `GroupGateway` -> `(in.GatewayTokenID, in.GatewayTokenID != "")`
  - `GroupModel` -> `(in.Model, in.Model != "")`
- **Rationale:** A single function shared by `ext_authz` (`checkBudgets` and `checkPriced`), Spanner ingestion (`RecordEvent`, `RecordEventsBatch`, and `RecordBudgetUsageBatch`), and PostgreSQL ingestion (`events.go`) prevents divergence between enforcement and accounting.

### 4. Bounded OTLP write amplification
- Cap total budgets per enterprise at `128` inside `UpsertBudget` validation.
- At OTLP ingest time, load enabled `ScopeRule` budget definitions for the event's enterprise inside the ingest transaction (or via read-only lookup inside the Spanner/PostgreSQL transaction), skip any passive event (`incrementBudgets == false`), and increment `GatewayRuleBudgetUsage` only for rule budgets where `MatchBudget(b, in)` returns `true` and `ResolveBudgetGroupKey` returns `ok == true`.
- **Rationale:** Enterprises with zero rule budgets pay zero extra rule usage writes, and matching rule budgets only materialize rows for `(BudgetId, GroupKey)` pairs that emit real governed traffic in the active UTC window.

### 5. Hot-path caching and high-water strong reads in `ext_authz`
- Extend `enterpriseUsageCache` in `pkg/gateway/extauthz.go` to cache both legacy `GatewayBudgetUsage` (keyed by `(scopeKind, scopeID, period)`) and active-window `GatewayRuleBudgetUsage` (keyed by `(budgetID, groupKey, period)`).
- Load legacy and rule usage only when `entCfg.hasEnabledBudget` is true, and skip the `GatewayRuleBudgetUsage` query when `entCfg.hasEnabledRuleBudget` is false.
- Feed every active rule budget usage bucket into `updateHighWater` alongside legacy budgets so approaching exhaustion (`>= 0.8` default) automatically triggers strong reads and coalesced peer `"usage"` invalidations.
- **Note on `Role`:** `ext_authz` already passes the resolved `role` into `checkBudgets` and `checkPriced`. On OTLP ingestion, `Event.Role` comes from `x-jennah-role: "extauthz.role"` in `frontendPolicies.tracing.attributes`.

### 6. Additive protobuf evolution (`alphauslabs/jennah-api`)
- Extend `GatewayBudgetScope` with `GATEWAY_BUDGET_SCOPE_RULE = 3`.
- Add `GatewayBudgetGroupBy` enum (`UNSPECIFIED = 0`, `ENTERPRISE = 1`, `USER = 2`, `API_KEY = 3`, `GATEWAY = 4`, `MODEL = 5`).
- Add `GatewayBudgetGroupUsage` message (`group_key`, `usage`).
- Add additive fields on `GatewayBudget` (numbers 11+): `description`, `group_by`, `roles`, `user_ids`, `key_ids`, `gateway_token_ids`, `models`, `group_usages`, and `active_group_count`.
- Add additive fields on `UpsertGatewayBudgetRequest` (numbers 8+): `description`, `group_by`, `roles`, `user_ids`, `key_ids`, `gateway_token_ids`, and `models`.
- In `ListGatewayBudgets`, return up to the top `50` active group usage buckets per rule budget ordered by USD descending, total tokens descending, and `group_key` ascending, plus `active_group_count` so list responses remain bounded even under high-cardinality `group_by = user` or `group_by = model`.

## Risks / Trade-offs

- **N-1 nodes ignore rule budgets during rolling upgrade** -> Run `jennah migrate` before cutting the release tag; legacy budgets remain enforced on both N-1 and N nodes throughout the surge replacement, and N nodes enforce rule budgets immediately.
- **Custom gateway configs omitting `x-jennah-role`** -> Document in `docs/docs/gateway.md` that role-filtered rule budgets require `x-jennah-role: "extauthz.role"` in `frontendPolicies.tracing.attributes` (already present in all standard templates).
- **High-cardinality `group_by = model` or `group_by = user` usage lists** -> Materialize rows lazily only for active traffic in the current UTC window, and cap `ListGatewayBudgets` output to the top 50 active buckets per rule budget with `active_group_count`.
- **Rule budget definition edited mid-window** -> Editing matchers or `group_by` on an existing `budget_id` keeps previously accumulated `GatewayRuleBudgetUsage` rows for that `budget_id` in the active UTC window; document that admins should create a new `budget_id` (or delete and recreate) when changing a rule budget's `group_by` dimension.

## Migration Plan

1. Commit and publish additive protobuf changes in `alphauslabs/jennah-api` (`v*`), publishing `jennah-sdk-go`, `jennah-sdk-py`, and `jennah-sdk-ts`.
2. Implement additive DDL, dual-storage backend, control-plane enforcement, CLI, Web Console, and docs in `alphauslabs/jennah`; verify `TestNoDestructiveStaticDDL`, PostgreSQL and Spanner conformance suites, and cut a `vMAJOR.MINOR.PATCH` release tag.
3. Bump `go.mod` and `app-overlay/OSS_REF` in `jennah-enterprise`, run `jennah migrate` on production Spanner before cutting the `v*` release tag, and roll out via surge replacement.
4. Rollback strategy: revert to the previous binary tag; additive columns and the new `GatewayRuleBudgetUsage` table remain unused and harmless on N-1 binaries.
