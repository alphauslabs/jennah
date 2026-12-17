[![default](https://github.com/alphauslabs/jennah/actions/workflows/default.yml/badge.svg)](https://github.com/alphauslabs/jennah/actions/workflows/default.yml)
[![release-jnh](https://github.com/alphauslabs/jennah/actions/workflows/release-jnh.yml/badge.svg)](https://github.com/alphauslabs/jennah/actions/workflows/release-jnh.yml)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

## Jennah

**Open-source governance gateway and system of record for AI agents**

Jennah gives engineering teams a single self-hostable control plane for autonomous AI agents: unified memory (execution logs, exact scoped vectors, lexical search, and bi-temporal knowledge graphs), user-defined datasets, cryptographic human approvals, scoped RBAC, and an Envoy v3 `ext_authz` governance gateway built for [agentgateway](https://github.com/agentgateway/agentgateway).

Everything runs on one transactional **PostgreSQL 16+** database (`pgvector`, `tsvector`, and SQL CTE graph queries under `REPEATABLE READ` snapshots), with **YugabyteDB** (v2025.2+ YSQL via `storage.driver: "postgres"`) and **Google Cloud Spanner** supported as first-class distributed SQL options verified by the same conformance test suite.

## Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/docs/assets/architecture-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="docs/docs/assets/architecture-light.svg">
  <img alt="Jennah architecture: clients send LLM and MCP calls to agentgateway (:3000), which gets an ext_authz decision from the Jennah control plane (:8085), forwards allowed calls to models, MCP servers, or jennah-proxy, and exports OTLP spans for audit. Clients also reach Jennah through jennah-proxy (:8090, REST and MCP) or directly over gRPC (:8080). State lives in PostgreSQL 16+, YugabyteDB, or Google Cloud Spanner." src="docs/docs/assets/architecture-light.svg">
</picture>

## Quickstart (PostgreSQL + `agentgateway`)

Start PostgreSQL 16+ (`pgvector`), run migrations, generate a local Ed25519 JWT signing key, and bring up `jennah` (`:8080` gRPC, `:8085` `ext_authz`), `jennah-proxy` (`:8090` HTTP/JSON and `/mcp`), `agentgateway` (`:3000`), the bundled local OIDC IdP (`dex` on `:5556`), and the Next.js Web Console (`http://localhost:3001`):

Prerequisites: Docker Engine or Docker Desktop with the Compose v2 plugin (`docker compose version` works), `curl`, and Go 1.27+ if you want the `jnh` CLI built from this repository (`make`, then `./bin/jnh`). On macOS, Docker Desktop, OrbStack, or `colima` with the `docker` and `docker-compose` formulae (register the Compose plugin as `brew info docker-compose` describes, via `cliPluginsExtraDirs` in `~/.docker/config.json`) all work, and the stock bash 3.2 is enough.

```bash
make dev-up
```

(`make dev-up` runs `scripts/dev-up.sh`, handles `:5432` port collisions automatically, waits for services to become ready, and prints a freshly bootstrapped `JENNAH_API_KEY`. Run `make dev-down` to stop containers while preserving volumes, `make dev-clean` to remove volumes too, or see [deploy/postgres/README.md](deploy/postgres/README.md) for host-native runs, Dex/OIDC details, embeddings, and formation model setup.)

Sign in to the Web Console at `http://localhost:3001` by clicking **Continue with Local SSO (Dex)** (`dev@localhost` / `dev`), or sign in from the CLI with `jnh login --provider oidc --endpoint http://127.0.0.1:8090` (install `jnh` via [the CLI guide](docs/docs/cli.md), or run `make` to build `./bin/jnh` locally).

`make dev-up` already prints a freshly bootstrapped `JENNAH_API_KEY`. To mint an additional local `jennah_sk_` API key later (or for headless scripting) and verify the stack with `jnh` (substitute `./bin/jnh` if you built from source):

```bash
export JENNAH_ENDPOINT=http://127.0.0.1:8090
export JENNAH_API_KEY=$(
  docker compose -f deploy/postgres/docker-compose.yml \
    run --rm --no-deps jennah bootstrap \
    --config /etc/jennah/config.yaml --raw
)
jnh doctor --gateway http://127.0.0.1:3000 --require-auth
jnh whoami
```

In production, replace the local Dex block in `deploy/postgres/config.example.yaml` with your IdP (Okta, Microsoft Entra ID, Keycloak, Cognito, Auth0, Google, or GitHub) and generate a shared PKCS#8 Ed25519 signing key (`jennah keygen` or `openssl genpkey -algorithm ed25519 -out jwt.pem`) stored via `file://`, `env://`, `aws-sm://`, `aws-ssm://`, or `gcp-sm://`.

Optional local Compose profiles:

- **Approval emails ([Mailpit](https://mailpit.axllent.org/), `http://localhost:8025`):** uncomment the Mailpit `mail:` SMTP block in `deploy/postgres/config.example.yaml` and run `scripts/dev-up.sh --mail`.
- **Server-side embeddings (Hugging Face TEI CPU, `http://127.0.0.1:8088/v1`):** first set `embeddingDimensions: 384`, `embeddingProvider: "openai_compatible"`, `embeddingBaseURL: "http://tei:80/v1"`, and `embeddingModel: "BAAI/bge-small-en-v1.5"` in `deploy/postgres/config.example.yaml` (run `make dev-clean` first if a PostgreSQL volume already exists with different dimensions), then run `scripts/dev-up.sh --embed` so `jennah migrate` creates 384-dimension columns (without an embedder, `memory query --text` and MCP `recall_memory` automatically fall back to PostgreSQL `tsvector` lexical search).

## Components

| Directory | Purpose |
| :--- | :--- |
| `jennah/` | Main Go server (`run`, `migrate`, `bootstrap`, `keygen`, `testgrpc`, `beir`, `wire-smoke`, `approval-smoke`, `longmemeval`, and `locomo`). |
| `jennah-proxy/` | HTTP/JSON grpc-gateway and Remote MCP bridge (`:8090`). |
| `jnh/` | Command-line client (`jnh mcp`, memory, datasets, approvals, keys, roles, and OIDC/social login). |
| `app/` | Next.js web console with thin extension slots (`app/src/extensions/`). |
| `pkg/` | Exported server packages (stores, embedders, gateway `ext_authz`, cluster orchestration, cognition, RBAC, secrets, and mailers). |
| `deploy/` | PostgreSQL + `agentgateway` Docker Compose stack and AWS BYO Bedrock IAM templates. |
| `docs/` | MkDocs documentation source. |
| `openspec/` | Living capability specifications (`openspec/specs/`) and change proposals managed with [OpenSpec](https://github.com/Fission-AI/OpenSpec). |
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

# Enable the pre-commit secret scan hook (once per clone) and scan full history
make hooks
make secrets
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
