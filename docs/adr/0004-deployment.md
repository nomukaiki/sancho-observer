# ADR 0004 — Deployment model: portable Compose host, cloud-specific provisioning

- Status: **Accepted**
- Date: 2026-11-29

## Context
First production deployment goes to a dedicated GCP project, but Sancho must also run on
other clouds and on-premises. Volumes are modest at first; operations should stay simple.

## Decision
1. The unit of deployment is **one Linux host running the Compose stack** with a
   production overlay (`deploy/compose/compose.prod.yaml`): Caddy terminates TLS for a single
   origin and routes the collector protocol by path; all state lives under `SANCHO_DATA_DIR`
   on a persistent disk. This is identical on every provider.
2. Cloud-neutral helpers live in `deploy/vm/` (install Docker, generate secrets).
3. Provider-specific automation lives in `deploy/<provider>/`. GCP (`deploy/gcp/`): Terraform
   for project resources, Cloud Build → Artifact Registry for images, a GCS release bundle,
   Secret Manager for the `.env`, and a metadata-driven deployer agent on the VM.
4. Deploys are pull-based on the VM (no inbound SSH needed): the operator publishes a version,
   the VM fetches and applies it and reports status through guest attributes.

## Consequences
- Moving clouds means rewriting only provisioning (VM, disk, registry, secret store); the
  runtime and its configuration don't change.
- Single host = vertical scaling and a short outage on host maintenance. When needed, the
  next steps are managed databases (Cloud SQL / ClickHouse Cloud) and running the stateless
  services (collector, monitor, web) on a container platform such as Cloud Run or Kubernetes.
