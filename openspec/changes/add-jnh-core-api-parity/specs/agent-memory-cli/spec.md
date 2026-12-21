# Spec Delta

## Purpose

Defines the terminal surface for reading, querying, inspecting, writing, and forming memory on agent workspaces and subject scopes through `jnh`.

## ADDED Requirements

### Requirement: Memory query supports hybrid retrieval and reranking flags
The CLI SHALL accept `--retrieval-mode` (`vector` or `hybrid`) and `--rerank` on `jnh agents memory query` and `jnh scopes memory query`. When unset, the CLI SHALL omit `retrieval_mode` and `rerank` so the server applies its defaults. Unrecognized `--retrieval-mode` values, or either flag passed without `--text`, SHALL be refused locally before any credential or network call.

#### Scenario: Hybrid retrieval with reranking
- **WHEN** a caller runs `jnh agents memory query my-agent --text "error code E42" --retrieval-mode hybrid --rerank`
- **THEN** the request sets `semantic.retrievalMode` to `RETRIEVAL_MODE_HYBRID` and `semantic.rerank` to `true`, and sends the query to the platform

#### Scenario: Unknown retrieval mode is refused locally
- **WHEN** a caller runs `jnh agents memory query my-agent --text "hello" --retrieval-mode lexical`
- **THEN** the command fails locally with a conflicting-flags refusal naming `vector` and `hybrid` and sends no request

#### Scenario: Retrieval mode or rerank without text is refused locally
- **WHEN** a caller runs `jnh scopes memory query my-scope --log-limit 10 --retrieval-mode hybrid` or `--rerank` without `--text`
- **THEN** the command fails locally before any network call because those options apply only to a semantic query

### Requirement: Memory query renders retrieval channels and scores conditionally
In default table output, `jnh agents|scopes memory query` SHALL keep its existing columns unchanged for vector-only unreranked queries. When `--retrieval-mode hybrid` is requested, the table SHALL include `CHANNELS` and `RRF` columns. When `--rerank` is requested, the table SHALL include `RERANK` and, when any match is truncated by the reranker, `RERANK TRUNCATED`. Structured formats (`-o json`, `-o ndjson`) SHALL preserve all returned fields verbatim.

#### Scenario: Default vector-only query output is unchanged
- **WHEN** a caller runs `jnh agents memory query my-agent --text "hello"` without `--retrieval-mode hybrid` or `--rerank`
- **THEN** the table output contains no `CHANNELS`, `RRF`, `RERANK`, or `RERANK TRUNCATED` columns

#### Scenario: Hybrid and reranked columns appear when requested
- **WHEN** a caller runs `jnh agents memory query my-agent --text "hello" --retrieval-mode hybrid --rerank`
- **THEN** the table displays each match's `CHANNELS`, four-decimal `RRF` score, four-decimal `RERANK` score, and `RERANK TRUNCATED` when any returned match sets `rerank_truncated`

### Requirement: Memory formation supports asynchronous submission
`jnh agents memory form` SHALL accept `--async` to call `MemoryService.SubmitFormation` (`POST /v1/agents/{scope_id}/formations`) instead of blocking on `FormMemory`. It SHALL reuse `--from-file`, `--formation-key`, `--no-formation-key`, deterministic key derivation, and `--observed-at`. Passing `--timeout` alongside `--async` SHALL be refused locally. The table output SHALL display the `Formation` record and how to poll it.

#### Scenario: Submit a formation asynchronously
- **WHEN** a caller runs `jnh agents memory form my-agent --from-file turns.yaml --async`
- **THEN** the CLI calls `SubmitFormation`, prints the formation ID, scope, state, and accepted timestamp, and prints a note showing `jnh agents memory formation my-agent <formation-id>`

#### Scenario: Async rejects explicit timeout
- **WHEN** a caller runs `jnh agents memory form my-agent --from-file turns.yaml --async --timeout 5m`
- **THEN** the command fails locally with a conflicting-flags refusal because async submission does not wait for completion

#### Scenario: Async submission supports dry-run
- **WHEN** a caller runs `jnh agents memory form my-agent --from-file turns.yaml --async --dry-run`
- **THEN** the CLI prints the `POST /v1/agents/my-agent/formations` request without sending it

### Requirement: Agent memory supports reading and waiting on submitted formations
The CLI SHALL provide `jnh agents memory formation <agent-id> <formation-id>` (agent family only) backed by `MemoryService.GetFormation`. A single read SHALL exit 0 for any valid formation state, including `FAILED`. With `--wait`, the CLI SHALL poll until `FINISHED` or `FAILED` or until `--wait-timeout` elapses, exiting non-zero on `FAILED` or timeout. When `FINISHED` with a receipt, table mode SHALL render the formation receipt.

#### Scenario: Read a finished formation
- **WHEN** a caller runs `jnh agents memory formation my-agent fmt-123` and the formation state is `FORMATION_STATE_FINISHED`
- **THEN** the command exits 0 and renders the formation record followed by the formation receipt in table mode

#### Scenario: Read a failed formation without wait
- **WHEN** a caller runs `jnh agents memory formation my-agent fmt-456` without `--wait` and the formation state is `FORMATION_STATE_FAILED`
- **THEN** the command exits 0 and prints the failure reason and failure message

#### Scenario: Wait on a formation until it fails
- **WHEN** a caller runs `jnh agents memory formation my-agent fmt-456 --wait --interval 1s` and the formation transitions to `FORMATION_STATE_FAILED`
- **THEN** the command prints the failure reason and message and exits non-zero

#### Scenario: Formation command is agent-only
- **WHEN** a caller inspects the subcommands of `jnh scopes memory`
- **THEN** neither `form` nor `formation` is registered under `jnh scopes memory`
