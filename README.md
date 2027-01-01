<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/docs/assets/wordmark-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/docs/assets/wordmark-light.svg">
    <img alt="Jennah" src="docs/docs/assets/wordmark-light.svg" width="280">
  </picture>
  <div>
    <a href="https://github.com/alphauslabs/jennah/actions/workflows/default.yml"><img src="https://github.com/alphauslabs/jennah/actions/workflows/default.yml/badge.svg" alt="default"></a>
    <a href="https://github.com/alphauslabs/jennah/actions/workflows/release-jnh.yml"><img src="https://github.com/alphauslabs/jennah/actions/workflows/release-jnh.yml/badge.svg" alt="release-jnh"></a>
    <a href="https://getjennah.alphaus.cloud/docs/"><img src="https://img.shields.io/badge/Docs-getjennah.alphaus.cloud-16304f" alt="Docs"></a>
    <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License"></a>
  </div>
  <div>
    <strong>The Apache 2.0 governance control plane for AI agents, paired with <a href="https://github.com/agentgateway/agentgateway"><code>agentgateway</code></a> as the data plane.</strong>
  </div>
</div>

---

Jennah sits behind `agentgateway` over Envoy v3 `ext_authz` and OTLP to provide gateway-enforced MCP human approvals (SHA-256 canonical action binding and atomic single-use enforcement), in-VPC prompt residency, fail-closed LLM and MCP policies, and fail-closed USD and token spend caps (including `403 model_unpriced` and `429 budget_exceeded`; see [budget enforcement semantics](https://getjennah.alphaus.cloud/docs/gateway/#budget-enforcement-semantics-and-limits)) on one transactional **PostgreSQL 16+** database, with **Google Cloud Spanner** and **YugabyteDB** (v2025.2+ YSQL) supported by the same conformance suite. Shared agent memory and application datasets are optional.

**Full Apache 2.0, zero paywalls:** self-hosted Jennah runs unmetered with no SSO, RBAC, or gateway-token paywalls.

<a href="examples/mcp-approval-budget/demo.sh">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/docs/assets/gateway-demo-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/docs/assets/gateway-demo-light.svg">
    <img alt="20-second Jennah gateway demo: an MCP tool call is held with approval_pending, approved by a human in the Web Console, allowed once with approval_admitted, followed by HTTP 403 model_unpriced and HTTP 429 budget_exceeded enforcement." src="docs/docs/assets/gateway-demo-light.svg">
  </picture>
</a>

## Quickstart (3 lines)

Requires Docker with Compose v2 (`docker compose version`) and `curl`.

```bash
# 1. Start PostgreSQL 16+, agentgateway (:3000), Dex (:5556),
#    jennah (:8080/:8085), jennah-proxy (:8090), and Console (:3001)
make dev-up

# 2. Run the 3-minute MCP approval and daily USD budget demo
#    (after `jnh login --provider oidc --endpoint http://127.0.0.1:8090`
#    and setting DEMO_API_KEY)
./examples/mcp-approval-budget/demo.sh

# 3. Open the Web Console ("Continue with Local SSO (Dex)",
#    dev@localhost / dev)
open http://localhost:3001
```

Looking to run `agentgateway` inside your AWS, GCP, or Azure network while keeping prompts and replies inside your network? See [examples/vpc-prompt-residency/](examples/vpc-prompt-residency/README.md) (links our tested ECS Fargate, Cloud Run, and Azure Container Apps Terraform modules under `deploy/agentgateway/`).

### Optional local profiles, manual API key bootstrap, and production IdP notes

`make dev-up` runs `scripts/dev-up.sh`, handles `:5432` port collisions automatically, waits for services to become ready, and prints a freshly bootstrapped `JENNAH_API_KEY`. Run `make dev-down` to stop containers while preserving volumes, `make dev-clean` to remove volumes too, or see [deploy/postgres/README.md](deploy/postgres/README.md) for host-native runs, Dex/OIDC details, embeddings, and formation model setup.

To mint an additional local `jennah_sk_` API key later (note: `jennah bootstrap` creates a `provider='local'` enterprise separate from Dex OIDC login):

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

- **Approval emails ([Mailpit](https://mailpit.axllent.org/), `http://localhost:8025`):** uncomment the Mailpit `mail:` SMTP block in `deploy/postgres/config.example.yaml` and run `scripts/dev-up.sh --mail`.
- **Server-side embeddings (Hugging Face TEI CPU, `http://127.0.0.1:8088/v1`):** set `embeddingDimensions: 384`, `embeddingProvider: "openai_compatible"`, `embeddingBaseURL: "http://tei:80/v1"`, and `embeddingModel: "BAAI/bge-small-en-v1.5"` in `deploy/postgres/config.example.yaml` (run `make dev-clean` first if a PostgreSQL volume already exists with different dimensions), then run `scripts/dev-up.sh --embed` so `jennah migrate` creates 384-dimension columns (without an embedder, `memory query --text` and MCP `recall_memory` automatically fall back to PostgreSQL `tsvector` lexical search).

## How Jennah differs

Jennah does not compete with LLM routers on provider adapter count; `agentgateway` handles model and MCP proxying while Jennah owns governance, approvals, budgets, and shared agent state.

| Capability | Jennah | Enterprise API / AI Gateways (Kong AI Gateway, Portkey, TrueFoundry) | OSS LLM & MCP Proxies (LiteLLM, Bifrost, ContextForge) | Infra Control Planes (`agentgateway` alone, `kgateway`, Envoy AI Gateway) |
| :--- | :--- | :--- | :--- | :--- |
| **Role** | Governance control plane with optional shared agent state | Enterprise API/LLM/MCP management | Model/MCP router and proxy | Network data plane or K8s Gateway API controller |
| **Gateway-enforced MCP human approvals** | Yes: Apache 2.0 `ext_authz` hold, SHA-256 canonical binding, and single-use enforcement | Varies; often automated ACLs/OAuth, with HITL commonly in commercial tiers | Typically not built in | Data plane only (delegates to `ext_authz`) |
| **Split control / data plane VPC residency** | Yes: `agentgateway` runs in your VPC; control plane sees only `ext_authz`/OTLP metadata | Varies (hybrid VPC options often commercial) | Self-host full stack in VPC | Yes (data plane in VPC / cluster) |
| **Fail-closed USD & token spend caps** | Yes: Apache 2.0 post-usage ledger (`403 model_unpriced`, `429 budget_exceeded`); subject to in-flight and OTLP telemetry lag | Often commercial / Enterprise tiers | Virtual keys and basic budgets in OSS; enterprise features vary by project | Rate limits and token counters; no billing ledger |
| **OSS license without SSO/RBAC paywall** | Yes: Apache 2.0 control plane, OIDC SSO, RBAC, and unlimited gateway tokens | Open-core or commercial; SSO/RBAC/governance often gated | Core MIT/Apache 2.0; SSO/RBAC often in Enterprise editions | Yes (Apache 2.0 OSS; commercial enterprise distros exist) |
| **Optional shared agent state** | Built-in transactional memory and datasets on one DB (PostgreSQL 16+, YugabyteDB, or Cloud Spanner); dormant when unused | No | No | No |

## Recipes

- **[examples/mcp-approval-budget/](examples/mcp-approval-budget/README.md):** Put a daily USD cap and gateway-enforced MCP human approval gate in front of Claude Code or a local MCP client in under 3 minutes.
- **[examples/vpc-prompt-residency/](examples/vpc-prompt-residency/README.md):** Run stateless `agentgateway` in your AWS, GCP, or Azure network using our Terraform modules while keeping prompts and replies inside your network.

## Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/docs/assets/architecture-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="docs/docs/assets/architecture-light.svg">
  <img alt="Jennah architecture: clients send LLM and MCP calls to agentgateway (:3000), which gets an ext_authz decision from the Jennah control plane (:8085), forwards allowed calls to models, MCP servers, or jennah-proxy, and exports OTLP spans for audit. Clients also reach Jennah through jennah-proxy (:8090, REST and MCP) or directly over gRPC (:8080). State lives in PostgreSQL 16+, Google Cloud Spanner, or YugabyteDB." src="docs/docs/assets/architecture-light.svg">
</picture>

## Go further: optional unified memory and application datasets

Teams running Jennah strictly as an AI governance gateway can leave memory, datasets, and embeddings unused with no extra runtime services or overhead.

Once your agents run behind the governance gateway, Jennah also provides shared state in the same transactional database and tenant boundary, consolidating what dedicated memory stores (such as Mem0 or Zep) typically split across separate vector, graph, and metadata databases:

- **Unified agent memory:** Execution logs, exact scoped vectors (`pgvector`), lexical search (`tsvector`), and bi-temporal knowledge graphs committed atomically and read under `REPEATABLE READ` snapshots.
- **User-defined datasets:** Relational tables with SQL predicates and exact vector ranking alongside agent memory, plus optional raw gateway trace capture (stored as received, not modified or redacted).
- **Email approvals and questions:** Route application-level approval requests and structured questions to humans with an append-only audit trail.
- **Memory benchmarks:** See [benchmarks/longmemeval-results.md](benchmarks/longmemeval-results.md) for LongMemEval methodology, results, and explicit sample-size caveats.

## Components

| Directory | Purpose |
| :--- | :--- |
| `jennah/` | Main Go server (`run`, `migrate`, `bootstrap`, `keygen`, `testgrpc`, `beir`, `wire-smoke`, `approval-smoke`, `longmemeval`, and `locomo`). |
| `jennah-proxy/` | HTTP/JSON grpc-gateway and Remote MCP bridge (`:8090`). |
| `jnh/` | Command-line client (`jnh mcp`, gateway, memory, datasets, approvals, keys, roles, and OIDC/social login). |
| `app/` | Next.js web console with thin extension slots (`app/src/extensions/`). |
| `pkg/` | Exported server packages (stores, embedders, gateway `ext_authz`, cluster orchestration, cognition, RBAC, secrets, and mailers). |
| `examples/` | Runnable governance recipes and VPC prompt-residency walkthroughs. |
| `deploy/` | PostgreSQL + `agentgateway` Docker Compose stack, AWS ECS, GCP Cloud Run, and Azure Container Apps Terraform modules, and AWS BYO Bedrock IAM templates. |
| `docs/` | Zensical documentation source. |
| `openspec/` | Living capability specifications (`openspec/specs/`) and change proposals managed with [OpenSpec](https://github.com/Fission-AI/OpenSpec). |
| `benchmarks/` | LongMemEval benchmark results and evaluation harness inputs. |

## Client SDKs and API contract

External callers should use the canonical public API and semver-stable client SDKs:

- **API definitions:** [github.com/alphauslabs/jennah-api](https://github.com/alphauslabs/jennah-api)
- **Go SDK:** [github.com/alphauslabs/jennah-sdk-go](https://github.com/alphauslabs/jennah-sdk-go)
- **Python SDK:** [github.com/alphauslabs/jennah-sdk-py](https://github.com/alphauslabs/jennah-sdk-py)
- **TypeScript SDK:** [github.com/alphauslabs/jennah-sdk-ts](https://github.com/alphauslabs/jennah-sdk-ts)

> [!IMPORTANT]
> **Stability note for `pkg/`:** Packages under `pkg/` exist for server composition and enterprise extensions and carry **no Go semantic versioning guarantee**. External Go applications should depend on `jennah-sdk-go`.

## Building and testing from source

Prerequisites: Go 1.27+, Docker (for PostgreSQL 16+, Spanner emulator, and YugabyteDB tests), and Node.js 22+ (for the web console).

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
- **Community:** [GitHub Discussions](https://github.com/alphauslabs/jennah/discussions) and [r/ossjennah](https://www.reddit.com/r/ossjennah/).

## License

Apache License 2.0. See [LICENSE](LICENSE).
