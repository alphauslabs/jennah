output "url" {
  description = "The gateway's HTTPS address inside your VNet. Point your agents' base URL here."
  value       = "https://${azurerm_container_app.gateway.ingress[0].fqdn}"
}

output "fqdn" {
  description = "The Container App's internal FQDN."
  value       = azurerm_container_app.gateway.ingress[0].fqdn
}

output "environment_id" {
  description = "The Container Apps environment resource ID."
  value       = azurerm_container_app_environment.this.id
}

output "environment_default_domain" {
  description = "The Container Apps environment default domain, for Private DNS setup."
  value       = azurerm_container_app_environment.this.default_domain
}

output "environment_static_ip" {
  description = "The internal load balancer static IP address."
  value       = azurerm_container_app_environment.this.static_ip_address
}

output "identity_id" {
  description = "Resource ID of the gateway's user-assigned managed identity."
  value       = azurerm_user_assigned_identity.gateway.id
}

output "identity_principal_id" {
  description = "Principal (object) ID of the gateway's managed identity, for granting Azure RBAC roles such as Cognitive Services OpenAI User."
  value       = azurerm_user_assigned_identity.gateway.principal_id
}

output "identity_client_id" {
  description = "Client ID of the gateway's managed identity."
  value       = azurerm_user_assigned_identity.gateway.client_id
}

output "log_analytics_workspace_id" {
  description = "Log Analytics workspace resource ID receiving gateway logs."
  value       = local.log_analytics_workspace_id
}

output "image" {
  description = "The image the Container App runs."
  value       = var.image
}
