# Spec Delta

## ADDED Requirements

### Requirement: GetGatewayUsageSeries returns contiguous UTC daily or monthly usage buckets
`GatewayService.GetGatewayUsageSeries` (`GET /v1/gateway/usage/series`) SHALL require `gateway.events:read` and read from the persistent daily usage rollup table without event-retention loss. It SHALL accept `granularity` (`DAILY` default or `MONTHLY`), optional `since`, `until`, `model`, and `key_id`, reject invalid bounds or excessive spans with `InvalidArgument`, and return ascending zero-filled UTC buckets with request, token, and micro-USD counters.

#### Scenario: Daily series defaults to 30 UTC days and zero-fills empty days
- **WHEN** a caller holding `gateway.events:read` invokes `GetGatewayUsageSeries` with `granularity = DAILY` (or unspecified) and no `since` or `until`
- **THEN** the response returns 30 ascending UTC daily buckets ending with the current UTC day, with zeroed counters for days that have no recorded usage

#### Scenario: Monthly series aggregates daily rollups across 12 UTC months past event retention
- **WHEN** a caller holding `gateway.events:read` invokes `GetGatewayUsageSeries` with `granularity = MONTHLY` and no `since` or `until` for an enterprise with daily rollup rows older than `eventRetentionDays`
- **THEN** the response returns 12 ascending UTC monthly buckets ending with the current UTC month, summing all daily rollup rows in each month

#### Scenario: Series supports optional model and API key filters
- **WHEN** a caller passes `model` and/or `key_id` to `GetGatewayUsageSeries`
- **THEN** each bucket sums only rollup rows matching those exact filters, keeping contiguous zero-filled buckets across the requested window

#### Scenario: Invalid window bounds or excessive span returns InvalidArgument
- **WHEN** a caller passes `since >= until`, a `DAILY` span exceeding 366 UTC days, or a `MONTHLY` span exceeding 60 UTC months
- **THEN** the server rejects the request with `InvalidArgument`

#### Scenario: Caller without gateway.events:read is refused
- **WHEN** a caller lacking `gateway.events:read` invokes `GetGatewayUsageSeries`
- **THEN** the server refuses the call with `PermissionDenied`

### Requirement: jnh gateway usage supports daily and monthly time series
The `jnh gateway usage` CLI command SHALL accept `--daily` and `--monthly` flags (mutually exclusive with each other and with `--all`) plus optional `--model`, `--key-id`, `--since`, and `--until`. When `--daily` or `--monthly` is set, it SHALL call `GetGatewayUsageSeries` and print a chronological UTC table (`DAY` or `MONTH`, `REQUESTS`, `ALLOWED`, `DENIED`, `ERRORS`, `TOKENS`, `USD`, `INPUT`, `OUTPUT`, `CACHED`, and `UNPRICED`) supporting `-o json`, `-o ndjson`, and `--fields`.

#### Scenario: Operator inspects daily usage series from the CLI
- **WHEN** a signed-in user runs `jnh gateway usage --daily`
- **THEN** the CLI requests `GetGatewayUsageSeries` with `granularity = DAILY` and prints one chronological row per UTC day

#### Scenario: Operator inspects filtered monthly usage series from the CLI
- **WHEN** a signed-in user runs `jnh gateway usage --monthly --model gpt-4o --key-id key_123`
- **THEN** the CLI forwards `granularity = MONTHLY`, `model = gpt-4o`, and `key_id = key_123` and prints one chronological row per UTC month

#### Scenario: Conflicting granularity or --all flags fail locally
- **WHEN** a user runs `jnh gateway usage --daily --monthly`, `--daily --all`, or `--monthly --all`
- **THEN** the CLI exits non-zero with a clear flag-conflict error without calling the API
