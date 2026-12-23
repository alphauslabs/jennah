# Tasks

## 1. Hybrid retrieval and reranking on memory query

- [x] 1.1 Add `--retrieval-mode` (`vector` or `hybrid`) and `--rerank` flags to `memoryQueryCmd` in `jnh/subcmds/memory.go`, populate `SemanticQuery.RetrievalMode` and `SemanticQuery.Rerank`, and refuse invalid modes or either flag without `--text` locally using `ReasonConflictingFlags`. Verify with `go test ./jnh/subcmds -run TestQueryRetrieval`.
- [x] 1.2 Extend `printMemoryQuery` and semantic match views in `jnh/subcmds/memory.go` to keep default vector-only unreranked table output byte-identical while conditionally adding `CHANNELS`, `RRF`, `RERANK`, and `RERANK TRUNCATED` columns when `--retrieval-mode hybrid` or `--rerank` is requested. Verify with unit tests in `jnh/subcmds/memory_test.go` covering default, hybrid, reranked, and truncated matches plus `-o json`.

## 2. Asynchronous memory formation

- [x] 2.1 Add `submitFormation` (`POST /v1/agents/{scope_id}/formations`) and `getFormation` (`GET /v1/agents/{scope_id}/formations/{formation_id}`) on `apiClient` in `jnh/subcmds/client.go` using the general HTTP client (`authedProto`). Verify compilation and dry-run request paths via unit tests.
- [x] 2.2 Add `--async` to `memoryFormCmd` in `jnh/subcmds/memoryform.go`, reusing request parsing, `--observed-at`, and formation-key derivation, refusing explicit `--timeout` alongside `--async`, and rendering `Formation` with a polling hint. Verify with unit tests in `jnh/subcmds/memoryform_test.go` covering async submit, `--timeout` refusal, and `--dry-run`.
- [x] 2.3 Add `jnh agents memory formation <agent-id> <formation-id>` (gated by `fam.formable`) in `jnh/subcmds/memoryform.go` and `jnh/subcmds/memory.go`, with `--wait`, `--wait-timeout`, and `--interval`, rendering `printFormReceipt` when `FINISHED` and returning non-zero only on `--wait` failure or timeout. Verify with unit tests in `jnh/subcmds/memoryform_test.go` covering finished, failed (with and without `--wait`), timeout, and confirming `scopes memory` omits `formation`.

## 3. Enterprise rename and root ownership transfer

- [x] 3.1 Add `updateEnterprise` (`PATCH /v1/org`) and `transferRoot` (`POST /v1/org:transferRoot`) on `apiClient` in `jnh/subcmds/client.go`, and implement `jnh enterprise rename <name>` in `jnh/subcmds/enterprise.go` with whitespace trimming, blank-name refusal, API-key refusal, and `printRecord` output. Verify with unit tests in `jnh/subcmds/enterprise_test.go`.
- [x] 3.2 Implement `jnh team transfer-root <user-id>` in `jnh/subcmds/team.go` with API-key refusal, interactive member lookup and confirmation via `confirmRevoke` unless `--yes` or `--dry-run` is set, and rendering of both `newRoot` and `previousRoot`. Verify with unit tests in `jnh/subcmds/team_test.go` covering `--yes`, non-terminal refusal without `--yes`, API-key refusal, and dry-run.

## 4. Integration verification

- [x] 4.1 Run `go fmt ./jnh/...` (or `goimports` if installed), `go test ./jnh/...` (including `TestNoCommandShadowsASharedFlag`), and `make` (or `go build ./jnh`) to verify formatting, tests, and compilation pass.
