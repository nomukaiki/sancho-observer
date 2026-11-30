-- OAuth 2.1 authorization server for the Sancho MCP endpoint (ADR 0008). Codes and
-- tokens are stored as sha256 hashes only.

-- Registered (DCR) and cached metadata-document (CIMD) clients. All are public clients.
CREATE TABLE oauth_clients (
    id             text PRIMARY KEY CHECK (length(id) <= 2000),
    kind           text NOT NULL CHECK (kind IN ('dcr', 'cimd')),
    name           text NOT NULL DEFAULT '' CHECK (length(name) <= 200),
    client_uri     text NOT NULL DEFAULT '' CHECK (length(client_uri) <= 2000),
    redirect_uris  text[] NOT NULL,
    fetched_at     timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    last_used_at   timestamptz
);

CREATE TABLE oauth_codes (
    code_hash       bytea PRIMARY KEY,
    client_id       text NOT NULL,
    redirect_uri    text NOT NULL,
    code_challenge  text NOT NULL,
    scope           text NOT NULL,
    resource        text NOT NULL,
    org_id          uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    -- Identity returned by the sign-in hook (subject, display name, claims).
    identity        jsonb NOT NULL,
    expires_at      timestamptz NOT NULL
);

CREATE TABLE oauth_tokens (
    token_hash   bytea PRIMARY KEY,
    kind         text NOT NULL CHECK (kind IN ('access', 'refresh')),
    -- All tokens descending from one authorization share a family; refresh-token reuse
    -- revokes the whole family.
    family_id    uuid NOT NULL,
    client_id    text NOT NULL,
    scope        text NOT NULL,
    resource     text NOT NULL,
    org_id       uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    identity     jsonb NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    used_at      timestamptz,
    revoked_at   timestamptz
);
CREATE INDEX oauth_tokens_family_idx ON oauth_tokens (family_id);
CREATE INDEX oauth_tokens_expires_idx ON oauth_tokens (expires_at);
CREATE INDEX oauth_tokens_org_id_idx ON oauth_tokens (org_id);
CREATE INDEX oauth_codes_org_id_idx ON oauth_codes (org_id);
