# Proposal

## Why

Several core capabilities already published in `jennah-api` and `github.com/alphauslabs/jennah-sdk-go` are unreachable from `jnh` today: hybrid retrieval and reranking have no flags (and `memory query` has no `--from-file`), asynchronous memory formation (`SubmitFormation` and `GetFormation`) has no CLI surface, and `UpdateEnterprise` and `TransferRoot` exist in the web console but not in `jnh`. Closing these P0 gaps makes core retrieval, durable background formation, and headless enterprise administration usable from the terminal and scripts without switching to raw HTTP or the browser.

## What Changes

- Add `--retrieval-mode` (`vector` or `hybrid`) and `--rerank` flags to `jnh agents memory query` and `jnh scopes memory query`, along with conditional `CHANNELS`, `RRF`, `RERANK`, and `RERANK TRUNCATED` table columns when hybrid retrieval or reranking is requested.
- Add `--async` to `jnh agents memory form` backed by `MemoryService.SubmitFormation` (`POST /v1/agents/{scope_id}/formations`), returning the accepted `Formation` record immediately.
- Add `jnh agents memory formation <agent-id> <formation-id>` backed by `MemoryService.GetFormation` (`GET /v1/agents/{scope_id}/formations/{formation_id}`), with `--wait`, `--wait-timeout`, and `--interval` polling support.
- Add `jnh enterprise rename <name>` backed by `AuthService.UpdateEnterprise` (`PATCH /v1/org`).
- Add `jnh team transfer-root <user-id>` backed by `AuthService.TransferRoot` (`POST /v1/org:transferRoot`) with interactive confirmation showing the target member's identity and an explicit `--yes` flag for scripted use.

## Capabilities

### New Capabilities

- `agent-memory-cli`: Hybrid retrieval and reranking flags and rendering on `jnh agents|scopes memory query`, plus asynchronous formation submission (`--async`) and status polling (`formation`) on `jnh agents memory`.
- `team-cli`: Enterprise display-name updates (`jnh enterprise rename`) and atomic root ownership transfer (`jnh team transfer-root`).

### Modified Capabilities

None.

## Impact

- CLI files: `jnh/subcmds/memory.go`, `jnh/subcmds/memoryform.go`, `jnh/subcmds/enterprise.go`, `jnh/subcmds/team.go`, and `jnh/subcmds/client.go`.
- Tests: `jnh/subcmds/memory_test.go`, `jnh/subcmds/memoryform_test.go`, `jnh/subcmds/enterprise_test.go`, and `jnh/subcmds/team_test.go`.
- Dependencies: None. All required request and response messages (`SemanticQuery.retrieval_mode`, `SemanticQuery.rerank`, `SubmitFormation`, `GetFormation`, `UpdateEnterprise`, and `TransferRoot`) are already published in `github.com/alphauslabs/jennah-sdk-go v0.89.0`.
- Server and wire compatibility: No backend, schema, or protobuf changes.
