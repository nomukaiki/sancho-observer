# Architecture

```
 MCP server process                    Sancho (each box is its own image)
┌────────────────────────┐   Connect   ┌───────────┐  async insert  ┌─────────────────────┐
│ MCP SDK                │  JSON/proto │ collector │───────────────►│ ClickHouse          │
│  └─ Sancho SDK         ├────────────►│  :8081    │                │  events             │
│     SANCHO_TOKEN       │  Bearer tok │           │◄──┐            │  events_1m (rollup) │
│     SANCHO_ENDPOINT    │             └───────────┘   │ tokens     │  catalog_snapshots  │
└────────────────────────┘                             │ (read)     └──────▲───────▲──────┘
                                                       │                   │ query │ read
┌─────────┐   /api/*   ┌─────────┐   Connect   ┌───────┴───┐               │       │
│ browser ├───────────►│  web    ├────────────►│  monitor  ├───────────────┘       │
└─────────┘            │  nginx  │             │  :8082    │                       │
                       │  :8080  │             └─────┬─────┘                ┌──────┴─────┐
                       └─────────┘                   │ rw                   │  exporter  ├──► BigQuery
                                                     ▼                      └──────┬─────┘   (load jobs)
                                               ┌──────────┐   config, checkpoint   │
                                               │ Postgres │◄───────────────────────┘
                                               └──────────┘
                       migrate (one-shot): applies both schemas, syncs TTLs
```

See [ADR 0003](adr/0003-services-and-stack.md) for why the system is split this way.

## Data flow

1. The SDK observes each MCP request/response pair and batches events (and an occasional
   catalog snapshot) into `ExportRequest`s — see [protocols.md](protocols.md).
2. The **collector** resolves the bearer token to a `server_id` (Postgres, cached), validates
   and normalizes each event (bad events are rejected individually), and inserts the batch
   into ClickHouse with `async_insert=1, wait_for_async_insert=1`: the ack means the data is
   durable, while ClickHouse merges small batches into larger parts.
3. A **materialized view** aggregates every insert into `events_1m` (per minute × method,
   target, status, client name/version, protocol, transport, server version): counts, errors,
   duration sum, t-digest latency state, byte sums.
4. The **monitor** answers dashboards from `events_1m`, event lists / tool sequences from
   `events`, and the live stream by polling `events` on `ingested_at` every second.
5. The **exporter** copies `events` to BigQuery in `ingested_at` windows.

## MCP server registration and tokens

- A server is registered with a **name** and optional **reference URL**; Sancho creates its
  id and a first token, shown once.
- Token format `sancho_<public_id 16>_<secret 52>` (base32). Postgres stores `public_id` and
  `sha256(secret)`; the collector compares in constant time.
- Multiple active tokens per server allow rotation; revocation takes effect when the
  collector's cache entry expires (≤ 60 s by default, `SANCHO_TOKEN_CACHE_TTL`).
- Tokens are write-only: they can send events but not read anything.

## Storage

| Table | Engine | Key | Retention |
|---|---|---|---|
| `events` | ReplacingMergeTree(ingested_at) | `(server_id, timestamp, event_id)`, monthly partitions | TTL = raw retention (default 30 d) |
| `events_1m` | AggregatingMergeTree | `(server_id, minute, dims…)` | TTL = rollup retention (default 400 d) |
| `catalog_snapshots` | ReplacingMergeTree(time) | `(server_id, hash)` | 400 d |

Retention is changed in the UI (`SettingsService.UpdateStorageSettings`), which issues
`ALTER TABLE … MODIFY TTL` and stores the values in Postgres; `migrate` re-applies them only
when they differ (changing a TTL rewrites parts).

Duplicates from SDK retries are collapsed in `events` during merges, but the rollup counts
them at insert time, so a retried batch slightly over-counts dashboards. Acceptable for
analytics; noted as future work.

## Event model

One row per completed request. Status values: `ok`, `tool_error` (`isError: true`),
`protocol_error` (JSON-RPC error), `input_required` (MRTR, MCP 2026-07-28), `cancelled`,
`timeout`. Errors = tool_error + protocol_error + timeout. Full field list:
`proto/sancho/collector/v1/collector.proto` and `pkg/migrations/clickhouse/0001_events.sql`.

Sessions: MCP 2026-07-28 has no protocol sessions, so tool sequences group calls by the
SDK-provided `session_key` (old `Mcp-Session-Id`, task handle, or SDK heuristic), else by
`trace_id` (from `_meta.traceparent`).

## Security notes

- Set `SANCHO_ADMIN_TOKEN` (monitor) — without it the API is open. Expose only `web` and
  `collector`; keep databases and `monitor` internal. Terminate TLS in front of both.
- `SANCHO_SECRET_KEY` encrypts the BigQuery service-account key (AES-256-GCM); monitor and
  exporter must share it. Keys are write-only in the API.
- Argument/result payloads are stored only if the SDK opts in, and are never exported.
- The collector caps body size (8 MiB), events per batch (1000), field lengths, attribute
  counts; timestamps must be within 7 days back / 1 hour ahead.
