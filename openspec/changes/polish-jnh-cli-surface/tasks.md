# Tasks

## 1. File-driven memory query and fused results

- [ ] 1.1 Add `--from-file <file|->` to `memoryQueryCmd` in `jnh/subcmds/memory.go` using strict JSON/YAML parsing and `normalizeRequest`, refusing conflicting query flags (checking `Changed("limit")` for `--limit`) and refusing a scope ID in the file that differs from the positional argument. Verify with unit tests in `jnh/subcmds/memory_test.go`.
- [ ] 1.2 Extend `printMemoryQuery` in `jnh/subcmds/memory.go` to render `out.GetFused().GetItems()` in table mode (deterministic dynamic columns) and `-o ndjson` (`"fused"` records), refusing projections on fused results. Verify with unit tests in `jnh/subcmds/memory_test.go`.

## 2. Bi-temporal validity columns on memory inspect

- [ ] 2.1 Add `validAt` (`VALID FROM`) and `invalidAt` (`VALID TO`) to `chunkView` and `edgeView` in `jnh/subcmds/memory.go` behind a data-driven `validIf` helper mirroring `taggedIf` and `classedIf` (always kept under projections). Verify with unit tests in `jnh/subcmds/memory_test.go` covering temporal rows, untemporal byte-identical rows, and `--fields validAt,invalidAt`.

## 3. Core CLI polish

- [ ] 3.1 Add `PROVIDER_RIPPLE` handling in `providerLabel` and the `omitEmpty` `gatewayStopsAt` (`GATEWAY STOPS`) column in `whoamiView` in `jnh/subcmds/account.go`. Verify with unit tests in `jnh/subcmds/account_test.go`.
- [ ] 3.2 Add the `geography` (`GEOGRAPHY`) column and `geographyLabel` helper to `locationView` in `jnh/subcmds/locations.go`. Verify with unit tests covering single-region, multi-region, global, unspecified, and unknown enum values.
- [ ] 3.3 Update stale `Long` help text in `TeamCmd()` and `teamSetRoleCmd()` in `jnh/subcmds/team.go` to reference `jnh team roles create|update|delete`. Verify with a test or help-output assertion in `jnh/subcmds/team_test.go`.

## 4. Integration verification

- [ ] 4.1 Run `go fmt ./jnh/...` (or `goimports` if installed), `go test ./jnh/...` (including `TestNoCommandShadowsASharedFlag`), and `make` (or `go build ./jnh`) to confirm formatting, tests, and compilation pass.
