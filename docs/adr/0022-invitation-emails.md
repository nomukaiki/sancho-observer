# ADR 0022 — Invitation e-mails through a distribution's sender

- Status: **Proposed**
- Date: 2026-12-14

## Context
Invitations to an organization (ADR 0009) were never e-mailed: the engine only showed the
owner a link (`Invitation.url`) to copy and send themselves. A distribution that can send
e-mail wants the invitee to get the link directly, without the engine depending on any e-mail
provider.

## Decision
1. **Extension point**: `pkg/email` defines `Message` (one recipient, subject, text and
   optional HTML body, optional Reply-To) and `Sender` (`Send(ctx, Message) error`). A
   distribution sets `monitor.Options.Email`; the Sender chooses the From address and talks to
   its provider. The engine ships no Sender: without one it sends nothing, as before.
2. **What is sent**: `CreateInvitation` e-mails the new invitation's link to the invitee when
   both `Options.Email` and `Options.InvitationURL` are set (no link, nothing to send). The
   engine writes the message (`account.InvitationEmail`): organization name, inviter, the
   address to sign in with and the expiry date. Names are collapsed to one line, HTML-escaped
   in the HTML body, and replies go to the inviter when the inviter is an e-mail address.
3. **After the commit, best effort**: the e-mail is sent after the invitation is committed,
   bounded to 15 seconds. A failed send is logged and does not fail the RPC: the invitation
   exists and the owner can still copy the link.
4. **Recorded**: `org_invitations.emailed_at` (Postgres 0008) is set when the Sender accepted
   the message and returned to the inviting organization's owners as
   `Invitation.email_time`. The Team page says whether the link was e-mailed; the link stays
   copyable either way.
5. **Abuse** (anyone who can create an organization can invite any address) is the Sender's
   concern: it sees the request context (`account.PrincipalFrom`) and can rate-limit per user
   or organization before sending. Seats (`account.Limits.CheckInvite`) already bound the open
   invitations per organization.

## Consequences
- Self-hosted deployments behave exactly as before until someone plugs in a Sender (an SMTP
  Sender in the engine is a possible follow-up).
- Re-inviting an address sends a fresh e-mail: it is the way to resend.
