# Alerts: what has to stay healthy for Sancho to take in and show data, and who hears about
# it. Off unless enable_alerts = true. Each policy's documentation says what it means and
# what to do; it arrives with the email, the phone push and the Slack message.
# docs/monitoring.md lists them all.
#
# The VM has no Ops Agent: sancho-deployer (vm/sancho-deployer.sh) writes disk, memory and
# per-container checks as custom.googleapis.com/sancho/vm/* every minute, and sends the
# containers' output to Cloud Logging as log "gcplogs-docker-driver".

locals {
  alerts = var.enable_alerts
  # The project is dedicated to Sancho (variables.tf), so its one VM is every gce_instance in
  # it. Filtering by the instance's id would make every policy depend on the VM resource, and
  # a targeted apply of the alerts would then also apply pending changes to the VM.
  vm_log   = "logName=\"projects/${var.project_id}/logs/gcplogs-docker-driver\" AND resource.type=\"gce_instance\""
  vm_label = "resource.type=\"gce_instance\""
  ssh      = "gcloud compute ssh ${var.name} --zone ${var.zone} --project ${var.project_id} --tunnel-through-iap"
  compose  = "sudo docker compose -p sancho"
  channels = concat(
    google_monitoring_notification_channel.email[*].id,
    google_monitoring_notification_channel.push[*].id,
    data.google_monitoring_notification_channel.slack[*].name,
  )
  # Go templates that ntfy fills in from Cloud Monitoring's webhook JSON
  # (docs.ntfy.sh/publish/#message-templating): title, message and priority from the alert.
  ntfy_query = join("&", [
    "tpl=yes",
    "t=${urlencode("Sancho: {{if eq .incident.state \"open\"}}{{.incident.policy_name}}{{else}}resolved: {{.incident.policy_name}}{{end}}")}",
    "m=${urlencode("{{.incident.summary}}\n{{.incident.url}}")}",
    "p=${urlencode("{{if eq .incident.state \"open\"}}4{{else}}2{{end}}")}", # high while open
  ])
}

# ---- Who is told -----------------------------------------------------------------------

resource "google_monitoring_notification_channel" "email" {
  count        = local.alerts && var.alert_email != "" ? 1 : 0
  display_name = "Sancho alerts email"
  type         = "email"
  labels       = { email_address = var.alert_email }
  depends_on   = [google_project_service.enabled]
}

# Phone push through ntfy (free app, iOS and Android): subscribe to the topic that
# `terraform output -raw alert_push_topic` names. The topic name is the only key to it.
resource "random_password" "ntfy_topic" {
  count   = local.alerts && var.alert_push ? 1 : 0
  length  = 24
  special = false
}

resource "google_monitoring_notification_channel" "push" {
  count        = local.alerts && var.alert_push ? 1 : 0
  display_name = "Sancho alerts phone push (ntfy)"
  type         = "webhook_tokenauth"
  labels       = { url = "https://ntfy.sh/${var.name}-${lower(random_password.ntfy_topic[0].result)}?${local.ntfy_query}" }
  depends_on   = [google_project_service.enabled]
}

# Slack: Google's Slack channel needs a one-time OAuth sign-in to the workspace, so it is
# created in the Cloud Console (Monitoring > Alerting > Edit notification channels > Slack)
# and found here by its display name.
data "google_monitoring_notification_channel" "slack" {
  count        = local.alerts && var.alert_slack_channel != "" ? 1 : 0
  type         = "slack"
  display_name = var.alert_slack_channel
}

# ---- Metrics the alerts read -------------------------------------------------------------

resource "google_monitoring_metric_descriptor" "vm" {
  for_each = local.alerts ? {
    disk_used_percent   = "Sancho VM disk used, percent (mount: root or data)."
    memory_used_percent = "Sancho VM memory used (MemAvailable), percent."
  } : {}
  type         = "custom.googleapis.com/sancho/vm/${each.key}"
  display_name = "Sancho VM ${replace(each.key, "_", " ")}"
  description  = each.value
  metric_kind  = "GAUGE"
  value_type   = "DOUBLE"
  unit         = "%"
  dynamic "labels" {
    for_each = each.key == "disk_used_percent" ? ["mount"] : []
    content {
      key        = labels.value
      value_type = "STRING"
    }
  }
  depends_on = [google_project_service.enabled]
}

resource "google_monitoring_metric_descriptor" "vm_check" {
  count        = local.alerts ? 1 : 0
  type         = "custom.googleapis.com/sancho/vm/check_ok"
  display_name = "Sancho VM check"
  description  = "1 when the check passes, 0 when it fails: a container (postgres, clickhouse, collector, monitor, exporter, web, caddy, ...), healthz, migrations, docker."
  metric_kind  = "GAUGE"
  value_type   = "INT64"
  labels {
    key        = "check"
    value_type = "STRING"
  }
  depends_on = [google_project_service.enabled]
}

# Count-based log metrics: a few of these lines can be normal, many in a short time are not.
# The containers' lines are in jsonPayload.message, exactly as the container printed them
# (Go services: slog JSON; web: nginx; postgres and clickhouse: their own formats).
resource "google_logging_metric" "alert" {
  for_each = local.alerts ? {
    "sancho/service_errors" = {
      description = "ERROR lines from the Go services (collector, monitor, exporter, admin)."
      filter      = "${local.vm_log} AND jsonPayload.container.name=~\"(^|/)sancho-(collector|monitor|exporter|admin)-\" AND jsonPayload.message:\"\\\"level\\\":\\\"ERROR\\\"\""
    }
    "sancho/web_5xx" = {
      description = "Requests that nginx in the web container answered with a 5xx (UI, /api, /mcp, /oauth)."
      filter      = "${local.vm_log} AND jsonPayload.container.name=~\"(^|/)sancho-web-\" AND jsonPayload.message=~\"\\\" 5[0-9][0-9] [0-9]+ \\\"\""
    }
    "sancho/clickhouse_errors" = {
      description = "ClickHouse <Error> and <Fatal> lines (failed queries, merges, inserts)."
      filter      = "${local.vm_log} AND jsonPayload.container.name=~\"(^|/)sancho-clickhouse-\" AND jsonPayload.message=~\"<(Error|Fatal)>\""
    }
    "sancho/postgres_errors" = {
      description = "Postgres ERROR lines (failed statements)."
      filter      = "${local.vm_log} AND jsonPayload.container.name=~\"(^|/)sancho-postgres-\" AND jsonPayload.message=~\"\\\\] ERROR: \""
    }
  } : {}
  name        = each.key
  description = each.value.description
  filter      = each.value.filter
  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
  }
  depends_on = [google_project_service.enabled]
}

# ---- Uptime checks -----------------------------------------------------------------------

locals {
  uptime = local.alerts ? merge(
    { app = { host = local.domain, path = "/healthz", match = "\"status\":\"ok\"" } },
    var.uptime_checks,
  ) : {}
}

resource "google_monitoring_uptime_check_config" "site" {
  for_each     = local.uptime
  display_name = "Sancho ${each.key} (${each.value.host}${each.value.path})"
  timeout      = "10s"
  period       = "300s"
  # Three regions is the minimum; the "Site down" alert needs two of them failing.
  selected_regions = ["EUROPE", "USA_VIRGINIA", "USA_OREGON"]

  http_check {
    path           = each.value.path
    port           = 443
    use_ssl        = true
    validate_ssl   = true
    request_method = "GET"
  }

  dynamic "content_matchers" {
    for_each = each.value.match == "" ? [] : [each.value.match]
    content {
      content = content_matchers.value
      matcher = "CONTAINS_STRING"
    }
  }

  monitored_resource {
    type = "uptime_url"
    labels = {
      project_id = var.project_id
      host       = each.value.host
    }
  }
  depends_on = [google_project_service.enabled]
}

# ---- Deploy failures ---------------------------------------------------------------------
# A CI deploy that fails writes an ERROR entry to the log "sancho-deploy", for example:
#   gcloud logging write sancho-deploy "deploy of v1.2.3 failed: <run url>" --severity=ERROR

resource "google_project_iam_member" "deploy_log_writer" {
  for_each = local.alerts ? toset(var.deploy_log_writers) : toset([])
  project  = var.project_id
  role     = "roles/logging.logWriter"
  member   = each.value
}

# ---- Policies ------------------------------------------------------------------------------

locals {
  custom = "custom.googleapis.com/sancho/vm"
  user   = "logging.googleapis.com/user"

  # Metric thresholds. reducer/group_by are optional; period is the alignment window.
  threshold_alerts = local.alerts ? {
    vm_disk = {
      name     = "VM disk over 80%"
      severity = "CRITICAL"
      filter   = "metric.type=\"${local.custom}/disk_used_percent\" AND ${local.vm_label}"
      aligner  = "ALIGN_MEAN", period = 60, op = "COMPARISON_GT", value = 80, duration = 300
      reducer  = "REDUCE_MAX", group_by = ["metric.label.mount"]
      docs     = "A disk on the Sancho VM is over 80% full (mount label: `root` is /, `data` is /mnt/sancho with Postgres, ClickHouse and Caddy). At 100% Postgres and ClickHouse stop writing and ingest fails. Look: `${local.ssh} -- 'df -h / /mnt/sancho; sudo du -xh /mnt/sancho --max-depth=2 | sort -h | tail'`. root: free old images with `${local.ssh} -- sudo docker image prune -af --filter until=168h`. data: lower event retention, or grow the disk (`data_disk_size_gb` in terraform.tfvars, apply; the VM resizes the filesystem at its next boot, or run `sudo resize2fs /dev/disk/by-id/google-sancho-data`)."
    }
    vm_memory = {
      name     = "VM memory over 90%"
      severity = "WARNING"
      filter   = "metric.type=\"${local.custom}/memory_used_percent\" AND ${local.vm_label}"
      aligner  = "ALIGN_MEAN", period = 60, op = "COMPARISON_GT", value = 90, duration = 600
      reducer  = null, group_by = []
      docs     = "The Sancho VM has had under 10% memory free for 10 minutes; the kernel will soon kill a container (usually ClickHouse). See who uses it: `${local.ssh} -- sudo docker stats --no-stream`. Restart the biggest one with `${local.ssh} -- ${local.compose} restart <service>`; if it keeps happening, move to a bigger `machine_type`."
    }
    vm_cpu = {
      name     = "VM CPU over 90%"
      severity = "WARNING"
      filter   = "metric.type=\"compute.googleapis.com/instance/cpu/utilization\" AND ${local.vm_label}"
      aligner  = "ALIGN_MEAN", period = 300, op = "COMPARISON_GT", value = 0.9, duration = 900
      reducer  = null, group_by = []
      docs     = "The Sancho VM's CPU has been above 90% for 15 minutes; ingest and the UI slow down. See which container: `${local.ssh} -- sudo docker stats --no-stream`. Heavy ClickHouse merges after a burst of events settle by themselves; a container stuck at 100% for longer: `${local.ssh} -- ${local.compose} restart <service>`."
    }
    vm_checks = {
      name     = "Sancho check failing"
      severity = "CRITICAL"
      filter   = "metric.type=\"${local.custom}/check_ok\" AND ${local.vm_label}"
      aligner  = "ALIGN_MAX", period = 60, op = "COMPARISON_LT", value = 1, duration = 300
      reducer  = null, group_by = []
      docs     = "A part of Sancho on the VM has failed for 5 minutes (the check label names it). A container name (postgres, clickhouse, collector, monitor, exporter, web, caddy, ...): it is not running; see `${local.ssh} -- '${local.compose} ps -a; ${local.compose} logs --tail 50 <service>'` and start it with `${local.compose} up -d <service>`. `healthz`: https://<domain>/healthz does not answer ok on the VM itself (Caddy, its certificate or the monitor); see `${local.compose} logs --tail 50 caddy monitor`. `migrations`: a migrate job exited non-zero, so the last deploy did not finish; see `${local.compose} logs migrate`. `docker`: Docker does not answer; `sudo systemctl restart docker`. A service stopped on purpose: add its name to /mnt/sancho/monitoring-skip."
    }
    service_errors = {
      name     = "Service error logs"
      severity = "ERROR"
      filter   = "metric.type=\"${local.user}/sancho/service_errors\" AND resource.type=\"gce_instance\""
      aligner  = "ALIGN_SUM", period = 600, op = "COMPARISON_GT", value = 4, duration = 0
      reducer  = "REDUCE_SUM", group_by = []
      docs     = "collector, monitor, exporter or admin logged 5 or more ERROR lines in 10 minutes (they log nothing per request, so this is real). Logs Explorer: `logName=\"projects/${var.project_id}/logs/gcplogs-docker-driver\" jsonPayload.message:\"\\\"level\\\":\\\"ERROR\\\"\"`, or `${local.ssh} -- ${local.compose} logs --since 30m <service>`. Database errors usually mean Postgres or ClickHouse is down or full (see the check and disk alerts)."
    }
    web_5xx = {
      name     = "5xx responses"
      severity = "ERROR"
      filter   = "metric.type=\"${local.user}/sancho/web_5xx\" AND resource.type=\"gce_instance\""
      aligner  = "ALIGN_SUM", period = 300, op = "COMPARISON_GT", value = 2, duration = 0
      reducer  = "REDUCE_SUM", group_by = []
      docs     = "The web container answered 3 or more requests with a 5xx in 5 minutes (UI, /api, /mcp or /oauth): usually the monitor is down or failing. Logs Explorer: `logName=\"projects/${var.project_id}/logs/gcplogs-docker-driver\" jsonPayload.container.name=~\"sancho-web\" jsonPayload.message=~\"\\\" 5[0-9][0-9] \"`, then the monitor's logs: `${local.ssh} -- ${local.compose} logs --since 30m monitor`. A bad release: roll back with `SKIP_BUILD=1 VERSION=<previous version> deploy/gcp/deploy.sh`."
    }
    clickhouse_errors = {
      name     = "ClickHouse errors"
      severity = "ERROR"
      filter   = "metric.type=\"${local.user}/sancho/clickhouse_errors\" AND resource.type=\"gce_instance\""
      aligner  = "ALIGN_SUM", period = 600, op = "COMPARISON_GT", value = 4, duration = 0
      reducer  = "REDUCE_SUM", group_by = []
      docs     = "ClickHouse logged 5 or more <Error>/<Fatal> lines in 10 minutes: failed inserts lose events, failed queries break the dashboards. `${local.ssh} -- ${local.compose} logs --since 30m clickhouse | grep -E '<(Error|Fatal)>'`. NOT_ENOUGH_SPACE or 'Cannot reserve': the data disk is full. MEMORY_LIMIT_EXCEEDED: see the memory alert."
    }
    postgres_errors = {
      name     = "Postgres errors"
      severity = "ERROR"
      filter   = "metric.type=\"${local.user}/sancho/postgres_errors\" AND resource.type=\"gce_instance\""
      aligner  = "ALIGN_SUM", period = 600, op = "COMPARISON_GT", value = 4, duration = 0
      reducer  = "REDUCE_SUM", group_by = []
      docs     = "Postgres logged 5 or more ERROR lines in 10 minutes: statements from the monitor or admin are failing (sign-in, tokens, servers). `${local.ssh} -- ${local.compose} logs --since 30m postgres | grep -E 'ERROR|FATAL'`. A missing relation or column after a deploy: the migration did not run; check `${local.compose} logs migrate cloud-migrate`."
    }
    uptime = {
      name     = "Site down"
      severity = "CRITICAL"
      filter   = "metric.type=\"monitoring.googleapis.com/uptime_check/check_passed\" AND resource.type=\"uptime_url\""
      aligner  = "ALIGN_NEXT_OLDER", period = 1200, op = "COMPARISON_GT", value = 1, duration = 300
      reducer  = "REDUCE_COUNT_FALSE", group_by = ["resource.label.host"]
      docs     = "A public address (the host label) failed its check from two or more regions: ${join(", ", [for k, v in local.uptime : "https://${v.host}${v.path}"])}. Open it in a browser. The app and admin run on the VM behind Caddy: `${local.ssh} -- '${local.compose} ps; ${local.compose} logs --tail 50 caddy'`, and see the \"VM not reporting\" alert. A Cloudflare-hosted site: check its Worker in the Cloudflare dashboard."
    }
  } : {}

  # A log line that is a problem on its own: alert at once, at most once per 30 minutes.
  log_alerts = local.alerts ? {
    out_of_disk = {
      name   = "Out of disk"
      filter = "${local.vm_log} AND jsonPayload.message=~\"No space left on device|NOT_ENOUGH_SPACE|Cannot reserve .* space\""
      docs   = "A container on the Sancho VM could not write to disk: Postgres or ClickHouse stop accepting data. `${local.ssh} -- 'df -h / /mnt/sancho'`. Root disk: `sudo docker image prune -af --filter until=168h`. Data disk: grow it (`data_disk_size_gb`, apply, `sudo resize2fs /dev/disk/by-id/google-sancho-data`) and restart the stuck container: `${local.compose} restart postgres clickhouse`."
    }
    crash = {
      name   = "Service crashed"
      filter = "${local.vm_log} AND jsonPayload.container.name=~\"(^|/)sancho-(collector|monitor|exporter|admin|migrate|cloud-migrate)-\" AND jsonPayload.message=~\"^(panic: |fatal error: )\""
      docs   = "A Go service on the Sancho VM panicked (the container name says which); Docker restarts it, but the request in flight failed and a crash loop takes it down. Logs Explorer shows the stack trace in the following lines, or `${local.ssh} -- ${local.compose} logs --tail 100 <service>`. A crash right after a deploy: roll back with `SKIP_BUILD=1 VERSION=<previous version> deploy/gcp/deploy.sh`."
    }
    postgres_fatal = {
      name   = "Postgres FATAL or PANIC"
      filter = "${local.vm_log} AND jsonPayload.container.name=~\"(^|/)sancho-postgres-\" AND jsonPayload.message=~\"\\\\] (FATAL|PANIC): \" AND NOT jsonPayload.message=~\"the database system is (starting up|shutting down)|terminating connection due to administrator command\""
      docs   = "Postgres logged FATAL or PANIC: a connection was refused (password authentication failed, too many clients) or the server crashed. `${local.ssh} -- ${local.compose} logs --tail 100 postgres`. Password failures after a secret change: the .env in Secret Manager and the database disagree; redeploy with `SKIP_BUILD=1 VERSION=<current version> deploy/gcp/deploy.sh`."
    }
    migrate_failed = {
      name   = "Migration failed"
      filter = "${local.vm_log} AND jsonPayload.container.name=~\"(^|/)sancho-(cloud-)?migrate-\" AND jsonPayload.message=~\"level=ERROR|\\\"level\\\":\\\"ERROR\\\"\""
      docs   = "A database migration failed, so the deploy stopped before starting the new services. `${local.ssh} -- ${local.compose} logs migrate cloud-migrate`. Fix the migration and deploy again, or roll back with `SKIP_BUILD=1 VERSION=<previous version> deploy/gcp/deploy.sh` (only if the failed migration changed nothing)."
    }
    deploy_failed = {
      name   = "Deploy failed"
      filter = "logName=\"projects/${var.project_id}/logs/sancho-deploy\" AND severity>=ERROR"
      docs   = "A deploy failed (the log entry links the run). Open the run, fix the cause and re-run the failed jobs. Production keeps running the previous version until a deploy succeeds."
    }
  } : {}
}

resource "google_monitoring_alert_policy" "threshold" {
  for_each              = local.threshold_alerts
  display_name          = each.value.name
  combiner              = "OR"
  severity              = each.value.severity
  notification_channels = local.channels

  conditions {
    display_name = each.value.name
    condition_threshold {
      filter          = each.value.filter
      comparison      = each.value.op
      threshold_value = each.value.value
      duration        = "${each.value.duration}s"
      aggregations {
        alignment_period     = "${each.value.period}s"
        per_series_aligner   = each.value.aligner
        cross_series_reducer = each.value.reducer
        group_by_fields      = each.value.group_by
      }
      trigger {
        count = 1
      }
    }
  }

  alert_strategy {
    auto_close = "3600s"
  }

  documentation {
    content   = each.value.docs
    mime_type = "text/markdown"
  }

  depends_on = [
    google_monitoring_metric_descriptor.vm,
    google_monitoring_metric_descriptor.vm_check,
    google_logging_metric.alert,
    google_monitoring_uptime_check_config.site,
  ]
}

resource "google_monitoring_alert_policy" "vm_silent" {
  count                 = local.alerts ? 1 : 0
  display_name          = "VM not reporting"
  combiner              = "OR"
  severity              = "CRITICAL"
  notification_channels = local.channels

  conditions {
    display_name = "No health metrics from the Sancho VM for 10 minutes"
    condition_absent {
      filter   = "metric.type=\"${local.custom}/memory_used_percent\" AND ${local.vm_label}"
      duration = "600s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  alert_strategy {
    auto_close = "3600s"
  }

  documentation {
    content   = "The Sancho VM has sent no health metrics for 10 minutes: it is stopped or hung, or sancho-deployer is not running. Nothing is ingested or served while the VM is down. Check it: `gcloud compute instances describe ${var.name} --zone ${var.zone} --project ${var.project_id} --format='value(status)'` (start a stopped VM with `gcloud compute instances start ...`, reset a hung one with `gcloud compute instances reset ...`), then `${local.ssh} -- 'sudo systemctl status sancho-deployer; sudo journalctl -t sancho-deployer -n 50'`. Stopping the VM on purpose also raises this alert."
    mime_type = "text/markdown"
  }

  depends_on = [google_monitoring_metric_descriptor.vm]
}

resource "google_monitoring_alert_policy" "log" {
  for_each              = local.log_alerts
  display_name          = each.value.name
  combiner              = "OR"
  severity              = "CRITICAL"
  notification_channels = local.channels

  conditions {
    display_name = each.value.name
    condition_matched_log {
      filter = each.value.filter
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "1800s"
    }
    auto_close = "1800s"
  }

  documentation {
    content   = each.value.docs
    mime_type = "text/markdown"
  }
}
