# mcp-cli Specification

## Purpose
Defines the terminal surface for connecting local stdio and remote HTTP MCP hosts to Jennah through `jnh mcp`.

## Requirements

### Requirement: Remote MCP setup command mints a least-privilege key and prints connection details
The CLI SHALL provide `jnh mcp connect` with `--agents`, `--subjects`, `--datasets`, `--memory`, `--approver`, `--quorum`, `--label`, `--expires-in`, and `--expires-at`. It SHALL enforce selector, `--memory`, and `--quorum` rules, refuse API keys and projections before minting, mint a key with least-privilege scopes matching `/mcp`, and print the `/mcp` URL and `Authorization: Bearer` header (or JSON `{url, secret, key}`).

#### Scenario: Connect a remote MCP host with memory and datasets
- **WHEN** a signed-in caller runs `jnh mcp connect --agents support.bot --memory support.bot --datasets orders --approver ops@example.com --quorum all`
- **THEN** the CLI mints an API key with `agent.agents:read`, `agent.memory:read`, `agent.memory:write`, `datastore.datasets:read`, `datastore.schema:read`, `datastore.data:read`, `approval.requests:create`, and `approval.requests:read`, and outputs the `/mcp?approver=ops%40example.com&memory=support.bot&quorum=all` URL with the one-time key secret

#### Scenario: Missing selectors or uncovered memory target are refused locally
- **WHEN** a caller runs `jnh mcp connect` with no selectors, or with `--memory other.agent` not matched by `--agents` or `--subjects`
- **THEN** the command fails locally before calling `CreateApiKey`

#### Scenario: Projections are refused before minting
- **WHEN** a caller runs `jnh mcp connect --agents support.bot --fields keyId` or `-o name`
- **THEN** the command refuses locally before minting so the one-time secret cannot be dropped

#### Scenario: Protocol output restriction applies to jnh mcp and not jnh mcp connect
- **WHEN** a caller runs `jnh mcp -o json` versus `jnh mcp connect --agents support.bot -o json`
- **THEN** `jnh mcp -o json` is refused as protocol output, while `jnh mcp connect -o json` succeeds and prints JSON containing `url`, `secret`, and `key`
