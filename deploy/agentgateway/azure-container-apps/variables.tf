variable "resource_group_name" {
  description = "Existing Azure resource group for the Container Apps environment, app, managed identity, and optional logs and private DNS resources."
  type        = string
}

variable "location" {
  description = "Azure region for the gateway resources, such as japaneast or eastus."
  type        = string
}

variable "infrastructure_subnet_id" {
  description = "Resource ID of a subnet in your VNet delegated to Microsoft.App/environments (minimum /27 for Workload Profiles environments). Outbound HTTPS is required."
  type        = string

  validation {
    condition     = can(regex("(?i)^/subscriptions/[^/]+/resourceGroups/[^/]+/providers/Microsoft\\.Network/virtualNetworks/[^/]+/subnets/[^/]+$", var.infrastructure_subnet_id))
    error_message = "infrastructure_subnet_id must be a valid Azure subnet resource ID."
  }
}

variable "key_vault_id" {
  description = "Resource ID of the RBAC-enabled Azure Key Vault that holds the secrets in secrets."
  type        = string

  validation {
    condition     = can(regex("(?i)^/subscriptions/[^/]+/resourceGroups/[^/]+/providers/Microsoft\\.KeyVault/vaults/[^/]+$", var.key_vault_id))
    error_message = "key_vault_id must be a valid Azure Key Vault resource ID."
  }
}

variable "secrets" {
  description = "Environment variables for the gateway, each mapped to an Azure Key Vault secret URI (https://<vault>.vault.azure.net/secrets/<name> or versioned .../<version>). Must include JENNAH_GATEWAY_TOKEN, plus any provider keys your config uses. Values never pass through Terraform."
  type        = map(string)

  validation {
    condition     = contains(keys(var.secrets), "JENNAH_GATEWAY_TOKEN")
    error_message = "secrets must include JENNAH_GATEWAY_TOKEN."
  }

  validation {
    condition     = alltrue([for v in values(var.secrets) : can(regex("^https://[^/]+\\.vault\\.azure\\.net/secrets/[^/]+(/[^/]+)?$", v))])
    error_message = "Each value must be an Azure Key Vault secret URI, not the secret value itself."
  }

  validation {
    condition     = alltrue([for k in keys(var.secrets) : can(regex("^[A-Za-z_][A-Za-z0-9_]*$", k))])
    error_message = "Each key must be a valid environment variable name (letters, digits, and underscores, not starting with a digit)."
  }
}

variable "name" {
  description = "Name prefix for the Container App, environment, managed identity, and Log Analytics workspace."
  type        = string
  default     = "agentgateway"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{0,30}[a-z0-9]$", var.name)) && !can(regex("--", var.name))
    error_message = "Use 2 to 32 lowercase letters, digits, and single hyphens, starting with a letter and ending with a letter or digit."
  }
}

variable "jennah_gateway_address" {
  description = "Jennah's gateway endpoint, host:port."
  type        = string
  default     = "jennah-gw.alphaus.cloud:443"
}

variable "config" {
  description = "agentgateway config (YAML). Leave empty for the console's config (OpenAI chat completions) pointed at jennah_gateway_address. To add routes, start from ../agentgateway.yaml or the console."
  type        = string
  default     = ""
}

variable "image" {
  description = "agentgateway image. v1.8.1 is the version tested with Jennah."
  type        = string
  default     = "cr.agentgateway.dev/agentgateway:v1.8.1@sha256:d6298255637ec9712b02287d7eb097dc419dd2093b0946567714b51838b9b695"
}

variable "client_cidrs" {
  description = "Optional IPv4 CIDR ranges allowed by Container App ingress IP security restrictions (action Allow) for defense-in-depth inside the VNet. Leave empty to rely on internal VNet isolation alone."
  type        = list(string)
  default     = []

  validation {
    condition     = !contains(var.client_cidrs, "0.0.0.0/0")
    error_message = "client_cidrs must not contain 0.0.0.0/0."
  }
}

variable "private_dns_vnet_ids" {
  description = "Optional VNet resource IDs to link to an Azure Private DNS Zone for the Container Apps environment's default domain (resolving * and @ to the internal load balancer static IP). Leave empty if you manage private DNS centrally."
  type        = list(string)
  default     = []
}

variable "min_replicas" {
  description = "Minimum replicas kept running. Keep at least two, so one stopping does not stop your agents, and the first call does not wait for a start."
  type        = number
  default     = 2

  validation {
    condition     = var.min_replicas >= 1 && floor(var.min_replicas) == var.min_replicas
    error_message = "min_replicas must be a whole number of at least 1."
  }
}

variable "max_replicas" {
  description = "Maximum replicas Container Apps may run when scaling."
  type        = number
  default     = 10

  validation {
    condition     = var.max_replicas >= 1 && floor(var.max_replicas) == var.max_replicas
    error_message = "max_replicas must be a whole number of at least 1."
  }
}

variable "max_concurrency" {
  description = "Concurrent HTTP requests per replica before Container Apps scales out."
  type        = number
  default     = 250

  validation {
    condition     = var.max_concurrency >= 1 && floor(var.max_concurrency) == var.max_concurrency
    error_message = "max_concurrency must be a whole number of at least 1."
  }
}

variable "cpu" {
  description = "vCPU per replica. Pair with a valid Azure Container Apps Consumption memory size, such as 0.5 with \"1Gi\" or 1 with \"2Gi\"."
  type        = number
  default     = 0.5
}

variable "memory" {
  description = "Memory per replica. The gateway holds each request body (up to 4 MB) while Jennah checks it, so raise this with max_concurrency."
  type        = string
  default     = "1Gi"
}

variable "termination_grace_period_seconds" {
  description = "Seconds a stopping replica keeps serving active requests before forced stop. Streamed model replies and long MCP calls can take minutes. At most 600."
  type        = number
  default     = 300

  validation {
    condition     = var.termination_grace_period_seconds >= 0 && var.termination_grace_period_seconds <= 600 && floor(var.termination_grace_period_seconds) == var.termination_grace_period_seconds
    error_message = "termination_grace_period_seconds must be a whole number between 0 and 600."
  }
}

variable "zone_redundancy_enabled" {
  description = "Spread the Container Apps environment across availability zones. Set false in single-zone regions."
  type        = bool
  default     = true
}

variable "log_analytics_workspace_id" {
  description = "Existing Log Analytics workspace resource ID. Leave empty to create one."
  type        = string
  default     = ""
}

variable "log_retention_days" {
  description = "Retention in days for the created Log Analytics workspace."
  type        = number
  default     = 30

  validation {
    condition     = var.log_retention_days >= 30 && var.log_retention_days <= 730
    error_message = "log_retention_days must be between 30 and 730."
  }
}

variable "tags" {
  description = "Tags for every resource created by this module."
  type        = map(string)
  default     = {}
}
