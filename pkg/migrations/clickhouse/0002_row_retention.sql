-- Per-organization retention (ADR 0007). The collector writes the organization's retention
-- into every row and the TTL reads it, so organizations with different retention share the
-- tables. Rows written before this migration get the previous global defaults; `migrate`
-- re-stamps them when the stored retention differs. Changing retention later re-stamps the
-- organization's existing rows with an ALTER TABLE ... UPDATE mutation.
ALTER TABLE events ADD COLUMN IF NOT EXISTS retention_days UInt16 DEFAULT 30;
ALTER TABLE events ADD COLUMN IF NOT EXISTS rollup_retention_days UInt16 DEFAULT 400;
ALTER TABLE events MODIFY TTL toDateTime(timestamp) + toIntervalDay(retention_days);

ALTER TABLE events_1m ADD COLUMN IF NOT EXISTS retention_days SimpleAggregateFunction(max, UInt16) DEFAULT 400;
ALTER TABLE events_1m MODIFY TTL minute + toIntervalDay(retention_days);

ALTER TABLE catalog_snapshots ADD COLUMN IF NOT EXISTS retention_days UInt16 DEFAULT 400;
ALTER TABLE catalog_snapshots MODIFY TTL toDateTime(time) + toIntervalDay(retention_days);

-- The rollup view carries the rollup retention into events_1m. Recreating it is quick; rows
-- inserted in the instant between DROP and CREATE are missing from the rollup only.
DROP VIEW IF EXISTS events_1m_mv;
CREATE MATERIALIZED VIEW IF NOT EXISTS events_1m_mv TO events_1m AS
SELECT
    server_id,
    toStartOfMinute(timestamp) AS minute,
    method,
    target,
    status,
    client_name,
    client_version,
    protocol_version,
    transport,
    server_version,
    count() AS calls,
    countIf(status IN ('tool_error', 'protocol_error', 'timeout')) AS errors,
    sum(duration_us) AS duration_sum_us,
    quantilesTDigestState(0.5, 0.95, 0.99)(duration_us) AS duration_q,
    sum(toUInt64(request_bytes)) AS request_bytes,
    sum(toUInt64(response_bytes)) AS response_bytes,
    max(rollup_retention_days) AS retention_days
FROM events
GROUP BY server_id, minute, method, target, status, client_name, client_version, protocol_version, transport, server_version;
