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

- **Dynamic policies:** Manage priority-ordered allow/deny rules per enterprise in the Web Console (`/` **Agent gateway**) or via `jnh gateway policies set`. Static YAML rules with `operatorEnforced: true` always run first as read-only guardrails.
- **Fail-closed budgets:** Configure UTC daily or monthly token and USD spend caps (enterprise-wide or per API key) via Console `/` or `jnh gateway budgets set`. Exhausted caps return HTTP `429` (`budget_exceeded`). USD spend is an estimate from [model prices](#model-prices), so set your own for discounts and regional rates.
- **Models with no price:** The built-in table prices specific Claude, OpenAI, Gemini, and Amazon Nova models, and not models released after it. When a USD cap covers the caller, a model with no price is refused with HTTP `403` (`model_unpriced`), because the cap could not limit it. [Add its price](#model-prices), or set `gateway.unpricedModels: "allow"` to let it through at $0. Callers with no USD cap are not affected, and token caps count every model. Traffic for these models shows as `unpriced`.
- **Telemetry and cost attribution:** `agentgateway` exports OTLP/gRPC spans straight to `jennah:8085` (zero extra collector containers required; place an OpenTelemetry Collector in front if you also want to fan out to Jaeger or Datadog). Jennah computes deterministic micro-USD spend from its [model prices](#model-prices), optionally writes scrubbed traces into an enterprise `captureDataset`, and optionally batches gzipped JSONL audit files to S3 via `gateway.auditS3`.

- **Approvals:** A policy with `requireApproval` holds the requests it matches until a person approves. For MCP tool calls, the gateway asks the policy's approvers itself, and each approval lets one identical call through. See [Gateway-enforced approvals](approvals.md#gateway-enforced-approvals).

### Model prices

USD budgets and recorded spend take a model's price from the first of these that has one:

1. The enterprise's own prices, which its admins manage.
2. `gateway.modelPricing` in `config.yaml`, for every enterprise on the server.
3. The built-in table of public list prices.

Admins can set prices in the Web Console (**Agent gateway**, then **Model prices**) or with the CLI, signed in with `jnh login` (API keys cannot change prices). Rates are in USD per 1M tokens:

```bash
jnh gateway prices set gpt-6.2-sol --input-usd 1.80 --output-usd 14.40 --cached-input-usd 0.18
jnh gateway prices set 'our-vllm-*' --input-usd 0 --output-usd 0
jnh gateway prices check gpt-6.2-sol # the price a model gets, and where it comes from
jnh gateway prices history
```

- **Names:** In a pattern, `*` matches any characters. An exact name also covers that model's dated versions, so `gpt-5.5` covers `gpt-5.5-2026-04-23`. An exact name wins over a pattern. If several patterns match, the enterprise's most specific one is used, and in `config.yaml` the first one listed.
- **Cached input:** Charged at the input rate unless you set its rate.
- **Long prompts:** For a model that costs more above a number of input tokens, add `--long-above`, `--long-input-usd`, and `--long-output-usd`, or `longContext` in `config.yaml`.
- **Timing:** A change reaches every Jennah node within `gateway.policyCacheTTL` (5 seconds by default). It applies to usage recorded from then on, and earlier spend is not recalculated.
- **Limit:** An enterprise can have up to 500 prices.

Run `jennah migrate` before you start a version that adds enterprise prices. Without their tables, requests under a USD budget are refused with HTTP `503`, and model usage is not recorded.

### Remote gateways in your own network

You can run `agentgateway` in one network and Jennah in another, for example `agentgateway` in your AWS VPC and Jennah in a central account. The gateway asks Jennah about each request and reports usage afterwards. Requests to your model providers go straight from the gateway, and prompts and replies stay in its network.

Each remote gateway signs in with its own **gateway token** (`jennah_gw_...`). A token works for one enterprise only and does not expire. Create one per gateway, so that you can tell their traffic apart and revoke one on its own.

#### 1. Expose Jennah to the gateway

Run `jennah migrate` after upgrading to create the gateway token table, then set:

```yaml
gateway:
  enabled: true
  extAuthzAddr: ":8085"
  requireAuth: true # refuse gateways without a token
  publicControlPlaneURL: "https://jennah-gw.example.com"
```

`publicControlPlaneURL` is the address gateways connect to. The console fills it into the config it gives you, and Jennah does not start if you set it without `requireAuth` or `sharedSecret`. Put a load balancer that terminates TLS and supports gRPC over HTTP/2 in front of `:8085`.

With `requireAuth`, a gateway running next to Jennah must sign in too. Give it a gateway token, or set `gateway.sharedSecret` and send that. The shared secret is accepted for every enterprise, so do not give it to a remote gateway.

#### 2. Create a token

In the Web Console, open **Agent gateway**, then **Remote gateways**. Or use the CLI, signed in with `jnh login` (API keys cannot create or revoke gateway tokens):

```bash
jnh gateway tokens create aws-prod
jnh gateway tokens list
jnh gateway events --gateway <token-id>
jnh gateway tokens revoke <token-id>
```

The token is shown once. A revoked token stops working within about 15 seconds on every Jennah node. On Jennah Cloud, creating tokens, policies, budgets, and model prices needs a Pro, Scale, Team, or Enterprise plan.

#### 3. Run agentgateway

This is the config the console gives you, for `agentgateway` v1.8.1 and OpenAI chat completions. Set `JENNAH_GATEWAY_TOKEN` and `OPENAI_API_KEY` in its environment. It does not start if either is missing.

```yaml title="agentgateway.yaml"
frontendPolicies:
  http:
    # Longest request the gateway can check. A longer one is refused.
    maxBufferSize: 4194304
  tracing:
    host: jennah-gw.example.com:443
    policies:
      backendTLS: {}
      requestHeaderModifier:
        set:
          x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
    protocol: grpc
    randomSampling: true
    attributes:
      x-jennah-org-id: "extauthz.org_id"
      x-jennah-actor-id: "extauthz.actor_id"
      x-jennah-auth-type: "extauthz.auth_type"
      x-jennah-key-id: "extauthz.key_id"
      x-jennah-role: "extauthz.role"
      x-jennah-policy-id: "extauthz.policy_id"
      x-jennah-model: "extauthz.model"
      x-jennah-mcp-tool: "extauthz.mcp_tool"
      x-jennah-capture-dataset: "extauthz.capture_dataset"
      x-jennah-capture-bodies: "extauthz.capture_bodies"

binds:
- port: 3000
  listeners:
  - routes:
    - name: llm
      matches:
      - path:
          pathPrefix: /v1/
      policies:
        # Give every route you add this same extAuthz block.
        extAuthz:
          host: jennah-gw.example.com:443
          policies:
            backendTLS: {}
            requestHeaderModifier:
              set:
                x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
          protocol:
            grpc:
              context:
                jennah.request_source: metadata
              metadata:
                # Do not wrap this in default(...): it would hide a body the
                # gateway could not read, and the request would go unchecked.
                jennah.request: |
                  size(request.body) == 0 ? {"body": "empty"} :
                  type(json(request.body)) != map ? {"body": "other"} : {
                    "body": "object",
                    "model": has(json(request.body).model) ? json(request.body).model : "",
                    "jsonrpc": has(json(request.body).jsonrpc) ? json(request.body).jsonrpc : "",
                    "method": has(json(request.body).method) ? json(request.body).method : "",
                    "tool": has(json(request.body).params) && has(json(request.body).params.name) ? json(request.body).params.name : ""
                  }
          failureMode: deny
        backendAuth:
          key: "$OPENAI_API_KEY"
      backends:
      - ai:
          name: openai
          provider:
            openAI: {}
```

Your applications then call the gateway with a Jennah API key, as they would call OpenAI.

A route without the `extAuthz` block is not checked at all, so give every route you add the same block. For Gemini, add this route to `routes`. Jennah reads the model from the path:

```yaml title="Gemini route"
    - name: gemini
      matches:
      - path:
          pathPrefix: /v1beta/
      policies:
        # Add the extAuthz block from the llm route here.
        ai:
          routes:
            ":generateContent": generateContent
            ":streamGenerateContent": generateContent
            ":countTokens": geminiCountTokens
        backendAuth:
          key: "$GEMINI_API_KEY"
      backends:
      - ai:
          name: gemini
          provider:
            gemini: {}
```

#### What Jennah receives

| Sent to Jennah | Not sent |
| :--- | :--- |
| The model, MCP tool, and MCP method names from the request body | The rest of the request body, including prompts and tool arguments |
| The request's path, query string, and headers, including the caller's Jennah API key | Replies |
| Usage: token counts, status, timing, and the IDs of the caller and policy | Your provider keys, when the gateway holds them as above |

All request headers are sent, so do not put sensitive text in custom headers. Because the config does not report prompt or reply text, a policy that captures it into a dataset stores only the request's details for these gateways.

#### Keep `failureMode: deny`

With `deny`, requests stop when the gateway cannot reach Jennah or its token is revoked.

!!! danger "`failureMode: allow` turns all checks off when Jennah does not answer"
    With `allow`, the gateway sends those requests on with no policy, approval, or budget applied. It also passes the caller's Jennah API key to your model provider, because removing the key is part of Jennah's answer. Revoking a token does not stop a gateway set this way: stop the gateway itself.

#### Limits

- **Do not wrap `jennah.request` in `default(...)`.** If the gateway cannot read a body, Jennah must see that and refuse the request. `default(...)` hides the failure, and the request passes without its model being checked.
- **Large requests are refused.** `maxBufferSize` is the longest body the gateway can check, 4 MiB here. Longer bodies, JSON batches, and invalid JSON get HTTP `400`.
- **Repeated JSON keys:** if a body has two `model` keys, the gateway reports the last one. A model server that uses the first would run a model Jennah did not check. If yours does, forward the body on that route instead, as below.
- **Models Jennah cannot see:** tuned Gemini models (`/tunedModels/...`) and custom Vertex AI endpoints (`/endpoints/...`) do not name a model in the path. Unless the body names one, model rules do not match, and the default effect applies. Use a `paths` rule for them.
- **MCP routes whose tools need approval must forward the body.** The approver has to see the tool's arguments, which the config above does not send. Without them, a tool call that needs approval gets HTTP `400`. See [MCP tools that need approval](#mcp-tools-that-need-approval).

To forward the body on a route, replace the `protocol` section of its `extAuthz` block. Everything in the body then reaches Jennah:

```yaml title="Forward the body on one route"
          protocol:
            grpc: {}
          includeRequestBody:
            maxRequestBytes: 4194304
            allowPartialMessage: false
            packAsBytes: true
```

#### MCP tools that need approval

Add a route for each MCP server whose tools need approval. This one forwards the body, so the tool's arguments reach Jennah and are emailed to the approvers. Your `llm` route stays as it is, and its prompts stay in your network.

```yaml title="MCP route"
    - name: tools
      matches:
      - path:
          pathPrefix: /tools
      policies:
        # Do not turn on the extAuthz cache here. A cached answer would let one
        # approval cover several calls.
        extAuthz:
          host: jennah-gw.example.com:443
          policies:
            backendTLS: {}
            requestHeaderModifier:
              set:
                x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
          protocol:
            grpc: {}
          includeRequestBody:
            maxRequestBytes: 4194304
            allowPartialMessage: false
            packAsBytes: true
          failureMode: deny
      backends:
      - host: tools.internal:8000
```

`tools.internal:8000` stands for your MCP server, which here serves `/tools`. Do not use a path covered by `gateway.stripAuthExcludePaths` (`/mcp` in the example `config.yaml`): on those paths the gateway passes the caller's Jennah API key on to the server.
