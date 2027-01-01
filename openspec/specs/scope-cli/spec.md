# scope-cli Specification

## Purpose
Defines the terminal surface for creating, inspecting, listing, and deleting agent and subject memory scopes through `jnh scopes`.

## Requirements

### Requirement: Scope creation supports readiness polling
`jnh scopes create` SHALL accept `--wait` and `--wait-timeout` (default `5m`), mirroring `jnh agents create`. When `--wait` is set and the created scope is not yet terminal, the CLI SHALL poll `GetScope` until the scope reaches `AGENT_STATUS_ACTIVE` (success), reaches `AGENT_STATUS_FAILED` (returning an error carrying `status_detail`), or times out. Transient `NotFound` responses during provisioning SHALL be tolerated.

#### Scenario: Scope already active returns without polling
- **WHEN** a caller runs `jnh scopes create acme.user.1 --kind subject --wait` and `CreateScope` returns `AGENT_STATUS_ACTIVE`
- **THEN** the command prints the scope record and exits 0 without issuing `GetScope`

#### Scenario: Scope transitions from provisioning to active
- **WHEN** `CreateScope` returns `AGENT_STATUS_PROVISIONING` and a subsequent `GetScope` returns `AGENT_STATUS_ACTIVE`
- **THEN** `jnh scopes create --wait` polls until active and prints the active scope record

#### Scenario: Scope provisioning fails
- **WHEN** `CreateScope` returns `AGENT_STATUS_PROVISIONING` and `GetScope` returns `AGENT_STATUS_FAILED` with a detail message
- **THEN** `jnh scopes create --wait` returns a non-zero error containing that detail message
