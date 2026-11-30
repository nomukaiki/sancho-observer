# ADR 0003 — Independently deployable services and technology stack

- Status: **Accepted**
- Date: 2026-11-29

## Context
The owner wants collection, serving and UI to be independently deployable systems.

## Decision
Five deployables, each its own image, sharing only the databases and the protobuf contracts:

| Service | Language | Talks to | Notes |
|---|---|---|---|
| `collector` | Go | Postgres (read `ingest_tokens`), ClickHouse (write) | Stateless; scale horizontally. Token lookups cached (60 s positive, 10 s negative) and served stale if Postgres is down. |
| `monitor` | Go | Postgres (rw), ClickHouse (read + TTL DDL) | Monitor API for the UI. |
| `exporter` | Go | Postgres (config, checkpoint), ClickHouse (read), BigQuery | Periodic load jobs; Postgres advisory lock makes replicas safe. |
| `migrate` | Go | both | One-shot schema migrations; run before the others. |
| `web` | React + Vite, served by nginx | monitor (via `/api` proxy) | Static UI. |

- **Go** for services: small static binaries in distroless images, first-class
  ClickHouse/pgx/BigQuery/Connect libraries.
- **One Go module**, one Dockerfile with a build target per service. Independence is at the
  deployment level (separate images, configs and scaling), not separate repositories.
- **Live view** = the monitor polls ClickHouse on `ingested_at` (1 s). No message bus between
  collector and monitor, so either can be deployed, scaled or restarted alone. Latency is
  ~1–2 s. If that becomes a bottleneck, add NATS/Redis pub-sub from the collector.
- **BigQuery export** = load jobs over `ingested_at` windows with deterministic job ids
  (idempotent), free of streaming-insert costs.

## Consequences
- Services can be placed in different networks: only the collector needs to be reachable by
  MCP servers; monitor and web can stay internal.
- Shared database schema is a coupling point; `migrate` owns it and runs first.
