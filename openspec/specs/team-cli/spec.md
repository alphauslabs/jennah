# team-cli Specification

## Purpose

Defines the terminal surface for managing the active enterprise's identity, membership, and root ownership via `jnh enterprise` and `jnh team`.

## Requirements

### Requirement: Enterprises can be renamed from the CLI
The CLI SHALL provide `jnh enterprise rename <name>` backed by `AuthService.UpdateEnterprise` (`PATCH /v1/org`). It SHALL trim surrounding whitespace, reject a blank name locally, and refuse API-key authentication locally because renaming is a management-class operation. It SHALL support `--dry-run` and all shared output formats, rendering the updated `Enterprise` record.

#### Scenario: Rename the active enterprise
- **WHEN** a signed-in root or admin runs `jnh enterprise rename "Acme Corp"`
- **THEN** the CLI sends `PATCH /v1/org` with `{"name":"Acme Corp"}` and renders the updated enterprise ID and name

#### Scenario: Blank name is refused locally
- **WHEN** a caller runs `jnh enterprise rename "   "`
- **THEN** the command fails locally before any network call

#### Scenario: API key cannot rename an enterprise
- **WHEN** a caller authenticated with an API key runs `jnh enterprise rename "Acme Corp"`
- **THEN** the command fails locally with a management-by-key refusal and sends no request

### Requirement: Root ownership can be transferred from the CLI with confirmation
The CLI SHALL provide `jnh team transfer-root <user-id>` backed by `AuthService.TransferRoot` (`POST /v1/org:transferRoot`). It SHALL refuse API-key authentication locally. Without `--yes` (and not under `--dry-run`), it SHALL look up the target member, warn that the target becomes owner and the caller becomes admin, and require interactive `'yes'` confirmation. On success, it SHALL render both `newRoot` and `previousRoot`.

#### Scenario: Transfer root interactively
- **WHEN** the signed-in owner runs `jnh team transfer-root u-2` without `--yes` in a terminal
- **THEN** the CLI prints the target member's email and current role, warns that the caller will be demoted to admin and only the new owner can reverse it, and transfers ownership only after `'yes'` is entered

#### Scenario: Non-interactive transfer requires --yes
- **WHEN** a caller runs `jnh team transfer-root u-2` with non-terminal stdin and without `--yes`
- **THEN** the command refuses with a confirmation-required error and sends no request

#### Scenario: Scripted transfer with --yes
- **WHEN** the signed-in owner runs `jnh team transfer-root u-2 --yes -o json`
- **THEN** the CLI sends `POST /v1/org:transferRoot` with `{"newRootUserId":"u-2"}` and prints the verbatim `TransferRootResponse`

#### Scenario: API key cannot transfer root ownership
- **WHEN** a caller authenticated with an API key runs `jnh team transfer-root u-2 --yes`
- **THEN** the command fails locally with a management-by-key refusal and sends no request
