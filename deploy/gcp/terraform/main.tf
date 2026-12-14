# Sancho on GCP: one Compute Engine VM running the portable Docker Compose stack
# (deploy/compose/compose.prod.yaml), with GCP-specific pieces around it:
#   - Artifact Registry for images, built by Cloud Build (deploy/gcp/cloudbuild.yaml)
#   - a GCS bucket for release bundles (compose files + configs)
#   - Secret Manager for the generated .env (admin token, DB passwords, encryption key)
#   - a persistent data disk with daily snapshots
#   - an on-VM agent (vm/sancho-deployer.sh) that rolls out the version set in the
#     instance metadata keys "sancho-version" / "sancho-deploy-id" (deploy/gcp/deploy.sh sets them).

locals {
  services = [
    "artifactregistry.googleapis.com",
    "bigquery.googleapis.com",
    "cloudbuild.googleapis.com",
    "compute.googleapis.com",
    "iam.googleapis.com",
    "iamcredentials.googleapis.com",
    "logging.googleapis.com",
    "monitoring.googleapis.com",
    "secretmanager.googleapis.com",
    "storage.googleapis.com",
  ]
  domain       = var.domain != "" ? var.domain : "${replace(google_compute_address.public.address, ".", "-")}.sslip.io"
  image_prefix = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.images.repository_id}"
}

resource "google_project_service" "enabled" {
  for_each           = toset(local.services)
  service            = each.value
  disable_on_destroy = false
}

# --- Identities -----------------------------------------------------------------------

resource "google_service_account" "vm" {
  account_id   = "${var.name}-vm"
  display_name = "Sancho VM"
  depends_on   = [google_project_service.enabled]
}

resource "google_service_account" "build" {
  account_id   = "${var.name}-build"
  display_name = "Sancho Cloud Build"
  depends_on   = [google_project_service.enabled]
}

# Reads secrets that other projects keep (sm:// references in the .env, resolved by the
# deployer). It has no roles here: grant it roles/secretmanager.secretAccessor on a secret in
# the project that owns it. The VM impersonates it, so nothing else on the project can.
resource "google_service_account" "secrets" {
  account_id   = "${var.name}-secrets"
  display_name = "Sancho secrets in other projects"
  depends_on   = [google_project_service.enabled]
}

resource "google_service_account_iam_member" "vm_secrets" {
  service_account_id = google_service_account.secrets.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = google_service_account.vm.member
}

resource "google_project_iam_member" "vm" {
  for_each = toset(["roles/logging.logWriter", "roles/monitoring.metricWriter"])
  project  = var.project_id
  role     = each.value
  member   = google_service_account.vm.member
}

resource "google_project_iam_member" "build" {
  # objectViewer: read the source archive gcloud uploads to <project>_cloudbuild.
  for_each = toset(["roles/logging.logWriter", "roles/storage.objectViewer"])
  project  = var.project_id
  role     = each.value
  member   = google_service_account.build.member
}

# --- Images and releases --------------------------------------------------------------

resource "google_artifact_registry_repository" "images" {
  repository_id = var.name
  location      = var.region
  format        = "DOCKER"
  description   = "Sancho service images"

  cleanup_policy_dry_run = false
  cleanup_policies {
    id     = "keep-recent"
    action = "KEEP"
    most_recent_versions {
      keep_count = 20
    }
  }
  cleanup_policies {
    id     = "delete-old"
    action = "DELETE"
    condition {
      older_than = "2592000s" # 30 days, except the 20 most recent
    }
  }
  depends_on = [google_project_service.enabled]
}

resource "google_artifact_registry_repository_iam_member" "build_writer" {
  repository = google_artifact_registry_repository.images.name
  location   = var.region
  role       = "roles/artifactregistry.writer"
  member     = google_service_account.build.member
}

resource "google_artifact_registry_repository_iam_member" "vm_reader" {
  repository = google_artifact_registry_repository.images.name
  location   = var.region
  role       = "roles/artifactregistry.reader"
  member     = google_service_account.vm.member
}

resource "google_storage_bucket" "releases" {
  name                        = "${var.project_id}-${var.name}-releases"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = true

  lifecycle_rule {
    condition {
      age = 180
    }
    action {
      type = "Delete"
    }
  }
  depends_on = [google_project_service.enabled]
}

resource "google_storage_bucket_iam_member" "build_releases" {
  bucket = google_storage_bucket.releases.name
  role   = "roles/storage.objectAdmin"
  member = google_service_account.build.member
}

resource "google_storage_bucket_iam_member" "vm_releases" {
  bucket = google_storage_bucket.releases.name
  role   = "roles/storage.objectViewer"
  member = google_service_account.vm.member
}

# --- Secrets --------------------------------------------------------------------------
# Terraform creates only the container; the VM generates the values on first boot and adds
# them as a version, so secrets never enter Terraform state.

resource "google_secret_manager_secret" "env" {
  secret_id = "${var.name}-env"
  replication {
    auto {}
  }
  depends_on = [google_project_service.enabled]
}

resource "google_secret_manager_secret_iam_member" "vm_env" {
  for_each  = toset(["roles/secretmanager.secretAccessor", "roles/secretmanager.secretVersionAdder"])
  secret_id = google_secret_manager_secret.env.id
  role      = each.value
  member    = google_service_account.vm.member
}

# --- Network --------------------------------------------------------------------------

resource "google_compute_network" "vpc" {
  name                    = var.name
  auto_create_subnetworks = false
  depends_on              = [google_project_service.enabled]
}

resource "google_compute_subnetwork" "main" {
  name                     = var.name
  network                  = google_compute_network.vpc.id
  region                   = var.region
  ip_cidr_range            = "10.10.0.0/24"
  private_ip_google_access = true
}

resource "google_compute_firewall" "web" {
  name          = "${var.name}-allow-web"
  network       = google_compute_network.vpc.name
  source_ranges = ["0.0.0.0/0"]
  target_tags   = [var.name]
  allow {
    protocol = "tcp"
    ports    = ["80", "443"]
  }
  allow {
    protocol = "udp"
    ports    = ["443"]
  }
}

resource "google_compute_firewall" "ssh" {
  name          = "${var.name}-allow-ssh"
  network       = google_compute_network.vpc.name
  source_ranges = var.ssh_source_ranges
  target_tags   = [var.name]
  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}

resource "google_compute_address" "public" {
  name       = var.name
  region     = var.region
  depends_on = [google_project_service.enabled]
}

# --- Data disk ------------------------------------------------------------------------

resource "google_compute_disk" "data" {
  name = "${var.name}-data"
  type = "pd-balanced"
  zone = var.zone
  size = var.data_disk_size_gb
  lifecycle {
    prevent_destroy = true # holds all Sancho data
  }
  depends_on = [google_project_service.enabled]
}

resource "google_compute_resource_policy" "snapshots" {
  count  = var.data_disk_snapshot_days > 0 ? 1 : 0
  name   = "${var.name}-daily-snapshots"
  region = var.region
  snapshot_schedule_policy {
    schedule {
      daily_schedule {
        days_in_cycle = 1
        start_time    = "03:00"
      }
    }
    retention_policy {
      max_retention_days    = var.data_disk_snapshot_days
      on_source_disk_delete = "KEEP_AUTO_SNAPSHOTS"
    }
  }
}

resource "google_compute_disk_resource_policy_attachment" "snapshots" {
  count = var.data_disk_snapshot_days > 0 ? 1 : 0
  name  = google_compute_resource_policy.snapshots[0].name
  disk  = google_compute_disk.data.name
  zone  = var.zone
}

# --- VM -------------------------------------------------------------------------------

resource "google_compute_instance" "sancho" {
  name         = var.name
  machine_type = var.machine_type
  zone         = var.zone
  tags         = [var.name]

  allow_stopping_for_update = true

  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
      size  = 30
      type  = "pd-balanced"
    }
  }

  attached_disk {
    source      = google_compute_disk.data.id
    device_name = "sancho-data"
  }

  network_interface {
    subnetwork = google_compute_subnetwork.main.id
    access_config {
      nat_ip = google_compute_address.public.address
    }
  }

  service_account {
    email  = google_service_account.vm.email
    scopes = ["cloud-platform"]
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  metadata = {
    enable-oslogin          = "TRUE"
    enable-guest-attributes = "TRUE"
    sancho-domain           = local.domain
    sancho-image-prefix     = local.image_prefix
    sancho-releases-bucket  = google_storage_bucket.releases.name
    sancho-env-secret       = google_secret_manager_secret.env.secret_id
    sancho-secrets-account  = google_service_account.secrets.email
    sancho-registry-host    = "${var.region}-docker.pkg.dev"
    startup-script = templatefile("${path.module}/startup.sh.tftpl", {
      install_docker = file("${path.module}/../../vm/install-docker.sh")
      deployer       = file("${path.module}/../vm/sancho-deployer.sh")
    })
  }

  lifecycle {
    # deploy.sh sets the rolled-out version and deploy id; Terraform must not reset them.
    ignore_changes = [metadata["sancho-version"], metadata["sancho-deploy-id"]]
  }

  depends_on = [
    google_project_iam_member.vm,
    google_artifact_registry_repository_iam_member.vm_reader,
    google_storage_bucket_iam_member.vm_releases,
    google_secret_manager_secret_iam_member.vm_env,
    google_service_account_iam_member.vm_secrets,
  ]
}
