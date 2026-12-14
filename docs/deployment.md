# Deployment

Sancho deploys the same way everywhere: **one Linux host running the Docker Compose stack**
(`compose.yaml` + `deploy/compose/compose.prod.yaml`). Cloud-specific code only provisions
the host and its surroundings. GCP is automated in `deploy/gcp/`; other clouds use the
portable steps below.

```
                       https://<domain>
 MCP servers ─────────────┐   ┌──────────────── people (web UI)
                          ▼   ▼
                    ┌──────────────┐  /sancho.collector.v1.*  ┌───────────┐
                    │ caddy :443   ├─────────────────────────►│ collector │
                    │ (Let's       │  everything else         ├───────────┤
                    │  Encrypt)    ├─────────────────────────►│ web ─► monitor
                    └──────────────┘                          ├───────────┤
                                                              │ exporter  │
   SANCHO_DATA_DIR (persistent disk): postgres/ clickhouse/   │ migrate   │
   caddy/ .env                                                └───────────┘
```

- One public origin: SDKs use `SANCHO_ENDPOINT=https://<domain>`; the UI is at the same URL.
- Only ports 80 and 443 are public. Databases and the monitor API stay on the Docker network.
- All state is under `SANCHO_DATA_DIR`; back up that disk (and the `.env`, which holds the secrets).

## Any cloud or server (portable)

Needs: a Debian/Ubuntu VM with ≥ 2 vCPU / 8 GB RAM, a persistent disk mounted at e.g.
`/srv/sancho`, ports 80/443 open, and a DNS name pointing at it.

```bash
git clone https://github.com/nomukaiki/sancho-observer.git /opt/sancho/src && cd /opt/sancho/src
sudo deploy/vm/install-docker.sh
sudo SANCHO_DATA_DIR=/srv/sancho SANCHO_DOMAIN=sancho.example.com deploy/vm/init-env.sh
sudo docker compose -f compose.yaml -f deploy/compose/compose.prod.yaml \
  --env-file /srv/sancho/.env up -d --build
sudo grep SANCHO_ADMIN_TOKEN /srv/sancho/.env      # sign-in token for the web UI
```

Upgrade: `git pull`, then the same `docker compose ... up -d --build`. To see which version
runs, open `https://<domain>/healthz` (`{"status":"ok","version":…,"commit":…}`; the web UI shows
the same version, faintly, in the bottom right corner). Built from source it reports what
`SANCHO_BUILD_VERSION` / `SANCHO_BUILD_COMMIT` were set to (`dev` otherwise); `deploy/gcp/deploy.sh`
sets both.
To use prebuilt images instead of building on the host, set `SANCHO_IMAGE_PREFIX`
(registry path) and `SANCHO_VERSION` (tag), `docker compose ... pull`, then `up -d`.

| Need | GCP (automated) | AWS | Azure | Others (Hetzner, OVH, bare metal) |
|---|---|---|---|---|
| Host | Compute Engine VM | EC2 | Virtual Machine | VM / server |
| Data disk | Persistent Disk + snapshot schedule | EBS + Data Lifecycle Manager | Managed Disk + Backup | Volume / RAID + backups |
| Image registry | Artifact Registry | ECR | ACR | GHCR or build on host |
| Secrets | Secret Manager | Secrets Manager / SSM | Key Vault | `.env` on the data disk |
| Release bundle | GCS bucket | S3 | Blob Storage | `git pull` |
| BigQuery export | built-in (service account key in Settings) | same | same | same |

Managed databases are possible later (Cloud SQL/RDS for Postgres, ClickHouse Cloud for
events) by pointing `SANCHO_POSTGRES_URL` / `SANCHO_CLICKHOUSE_URL` at them and dropping the
`postgres` / `clickhouse` services.

## Organizations

Every MCP server, token, retention setting and BigQuery export belongs to an organization
([ADR 0006](adr/0006-tenancy.md)). A fresh or upgraded deployment has one, the default
organization, which holds all existing data. The operator (admin token) works there, or in
another organization named by the `X-Sancho-Org: <organization id>` header on API calls.
Retention is per organization ([ADR 0007](adr/0007-per-org-retention.md)); upgrading keeps
the retention configured before.

`SANCHO_TRUSTED_PROXY_HOPS` (monitor, default `0`; `1` in the production overlay, for Caddy)
is the number of proxies in front of nginx that append to `X-Forwarded-For`, so the audit log
records the real client address.

## GCP (automated)

`deploy/gcp/` provisions a dedicated project with Terraform and deploys with Cloud Build:

| Piece | What it does |
|---|---|
| `bootstrap-project.sh` | Creates the project (or uses an existing one), links billing, enables base APIs, creates the versioned Terraform state bucket, runs `terraform init`. |
| `terraform/` | VPC + firewall (80/443 public, 22 via IAP only), static IP, e2-standard-2 VM (Debian 12, Shielded VM, OS Login), 50 GB data disk with daily snapshots, Artifact Registry, releases bucket, Secret Manager secret, least-privilege service accounts for the VM and for Cloud Build. |
| `cloudbuild.yaml` | Builds the five images into Artifact Registry and uploads the release bundle (compose files + configs). |
| `vm/sancho-deployer.sh` | systemd agent on the VM: watches instance metadata and redeploys when `sancho-version` or `sancho-deploy-id` changes; downloads the bundle, loads secrets from Secret Manager (generating them on first run), pulls images, `docker compose up`, reports `deployed <version> id=<deploy-id>` to guest attribute `sancho/status`. Every rollout re-reads the domain and the `.env` secret; `compose up -d` recreates the containers whose config changed. |
| `deploy.sh` | Cloud Build, then sets `sancho-version` and a fresh `sancho-deploy-id` and waits for the VM to report that rollout. |

No SSH is needed to deploy, and secrets never enter Terraform state.

### First deployment

Requirements: `gcloud` authenticated as a user who can create projects and use a billing
account (or an existing project where you are Owner), Terraform ≥ 1.9.

```bash
# existing project (add CREATE_PROJECT=1 BILLING_ACCOUNT=... to create one as a user)
PROJECT_ID=sancho-prod-xxxx REGION=europe-west1 deploy/gcp/bootstrap-project.sh
terraform -chdir=deploy/gcp/terraform apply
deploy/gcp/deploy.sh
eval "$(terraform -chdir=deploy/gcp/terraform output -raw admin_token_command)"   # sign-in token
terraform -chdir=deploy/gcp/terraform output -raw url
```

Without a `domain` variable the URL is `https://<ip-with-dashes>.sslip.io` (a wildcard DNS
service), which is enough for Let's Encrypt. For a real name, create an A record to
`public_ip`, set `domain` in `terraform.tfvars`, `terraform apply`, then `deploy.sh` again.

### Operations

| Task | Command |
|---|---|
| Deploy current commit | `deploy/gcp/deploy.sh` |
| Roll back | `SKIP_BUILD=1 VERSION=<older version> deploy/gcp/deploy.sh` |
| Apply a new domain or `.env` secret version without a new build | `SKIP_BUILD=1 VERSION=<current version> deploy/gcp/deploy.sh` |
| Update the deployer agent itself | `terraform apply`, then `gcloud compute instances reset sancho --zone <zone>` (the startup script installs the agent) |
| Deployer logs | `gcloud compute ssh sancho --zone <zone> --tunnel-through-iap -- journalctl -t sancho-deployer -n 100` (it logs through systemd-cat, so `-u` misses lines) |
| Container logs | `… -- sudo docker compose -p sancho logs --tail 100 collector` |
| Status | `gcloud compute instances get-guest-attributes sancho --zone <zone> --query-path=sancho/status` |
| Bigger VM / disk | change `machine_type` / `data_disk_size_gb`, `terraform apply` (VM restarts; disk grows online) |

### Secrets kept in another project

A value in the `.env` secret can point to a secret in another Google Cloud project instead of
holding it:

```
SANCHO_SOME_TOKEN=sm://projects/<project number>/secrets/<secret id>/versions/latest
```

On every rollout the deployer reads it as the `sancho-secrets` service account
(`terraform output secrets_service_account`), which the VM impersonates and which has no
roles of its own. In the project that owns the secret, grant that account
`roles/secretmanager.secretAccessor` on the secret:

```bash
gcloud secrets add-iam-policy-binding <secret id> --project <other project> \
  --member serviceAccount:sancho-secrets@<project>.iam.gserviceaccount.com \
  --role roles/secretmanager.secretAccessor
```

Then redeploy (`SKIP_BUILD=1 VERSION=<current version> deploy/gcp/deploy.sh`). The resolved
value is written only to the VM's `.env` cache, never back to Secret Manager. A reference the
deployer cannot read fails the rollout, which keeps the running version.

Alerts (email, phone push, Slack) and uptime checks: [monitoring.md](monitoring.md).

Approximate cost at list prices: e2-standard-2 ≈ $50/month, 50 GB pd-balanced ≈ $5,
static IP ≈ $3, snapshots and storage a few dollars; Cloud Build within the free tier for
occasional deploys.
