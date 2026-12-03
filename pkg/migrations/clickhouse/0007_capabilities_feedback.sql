-- Client capabilities and outcome feedback (ADR 0015).
-- `client_capabilities` holds the normalized capability keys the client declared (sorted);
-- `client_capabilities_known` is false when the SDK could not see them, so an empty array
-- means "declared none" only when it is true.
ALTER TABLE events ADD COLUMN IF NOT EXISTS client_capabilities Array(LowCardinality(String)) DEFAULT [];
ALTER TABLE events ADD COLUMN IF NOT EXISTS client_capabilities_known Bool DEFAULT false;

-- Feedback on calls reported by server authors' code. event_id is the zero UUID when the
-- feedback is not linked to an event. ReplacingMergeTree deduplicates SDK retries (same
-- feedback_id) during merges; readers count uniqExact(feedback_id). retention_days is the
-- organization's raw-event retention (ADR 0007).
CREATE TABLE IF NOT EXISTS feedback
(
    server_id          UUID,
    feedback_id        UUID,
    timestamp          DateTime64(3, 'UTC'),
    ingested_at        DateTime64(3, 'UTC') DEFAULT now64(3),
    event_id           UUID,
    jsonrpc_request_id String,
    session_key        String,
    target             String,
    rating             LowCardinality(String),
    reason             String,
    attributes         Map(LowCardinality(String), String),
    sdk_name           LowCardinality(String),
    sdk_version        LowCardinality(String),
    server_version     LowCardinality(String),
    instance_id        String,
    retention_days     UInt16 DEFAULT 30,
    INDEX idx_event_id event_id TYPE bloom_filter GRANULARITY 4
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(timestamp)
ORDER BY (server_id, timestamp, feedback_id)
TTL toDateTime(timestamp) + toIntervalDay(retention_days);
