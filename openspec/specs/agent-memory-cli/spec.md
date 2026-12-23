# agent-memory-cli Specification

## Purpose

Defines advanced file-driven querying and bi-temporal inspection display on `jnh agents memory` and `jnh scopes memory`.

## Requirements

### Requirement: Memory query supports --from-file for advanced request shapes
`jnh agents|scopes memory query` SHALL accept `--from-file <file|->` carrying a `QueryMemoryRequest` as JSON or YAML, parsed strictly with enum normalization. Combining it with query flags, or naming a conflicting scope ID in the file, SHALL be refused locally. Returned `fused` items SHALL render dynamically in table mode, stream as `"fused"` in `-o ndjson`, and refuse projections.

#### Scenario: Query with fusion link and physical as-of from file
- **WHEN** a caller runs `jnh agents memory query my-agent --from-file query.yaml` where `query.yaml` sets `link: true`, `fusion_direction: graph_first`, `as_of`, and semantic and graph sections
- **THEN** the CLI sends the normalized `QueryMemoryRequest` to `my-agent` and renders the returned sections including `fused` items

#### Scenario: --from-file combined with query flags is refused locally
- **WHEN** a caller runs `jnh scopes memory query my-scope --from-file query.yaml --text "hello"`
- **THEN** the command fails locally with a conflicting-flags refusal and sends no request

#### Scenario: Conflicting scope ID in file is refused locally
- **WHEN** a caller runs `jnh agents memory query agent-a --from-file query.yaml` where `query.yaml` sets `scope_id: agent-b`
- **THEN** the command fails locally and sends no request

### Requirement: Memory inspect conditionally displays bi-temporal validity columns
`jnh agents|scopes memory inspect` SHALL include `VALID FROM` (`validAt`) and `VALID TO` (`invalidAt`) columns in chunk and edge tables when at least one row in that section has a non-nil `valid_at` or `invalid_at` timestamp, and omit them otherwise so untemporal workspaces keep unchanged output. Passing `--fields validAt,invalidAt` on a single-section inspect SHALL remain valid even when no row carries validity timestamps.

#### Scenario: Inspect with superseded chunk shows validity columns
- **WHEN** a caller runs `jnh agents memory inspect my-agent --chunks` and at least one chunk has `valid_at` or `invalid_at` set
- **THEN** the table displays `VALID FROM` and `VALID TO` columns for the chunks

#### Scenario: Inspect without validity timestamps keeps output unchanged
- **WHEN** a caller runs `jnh agents memory inspect my-agent --chunks` and no chunk has `valid_at` or `invalid_at` set
- **THEN** the table omits `VALID FROM` and `VALID TO`
