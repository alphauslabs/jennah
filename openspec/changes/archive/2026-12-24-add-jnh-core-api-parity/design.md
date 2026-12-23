# Design

## Context

See `proposal.md` for motivation and scope. All target RPCs and fields are already published in `github.com/alphauslabs/jennah-sdk-go v0.89.0`, so this change is strictly confined to `jnh/subcmds/`.

Existing conventions in `jnh/subcmds/` shape every addition:
- `apiClient` in `jnh/subcmds/client.go` sends protojson via `authedProto`, which automatically handles `--dry-run` interception on non-GET requests and 401 refresh via `withRefresh`.
- `memoryCmd(fam memoryFamily)` in `jnh/subcmds/memory.go` gates formation commands on `fam.formable` because `jennah-api` exposes `/v1/agents/{scope_id}/memory:form` and `/v1/agents/{scope_id}/formations` only under `/v1/agents/`, never under `/v1/scopes/`.
- `refuseManagementByKey` refuses management-class calls under API keys locally before network I/O.
- `confirmRevoke` requires typing `'yes'` on an interactive terminal and refuses piped stdin unless `--yes` is passed.
- `TestNoCommandShadowsASharedFlag` enforces that no subcommand shadows shared persistent flags (`--output`/`-o`, `--compact`, `--fields`, `--dry-run`, `--endpoint`, `--base-url`, `--api-key`, `--version`/`-v`).

## Goals / Non-Goals

**Goals:**
- Expose hybrid retrieval, reranking, async formation submission/polling, enterprise renaming, and root transfer through idiomatic `jnh` commands.
- Keep default vector-only unreranked `memory query` table output byte-identical to today so existing snapshots and scripts do not shift.
- Reuse existing confirmation, dry-run, formatting, and error-reason helpers instead of inventing new patterns.

**Non-Goals:**
- Changing server behavior, protobuf definitions, or SDK pins.
- Adding `--from-file` to `memory query` (covered separately by `polish-jnh-cli-surface`).
- Printing `formation_units`, `summarized_structures`, or `redactions` in `printFormReceipt` (covered separately by `improve-jnh-observability-and-workflows`).

## Decisions

### 1. Conditional columns for hybrid retrieval and reranking on `memory query`

**Decision:** Add `--retrieval-mode` (`string`, values `vector` or `hybrid`) and `--rerank` (`bool`) to `memoryQueryCmd`, and attach `CHANNELS`, `RRF`, `RERANK`, and `RERANK TRUNCATED` columns only when the corresponding request flag was set (`hybrid` or `rerank`).

- Map `--retrieval-mode vector` to `RETRIEVAL_MODE_VECTOR_ONLY` and `hybrid` to `RETRIEVAL_MODE_HYBRID`. Leave `UNSPECIFIED` when the flag is omitted so callers observe server defaults.
- Refuse unknown `--retrieval-mode` values locally and refuse `--retrieval-mode` or `--rerank` without `--text` using `refuse(ReasonConflictingFlags, ...)`.
- `CHANNELS` joins `RetrievalChannel` names lowercased with the `RETRIEVAL_CHANNEL_` prefix stripped (for example, `vector,lexical`). `RRF` and `RERANK` format to 4 decimal places (`'f', 4, 64`) to match `DISTANCE`. `RERANK TRUNCATED` is added with `omitEmpty: true` when `--rerank` is set and any match has `rerank_truncated == true`.

**Alternatives considered:**
- *Always show `CHANNELS`, `RRF`, and `RERANK` columns*: Adds noise and dashes to every default vector-only query, breaking existing output expectations.
- *Boolean `--hybrid` instead of `--retrieval-mode`*: Less extensible if another retrieval mode is added later.

### 2. Async formation via `--async` on `form` plus `formation <agent-id> <formation-id>`

**Decision:** Reuse `memoryFormCmd` with an `--async` flag calling `POST /v1/agents/{scope_id}/formations`, and add a sibling `formation` subcommand under `fam.formable` calling `GET /v1/agents/{scope_id}/formations/{formation_id}`.

- Both `submitFormation` and `getFormation` use `c.authedProto` (the 30-second general HTTP client), not `c.formationClient()`, because the RPCs return immediately without waiting for model calls.
- Reject `--timeout` alongside `--async` when `cmd.Flags().Changed("timeout")` is true, so callers do not assume `--timeout` bounds model execution.
- `jnh agents memory formation` accepts `--wait`, `--wait-timeout` (default `10m`, matching `jnh approvals wait`), and `--interval` (default `2s`). Without `--wait`, reading a `FAILED` formation succeeds (exit 0) and prints failure details; with `--wait`, reaching `FAILED` or timing out returns a non-zero error, matching `waitForAgent`.
- In table mode, a `FINISHED` formation with a non-nil `receipt` prints the `formationView` record followed by `sectionBreak()` and `printFormReceipt(f.GetReceipt(), "")`.
- Structured formats (`-o json`) return the verbatim `SubmitFormationResponse` or `GetFormationResponse`.

**Alternatives considered:**
- *Top-level `jnh formations submit|get`*: Splits formation across two top-level trees when synchronous `form` already lives at `jnh agents memory form`.

### 3. Enterprise rename and root ownership transfer placement and safety

**Decision:** Place `rename <name>` under `jnh enterprise` (`enterprise.go`) and `transfer-root <user-id>` under `jnh team` (`team.go`).

- `jnh enterprise rename <name>` matches `jnh enterprise switch <enterprise-id>`, trims whitespace, refuses blank names, refuses API keys locally, and prints the updated `Enterprise` record via `printRecord`.
- `jnh team transfer-root <user-id>` sits alongside `jnh team set-role` and `jnh team remove` (matching the existing member-management hints in `team.go`). Before transferring without `--yes` (and not in `--dry-run`), it looks up the target member via `walkMembers` (failing closed if the lookup fails or the user ID is not found), displays the member's email and current role, warns that the caller will immediately become admin and only the new owner can reverse the transfer, and invokes `confirmRevoke`.
- Do not add a `-y` shorthand on `transfer-root`, matching `jnh team remove` (`--yes` only) so an irreversible ownership swap is always spelled out explicitly.

**Alternatives considered:**
- *Placing `transfer-root` under `jnh enterprise`*: `jnh enterprise` is documented as the caller's own memberships and session switching, while member-level operations live under `jnh team`.

## Risks / Trade-offs

- **Risk: `jnh agents memory formation --wait` poll loop against an older backend lacking `/formations`** -> Mitigation: Non-404 errors and 404 on the first poll return immediately rather than looping indefinitely (only transient 404 during `submit` is not expected on `GetFormation`).
- **Risk: `transfer-root` caller lacks `iam.members:read` when running interactively** -> Mitigation: Fail closed like `confirmKeyRevoke` and include the hint to pass `--yes` only after verifying the user ID out-of-band.
- **Risk: Shared flag collision** -> Mitigation: None of the new flags (`--retrieval-mode`, `--rerank`, `--async`, `--wait`, `--wait-timeout`, `--interval`, `--yes`) conflict with persistent flags; verify with `TestNoCommandShadowsASharedFlag`.
