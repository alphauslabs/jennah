# agentgateway on Azure (Container Apps)

Terraform that runs [`agentgateway`](https://agentgateway.dev/) v1.8.1 on Azure
Container Apps inside your VNet, connected to Jennah, so that your agents' model
and MCP requests are checked by your enterprise's policies, approvals, and
budgets. Prompts, replies, and your provider keys stay in your subscription. See
[Agent gateway](../../../docs/docs/gateway.md) for what Jennah receives.

It creates:

- An Azure Container Apps environment with an internal load balancer
  (`internal_load_balancer_enabled = true`) and the Consumption Workload
  Profile, so only callers inside your VNet (or peered networks) reach the
  gateway. Requests from the internet never reach it.
- A Container App running two to ten replicas (by default), scaling on
  concurrent HTTP requests, with TLS termination managed by Container Apps.
- A user-assigned managed identity granted `Key Vault Secrets User` only on the
  individual Key Vault secrets you pass in `secrets`.
- A Log Analytics workspace (unless you pass an existing
  `log_analytics_workspace_id`).
- An optional Azure Private DNS Zone linked to `private_dns_vnet_ids`, mapping
  the environment's default domain to its internal static IP.

## Before you start

1. **A gateway token.** In the Jennah console, open **Agent gateway**, then
   **Remote gateways**, and create one for this deployment, or run
   `jnh gateway tokens create azure-prod`. On Jennah Cloud this needs a Pro,
   Scale, Team, or Enterprise plan.
2. **An RBAC-enabled Key Vault and secrets.** Create the vault with Azure RBAC
   authorization enabled, then store the gateway token and any provider keys
   yourself so their values never pass through Terraform:

   ```sh
   az keyvault secret set --vault-name my-kv --name jennah-gateway-token --file token.txt
   az keyvault secret set --vault-name my-kv --name openai-api-key --file openai.txt
   ```

3. **A VNet with a delegated subnet.** Create a subnet of size `/27` or larger
   delegated to `Microsoft.App/environments`. Replicas need outbound HTTPS to
   Jennah (`jennah-gw.alphaus.cloud:443`), your model providers, Key Vault, and
   `cr.agentgateway.dev` for the image.
4. **Resource providers registered** on the subscription:

   ```sh
   az provider register -n Microsoft.App --wait
   az provider register -n Microsoft.KeyVault --wait
   az provider register -n Microsoft.OperationalInsights --wait
   ```

5. **Permissions for Terraform** to manage Container Apps environments,
   Container Apps, user-assigned managed identities, Log Analytics workspaces,
   Private DNS Zones (if used), and role assignments on the Key Vault secrets
   (for example, `Role Based Access Control Administrator` or
   `User Access Administrator`).

## Use

```hcl
module "agentgateway" {
  source = "github.com/alphauslabs/jennah//deploy/agentgateway/azure-container-apps?ref=v0.17.0"

  resource_group_name      = "my-gateway-rg"
  location                 = "japaneast"
  infrastructure_subnet_id = azurerm_subnet.container_apps.id
  key_vault_id             = azurerm_key_vault.this.id
  private_dns_vnet_ids     = [azurerm_virtual_network.this.id]
  client_cidrs             = ["10.20.0.0/16"]

  secrets = {
    JENNAH_GATEWAY_TOKEN = "https://my-kv.vault.azure.net/secrets/jennah-gateway-token"
    OPENAI_API_KEY       = "https://my-kv.vault.azure.net/secrets/openai-api-key"
  }
}

output "gateway_url" {
  value = module.agentgateway.url
}
```

Then point your agents at `gateway_url` with each caller's own Jennah API key in
place of the provider key, for example `OPENAI_BASE_URL=<gateway_url>/v1`. See
[Pointing agents at the gateway](../../../docs/docs/gateway.md#pointing-agents-at-the-gateway).

`external_enabled` is set to `true` on the Container App ingress so callers in
your VNet can reach it through the environment's load balancer. Because the
environment itself sets `internal_load_balancer_enabled = true`, the gateway is
still unreachable from the public internet.

### The config

By default the gateway runs [`../agentgateway.yaml`](../agentgateway.yaml), the
config the Jennah console gives you: OpenAI chat completions, checked by Jennah,
failing closed. To add routes (Azure OpenAI / Azure AI Foundry, Bedrock, Vertex
AI, Gemini, Anthropic, or MCP servers), copy that file, add them as
[Agent gateway](../../../docs/docs/gateway.md) describes, and pass it in:

```hcl
  config = file("${path.root}/agentgateway.yaml")
```

Give every route the same `extAuthz` block, keep `failureMode: deny`, and keep
`requestTimeout` on it. Every `$NAME` the config uses must be a key in `secrets`,
or the gateway does not start.

To call Azure OpenAI or Azure AI Foundry with `backendAuth.azure.implicit: {}`
instead of an API key, grant the gateway's managed identity access to the AI
resource (`Cognitive Services User` for Azure AI Foundry project endpoints,
and `Cognitive Services OpenAI User` for OpenAI endpoints). The module already
sets `AZURE_CLIENT_ID` to the managed identity's client ID:

```hcl
resource "azurerm_role_assignment" "azure_ai_user" {
  scope                = azurerm_cognitive_account.openai.id
  role_definition_name = "Cognitive Services User"
  principal_id         = module.agentgateway.identity_principal_id
}

resource "azurerm_role_assignment" "azure_openai_user" {
  scope                = azurerm_cognitive_account.openai.id
  role_definition_name = "Cognitive Services OpenAI User"
  principal_id         = module.agentgateway.identity_principal_id
}
```

### Private DNS inside your VNet

Pass `private_dns_vnet_ids` to create a Private DNS Zone named after
`environment_default_domain` with `*` and `@` A records pointing to
`environment_static_ip`, linked to those VNets. If you manage private DNS
centrally, leave `private_dns_vnet_ids` empty and create the zone and records
using the `environment_default_domain` and `environment_static_ip` outputs.

### Scaling

Container Apps adds and removes replicas itself, between `min_replicas` (2) and
`max_replicas` (10), using an HTTP concurrency rule with `max_concurrency`
(250). A gateway call spends most of its time waiting on the model provider, so
one replica can hold many calls at once.

- **`cpu` and `memory`:** defaults to `0.5` vCPU and `"1Gi"`, matching the AWS
  module. Azure Container Apps Consumption requires valid pairs (for example,
  `0.5` with `"1Gi"`, or `1` with `"2Gi"` to match the Cloud Run module).
- **`termination_grace_period_seconds`** (300, max 600): seconds a stopping
  replica keeps serving active calls before being stopped. Raise it up to 600 if
  your agents stream long replies or run long MCP calls.
- **`zone_redundancy_enabled`** (`true`): spreads the environment across
  availability zones. Set `false` in single-zone regions.
- All replicas share one gateway token, so they count as one gateway in Jennah.

The AWS and Google Cloud modules share the same default range: 2 to 10 copies
and 300 seconds for draining active requests.

### MCP sessions

If your config uses `agentgateway`'s own MCP backends (`mcp:` targets), the
gateway keeps each client's MCP session in the `Mcp-Session-Id` it returns, so
any replica can continue it. Without a key that ID is only base64: clients can
read the upstream servers' session IDs in it and edit them. Give every replica
the same key in Key Vault so the IDs are encrypted and cannot be changed:

```sh
openssl rand -hex 32 | tr -d '\n' > session-key.txt
az keyvault secret set --vault-name my-kv --name agentgateway-session-key --file session-key.txt
```

```hcl
  secrets = {
    # ...
    SESSION_KEY = "https://my-kv.vault.azure.net/secrets/agentgateway-session-key"
  }
```

Changing the key ends every open MCP session, and clients start new ones. Routes
that forward to an MCP server over plain HTTP, as in
[MCP tools that need approval](../../../docs/docs/gateway.md#mcp-tools-that-need-approval),
pass the server's own session IDs through and need no key.

## Inputs

| Name | Default | Description |
| :--- | :--- | :--- |
| `resource_group_name` | (required) | Existing resource group for the module's resources. |
| `location` | (required) | Azure region. |
| `infrastructure_subnet_id` | (required) | Subnet ID delegated to `Microsoft.App/environments` (`/27` or larger). |
| `key_vault_id` | (required) | Resource ID of the RBAC-enabled Key Vault holding the secrets. |
| `secrets` | (required) | Environment variable name to Key Vault secret URI. Must include `JENNAH_GATEWAY_TOKEN`. |
| `name` | `agentgateway` | Name prefix for created resources. |
| `jennah_gateway_address` | `jennah-gw.alphaus.cloud:443` | Jennah's gateway endpoint. Self-hosted Jennah: your own. |
| `config` | the console's config | agentgateway config (YAML). |
| `image` | v1.8.1, pinned by digest | agentgateway image. |
| `client_cidrs` | `[]` | Optional IPv4 CIDRs allowed by ingress IP security restrictions. Not `0.0.0.0/0`. |
| `private_dns_vnet_ids` | `[]` | Optional VNet IDs to link to a Private DNS Zone for the environment. |
| `min_replicas`, `max_replicas` | `2`, `10` | Replica bounds. |
| `max_concurrency` | `250` | Concurrent HTTP requests per replica before scaling out. |
| `cpu`, `memory` | `0.5`, `1Gi` | Per replica. |
| `termination_grace_period_seconds` | `300` | Seconds a stopping replica drains active requests (max 600). |
| `zone_redundancy_enabled` | `true` | Spread the environment across availability zones. |
| `log_analytics_workspace_id` | `""` | Existing Log Analytics workspace ID. Empty creates one. |
| `log_retention_days` | `30` | Retention in days for the created workspace. |
| `tags` | `{}` | Tags for created resources. |

Outputs: `url`, `fqdn`, `environment_id`, `environment_default_domain`,
`environment_static_ip`, `identity_id`, `identity_principal_id`,
`identity_client_id`, `log_analytics_workspace_id`, `image`.

## If Jennah cannot be reached

The config fails closed: while the gateway cannot reach Jennah, or after its
token is revoked, it refuses your agents' requests. Keep two or more replicas,
and query the Log Analytics workspace for `ext_authz request failed`.

## Remove it

```sh
terraform destroy
```

Then revoke the gateway token in the console or with
`jnh gateway tokens revoke <token-id>`, and delete the Key Vault secrets if
nothing else uses them.
