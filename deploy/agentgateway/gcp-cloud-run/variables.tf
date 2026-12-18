variable "project" {
  description = "Google Cloud project to run the gateway in."
  type        = string
}

variable "region" {
  description = "Region for the Cloud Run service and the image mirror."
  type        = string
}

variable "name" {
  description = "Name for the service, its service account, and the image mirror."
  type        = string
  default     = "agentgateway"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,26}$", var.name))
    error_message = "Use 5 to 27 lowercase letters, digits, and hyphens, starting with a letter."
  }
}

variable "secrets" {
  description = "Environment variables for the gateway, each from a Secret Manager secret in this project (its name, or projects/P/secrets/S). Must include JENNAH_GATEWAY_TOKEN, plus the provider keys your config uses, such as OPENAI_API_KEY. Values never pass through Terraform."
  type        = map(string)

  validation {
    condition     = contains(keys(var.secrets), "JENNAH_GATEWAY_TOKEN")
    error_message = "secrets must include JENNAH_GATEWAY_TOKEN."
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
  description = "agentgateway image. Leave empty to pull v1.8.1, the version tested with Jennah, through an Artifact Registry mirror of cr.agentgateway.dev, since Cloud Run cannot pull from it directly."
  type        = string
  default     = ""
}

variable "min_instances" {
  description = "Instances kept running. Keep at least two, so one stopping does not stop your agents, and the first call does not wait for a start."
  type        = number
  default     = 2
}

variable "max_instances" {
  description = "Most instances Cloud Run may start."
  type        = number
  default     = 10
}

variable "cpu" {
  description = "CPU per instance."
  type        = string
  default     = "1"
}

variable "memory" {
  description = "Memory per instance. The gateway holds each request body (up to 4 MB) while Jennah checks it, so raise this with max_concurrency."
  type        = string
  default     = "1Gi"
}

variable "max_concurrency" {
  description = "Most requests one instance serves at once. Cloud Run starts another instance above it."
  type        = number
  default     = 250

  validation {
    condition     = var.max_concurrency >= 1 && var.max_concurrency <= 1000 && floor(var.max_concurrency) == var.max_concurrency
    error_message = "max_concurrency must be a whole number from 1 to 1000."
  }
}

variable "request_timeout" {
  description = "Longest request, such as a streamed model reply or a long MCP call. A longer one is cut off. At most 3600s."
  type        = string
  default     = "300s"
}

variable "vpc_network" {
  description = "VPC network for the gateway to reach private MCP servers through. Leave empty if all its backends are on the internet."
  type        = string
  default     = ""
}

variable "vpc_subnetwork" {
  description = "Subnetwork in vpc_network, in the same region."
  type        = string
  default     = ""
}

variable "deletion_protection" {
  description = "Refuse to delete the Cloud Run service."
  type        = bool
  default     = true
}

variable "labels" {
  description = "Labels for the service, service account, and mirror."
  type        = map(string)
  default     = {}
}
