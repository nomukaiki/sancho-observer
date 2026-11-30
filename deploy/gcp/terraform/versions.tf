terraform {
  required_version = ">= 1.9"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "8.10.0"
    }
  }

  # State lives in a GCS bucket created by deploy/gcp/bootstrap-project.sh:
  #   terraform init -backend-config="bucket=<project>-tfstate"
  backend "gcs" {
    prefix = "sancho"
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
  zone    = var.zone
}
