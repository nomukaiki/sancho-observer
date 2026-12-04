-- User and account context (ADR 0012). The SDK sends pseudonymous (by default hashed) ids that
-- the MCP server author sets; `traits` holds a few low-cardinality labels such as the plan.
-- Raw events keep the ids and follow the organization's event retention (ADR 0007).
ALTER TABLE events ADD COLUMN IF NOT EXISTS user_id String DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS account_id String DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS traits Map(LowCardinality(String), String);
ALTER TABLE events ADD INDEX IF NOT EXISTS idx_user_id user_id TYPE bloom_filter GRANULARITY 4;
ALTER TABLE events ADD INDEX IF NOT EXISTS idx_account_id account_id TYPE bloom_filter GRANULARITY 4;

-- The rollup does not get user or account dimensions: one row per user per minute would
-- multiply its size by the number of active users. It keeps mergeable distinct-count states
-- instead, so active users / accounts work with every existing dimension and the rollup
-- retention. Filters and splits by user or account read raw events.
ALTER TABLE events_1m ADD COLUMN IF NOT EXISTS users AggregateFunction(uniq, String);
ALTER TABLE events_1m ADD COLUMN IF NOT EXISTS accounts AggregateFunction(uniq, String);

-- Recreate the rollup view with the two states. Rows inserted in the instant between DROP and
-- CREATE are missing from the rollup only. Later migrations that recreate events_1m_mv must
-- keep `users` and `accounts` (pkg/migrations TestRollupViewKeepsColumns checks this).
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
    max(rollup_retention_days) AS retention_days,
    uniqStateIf(user_id, user_id != '') AS users,
    uniqStateIf(account_id, account_id != '') AS accounts
FROM events
GROUP BY server_id, minute, method, target, status, client_name, client_version, protocol_version, transport, server_version;
