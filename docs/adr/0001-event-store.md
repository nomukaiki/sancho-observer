# ADR 0001 — Event store

- Status: **Accepted**
- Date: 2026-11-21, revised 2026-11-29 (owner chose the ClickHouse + Postgres setup)

## Context
Sancho stores append-only MCP request events and serves time-window aggregations,
percentiles, per-agent breakdowns and tool-sequence analysis, with configurable retention.
It must run as a single-node Docker deployment and should avoid dependencies on a
commercial vendor. See [research 02](../research/02-storage.md), including the licensing section.

## Options considered
- **ClickHouse + Postgres** — ClickHouse is Apache 2.0, much faster on large aggregations,
  native TTL, built-in quantile/sequence functions. Second database to run; ClickHouse SQL.
- **PostgreSQL only** — permissive license, one container. Needs daily partitions,
  app-maintained rollups and histogram-based percentiles; ceiling at high volume.
- **TimescaleDB** — the useful features (compression, continuous aggregates) are under the
  source-available Tiger Data License, not open source.
- **Time-series databases** (InfluxDB 3, QuestDB, Prometheus…) — built for metrics, weak on
  per-event analytics and sequences; InfluxDB's long-range queries are commercial.
- **BigQuery** — proprietary, GCP-only, per-query cost, too slow/expensive for live dashboards.

## Decision
1. **ClickHouse** (single node, `clickhouse/clickhouse-server` 25.8 LTS) stores events
   (`events`, ReplacingMergeTree deduplicating on `event_id`), the per-minute rollup
   (`events_1m`, AggregatingMergeTree fed by a materialized view) and catalog snapshots.
2. **Postgres** stores the control plane: MCP servers, hashed ingest tokens, storage
   settings, BigQuery export configuration and checkpoint.
3. **BigQuery is an export sink**, written by periodic load jobs (ADR 0003).
4. Retention ("max date range") is ClickHouse table TTL, set from the settings UI
   (per organization since [ADR 0007](0007-per-org-retention.md)).

## Consequences
- Fast dashboards from the rollup; raw events for event lists, live view and sequences.
- Two databases to operate. Postgres alone is not a supported event store today; if a
  lighter profile is needed later, the queries live in `pkg/monitor` and
  `pkg/collector` and would need a second implementation.
- Writes use ClickHouse async inserts so many small SDK batches don't create many parts.
