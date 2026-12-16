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

See [ADR 0003](adr/0003-services-and-stack.md) for why the system is split this way. The
monitor serves `sancho.monitor.v1` and `sancho.account.v1`; nginx proxies `/api/` to it.

## Tenancy and accounts

Sancho is multi-tenant ([ADR 0006](adr/0006-tenancy.md)): **organizations** own MCP servers
(and through them tokens and events), retention and the BigQuery export. Users belong to
organizations with role `owner` or `member`. A self-hosted deployment has one organization,
which owners can rename; distributions may let signed-in users create more. Owners invite
members by e-mail address ([ADR 0009](adr/0009-organizations-and-invitations.md)).

```
request ──► Options.Middleware ──► Principal{user, org, role} in the context
              (engine: account.AdminAuth; distributions: their own sign-in first)
        ──► TenantInterceptor: server_id ∈ org?  ──► Options.Interceptors ──► handler (SQL scoped by org_id)
```

| Mode | Configured with | Who uses the API |
|---|---|---|
| Single-tenant (self-hosted) | `SANCHO_ADMIN_TOKEN` | Whoever has the admin token, in the default organization (or another one with `X-Sancho-Org`) |
| Open (local development) | nothing | Everyone, as operator |
| Distribution with sign-in | its own `Options.Middleware` | Users in their active organization; see [open-core.md](open-core.md) |

## Data flow

1. The SDK observes each MCP request/response pair and batches events (and an occasional
   catalog snapshot) into `ExportRequest`s — see [protocols.md](protocols.md).
2. The **collector** resolves the bearer token to a `server_id`, its organization and the
   organization's retention (Postgres, cached), stamps the retention into each row, validates
   and normalizes each event (bad events are rejected individually), and inserts the batch
   into ClickHouse with `async_insert=1, wait_for_async_insert=1`: the ack means the data is
   durable, while ClickHouse merges small batches into larger parts.
3. A **materialized view** aggregates every insert into `events_1m` (per minute × method,
   target, status, client name/version, protocol, transport, server version): counts, errors,
   duration sum, t-digest latency state, byte sums, and distinct-count (`uniq`) states of
   user and account ids ([ADR 0012](adr/0012-user-and-account-context.md)). Filters and
   splits by user or account are not in the rollup; those queries pre-aggregate raw events.
4. The **monitor** answers dashboards from `events_1m`, event lists / tool sequences / tool
   usability ([ADR 0013](adr/0013-tool-usability-metrics.md)) from `events`, and the live stream by polling `events` on `ingested_at` every second.
5. The **exporter** copies each organization's events (only its servers) to that
   organization's BigQuery table in `ingested_at` windows, with a checkpoint per organization.

## Sancho MCP server

The monitor also serves an MCP endpoint at `<public origin>/mcp` (nginx proxies `/mcp`,
`/oauth/` and `/.well-known/oauth-*`) with analytics and dashboard tools. It is its own OAuth
2.1 authorization server for MCP clients and delegates the sign-in step to the app's own
sign-in. Every authorization is bound to one organization: the sign-in returns an
`account.Principal`, its organization is stored with the code and tokens, and every MCP
request rebuilds the Principal (checking the membership again) before the tools call the
monitor API in-process with the same tenant check and interceptors as the UI. See
[mcp-server.md](mcp-server.md) and [ADR 0008](adr/0008-mcp-server.md).

Dashboards (`DashboardService`, Postgres `dashboards`, scoped by `org_id`) are widget lists
over the analytics RPCs, edited from the UI and from MCP tools.

## MCP server registration and tokens

- A server is registered with a **name** and optional **reference URL**; Sancho creates its
  id and a first token, shown once.
- Token format `sancho_<public_id 16>_<secret 52>` (base32). Postgres stores `public_id` and
  `sha256(secret)`; the collector compares in constant time.
- Multiple active tokens per server allow rotation; revocation takes effect when the
  collector's cache entry expires (≤ 60 s by default, `SANCHO_TOKEN_CACHE_TTL`).
- Tokens are write-only: they can send events but not read anything.
- Tokens can expire (`expires_at`) and a revocation can be scheduled (rotation with a grace
  period); the collector accepts a token until the earlier of the two and records
  `last_used_at` at most once a minute.
- The `sancho` CLI creates tokens and writes them straight to a pipe or a secret store
  (`sancho tokens create … | gcloud secrets versions add …`), so they never appear on screen
  ([cli.md](cli.md), [ADR 0021](adr/0021-command-line-client.md)).
- Agents use the Sancho MCP server (`register_server`, `create_ingest_token`, scope
  `servers:write`): it returns the `sancho tokens create` command, not the token; the web
  app's *Add MCP server* card has a prompt to paste into the agent working on the server's code.

## Storage

| Table | Engine | Key | Retention |
|---|---|---|---|
| `events` | ReplacingMergeTree(ingested_at) | `(server_id, timestamp, event_id)`, monthly partitions | TTL = row's `retention_days` (org setting, default 30 d) |
| `events_1m` | AggregatingMergeTree | `(server_id, minute, dims…)` | TTL = row's `retention_days` (org rollup setting, default 400 d) |
| `catalog_snapshots` | ReplacingMergeTree(time) | `(server_id, hash)` | TTL = row's `retention_days` (rollup setting) |
| `catalog_versions` | AggregatingMergeTree (min/max time, MV from `catalog_snapshots`) | `(server_id, hash)` | TTL = row's `retention_days` (rollup setting) |
| `feedback` | ReplacingMergeTree(ingested_at) | `(server_id, timestamp, feedback_id)` | TTL = row's `retention_days` (event setting); [ADR 0015](adr/0015-client-capabilities-and-feedback.md); agent survey answers in the same table ([ADR 0016](adr/0016-agent-companion-and-agent-surveys.md)) |

Retention is per organization ([ADR 0007](adr/0007-per-org-retention.md)): the collector
writes it into every row and the TTLs read that column. Owners change it in the UI
(`SettingsService.UpdateStorageSettings`, bounded by `Options.Limits` if a distribution sets it); the monitor stores it and
re-stamps the organization's existing rows with background `ALTER TABLE … UPDATE` mutations.

Postgres (control plane): `organizations`, `users`, `memberships`, `audit_log`,
`mcp_servers` (with `org_id`),
`ingest_tokens`, `org_bigquery_exports`, `companion_configs` (agent companion settings per server, ADR 0016), `experiments`,
`experiment_settings`, `org_research_settings` and `survey_library` (improvement experiments,
research sharing and the survey library, ADR 0023). (`storage_settings` and `bigquery_export` are the
pre-tenancy tables, kept unused so the previous release can still start after a rollback.)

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
`trace_id` (from `_meta.traceparent`). Session outcomes ([ADR 0014](adr/0014-session-outcomes.md)) also
group stdio calls without either key by server instance, split groups after an idle gap (30 min
by default) and classify each session as clean, struggling, abandoned or ongoing at query time.

## Security notes

- Set `SANCHO_ADMIN_TOKEN` (monitor): without it the API is open. Expose only `web` and
  `collector`; keep databases and `monitor` internal. Terminate TLS in front of both.
- Tenant isolation: every monitor RPC is scoped to the caller's active organization;
  other organizations' resources are reported as not found ([ADR 0006](adr/0006-tenancy.md)).
- Audit log of server, token and settings changes (`AccountService.ListAuditEvents`).
- `SANCHO_SECRET_KEY` encrypts BigQuery service-account keys (AES-256-GCM) with a key derived
  per organization (HKDF) and the organization id as associated data; monitor and exporter
  must share it. Keys are write-only in the API.
- Argument/result payloads are stored only if the SDK opts in, and are never exported.
- The collector caps body size (8 MiB), events per batch (1000), field lengths, attribute
  counts; timestamps must be within 7 days back / 1 hour ahead.
