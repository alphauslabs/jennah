# Proposal

## Why

A few lower-priority rough edges remain across `jnh`: `memory query` lacks a `--from-file` path for advanced request shapes (`link`, `fusion_direction`, physical `as_of`, and precomputed embeddings), `memory inspect` omits bi-temporal validity columns in tables, `whoami` does not format `PROVIDER_RIPPLE` or show `gateway_stops_at`, `locations` omits geography, and `team` help text still claims roles can only be defined in the console. Fixing these P2 items rounds out CLI completeness and keeps help text and table output consistent with the platform.

## What Changes

- Add `--from-file <file|->` to `jnh agents memory query` and `jnh scopes memory query` with strict `QueryMemoryRequest` JSON/YAML parsing, mutual-exclusion checks against flag-based query options, and fused-result (`FusedResult`) rendering in table and `-o ndjson` output.
- Add conditional `VALID FROM` (`validAt`) and `VALID TO` (`invalidAt`) columns to `jnh agents|scopes memory inspect` chunk and edge tables when any returned row carries a validity timestamp, while keeping `--fields validAt,invalidAt` always valid.
- Add `PROVIDER_RIPPLE` (`"ripple"`) to `providerLabel` and `gatewayStopsAt` (`GATEWAY STOPS`, `omitEmpty: true`) to `whoamiView` in `jnh whoami`.
- Add a `GEOGRAPHY` (`geography`) column to `jnh locations` (and `jnh agents regions`, which shares `locationView`).
- Update stale `Long` help text in `TeamCmd()` and `teamSetRoleCmd()` to reflect that custom roles can be defined via `jnh team roles create|update|delete`.

## Capabilities

### New Capabilities

- `agent-memory-cli`: Supports `--from-file` on `jnh agents|scopes memory query` (including `FusedResult` rendering) and conditional bi-temporal validity columns on `jnh agents|scopes memory inspect`.
- `cli-surface`: Formats `PROVIDER_RIPPLE` and shows `gateway_stops_at` in `jnh whoami`, displays `geography` in `jnh locations`, and fixes stale role-management help text in `jnh team`.

### Modified Capabilities

None.

## Impact

- CLI files: `jnh/subcmds/memory.go`, `jnh/subcmds/account.go`, `jnh/subcmds/locations.go`, and `jnh/subcmds/team.go`.
- Tests: `jnh/subcmds/memory_test.go`, `jnh/subcmds/account_test.go`, `jnh/subcmds/team_test.go`, and a locations rendering test.
- Dependencies: None. All required proto fields already exist in `github.com/alphauslabs/jennah-sdk-go v0.89.0`.
- Server and wire compatibility: No backend, schema, or protobuf changes.
