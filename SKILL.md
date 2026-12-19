# Jennah Coding Agent Skill (`SKILL.md`)

Use this guide when installing, configuring, verifying, or integrating Jennah (AI Agent System of Record and Governance Gateway). For full local-dev architecture details (PostgreSQL, Dex/OIDC, host-native runs, embeddings, and formation models), see `deploy/postgres/README.md`.

## 1. Local Quickstart (One Command)

From the repository root:

```bash
make dev-up
```

`make dev-up` (`scripts/dev-up.sh`) handles port `5432` conflicts automatically (falling back to `POSTGRES_PORT=5433`), starts PostgreSQL 16 (`pgvector`), runs `jennah migrate` and `jennah keygen`, starts Dex OIDC (`:5556`), `jennah` (`:8080` gRPC, `:8085` `ext_authz`), `jennah-proxy` (`:8090` HTTP/JSON and `/mcp`), `agentgateway` (`:3000`), and the Next.js Web Console (`http://localhost:3001`), waits for HTTP readiness, and prints a freshly bootstrapped `JENNAH_API_KEY`.

- **Web Console login:** Open `http://localhost:3001`, click **Continue with Local SSO (Dex)**, and sign in with `dev@localhost` / `dev`.
- **Optional Mailpit (approval email inbox on `http://localhost:8025`):** Uncomment the Mailpit `mail:` block in `deploy/postgres/config.example.yaml` and run `scripts/dev-up.sh --mail`.
- **Optional local CPU embedder (Hugging Face TEI on `http://127.0.0.1:8088/v1`):** First set `embeddingDimensions: 384`, `embeddingProvider: "openai_compatible"`, `embeddingBaseURL: "http://tei:80/v1"`, and `embeddingModel: "BAAI/bge-small-en-v1.5"` in `deploy/postgres/config.example.yaml` (run `make dev-clean` first if changing dimensions on an existing volume), then run `scripts/dev-up.sh --embed` so `jennah migrate` creates 384-dimension columns.
- **Tear down:** `make dev-down` (preserves `postgres_data`, `jennah_keys`, and `tei_data` volumes) or `make dev-clean` (removes volumes too).

Do **not** pass `deploy/postgres/config.example.yaml` directly to a host-native `bin/jennah` process: it uses Docker Compose hostnames (`postgres:5432`, `dex:5556`) and container paths (`/var/lib/jennah/keys/jwt.pem`). See `deploy/postgres/README.md` Section 3 if you need to run Go and Next.js natively on the host.

## 2. Key Local-Dev Facts (No Guessing Required)

- **PostgreSQL (`storage.driver: "postgres"`):** Schema is applied by `jennah migrate` (never hand-apply SQL). `vectorIndexMode: "exact"` supports any `embeddingDimensions` (`3072` by default).
- **Dex OIDC vs `jennah bootstrap`:**
  - `auth.oidc.issuerURL` (`http://localhost:5556/dex`) is browser-facing; `auth.oidc.internalBaseURL` (`http://dex:5556/dex`) is container-to-container back-channel.
  - `jennah bootstrap` creates a `provider='local'` enterprise, whereas Dex login creates a `provider='oidc'` enterprise. To share the Web Console's enterprise from the CLI, either run `jnh login --provider oidc --endpoint http://127.0.0.1:8090` or create an API key in **Settings -> API keys**.
  - Pure OSS `jennah` runs unmetered with full enterprise-tier entitlements (no trial expiry or paid-plan gates).
- **Embeddings on PostgreSQL (`embeddingProvider`):** Disabled by default so `make dev-up` starts with zero external model dependencies.
  - Without `embeddingProvider`: `memory:commit` works for `log`, `graph`, and `vectors` with a precomputed `embedding` array of length `embeddingDimensions` (`3072` by default). `memory query --text` and MCP `recall_memory` automatically fall back to PostgreSQL `tsvector` lexical search (explicit `RETRIEVAL_MODE_VECTOR_ONLY` still refuses with `Unimplemented`).
  - With `embeddingProvider` (`"openai_compatible"` for Ollama/TEI/vLLM/`agentgateway`/OpenAI, or `"bedrock"` for Titan/Cohere): semantic vector recall, managed vector commits, MCP `recall_memory`, and `memory:form` work end to end. Match `embeddingDimensions` to your model before `jennah migrate` (do not set `embeddingEndpoint` on PostgreSQL).
- **Memory formation (`memory:form`):** Disabled by default (`memory:commit` and `memory:query` need no LLM). Once `embeddingProvider` is configured, enable via `dataPlane.regions.<id>.generativeProvider` (`"openai_compatible"`, `"bedrock"`, `"anthropic"`, or `"vertex"`) or per-organization BYO models (`byoFormation.openAICompatible: true` is pre-enabled in `config.example.yaml`). Without an embedder, `memory:form` refuses up front before calling any LLM.

## 3. Building from Source

```bash
make
# Produces bin/jennah, bin/jennah-proxy, and bin/jnh (CGO_ENABLED=0 by default)
```

## 4. CLI (`jnh`) Usage for Coding Agents

Always use structured output (`-o json` or `JENNAH_OUTPUT=json`) and `--dry-run` for safe previews:

```bash
export JENNAH_ENDPOINT="http://127.0.0.1:8090"
export JENNAH_API_KEY="jennah_sk_..."   # printed by `make dev-up`
export JENNAH_OUTPUT="json"

# Verify stack health and auth
./bin/jnh doctor --gateway http://127.0.0.1:3000 --require-auth
./bin/jnh whoami

# Create an agent workspace and commit log + graph memory (pass a file path, not `-`)
./bin/jnh agents create my-agent
cat > /tmp/mem.json <<'EOF'
{
  "log": {"step_id": "s-1", "thought_process": "noted preference", "tool_used": "memory.commit"},
  "graph": {
    "nodes": [{"node_id": "n-1", "label": "Tokyo", "properties": {"type": "Location"}}],
    "edges": []
  }
}
EOF
./bin/jnh agents memory commit my-agent --from-file /tmp/mem.json
./bin/jnh agents memory inspect my-agent

# Create a subject scope (--kind is required: subject or agent)
./bin/jnh scopes create customer-1 --kind subject

# Create a dataset, declare a table, commit a row, and query
./bin/jnh datasets create orders
cat > /tmp/schema.yaml <<'EOF'
tables:
  - name: items
    columns:
      - name: id
        type: COLUMN_TYPE_STRING
      - name: amount
        type: COLUMN_TYPE_INT64
    primary_key: [id]
EOF
./bin/jnh datasets schema declare orders --from-file /tmp/schema.yaml
cat > /tmp/rows.yaml <<'EOF'
operations:
  - table: items
    type: OPERATION_TYPE_UPSERT
    row:
      columns:
        id:     { string_value: "item-1" }
        amount: { int64_value: 100 }
EOF
./bin/jnh datasets commit orders --from-file /tmp/rows.yaml
./bin/jnh datasets query orders --table items

# Raise a human approval request
./bin/jnh approvals create --request-key "req-1" --agent my-agent \
  --approver dev@localhost --title "Approve deploy" --summary "Deploy v1"

# Run stdio MCP bridge for local coding-agent tool use
./bin/jnh mcp
```

## 5. SDK Integration

Do not import `github.com/alphauslabs/jennah/pkg/...` in external applications (`pkg/` has no Go semver stability guarantee). Use the published SDKs instead (pass `endpoint="localhost:8080"` and `insecure=True` for local plaintext gRPC):

- Go: `github.com/alphauslabs/jennah-sdk-go`
- Python: `jennah-sdk-py`
- TypeScript: `jennah-sdk-ts`

## 6. Governance Gateway (`agentgateway` + `ext_authz`)

Jennah serves Envoy v3 `ext_authz` over gRPC on `:8085` (configured under `gateway:` in `deploy/postgres/config.example.yaml`). Requests sent to `agentgateway` (`:3000`) with `Authorization: Bearer <jwt-or-jennah_sk>` are authorized against:

- Enterprise RBAC and API key scopes
- Glob-based model and MCP tool allow/deny policies
- Per-enterprise request rate limits
- Gateway-enforced MCP human approvals (SHA-256 canonical action binding and single-use enforcement)

## 7. Verification Commands

```bash
CGO_ENABLED=0 go test -count=1 ./...
cd app && npm test && npx next typegen && npx tsc --noEmit
```
