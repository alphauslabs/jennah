# VPC prompt-residency walkthrough (`agentgateway` + Jennah)

Run stateless `agentgateway` inside your own cloud VPC and connect it to Jennah (self-hosted or Jennah Cloud) so that LLM prompts, model replies, and upstream provider API keys never leave your network.

Jennah ships tested Terraform reference deployments for AWS, Google Cloud, and Azure rather than asking you to assemble VPC/VNet networking, IAM roles, and secret injection from scratch:

- **AWS (ECS on Fargate + internal ALB + Secrets Manager):** [`deploy/agentgateway/aws-ecs/`](../../deploy/agentgateway/aws-ecs/README.md)
- **Google Cloud (Cloud Run internal ingress + Secret Manager):** [`deploy/agentgateway/gcp-cloud-run/`](../../deploy/agentgateway/gcp-cloud-run/README.md)
- **Azure (Container Apps internal load balancer + Key Vault):** [`deploy/agentgateway/azure-container-apps/`](../../deploy/agentgateway/azure-container-apps/README.md)
- **Shared default config:** [`deploy/agentgateway/agentgateway.yaml`](../../deploy/agentgateway/agentgateway.yaml)

## What stays inside your VPC vs. what reaches Jennah

| Data | On LLM routes (metadata extraction) | On MCP approval routes (`includeRequestBody`) |
| :--- | :--- | :--- |
| **Upstream provider API keys / IAM roles** | Stays in your VPC (Secrets Manager / IAM role) | Stays in your VPC |
| **LLM prompts and model completions** | Stays in your VPC | Not applicable (tool route) |
| **Model name, path, caller role, and API key ID** | Sent to Jennah over Envoy v3 `ext_authz` | Sent to Jennah over Envoy v3 `ext_authz` |
| **Token usage, latency, status, and cost attributes** | Sent to Jennah over OTLP/gRPC | Sent to Jennah over OTLP/gRPC |
| **MCP tool arguments** | Not sent | Sent to Jennah so human approvers see exact arguments |

## Quick walkthrough

### 1. Create a remote gateway token

Each logical VPC environment authenticates with its own `jennah_gw_` token (high-availability replicas behind one load balancer share the same token and count as one logical gateway):

```bash
jnh gateway tokens create aws-prod
```

Store the returned token in AWS Secrets Manager, GCP Secret Manager, or Azure Key Vault. Never put it in Terraform variables or source control.

### 2. Deploy `agentgateway` inside your private network

Follow the Terraform README for your cloud:

- **AWS:** [`deploy/agentgateway/aws-ecs/README.md`](../../deploy/agentgateway/aws-ecs/README.md) creates an ECS Fargate service (2 to 10 tasks by default) behind an **internal** Application Load Balancer restricted to `client_cidrs`, with outbound HTTPS only and Secrets Manager integration.
- **Google Cloud:** [`deploy/agentgateway/gcp-cloud-run/README.md`](../../deploy/agentgateway/gcp-cloud-run/README.md) creates a Cloud Run service with **internal** ingress, two minimum running instances with CPU allocated between requests for OTLP reporting, and Secret Manager integration.
- **Azure:** [`deploy/agentgateway/azure-container-apps/README.md`](../../deploy/agentgateway/azure-container-apps/README.md) creates a Container Apps environment with an **internal** load balancer, 2 to 10 replicas scaling on concurrent HTTP requests, and Key Vault secret references via a user-assigned managed identity.

All three modules pin `agentgateway` v1.8.1 and enforce `failureMode: deny`: if the gateway cannot reach Jennah, requests are refused instead of passing unchecked.

### 3. Point internal agents at the private gateway address

Replace `https://agw.internal` with your internal ALB or Cloud Run URL, and pass the caller's Jennah API key where the provider key normally goes:

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url="https://agw.internal/v1",
    api_key=os.environ["JENNAH_API_KEY"],
)
```

For Claude Code and Anthropic SDKs, set `ANTHROPIC_BASE_URL=https://agw.internal` and `ANTHROPIC_AUTH_TOKEN="$JENNAH_API_KEY"` after adding the Anthropic route documented in [docs/docs/gateway.md](../../docs/docs/gateway.md#pointing-agents-at-the-gateway).

### 4. Keep strict fail-closed config invariants

When customizing `agentgateway.yaml` for Bedrock, Vertex AI, Gemini, or MCP routes:

- Keep `http.requestTimeout: 10s` inside every `extAuthz` block so approval holds do not time out prematurely.
- Do not wrap the `jennah.request` CEL expression in `default(...)`, which would hide unreadable bodies and bypass model checks.
- Forward the request body (`includeRequestBody`) **only** on MCP routes whose tools require human approval, and keep the `extAuthz` cache disabled on those routes so one approval never covers multiple calls.
- Verify traffic and attributed spend with `jnh gateway events --gateway <token-id>` and `jnh gateway usage --since 24h`.

For full configuration examples covering Amazon Bedrock, GCP Vertex AI, OpenAI, and MCP approval routes, see [docs/docs/gateway.md](../../docs/docs/gateway.md).
