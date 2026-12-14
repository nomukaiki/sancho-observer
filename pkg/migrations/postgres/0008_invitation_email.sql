-- When the engine e-mailed an invitation's link to its invitee (ADR 0022). NULL: not e-mailed
-- (no e-mail sender configured, or sending failed); the inviter shares the link.
ALTER TABLE org_invitations ADD COLUMN emailed_at timestamptz;
