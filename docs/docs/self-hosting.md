# Self-hosting Jennah (OSS)

Jennah is open source under the Apache 2.0 license ([`alphauslabs/jennah`](https://github.com/alphauslabs/jennah)). You can run the complete stack inside your own VPC or on a local machine: unified agent memory, application datastore, human approvals, scoped RBAC, the Next.js Web Console, and the Envoy v3 `ext_authz` governance gateway for [`agentgateway`](https://github.com/agentgateway/agentgateway).

## Supported storage backends

All six control-plane and data-plane stores implement shared interfaces verified by one conformance suite:

| Backend | `storage.driver` | Notes |
|---|---|---|
| **PostgreSQL 16+** | `"postgres"` | Default OSS backend; requires `pgvector`. Uses `tsvector` for lexical search and SQL CTEs under `REPEATABLE READ` snapshots for graph traversal. |
| **YugabyteDB (v2025.2+)** | `"postgres"` | Distributed PostgreSQL-compatible SQL via YSQL with `pgvector`. Create the database with `colocation = true` so control-plane tables share a Raft tablet. |
| **Google Cloud Spanner** | `"spanner"` | First-class distributed SQL option with native row TTL and physical time-travel reads. |

## Local Docker Compose quickstart

The stack in `deploy/postgres/docker-compose.yml` starts PostgreSQL 16 (`pgvector`), runs `jennah migrate` and `jennah keygen`, and launches `jennah` (`:8080` gRPC, `:8085` `ext_authz`), `jennah-proxy` (`:8090` HTTP/JSON and `/mcp`), `agentgateway` (`:3000`), a bundled local OIDC identity provider (Dex on `:5556`), and the Next.js Web Console (`http://localhost:3001`):

```sh
git clone https://github.com/alphauslabs/jennah.git
cd jennah
make dev-up
```

All local Compose ports bind to `127.0.0.1` only, and PostgreSQL data persists across `make dev-down` / `make dev-up` via the `postgres_data` volume (run `make dev-clean` to wipe volumes). If you override `JENNAH_PROXY_PORT`, `JENNAH_CONSOLE_PORT`, or `DEX_PORT`, update the matching URLs in `deploy/postgres/config.example.yaml` and `deploy/postgres/dex.example.yaml` as well.

Open `http://localhost:3001` and click **Continue with Local SSO (Dex)** using the static development credentials (`dev@localhost` / `dev`), or sign in from the CLI:

```sh
jnh login --endpoint http://localhost:8090 --provider oidc
```

### Headless bootstrap (API-key-only mode)

For CI pipelines, scripts, or local testing without configuring an OAuth or OIDC provider, mint a local root user, enterprise, and `jennah_sk_` API key with `jennah bootstrap`:

```sh
export JENNAH_ENDPOINT=http://127.0.0.1:8090
export JENNAH_API_KEY=$(
  docker compose run --rm --no-deps jennah bootstrap \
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
    # Optional: set internalBaseURL if server-to-server discovery, token, and
    # JWKS calls use a different container or VPC address than issuerURL.
    # internalBaseURL: "http://keycloak.auth.svc:8080/realms/main"
    clientID: "jennah-web"
    clientSecret: "aws-sm://jennah/prod/oidc-client-secret"
    scopes: ["openid", "email", "profile"]
    trustEmailVerified: false
```

On the Web Console (`app/`), set `OIDC_ENABLED=true` (and optionally `OIDC_LABEL="Okta SSO"`) to display the SSO sign-in button on `/login`.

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
    tlsMode: "starttls" # starttls (587), tls (465), or none (local dev)
    username: "env://JENNAH_SMTP_USERNAME"
    password: "env://JENNAH_SMTP_PASSWORD"
```

Always point `consoleApprovalURL` at the public `/approvals/decide` route (not `/approvals`, which requires a signed-in session).

## Memory formation models

Self-hosted OSS deployments start with `memory:form` disabled by default (`memory:commit` and `memory:query` require no LLM).

!!! note "Current PostgreSQL embedding limitation"
    `memory:form` and text-only `memory:query` (`--text`, MCP `recall_memory`) require a server-side embedding provider. Today, server-side embeddings are wired only on Spanner deployments (via `embeddingEndpoint`). On PostgreSQL, `memory:commit` works for execution logs, knowledge graph nodes/edges, and chunks with caller-supplied vectors of width `embeddingDimensions`; server-side PostgreSQL embeddings (`embeddingProvider`) are next on the roadmap.

Where server-side embeddings are configured, you can enable `memory:form` in two ways:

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
          generativeBaseURL: "http://agentgateway:3000/v1" # or Ollama, vLLM, SGLang, OpenAI
          generativeModel: "gpt-4o-mini"
          generativeAPIKey: "env://OPENAI_API_KEY" # optional for keyless local/in-VPC endpoints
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

Config fields that hold credentials (`storage.postgres.dsn`, `auth.jwtSigningKey`, OAuth/OIDC client secrets, `gateway.sharedSecret`, `dataPlane.regions.<id>.generativeAPIKey`, and SMTP credentials) accept literal strings or secret references resolved at startup via `pkg/secrets`:

- `env://VAR_NAME`
- `file:///path/to/secret`
- `aws-sm://secret-id[#jsonKey]` (AWS Secrets Manager)
- `aws-ssm:///param/path` (AWS Systems Manager Parameter Store)
- `gcp-sm://projects/.../secrets/.../versions/latest` (Google Cloud Secret Manager)

## Multi-node clustering

Single-node deployments default to `cluster.backend: "none"`. For multi-node high availability:

- **AWS EC2 ASG / EKS (`hedge-cb`):** Uses `hedge-cb` + `spindle-cb` + AWS ClockBound 3.0 backed by PostgreSQL or Aurora DSQL. Build with `CGO_ENABLED=1` and `libclockbound` installed.
- **GCP / Cloud Spanner (`hedge`):** Uses `hedge/v3` backed by Spanner lock tables.
