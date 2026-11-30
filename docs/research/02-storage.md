# Research 02 — Event storage, real-time, and BigQuery export

## Workload profile

- Append-only events, one or two per MCP request (request+response collapsed into one row is
  preferred). Small servers: tens/day. Popular servers: millions/day.
- Queries are aggregations over time windows grouped by low-cardinality dimensions
  (server, tool, client, status) plus percentiles — classic OLAP.
- Retention is user-configurable ("max date range").
- Must run as a single `docker compose up` on one machine, but not fall over at scale.

## Options

| | ClickHouse (single node) | TimescaleDB (Postgres ext.) | Plain Postgres | DuckDB / SQLite |
|---|---|---|---|---|
| Aggregations over large event volumes | Excellent (columnar, vectorized) | Good with continuous aggregates; slower on wide scans | Fine up to tens of millions of rows/day if queries hit rollups (see below) | DuckDB fast but single-writer, embedded |
| Ingest | Best in large batches; async inserts for small ones | Good with small batches | OK | Single writer |
| Compression | Very high by default | Good (columnar compression on chunks) | None | Good (DuckDB) |
| Retention | `TTL` on table (per-row expressions supported) | `add_retention_policy` | Drop daily partitions | Manual |
| Percentiles, funnels, sequences | Built-in (`quantiles`, `windowFunnel`, `sequenceMatch`, arrays) | SQL + hyperfunctions | SQL | SQL |
| Ops footprint | One container; Keeper only needed for replication | One container, also serves as the app DB | One container | No container |
| Used by similar products | Langfuse, PostHog, SigNoz, Plausible | Many IoT/metrics products | — | Local-first tools |

Notes: most published comparisons are vendor-written; TimescaleDB claims to win on small-batch
real-time benchmarks (RTABench) while ClickHouse wins big aggregations (ClickBench). The common
"ClickHouse needs ZooKeeper" objection applies to replicated clusters, not a single node.

Sources: [Tinybird: ClickHouse vs TimescaleDB](https://www.tinybird.co/blog/clickhouse-vs-timescaledb),
[temps.sh comparison](https://temps.sh/blog/timescaledb-vs-clickhouse-devops-mind.md),
[Elestio: ClickHouse vs TimescaleDB vs InfluxDB](https://blog.elest.io/clickhouse-vs-timescaledb-vs-influxdb-picking-the-right-analytics-database-for-your-self-hosted-stack/).

### Time-series databases

Sancho's data is **events** (one row per MCP call, with high-cardinality fields like trace id,
tool name, client version, error message) queried for counts, percentiles, breakdowns and
*sequences* — not periodic numeric samples. Time-series databases are built for the latter.

| | License | Fit for Sancho |
|---|---|---|
| **InfluxDB 3 Core** | MIT/Apache 2.0 | Documented ~72 h limit per query in Core (community reports of this loosening; unclear). Longer ranges, compaction and history are **Enterprise (commercial)**. Open-core lock-in risk; weak for joins/sequences. Rejected. |
| **InfluxDB 1.x/2.x** | MIT | Legacy line; tag cardinality limits, Flux/InfluxQL rather than SQL. Rejected. |
| **Prometheus / VictoriaMetrics** | Apache 2.0 | Metrics only (pre-aggregated samples, no per-event rows). Could *receive* Sancho's counters for alerting, not be the store. |
| **QuestDB** | Apache 2.0 | Fast SQL time-series, handles cardinality; HA/replication, TLS, RBAC are Enterprise. Weaker on general analytics (funnels/sequences). Viable but no advantage over Postgres → ClickHouse path. |
| **GreptimeDB** | Apache 2.0 | Metrics + logs + events, SQL, accepts OTLP natively. Interesting; younger project, smaller ecosystem. Watch list. |

Conclusion: a TSDB would serve the live charts but not the MCP analytics (which agents, tool
sequences, unused tools) without bolting on a second store. Postgres (v1) → optional
ClickHouse covers both with one model. Sancho can still *export* metrics in Prometheus/OTLP
format for teams that want alerts in their existing stack.

Sources: [InfluxDB 3 Core query docs](https://docs.influxdata.com/influxdb3/core/get-started/query/),
[InfluxData: 72-hour limitation update](https://community.influxdata.com/t/announcing-influxdb-3-enterprise-free-for-at-home-use-and-an-update-on-influxdb-3-core-s-72-hour-limitation/56109),
[InfluxDB 3 OSS under MIT/Apache 2](https://community.influxdata.com/t/influxdb-3-open-source-now-in-public-alpha-under-mit-apache-2-license/55208),
[QuestDB README](https://raw.githubusercontent.com/questdb/questdb/master/README.md),
[DB-Engines: GreptimeDB vs InfluxDB vs QuestDB](https://db-engines.com/en/system/GreptimeDB%3BInfluxDB%3BQuestDB).

## Licensing and lock-in

| | License | Commercial dependency? |
|---|---|---|
| **PostgreSQL** | PostgreSQL License (permissive) | None. |
| **ClickHouse** | Apache 2.0 for the server we'd run | None to self-host. ClickHouse Inc. keeps some features Cloud-only (SharedMergeTree, which matters for replicated clusters, not a single node). The lock-in risk is its SQL dialect and functions, not the license. |
| **TimescaleDB** | Two editions. *Apache 2 edition* lacks compression, continuous aggregates and the newer features. *Community edition* (the default image) is under the **Tiger Data License (TSL)**: free to self-host and embed, but you may not offer TimescaleDB itself as a hosted database service. | Source-available, not OSI open source. The features that make it better than plain Postgres for us are exactly the TSL ones. Fine for Sancho's use, but a stricter license than ClickHouse's. |
| **BigQuery** | Proprietary Google Cloud service | Yes: GCP account, pay per data scanned/stored, cannot be self-hosted. Query latency of ~1 s+ and per-query cost make it a poor fit for a live dashboard polling every few seconds. |

Sources: [Altinity: ClickHouse is Apache 2.0](https://altinity.com/blog/clickhouse-is-apache-2-0),
[Altinity: is ClickHouse moving away from open source?](https://altinity.com/blog/is-clickhouse-moving-away-from-open-source),
[ClickHouse Cloud compatibility](https://clickhouse.com/docs/products/cloud/guides/cloud-compatibility.md),
[TimescaleDB editions](https://www.tigerdata.com/docs/about/latest/timescaledb-editions),
[Tiger Data licenses](https://www.tigerdata.com/legal/licenses).

### Plain Postgres for events: how far it goes

Postgres alone can cover v1 if we design for it:

- **Daily native partitions** on `timestamp`. Retention ("max date range") = `DROP` old
  partitions — instant, no vacuum churn. Partitions are created ahead by the app (no extension).
- **BRIN index** on `timestamp`, btree on `(server_id, timestamp)`.
- **App-maintained rollup tables** (per minute / per day per
  `(server_id, method, target, client_name, status)`) filled by the ingest service as it
  writes, so dashboards never scan raw events.
- **Latency percentiles from histograms**: store bucket counts (the OTel MCP buckets
  `0.01…300 s`) in the rollups. Buckets add up across time and dimensions, so p50/p95/p99 over
  any range are cheap. Exact percentiles only over raw data for short ranges.
- **Sequences** (tool A → tool B) with window functions (`lag`) over a trace/session, on short
  ranges, or precomputed as transition counts per day.

Realistic ceiling on one modest machine: tens of millions of events per day ingested is fine,
interactive queries stay fast as long as they hit rollups. Beyond that, a columnar store wins.

> **Decision (2026-11-29):** the owner chose ClickHouse + Postgres — see
> [ADR 0001](../adr/0001-event-store.md). The Postgres-only analysis below is kept for reference.

## Recommendation at the time (superseded)

1. **v1: PostgreSQL only** — events, rollups and control plane in one database. One container,
   permissive license, no extension. Most self-hosted users will never outgrow it.
2. **Event store behind an internal interface** (`write(events)`, `query(aggregation spec)`), so
   adding a backend doesn't touch the SDK, ingest or UI.
3. **Later, optional ClickHouse backend** (Apache 2.0) for high-volume installs.
4. **BigQuery as an export sink** (see below), and optionally later as a read backend for teams
   that want to keep everything in GCP — accepting the cost and latency.
5. **TimescaleDB: not chosen.** Its benefit over plain Postgres comes from TSL-licensed
   features; if we outgrow Postgres we'd rather go fully columnar (ClickHouse).

## Real-time monitoring

ClickHouse is not a pub/sub. Real-time path:

```
SDK -> ingest API -> (1) in-memory fan-out -> SSE/WebSocket -> web app live view
                  -> (2) buffered batch insert (every ~1 s / N rows) -> event store (Postgres)
```

- Live feed = in-process broadcast from the ingest service, filtered by server id. No extra
  infra for single-node.
- Live charts = query per-minute materialized view every few seconds, plus the live counter.
- Scaling past one ingest replica: add Redis/NATS for fan-out, or Kafka/Redpanda if durability
  between ingest and storage becomes important. Not needed for v1.

## BigQuery export

User uploads a GCP service account JSON key in the web app and picks project/dataset/table.

Two mechanisms:

| | Batch load jobs (from Sancho, periodic) | Storage Write API (`_default` stream) |
|---|---|---|
| Cost | Load jobs are free (shared slot pool) | Billed per GB ingested |
| Latency | Minutes (export interval) | Seconds; rows visible immediately on append |
| Semantics | Exactly-once per batch with a checkpoint | At-least-once on default stream (dedupe on `event_id`) |
| Complexity | Low: export window → NDJSON/Parquet → load | Medium: gRPC client, protobuf/JSON writer |

**Proposal:** v1 does **periodic batch export** (configurable interval, default 5–15 min)
driven by a checkpoint (`last_exported_ingested_at`) stored in Postgres, reading from
the event store. Streaming via Storage Write API can come later as a "real-time" option.

Required service-account permissions: `bigquery.dataEditor` on the dataset (for
`bigquery.tables.updateData`) and `bigquery.jobUser` on the project (to run load jobs).
Partition the BigQuery table by event day, cluster by `server_id, method, target`.

The service account key is a secret: encrypt at rest with a key from the `SANCHO_SECRET_KEY`
env var; never return it from the API after upload.

Sources: [Storage Write API intro](https://docs.cloud.google.com/bigquery/docs/write-api),
[Streaming with the Storage Write API](https://docs.cloud.google.com/bigquery/docs/write-api-streaming).
