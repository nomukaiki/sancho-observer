# ADR 0026 — Storage usage: the size of the raw events a team keeps

- Status: **Proposed**
- Date: 2026-12-16

## Context
Teams want to know how much they store, how it grows and what it is made of, and a hosted
distribution wants to set a storage limit per team. Sancho stores events, not files, and
retention already ages them out (ADR 0007), so storage is naturally bounded by retention.
Until now there was no measure a team could see, or a distribution could check a limit
against.

## Decision
1. **One measure.** Storage is the **logical (uncompressed) size of each raw event row**,
   `byteSize(...)` over all of its stored columns, including captured arguments and results
   (when a server opts in) and attributes. It is computed once, at insert. Logical size is
   stable (it does not jump when parts merge or compress) and people can relate it to their
   payloads. Rollups (`events_1m`), catalog snapshots and survey answers are small and are
   not counted; the Usage page says so.
2. **Recorded per day.** ClickHouse `usage_daily` (migration 0009: `server_id`, UTC `day`,
   method `kind`, `client_name`, `events`, `bytes`, `payload_bytes`, `ignored_events`,
   `retention_days`) is filled by a materialized view on `events` and has the same per-row
   TTL as the events it measures, so a day's bytes leave when its events do. Retention
   changes re-stamp it with the other tables (`retention.Restamp`). Queries also drop rows
   past their retention before the TTL merge removes them, so totals follow retention
   exactly. The migration backfills from the events already stored, up to the moment the
   view was created.
3. **Duplicates.** `events` is a `ReplacingMergeTree`: an SDK retry can be stored twice until
   a merge removes the copy, and the view counts it twice. That is acceptable for a usage
   figure (it errs by a retry's size, and the copy is gone from `events` too after a merge).
4. **`UsageService.GetUsage`** (tenant-scoped by `org_id` in the handler, `analytics:read`
   for OAuth grants): storage now; growth over time (daily, weekly past 90 days); breakdowns
   by MCP server, by method (tool calls, resources, prompts, other), payloads versus
   metadata, and by age (7, 30, 90, 365 days: what a retention change would remove); and
   activity over a period (events per day with ignored ones, per server and per client,
   from the per-minute rollups, which are kept longer). `monitor.StoredBytes` gives a
   distribution the same total for its own checks.
5. **No limits in the engine.** `monitor.Options.StorageQuota(ctx, org)` returns a limit
   (bytes, label, detail line, used bytes when the limit is shared, a link, and a notice
   shown as a banner on every page); `GetCurrentUserResponse.storage_quota` carries it. The
   engine sets none and shows no meter without it.
6. **Enforcement is a distribution's, at ingest.** A distribution's `collector.Verifier` may
   set `Identity.Discard`: the collector then answers success (the SDK neither retries nor
   logs errors in the host server), stores nothing, and counts the events per day in
   `usage_daily.ignored_events`, which the Usage page shows. Nothing stored is deleted.
7. `retention.Purge` deletes a list of servers' rows from every server-keyed ClickHouse table,
   for distributions that delete teams (ADR 0025).

## Consequences
- 9 small rows per server, day, kind and client: negligible next to the events.
- Usage history goes back as far as the events kept; days whose events aged out are gone,
  by design.
- The Usage page is in the top navigation for everyone; self-hosted teams see their storage
  without a meter.
