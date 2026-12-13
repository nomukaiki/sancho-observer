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

# --- Alerts (alerts.tf, docs/monitoring.md) -------------------------------------------

variable "enable_alerts" {
  description = "Create the alert policies, uptime checks and notification channels in alerts.tf."
  type        = bool
  default     = false
}

variable "alert_email" {
  description = "Email address that receives alerts. Empty = no email channel."
  type        = string
  default     = ""
}

variable "alert_push" {
  description = "Also send alerts as a phone push through ntfy.sh (topic: output alert_push_topic)."
  type        = bool
  default     = true
}

variable "alert_slack_channel" {
  description = "Display name of a Slack notification channel already created in the Cloud Console (it needs a Slack sign-in). Empty = no Slack."
  type        = string
  default     = ""
}

variable "uptime_checks" {
  description = "Extra public addresses to check from three regions, by name: host, path, and text the body must contain (empty = any 2xx). The domain's /healthz is always checked."
  type = map(object({
    host  = string
    path  = optional(string, "/")
    match = optional(string, "")
  }))
  default = {}
}

variable "deploy_log_writers" {
  description = "Members (for example a CI deployer service account) allowed to write the sancho-deploy log, whose ERROR entries raise the \"Deploy failed\" alert."
  type        = list(string)
  default     = []
}
