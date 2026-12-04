-- Tool usability (ADR 0013): when each catalog version was first and last seen.
-- catalog_snapshots keeps one row per (server, hash) whose `time` moves to the latest re-send
-- (SDKs send the catalog again at every start-up), so it cannot tell when a version appeared.
-- This rollup keeps the earliest and latest time per hash; the change timeline orders versions
-- by first_seen. It uses the rollup retention, like catalog_snapshots.
CREATE TABLE IF NOT EXISTS catalog_versions
(
    server_id       UUID,
    hash            String,
    first_seen      SimpleAggregateFunction(min, DateTime64(3, 'UTC')),
    last_seen       SimpleAggregateFunction(max, DateTime64(3, 'UTC')),
    retention_days  SimpleAggregateFunction(max, UInt16) DEFAULT 400
)
ENGINE = AggregatingMergeTree
ORDER BY (server_id, hash)
TTL toDateTime(last_seen) + toIntervalDay(retention_days);

CREATE MATERIALIZED VIEW IF NOT EXISTS catalog_versions_mv TO catalog_versions AS
SELECT server_id, hash, min(time) AS first_seen, max(time) AS last_seen, max(retention_days) AS retention_days
FROM catalog_snapshots
GROUP BY server_id, hash;

-- Backfill from the snapshots stored so far. Their first_seen is the latest re-send that
-- survived merges, so versions from before this migration may appear later than they were.
-- Re-running this statement only adds duplicates that min/max absorb.
INSERT INTO catalog_versions (server_id, hash, first_seen, last_seen, retention_days)
SELECT server_id, hash, min(time), max(time), max(retention_days)
FROM catalog_snapshots
GROUP BY server_id, hash;
