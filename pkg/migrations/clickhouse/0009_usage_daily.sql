-- Storage usage per MCP server and UTC day (ADR 0026). The measure is the logical
-- (uncompressed) size of each raw event row, byteSize() over its stored columns, computed once
-- at insert by the materialized view. Rows carry the event retention of the events they
-- measure and expire with them (same TTL as events, ADR 0007), so a team's storage now is the
-- sum of the rows still present. ignored_events counts events a distribution discarded at
-- ingest (collector.Identity.Discard), which are not stored.
CREATE TABLE IF NOT EXISTS usage_daily
(
    server_id       UUID,
    day             Date,
    -- tools, resources, prompts or other (by MCP method)
    kind            LowCardinality(String),
    client_name     LowCardinality(String),
    events          SimpleAggregateFunction(sum, UInt64),
    bytes           SimpleAggregateFunction(sum, UInt64),
    -- the captured arguments and results within bytes
    payload_bytes   SimpleAggregateFunction(sum, UInt64),
    ignored_events  SimpleAggregateFunction(sum, UInt64),
    retention_days  SimpleAggregateFunction(max, UInt16)
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(day)
ORDER BY (server_id, day, kind, client_name)
TTL toDateTime(day) + toIntervalDay(retention_days);

CREATE MATERIALIZED VIEW IF NOT EXISTS usage_daily_mv TO usage_daily AS
SELECT
    server_id,
    toDate(timestamp) AS day,
    multiIf(method = 'tools/call', 'tools', startsWith(method, 'resources/'), 'resources', startsWith(method, 'prompts/'), 'prompts', 'other') AS kind,
    client_name,
    count() AS events,
    sum(byteSize(server_id, event_id, timestamp, ingested_at, duration_us, method, target, status, error_code, error_message,
        client_name, client_version, client_title, protocol_version, transport, trace_id, span_id, parent_span_id, session_key,
        jsonrpc_request_id, request_bytes, response_bytes, sdk_name, sdk_version, sdk_language, server_name, server_version,
        instance_id, attributes, resource_attributes, arguments_json, result_json, payload_truncated, events.retention_days,
        rollup_retention_days, user_agent, client_inferred, user_id, account_id, traits, client_capabilities,
        client_capabilities_known)) AS bytes,
    sum(byteSize(arguments_json, result_json)) AS payload_bytes,
    toUInt64(0) AS ignored_events,
    max(events.retention_days) AS retention_days
FROM events
GROUP BY server_id, day, kind, client_name;

-- Backfill from the events already stored, up to the moment the view started counting.
INSERT INTO usage_daily (server_id, day, kind, client_name, events, bytes, payload_bytes, ignored_events, retention_days)
SELECT
    server_id,
    toDate(timestamp) AS day,
    multiIf(method = 'tools/call', 'tools', startsWith(method, 'resources/'), 'resources', startsWith(method, 'prompts/'), 'prompts', 'other') AS kind,
    client_name,
    count(),
    sum(byteSize(server_id, event_id, timestamp, ingested_at, duration_us, method, target, status, error_code, error_message,
        client_name, client_version, client_title, protocol_version, transport, trace_id, span_id, parent_span_id, session_key,
        jsonrpc_request_id, request_bytes, response_bytes, sdk_name, sdk_version, sdk_language, server_name, server_version,
        instance_id, attributes, resource_attributes, arguments_json, result_json, payload_truncated, events.retention_days,
        rollup_retention_days, user_agent, client_inferred, user_id, account_id, traits, client_capabilities,
        client_capabilities_known)),
    sum(byteSize(arguments_json, result_json)),
    toUInt64(0),
    max(events.retention_days)
FROM events
WHERE ingested_at < (SELECT max(metadata_modification_time) FROM system.tables WHERE database = currentDatabase() AND name = 'usage_daily_mv')
GROUP BY server_id, day, kind, client_name;
