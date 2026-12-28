# Local Development Setup (PostgreSQL + Dex + Jennah)

This directory contains the self-contained Docker Compose stack for running Jennah OSS locally with PostgreSQL 16 (`pgvector`), a local OIDC identity provider (Dex), `agentgateway`, and the Next.js Web Console.

## 1. Fastest path: Docker Compose (`make dev-up`)

Prerequisites: Docker Engine or Docker Desktop with the Compose v2 plugin (`docker compose version` works) and `curl`. On macOS, Docker Desktop, OrbStack, or `colima` with the `docker` and `docker-compose` formulae (register the Compose plugin as `brew info docker-compose` describes, via `cliPluginsExtraDirs` in `~/.docker/config.json`) all work. Without the `buildx` plugin, Docker falls back to its classic builder with a warning; the images still build.

From the repository root:

```bash
make dev-up
```

`make dev-up` (via `scripts/dev-up.sh`) automatically:
1. Checks whether host port `5432` is already occupied and falls back to `POSTGRES_PORT=5433` if needed.
2. Builds and starts all services (`postgres`, `jennah-migrate`, `jennah-keygen`, `dex`, `jennah`, `jennah-proxy`, `agentgateway`, and `jennah-console`).
3. Waits for `jennah-proxy` (`/healthz`), `dex` (`/.well-known/openid-configuration`), and `jennah-console` (`/login`) to return HTTP 200.
4. Mints a local `jennah_sk_` API key via `jennah bootstrap` and prints copy-pasteable `JENNAH_ENDPOINT`, `JENNAH_API_KEY`, and URLs.

`make dev-up` leaves the database empty. To optionally populate sample memory, subjects, datasets, vocabulary, pending approvals, and Agent Gateway demo state (policies, budget, model price, and sample traffic) for the Web Console, sign in via Dex and run `make dev-seed` (via `scripts/dev-seed.sh`, idempotent):

```bash
env -u JENNAH_API_KEY jnh login --provider oidc --endpoint http://localhost:8090
make dev-seed
```

Tear down while keeping PostgreSQL data and the signing key (`postgres_data` and `jennah_keys` volumes):

```bash
make dev-down
```

To also remove all volumes and start from a blank database:

```bash
make dev-clean
```

Add `--mail` (`scripts/dev-up.sh --mail`) to also start Mailpit (`http://localhost:8025`) after uncommenting the Mailpit `mail:` block in `config.example.yaml`, or `--embed` (`scripts/dev-up.sh --embed`) to start a local Hugging Face TEI CPU embedding server (`http://127.0.0.1:8088/v1`) after updating `embeddingDimensions` and `embeddingProvider` in `config.example.yaml` (see [Embeddings and Memory Formation](#embeddings-and-memory-formation)).

To run the same stack on YugabyteDB YSQL instead of PostgreSQL, use `make dev-up-yb` (`scripts/dev-up.sh --yugabyte`). It layers `docker-compose.yugabyte.yml` over the stack: a single-node YugabyteDB 2025.2 serving YSQL on the same address, user, password, and database, so `config.example.yaml` is used unchanged. The first `jennah migrate` takes about a minute on YugabyteDB. `make dev-down` and `make dev-clean` work for either database.

### Bedrock region and model ids

`agentgateway.example.yaml` pins the Bedrock backend to `region: us-east-1`. To use another region, change that value (or point the `agentgateway` service at a copy of the file through a Compose override) and export the matching `AWS_REGION` before `make dev-up`; the `agentgateway` container takes `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, and `AWS_SESSION_TOKEN` from your shell. Newer Claude models on Bedrock accept only an inference profile id, not the bare model id: for example `us.anthropic.claude-haiku-5-5` in `us-east-1` or `jp.anthropic.claude-haiku-5-5` in `ap-northeast-1`. `aws bedrock list-inference-profiles --region <region>` lists the ids your account can use; with a bare id Bedrock answers `400` ("on-demand throughput isn't supported").

`jennah` logs its per-request `ext_authz` decisions (`gateway ext_authz: outcome=...`) only at verbosity 1 (`-v=1`).

### Gateways in another network

The Compose stack runs `agentgateway` next to `jennah` and does not make it sign in. To run `agentgateway` in another network, such as a customer's VPC, turn on `requireAuth` and `publicControlPlaneURL` in the `gateway:` block of your config, then create a gateway token for it. Once `requireAuth` is on, the gateway in this stack needs a credential too. See [Remote gateways in your own network](../../docs/docs/gateway.md#remote-gateways-in-your-own-network) for the steps, the `agentgateway` config, and what it sends to Jennah.

### Ports and services

| Service | Host Port (override env) | Purpose |
| :--- | :--- | :--- |
| `postgres` | `5432` (`POSTGRES_PORT`) | PostgreSQL 16 with `pgvector` (`jennah` / `jennah`, db `jennah`) |
| `dex` | `5556` (`DEX_PORT`) | Local OIDC IdP (`dev@localhost` / `dev`) |
| `jennah` | `8080` (`JENNAH_GRPC_PORT`) | Plaintext gRPC server (reflection enabled) |
| `jennah` | `8085` (`JENNAH_EXT_AUTHZ_PORT`) | Envoy v3 `ext_authz` and OTLP/gRPC (`TraceService`, `LogsService`, and `MetricsService`) receiver for `agentgateway` and OTel clients |
| `jennah-proxy` | `8090` (`JENNAH_PROXY_PORT`) | HTTP/JSON REST gateway, OAuth callbacks, `/mcp`, and OTLP/HTTP (`/v1/traces`, `/v1/logs`, and `/v1/metrics` when `-otlp-endpoint` is set) |
| `agentgateway` | `3000` (`AGENTGATEWAY_PORT`) | LLM and MCP governance proxy (exports OTLP spans directly to `jennah:8085`) |
| `jennah-console` | `3001` (`JENNAH_CONSOLE_PORT`) | Next.js Web Console |
| `mailpit` (`--profile mail`) | `1025` / `8025` | Local SMTP trap and web inbox |
| `tei` (`--profile embed`) | `8088` (`TEI_PORT`) | Optional local Hugging Face TEI CPU embedding server (`BAAI/bge-small-en-v1.5`, 384 dims) |

All ports bind to `127.0.0.1` only so default local credentials are never exposed on external network interfaces.

**Changing interactive sign-in ports:** `POSTGRES_PORT`, `JENNAH_GRPC_PORT`, `JENNAH_EXT_AUTHZ_PORT`, and `AGENTGATEWAY_PORT` can be overridden with env vars alone. If you override `JENNAH_PROXY_PORT` (`8090`), `JENNAH_CONSOLE_PORT` (`3001`), or `DEX_PORT` (`5556`), you must also update the matching URLs in `config.example.yaml` (`auth.publicBaseURL`, `auth.allowedAppOrigins`, and `auth.oidc.issuerURL`) and `dex.example.yaml` (`issuer` and `staticClients[].redirectURIs`).

---

## 2. How the pieces fit together (PostgreSQL, Dex/OIDC, Embeddings, and Formation)

### PostgreSQL
- **Image:** `pgvector/pgvector:pg16` (YugabyteDB v2025.2+ YSQL also works via `storage.driver: "postgres"`).
- **Migrations:** `jennah-migrate` runs `jennah migrate --config /etc/jennah/config.yaml` before `jennah` starts. It creates control-plane and data-plane tables, `pgvector` columns sized to `dataPlane.regions.<id>.embeddingDimensions`, and `tsvector` lexical indexes.
- **Vector index mode:** `storage.postgres.vectorIndexMode: "exact"` (default in `config.example.yaml`) runs exact scoped cosine scans and supports any `embeddingDimensions` (including `3072`). Note that `pgvector` HNSW indexes cap at `2000` dimensions.
- **Docker vs host hostnames:** `config.example.yaml` uses Docker network names (`postgres:5432`, `dex:5556`, `/var/lib/jennah/keys/jwt.pem`). Do not pass `config.example.yaml` unmodified to a host-native `bin/jennah` process; see Section 3 below for running binaries directly on the host.

### Dex / OIDC vs `jennah bootstrap` (API-key-only)
- **Interactive login (Web Console and `jnh login`):**
  - `dex` loads `dex.example.yaml` with one static dev account: **`dev@localhost` / `dev`**.
  - `auth.oidc.issuerURL` (`http://localhost:5556/dex`) is browser-facing; `auth.oidc.internalBaseURL` (`http://dex:5556/dex`) is used by the `jennah` container for server-to-server discovery, token exchange, and JWKS fetches. Omit `internalBaseURL` if `jennah` runs on the host and can reach `issuerURL` directly.
  - `jennah-keygen` generates a PKCS#8 Ed25519 key into `jennah_keys:/var/lib/jennah/keys/jwt.pem` referenced by `auth.jwtSigningKey`.
  - `jennah-console` sets `OIDC_ENABLED=true`, `OIDC_LABEL="Local SSO (Dex)"`, `GOOGLE_ENABLED=false`, and `GITHUB_ENABLED=false` so `/login` renders only the configured Dex SSO button.
  - Plain-HTTP loopback (`http://localhost:*`) automatically relaxes `Secure` cookies for local dev while keeping `__Host-` and `Secure` on all HTTPS and non-loopback hosts.
- **Headless / API-key-only (`jennah bootstrap`):**
  - `jennah bootstrap --config /etc/jennah/config.yaml --raw` creates or reuses a `provider='local'` user and enterprise and mints a `jennah_sk_` API key.
  - Note: `jennah bootstrap` (`provider='local'`) and Dex OIDC login (`provider='oidc'`) create **separate enterprises** even for the same email. To run CLI commands against the same enterprise you are signed into in the Web Console, either sign in with `jnh login --provider oidc --endpoint http://localhost:8090` or mint an API key inside the Web Console (**Settings -> API keys**).
- **Self-hosted entitlements:** Pure OSS `jennah` (without commercial enterprise plugins) runs unmetered with full enterprise-tier capabilities (no 14-day trial expiry, datasets, custom roles, and BYO formation models enabled).

### Embeddings and Memory Formation
- **Embeddings on PostgreSQL (`embeddingProvider`):** Disabled by default so `make dev-up` starts with zero external model dependencies.
  - Without `embeddingProvider`: `memory:commit` works for execution `log` steps, `graph` nodes/edges, and `vectors` carrying a caller-supplied `embedding` float array of length `embeddingDimensions` (`3072` in `config.example.yaml`). `memory query --text` and MCP `recall_memory` automatically fall back to PostgreSQL `tsvector` lexical search (explicit `RETRIEVAL_MODE_VECTOR_ONLY` still refuses when no embedder is configured).
  - To enable semantic vector recall, managed vector commits, and `memory:form`: set `embeddingProvider` (`"openai_compatible"` for Ollama, Hugging Face TEI, vLLM, `agentgateway`, or OpenAI; or `"bedrock"` for Titan V2 / Cohere Embed via ambient AWS IAM) under `dataPlane.regions.<id>` (and optionally `datastore.locations.<id>`). For a quick local CPU embedder, first set `embeddingDimensions: 384`, `embeddingProvider: "openai_compatible"`, `embeddingBaseURL: "http://tei:80/v1"`, and `embeddingModel: "BAAI/bge-small-en-v1.5"` in `config.example.yaml` (run `make dev-clean` first if changing dimensions on an existing volume), then run `scripts/dev-up.sh --embed` so `jennah migrate` applies the matching vector column width. Startup probes the embedder and fails loudly on a dimension mismatch.
  - Do not set `embeddingEndpoint` on PostgreSQL (`embeddingEndpoint` is Spanner `ML.PREDICT` only and is rejected at startup on PostgreSQL).
- **Memory formation (`memory:form`):** Disabled by default (`memory:commit` and `memory:query` require no LLM). Once `embeddingProvider` is configured, enable `memory:form` via either:
  1. **Per-organization BYO model:** `byoFormation.openAICompatible: true` is already enabled in `config.example.yaml` (configure in Web Console **Settings -> Formation model -> OpenAI-compatible** or `jnh formation-model set --provider openai-compatible --url <url> --model <model> --no-api-key`).
  2. **Region-level platform default:** Uncomment `generativeProvider`, `generativeBaseURL`, `generativeModel`, and optional `generativeAPIKey` under `dataPlane.regions.us-east-1` (`"openai_compatible"`, `"bedrock"`, `"anthropic"`, or `"vertex"`).
  - If `embeddingProvider` is not configured, `memory:form` fails fast before invoking any LLM.

---

## 3. Running Go binaries and Next.js natively on the host

If you want fast Go/Next.js iteration without rebuilding Docker images, start only PostgreSQL (and optionally Dex) in Docker, then run the host binaries:

```bash
# 1. Start backing Postgres (and optional Dex)
cd deploy/postgres
POSTGRES_PORT=5433 docker compose up -d postgres dex

# 2. Build Go binaries from repo root
cd ../..
make

# 3. Generate a local Ed25519 JWT signing key
./bin/jennah keygen --out /tmp/jennah-jwt.pem --if-missing

# 4. Write a host-local config (127.0.0.1 hostnames, no internalBaseURL needed)
cat > /tmp/jennah-local.yaml <<'EOF'
storage:
  driver: "postgres"
  postgres:
    dsn: "postgres://jennah:jennah@127.0.0.1:5433/jennah?sslmode=disable"
    vectorIndexMode: "exact"
dataPlane:
  defaultRegion: "us-east-1"
  regions:
    us-east-1:
      database: "postgres"
      location: "US East (PostgreSQL)"
      embeddingDimensions: 3072
datastore:
  defaultLocation: "us-east-1"
  locations:
    us-east-1:
      databases: ["postgres"]
      description: "US East (PostgreSQL)"
auth:
  publicBaseURL: "http://localhost:8090"
  allowedAppOrigins: ["http://localhost:3001"]
  jwtSigningKey: "file:///tmp/jennah-jwt.pem"
  oidc:
    issuerURL: "http://localhost:5556/dex"
    clientID: "jennah-local"
    clientSecret: "jennah-local-oidc-secret"
    scopes: ["openid", "email", "profile"]
    trustEmailVerified: true
byoFormation:
  openAICompatible: true
EOF

# 5. Migrate and run jennah (:8080) and jennah-proxy (:8090)
./bin/jennah migrate --config /tmp/jennah-local.yaml
./bin/jennah run --config /tmp/jennah-local.yaml &
./bin/jennah-proxy -listen=:8090 -grpc-endpoint=127.0.0.1:8080 &

# 6. Run Next.js Web Console (:3001)
cd app && npm ci
BACKEND_BASE_URL=http://127.0.0.1:8090 \
BACKEND_PUBLIC_BASE_URL=http://localhost:8090 \
BACKEND_GRPC_ENDPOINT=127.0.0.1:8080 \
BACKEND_GRPC_INSECURE=true \
UI_ORIGIN=http://localhost:3001 \
SESSION_SECRET=jennah-local-dev-session-secret-change-in-prod \
OIDC_ENABLED=true \
OIDC_LABEL="Local SSO (Dex)" \
GOOGLE_ENABLED=false \
GITHUB_ENABLED=false \
PORT=3001 npm run dev
```

For API-key-only native dev without Dex, omit the `auth:` block from `/tmp/jennah-local.yaml` and mint a key with `./bin/jennah bootstrap --config /tmp/jennah-local.yaml --raw`.
