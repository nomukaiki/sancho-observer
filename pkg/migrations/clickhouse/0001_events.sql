-- One row per completed MCP request. ReplacingMergeTree deduplicates SDK retries
-- (same server_id, timestamp, event_id) during merges.
CREATE TABLE IF NOT EXISTS events
(
    server_id           UUID,
    event_id            UUID,
    timestamp           DateTime64(6, 'UTC'),
    ingested_at         DateTime64(3, 'UTC') DEFAULT now64(3),
    duration_us         UInt64,
    method              LowCardinality(String),
    target              String,
    status              LowCardinality(String),
    error_code          Nullable(Int32),
    error_message       String,
    client_name         LowCardinality(String),
    client_version      LowCardinality(String),
    client_title        String,
    protocol_version    LowCardinality(String),
    transport           LowCardinality(String),
    trace_id            String,
    span_id             String,
    parent_span_id      String,
    session_key         String,
    jsonrpc_request_id  String,
    request_bytes       UInt32,
    response_bytes      UInt32,
    sdk_name            LowCardinality(String),
    sdk_version         LowCardinality(String),
    sdk_language        LowCardinality(String),
    server_name         LowCardinality(String),
    server_version      LowCardinality(String),
    instance_id         String,
    attributes          Map(LowCardinality(String), String),
    resource_attributes Map(LowCardinality(String), String),
    arguments_json      String CODEC(ZSTD(3)),
    result_json         String CODEC(ZSTD(3)),
    payload_truncated   Bool,
    INDEX idx_ingested_at ingested_at TYPE minmax GRANULARITY 1,
    INDEX idx_trace_id trace_id TYPE bloom_filter GRANULARITY 4
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(timestamp)
ORDER BY (server_id, timestamp, event_id)
TTL toDateTime(timestamp) + INTERVAL 30 DAY;

-- Per-minute rollup used by dashboards. Dimensions mirror sancho.monitor.v1.Dimension.
CREATE TABLE IF NOT EXISTS events_1m
(
    server_id         UUID,
    minute            DateTime('UTC'),
    method            LowCardinality(String),
    target            String,
    status            LowCardinality(String),
    client_name       LowCardinality(String),
    client_version    LowCardinality(String),
    protocol_version  LowCardinality(String),
    transport         LowCardinality(String),
    server_version    LowCardinality(String),
    calls             SimpleAggregateFunction(sum, UInt64),
    errors            SimpleAggregateFunction(sum, UInt64),
    duration_sum_us   SimpleAggregateFunction(sum, UInt64),
    duration_q        AggregateFunction(quantilesTDigest(0.5, 0.95, 0.99), UInt64),
    request_bytes     SimpleAggregateFunction(sum, UInt64),
    response_bytes    SimpleAggregateFunction(sum, UInt64)
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(minute)
ORDER BY (server_id, minute, method, target, status, client_name, client_version, protocol_version, transport, server_version)
TTL minute + INTERVAL 400 DAY;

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
    sum(toUInt64(response_bytes)) AS response_bytes
FROM events
GROUP BY server_id, minute, method, target, status, client_name, client_version, protocol_version, transport, server_version;

-- Latest catalog per (server, hash).
CREATE TABLE IF NOT EXISTS catalog_snapshots
(
    server_id       UUID,
    hash            String,
    time            DateTime64(3, 'UTC'),
    ingested_at     DateTime64(3, 'UTC') DEFAULT now64(3),
    tools_json      String CODEC(ZSTD(3)),
    prompts_json    String CODEC(ZSTD(3)),
    resources_json  String CODEC(ZSTD(3))
)
ENGINE = ReplacingMergeTree(time)
ORDER BY (server_id, hash)
TTL toDateTime(time) + INTERVAL 400 DAY;
