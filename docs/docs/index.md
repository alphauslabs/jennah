# Getting started

Jennah is an **open-source (Apache 2.0) governance gateway and system of record for AI agents**. It gives engineering teams one control plane for what agents are allowed to call, what they know, the application records they work on, and the human decisions made about them.

Agents and operators connect through [`agentgateway`](https://github.com/agentgateway/agentgateway) (Envoy v3 `ext_authz`), HTTP/JSON, [gRPC](grpc.md), the [Python](python.md), [TypeScript](typescript.md), and [Go](go.md) SDKs, the [`jnh` CLI](cli.md), or an [MCP server](mcp.md). Everything runs on one transactional **PostgreSQL 16+** database (`pgvector` and `tsvector`), with **Google Cloud Spanner** and **YugabyteDB** supported as first-class distributed SQL options. Use any model provider and any agent framework, and keep your governance and state when you switch.

| Layer | What it handles | Documentation |
|---|---|---|
| **Govern (Agent gateway)** | Fail-closed LLM and MCP policies, post-usage token and USD spend caps, custom model prices, gateway-enforced tool approvals, and OTLP cost telemetry | [Agent gateway](gateway.md), [Approvals](approvals.md#gateway-enforced-approvals) |
| **Remember (Agent memory, optional)** | Execution logs, vector chunks, lexical search, and bi-temporal knowledge graphs written atomically and read from a single snapshot | [Scopes and subjects](scopes.md), [Forming memory](forming.md), [Retrieval channels](retrieval.md), [Temporal memory](temporal.md) |
| **Store (Application datastore, optional)** | Relational tables (users, orders, documents, and captured gateway traces) stored alongside agent memory with SQL predicates, joins, and exact vector search | [Application datastore](datastore.md), [Row operations](datastore-rows.md) |
| **Decide (Approvals)** | Human approval requests and structured questions with an append-only audit log, checked by your application or enforced directly by the gateway | [Approvals](approvals.md) |

![Jennah architecture: clients send LLM and MCP calls to agentgateway (:3000), which gets an ext_authz decision from the Jennah control plane (:8085), forwards allowed calls to models, MCP servers, or jennah-proxy, and exports OTLP spans for audit. Clients also reach Jennah through jennah-proxy (:8090, REST and MCP) or directly over gRPC (:8080). State lives in PostgreSQL 16+, YugabyteDB, or Google Cloud Spanner.](assets/architecture-light.svg#only-light)
![Jennah architecture: clients send LLM and MCP calls to agentgateway (:3000), which gets an ext_authz decision from the Jennah control plane (:8085), forwards allowed calls to models, MCP servers, or jennah-proxy, and exports OTLP spans for audit. Clients also reach Jennah through jennah-proxy (:8090, REST and MCP) or directly over gRPC (:8080). State lives in PostgreSQL 16+, YugabyteDB, or Google Cloud Spanner.](assets/architecture-dark.svg#only-dark)

## Architecture: four layers, one control plane

All four layers sit behind one enterprise tenant boundary and one [RBAC and selector model](access-control.md). Agent memory and the application datastore are optional: teams deploying Jennah strictly as an AI governance gateway can leave memory, datasets, and embeddings unused with no extra runtime services or overhead. When enabled, agent memory and the application datastore share the same transactional storage engine, so one query, one transaction, and one snapshot span both.

### Govern: LLM and MCP gateway

Pairing [`agentgateway`](https://github.com/agentgateway/agentgateway) with Jennah's Envoy v3 `ext_authz` listener (`:8085`) puts runtime policy, budget, and approval enforcement in front of every model and MCP call. Requests to model providers travel directly from `agentgateway` in your network, while Jennah authorizes each call, strips the caller's Jennah API key before forwarding, and ingests native OTLP/gRPC telemetry for deterministic USD cost attribution. See [Agent gateway](gateway.md).

### Remember: agent memory (substrate and cognition)

For agent memory, Jennah exposes two API surfaces targeting the same storage engine:

- **Substrate (`memory:query` and `memory:commit`)**: The direct, low-latency data plane. Callers explicitly manage and query vector chunks, knowledge graph nodes and edges, execution log steps, and metadata. Substrate operations execute deterministically within milliseconds with no LLM required, giving callers full control over record IDs, chunk boundaries, and supersession lifecycles.
- **Cognition / Forming (`memory:form`)**: The automated extraction and reconciliation layer. Callers submit raw conversation turns and tool traces. Jennah uses model inference to extract candidate facts and relationships, reconciles them against existing workspace memory to detect contradictions and temporal supersessions, and commits the resulting mutations to the substrate.

| Dimension | Substrate (`memory:query` / `memory:commit`) | Cognition (`memory:form`) |
|---|---|---|
| **Input** | Pre-chunked vectors, graph nodes and edges, log steps | Raw conversation turns and tool traces |
| **Extraction** | Client-managed chunking and entity structuring | Automated LLM fact and relationship extraction |
| **Reconciliation** | Client-specified supersessions | Automated contradiction detection and supersession |
| **Latency** | Milliseconds | Seconds (model inference) |
| **Identifiers** | Client-provided IDs | Deterministic, content-derived IDs |
| **Use cases** | Structured ingestion, custom pipelines, low write latency | Automated conversation memory without custom pipelines |

Both surfaces share the same storage engine and isolation boundaries, so direct commits and automated formation coexist inside the same workspace. On self-hosted OSS deployments, `memory:form` and server-side embeddings are optional and disabled by default (see [Self-hosting](self-hosting.md#embeddings-and-memory-formation-models)).

### Store: application datastore

Agents rarely operate on conversation memory alone; they also read and mutate business records such as tickets, orders, and inventory. The [application datastore](datastore.md) hosts custom relational tables in the same consistent backend as agent memory. Each dataset is a peer of an agent workspace, supports typed columns (`STRING`, `INT64`, `FLOAT64`, `BOOL`, `TIMESTAMP`, `JSON`, and `VECTOR`), and executes SQL predicates, multi-table joins, and exact vector distance rankings at a single snapshot.

### Decide: human approvals and questions

When an agent prepares to take a side-effect action or needs human input to disambiguate a task, the [Approvals API](approvals.md) routes an approval request ("may I?") or a structured question ("which?" or "what?") to specific people and records who answered, what they saw, and when they decided in an append-only audit log.

Approvals support two enforcement models:

- **Application-checked:** Your application creates the approval, waits on `:wait`, and proceeds only when the decision resolves to `APPROVED`.
- **Gateway-enforced:** An administrator attaches `--require-approval` and a list of approvers to a [gateway policy](gateway.md) for MCP tool calls. `agentgateway` holds the call until a person approves, and each approval admits one identical call. See [Gateway-enforced approvals](approvals.md#gateway-enforced-approvals).

## 1. Install the CLI (`jnh`)

`jnh` communicates with Jennah over HTTP/JSON and supports Google, GitHub, and Generic OIDC logins (browser loopback and `--device` flows for headless or SSH sessions), as well as API keys:

=== "Homebrew (macOS / Linux)"

    ```sh
    brew install flowerinthenight/tap/jnh
    ```

=== "macOS / Linux"

    ```sh
    BASE=https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh
    curl -fsSL "$BASE/install.sh" | bash
    ```

=== "Windows (PowerShell)"

    ```powershell
    $base = "https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh"
    irm "$base/install.ps1" | iex
    ```

Verify the installation:

```sh
jnh version
```

!!! tip "Version pinning, upgrades, and building from source"
    Export `JENNAH_VERSION=jnh-v1.2.3` before running the install script to pin a release, or set `JENNAH_INSTALL_DIR` for a custom target directory. Run `jnh upgrade` (or `brew upgrade jnh` on Homebrew) to update. If you cloned `alphauslabs/jennah`, `make` builds `./bin/jnh` directly from source.

## 2. Choose how to run Jennah

Run the full Apache 2.0 stack locally with Docker Compose, or sign in to hosted **Jennah Cloud**:

=== "Self-host locally (Apache 2.0)"

    Prerequisites: Docker Engine or Docker Desktop with Compose v2 and `curl`.

    ```sh
    git clone https://github.com/alphauslabs/jennah.git
    cd jennah
    make dev-up
    ```

    `make dev-up` starts PostgreSQL 16 (`pgvector`), runs `jennah migrate` and `jennah keygen`, brings up `jennah` (`:8080` gRPC, `:8085` `ext_authz` and OTLP), `jennah-proxy` (`:8090` HTTP/JSON and `/mcp`), `agentgateway` (`:3000`), a bundled local OIDC IdP (`dex` on `:5556`), and the Next.js Web Console (`http://localhost:3001`), and prints a freshly bootstrapped `JENNAH_API_KEY`.

    Sign in to the Web Console at `http://localhost:3001` via **Continue with Local SSO (Dex)** (`dev@localhost` / `dev`), and sign in from the CLI to share that same enterprise (required for management commands like creating policies, budgets, and API keys):

    ```sh
    jnh login --provider oidc --endpoint http://127.0.0.1:8090
    jnh doctor --gateway http://127.0.0.1:3000 --require-auth
    jnh whoami
    ```

    For headless scripts using the bootstrapped key printed by `make dev-up`, export `JENNAH_ENDPOINT=http://127.0.0.1:8090` and `JENNAH_API_KEY=jennah_sk_...`. See [Self-hosting](self-hosting.md) for production OIDC, SMTP, embeddings, formation models, and YugabyteDB or Cloud Spanner configuration.

=== "Jennah Cloud (hosted)"

    Sign in with Google or GitHub to provision an enterprise automatically with your account as root administrator:

    [Open Jennah Cloud console :material-open-in-new:](https://jennah-app.alphaus.cloud){ .md-button .md-button--primary }

    Then authenticate the CLI:

    ```sh
    # Google OAuth (default); pass --provider github for GitHub, or --device for headless/SSH
    jnh login
    jnh whoami
    ```

    !!! info "Enterprise / Jennah Cloud"
        New Jennah Cloud enterprises start with a 30-day trial at Pro allowances and continue on the Free plan when the trial ends. Hosted remote gateways (`jennah-gw.alphaus.cloud:443`) are included in the Trial, Pro, Scale, Team, and Enterprise plans. See [Plans, billing, and overage](https://getjennah.alphaus.cloud/docs/plans-and-billing/) and [Agent gateway in Jennah Cloud](https://getjennah.alphaus.cloud/docs/agent-gateway-cloud/).

### Generate an API key

Interactive users (`jnh login` and the Web Console) authenticate with a session token; SDK clients, agent runtimes, and `agentgateway` callers authenticate with an API key (`jennah_sk_...`). Creating an API key requires an interactive login holding `iam.apikeys:create` (held by `root`, `admin`, or a [custom role](access-control.md)).

A new key reaches no agent workspaces, datasets, or subject scopes by default. Grant explicit selectors per namespace:

=== "Console"

    Open **Settings -> API keys**, enter a label (such as `support-agent`), add selectors under **Agent access**, **Dataset access**, and **Subject access** (for example `demo.*`), optionally narrow permission scopes, select **Create key**, and copy the generated secret.

=== "CLI"

    Unset `JENNAH_API_KEY` first if it is exported in your shell, because API keys cannot create other API keys:

    ```sh
    jnh keys create --label support-agent \
      --agents 'demo.*' \
      --datasets 'demo.*' \
      --subjects 'demo.*'
    ```

=== "API"

    ```sh
    curl -sX POST "${JENNAH_ENDPOINT:-https://jennah.alphaus.cloud}/v1/apikeys" \
      -H "Authorization: Bearer $ACCESS_TOKEN" \
      -H "Content-Type: application/json" \
      -d '{
            "label": "support-agent",
            "agent_selectors": ["demo.*"],
            "dataset_selectors": ["demo.*"],
            "subject_selectors": ["demo.*"]
          }'
    ```

The secret key (`jennah_sk_...`) is displayed only once upon creation.

!!! warning "Secret key retention"
    Jennah stores only a one-way cryptographic hash of the API key. If the secret is lost, revoke the key and create a new one.

## 3. Five-minute tour across all four layers

Once signed in with `jnh login`, you can exercise all four layers directly from the terminal. Every command below works out of the box on both local `make dev-up` (no external LLM or embedder required) and Jennah Cloud.

### Layer 1: Govern (Agent gateway)

Check gateway status, add a model policy and a fail-closed USD budget, and inspect traffic telemetry (on Jennah Cloud, creating policies and budgets requires a Pro or higher plan):

```sh
# Confirm gateway governance is enabled and see defaults
jnh gateway status

# Block expensive models across the enterprise
jnh gateway policies set block-opus \
  --effect deny --priority 10 --models '*opus*'

# Enforce a fail-closed daily USD cap
jnh gateway budgets set daily-cap \
  --scope enterprise --period daily --max-usd 50.00

# Inspect policies, budgets, and recent usage
jnh gateway policies list
jnh gateway budgets list
jnh gateway usage --since 24h
```

See [Agent gateway](gateway.md) for custom model prices, `agentgateway.yaml` configuration, and connecting remote gateways in your own VPC.

### Layer 2: Remember (Agent memory)

Create an agent workspace, commit an execution log step and knowledge graph facts, inspect stored state, and query it back:

```sh
jnh agents create demo.assistant

cat > /tmp/mem.json <<'EOF'
{
  "log": {
    "step_id": "step-1",
    "thought_process": "Recorded customer billing preference.",
    "tool_used": "memory.commit"
  },
  "graph": {
    "nodes": [
      { "node_id": "cust-1", "label": "Acme Corp" },
      { "node_id": "jpy", "label": "Japanese Yen" }
    ],
    "edges": [
      {
        "edge_id": "e-1",
        "source_node_id": "cust-1",
        "target_node_id": "jpy",
        "relationship_type": "PREFERS_CURRENCY"
      }
    ]
  }
}
EOF

jnh agents memory commit demo.assistant --from-file /tmp/mem.json
jnh agents memory inspect demo.assistant
```

To let Jennah automatically extract facts, build graph edges, and reconcile contradictions from raw conversation turns, use `memory:form` ([Forming memory](forming.md)) and try the interactive `memchat` agent in [Demo agents](demo-agents.md).

### Layer 3: Store (Application datastore)

Create a dataset, declare a typed relational table, commit rows atomically, and query them:

```sh
jnh datasets create demo.orders

cat > /tmp/schema.yaml <<'EOF'
tables:
  - name: orders
    columns:
      - name: order_id
        type: COLUMN_TYPE_STRING
      - name: amount_cents
        type: COLUMN_TYPE_INT64
    primary_key: [order_id]
EOF

jnh datasets schema declare demo.orders --from-file /tmp/schema.yaml

cat > /tmp/rows.yaml <<'EOF'
operations:
  - table: orders
    type: OPERATION_TYPE_UPSERT
    row:
      columns:
        order_id: { string_value: "ord-1001" }
        amount_cents: { int64_value: 4200 }
EOF

jnh datasets commit demo.orders --from-file /tmp/rows.yaml
jnh datasets query demo.orders --table orders --where 'amount_cents>1000'
```

See [Application datastore](datastore.md) and [Row operations](datastore-rows.md) for multi-table joins, vector columns, retention policies, and preconditions.

### Layer 4: Decide (Human approvals)

Create an approval request or structured question, or bind human approval directly to an MCP tool through a gateway policy:

```sh
# Raise a human approval request
jnh approvals create \
  --request-key "refund-ord-1001" \
  --agent demo.assistant \
  --title "Refund order ord-1001" \
  --summary "Customer requested a full refund of $42.00." \
  --approver dev@localhost \
  --quorum any --ttl 24h

jnh approvals list

# Or enforce approval at the gateway before an MCP tool runs
jnh gateway policies set refunds \
  --mcp-tools 'issue_refund' --require-approval \
  --approvers dev@localhost --approval-quorum any --approval-ttl 24h
```

Approvers can decide from the Web Console or from emailed capability-token links (on local Docker Compose, enable Mailpit with `scripts/dev-up.sh --mail` to inspect emails at `http://localhost:8025`). See [Approvals](approvals.md).

## 4. Connect your agents

Once the control plane is running, connect your agents through whichever surface fits your stack:

- **MCP hosts (Claude Code, Cursor, Claude Desktop, and hosted agent runtimes):** Connect to `/mcp` on `jennah-proxy` (`http://localhost:8090/mcp` locally or `https://jennah.alphaus.cloud/mcp` on Jennah Cloud), or run `jnh mcp` as a local stdio server. See [MCP server](mcp.md).
- **Application code (SDKs and gRPC):** Use the [Python SDK](python.md), [TypeScript SDK](typescript.md), [Go SDK](go.md), or raw [gRPC](grpc.md) stubs (`localhost:8080` plaintext locally or `jennah-grpc.alphaus.cloud:443` over TLS on Jennah Cloud).
- **Reference agents (`memchat` and friends):** Walk through persistent cross-session conversation memory, automatic contradiction reconciliation, temporal history, and vocabulary-aligned extraction with `memchat` (Python, TypeScript, and Go), `memscout`, `memwatch`, `memsteward`, and the LangChain adapter in [Demo agents](demo-agents.md).

## Next steps

- Review the [API Reference](https://getjennah.alphaus.cloud/api/) for full endpoint and schema specifications.
- Configure production OIDC, SMTP, embeddings, formation models, and clustering in [Self-hosting](self-hosting.md).
- Set up policies, budgets, custom model prices, and remote VPC gateways in [Agent gateway](gateway.md).
- Configure roles, permissions, and resource selectors in [Access control](access-control.md).
- Dive deeper into [Forming memory](forming.md), [Retrieval channels](retrieval.md), [Temporal memory](temporal.md), [Application datastore](datastore.md), and [Approvals](approvals.md).
