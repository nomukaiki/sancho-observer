variable "project_id" {
  description = "Dedicated GCP project for Sancho."
  type        = string
}

variable "region" {
  description = "Region for the VM, Artifact Registry, releases bucket and Cloud Build."
  type        = string
  default     = "europe-west1"
}

variable "zone" {
  description = "Zone for the VM and its data disk."
  type        = string
  default     = "europe-west1-b"
}

variable "name" {
  description = "Prefix for resource names."
  type        = string
  default     = "sancho"
}

variable "machine_type" {
  description = "VM size. ClickHouse wants at least 4 GB RAM; e2-standard-2 has 8 GB."
  type        = string
  default     = "e2-standard-2"
}

variable "data_disk_size_gb" {
  description = "Persistent disk for Postgres, ClickHouse and Caddy data."
  type        = number
  default     = 50
}

variable "data_disk_snapshot_days" {
  description = "Daily snapshots of the data disk are kept this many days (0 disables snapshots)."
  type        = number
  default     = 7
}

variable "domain" {
  description = "Public DNS name for Sancho (an A record pointing at the static IP). Empty = <ip>.sslip.io."
  type        = string
  default     = ""
}

variable "ssh_source_ranges" {
  description = "Who may reach port 22. Default: Identity-Aware Proxy only (gcloud compute ssh --tunnel-through-iap)."
  type        = list(string)
  default     = ["35.235.240.0/20"]
}
