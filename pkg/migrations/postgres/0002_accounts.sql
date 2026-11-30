-- Accounts and tenancy (ADR 0006): users belong to organizations, and every MCP server,
-- ingest token, retention setting and BigQuery export belongs to an organization. Existing
-- single-tenant data moves into the default organization. How users sign in is up to the
-- distribution (the engine itself only knows the operator, SANCHO_ADMIN_TOKEN); a
-- distribution keeps its sign-in tables (identities, sessions) in its own migration set.

CREATE TABLE organizations (
    id                     uuid PRIMARY KEY,
    name                   text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    -- Per-organization retention (ADR 0007): written into every ClickHouse row at ingest.
    event_retention_days   integer NOT NULL DEFAULT 30 CHECK (event_retention_days BETWEEN 1 AND 3650),
    rollup_retention_days  integer NOT NULL DEFAULT 400 CHECK (rollup_retention_days BETWEEN 1 AND 3650),
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now(),
    disabled_at            timestamptz
);

-- The default organization holds the data of single-tenant deployments and is the
-- organization the operator (SANCHO_ADMIN_TOKEN) works in. Fixed id: see account.DefaultOrgID.
INSERT INTO organizations (id, name, event_retention_days, rollup_retention_days)
SELECT '00000000-0000-0000-0000-000000000001', 'Default', event_retention_days, rollup_retention_days
FROM storage_settings WHERE id = 1;

CREATE TABLE users (
    id              uuid PRIMARY KEY,
    email           text NOT NULL CHECK (length(email) <= 320),
    name            text NOT NULL DEFAULT '' CHECK (length(name) <= 200),
    picture_url     text NOT NULL DEFAULT '' CHECK (length(picture_url) <= 2000),
    created_at      timestamptz NOT NULL DEFAULT now(),
    last_login_at   timestamptz,
    disabled_at     timestamptz
);
CREATE INDEX users_email_idx ON users (lower(email));

CREATE TABLE memberships (
    org_id      uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    user_id     uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role        text NOT NULL CHECK (role IN ('owner', 'member')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, user_id)
);
CREATE INDEX memberships_user_id_idx ON memberships (user_id);

-- Security-relevant actions. Kept when users or organizations are deleted.
CREATE TABLE audit_log (
    id           bigserial PRIMARY KEY,
    time         timestamptz NOT NULL DEFAULT now(),
    org_id       uuid,
    user_id      uuid,
    actor        text NOT NULL DEFAULT '',
    action       text NOT NULL,
    target_type  text NOT NULL DEFAULT '',
    target_id    text NOT NULL DEFAULT '',
    ip           text NOT NULL DEFAULT '',
    user_agent   text NOT NULL DEFAULT '',
    details      jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_log_org_time_idx ON audit_log (org_id, time DESC);

-- MCP servers belong to an organization.
ALTER TABLE mcp_servers ADD COLUMN org_id uuid REFERENCES organizations (id) ON DELETE CASCADE;
UPDATE mcp_servers SET org_id = '00000000-0000-0000-0000-000000000001';
ALTER TABLE mcp_servers ALTER COLUMN org_id SET NOT NULL;
CREATE INDEX mcp_servers_org_id_idx ON mcp_servers (org_id);

-- BigQuery export per organization, replacing the single-row bigquery_export table
-- (kept, unused, so a rollback to the previous release still starts).
CREATE TABLE org_bigquery_exports (
    org_id                 uuid PRIMARY KEY REFERENCES organizations (id) ON DELETE CASCADE,
    enabled                boolean NOT NULL DEFAULT false,
    project_id             text NOT NULL DEFAULT '',
    dataset_id             text NOT NULL DEFAULT '',
    table_id               text NOT NULL DEFAULT 'mcp_events',
    interval_seconds       integer NOT NULL DEFAULT 900,
    -- Encrypted service account key. Version 1: AES-256-GCM with the deployment key (legacy);
    -- version 2: per-organization key derived with HKDF and the org id as associated data.
    credentials_enc        bytea,
    credentials_version    smallint NOT NULL DEFAULT 2,
    service_account_email  text NOT NULL DEFAULT '',
    last_export_at         timestamptz,
    exported_until         timestamptz,
    last_error             text NOT NULL DEFAULT '',
    updated_at             timestamptz NOT NULL DEFAULT now()
);
INSERT INTO org_bigquery_exports (org_id, enabled, project_id, dataset_id, table_id, interval_seconds,
    credentials_enc, credentials_version, service_account_email, last_export_at, exported_until, last_error)
SELECT '00000000-0000-0000-0000-000000000001', enabled, project_id, dataset_id, table_id, interval_seconds,
    credentials_enc, 1, service_account_email, last_export_at, exported_until, last_error
FROM bigquery_export WHERE id = 1;
