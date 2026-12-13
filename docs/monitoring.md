# Monitoring and alerts (GCP)

Everything is in `deploy/gcp/terraform/alerts.tf` and off by default. Turn it on in
`terraform.tfvars`:

```hcl
enable_alerts       = true
alert_email         = "you@example.com"   # email channel ("" = none)
alert_push          = true                # phone push through ntfy.sh (default)
alert_slack_channel = "alerts"            # optional, see Slack below
uptime_checks = {                         # optional extra public addresses
  site = { host = "example.com", path = "/" }
}
deploy_log_writers = ["serviceAccount:ci@<project>.iam.gserviceaccount.com"]   # optional
```

Every alert's message says what it means and the commands to fix it; it arrives by email,
phone push and Slack. See [ADR 0020](adr/0020-gcp-monitoring.md) for why it is built this way.

## Getting the phone push

1. Install the free **ntfy** app (iOS or Android).
2. `terraform -chdir=deploy/gcp/terraform output -raw alert_push_topic`
3. In the app, subscribe to that topic on the default server (ntfy.sh).

The topic name is the only key to it, so keep it private. Open alerts arrive at high
priority, "resolved" ones quietly. Test it: `curl -d "test" https://ntfy.sh/<topic>`.

## Slack

Google's Slack channel needs a one-time sign-in to your workspace, so create it in the Cloud
Console: Monitoring > Alerting > Edit notification channels > Slack > Add new, authorize,
pick the Slack channel, and give it a display name. Set `alert_slack_channel` to that display
name; Terraform finds it by name.

## What is watched

| Alert | Fires when | Source |
|---|---|---|
| VM disk over 80% | 5 min above 80%, per disk (`root` /, `data` /mnt/sancho) | deployer metric |
| Out of disk | any "No space left on device", ClickHouse NOT_ENOUGH_SPACE or "Cannot reserve ... space" line | container logs |
| VM memory over 90% | 10 min above 90% | deployer metric |
| VM CPU over 90% | 15 min above 90% | Compute Engine |
| VM not reporting | no metrics for 10 min (VM stopped or hung, deployer down) | deployer metric |
| Sancho check failing | 5 min failing: a container not running, `healthz`, `migrations`, `docker` | deployer metric |
| Service crashed | any `panic: ` or `fatal error: ` line from collector, monitor, exporter, admin, migrate | container logs |
| Service error logs | 5+ `"level":"ERROR"` lines in 10 min from collector, monitor, exporter, admin | container logs |
| 5xx responses | 3+ responses with a 5xx in 5 min from nginx (UI, `/api`, `/mcp`, `/oauth`) | web container logs |
| Postgres FATAL or PANIC | any, except "the database system is starting up / shutting down" | postgres logs |
| Postgres errors | 5+ `ERROR:` lines in 10 min | postgres logs |
| ClickHouse errors | 5+ `<Error>` or `<Fatal>` lines in 10 min | clickhouse logs |
| Migration failed | any `level=ERROR` line from a migrate job | migrate logs |
| Site down | 2+ of 3 regions fail (every 5 min): `https://<domain>/healthz` and each `uptime_checks` entry | Uptime checks |
| Deploy failed | an ERROR entry in the log `sancho-deploy` (written by your CI's deploy job) | Cloud Logging |

Log-line alerts (Out of disk, Service crashed, Postgres FATAL, Migration failed, Deploy failed)
notify at once and then at most once per 30 minutes. The others are counts over a window or
metric thresholds; they close by themselves once healthy again and say so.

Not alerted on: request latency (`/mcp` and the live view keep streams open for minutes, so
latency says nothing; the uptime checks' 10 s timeout covers a slow server), and Postgres
`ERROR` lines one at a time (a few failed statements can be normal).

## Where the signals come from

The VM has no Ops Agent. `sancho-deployer` (`deploy/gcp/vm/sancho-deployer.sh`) writes every
minute:

- `custom.googleapis.com/sancho/vm/disk_used_percent{mount=root|data}` and `memory_used_percent`
- `custom.googleapis.com/sancho/vm/check_ok{check=...}`: 1 passes, 0 fails
  - one per long-running container of the `sancho` Compose project (postgres, clickhouse,
    collector, monitor, exporter, web, caddy, and any a distribution adds)
  - `healthz`: `https://<domain>/healthz`, asked on the VM itself, answers `"status":"ok"`
    (Caddy runs, its certificate is valid, the monitor answers)
  - `migrations`: the one-shot migrate jobs exited 0
  - `docker`: only reported (as 0) when Docker can't be asked

A service listed in `/mnt/sancho/monitoring-skip` (one Compose service name per line) was
stopped on purpose and reports no check. Stopping the whole VM does raise "VM not reporting".

Container output goes to Cloud Logging through Docker's `gcplogs` driver (log
`gcplogs-docker-driver`, the line in `jsonPayload.message`, the container in
`jsonPayload.container.name`), from the first deploy after the deployer was updated. `docker
logs` keeps working (Docker's local cache). Set the instance metadata key
`sancho-cloud-logging` to `FALSE` to keep logs on the VM only; the log alerts then stay quiet.

The CI "Deploy failed" entry, for example from GitHub Actions:

```sh
gcloud logging write sancho-deploy "Deploy of $TAG failed: $RUN_URL" --severity=ERROR --project=<project>
```

The members in `deploy_log_writers` get `roles/logging.logWriter` for that.

## Applying

Create the alerts first, then update the VM, so "VM not reporting" starts from data that flows:

```sh
cd deploy/gcp/terraform
terraform apply -target=...        # only the new alert resources (see `terraform plan`)
terraform apply                    # the VM's startup script with the new deployer
gcloud compute ssh sancho --tunnel-through-iap -- sudo google_metadata_script_runner startup
deploy/gcp/deploy.sh               # next deploy: container logs go to Cloud Logging
```

Re-running the startup script restarts only the deployer; the containers keep running.
Turn everything off with `enable_alerts = false`.
