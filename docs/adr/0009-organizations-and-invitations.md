# ADR 0009 — Users create organizations and invite members

- Status: **Proposed**; roles and leaving amended by [ADR 0024](0024-admins-and-members.md)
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
   **It is off by default:** a self-hosted deployment has exactly one organization, the
   default one created by the migrations, which owners rename (`UpdateOrganization`, the
   Settings page). Only a distribution that sets `monitor.Options.AllowCreateOrganization`
   accepts the call (for example a hosted service where each team gets its own
   organization); otherwise it fails with `permission_denied`.
   `GetCurrentUserResponse.can_create_organization` tells the UI which case applies, and the
   UI offers creation only then. Keeping the mechanism in the engine behind a switch, rather
   than in each distribution, lets distributions use the engine's web UI unchanged.
3. **Invitations** (`org_invitations`, Postgres 0005) are addressed to an e-mail address and
   created by owners (`CreateInvitation`, `ListInvitations`, `RevokeInvitation`). They expire
   after 14 days; a new invitation to the same address replaces the open one. The engine sends
   no e-mail of its own (since ADR 0022 a distribution's e-mail sender can deliver the link):
   the invitee signs in and sees their open invitations in
   `GetCurrentUserResponse.invitations`, then calls `AcceptInvitation`. A distribution may set
   `monitor.Options.InvitationURL` to give owners a link per invitation (`Invitation.url`) to
   send themselves, for example a page that preselects the invited account at sign-in; the
   link grants nothing by itself. Without it the web UI offers its own address. This relies on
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
