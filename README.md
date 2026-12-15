[![default](https://github.com/alphauslabs/jennah/actions/workflows/default.yml/badge.svg)](https://github.com/alphauslabs/jennah/actions/workflows/default.yml)
[![release-jnh](https://github.com/alphauslabs/jennah/actions/workflows/release-jnh.yml/badge.svg)](https://github.com/alphauslabs/jennah/actions/workflows/release-jnh.yml)

## Jennah

**Open-source AI Agent System of Record and Governance Gateway (Apache 2.0).**

Jennah gives engineering teams a single self-hostable control plane for autonomous AI agents: unified memory (execution logs, exact scoped vectors, lexical search, and bi-temporal knowledge graphs), user-defined datasets, cryptographic human approvals, scoped RBAC, and an Envoy v3 `ext_authz` governance gateway built for [agentgateway](https://github.com/agentgateway/agentgateway).

Everything runs on one transactional **PostgreSQL 16+** database (`pgvector`, `tsvector`, and SQL CTE graph queries under `REPEATABLE READ` snapshots), with **YugabyteDB** (v2025.2+ YSQL via `storage.driver: "postgres"`) and **Google Cloud Spanner** supported as first-class distributed SQL options verified by the same conformance test suite.

## Architecture

```text
 [Agents / IDEs / Apps]
           |  OpenAI / Anthropic / MCP
           v
+----------------------+    gRPC ext_authz (:8085)    +----------------------------+
|     agentgateway     | ---------------------------> |   Jennah Control Plane     |
|  (Rust Data Plane)   |                              |  - RBAC & Scoped API Keys  |
|  - LLM Routing       |                              |  - Unified Memory & Graph  |
|  - MCP Federation    |                              |  - Datasets & Schemas      |
+----------+-----------+                              |  - Ed25519 Human Approvals |
           |                                          |  - SMTP / SES Mailers      |
           v                                          +--------------+-------------+
  [AWS Bedrock / LLMs]                                               |
  [jennah-proxy /mcp ]                                               v
                                                      +----------------------------+
                                                      | PostgreSQL 16+ (pgvector)  |
                                                      | YugabyteDB (YSQL)          |
                                                      | Google Cloud Spanner       |
                                                      +----------------------------+
```

## Quickstart (PostgreSQL + `agentgateway`)

Start PostgreSQL 16+ (`pgvector`), run migrations, and bring up `jennah` (`:8080` gRPC, `:8085` `ext_authz`), `jennah-proxy` (`:8090` HTTP/JSON and `/mcp`), `agentgateway` (`:3000`), and the Next.js Web Console (`http://localhost:3001`):

```bash
cd deploy/postgres
docker compose up -d --build
```

Mint a local root account, enterprise, and API key (no external OAuth or OIDC provider needed for local testing), then verify the stack with `jnh`:

```bash
export JENNAH_ENDPOINT=http://127.0.0.1:8090
export JENNAH_API_KEY=$(
  docker compose run --rm --no-deps jennah bootstrap \
    --config /etc/jennah/config.yaml --raw
)
jnh doctor --gateway http://127.0.0.1:3000 --require-auth
jnh whoami
```

To enable interactive browser and `jnh login` sign-in (Google, GitHub, or generic OIDC), generate a PKCS#8 Ed25519 signing key and configure the `auth:` block in `deploy/postgres/config.example.yaml` (`auth.jwtSigningKey` accepts `file://`, `env://`, `aws-sm://`, `aws-ssm://`, or `gcp-sm://`, and must be shared across all replicas):

```bash
openssl genpkey -algorithm ed25519 -out jwt.pem
```

To test outbound approval emails locally with [Mailpit](https://mailpit.axllent.org/) (web inbox on `http://localhost:8025`), uncomment the `mail:` SMTP block in `deploy/postgres/config.example.yaml` and run:

```bash
cd deploy/postgres
docker compose --profile mail up -d --build
```

## Components

| Directory | Purpose |
| :--- | :--- |
| `jennah/` | Main Go server (`run`, `migrate`, `bootstrap`, `testgrpc`, `beir`, `wire-smoke`, `approval-smoke`, `longmemeval`, and `locomo`). |
| `jennah-proxy/` | HTTP/JSON grpc-gateway and Remote MCP bridge (`:8090`). |
| `jnh/` | Command-line client (`jnh mcp`, memory, datasets, approvals, keys, roles, and OIDC/social login). |
| `app/` | Next.js web console with thin extension slots (`app/src/extensions/`). |
| `pkg/` | Exported server packages (stores, gateway `ext_authz`, cluster orchestration, cognition, RBAC, secrets, and mailers). |
| `deploy/` | PostgreSQL + `agentgateway` Docker Compose stack and AWS BYO Bedrock IAM templates. |
| `docs/` | MkDocs documentation source. |
| `benchmarks/` | LongMemEval benchmark results and evaluation harness inputs. |

## Client SDKs and API contract

External callers should use the canonical public API and semver-stable client SDKs:

- **API definitions:** [github.com/alphauslabs/jennah-api](https://github.com/alphauslabs/jennah-api)
- **Go SDK:** [github.com/alphauslabs/jennah-sdk-go](https://github.com/alphauslabs/jennah-sdk-go)
- **Python SDK:** [github.com/alphauslabs/jennah-sdk-py](https://github.com/alphauslabs/jennah-sdk-py)
- **TypeScript SDK:** [github.com/alphauslabs/jennah-sdk-ts](https://github.com/alphauslabs/jennah-sdk-ts)

> **Stability note for `pkg/`:** Packages under `pkg/` exist for server composition and enterprise extensions and carry **no Go semantic versioning guarantee**. External Go applications should depend on `jennah-sdk-go`.

## Building and testing from source

Prerequisites: Go 1.27+, Docker (for PostgreSQL 16+, YugabyteDB, and Spanner emulator tests), and Node.js 22+ (for the web console).

```bash
# Build all Go binaries into bin/ (CGO_ENABLED=0 by default)
make

# Run unit and static guard tests
go test ./...

# Run PostgreSQL 16+ / YugabyteDB (YSQL) conformance and E2E tests
# (for YugabyteDB, point TEST_POSTGRES_DSN at your YSQL port, e.g. :5433)
TEST_POSTGRES_DSN=\
"postgres://jennah:jennah@127.0.0.1:5432/jennah_test?sslmode=disable" \
  ./scripts/postgres-test.sh

# Run Cloud Spanner emulator conformance tests
./scripts/spanner-emulator.sh

# Run Next.js web console tests and type checks
cd app && npm ci && npm test
npx next typegen && npx tsc --noEmit
```

Multi-node cluster orchestration (`pkg/cluster`) supports [hedge](https://github.com/flowerinthenight/hedge) for GCP and Cloud Spanner (pure Go, `CGO_ENABLED=0`), [hedge-cb](https://github.com/flowerinthenight/hedge-cb) for AWS EC2 ASG and EKS with PostgreSQL or Aurora DSQL, and standalone (`none`) mode for single-node deployments. To build with `hedge-cb` and [AWS ClockBound](https://github.com/aws/clock-bound) 3.0 (via [clockbound-ffi-go](https://github.com/flowerinthenight/clockbound-ffi-go)), pass `CGO_ENABLED=1` with `libclockbound` installed.

## Documentation and agent discovery

- **Docs:** [getjennah.alphaus.cloud/docs/](https://getjennah.alphaus.cloud/docs/) (source in `docs/`)
- **Coding agents:** See [SKILL.md](SKILL.md) for agent-ready installation, verification, and integration steps.

## Security and contributing

- **Security disclosures:** See [SECURITY.md](SECURITY.md).
- **Contributions:** See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).

<!-- throwaway fork review test, do not merge -->
