output "url" {
  description = "The gateway's address. Point your agents' base URL here. It answers only callers inside your Google Cloud network."
  value       = google_cloud_run_v2_service.gateway.uri
}

output "service_account_email" {
  description = "The gateway's identity, which can read only the named secrets."
  value       = google_service_account.gateway.email
}

output "image" {
  description = "The image the service runs."
  value       = local.image
}
