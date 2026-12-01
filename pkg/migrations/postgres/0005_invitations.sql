-- Invitations to join an organization (ADR 0009). An invitation is addressed to an e-mail
-- address; a signed-in user whose verified address matches can accept it. The engine does
-- not send e-mail: the inviter tells the invitee where to sign in.
CREATE TABLE org_invitations (
    id                uuid PRIMARY KEY,
    org_id            uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    -- Lower-cased.
    email             text NOT NULL CHECK (length(email) BETWEEN 3 AND 320),
    role              text NOT NULL CHECK (role IN ('owner', 'member')),
    invited_by        uuid REFERENCES users (id) ON DELETE SET NULL,
    inviter           text NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,
    accepted_at       timestamptz,
    accepted_by       uuid REFERENCES users (id) ON DELETE SET NULL,
    revoked_at        timestamptz
);
-- At most one open invitation per address and organization.
CREATE UNIQUE INDEX org_invitations_open_idx ON org_invitations (org_id, email)
    WHERE accepted_at IS NULL AND revoked_at IS NULL;
CREATE INDEX org_invitations_email_idx ON org_invitations (email)
    WHERE accepted_at IS NULL AND revoked_at IS NULL;
