# Design

## Context

See `proposal.md` for motivation and scope. All target fields already exist in `github.com/alphauslabs/jennah-sdk-go v0.89.0`.

Existing helpers in `jnh/subcmds/` provide the exact patterns needed:
- `readFormRequest` (`jnh/subcmds/memoryform.go`) and `readRequestProto` (`jnh/subcmds/datasetsdata.go`) parse JSON or YAML strictly with enum normalization and validate destination scope IDs.
- `graphPathView` (`jnh/subcmds/memory.go`) renders dynamic `google.protobuf.Struct` rows deterministically by unioning and sorting keys.
- `taggedIf` and `classedIf` (`jnh/subcmds/memory.go`) conditionally include optional columns based on row data while keeping those columns always valid under `--fields`.

## Goals / Non-Goals

**Goals:**
- Provide a single `--from-file` escape hatch on `memory query` that unlocks `link`, `fusion_direction`, physical `as_of`, and precomputed embeddings without adding rarely used flags.
- Keep existing default table output unchanged when rows carry no validity timestamps or when `gateway_stops_at` is unset.
- Align `whoami`, `locations`, and `team` help text with current platform behavior.

**Non-Goals:**
- Adding standalone `jnh capabilities` (already surfaced via `jnh doctor -o json`).
- Adding manual single-page token flags to `memory inspect` (covered by `--all`).
- Adding flags for unused `ApprovalService` fields (`notify_run_id`, `notify_signal_name`).

## Decisions

### 1. `--from-file` on `memory query` and dynamic `fused` rendering

**Decision:** Mirror `jnh datasets query --from-file` and `readFormRequest` in `jnh/subcmds/memory.go`.

- Accept a file path or `-` (stdin), decode JSON or YAML, check and strip `scope_id`/`scopeId`/`agent_instance_id`/`agentInstanceId` (refusing if any non-empty value differs from the positional scope argument), run `normalizeRequest`, and decode strictly with `requestUnmarshal`.
- Refuse `--from-file` when any flag-based query option is set (`--text`, `--limit` if changed, `--log-limit`, `--graph-json`, `--scope`, `--filter`, `--as-of-valid`, `--as-of-tx`, `--since`, `--retrieval-mode`, `--rerank`). Check `cmd.Flags().Changed("limit")` so the default value `10` does not falsely trigger the conflict.
- Render `out.GetFused().GetItems()` with a dynamic struct view reusing `graphPathView` (sorted column union, `graphCell` rendering) and emit `streamTagged("fused", items)` in `-o ndjson`. Refuse `--fields` and `-o name` on fused results using the same rationale as `refuseGraphProjection`.

**Alternatives considered:**
- *Individual flags for `--link`, `--fusion-direction`, `--as-of`, and `--embedding`*: Bloats flag help for shapes that are naturally expressed as a single JSON/YAML document.

### 2. Data-driven validity columns on `memory inspect`

**Decision:** Add `validAt` (`VALID FROM`) and `invalidAt` (`VALID TO`) to `chunkView` and `edgeView`, and apply a small `validIf` helper mirroring `taggedIf` and `classedIf`.

- Always keep `validAt` and `invalidAt` when `pres.projecting()` is true.
- In table mode, include them only when at least one row in the listing has `GetValidAt() != nil || GetInvalidAt() != nil`.
- Format timestamps with `dashIfEmpty(formatTimestamp(...))` to match `withValidity` on `memory query`.

### 3. Small `whoami`, `locations`, and `team` polish

**Decision:**
- `account.go`: add `case authpb.Provider_PROVIDER_RIPPLE: return "ripple"` in `providerLabel`, and add an `omitEmpty` column `gatewayStopsAt` (`GATEWAY STOPS`) formatted with `formatTimestamp` on `whoamiView`.
- `locations.go`: add a `geography` (`GEOGRAPHY`) column to `locationView` with a small `geographyLabel` helper mapping single-region, multi-region, global, unspecified (`-`), and fallback enum string.
- `team.go`: update stale sentences in `TeamCmd().Long` and `teamSetRoleCmd().Long` to point to `jnh team roles create|update|delete`.

## Risks / Trade-offs

- **Risk: `--from-file` conflicting with default `--limit=10`** -> Mitigation: Check `cmd.Flags().Changed("limit")` instead of `limit != 0` (and coordinate flag list cleanly if `add-jnh-core-api-parity` adds `--retrieval-mode` and `--rerank` first or second).
- **Risk: Dynamic `fused` keys changing order across runs** -> Mitigation: Sort the union of keys deterministically via `graphColumns` (non-element keys sort alphabetically after any path bindings).
