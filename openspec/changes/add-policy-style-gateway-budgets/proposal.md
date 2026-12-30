# Proposal

## Why

Today, `GatewayBudgets` only supports two scopes: `enterprise` and single `api_key` (`pkg/gatewaystore/backend.go`). Operators cannot enforce default per-user caps without creating and maintaining a budget row for every API key, cannot cap spend per originating gateway (for example, separating an internet-facing edge gateway from an internal VPC gateway), cannot cap spend per model family (such as `*opus*`), and cannot express compound limits (such as per-user Opus spend on one gateway). Policy-style budgets bring the same multi-attribute glob matching already used by `GatewayPolicies` to fail-closed inline budget enforcement.

## What Changes

- Introduce policy-style rule budgets (`ScopeRule = "rule"`) alongside existing `enterprise` and `api_key` budgets, with optional multi-attribute glob matchers (`roles`, `user_ids`, `key_ids`, `gateway_token_ids`, and `models`) and a required `group_by` dimension (`enterprise`, `user`, `api_key`, `gateway`, or `model`).
- Enforce all matching enabled budgets (legacy and rule) additively in `ext_authz` so the tightest covering limit always wins, returning HTTP `429` (`budget_exceeded`) with the exhausted `budget_id` and active group key.
- Extend `checkPriced` so unpriced-model refusal (`403`, `model_unpriced`) evaluates full request context against both legacy and matching `rule` USD budgets.
- Add an additive `GatewayRuleBudgetUsage` (Spanner) / `gateway_rule_budget_usage` (PostgreSQL) table keyed by `(enterprise_id, budget_id, group_key, period, window_start)` and update OTLP ingestion to atomically increment matching rule buckets for governed inline `agentgateway` spans only.
- Keep passive OTLP telemetry sink traffic (`--kind otlp`, `passive = true`) strictly observe-only and isolated from both `gateway_budget_usage` and `gateway_rule_budget_usage`.
- Extend `jennah.gateway.v1` protobufs additively (`GATEWAY_BUDGET_SCOPE_RULE`, `GatewayBudgetGroupBy`, `GatewayBudgetGroupUsage`, and new fields on `GatewayBudget` and `UpsertGatewayBudgetRequest`), preserving full backward compatibility and N/N-1 rolling-upgrade safety.
- Extend `jnh gateway budgets set` and `list`, the Web Console **Agent gateway** budgets UI, and gateway documentation with generic, per-user, per-gateway, per-model, and compound budget examples.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `gateway-governance`: Extend fail-closed token and USD budgets with policy-style `rule` budgets (multi-attribute matchers and `group_by`), atomic governed OTLP accounting into `gateway_rule_budget_usage` with explicit passive `--kind otlp` isolation, full-context `model_unpriced` evaluation, and management RPC, CLI, and Web Console contracts.

## Impact

- **API / SDK (`alphauslabs/jennah-api`):** Additive changes to `jennah/gateway/v1/gateway.proto` and regenerated `jennah-sdk-go`, `jennah-sdk-py`, and `jennah-sdk-ts`.
- **Storage (`pkg/gatewaystore`):** Additive columns on `GatewayBudgets` / `gateway_budgets`, new `GatewayRuleBudgetUsage` / `gateway_rule_budget_usage` table, shared matcher and group-key evaluator (`pkg/gatewaystore/budget_match.go`), and updates to Spanner and PostgreSQL store implementations and conformance tests. No destructive DDL; safe for N/N-1 rolling upgrades after running `jennah migrate`.
- **Control plane (`pkg/gateway`, `jennah/services`):** Updated `ext_authz` budget checking, usage caching, high-water strong-read tracking, `checkPriced`, and `GatewayService` budget converters and validation.
- **CLI and Web Console:** Updates to `jnh/subcmds/gateway.go`, `app/package.json` (`jennah-sdk-ts`), `app/src/app/api/gateway/budgets/route.ts`, `app/src/lib/gateway.ts`, and `app/src/components/AgentGateway.tsx`.
- **Docs:** Updates to `docs/docs/gateway.md` and `docs/docs/cli.md`.
