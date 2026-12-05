-- Per-server configuration of the Sancho agent companion (ADR 0016), stored as protojson of
-- sancho.companion.v1.CompanionConfig. No row means defaults. The collector reads it with the
-- ingest token's server; the monitor edits it (scoped by the server's organization).

CREATE TABLE companion_configs (
    server_id   uuid PRIMARY KEY REFERENCES mcp_servers (id) ON DELETE CASCADE,
    revision    bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    config      jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_by  text NOT NULL DEFAULT '',
    updated_at  timestamptz NOT NULL DEFAULT now()
);
