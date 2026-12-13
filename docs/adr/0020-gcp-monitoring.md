# ADR 0020 — Monitoring and alerts for the GCP deployment

- Status: **Accepted**
- Date: 2026-12-13

## Context
The GCP deployment (one VM running the Compose stack) had no alerts: a full disk, a stopped
container or a failed deploy was noticed only when someone opened the UI. The VM has no Ops
Agent, and the containers logged to Docker's local json-file driver, so nothing about the
stack reached Cloud Logging or Cloud Monitoring.

## Decision
1. **Opt-in Terraform** (`deploy/gcp/terraform/alerts.tf`, `enable_alerts`): alert policies,
   uptime checks from three regions (alert when two fail), log-based metrics, and notification
   channels: email, an ntfy.sh phone push (random topic, output by Terraform; ntfy fills the
   title, message and priority from the alert), and an optional Slack channel created once in
   the Cloud Console (it needs a Slack sign-in) and found by display name.
2. **No new agent on the VM.** The deployer, which already runs as a systemd service, writes
   disk, memory and one 1/0 check per container (plus `healthz`, `migrations`, `docker`) as
   custom metrics every minute. A missing-data alert covers a stopped or hung VM.
3. **Container logs to Cloud Logging** through Docker's `gcplogs` driver, set by the deployer
   in a generated Compose overlay (GCP-only; `deploy/compose/` stays cloud-neutral). Opt out
   with instance metadata `sancho-cloud-logging=FALSE`.
4. **Alerts are actionable**: every policy's documentation says what it means and the exact
   commands to fix it. Lines that are always a problem (out of disk, a Go panic, Postgres
   FATAL/PANIC, a failed migration, a failed CI deploy) alert at once, at most every 30 min;
   the rest are counts over a window. No latency alerts (`/mcp` and the live view stream).
5. **Deploy failures** come from CI: the deploy job writes an ERROR entry to the log
   `sancho-deploy`; `deploy_log_writers` grants that.

## Consequences
- Other clouds can follow the same shape with their own monitoring; nothing here is required
  to run Sancho.
- Cloud Logging volume is small (the Go services log nothing per request; nginx logs one line
  per request), well inside the free allowance for a single VM.
- Updating the deployer needs `terraform apply` plus a re-run of the startup script (or a
  reboot); container logs switch to Cloud Logging at the next deploy.
