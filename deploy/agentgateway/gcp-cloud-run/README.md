# agentgateway on Google Cloud (Cloud Run)

Terraform that runs [`agentgateway`](https://agentgateway.dev/) v1.8.1 in your
Google Cloud project, connected to Jennah, so that your agents' model and MCP
requests are checked by your enterprise's policies, approvals, and budgets.
Prompts, replies, and your provider keys stay in your project. See
[Agent gateway](../../../docs/docs/gateway.md) for what Jennah receives.

It creates:

- A Cloud Run service with internal ingress: only callers inside your Google
  Cloud network reach it. Requests from the internet are refused by Cloud Run
  before they reach the gateway.
- Two instances kept running (by default), with CPU kept between requests so
  usage reports reach Jennah promptly.
- A service account that can read only the secrets you name.
- An Artifact Registry remote repository that mirrors `cr.agentgateway.dev`,
  because Cloud Run pulls images only from Artifact Registry and Docker Hub. The
  image is pinned by digest.

## Before you start

1. **A gateway token.** In the Jennah console, open **Agent gateway**, then
   **Remote gateways**, and create one for this deployment, or run
   `jnh gateway tokens create gcp-prod`. On Jennah Cloud this needs a Pro, Scale,
   Team, or Enterprise plan.
2. **Secrets in Secret Manager**, in the same project: the gateway token, and a
   key for each model provider in your config. Create them yourself, so their
   values never pass through Terraform:

   ```sh
   gcloud secrets create agentgateway-jennah-token --data-file=token.txt
   gcloud secrets create agentgateway-openai-key --data-file=openai.txt
   ```

3. **APIs enabled:** `run.googleapis.com`, `artifactregistry.googleapis.com`,
   `secretmanager.googleapis.com`, and `iam.googleapis.com`.
4. **Callers in your VPC need Private Google Access** on their subnet (or a
   Private Service Connect endpoint), so that their requests to the `run.app`
   address count as internal. Callers that are themselves on Cloud Run need
   VPC egress set to send all traffic through the VPC.
5. **Permissions for Terraform** to manage Cloud Run services, service accounts,
   Secret Manager IAM, and Artifact Registry repositories.

## Use

```hcl
module "agentgateway" {
  source = "github.com/alphauslabs/jennah//deploy/agentgateway/gcp-cloud-run?ref=v0.7.4"

  project = "my-project"
  region  = "asia-northeast1"

  secrets = {
    JENNAH_GATEWAY_TOKEN = "agentgateway-jennah-token"
    OPENAI_API_KEY       = "agentgateway-openai-key"
  }
}

output "gateway_url" {
  value = module.agentgateway.url
}
```

Then point your agents at `gateway_url` with each caller's own Jennah API key in
place of the provider key, for example `OPENAI_BASE_URL=<gateway_url>/v1`. See
[Pointing agents at the gateway](../../../docs/docs/gateway.md#pointing-agents-at-the-gateway).

Cloud Run does not check callers' Google identities (`invoker_iam_disabled`):
agents sign in to Jennah with their Jennah API keys, as they would to OpenAI, and
internal ingress keeps out the internet.

### The config

By default the gateway runs [`../agentgateway.yaml`](../agentgateway.yaml), the
config the Jennah console gives you: OpenAI chat completions, checked by Jennah,
failing closed. To add routes (Gemini, Anthropic, Vertex AI, MCP servers), copy
that file, add them as [Agent gateway](../../../docs/docs/gateway.md) describes,
and pass it in:

```hcl
  config = file("${path.root}/agentgateway.yaml")
```

Give every route the same `extAuthz` block, keep `failureMode: deny`, and keep
`requestTimeout` on it. Every `$NAME` the config uses must be a key in `secrets`,
or the gateway does not start.

### MCP servers in your VPC

Set `vpc_network` and `vpc_subnetwork`, and the gateway reaches private
addresses through your VPC. Your firewall rules must allow the subnetwork's
range to reach the MCP servers.

## Inputs

| Name | Default | Description |
| :--- | :--- | :--- |
| `project` | (required) | Project to run in. |
| `region` | (required) | Region of the service and the image mirror. |
| `secrets` | (required) | Environment variable name to Secret Manager secret (name or `projects/P/secrets/S`). Must include `JENNAH_GATEWAY_TOKEN`. |
| `name` | `agentgateway` | Name of the service, service account, and mirror. |
| `jennah_gateway_address` | `jennah-gw.alphaus.cloud:443` | Jennah's gateway endpoint. Self-hosted Jennah: your own. |
| `config` | the console's config | agentgateway config (YAML). |
| `image` | v1.8.1 through the mirror | agentgateway image. Set one to skip the mirror. |
| `min_instances`, `max_instances` | `2`, `10` | Instances. |
| `cpu`, `memory` | `1`, `512Mi` | Per instance. |
| `request_timeout` | `300s` | Longest request. |
| `vpc_network`, `vpc_subnetwork` | `""` | For MCP servers on private addresses. |
| `deletion_protection` | `true` | Set `false` before `terraform destroy`. |
| `labels` | `{}` | Labels. |

Outputs: `url`, `service_account_email`, `image`.

## If Jennah cannot be reached

The config fails closed: while the gateway cannot reach Jennah, or after its
token is revoked, it refuses your agents' requests. Keep two or more instances,
and watch the service's logs for `ext_authz request failed`.

## Remove it

Set `deletion_protection = false`, apply, then:

```sh
terraform destroy
```

Then revoke the gateway token in the console or with
`jnh gateway tokens revoke <token-id>`, and delete the secrets if nothing else
uses them.
