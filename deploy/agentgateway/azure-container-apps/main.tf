# agentgateway on Azure Container Apps, inside an internal VNet environment,
# for a Jennah enterprise. See README.md.

locals {
  config = var.config != "" ? var.config : replace(
    file("${path.module}/../agentgateway.yaml"),
    "jennah-gw.example.com:443",
    var.jennah_gateway_address,
  )

  secret_entries = {
    for k, v in var.secrets : k => {
      secret_name           = replace(lower(k), "_", "-")
      key_vault_secret_id   = v
      key_vault_secret_name = split("/", v)[4]
    }
  }

  distinct_secret_names = toset([for s in values(local.secret_entries) : s.key_vault_secret_name])

  create_log_analytics       = var.log_analytics_workspace_id == ""
  log_analytics_workspace_id = local.create_log_analytics ? azurerm_log_analytics_workspace.this[0].id : var.log_analytics_workspace_id

  create_private_dns = length(var.private_dns_vnet_ids) > 0
  client_cidr_rules  = { for idx, cidr in var.client_cidrs : "allow-${idx}" => cidr }
}

resource "azurerm_log_analytics_workspace" "this" {
  count               = local.create_log_analytics ? 1 : 0
  name                = "${var.name}-logs"
  location            = var.location
  resource_group_name = var.resource_group_name
  sku                 = "PerGB2018"
  retention_in_days   = var.log_retention_days
  tags                = var.tags
}

resource "azurerm_container_app_environment" "this" {
  name                           = "${var.name}-env"
  location                       = var.location
  resource_group_name            = var.resource_group_name
  logs_destination               = "log-analytics"
  log_analytics_workspace_id     = local.log_analytics_workspace_id
  infrastructure_subnet_id       = var.infrastructure_subnet_id
  internal_load_balancer_enabled = true
  zone_redundancy_enabled        = var.zone_redundancy_enabled
  tags                           = var.tags

  # Workload Profiles enables /27 subnets while keeping Consumption billing.
  workload_profile {
    name                  = "Consumption"
    workload_profile_type = "Consumption"
  }
}

# The gateway identity reads only the named Key Vault secrets. Grant Azure AI
# roles (such as Cognitive Services OpenAI User) on its principal ID if your
# config uses backendAuth.azure.implicit.
resource "azurerm_user_assigned_identity" "gateway" {
  name                = "${var.name}-id"
  location            = var.location
  resource_group_name = var.resource_group_name
  tags                = var.tags
}

resource "azurerm_role_assignment" "key_vault_secrets" {
  for_each             = local.distinct_secret_names
  scope                = "${var.key_vault_id}/secrets/${each.value}"
  role_definition_name = "Key Vault Secrets User"
  principal_id         = azurerm_user_assigned_identity.gateway.principal_id
}

resource "azurerm_container_app" "gateway" {
  name                         = var.name
  container_app_environment_id = azurerm_container_app_environment.this.id
  resource_group_name          = var.resource_group_name
  revision_mode                = "Single"
  workload_profile_name        = "Consumption"
  tags                         = var.tags

  identity {
    type         = "UserAssigned"
    identity_ids = [azurerm_user_assigned_identity.gateway.id]
  }

  dynamic "secret" {
    for_each = local.secret_entries
    content {
      name                = secret.value.secret_name
      key_vault_secret_id = secret.value.key_vault_secret_id
      identity            = azurerm_user_assigned_identity.gateway.id
    }
  }

  ingress {
    # External ingress exposes the app to the environment's load balancer, which
    # is strictly private because internal_load_balancer_enabled is true above.
    external_enabled           = true
    allow_insecure_connections = false
    target_port                = 3000
    transport                  = "auto"

    traffic_weight {
      latest_revision = true
      percentage      = 100
    }

    dynamic "ip_security_restriction" {
      for_each = local.client_cidr_rules
      content {
        name             = ip_security_restriction.key
        action           = "Allow"
        ip_address_range = ip_security_restriction.value
      }
    }
  }

  template {
    min_replicas                     = var.min_replicas
    max_replicas                     = var.max_replicas
    termination_grace_period_seconds = var.termination_grace_period_seconds

    http_scale_rule {
      name                = "http-concurrency"
      concurrent_requests = tostring(var.max_concurrency)
    }

    container {
      name   = "agentgateway"
      image  = var.image
      cpu    = var.cpu
      memory = var.memory
      # The image has no shell, so the config goes in as an argument.
      args = ["-c", local.config]

      # Lets agentgateway's backendAuth.azure.implicit use this user-assigned
      # managed identity without hardcoding IDs in agentgateway.yaml.
      env {
        name  = "AZURE_CLIENT_ID"
        value = azurerm_user_assigned_identity.gateway.client_id
      }

      dynamic "env" {
        for_each = local.secret_entries
        content {
          name        = env.key
          secret_name = env.value.secret_name
        }
      }

      startup_probe {
        transport               = "HTTP"
        port                    = 15021
        path                    = "/healthz/ready"
        interval_seconds        = 3
        failure_count_threshold = 20
      }

      readiness_probe {
        transport               = "HTTP"
        port                    = 15021
        path                    = "/healthz/ready"
        interval_seconds        = 10
        failure_count_threshold = 3
      }
    }
  }

  lifecycle {
    precondition {
      condition     = var.max_replicas >= var.min_replicas
      error_message = "max_replicas must be at least min_replicas."
    }
  }

  depends_on = [azurerm_role_assignment.key_vault_secrets]
}

resource "azurerm_private_dns_zone" "this" {
  count               = local.create_private_dns ? 1 : 0
  name                = azurerm_container_app_environment.this.default_domain
  resource_group_name = var.resource_group_name
  tags                = var.tags
}

resource "azurerm_private_dns_a_record" "wildcard" {
  count               = local.create_private_dns ? 1 : 0
  name                = "*"
  private_dns_zone_id = azurerm_private_dns_zone.this[0].id
  ttl                 = 300
  records             = [azurerm_container_app_environment.this.static_ip_address]
}

resource "azurerm_private_dns_a_record" "apex" {
  count               = local.create_private_dns ? 1 : 0
  name                = "@"
  private_dns_zone_id = azurerm_private_dns_zone.this[0].id
  ttl                 = 300
  records             = [azurerm_container_app_environment.this.static_ip_address]
}

resource "azurerm_private_dns_zone_virtual_network_link" "this" {
  count                = length(var.private_dns_vnet_ids)
  name                 = "${var.name}-${count.index}"
  private_dns_zone_id  = azurerm_private_dns_zone.this[0].id
  virtual_network_id   = var.private_dns_vnet_ids[count.index]
  registration_enabled = false
  tags                 = var.tags
}
