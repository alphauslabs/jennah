# datastore-cli Specification

## Purpose
Defines the terminal surface for managing application datasets, schemas, and rows through `jnh datasets`.

## Requirements

### Requirement: Dataset creation supports readiness polling without losing minted keys
`jnh datasets create` SHALL accept `--wait` and `--wait-timeout` (default `5m`), polling `GetDataset` until `DATASET_STATUS_ACTIVE`, `DATASET_STATUS_FAILED` (error carrying `status_detail`), or timeout, tolerating transient `NotFound` responses. When `--with-key` is combined with `--wait`, the one-time API key ID and secret returned by `CreateDataset` SHALL be printed before polling begins (or in structured output even if polling fails or times out) so the minted secret is never lost.

#### Scenario: Dataset transitions from provisioning to active
- **WHEN** `CreateDataset` returns `DATASET_STATUS_PROVISIONING` and a subsequent `GetDataset` returns `DATASET_STATUS_ACTIVE`
- **THEN** `jnh datasets create --wait` polls until active and prints the active dataset record

#### Scenario: Minted key secret survives a failed or timed-out wait
- **WHEN** a caller runs `jnh datasets create ds1 --with-key --wait` and `CreateDataset` returns a key secret while polling later fails or times out
- **THEN** the one-time API key ID and secret are still emitted to the caller before the command exits non-zero

#### Scenario: Already active dataset skips polling
- **WHEN** `CreateDataset` returns `DATASET_STATUS_ACTIVE` with `--wait`
- **THEN** the command returns immediately without calling `GetDataset`
