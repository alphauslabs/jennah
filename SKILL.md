# Jennah Coding Agent Skill (`SKILL.md`)

Use this guide when installing, configuring, verifying, or integrating Jennah (AI Agent System of Record and Governance Gateway).

## 1. Local Quickstart (PostgreSQL 16+ and `agentgateway`)

Start the full local stack (PostgreSQL 16+ with `pgvector`, schema migration, `jennah` gRPC on `:8080` and Envoy v3 `ext_authz` on `:8085`, `jennah-proxy` HTTP/JSON and `/mcp` on `:8090`, `agentgateway` on `:3000`, and the Next.js Web Console on `http://localhost:3001`):

```bash
cd deploy/postgres
docker compose up -d --build
```

Optional local email inbox (Mailpit on `http://localhost:8025` for approval emails):

```bash
cd deploy/postgres
docker compose --profile mail up -d --build
```

Verify containers and end-to-end wiring deterministically:

```bash
docker compose ps
./bin/jnh doctor --endpoint http://127.0.0.1:8090 --gateway http://127.0.0.1:3000 -o json
```

## 2. Building from Source

```bash
make
# Produces bin/jennah, bin/jennah-proxy, and bin/jnh
```

## 3. CLI (`jnh`) Usage for Coding Agents

Always use structured output (`-o json` or `JENNAH_OUTPUT=json`) and `--dry-run` for safe previews:

```bash
export JENNAH_ENDPOINT="http://127.0.0.1:8090"
export JENNAH_API_KEY="jennah_sk_..."
export JENNAH_OUTPUT="json"

# Inspect agents, scopes, datasets, and approvals
./bin/jnh agents list
./bin/jnh datasets list
./bin/jnh approvals list

# Run stdio MCP bridge for local coding-agent tool use
./bin/jnh mcp
```

## 4. SDK Integration

Do not import `github.com/alphauslabs/jennah/pkg/...` in external applications (`pkg/` has no Go semver stability guarantee). Use the published SDKs instead:

- Go: `github.com/alphauslabs/jennah-sdk-go`
- Python: `jennah-sdk-py`
- TypeScript: `jennah-sdk-ts`

## 5. Governance Gateway (`agentgateway` + `ext_authz`)

Jennah serves Envoy v3 `ext_authz` over gRPC on `:8085` (configured under `gateway:` in `deploy/postgres/config.example.yaml`). Requests sent to `agentgateway` (`:3000`) with `Authorization: Bearer <jwt-or-jennah_sk>` are authorized against:

- Enterprise RBAC and API key scopes
- Glob-based model and MCP tool allow/deny policies
- Per-enterprise request rate limits
- Optional Ed25519-signed Jennah Approval receipts

## 6. Verification Commands

```bash
CGO_ENABLED=0 go test -count=1 ./...
cd app && npm test && npx next typegen && npx tsc --noEmit
```
