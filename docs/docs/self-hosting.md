# Self-hosting Jennah (OSS)

Jennah is open source under the Apache 2.0 license ([`alphauslabs/jennah`](https://github.com/alphauslabs/jennah)). You can run the complete stack inside your own VPC or on a local machine: unified agent memory, application datastore, human approvals, scoped RBAC, the Next.js Web Console, and the Envoy v3 `ext_authz` governance gateway for [`agentgateway`](https://github.com/agentgateway/agentgateway).

## Supported storage backends

All seven control-plane and data-plane stores implement shared interfaces verified by one conformance suite:

| Backend | `storage.driver` | Notes |
|---|---|---|
| **PostgreSQL 16+** | `"postgres"` | Default OSS backend; requires `pgvector`. Uses `tsvector` for lexical search and SQL CTEs under `REPEATABLE READ` snapshots for graph traversal. |
| **YugabyteDB (v2025.2+)** | `"postgres"` | Distributed PostgreSQL-compatible SQL via YSQL with `pgvector`. Create the database with `colocation = true` so control-plane tables share a Raft tablet. |
| **Google Cloud Spanner** | `"spanner"` | First-class distributed SQL option with native row TTL and physical time-travel reads. |

## Local Docker Compose quickstart

The stack in `deploy/postgres/docker-compose.yml` starts PostgreSQL 16 (`pgvector`), runs `jennah migrate` and `jennah keygen`, and launches `jennah` (`:8080` gRPC, `:8085` `ext_authz`), `jennah-proxy` (`:8090` HTTP/JSON and `/mcp`), `agentgateway` (`:3000`), a bundled local OIDC identity provider (Dex on `:5556`), and the Next.js Web Console (`http://localhost:3001`):

Prerequisites: Docker Engine or Docker Desktop with the Compose v2 plugin (on macOS: Docker Desktop, OrbStack, or `colima` with the `docker` and `docker-compose` formulae, with the Compose plugin registered in `~/.docker/config.json` as `brew info docker-compose` describes), `curl`, and Go 1.27+ to build the `jnh` CLI from the repository (`make`, then `./bin/jnh`).

```sh
git clone https://github.com/alphauslabs/jennah.git
cd jennah
make dev-up
```

All local Compose ports bind to `127.0.0.1` only, and PostgreSQL data persists across `make dev-down` / `make dev-up` via the `postgres_data` volume (run `make dev-clean` to wipe volumes). If you override `JENNAH_PROXY_PORT`, `JENNAH_CONSOLE_PORT`, or `DEX_PORT`, update the matching URLs in `deploy/postgres/config.example.yaml` and `deploy/postgres/dex.example.yaml` as well.

Open `http://localhost:3001` and click **Continue with Local SSO (Dex)** using the static development credentials (`dev@localhost` / `dev`), or sign in from the CLI (install `jnh` via [CLI scripting and automation](cli.md) or run `make` to build `./bin/jnh`):

```sh
jnh login --endpoint http://localhost:8090 --provider oidc
```

### Headless bootstrap (API-key-only mode)

`make dev-up` automatically prints a bootstrapped `JENNAH_API_KEY`. For CI pipelines, scripts, or minting an additional `jennah_sk_` API key without configuring an OAuth or OIDC provider, run `jennah bootstrap` and verify with `jnh` (substitute `./bin/jnh` for `jnh` if you built from source):

```sh
export JENNAH_ENDPOINT=http://127.0.0.1:8090
export JENNAH_API_KEY=$(
  docker compose -f deploy/postgres/docker-compose.yml \
    run --rm --no-deps jennah bootstrap \
    --config /etc/jennah/config.yaml --raw
)
jnh doctor --gateway http://127.0.0.1:3000 --require-auth
jnh whoami
```

Re-running `jennah bootstrap` with the same `--email` reuses the existing local account and enterprise and mints a fresh API key. Note that `jennah bootstrap` creates a `provider='local'` enterprise, which is separate from the `provider='oidc'` enterprise created when you sign in through Dex with the same email; to share the Web Console's enterprise from the CLI, sign in with `jnh login --provider oidc` or mint an API key under **Settings -> API keys**. When `auth:` is omitted from `config.yaml`, `jennah` still authenticates `jennah_sk_` API keys against the control-plane store while rejecting unauthenticated and JWT requests.

## Production authentication and signing keys

### Ed25519 JWT signing key

Interactive login (Web Console and `jnh login` via Google, GitHub, or generic OIDC) requires a PEM-encoded PKCS#8 **Ed25519** private key referenced by `auth.jwtSigningKey`. Generate one with either `jennah keygen` or OpenSSL:

```sh
jennah keygen --out jwt.pem --if-missing
# or:
openssl genpkey -algorithm ed25519 -out jwt.pem
```

Every `jennah` replica in a cluster must load the same key so any replica can verify access JWTs and OAuth state cookies minted by another.

### Generic OIDC (Okta, Entra ID, Keycloak, Cognito, Auth0)

Configure `auth.oidc` in `config.yaml`:

```yaml
auth:
  publicBaseURL: "https://jennah.internal.example.com"
  allowedAppOrigins:
    - "https://app.jennah.example.com"
  jwtSigningKey: "aws-sm://jennah/prod/jwt-signing-key"
  oidc:
    issuerURL: "https://idp.example.com/realms/main"
    # Optional: set internalBaseURL when back-channel calls use
    # a different container or VPC address than issuerURL.
    # internalBaseURL: "http://keycloak.svc:8080/realms/main"
    clientID: "jennah-web"
    clientSecret: "aws-sm://jennah/prod/oidc-client-secret"
    scopes: ["openid", "email", "profile"]
    trustEmailVerified: false
```

On the Web Console (`app/`), set `OIDC_ENABLED=true` (and optionally `OIDC_LABEL="Okta SSO"`) to display the SSO sign-in button on `/login`. Set `GOOGLE_ENABLED=false` and `GITHUB_ENABLED=false` to hide social sign-in buttons that are not configured on your deployment.

## Outbound approval email (SMTP and Mailpit)

Approvals work without an email provider (decisions can be made in the console), or you can deliver emailed capability-token links over standard SMTP (`mail.sender: "smtp"`) or Amazon SES (`mail.sender: "sesv2"`).

### Local testing with Mailpit

Start the optional Mailpit inbox (`http://localhost:8025`) and uncomment the Mailpit `mail:` block in `deploy/postgres/config.example.yaml`:

```sh
cd deploy/postgres
docker compose --profile mail up -d --build
```

### Production SMTP

Point `mail.smtp` at Amazon SES SMTP, a corporate relay, Resend, Postmark, Mailgun, or SendGrid:

```yaml
mail:
  sender: "smtp"
  from: "Jennah <notifications@mail.example.com>"
  replyTo: "support@example.com"
  consoleApprovalURL: "https://app.jennah.example.com/approvals/decide"
  smtp:
    host: "email-smtp.us-east-1.amazonaws.com"
    port: 587
    # starttls (587), tls (465), or none (local dev)
    tlsMode: "starttls"
    username: "env://JENNAH_SMTP_USERNAME"
    password: "env://JENNAH_SMTP_PASSWORD"
```

Always point `consoleApprovalURL` at the public `/approvals/decide` route (not `/approvals`, which requires a signed-in session).

## Embeddings and memory formation models

Self-hosted OSS deployments start with server-side embeddings and `memory:form` disabled by default (`memory:commit` for execution logs, knowledge graphs, and precomputed vectors works without any LLM or embedder). On PostgreSQL without an `embeddingProvider`, text queries (`memory query --text` and MCP `recall_memory`) automatically fall back to PostgreSQL `tsvector` lexical search unless the caller explicitly requests `RETRIEVAL_MODE_VECTOR_ONLY`.

### Server-side embeddings on PostgreSQL / YugabyteDB

To enable semantic vector recall, managed vector commits (`memory:commit` without precomputed vectors), and `memory:form` on PostgreSQL or YugabyteDB, configure `embeddingProvider` under `dataPlane.regions.<id>` (and optionally under `datastore.locations.<id>` for managed dataset vector columns). Ensure `embeddingDimensions` matches your model's output width before running `jennah migrate` (Jennah probes the model at startup and refuses to start on a dimension mismatch):

For local Docker Compose testing without an external API key, set `embeddingDimensions: 384`, `embeddingProvider: "openai_compatible"`, `embeddingBaseURL: "http://tei:80/v1"`, and `embeddingModel: "BAAI/bge-small-en-v1.5"` in `deploy/postgres/config.example.yaml` (run `make dev-clean` first if an existing database volume already has different dimensions), then start the bundled Hugging Face TEI CPU container via `scripts/dev-up.sh --embed`.

- **OpenAI-compatible (`"openai_compatible"`):** Works with Ollama, Hugging Face TEI, vLLM, SGLang, `agentgateway`, OpenAI, and compatible `/v1/embeddings` servers:

    ```yaml
    dataPlane:
      defaultRegion: "us-east-1"
      regions:
        us-east-1:
          database: "postgres"
          location: "US East (PostgreSQL)"
          # Must match model output width before `jennah migrate`
          embeddingDimensions: 1024
          embeddingProvider: "openai_compatible"
          # Ollama, TEI, agentgateway, or https://api.openai.com/v1
          embeddingBaseURL: "http://ollama:11434/v1"
          # Or "text-embedding-3-large" (embeddingDimensions: 3072)
          embeddingModel: "bge-m3"
          # Optional for keyless local or in-VPC endpoints
          embeddingAPIKey: "env://OPENAI_API_KEY"
          # Optional for Matryoshka models (text-embedding-3-*)
          # embeddingSendDimensions: true
    ```

- **Amazon Bedrock (`"bedrock"`):** Uses ambient AWS IAM credentials (IRSA, EKS Pod Identity, ECS task role, or EC2 instance profile) with Titan Text Embeddings V1/V2 or Cohere Embed v3/v4:

    ```yaml
          embeddingDimensions: 1024
          embeddingProvider: "bedrock"
          embeddingLocation: "us-east-1"
          # Or "cohere.embed-english-v3"
          embeddingModel: "amazon.titan-embed-text-v2:0"
    ```

Do not set `embeddingEndpoint` on PostgreSQL configs (`embeddingEndpoint` is for Spanner `ML.PREDICT` only; startup validation rejects it on PostgreSQL).

### Memory formation models

Once server-side embeddings are configured (`embeddingProvider` on PostgreSQL or `embeddingEndpoint` on Spanner), you can enable `memory:form` in two ways (if no embedder is configured, `memory:form` fails fast before invoking any LLM):

1. **Region-level platform default** in `dataPlane.regions.<id>`: applies automatically to every organization in that region without per-organization setup. Supported `generativeProvider` values are `"openai_compatible"`, `"bedrock"` (ambient AWS IAM role), `"anthropic"`, and `"vertex"` (the default when `generativeEndpoint` is set).

    ```yaml
    dataPlane:
      defaultRegion: "us-east-1"
      regions:
        us-east-1:
          database: "postgres"
          location: "US East (PostgreSQL)"
          embeddingDimensions: 3072
          generativeProvider: "openai_compatible"
          # Or Ollama, vLLM, SGLang, or https://api.openai.com/v1
          generativeBaseURL: "http://agentgateway:3000/v1"
          generativeModel: "gpt-4o-mini"
          # Optional for keyless local or in-VPC endpoints
          generativeAPIKey: "env://OPENAI_API_KEY"
    ```

    For Amazon Bedrock using the pod or instance IAM role:

    ```yaml
          generativeProvider: "bedrock"
          generativeLocation: "us-east-1"
          generativeModel: "global.anthropic.claude-sonnet-5-5"
    ```

    For the Claude API directly:

    ```yaml
          generativeProvider: "anthropic"
          generativeLocation: "us" # optional inference geography
          generativeModel: "claude-sonnet-5-5"
          generativeAPIKey: "env://ANTHROPIC_API_KEY"
    ```

2. **Per-organization BYO formation models** under `byoFormation`: let organization admins choose their own model via `jnh formation-model set` (see [Bring your own formation model](byo-model.md)):

    ```yaml
    byoFormation:
      bedrockAllowAmbientCredentials: true
      openAICompatible: true
    ```

## Secret references

Config fields that hold credentials (`storage.postgres.dsn`, `auth.jwtSigningKey`, OAuth/OIDC client secrets, `gateway.sharedSecret`, `dataPlane.regions.<id>.embeddingAPIKey`, `dataPlane.regions.<id>.generativeAPIKey`, and SMTP credentials) accept literal strings or secret references resolved at startup via `pkg/secrets`:

- `env://VAR_NAME`
- `file:///path/to/secret`
- `aws-sm://secret-id[#jsonKey]` (AWS Secrets Manager)
- `aws-ssm:///param/path` (AWS Systems Manager Parameter Store)
- `gcp-sm://projects/.../secrets/.../versions/latest` (Google Cloud Secret Manager)

## Multi-node clustering

Single-node deployments default to `cluster.backend: "none"`. For multi-node high availability:

- **AWS EC2 ASG / EKS (`hedge-cb`):** Uses `hedge-cb` + `spindle-cb` + AWS ClockBound 3.0 backed by PostgreSQL or Aurora DSQL. Build with `CGO_ENABLED=1` and `libclockbound` installed.
- **GCP / Cloud Spanner (`hedge`):** Uses `hedge/v3` backed by Spanner lock tables.

## LLM and MCP governance (`agentgateway`)

When `gateway.enabled: true` is set in `config.yaml`, Jennah serves both Envoy v3 `ext_authz` (`Authorization/Check`) and native OTLP/gRPC `TraceService` (`Export`) on `gateway.extAuthzAddr` (default `:8085`; set `gateway.otlpAddr` to bind OTLP on a separate port).

See [Agent gateway](gateway.md) for dynamic allow/deny policies, fail-closed token and USD budgets, [model prices](gateway.md#model-prices), [remote gateways in your own network](gateway.md#remote-gateways-in-your-own-network), and [MCP tools that need approval](gateway.md#mcp-tools-that-need-approval).

For control-plane error handling during transient database or extension evaluator outages, `gateway.failureMode` in `config.yaml` defaults to `"deny"` (fail-closed) and can optionally be set to `"allow"` while keeping `agentgateway.yaml` at `failureMode: deny`. See [Keep `failureMode: deny`](gateway.md#keep-failuremode-deny) for details and trade-offs.

## MCP OAuth 2.1

To let OAuth-capable MCP hosts (such as claude.ai and ChatGPT) connect to your
self-hosted `/mcp` endpoint without static API keys, pass `--console-base-url`
(and `--public-base-url`) to `jennah-proxy`:

```sh
jennah-proxy \
  -listen=:8090 \
  -grpc-endpoint=jennah:8080 \
  -public-base-url=https://api.example.com \
  -console-base-url=https://app.example.com
```

Run `jennah migrate` before enabling OAuth so the additive `OAuthClients`,
`OAuthAuthRequests`, `OAuthGrants`, and `OAuthTokens` tables exist (on
PostgreSQL and YugabyteDB: `oauth_clients`, `oauth_auth_requests`,
`oauth_grants`, and `oauth_tokens`). When `--console-base-url` is unset, all
`/.well-known/oauth-*` and `/oauth/*` endpoints return `404` and `/mcp` omits
`resource_metadata` from `401` challenges.

The local Compose stack in `deploy/postgres/docker-compose.yml` configures
`-console-base-url=http://localhost:${JENNAH_CONSOLE_PORT:-3001}` automatically.
See [MCP server](mcp.md#oauth-21-connectors-claudeai-chatgpt-and-oauth-hosts)
for connector setup details.

## Upgrading

### v0.9.0

`v0.9.0` adds a nullable rotation timestamp column to the sessions table (`RotatedAt` on Cloud Spanner, `rotated_at` on PostgreSQL and YugabyteDB) to support a 30-second refresh-token rotation grace period that prevents parallel Web Console requests from signing users out. Run `jennah migrate` before upgrading the server:

```sh
jennah migrate --config /etc/jennah/config.yaml
```

If the server starts before `jennah migrate` adds the column, sign-in and refresh continue to work without errors, using the previous behavior (a rotated refresh token is deleted immediately instead of staying valid for 30 seconds). Once `jennah migrate` adds the column, the server detects it automatically within 5 minutes without a restart.

### Gateway all-time usage rollup and reconciliation

`GatewayUsageDaily` (Cloud Spanner) and `gateway_usage_daily` (PostgreSQL) store persistent daily-bucketed gateway usage totals with no row deletion policy or TTL, backing `jnh gateway usage --all` and the Web Console `All` window. Run `jennah migrate` before rolling out the updated server so the table exists additively while older nodes keep running.

After old nodes finish draining, backfill retained UTC days (including the cutover day) and check for drift using `jennah gateway reconcile-usage`:

```sh
# Preview per-day diffs across all enterprises without writing
jennah gateway reconcile-usage --config /etc/jennah/config.yaml \
  --since 2026-09-25 --until 2026-12-24 --dry-run

# Apply the idempotent per-day rebuild
jennah gateway reconcile-usage --config /etc/jennah/config.yaml \
  --since 2026-09-25 --until 2026-12-24
```

Pass `--enterprise <id>` to restrict reconciliation to one enterprise.

- Always run `--dry-run` first. Traffic recorded while `auditStoragePaused` was active updates `GatewayUsageDaily` via `RecordBudgetUsage` without inserting `GatewayEvents` rows, so reconciling a day that hit monthly event limits overwrites those paused-period totals with only the stored events.
- Raw `GatewayEvents` rows that already expired past `eventRetentionDays` before backfill cannot be reconstructed from `GatewayEvents`. Days outside `[--since, --until]` are never modified.
