# Tasks

## 1. API and SDK Contracts (`alphauslabs/jennah-api`)

- [ ] 1.1 Extend `jennah/gateway/v1/gateway.proto` additively with `GATEWAY_BUDGET_SCOPE_RULE = 3`, `GatewayBudgetGroupBy` (`UNSPECIFIED = 0`, `ENTERPRISE = 1`, `USER = 2`, `API_KEY = 3`, `GATEWAY = 4`, `MODEL = 5`), `GatewayBudgetGroupUsage` (`group_key`, `usage`), new `GatewayBudget` fields starting at number 11 (`description`, `group_by`, `roles`, `user_ids`, `key_ids`, `gateway_token_ids`, `models`, `group_usages`, and `active_group_count`), and new `UpsertGatewayBudgetRequest` fields starting at number 8 (`description`, `group_by`, `roles`, `user_ids`, `key_ids`, `gateway_token_ids`, and `models`), verifying proto compilation and no reused field numbers.
- [ ] 1.2 Release a new `alphauslabs/jennah-api` `v*` tag so `main.yml` publishes updated `jennah-sdk-go`, `jennah-sdk-py`, and `jennah-sdk-ts`, and bump `github.com/alphauslabs/jennah-sdk-go` in `go.mod` verifying `go test ./pkg/gatewaystore/...` compiles against the new generated types.

## 2. Storage Schema and Dual-Backend Store (`pkg/gatewaystore`)

- [ ] 2.1 Add additive columns (`Description`, `GroupBy`, `Roles`, `UserIds`, `KeyIds`, `GatewayTokenIds`, and `Models`) to `GatewayBudgets` / `gateway_budgets`, add the `GatewayRuleBudgetUsage` / `gateway_rule_budget_usage` table keyed by `(EnterpriseId, BudgetId, GroupKey, Period, WindowStart)` in `pkg/gatewaystore/ddl.go`, `pkg/gatewaystore/postgres/ddl.go`, and `pkg/gatewaystore/inventory.go`, and verify `go test ./jennah/subcmds -run TestNoDestructiveStaticDDL` passes.
- [ ] 2.2 Add `ScopeRule`, `BudgetGroupBy`, matcher fields, and `RuleBudgetUsage` types in `pkg/gatewaystore/backend.go` along with the shared pure evaluator and validator in `pkg/gatewaystore/budget_match.go` (`MatchBudget`, `ResolveBudgetGroupKey`, glob matching aligned with `pkg/gateway/policy.go`, rejecting matchers or `group_by` on legacy scopes, requiring valid `group_by` on `rule` budgets, and enforcing the 128-budget per-enterprise cap), and verify unit tests in `pkg/gatewaystore/budget_match_test.go` cover every matcher dimension, missing grouping dimensions, and validation error.
- [ ] 2.3 Update Spanner (`pkg/gatewaystore/store.go`) and PostgreSQL (`pkg/gatewaystore/postgres/budgets.go` and `pkg/gatewaystore/postgres/events.go`) budget and event methods (`UpsertBudget`, `DeleteBudget`, `ListBudgets`, `ListBudgetDefs`, `ListBudgetUsage`, `RecordEvent`, `RecordEventsBatch`, and `RecordBudgetUsageBatch`) to store `ScopeRule` rows with `ScopeId = BudgetId`, read active rule usage buckets, atomically increment `GatewayRuleBudgetUsage` / `gateway_rule_budget_usage` only for matching enabled rule budgets on governed spans (`incrementBudgets == true`), and leave passive `--kind otlp` spans completely isolated from both usage tables; verify with Spanner emulator (`pkg/gatewaystore/conformance_spanner_test.go`) and PostgreSQL (`pkg/gatewaystore/postgres/store_test.go`) conformance tests covering legacy, per-user, per-gateway, per-model, compound, missing-dimension, duplicate-retry, and passive OTLP isolation scenarios.

## 3. Control-Plane Enforcement and RPCs (`pkg/gateway`, `jennah/services`)

- [ ] 3.1 Update `pkg/gateway/extauthz.go` (`checkBudgets`, `budgetCovers`, `checkPriced`, `enterpriseUsageCache`, `loadEnterpriseUsage`, and `updateHighWater`) to enforce legacy and matching enabled `rule` budgets additively using full request context (`user_id`, `role`, `key_id`, `gateway_token_id`, and `model`), evaluate `model_unpriced` against matching `rule` USD budgets, skip the rule-usage query when `hasEnabledRuleBudget` is false, and track rule buckets in `BudgetHighWaterRatio` strong-read detection; verify with unit tests in `pkg/gateway/extauthz_test.go` covering HTTP `429` (`budget_exceeded`) with `budget_id` and group key, HTTP `403` (`model_unpriced`) scoping, missing grouping dimensions, and additive enterprise plus rule stacking.
- [ ] 3.2 Confirm `pkg/gateway/otlp.go` passes `Role`, `ActorID`, `KeyID`, `GatewayTokenID`, and `Model` on governed inline spans while keeping `incrementBudgets = false` on passive `--kind otlp` spans, and add unit tests in `pkg/gateway/otlp_test.go` verifying matching rule bucket increments on governed spans and zero budget mutations on passive spans.
- [ ] 3.3 Update `jennah/services/gateway.go` (`UpsertGatewayBudget`, `ListGatewayBudgets`, `DeleteGatewayBudget`, and proto converters) to map the new rule fields, enforce validation and the 128-budget cap, preserve `gateway.budgets:manage` (refusing API keys) and `GatewayGovernance` gating, invalidate local and peer config caches, and cap `group_usages` to the top 50 active buckets (ordered by USD descending, total tokens descending, and `group_key` ascending) with `active_group_count`; verify with tests in `jennah/services/gateway_test.go`.

## 4. CLI (`jnh/subcmds`)

- [ ] 4.1 Extend `jnh/subcmds/gateway.go` (`gatewayBudgetsSetCmd`, `gatewayBudgetsListCmd`, `parseGatewayScopeFlag`, and `gatewayBudgetView`) to accept `--scope rule`, `--group-by`, `--description`, `--role`, `--user`, `--key`, `--gateway`, and `--model`, and to display rule filters and top active group usage in both table and JSON output; verify with unit tests in `jnh/subcmds/gateway_test.go`.
- [ ] 4.2 Update `docs/docs/cli.md` with `jnh gateway budgets set --scope rule` examples (generic, per-user, per-gateway, per-model, and compound) and `list` output notes, and verify the documented flags match `jnh/subcmds/gateway.go` and `python3 -m zensical build --clean --strict` passes.

## 5. Web Console (`app/`)

- [ ] 5.1 Bump `jennah-sdk-ts` in `app/package.json` and update `app/src/app/api/gateway/budgets/route.ts`, `app/src/lib/gateway.ts`, and `app/src/components/AgentGateway.tsx` to create, edit, and display policy-style `rule` budgets (matchers, `group_by`, description, and top active group usage bars with `active_group_count` overflow indication); verify with updated tests in `app/src/lib/gateway.test.ts` and `app/src/components/AgentGateway.test.ts`.
- [ ] 5.2 Run `npm test && npm run build` inside `app/` and verify both pass with zero errors.

## 6. Documentation and Integration Verification

- [ ] 6.1 Update `docs/docs/gateway.md` with policy-style budget concepts, examples (generic enterprise, per-user, per-gateway, per-model, and compound caps), the `x-jennah-role: "extauthz.role"` tracing attribute requirement for role matchers, the note to use a new `budget_id` when changing `group_by` mid-window, and the inline-only vs. passive `--kind otlp` isolation note; verify `python3 -m zensical build --clean --strict` passes.
- [ ] 6.2 Run full OSS verification (`go test ./...` plus dual-storage conformance suites when available) and confirm `default.yml` CI checks pass before cutting the OSS `vMAJOR.MINOR.PATCH` release tag and coordinating the downstream `jennah-enterprise` pin bump and `jennah migrate`.

## Workflow follow-up

- Run `jennah migrate` on production Spanner in `jennah-enterprise` before cutting a `v*` release tag that pins this OSS release.
- Archive `add-policy-style-gateway-budgets` after implementation and review requirements are satisfied.
- Verify the archived result in `openspec/specs/gateway-governance/spec.md`.
