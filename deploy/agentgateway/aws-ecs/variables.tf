variable "name" {
  description = "Name for the cluster, service, load balancer, and the other resources."
  type        = string
  default     = "agentgateway"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{0,22}$", var.name))
    error_message = "Use 1 to 23 lowercase letters, digits, and hyphens, starting with a letter."
  }
}

variable "vpc_id" {
  description = "VPC to run the gateway in."
  type        = string
}

variable "subnet_ids" {
  description = "Subnets for the tasks and the internal load balancer, in at least two availability zones. Private subnets need a NAT gateway or other route for outbound HTTPS."
  type        = list(string)

  validation {
    condition     = length(var.subnet_ids) >= 2
    error_message = "Give at least two subnets, in different availability zones."
  }
}

variable "client_cidrs" {
  description = "Networks allowed to call the gateway, such as the VPC's own range. Nothing else can reach it."
  type        = list(string)

  validation {
    condition     = length(var.client_cidrs) > 0 && !contains(var.client_cidrs, "0.0.0.0/0")
    error_message = "Give at least one network, and not 0.0.0.0/0."
  }
}

variable "secrets" {
  description = "Environment variables for the gateway, each from a Secrets Manager secret ARN (or ARN:json-key::). Must include JENNAH_GATEWAY_TOKEN, plus the provider keys your config uses, such as OPENAI_API_KEY. Values never pass through Terraform."
  type        = map(string)

  validation {
    condition     = contains(keys(var.secrets), "JENNAH_GATEWAY_TOKEN")
    error_message = "secrets must include JENNAH_GATEWAY_TOKEN."
  }

  validation {
    condition     = alltrue([for v in values(var.secrets) : startswith(v, "arn:")])
    error_message = "Each value must be a Secrets Manager secret ARN, not the secret itself."
  }
}

variable "secrets_kms_key_arns" {
  description = "KMS keys that encrypt the secrets, if they do not use the AWS managed key."
  type        = list(string)
  default     = []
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

variable "desired_count" {
  description = "Number of gateway tasks, and the least there are when max_count is set. Keep at least two, so one stopping does not stop your agents."
  type        = number
  default     = 2

  validation {
    condition     = var.desired_count >= 1 && floor(var.desired_count) == var.desired_count
    error_message = "desired_count must be a whole number of at least 1."
  }
}

variable "max_count" {
  description = "Most gateway tasks when scaling. Set it to desired_count (or null) to run exactly desired_count tasks."
  type        = number
  default     = 10
}

variable "scale_on" {
  description = "What scaling tracks: \"requests\" (requests per task per minute, through the load balancer) or \"cpu\" (average CPU of the tasks)."
  type        = string
  default     = "requests"

  validation {
    condition     = contains(["cpu", "requests"], var.scale_on)
    error_message = "scale_on must be \"cpu\" or \"requests\"."
  }
}

variable "target_cpu_percent" {
  description = "Average task CPU, in percent, that scaling holds when scale_on is \"cpu\"."
  type        = number
  default     = 60

  validation {
    condition     = var.target_cpu_percent > 0 && var.target_cpu_percent <= 100
    error_message = "target_cpu_percent must be between 1 and 100."
  }
}

variable "target_requests_per_task" {
  description = "Requests per task per minute that scaling holds when scale_on is \"requests\"."
  type        = number
  default     = 600

  validation {
    condition     = var.target_requests_per_task > 0
    error_message = "target_requests_per_task must be above 0."
  }
}

variable "scale_out_cooldown" {
  description = "Seconds after adding tasks before adding more."
  type        = number
  default     = 60
}

variable "scale_in_cooldown" {
  description = "Seconds after removing tasks before removing more."
  type        = number
  default     = 300
}

variable "deregistration_delay" {
  description = "Seconds a task stopping (on scale-in or a deploy) keeps serving the calls it already has, before it is stopped. Streamed model replies and long MCP calls can take minutes."
  type        = number
  default     = 300

  validation {
    condition     = var.deregistration_delay >= 0 && var.deregistration_delay <= 3600
    error_message = "deregistration_delay must be between 0 and 3600 seconds."
  }
}

variable "cpu" {
  description = "Task CPU units."
  type        = number
  default     = 512
}

variable "memory" {
  description = "Task memory, in MiB."
  type        = number
  default     = 1024
}

variable "assign_public_ip" {
  description = "Give tasks public addresses, for subnets that reach the internet through an internet gateway rather than NAT. The tasks still accept traffic only from the load balancer."
  type        = bool
  default     = false
}

variable "certificate_arn" {
  description = "ACM certificate for an HTTPS listener on 443. Without one, the load balancer listens on HTTP port 80."
  type        = string
  default     = ""
}

variable "idle_timeout" {
  description = "Load balancer idle timeout, in seconds. Streamed model replies can pause for a while."
  type        = number
  default     = 300
}

variable "log_retention_days" {
  description = "Days to keep the gateway's CloudWatch logs."
  type        = number
  default     = 30
}

variable "tags" {
  description = "Tags for every resource."
  type        = map(string)
  default     = {}
}
