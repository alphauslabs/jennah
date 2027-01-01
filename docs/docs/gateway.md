# Agent gateway

Jennah governs LLM and MCP traffic at the network edge by pairing [`agentgateway`](https://github.com/agentgateway/agentgateway) with Jennah's Envoy v3 `ext_authz` control plane and native OTLP/gRPC telemetry receiver. Your agents send model and MCP requests to `agentgateway` with their Jennah API key; the gateway asks Jennah before forwarding each call, applies your policies, approvals, and budgets, forwards allowed requests directly to your model providers or MCP servers, and reports usage back to Jennah.

!!! info "Self-hosted OSS and Jennah Cloud"
    The Agent gateway is included in open-source Jennah (Apache 2.0) with no commercial plan gating. To run `agentgateway` in your own VPC against **Jennah Cloud**, see [Agent gateway in Jennah Cloud](https://getjennah.alphaus.cloud/docs/agent-gateway-cloud/) (included in the Trial, Pro, Scale, Team, and Enterprise plans).

## How it works

When `gateway.enabled: true` is set in `config.yaml`, Jennah serves both Envoy v3 `ext_authz` (`Authorization/Check`) and native OTLP/gRPC `TraceService` (`Export`) on `gateway.extAuthzAddr` (default `:8085`; set `gateway.otlpAddr` to bind OTLP on a separate port).

- **Dynamic policies:** Manage priority-ordered allow/deny rules per enterprise in the Web Console (**Agent gateway**) or via `jnh gateway policies set`. Rules match roles, API keys, model globs, MCP tools, and paths. Static YAML rules with `operatorEnforced: true` always run first as read-only guardrails.
- **Fail-closed budgets:** Configure UTC daily or monthly token and USD spend caps (enterprise-wide or per API key) in the Web Console or via `jnh gateway budgets set`. Budgets are enforced fail-closed against recorded OTLP usage, and exhausted caps return HTTP `429` (`budget_exceeded`). USD spend is an estimate from [model prices](#model-prices), so set your own for discounts and regional rates. See [Budget enforcement semantics and limits](#budget-enforcement-semantics-and-limits) for overshoot windows and telemetry dependencies.
- **Models with no price:** The built-in table prices specific Claude, OpenAI, Gemini, and Amazon Nova models, and not models released after it. When a USD cap covers the caller, a model with no price is refused with HTTP `403` (`model_unpriced`), because the cap could not limit it. [Add its price](#model-prices), or set `gateway.unpricedModels: "allow"` to let it through at $0. Callers with no USD cap are not affected, and token caps count every model. Traffic for these models shows as `unpriced`.
- **Telemetry and cost attribution:** `agentgateway` exports OTLP/gRPC spans straight to `jennah:8085` (zero extra collector containers required; place an OpenTelemetry Collector in front if you also want to fan out to Jaeger or Datadog). Jennah computes deterministic micro-USD spend from its [model prices](#model-prices), optionally writes traces as received into an enterprise `captureDataset` (Jennah stores them as received and does not mask or redact content), and optionally batches gzipped JSONL audit files to S3 via `gateway.auditS3`.
- **Approvals:** A policy with `requireApproval` holds the requests it matches until a person approves. For MCP tool calls, the gateway asks the policy's approvers itself, and each approval lets one identical call through. See [Gateway-enforced approvals](approvals.md#gateway-enforced-approvals).

### Budget enforcement semantics and limits

Jennah enforces budgets fail-closed as post-usage spend caps, not as pre-call reservations:

- **Post-usage accounting:** On each request, `ext_authz` compares the caller's recorded UTC daily and monthly usage against enabled budget caps. Usage is updated when `agentgateway` exports OTLP spans after upstream calls complete; Jennah does not perform admission-time database reservations or charge expired reservations, because VPC prompt-residency mode hides prompt bodies and `max_tokens`, synchronous hot-path writes add latency and contention, and charging expired reservations turns upstream errors or cancellations into self-inflicted lockouts.
- **High-water cross-node invalidation and strong reads:** While budgets are well below their caps, usage invalidations stay local to the ingesting node and cache misses can use Cloud Spanner bounded staleness. Once any enabled budget reaches `gateway.budgetHighWaterRatio` (default `0.8`, range `(0, 1]`), OTLP ingestion emits a per-enterprise debounced `"usage"` cluster broadcast (`gateway.budgetInvalidationDebounce`, default `300ms`, with a one-time immediate bypass when transitioning from below `100%` to `>= 100%`), and peers reload budget usage using strong reads rather than bounded staleness.
- **Overshoot windows:** Actual spend can still exceed a cap during concurrent in-flight requests, long-running streaming responses, and the short window between span completion and peer cache refresh.
- **Telemetry dependency and cache-write pricing:** Dropped OTLP spans or storage write failures (`PartialSuccess`) result in uncounted spend. Prompt cache writes are priced at the model's cache-write rate (defaulting to the standard 5-minute TTL rate when OTLP spans do not report TTL-specific counts; see [Model prices](#model-prices)).
- **Rolling OTLP telemetry-gap detection:** Jennah tracks per-enterprise and per-gateway-token node-local rolling counts of allowed LLM calls, newly ingested OTLP LLM spans (excluding duplicate retries), and persistence errors over `gateway.telemetryGapWindow` (default `5m`). When allowed LLM calls reach `gateway.telemetryGapMinCalls` (default `20`) with zero ingested spans or any persistence error, Jennah logs a rate-limited warning. Setting `gateway.telemetryGapAction: "deny"` (default `"warn"`) refuses subsequent LLM calls from that gateway token with HTTP `503` (`telemetry_unavailable`) while leaving non-LLM MCP calls unaffected.
- **What fails closed:** Store unavailability (`503` under the default `gateway.failureMode: "deny"`), models without a price under USD caps (`403 model_unpriced`), subsequent requests once recorded usage reaches or exceeds the cap (`429 budget_exceeded`), and LLM calls during prolonged OTLP silence when `gateway.telemetryGapAction: "deny"` is explicitly enabled.

!!! warning "Multi-node routing caveat for `gateway.telemetryGapAction: 'deny'`"
    Telemetry-gap counts are observed per node. In a multi-node control-plane fleet where a gateway's `ext_authz` checks and OTLP exports can land on different nodes behind a load balancer, keep `gateway.telemetryGapAction: "warn"` unless each gateway routes both `ext_authz` and OTLP traffic to the same node (or runs in a single-node deployment).

## Model prices

USD budgets and recorded spend take a model's price from the first of these that has one:

1. The enterprise's own prices, which its admins manage.
2. `gateway.modelPricing` in `config.yaml`, for every enterprise on the server.
3. The built-in table of public list prices.

Admins can set prices in the Web Console (**Agent gateway**, then **Model prices**) or with the CLI, signed in with `jnh login` (API keys cannot change prices). Rates are in USD per 1M tokens:

```bash
jnh gateway prices set gpt-6.2-sol \
  --input-usd 1.80 --output-usd 14.40 \
  --cached-input-usd 0.18
jnh gateway prices set claude-sonnet-4-6 \
  --input-usd 3.00 --output-usd 15.00 \
  --cached-input-usd 0.30 --cache-write-input-usd 3.75
jnh gateway prices set 'our-vllm-*' --input-usd 0 --output-usd 0
# See the price a model gets, and where it comes from
jnh gateway prices check gpt-6.2-sol
jnh gateway prices history
```

- **Names:** In a pattern, `*` matches any characters. An exact name also covers that model's dated versions, so `gpt-5.5` covers `gpt-5.5-2026-04-23`. An exact name wins over a pattern. If several patterns match, the enterprise's most specific one is used, and in `config.yaml` the first one listed.
- **Cached input:** Charged at the input rate unless you set its rate.
- **Cache writes:** Charged at the input rate unless you set `--cache-write-input-usd` (or `cacheWriteInputMicrosPer1M` in `config.yaml`). Built-in Anthropic and Bedrock Claude defaults use the standard 5-minute TTL write rate (1.25x input) because `agentgateway` v1.9.0 OTLP spans report combined cache-write tokens without splitting 5-minute vs. 1-hour TTL counts. If a workload uses 1-hour TTLs exclusively, override the rate with an enterprise price.
- **Long prompts:** For a model that costs more above a number of input tokens, add `--long-above`, `--long-input-usd`, and `--long-output-usd` (plus optional `--long-cached-input-usd` and `--long-cache-write-input-usd`), or `longContext` in `config.yaml`.
- **Timing:** A change reaches every Jennah node within `gateway.policyCacheTTL` (5 seconds by default). It applies to usage recorded from then on, and earlier spend is not recalculated.
- **Limit:** An enterprise can have up to 500 prices.

Run `jennah migrate` before you start a version that adds enterprise prices. Without their tables, requests under a USD budget are refused with HTTP `503`, and model usage is not recorded.

## Remote gateways in your own network

You can run `agentgateway` in one network and Jennah in another, for example `agentgateway` in your AWS VPC and Jennah in a central account. The gateway asks Jennah about each request and reports usage afterwards. Requests to your model providers go straight from the gateway, and prompts and replies stay in its network.

Each remote gateway signs in with its own **gateway token** (`jennah_gw_...`). A token works for one enterprise only and does not expire. Create one per gateway, so that you can tell their traffic apart and revoke one on its own.

### 1. Expose Jennah to the gateway

Run `jennah migrate` after upgrading to create the gateway token table, then set:

```yaml
gateway:
  enabled: true
  extAuthzAddr: ":8085"
  requireAuth: true # refuse gateways without a token
  publicControlPlaneURL: "https://jennah-gw.example.com"
```

`publicControlPlaneURL` is the address gateways connect to. The console shows it on the **Remote gateways** tab, and Jennah does not start if you set it without `requireAuth` or `sharedSecret`. Put a load balancer that terminates TLS and supports gRPC over HTTP/2 in front of `:8085`.

With `requireAuth`, a gateway running next to Jennah must sign in too. Give it a gateway token, or set `gateway.sharedSecret` and send that. The shared secret is accepted for every enterprise, so do not give it to a remote gateway.

### 2. Create a token

In the Web Console, open **Agent gateway**, then **Remote gateways**. Or use the CLI, signed in with `jnh login` (API keys cannot create or revoke gateway tokens):

```bash
jnh gateway tokens create aws-prod
jnh gateway tokens create anthropic-otlp --kind otlp
jnh gateway tokens list
jnh gateway events --gateway <token-id>
jnh gateway tokens revoke <token-id>
```

The token is shown once. A revoked token stops working within about 15 seconds on every Jennah node.

Tokens carry a `kind`:

- `gateway` (default): for an inline `agentgateway` instance. Accepted by both `ext_authz` and OTLP ingestion.
- `otlp`: ingest-only for passive OTLP telemetry sinks (such as Claude Platform or Claude Code). Accepted by OTLP ingestion and rejected on `ext_authz` with gRPC `PermissionDenied`, and never overwrites `agentgateway` version metadata (`last_seen_version`).

On Jennah Cloud, the gateway depends on your plan:

- Creating tokens, policies, budgets, and model prices needs the Trial, Pro, Scale, Team, or Enterprise plan.
- Each plan allows separate active token counts:
  - Inline gateway tokens (`--kind gateway`): Trial 2, Pro 2, Scale 6, Team 20, and Enterprise 100.
  - OTLP telemetry sink tokens (`--kind otlp`): Trial 5, Pro 5, Scale 15, Team 50, and Enterprise 200.
  - Revoking a token frees its place. `jnh gateway tokens list` and the console show how many you use.
- If your plan stops including the gateway (your Trial ends, or a plan change removes it), your gateways keep working for 14 days. After that, Jennah refuses their requests with HTTP `403` (`plan_required`). Owners and admins are emailed when the 14 days start and 3 days before they end, and the console shows the date. Move to a plan that includes the gateway to restore it. Your gateways need no change.

A self-hosted Jennah server has no plans and no token limit, and never refuses a request with `plan_required`.

### 3. Run agentgateway

Choose a provider config below for `agentgateway` v1.9.0. Every config keeps prompts and replies in your network (sending Jennah only the model, tool, and MCP method names from each body), enforces `failureMode: deny`, and refuses to start if any `$VARIABLE` it references is unset. Replace `jennah-gw.example.com:443` with your control-plane address (shown on the **Remote gateways** tab in the console).

=== "Amazon Bedrock"

    Set `JENNAH_GATEWAY_TOKEN` and `AWS_REGION`, and give the gateway AWS credentials (an IAM task role on ECS, or `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, and `AWS_SESSION_TOKEN` locally). Mapping `/v1/chat/completions`, `/v1/responses`, `/v1/messages`, and `/v1/messages/count_tokens` lets one route serve OpenAI-compatible SDKs, LibreChat, Codex CLI, Anthropic SDKs, and Claude Code on Bedrock.

    ```yaml title="agentgateway.yaml"
    frontendPolicies:
      http:
        # Longest request the gateway can check. A longer one
        # is refused.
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
        clientSampling: true
        parentNotSampled: true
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
        - name: bedrock
          matches:
          - path:
              pathPrefix: /v1/
          policies:
            # Give every route you add this extAuthz block.
            extAuthz:
              host: jennah-gw.example.com:443
              policies:
                backendTLS: {}
                requestHeaderModifier:
                  set:
                    x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
                # Holding a call for approval takes a few seconds.
                # The default timeout is shorter, and a check that
                # times out is refused.
                http:
                  requestTimeout: 10s
              protocol:
                grpc:
                  context:
                    jennah.request_source: metadata
                  metadata:
                    # Do not wrap this in default(...): it would
                    # hide a body the gateway could not read, and
                    # the request would go unchecked.
                    jennah.request: |
                      size(request.body) == 0
                      ? {"body": "empty"}
                      : type(json(request.body)) != map
                      ? {"body": "other"}
                      : {
                        "body": "object",
                        "model": has(json(request.body).model)
                          ? json(request.body).model : "",
                        "jsonrpc": has(json(request.body).jsonrpc)
                          ? json(request.body).jsonrpc : "",
                        "method": has(json(request.body).method)
                          ? json(request.body).method : "",
                        "tool": has(json(request.body).params)
                          && has(json(request.body).params.name)
                          ? json(request.body).params.name : ""
                      }
              failureMode: deny
            ai:
              routes:
                "/v1/chat/completions": completions
                "/v1/responses": responses
                "/v1/messages": messages
                "/v1/messages/count_tokens": anthropicTokenCount
            backendAuth:
              aws: {}
          backends:
          - ai:
              name: bedrock
              provider:
                bedrock:
                  region: "$AWS_REGION"
    ```

    To try it locally with Docker:

    ```bash
    docker run --rm -p 3000:3000 \
      -e JENNAH_GATEWAY_TOKEN -e AWS_REGION \
      -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY \
      -e AWS_SESSION_TOKEN \
      -v "$PWD/agentgateway.yaml:/config.yaml:ro" \
      cr.agentgateway.dev/agentgateway:v1.9.0 -f /config.yaml
    ```

    **Bedrock IAM and first-time model prerequisites:**

    - **Least-privilege runtime role:** Grant the gateway's IAM role only `bedrock:InvokeModel`, `bedrock:InvokeModelWithResponseStream`, and `bedrock:CountTokens`. Do not add `aws-marketplace:Subscribe` to the runtime role.
    - **One-time AWS Marketplace subscription:** New third-party Bedrock models (such as Anthropic Claude) require a one-time Marketplace agreement per AWS account and model. Subscribe once using an admin principal with `aws-marketplace:ViewSubscriptions` and `aws-marketplace:Subscribe`:

        ```bash
        OFFER_TOKEN=$(aws bedrock list-foundation-model-agreement-offers \
          --region "$AWS_REGION" \
          --model-id anthropic.claude-opus-5-6 \
          --query 'offers[0].offerToken' --output text)
        aws bedrock create-foundation-model-agreement \
          --region "$AWS_REGION" \
          --model-id anthropic.claude-opus-5-6 \
          --offer-token "$OFFER_TOKEN"
        aws bedrock get-foundation-model-availability \
          --region "$AWS_REGION" \
          --model-id anthropic.claude-opus-5-6
        ```

        Wait until `agreementAvailability.status` is `AVAILABLE`. If the gateway's runtime role hits the `403` Marketplace error before you subscribe, Bedrock enforces a ~5-minute cooldown during which even an admin call right after can still fail until it clears.
    - **Data retention for Covered Models:** Bedrock Covered Models (such as Claude Opus 5.6) return `ValidationException` unless account-level `aws_review` data retention (or AWS-approved ZDR) is enabled in that Region:

        ```bash
        aws bedrock put-account-data-retention \
          --mode aws_review --region "$AWS_REGION"
        ```

=== "GCP Vertex AI"

    Set `JENNAH_GATEWAY_TOKEN`, `GOOGLE_CLOUD_PROJECT`, and `GOOGLE_CLOUD_LOCATION` (use `global` for global-only Gemini models), and provide Google Cloud Application Default Credentials (an attached service account with `roles/aiplatform.user` on Cloud Run or GKE, or `gcloud auth application-default login` locally). Matching both `/v1/` and `/v1beta/` lets one route serve OpenAI, Anthropic, and Gemini-wire clients (including Google Antigravity `agy` and Google GenAI SDKs).

    ```yaml title="agentgateway.yaml"
    frontendPolicies:
      http:
        # Longest request the gateway can check. A longer one
        # is refused.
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
        clientSampling: true
        parentNotSampled: true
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
        - name: vertex
          matches:
          - path:
              pathPrefix: /v1/
          - path:
              pathPrefix: /v1beta/
          policies:
            # Give every route you add this extAuthz block.
            extAuthz:
              host: jennah-gw.example.com:443
              policies:
                backendTLS: {}
                requestHeaderModifier:
                  set:
                    x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
                # Holding a call for approval takes a few seconds.
                # The default timeout is shorter, and a check that
                # times out is refused.
                http:
                  requestTimeout: 10s
              protocol:
                grpc:
                  context:
                    jennah.request_source: metadata
                  metadata:
                    # Do not wrap this in default(...): it would
                    # hide a body the gateway could not read, and
                    # the request would go unchecked.
                    jennah.request: |
                      size(request.body) == 0
                      ? {"body": "empty"}
                      : type(json(request.body)) != map
                      ? {"body": "other"}
                      : {
                        "body": "object",
                        "model": has(json(request.body).model)
                          ? json(request.body).model : "",
                        "jsonrpc": has(json(request.body).jsonrpc)
                          ? json(request.body).jsonrpc : "",
                        "method": has(json(request.body).method)
                          ? json(request.body).method : "",
                        "tool": has(json(request.body).params)
                          && has(json(request.body).params.name)
                          ? json(request.body).params.name : ""
                      }
              failureMode: deny
            ai:
              routes:
                "/v1/chat/completions": completions
                "/v1/responses": responses
                "/v1/messages": messages
                "/v1/messages/count_tokens": anthropicTokenCount
                ":generateContent": generateContent
                ":streamGenerateContent": generateContent
                ":countTokens": geminiCountTokens
            backendAuth:
              gcp:
                type: accessToken
          backends:
          - ai:
              name: vertex
              provider:
                vertex:
                  projectId: "$GOOGLE_CLOUD_PROJECT"
                  region: "$GOOGLE_CLOUD_LOCATION"
    ```

    To try it locally with Docker (mounting your local ADC credentials):

    ```bash
    ADC_FILE="$HOME/.config/gcloud/application_default_credentials.json"
    docker run --rm -p 3000:3000 \
      -e JENNAH_GATEWAY_TOKEN \
      -e GOOGLE_CLOUD_PROJECT -e GOOGLE_CLOUD_LOCATION \
      -e GOOGLE_APPLICATION_CREDENTIALS=/adc.json \
      -v "$ADC_FILE:/adc.json:ro" \
      -v "$PWD/agentgateway.yaml:/config.yaml:ro" \
      cr.agentgateway.dev/agentgateway:v1.9.0 -f /config.yaml
    ```

=== "Azure OpenAI / AI Foundry"

    Set `JENNAH_GATEWAY_TOKEN` and grant the gateway's managed identity (or service principal) access to your Azure OpenAI or Azure AI Foundry resource (`Cognitive Services User` for Foundry project endpoints, and `Cognitive Services OpenAI User` for OpenAI endpoints). On Azure Container Apps, the Terraform module sets `AZURE_CLIENT_ID` automatically so `backendAuth.azure.implicit: {}` uses its user-assigned managed identity. Replace `your-resource-name` with your Azure resource name, and set `resourceType` to `foundry` for Azure AI Foundry or `openAI` for Azure OpenAI Service.

    ```yaml title="agentgateway.yaml"
    frontendPolicies:
      http:
        # Longest request the gateway can check. A longer one
        # is refused.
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
        clientSampling: true
        parentNotSampled: true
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
        - name: azure
          matches:
          - path:
              pathPrefix: /v1/
          policies:
            # Give every route you add this extAuthz block.
            extAuthz:
              host: jennah-gw.example.com:443
              policies:
                backendTLS: {}
                requestHeaderModifier:
                  set:
                    x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
                # Holding a call for approval takes a few seconds.
                # The default timeout is shorter, and a check that
                # times out is refused.
                http:
                  requestTimeout: 10s
              protocol:
                grpc:
                  context:
                    jennah.request_source: metadata
                  metadata:
                    # Do not wrap this in default(...): it would
                    # hide a body the gateway could not read, and
                    # the request would go unchecked.
                    jennah.request: |
                      size(request.body) == 0
                      ? {"body": "empty"}
                      : type(json(request.body)) != map
                      ? {"body": "other"}
                      : {
                        "body": "object",
                        "model": has(json(request.body).model)
                          ? json(request.body).model : "",
                        "jsonrpc": has(json(request.body).jsonrpc)
                          ? json(request.body).jsonrpc : "",
                        "method": has(json(request.body).method)
                          ? json(request.body).method : "",
                        "tool": has(json(request.body).params)
                          && has(json(request.body).params.name)
                          ? json(request.body).params.name : ""
                      }
              failureMode: deny
            ai:
              routes:
                "/v1/chat/completions": completions
                "/v1/responses": responses
                "/v1/messages": messages
                "/v1/messages/count_tokens": anthropicTokenCount
            backendAuth:
              azure:
                implicit: {}
          backends:
          - ai:
              name: azure
              provider:
                azure:
                  resourceName: "your-resource-name"
                  resourceType: foundry
    ```

    To try it locally with Docker using service principal environment credentials:

    ```bash
    docker run --rm -p 3000:3000 \
      -e JENNAH_GATEWAY_TOKEN \
      -e AZURE_TENANT_ID -e AZURE_CLIENT_ID -e AZURE_CLIENT_SECRET \
      -v "$PWD/agentgateway.yaml:/config.yaml:ro" \
      cr.agentgateway.dev/agentgateway:v1.9.0 -f /config.yaml
    ```

=== "Gemini API"

    Set `JENNAH_GATEWAY_TOKEN` and `GEMINI_API_KEY` in the gateway's environment. Jennah reads the model from the `/v1beta/models/<model>:<action>` path.

    ```yaml title="agentgateway.yaml"
    frontendPolicies:
      http:
        # Longest request the gateway can check. A longer one
        # is refused.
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
        clientSampling: true
        parentNotSampled: true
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
        - name: gemini
          matches:
          - path:
              pathPrefix: /v1beta/
          policies:
            # Give every route you add this extAuthz block.
            extAuthz:
              host: jennah-gw.example.com:443
              policies:
                backendTLS: {}
                requestHeaderModifier:
                  set:
                    x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
                # Holding a call for approval takes a few seconds.
                # The default timeout is shorter, and a check that
                # times out is refused.
                http:
                  requestTimeout: 10s
              protocol:
                grpc:
                  context:
                    jennah.request_source: metadata
                  metadata:
                    # Do not wrap this in default(...): it would
                    # hide a body the gateway could not read, and
                    # the request would go unchecked.
                    jennah.request: |
                      size(request.body) == 0
                      ? {"body": "empty"}
                      : type(json(request.body)) != map
                      ? {"body": "other"}
                      : {
                        "body": "object",
                        "model": has(json(request.body).model)
                          ? json(request.body).model : "",
                        "jsonrpc": has(json(request.body).jsonrpc)
                          ? json(request.body).jsonrpc : "",
                        "method": has(json(request.body).method)
                          ? json(request.body).method : "",
                        "tool": has(json(request.body).params)
                          && has(json(request.body).params.name)
                          ? json(request.body).params.name : ""
                      }
              failureMode: deny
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

    To try it locally with Docker:

    ```bash
    docker run --rm -p 3000:3000 \
      -e JENNAH_GATEWAY_TOKEN -e GEMINI_API_KEY \
      -v "$PWD/agentgateway.yaml:/config.yaml:ro" \
      cr.agentgateway.dev/agentgateway:v1.9.0 -f /config.yaml
    ```

=== "OpenAI"

    Set `JENNAH_GATEWAY_TOKEN` and `OPENAI_API_KEY` in the gateway's environment. `deploy/agentgateway/agentgateway.yaml` uses this route as the Terraform modules' default so all three modules run without extra cloud IAM permissions until you pass your own `config`.

    ```yaml title="agentgateway.yaml"
    frontendPolicies:
      http:
        # Longest request the gateway can check. A longer one
        # is refused.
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
        clientSampling: true
        parentNotSampled: true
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
            # Give every route you add this extAuthz block.
            extAuthz:
              host: jennah-gw.example.com:443
              policies:
                backendTLS: {}
                requestHeaderModifier:
                  set:
                    x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
                # Holding a call for approval takes a few seconds.
                # The default timeout is shorter, and a check that
                # times out is refused.
                http:
                  requestTimeout: 10s
              protocol:
                grpc:
                  context:
                    jennah.request_source: metadata
                  metadata:
                    # Do not wrap this in default(...): it would
                    # hide a body the gateway could not read, and
                    # the request would go unchecked.
                    jennah.request: |
                      size(request.body) == 0
                      ? {"body": "empty"}
                      : type(json(request.body)) != map
                      ? {"body": "other"}
                      : {
                        "body": "object",
                        "model": has(json(request.body).model)
                          ? json(request.body).model : "",
                        "jsonrpc": has(json(request.body).jsonrpc)
                          ? json(request.body).jsonrpc : "",
                        "method": has(json(request.body).method)
                          ? json(request.body).method : "",
                        "tool": has(json(request.body).params)
                          && has(json(request.body).params.name)
                          ? json(request.body).params.name : ""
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

    To try it locally with Docker:

    ```bash
    docker run --rm -p 3000:3000 \
      -e JENNAH_GATEWAY_TOKEN -e OPENAI_API_KEY \
      -v "$PWD/agentgateway.yaml:/config.yaml:ro" \
      cr.agentgateway.dev/agentgateway:v1.9.0 -f /config.yaml
    ```

=== "Anthropic"

    Set `JENNAH_GATEWAY_TOKEN` and `ANTHROPIC_API_KEY` in the gateway's environment for pay-as-you-go direct Anthropic API billing (`api.anthropic.com`). Matching `pathPrefix: /v1/messages` covers both `/v1/messages` and `/v1/messages/count_tokens`, and lets you place this route above an OpenAI `/v1/` route in the same gateway. `maxBufferSize` is set to 16 MiB (`16777216`) for coding agents such as Claude Code with large context windows.

    ```yaml title="agentgateway.yaml"
    frontendPolicies:
      http:
        # Longest request the gateway can check. A longer one
        # is refused.
        maxBufferSize: 16777216
      tracing:
        host: jennah-gw.example.com:443
        policies:
          backendTLS: {}
          requestHeaderModifier:
            set:
              x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
        protocol: grpc
        randomSampling: true
        clientSampling: true
        parentNotSampled: true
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
        - name: anthropic
          matches:
          - path:
              pathPrefix: /v1/messages
          policies:
            # Give every route you add this extAuthz block.
            extAuthz:
              host: jennah-gw.example.com:443
              policies:
                backendTLS: {}
                requestHeaderModifier:
                  set:
                    x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
                # Holding a call for approval takes a few seconds.
                # The default timeout is shorter, and a check that
                # times out is refused.
                http:
                  requestTimeout: 10s
              protocol:
                grpc:
                  context:
                    jennah.request_source: metadata
                  metadata:
                    # Do not wrap this in default(...): it would
                    # hide a body the gateway could not read, and
                    # the request would go unchecked.
                    jennah.request: |
                      size(request.body) == 0
                      ? {"body": "empty"}
                      : type(json(request.body)) != map
                      ? {"body": "other"}
                      : {
                        "body": "object",
                        "model": has(json(request.body).model)
                          ? json(request.body).model : "",
                        "jsonrpc": has(json(request.body).jsonrpc)
                          ? json(request.body).jsonrpc : "",
                        "method": has(json(request.body).method)
                          ? json(request.body).method : "",
                        "tool": has(json(request.body).params)
                          && has(json(request.body).params.name)
                          ? json(request.body).params.name : ""
                      }
              failureMode: deny
            ai:
              routes:
                "/v1/messages": messages
                "/v1/messages/count_tokens": anthropicTokenCount
            backendAuth:
              key: "$ANTHROPIC_API_KEY"
          backends:
          - ai:
              name: anthropic
              provider:
                anthropic: {}
    ```

    To try it locally with Docker:

    ```bash
    docker run --rm -p 3000:3000 \
      -e JENNAH_GATEWAY_TOKEN -e ANTHROPIC_API_KEY \
      -v "$PWD/agentgateway.yaml:/config.yaml:ro" \
      cr.agentgateway.dev/agentgateway:v1.9.0 -f /config.yaml
    ```

A route without the `extAuthz` block is not checked at all, so give every route you add the same block. You can combine multiple providers in one gateway by adding routes under distinct path prefixes and setting all referenced environment variables.

If you are running against the local Docker Compose stack (`deploy/postgres`) without `publicControlPlaneURL`, use `host: jennah:8085`, omit `backendTLS: {}`, and pass `--network postgres_default -p 3002:3000` to `docker run` so it can resolve `jennah` without conflicting with the stack's own gateway on port 3000.

### What Jennah receives

| Sent to Jennah | Not sent |
| :--- | :--- |
| The model, MCP tool, and MCP method names from the request body | The rest of the request body, including prompts and tool arguments |
| The request's path, query string, and headers, including the caller's Jennah API key | Replies |
| Usage: token counts, status, timing, and the IDs of the caller and policy | Your provider keys, when the gateway holds them as above |

All request headers are sent, so do not put sensitive text in custom headers. Because the config does not report prompt or reply text, a policy that captures it into a dataset stores only the request's details for these gateways.

### Keep `failureMode: deny`

With `deny`, requests stop when the gateway cannot reach Jennah or its token is revoked.

!!! danger "`failureMode: allow` turns all checks off when Jennah does not answer"
    With `allow`, the gateway sends those requests on with no policy, approval, or budget applied. It also passes the caller's Jennah API key to your model provider, because removing the key is part of Jennah's answer. Revoking a token does not stop a gateway set this way: stop the gateway itself.

#### Control-plane `gateway.failureMode` in Jennah's `config.yaml`

The data-plane `failureMode` in `agentgateway.yaml` (above) controls what `agentgateway` does when it cannot reach Jennah at all. Keep it at `failureMode: deny`.

For transient database or extension evaluator errors **after** `agentgateway` reaches Jennah, set `gateway.failureMode` in Jennah's `config.yaml`:

- **`"deny"` (default):** Fails closed. Storage errors during enterprise policy, budget, plan grace, or model price lookups return HTTP `503` (`gateway_store_unavailable`). Operational errors from an extension policy evaluator return HTTP `403`.
- **`"allow"`:** Logs a warning and lets evaluation continue when those lookups or extension evaluators error, tagging the allow audit event with `reason = "fail_open_store_unavailable"` or `reason = "fail_open_extension_error"`.

Even when `gateway.failureMode` is `"allow"`, Jennah keeps the following checks strictly enforced and fail-closed:

- Gateway authentication, caller authentication (`401`), and cross-enterprise isolation (`403`, `enterprise_mismatch`).
- Rate limits (`429`) and malformed-request rejections (`400`).
- Static YAML policies (including `operatorEnforced: true` guardrails and `gateway.defaultEffect`).
- Explicit denials returned by an extension policy evaluator without an error (`403`).
- Auth-header stripping (`gateway.stripAuthHeaders`), so Jennah API keys do not leak to model providers.
- `requireApproval` hold checks (`503` on approval store failures).

!!! warning "Database outage trade-off under `gateway.failureMode: 'allow'`"
    Once `gateway.configCacheTTL` or `gateway.policyCacheTTL` expires during a database outage, DB-stored enterprise policies, budgets, and DB-stored `requireApproval` rules cannot be loaded until the database recovers. Keep `"deny"` unless availability during a control-plane database outage outweighs that gap, and encode critical invariants as static `operatorEnforced: true` YAML rules.

### Limits

- **Keep `requestTimeout` in every `extAuthz` block.** When a tool call needs approval, Jennah creates the approval request before it answers, which takes a few seconds from another network. Without the setting, the gateway stops waiting sooner and refuses the call, so no approval is ever asked for.
- **Do not wrap `jennah.request` in `default(...)`.** If the gateway cannot read a body, Jennah must see that and refuse the request. `default(...)` hides the failure, and the request passes without its model being checked.
- **Large requests are refused.** `maxBufferSize` is the longest body the gateway can check, 4 MiB here. Longer bodies, JSON batches, and invalid JSON get HTTP `400`. For coding agents with large context windows, raise `maxBufferSize` (for example, to `16777216`, 16 MiB) alongside container memory.
- **Unsampled `traceparent` headers behind load balancers:** `agentgateway` v1.9.0 applies `randomSampling: true` only when no incoming W3C `traceparent` header is present. Upstream load balancers (such as Google Cloud's External Application Load Balancer) often inject `traceparent` with the unsampled `-00` flag, which silently drops OTLP spans and leaves usage uncounted unless `clientSampling: true` and `parentNotSampled: true` are set under `frontendPolicies.tracing`.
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

### Runtime tuning (`agentgateway` v1.9.0)

`agentgateway` v1.9.0 adds explicit controls for OTLP export batching, in-flight stream concurrency, and opt-in MCP list caching:

- **OTLP export batching (`frontendPolicies.tracing.export`):** Lower `batch.interval` (default `5s` for traces) and bound `queue` and `concurrency` so completed requests flush promptly to Jennah Cloud and stay within container memory limits. `deploy/agentgateway/agentgateway.yaml` and `deploy/postgres/agentgateway.example.yaml` use:

    ```yaml
    frontendPolicies:
      tracing:
        # ... host, protocol, policies, sampling, attributes ...
        export:
          batch:
            maxRecords: 128
            maxBytes: 1048576
            interval: 2s
          queue:
            maxRecords: 8192
            maxBytes: 33554432
          concurrency: 4
    ```

- **In-flight concurrency caps (`concurrencyLimit`):** Because `extAuthz` executes before `concurrencyLimit` in `agentgateway` v1.9.0, you can cap concurrent streaming requests globally, per authenticated actor, and per actor and model without risking cross-tenant collisions or spurious HTTP `500` errors on unauthorized calls (requests over the cap return HTTP `429`):

    ```yaml
    policies:
      extAuthz:
        # ...
      concurrencyLimit:
      - limit: 128
      - limit: 16
        key: 'extauthz.actor_id'
      - limit: 8
        key: 'extauthz.actor_id + "/" + llm.requestModel'
    ```

- **Opt-in MCP `listCache`:** On `mcp:` backend targets (not approval-gated routes), `listCache` can cache `tools/list` and `prompts/list` pages when an MCP server returns `private`, `ttlMs: 0`, or no `ttlMs`. Always scope `key` to a verified identity or role attribute (such as `extauthz.actor_id` or `extauthz.role`), never a client-controlled header:

    ```yaml
    backends:
    - mcp:
        targets:
        - name: internal-tools
          mcp:
            host: tools.internal
            port: 8000
            path: /mcp
          listCache:
            ttl: 60s
            key: 'extauthz.actor_id'
    ```

### Simplified `llm.models` configuration and `/v1/models` discovery

`agentgateway` v1.9.0 supports a model-centric `llm:` section that replaces manual per-provider `binds`, `matches`, and `ai.routes` blocks while serving `/v1/chat/completions`, `/v1/responses`, `/v1/messages`, and native Gemini `:streamGenerateContent?alt=sse` (used by `agy`). See [`deploy/agentgateway/agentgateway.llm-models.example.yaml`](https://github.com/alphauslabs/jennah/blob/main/deploy/agentgateway/agentgateway.llm-models.example.yaml) for a validated multi-provider template covering:

- **`params` fields:** `vertexProject` and `vertexRegion` for `vertex`; `awsRegion` for `bedrock`; and `azureResourceName`, `azureResourceType` (`foundry` or `openAI`), and `azureProjectName` (required for `foundry`) for `azure`.
- **Per-model credentials:** Configured under `auth:` (for example, `gcp.type: accessToken`, `aws: {}`, or `azure.implicit: {}`) instead of `backendAuth:`.
- **Fail-closed governance:** Attach `extAuthz` (with `failureMode: deny`) and `concurrencyLimit` under `llm.policies`.
- **`GET /v1/models` discovery:** `llm.models` exposes `/v1/models` with configured model metadata (pricing, reasoning efforts, and context windows). Under a `default-deny` Jennah policy, `GET /v1/models` returns HTTP `403` until you add an explicit allow-path policy permitting `/v1/models`. Once permitted, clients such as LibreChat can switch from `models.fetch: false` to `models.fetch: true`.

### MCP tools that need approval

Add a route for each MCP server whose tools need approval. This one forwards the body, so the tool's arguments reach Jennah and are emailed to the approvers. Your `llm` route stays as it is, and its prompts stay in your network.

```yaml title="MCP route"
    - name: tools
      matches:
      - path:
          pathPrefix: /tools
      policies:
        # Do not turn on the extAuthz cache here. A cached
        # answer would let one approval cover several calls.
        extAuthz:
          host: jennah-gw.example.com:443
          policies:
            backendTLS: {}
            requestHeaderModifier:
              set:
                x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"
            # Holding a call for approval takes a few seconds.
            # The default timeout is shorter and refuses calls.
            http:
              requestTimeout: 10s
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

In the traffic log (`jnh gateway events`, or **Agent gateway** in the console), each held call is a denial with its reason, such as `approval_pending`. When an approval lets a call through, Jennah adds an allowed row with the reason `approval_admitted <approval ID>`, next to the gateway's row for the call's result. Usage counts only the gateway's row. See [Gateway-enforced approvals](approvals.md#gateway-enforced-approvals).

### Run it in your cloud

Terraform for three managed platforms, each running two or more copies behind an address that only your network can reach, with the token and provider keys read from your cloud's secret manager:

- **AWS:** [`deploy/agentgateway/aws-ecs`](https://github.com/alphauslabs/jennah/tree/main/deploy/agentgateway/aws-ecs), ECS on Fargate behind an internal Application Load Balancer.
- **Google Cloud:** [`deploy/agentgateway/gcp-cloud-run`](https://github.com/alphauslabs/jennah/tree/main/deploy/agentgateway/gcp-cloud-run), Cloud Run with internal ingress.
- **Azure:** [`deploy/agentgateway/azure-container-apps`](https://github.com/alphauslabs/jennah/tree/main/deploy/agentgateway/azure-container-apps), Container Apps with an internal load balancer.

All three run `deploy/agentgateway/agentgateway.yaml` (the OpenAI route) by default so they need no extra cloud IAM permissions out of the box. Pass your own config for Bedrock, Vertex AI, Gemini, or MCP routes.

#### Internet-facing edge gateway for laptops and external chat apps

When developer laptops (for example, `agy` or Claude Code) or external chat apps (such as LibreChat) cannot reach a VPC-only internal gateway, deploy a dedicated **LLM-only** edge gateway with its own `jennah_gw_` token, separate from internal VPC MCP gateways.

On Google Cloud, run Cloud Run with `INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER` and `timeout: 3600s` behind a Global External Application Load Balancer (with a Google-managed TLS certificate) and Cloud Armor Standard:

- **Combine the edge gate header and rate limit in one Cloud Armor rule:** Match a shared bot-filter header (for example, `has(request.headers['x-gateway-edge']) && request.headers['x-gateway-edge'] == '...'`) together with `action = "throttle"` and `conform_action = "allow"`, backed by a default `deny(403)` rule. Cloud Armor's `throttle` allow action is terminal, so placing a wildcard throttle at a higher priority would bypass a lower-priority header check. Treat `X-Gateway-Edge` strictly as a scanner and DoS filter; caller identity, role policies, and USD budgets remain enforced cryptographically by each caller's `jennah_sk_` API key in `ext_authz`.
- **Omit `timeout_sec` on the Serverless NEG backend service:** Google Cloud rejects `timeout_sec` on a `google_compute_backend_service` backed by a Serverless NEG with HTTP `400`, and applies a 3600s timeout automatically. Keep `timeout = "3600s"` on the Cloud Run service instead.
- **Close direct bypasses:** On GCP, broad roles (`roles/owner` and `roles/editor`) grant direct Vertex AI access. Enforce gateway usage with a project-level IAM Deny policy on `aiplatform.googleapis.com/endpoints.predict` while exempting your gateway service accounts and verified non-human service accounts. For Google Antigravity (`agy`), also disable **Allow Antigravity** in Google Workspace admin where Workspace Starter Quota would otherwise bypass the gateway.

### Recipes and walkthroughs

- **Local MCP approval and daily USD budget (3 minutes):** [`examples/mcp-approval-budget`](https://github.com/alphauslabs/jennah/tree/main/examples/mcp-approval-budget)
- **VPC prompt-residency walkthrough (AWS and Google Cloud):** [`examples/vpc-prompt-residency`](https://github.com/alphauslabs/jennah/tree/main/examples/vpc-prompt-residency)

### Pointing agents at the gateway

Agents call the gateway instead of the model provider, with the caller's own Jennah API key where the provider key would go. Jennah checks the key, removes it, and the gateway adds the provider key it holds. Below, `https://agw.internal` stands for your gateway's address.

Mint a dedicated, gateway-only Jennah API key per user or app (omit `--agents`, `--datasets`, and `--subjects` so the key only reaches the gateway). A suggested label convention is `gw-<client>:<email>`, for example `gw-agy:alice@example.com`, `gw-claude:alice@example.com`, or `gw-librechat:<app-or-user>`:

```bash
jnh keys create --label "gw-agy:alice@example.com"
```

**OpenAI-compatible SDKs** work against the Bedrock, Vertex AI, or OpenAI `/v1/` routes (passing Bedrock model or inference profile IDs, Vertex model IDs, or OpenAI model IDs):

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url="https://agw.internal/v1",
    api_key=os.environ["JENNAH_API_KEY"],
)
```

Or set `OPENAI_BASE_URL=https://agw.internal/v1` and `OPENAI_API_KEY` to the Jennah API key.

**OpenAI Codex CLI (`/v1/responses`)** works against the Vertex AI, Amazon Bedrock, Azure OpenAI / AI Foundry, and OpenAI routes when `"/v1/responses": responses` is mapped in `ai.routes`:

```bash
export OPENAI_BASE_URL=https://agw.internal/v1
export OPENAI_API_KEY="$JENNAH_API_KEY"
codex --model gemini-helium
```

When routing through an edge WAF header gate, configure a custom provider in `~/.codex/config.toml` that attaches `X-Gateway-Edge` via `http_headers`.

**Anthropic SDKs and Claude Code (pay-as-you-go API mode)** work against any `/v1/messages` provider tab in [Run agentgateway](#3-run-agentgateway): **Anthropic** (direct `ANTHROPIC_API_KEY` on the gateway), **Amazon Bedrock**, **GCP Vertex AI**, or **Azure OpenAI / AI Foundry** (the cloud tabs require no `ANTHROPIC_API_KEY` on the gateway). For Claude Code sessions with large context windows, raise `maxBufferSize` to `16777216` (16 MiB) in `agentgateway.yaml`.

```bash
export ANTHROPIC_BASE_URL=https://agw.internal
# sent as Authorization: Bearer; switches Claude Code to API mode
export ANTHROPIC_AUTH_TOKEN="$JENNAH_API_KEY"
# Optional: include when routing through an edge WAF header gate
export ANTHROPIC_CUSTOM_HEADERS="X-Gateway-Edge: <EDGE_HEADER_SECRET>"
# Optional: override model IDs for Bedrock inference profiles, Vertex AI, or Azure Foundry
# export ANTHROPIC_MODEL="global.anthropic.claude-sonnet-4-5-20250929-v1:0"
# export ANTHROPIC_SMALL_FAST_MODEL="global.anthropic.claude-haiku-4-5-20251001-v1:0"
claude
```

With the Anthropic SDKs, pass `base_url="https://agw.internal"` (no trailing `/v1`) and the Jennah API key as `api_key`.

!!! info "Pay-as-you-go API vs. Claude Pro, Max, Team, or Enterprise seat subscriptions"
    Setting `ANTHROPIC_AUTH_TOKEN` puts Claude Code into pay-as-you-go API mode, where `agentgateway` supplies the upstream provider credential and Jennah enforces inline policies and USD budgets. Claude Pro, Max, Team, and Enterprise seat subscriptions authenticate with a `claude.ai` OAuth token in `Authorization`, which Jennah's `ext_authz` strips and rejects as an unknown Jennah credential. For seat-billed Claude Code deployments, keep the native subscription login and combine [Claude Code passive OTLP telemetry](#claude-code-client-side-otel-logs-metrics-and-traces) with inline `agentgateway` routes for your internal MCP servers.

**Google Antigravity (`agy` CLI 1.2.15+, App, and IDE extensions)** supports Enterprise Gateway mode against a `/v1beta/` Vertex AI or Gemini route using `wireProtocol: "genai"`. Add the following to `~/.gemini/config/config.json` (no `sudo` or MDM required; omit `customHeaders` when no edge WAF header is used):

```json title="~/.gemini/config/config.json"
{
  "gateway": {
    "enabled": true,
    "url": "https://agw.internal",
    "apiKey": "<YOUR_JENNAH_API_KEY>",
    "wireProtocol": "genai",
    "customHeaders": {
      "X-Gateway-Edge": "<EDGE_HEADER_SECRET>"
    }
  },
  "models": {
    "defaultModelId": "gemini-4-neon",
    "list": [
      { "modelId": "gemini-4-neon" },
      { "modelId": "gemini-helium" }
    ]
  }
}
```

For isolated CLI sessions, set the equivalent environment variables (`AGY_LLM_GATEWAY_URL`, `AGY_LLM_GATEWAY_API_KEY`, `AGY_LLM_GATEWAY_WIRE_PROTOCOL=genai`, `AGY_LLM_GATEWAY_HEADERS`, and `AGY_LLM_GATEWAY_MODELS`). For fleet MDM enforcement, push the same JSON (omitting `gateway.apiKey`) as root-owned read-only `admin_settings.json` to `/Library/Application Support/Antigravity/admin_settings.json` (macOS), `/etc/antigravity/admin_settings.json` (Linux), or `%ProgramData%\Antigravity\admin_settings.json` (Windows), and have each user supply their personal key via `AGY_LLM_GATEWAY_API_KEY`.

**LibreChat (`librechat.yaml`)** connects as a custom OpenAI-compatible endpoint. Set `models.fetch: false` on `binds`-based routes because `/v1/models` is not routed, and list approved model IDs explicitly (for `llm.models` gateways where an allow-path policy permits `GET /v1/models`, set `models.fetch: true`). Use `apiKey: "user_provided"` for per-user attribution, or `"${JENNAH_API_KEY}"` for a shared key (omit `headers` if no edge WAF header is configured). Tested with LibreChat `v0.8.9`:

```yaml title="librechat.yaml"
version: 1.3.19
cache: true

endpoints:
  custom:
    - name: "Jennah Vertex"
      apiKey: "user_provided" # Or "${JENNAH_API_KEY}" for a shared key
      baseURL: "https://agw.internal/v1"
      headers:
        X-Gateway-Edge: "${GATEWAY_EDGE_SECRET}"
      models:
        default:
          - "gemini-4-neon"
          - "gemini-helium"
        fetch: false
      titleConvo: true
      titleModel: "gemini-helium"
      modelDisplayLabel: "Vertex (Jennah)"
```

??? tip "Try LibreChat locally with Docker Compose"

    Save `librechat.yaml` above alongside this minimal two-container `docker-compose.yml` (LibreChat `v0.8.9` and MongoDB `8.0`, bound to `127.0.0.1:3080`):

    ```yaml title="docker-compose.yml"
    services:
      api:
        image: ghcr.io/librechat-ai/librechat:v0.8.9
        container_name: librechat-jennah-test
        restart: unless-stopped
        stop_grace_period: 30s
        ports:
          - "127.0.0.1:3080:3080"
        depends_on:
          - mongodb
        env_file:
          - .env
        environment:
          - HOST=0.0.0.0
          - PORT=3080
          - MONGO_URI=mongodb://mongodb:27017/LibreChat
          - LIBRECHAT_TEMP_CREDENTIALS_PATH=/app/data/.env.temp
        volumes:
          - ./librechat.yaml:/app/librechat.yaml:ro
          - librechat-data:/app/data
          - librechat-uploads:/app/uploads
          - librechat-images:/app/client/public/images
          - librechat-logs:/app/logs

      mongodb:
        image: mongo:8.0
        container_name: librechat-jennah-mongo
        restart: unless-stopped
        command: mongod --noauth
        volumes:
          - mongodb-data:/data/db

    volumes:
      librechat-data:
      librechat-uploads:
      librechat-images:
      librechat-logs:
      mongodb-data:
    ```

    Generate `.env` with fresh security keys and your gateway credentials (set `GATEWAY_EDGE_SECRET` only when routing through an edge WAF header gate):

    ```bash
    umask 077
    cat > .env <<EOF
    CREDS_KEY=$(openssl rand -hex 32)
    CREDS_IV=$(openssl rand -hex 16)
    JWT_SECRET=$(openssl rand -hex 32)
    JWT_REFRESH_SECRET=$(openssl rand -hex 32)
    DOMAIN_CLIENT=http://localhost:3080
    DOMAIN_SERVER=http://localhost:3080
    APP_TITLE=LibreChat (Jennah Gateway)
    ALLOW_REGISTRATION=true
    ALLOW_EMAIL_LOGIN=true
    ALLOW_UNVERIFIED_EMAIL_LOGIN=true
    SEARCH=false
    NO_INDEX=true
    ENDPOINTS=custom
    JENNAH_API_KEY=${JENNAH_API_KEY}
    GATEWAY_EDGE_SECRET=${GATEWAY_EDGE_SECRET:-}
    EOF
    chmod 600 .env
    ```

    Start the stack, open `http://localhost:3080`, click **Sign up** to create a local account (stored only in your local MongoDB container), select **Jennah Vertex**, and send a message. Tear down all containers and volumes when done:

    ```bash
    docker compose up -d
    # ... test in browser, verify with jnh gateway events --fresh ...
    docker compose down -v
    ```

**Vertex AI and Gemini SDKs** (the Vertex AI or Gemini route): set the base URL to the gateway and pass the Jennah API key as the API key or bearer token (`x-goog-api-key` or `Authorization: Bearer`).

```python
import os
from google import genai
from google.genai import types

client = genai.Client(
    api_key=os.environ["JENNAH_API_KEY"],
    http_options=types.HttpOptions(
        base_url="https://agw.internal",
        headers={
            "Authorization": f"Bearer {os.environ['JENNAH_API_KEY']}",
            # Optional: include when routing through an edge WAF header gate
            "X-Gateway-Edge": os.environ["GATEWAY_EDGE_SECRET"],
        },
    ),
)
```

**MCP clients:** connect to the gateway's MCP route, such as `https://agw.internal/tools`, and send the Jennah API key in an `Authorization: Bearer` header. A tool call that needs approval comes back as a tool result that says so and names the approval; repeat the same call after it is approved.

If the gateway cannot reach Jennah, it refuses every request (`failureMode: deny`), so agents see errors rather than unchecked calls.

## Managing the gateway from the CLI

`jnh gateway` manages policies, budgets, model prices, remote gateway tokens, and traffic telemetry. Managing policies, budgets, prices, and tokens requires an interactive login (`jnh login`) with the matching [gateway permissions](access-control.md#the-permission-catalog); read commands (`status`, `list`, `events`, and `usage`) also work with appropriately scoped API keys.

```bash
# Check deployment gateway status and defaults
jnh gateway status

# Set a deny policy for high-cost models
jnh gateway policies set block-opus --effect deny \
  --priority 10 --models '*opus*'
jnh gateway policies list

# Require human approval before calling an MCP tool
jnh gateway policies set refunds \
  --mcp-tools 'issue_refund' --require-approval \
  --approvers dana@acme.example \
  --approval-quorum any --approval-ttl 24h

# Enforce a fail-closed daily USD spend cap
jnh gateway budgets set prod-daily-usd --scope enterprise \
  --period daily --max-usd 50.00
jnh gateway budgets list

# Inspect attributed traffic and spend (add --fresh for strong read)
jnh gateway events --limit 20
jnh gateway usage --since 24h
jnh gateway usage --since 24h --fresh
jnh gateway usage --range mtd --by-user
jnh gateway usage --range last-3m
jnh gateway usage --month 2026-11 --by-user
jnh gateway usage --since 2026-06-01 --until 2026-06-16
jnh gateway status --fresh

# Inspect lifetime totals retained past eventRetentionDays
jnh gateway usage --all

# Inspect daily (30 UTC days) or monthly (12 UTC months) series
jnh gateway usage --daily
jnh gateway usage --monthly --model gpt-4o --key-id key_123
jnh gateway usage --monthly --user u-1
jnh gateway usage --daily --actor-id alice@example.com
```

In the Web Console (**Agent gateway** on `/`), the Overview toolbar uses a compact UTC range-picker popover offering `24h`, `MTD`, `Last month`, `Last 3 months` (current UTC month plus the 2 prior calendar months), `All`, and `Custom` (inclusive UTC start and end date inputs). Legacy `jennah_gateway_range` cookies migrate automatically (`30d` to `mtd`, `90d` to `last_3m`, and `7d` to `24h`). When a UTC-day-aligned range predates `eventRetentionDays`, `GetGatewayUsage` reads from the permanent daily rollup tables (`GatewayUsageDaily` and `GatewayActorUsageDaily`) so historical totals and `by_user` breakdowns stay complete past raw event TTL. **Gateway topology** keeps quick-range buttons for `24h`, `MTD`, and `Last month` and shows a retention notice for windows outside `eventRetentionDays`.

The **Users** tab provides full searchable, sortable, paginated per-user roll-ups (no 10-row cap) combining API keys and non-key actor identities server-side via `by_user`, a **By user** vs **By caller** toggle, a UTC month picker bounded by `earliest_month`, expandable caller sources, CSV export, and a per-user **Daily** / **Monthly** drill-down drawer. Below the KPI cards on Overview, **Usage over time** adds a user filter dropdown and clickable monthly bars that navigate straight to the **Users** tab for that UTC month.

On the CLI, `--month`, `--range` (`24h`, `mtd`, `last-month`, `last-3m`, or `all`), `--all`, `--daily`, and `--monthly` are mutually exclusive; `--since` and `--until` accept durations, bare UTC dates (`YYYY-MM-DD`, interpreted as UTC midnight), or RFC3339 timestamps; `--by-user` prints per-user roll-ups; and `--actor-id` / `--user` filter `--daily` or `--monthly` series (cannot be combined with `--model`). MCP `get_gateway_usage` also accepts `month` (`YYYY-MM`) and returns `byUser`, `moreUsers`, and `earliestMonth`.

For deployments upgrading from before `v0.26.0`, run `jennah gateway reconcile-usage --dry-run` followed by `jennah gateway reconcile-usage` to backfill retained pre-`v0.26.0` OTLP events into `GatewayActorUsageDaily`.

### Dashboard read caching and on-demand refresh

To keep Cloud Spanner read load predictable across open console tabs and CLI polls, `GetGatewayUsage`, `GetGatewayUsageSeries`, page-1 `ListGatewayEvents`, and `GetGatewayStatus` active token counts are cached per node in bounded in-process LRU caches (no cluster broadcasts are emitted for dashboard snapshots). Cache misses use bounded staleness when `controlPlane.cache.readMaxStaleness` is configured.

- **`gateway.dashboardUsageCacheTTL`** (default `"60s"`): TTL for `GetGatewayUsage` and `GetGatewayUsageSeries`. Set to `"0s"` to disable caching.
- **`gateway.dashboardEventsCacheTTL`** (default `"15s"`): TTL for page-1 `ListGatewayEvents`. Paginated reads with a non-empty `page_token` always skip the LRU cache. Set to `"0s"` to disable caching.
- **Active token counts on `GetGatewayStatus`** reuse `gateway.tokenCacheTTL` (default `"30s"`) and invalidate on token create, revoke, and peer `"token"` invalidation broadcasts.
- **Console refresh:** Auto-refresh is off by default (30 seconds when enabled, reading cached data). Clicking **Refresh** bypasses the cache (`bypass_cache = true`), performs a strong database read, and updates the cached snapshot. The header displays the snapshot `cachedAt` time and labels cached snapshots as `(cached)`.
- **CLI refresh:** Pass `--fresh` to `jnh gateway status`, `jnh gateway events`, or `jnh gateway usage` to bypass the cache and read strongly from the database.
- **Management CRUD RPCs:** `ListGatewayPolicies`, `ListGatewayBudgets`, `ListGatewayPrices`, `ResolveGatewayPrice`, and `ListGatewayTokens` always read strongly from the database.

## OpenTelemetry (OTLP) telemetry sink

In addition to inline `agentgateway` governance, Jennah can act directly as a standard OpenTelemetry sink over OTLP/gRPC (`TraceService`, `LogsService`, and `MetricsService` on `gateway.otlpAddr` or shared `gateway.extAuthzAddr`) and OTLP/HTTP (`POST /v1/traces`, `/v1/logs`, and `/v1/metrics` in `application/x-protobuf` or `application/json`, with bounded `gzip` decompression). Set `gateway.otlpHTTPAddr` (for example, `":4318"`) for a direct HTTP listener on `jennah`, or pass `-otlp-endpoint 127.0.0.1:8085` to `jennah-proxy` to expose OTLP/HTTP on the proxy listener.

Mint a dedicated ingest-only `jennah_gw_` token (`jnh gateway tokens create <name> --kind otlp` or select **OTLP telemetry sink** in the **Remote gateways** tab) for each OTLP sink so passive sink traffic stays least-privilege, easy to filter, and revocable independently. `otlp` tokens are rejected on `ext_authz` with gRPC `PermissionDenied` and do not record `agentgateway` version metadata. Authenticate using `Authorization: Bearer <token>` (or `x-jennah-gateway-secret`, which takes precedence when both are sent).

### Claude Code (client-side OTel logs, metrics, and traces)

```bash
export CLAUDE_CODE_ENABLE_TELEMETRY=1
export OTEL_LOGS_EXPORTER=otlp
export OTEL_METRICS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_ENDPOINT="https://jennah.example.com"
export OTEL_EXPORTER_OTLP_HEADERS=\
"Authorization=Bearer $JENNAH_GATEWAY_TOKEN"
```

- `claude_code.api_request`, `claude_code.api_error`, `claude_code.api_refusal`, `claude_code.tool_result`, and rejected `claude_code.tool_decision` events land in `GatewayEvents` and `GatewayUsageDaily` with `auth_type = "otlp_claude_code"`, deterministic `(trace_id, span_id)` deduplication, and server-side pricing (client-reported `cost_usd` is ignored).
- Accepted `claude_code.tool_decision`, `claude_code.user_prompt`, `claude_code.assistant_response`, `claude_code.api_request_body`, `claude_code.api_response_body`, and lifecycle events are excluded from `GatewayEvents` and `GatewayUsageDaily` and routed only to opt-in scrubbed Dataset capture and optional S3 export.
- `claude_code.token.usage` and `claude_code.cost.usage` metrics are acknowledged with HTTP `200` without mutating `GatewayUsageDaily` or `GatewayBudgetUsage`.

### Claude Platform Console (server-side traces)

Configure your Claude Console OTLP/HTTP destination with:

- **Endpoint:** `https://jennah.example.com/v1/traces`
- **Header:** `Authorization: Bearer $JENNAH_GATEWAY_TOKEN`

Spans such as `anthropic.messages.create`, `anthropic.model_request`, `anthropic.tool_use`, and `anthropic.session.turn` are recorded with `auth_type = "otlp_anthropic"`. Console health-check spans named `anthropic.test` return HTTP `200` without writing rows.

### Generic GenAI spans and isolation

Generic `gen_ai.*` spans from OpenAI, Bedrock, Vertex, Anthropic SDKs, or an OpenTelemetry Collector are recorded with `auth_type = "otlp"`.

- Passive OTLP telemetry does **not** increment inline fail-closed `GatewayBudgetUsage` unless `gateway.otlpSink.countTowardBudgets: true` is explicitly configured, and never feeds `TelemetryGapTracker`.
- To avoid duplicate event rows, do not enable both `OTEL_LOGS_EXPORTER=otlp` and `OTEL_TRACES_EXPORTER=otlp` to Jennah for the same Claude Code process, and filter by `auth_type` or `gateway_token_id` when running both inline `agentgateway` and passive OTel export.

### Opt-in Dataset capture (`gateway_traces` and `otel_metrics`) { #opt-in-dataset-capture }

A Dataset is **not required** for OTLP ingestion. With just the endpoint and a `jennah_gw_` token, Jennah automatically records audit events, token counts, latency, status, and USD spend in `GatewayEvents` and `GatewayUsageDaily`.

Opt into Dataset capture only if you also want a queryable copy of trace rows (or optional prompt/response bodies, or Claude Code productivity metrics such as `claude_code.lines_of_code.count`, `claude_code.commit.count`, `claude_code.pull_request.count`, `claude_code.active_time.total`, `claude_code.session.count`, and `claude_code.code_edit_tool.decision`) inside your own Jennah Dataset.

Capture settings are resolved in order from: (1) item or resource attributes (`jennah.capture_dataset`, `jennah.capture_bodies`), (2) request headers (`x-jennah-capture-dataset`, `x-jennah-capture-bodies`), and (3) `gateway.otlpSink` operator defaults. Bodies are omitted unless `capture_bodies` is explicitly `true` with a non-empty dataset, and all captured text passes through `redact.Scrubber`.

!!! warning "Body redaction default"
    The default `jennah` server wires `redact.None{}` (`body_redaction_active = false`). Leave `x-jennah-capture-bodies` off unless raw prompt and response storage is acceptable or your deployment configures a custom `redact.Scrubber`.

1. **Create the Dataset** (any dataset ID works; wait until `jnh datasets get` shows `ACTIVE`):

    ```bash
    jnh datasets create anthropic-telemetry \
      --name "Anthropic OTLP Telemetry"
    ```

2. **Declare `gateway_traces` (and optionally `otel_metrics`).** Save this as `otlp-schema.yaml` (omit `otel_metrics` if you do not send metrics):

    ```yaml
    tables:
      - name: gateway_traces
        primary_key: [event_id]
        retention:
          column: occurred_at
          days: 90
        columns:
          - { name: event_id, type: string, nullable: false }
          - { name: occurred_at, type: timestamp, nullable: false }
          - { name: trace_id, type: string, nullable: true }
          - { name: actor_id, type: string, nullable: true }
          - { name: key_id, type: string, nullable: true }
          - { name: model, type: string, nullable: true }
          - { name: policy_id, type: string, nullable: true }
          - { name: http_status, type: int64, nullable: true }
          - { name: latency_ms, type: int64, nullable: true }
          - { name: input_tokens, type: int64, nullable: true }
          - { name: output_tokens, type: int64, nullable: true }
          - { name: usd_micros, type: int64, nullable: true }
          - { name: prompt_text, type: string, nullable: true }
          - { name: response_text, type: string, nullable: true }
          - { name: redaction_count, type: int64, nullable: true }
      - name: otel_metrics
        primary_key: [metric_id]
        retention:
          column: recorded_at
          days: 90
        columns:
          - { name: metric_id, type: string, nullable: false }
          - { name: recorded_at, type: timestamp, nullable: false }
          - { name: start_time, type: timestamp, nullable: true }
          - { name: metric_name, type: string, nullable: true }
          - { name: metric_type, type: string, nullable: true }
          - { name: unit, type: string, nullable: true }
          - { name: value_double, type: float64, nullable: true }
          - { name: value_int, type: int64, nullable: true }
          - { name: session_id, type: string, nullable: true }
          - { name: user_email, type: string, nullable: true }
          - { name: model, type: string, nullable: true }
          - { name: attributes_json, type: string, nullable: true }
    ```

    If your deployment overrides `gateway.otlpSink.metricsTable`, use that table name instead of `otel_metrics`. Apply the schema and wait for `READY`:

    ```bash
    jnh datasets schema declare anthropic-telemetry \
      --from-file otlp-schema.yaml
    ```

3. **Add the capture header to your OTLP exporter:**
    - **Claude Platform Console (server-side traces):** Add `x-jennah-capture-dataset: anthropic-telemetry` (and optionally `x-jennah-capture-bodies: true`) alongside `Authorization`.
    - **Claude Code (client-side logs and metrics):**

        ```bash
        export OTEL_EXPORTER_OTLP_HEADERS=\
        "Authorization=Bearer $JENNAH_GATEWAY_TOKEN,"\
        "x-jennah-capture-dataset=anthropic-telemetry"
        ```

4. **Query captured rows:**

    ```bash
    jnh datasets query anthropic-telemetry \
      --table gateway_traces --limit 10
    ```
