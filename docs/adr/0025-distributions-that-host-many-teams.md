# ADR 0025 — Hooks for distributions that host many teams

- Status: **Proposed**
- Date: 2026-12-16

## Context
The engine is multi-organization (ADR 0006): one deployment can hold many teams, and a
self-hosted deployment with several organizations picks one with the switcher in the top bar
(`X-Sancho-Org`, ADR 0009). A hosted distribution may instead give every team its own web
address, sign people in on a separate account site, and manage teams (name, address, logo,
deletion) there. It then needs the engine's web UI to show the team's address and logo, the
person's other teams, links back to the account site, its own invitations and a join link,
and it must stop the request's organization from being chosen by a header.

## Decision
New optional fields on `monitor.Options`, all nil by default (self-hosted behaviour unchanged),
reported to the web UI through `GetCurrentUserResponse`:

| Option | What it does |
|---|---|
| `TeamAddress(ctx, org)` | The team's own address (`team_address`), shown in Settings > Team. |
| `TeamSettingsURL(ctx, org)` | Where the team is renamed, moved and deleted (`team_settings_url`). Settings > Team becomes read-only with **Manage team** for admins; `UpdateOrganization` answers `FAILED_PRECONDITION`. |
| `TeamIconURL(ctx, org)` | The team's square logo (`team_icon_url`), beside its name in the top bar. |
| `AccountMenu(ctx, principal)` | The person's other teams and ordered links (Create a team, codes, profile) for the menu under their name, and an optional top-bar link (`account_menu`). |
| `Invitations` (`account.Invitations`) | List, Create (returns the link to send) and Revoke the team's invitations instead of the engine's `org_invitations` (`team_invitations`). If it also implements `account.JoinLinks`, admins get a **join link** for a list of e-mail domains (`GetJoinLink`, `SetJoinLink`, `join_links`). |
| `MemberRemoved(ctx, tx, org, user)` | Runs inside the removal transaction (ADR 0024), e.g. to delete the person's sessions in the team. |
| `PinOrganization(r)` | Fixes the request's organization by its address. `X-Sancho-Org` is removed before the distribution's middleware runs, a Principal of another organization gets 404, and `organization_pinned` hides the switcher. |

The person's menu is part of the engine UI for everyone: name and e-mail, the team with an
**Admin** link to Settings for admins, then the distribution's teams and links, then Sign out.
Settings becomes a left menu (Team, People, Retention, BigQuery export); People shows the join
link, Add users and the Users table. Admins of a team with fewer than two people or younger
than two weeks see **Add users** in the top bar (or the distribution's top link).

The engine also gives distributions the parts of deleting a team that touch its tables:
`account.Store.Contents` (servers, active ingest tokens, dashboards, people, OAuth clients,
BigQuery export, server ids) and `account.Store.DeleteOrganization` (in the caller's
transaction; every engine table of the organization cascades, users stay). Deleting stays a
distribution's feature: a self-hosted deployment keeps its organizations.

## Consequences
- Additive and wire-compatible: new RPCs and fields only.
- `AccountMenu` runs on every page load; distributions must keep it cheap (cache).
- A pinned deployment still authenticates in its own middleware; `PinOrganization` is defence
  in depth, not authentication.
