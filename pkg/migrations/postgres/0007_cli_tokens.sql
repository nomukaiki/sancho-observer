-- Command-line client and ingest token lifecycle (ADR 0021).

-- Ingest tokens may expire, and a revocation may be scheduled (rotation with a grace period):
-- a token is accepted while now() < LEAST(expires_at, revoked_at), NULLs ignored.
-- last_used_at is set by the collector at most once a minute per token.
ALTER TABLE ingest_tokens ADD COLUMN expires_at timestamptz;
ALTER TABLE ingest_tokens ADD COLUMN last_used_at timestamptz;

-- OAuth device authorization grant (RFC 8628) for the command-line client on machines
-- without a browser. Device and user codes are stored as sha256 hashes only.
CREATE TABLE oauth_device_codes (
    device_code_hash  bytea PRIMARY KEY,
    user_code_hash    bytea NOT NULL UNIQUE,
    client_id         text NOT NULL,
    scope             text NOT NULL,
    resource          text NOT NULL,
    -- pending until the person approves or denies on the verification page.
    status            text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'denied')),
    org_id            uuid REFERENCES organizations (id) ON DELETE CASCADE,
    identity          jsonb,
    interval_seconds  integer NOT NULL DEFAULT 5,
    last_poll_at      timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL
);
CREATE INDEX oauth_device_codes_expires_idx ON oauth_device_codes (expires_at);
CREATE INDEX oauth_device_codes_org_id_idx ON oauth_device_codes (org_id);
