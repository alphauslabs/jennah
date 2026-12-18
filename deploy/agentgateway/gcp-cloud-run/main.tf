# agentgateway on Cloud Run, reachable from inside your Google Cloud network
# only, for a Jennah enterprise. See README.md.

locals {
  config = var.config != "" ? var.config : replace(
    file("${path.module}/../agentgateway.yaml"),
    "jennah-gw.example.com:443",
    var.jennah_gateway_address,
  )

  mirror = var.image == ""
  image = local.mirror ? join("", [
    "${var.region}-docker.pkg.dev/${var.project}/${var.name}/agentgateway",
    "@sha256:d6298255637ec9712b02287d7eb097dc419dd2093b0946567714b51838b9b695",
  ]) : var.image

  # Accept a secret's name or its full resource name.
  secret_ids = { for k, v in var.secrets : k => element(split("/", v), length(split("/", v)) - 1) }
}

# Cloud Run pulls only from Artifact Registry and Docker Hub, so v1.8.1 is pulled
# through a remote repository of cr.agentgateway.dev, pinned by digest.
resource "google_artifact_registry_repository" "mirror" {
  count         = local.mirror ? 1 : 0
  project       = var.project
  location      = var.region
  repository_id = var.name
  format        = "DOCKER"
  mode          = "REMOTE_REPOSITORY"
  description   = "Mirror of cr.agentgateway.dev for ${var.name}"
  labels        = var.labels

  remote_repository_config {
    description = "cr.agentgateway.dev"
    docker_repository {
      custom_repository {
        uri = "https://cr.agentgateway.dev"
      }
    }
  }
}

# The gateway calls no Google APIs. Its identity can only read the named secrets.
resource "google_service_account" "gateway" {
  project      = var.project
  account_id   = var.name
  display_name = "agentgateway (${var.name})"
}

resource "google_secret_manager_secret_iam_member" "gateway" {
  for_each  = toset(values(local.secret_ids))
  project   = var.project
  secret_id = each.value
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.gateway.email}"
}

resource "google_cloud_run_v2_service" "gateway" {
  project             = var.project
  location            = var.region
  name                = var.name
  ingress             = "INGRESS_TRAFFIC_INTERNAL_ONLY"
  deletion_protection = var.deletion_protection
  labels              = var.labels

  # Agents sign in to Jennah with their own API keys, not Google identities, so
  # Cloud Run does not check callers. Internal ingress keeps out the internet.
  invoker_iam_disabled = true

  template {
    service_account = google_service_account.gateway.email
    timeout         = var.request_timeout
    labels          = var.labels
    # A gateway call spends most of its time waiting on the model provider, so
    # one instance can hold many at once.
    max_instance_request_concurrency = var.max_concurrency

    scaling {
      min_instance_count = var.min_instances
      max_instance_count = var.max_instances
    }

    dynamic "vpc_access" {
      for_each = var.vpc_network == "" ? [] : [1]
      content {
        egress = "PRIVATE_RANGES_ONLY"
        network_interfaces {
          network    = var.vpc_network
          subnetwork = var.vpc_subnetwork
        }
      }
    }

    containers {
      image = local.image
      # The image has no shell, so the config goes in as an argument.
      args = ["-c", local.config]

      ports {
        container_port = 3000
      }

      resources {
        limits = {
          cpu    = var.cpu
          memory = var.memory
        }
        # Keep CPU between requests, so usage reports reach Jennah promptly.
        cpu_idle          = false
        startup_cpu_boost = true
      }

      dynamic "env" {
        for_each = local.secret_ids
        content {
          name = env.key
          value_source {
            secret_key_ref {
              secret  = env.value
              version = "latest"
            }
          }
        }
      }

      startup_probe {
        http_get {
          path = "/healthz/ready"
          port = 15021
        }
        period_seconds    = 3
        failure_threshold = 20
      }
    }
  }

  depends_on = [google_secret_manager_secret_iam_member.gateway, google_artifact_registry_repository.mirror]
}
