-- Control plane: MCP server registrations, ingest tokens, settings.

CREATE TABLE mcp_servers (
    id          uuid PRIMARY KEY,
    name        text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
    url         text NOT NULL DEFAULT '' CHECK (length(url) <= 2000),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- Token format: sancho_<public_id>_<secret>. Only sha256(secret) is stored.
CREATE TABLE ingest_tokens (
    id           uuid PRIMARY KEY,
    server_id    uuid NOT NULL REFERENCES mcp_servers (id) ON DELETE CASCADE,
    name         text NOT NULL DEFAULT '',
    public_id    text NOT NULL UNIQUE,
    secret_hash  bytea NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    revoked_at   timestamptz
);
CREATE INDEX ingest_tokens_server_id_idx ON ingest_tokens (server_id);

CREATE TABLE storage_settings (
    id                     smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    event_retention_days   integer NOT NULL DEFAULT 30,
    rollup_retention_days  integer NOT NULL DEFAULT 400,
    updated_at             timestamptz NOT NULL DEFAULT now()
);
INSERT INTO storage_settings (id) VALUES (1);

CREATE TABLE bigquery_export (
    id                     smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    enabled                boolean NOT NULL DEFAULT false,
    project_id             text NOT NULL DEFAULT '',
    dataset_id             text NOT NULL DEFAULT '',
    table_id               text NOT NULL DEFAULT 'mcp_events',
    interval_seconds       integer NOT NULL DEFAULT 900,
    -- AES-256-GCM encrypted service account key (nonce || ciphertext).
    credentials_enc        bytea,
    service_account_email  text NOT NULL DEFAULT '',
    last_export_at         timestamptz,
    -- Export checkpoint on events.ingested_at (exclusive upper bound already exported).
    exported_until         timestamptz,
    last_error             text NOT NULL DEFAULT '',
    updated_at             timestamptz NOT NULL DEFAULT now()
);
INSERT INTO bigquery_export (id) VALUES (1);
