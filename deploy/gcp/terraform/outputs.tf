output "project_id" {
  value = var.project_id
}

output "region" {
  value = var.region
}

output "zone" {
  value = var.zone
}

output "instance_name" {
  value = google_compute_instance.sancho.name
}

output "public_ip" {
  value = google_compute_address.public.address
}

output "url" {
  description = "Web UI, and SANCHO_ENDPOINT for MCP servers."
  value       = "https://${local.domain}"
}

output "artifact_repository" {
  value = google_artifact_registry_repository.images.repository_id
}

output "image_prefix" {
  value = local.image_prefix
}

output "releases_bucket" {
  value = google_storage_bucket.releases.name
}

output "build_service_account" {
  value = google_service_account.build.email
}

output "secrets_service_account" {
  description = "Grant it roles/secretmanager.secretAccessor on secrets in other projects, then reference them in the .env as NAME=sm://projects/<number>/secrets/<id>/versions/latest."
  value       = google_service_account.secrets.email
}

output "admin_token_command" {
  description = "Prints the admin token for signing in to the web UI."
  value       = "gcloud secrets versions access latest --secret=${google_secret_manager_secret.env.secret_id} --project=${var.project_id} | grep '^SANCHO_ADMIN_TOKEN=' | cut -d= -f2"
}

output "alert_push_topic" {
  description = "ntfy.sh topic for the phone push: subscribe to it in the ntfy app. Keep it private."
  value       = try("${var.name}-${lower(random_password.ntfy_topic[0].result)}", "")
  sensitive   = true
}
