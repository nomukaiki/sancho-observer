# ADR 0009 — Users create organizations and invite members

- Status: **Proposed**
- Date: 2026-11-30

## Context
Organizations and memberships are engine concepts (ADR 0006), but until now only a
distribution's sign-in code created them (for example a personal organization on first
sign-in). A hosted service with self-serve sign-up wants a new user to name their own
organization, add MCP servers to it and invite teammates. A self-hosted deployment that signs
users in (a future engine feature, or any distribution) needs the same thing, so the
organization and member management belongs in the engine; how users sign in does not.

## Decision
1. **Signed in without an organization.** A distribution may authenticate a user who belongs
   to no organization yet: `account.Principal` with a `UserID` and `OrgID == uuid.Nil`. The
   tenant check lets such a caller reach only `GetCurrentUser`, `CreateOrganization` and
   `AcceptInvitation` (`account.RequireUser`); every other RPC answers `unauthenticated`.
2. **`CreateOrganization`** creates an organization with the caller as owner, inside a
   transaction that locks the user's row. The operator cannot call it (it has no user).
3. **Invitations** (`org_invitations`, Postgres 0005) are addressed to an e-mail address and
   created by owners (`CreateInvitation`, `ListInvitations`, `RevokeInvitation`). They expire
   after 14 days; a new invitation to the same address replaces the open one. The engine sends
   no e-mail and issues no link: the invitee signs in and sees their open invitations in
   `GetCurrentUserResponse.invitations`, then calls `AcceptInvitation`. This relies on
   `Principal.Email` being an address the distribution verified, which is now part of the
   `Principal` contract. Accepting locks the invitation row, so it works once, and never lowers
   an existing member's role.
4. **`RemoveMember`** removes a member; the last owner of an organization stays.
5. **Quotas** go through a new optional hook, `monitor.Options.AccountLimits`
   (`account.Limits`): `CheckCreateOrganization` (user row locked), `CheckInvite`
   (organization row locked; an open invitation holds a seat, so accepting is not checked
   again) and `MaxRetention`, which lowers a new organization's default retention to the
   plan's maximum.
6. **Choosing the organization.** The web UI keeps the active organization in local storage
   and sends it as `X-Sancho-Org` (the operator header from ADR 0006). A distribution's
   session middleware should use it when the user is a member and fall back to its own
   default otherwise.
7. **Session hints for the web UI** (all optional, so the stock admin-token login is
   unchanged): a readable `__Host-sancho_csrf` (or `sancho_csrf`) cookie is echoed in
   `X-Sancho-CSRF`; a 401 carrying `X-Sancho-Sign-In: <same-origin path>` sends the browser to
   that sign-in page; an authenticated response carrying `X-Sancho-Sign-Out: <path>` gives the
   UI a sign-out endpoint it calls with `POST` and the CSRF header.

## Consequences
- The web UI gains an onboarding flow (organization → first MCP server → invite teammates), a
  Team page (members, invitations) and an organization switcher. They appear only for
  signed-in users; the operator sees the UI as before.
- Roles stay `owner` and `member`; the UI labels owners "Admin" and invites everyone as an
  owner for now.
- Sending invitation e-mails, member roles other than owner, and leaving an organization are
  left for later.
