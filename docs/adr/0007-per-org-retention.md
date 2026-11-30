# ADR 0007 — Per-organization retention with a per-row TTL column

- Status: **Accepted** (amends ADR 0001 decision 4)
- Date: 2026-11-29

## Context
Retention was a table-wide ClickHouse TTL set from the UI. With many organizations sharing
the tables (ADR 0006), each needs its own retention.

## Options considered
- **Per-row retention column driving the TTL** — the collector stamps each row with its
  organization's retention; `TTL toDateTime(timestamp) + toIntervalDay(retention_days)`.
- **Plan-based global maximum + query-time filtering** — one table TTL at the largest plan,
  hide older data per organization at query time. Data is kept longer than the customer
  asked; deletion promises can't be made.
- **Table per organization** — exact, but thousands of tables and materialized views in one
  ClickHouse; schema changes fan out.
- **Scheduled `ALTER TABLE … DELETE` per organization** — mutation per org per day; heavy.

## Decision
Per-row column. `events.retention_days`, `events.rollup_retention_days`,
`events_1m.retention_days` (`SimpleAggregateFunction(max, UInt16)`, filled by the
materialized view) and `catalog_snapshots.retention_days`; each table's TTL reads its column.
- The collector resolves the token to its organization (cached ≤ 60 s) and writes the
  organization's values, clamped to 1..3650.
- Changing retention (owners, within the organization's maximum) updates
  `organizations` and submits `ALTER TABLE … UPDATE retention_days = …` mutations for the
  organization's servers, so stored data follows the new setting; ClickHouse drops expired
  rows on its next TTL merge.
- The maximum is 3650 days unless a distribution bounds it per organization with
  `monitor.Options.Limits` (for example by plan).
- Migration: existing rows get the old defaults (30/400) from the column default; `migrate`
  re-stamps organizations whose stored retention differs when it applies ClickHouse 0002.

## Consequences
- 2 + 2 bytes per raw row (compresses to almost nothing: one value per organization).
- Retention changes cost a mutation over the parts holding that organization's rows.
  Deployments with untrusted owners should rate-limit `UpdateStorageSettings` (an
  interceptor in `monitor.Options.Interceptors`).
- Deletion is not instant after a reduction: expect up to a few hours (TTL merge interval),
  as before.
