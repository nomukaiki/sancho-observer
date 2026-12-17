# ADR 0024 — Admins manage people; members use the product

- Status: **Proposed**
- Date: 2026-12-16
- Amends [ADR 0009](0009-organizations-and-invitations.md) (everyone was invited as an owner;
  leaving and other roles were left for later)

## Context
Every invitation made the invitee an owner, so anyone in a team could add or remove people
and change retention or the BigQuery export. Teams want a few admins who manage people and
settings, and members who use servers, tokens, dashboards and analytics. Nobody could leave
a team, and removing someone left their MCP clients and command-line sign-ins working until
the next membership check.

## Decision
1. **Flat teams, two roles.** Roles stay `owner` and `member`; the UI says **Admin** and
   **Member**. There is nothing above a team (organization).
2. **Only admins** (owners, and the operator) invite, remove people, change roles
   (`SetMemberRole`, new) and change team settings (`UpdateOrganization`,
   `UpdateStorageSettings`, `UpdateBigQueryExport`, join links). Members create servers and
   tokens, build dashboards and read analytics, list the team's people, and can leave
   (`LeaveOrganization`, new). OAuth grants (MCP clients, the CLI) never reach people or
   settings RPCs (`webOnly` in `pkg/monitor/scopes.go`).
3. **Invitations carry the role.** The Add users form has an e-mail field and an **Admin**
   checkbox, unticked by default; `CreateInvitationRequest.role` (unspecified = member).
4. **A team always has an admin.** The last owner cannot be removed, demoted or leave
   (`FAILED_PRECONDITION`), checked with the organization row locked.
5. **Removal is immediate and atomic.** One transaction deletes the membership, revokes the
   person's OAuth tokens and deletes their authorization and device codes for the team,
   withdraws the invitations they sent, and calls the distribution's
   `monitor.Options.MemberRemoved` so it can end their sessions there. Servers, tokens,
   dashboards and exports belong to the team and stay.
6. **Invitations follow their sender.** Accepting an invitation checks, inside the accepting
   transaction, that its sender is still an owner of the team, so a removed or demoted
   admin's pending invitations stop working.

## Consequences
- Existing teams keep their owners; people invited before this change stay owners until an
  admin makes them members.
- Members see Settings > Retention and BigQuery read-only, and Settings > People without
  actions other than Leave.
