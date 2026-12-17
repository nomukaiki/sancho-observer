# Open core: the engine and distributions built on it

This repository is the **Sancho engine**, licensed Apache-2.0. Anyone can self-host it, and
anyone can build a distribution on top of it, including a hosted (SaaS) service. The hosted
Sancho service is one such distribution: it lives in a separate, private repository and
depends on this one like any other consumer would. Decision record:
[ADR 0005](adr/0005-open-core.md).

## What goes where

| In this repository (engine, public) | In a distribution (for example the private SaaS repository) |
|---|---|
| Protocols: `sancho.collector.v1`, `sancho.monitor.v1`, `sancho.mcp.v1` | Commercial website, pricing, docs-site theme |
| Collector, monitor API, exporter, migrate, loadgen | Operator/admin back office (users, invites, plans, support tools) |
| Event and control-plane schemas | Hosted sign-in (Google/OIDC providers, sessions), billing, plan limits and quotas |
| Organizations, memberships and tenant-scoped queries | Its own Postgres/ClickHouse tables (namespaced migrations) |
| Web UI for analytics and settings | Its own branding and web build, if it differs |
| Self-host deployment: Compose, any-VM, GCP automation | Production infrastructure for the hosted service, secrets, domains |
| SDKs and the protocol docs SDK authors need | Customer data, internal runbooks |

Rule of thumb: **if a self-hosted user would need it to run Sancho for their own team, it
belongs in the engine.** Features that only make sense when you operate Sancho for paying
customers belong in the distribution.

When the line is unclear, prefer making the engine *extensible* (an interface, a hook, an
option) over putting product-specific code in it.

## Extension points

Distributions import the engine as a Go module and use these hooks instead of forking.
Everything under `pkg/` is importable; the `cmd/` binaries are the stock wiring.

| Need | Hook | Package |
|---|---|---|
| Authentication for the monitor API (sessions, OIDC, API keys): store an `account.Principal` with `account.WithPrincipal` | `monitor.Options.Middleware` (put it before `account.AdminAuth` to keep the operator token) | `pkg/monitor`, `pkg/account` |
| Authorization, audit logging, rate limits on every RPC (they run after the engine's own tenant check, which is always on) | `monitor.Options.Interceptors` (Connect interceptors) | `pkg/monitor` |
| Quotas on servers, tokens and retention (plan limits), enforced inside the engine's transactions | `monitor.Options.Limits` | `pkg/monitor` |
| Letting users create more organizations (off by default: one organization per deployment) | `monitor.Options.AllowCreateOrganization` | `pkg/monitor` |
| Quotas on the organizations users create and on members (invitations) | `monitor.Options.AccountLimits` (`account.Limits`) | `pkg/monitor`, `pkg/account` |
| Sending the e-mail the engine writes (invitation links to invitees) through your provider ([ADR 0022](adr/0022-invitation-emails.md)) | `monitor.Options.Email` (`email.Sender`; needs `InvitationURL`) | `pkg/monitor`, `pkg/email` |
| Organizations, users, memberships, audit entries | `account.Store` | `pkg/account` |
| A team's own address, its logo, and where it is managed (Settings > Team read-only with Manage team) ([ADR 0025](adr/0025-distributions-that-host-many-teams.md)) | `monitor.Options.TeamAddress`, `TeamIconURL`, `TeamSettingsURL` | `pkg/monitor` |
| The person's other teams and the distribution's links in the menu under their name | `monitor.Options.AccountMenu` (`account.Menu`) | `pkg/monitor`, `pkg/account` |
| The team's invitations and a join link by e-mail domain, in Settings > People | `monitor.Options.Invitations` (`account.Invitations`, optionally `account.JoinLinks`) | `pkg/monitor`, `pkg/account` |
| Ending a removed member's sessions in the same transaction ([ADR 0024](adr/0024-admins-and-members.md)) | `monitor.Options.MemberRemoved` | `pkg/monitor` |
| The organization fixed by the request's address (no switcher, `X-Sancho-Org` ignored) | `monitor.Options.PinOrganization` | `pkg/monitor` |
| Deleting a team: what it holds and one transaction for the engine's tables | `account.Store.Contents`, `account.Store.DeleteOrganization` | `pkg/account` |
| Extra RPC services or HTTP routes on the monitor (accounts, billing) | `monitor.Options.Register` | `pkg/monitor` |
| The app's sign-in for MCP clients (OAuth consent); principal of MCP requests | `oauth.SignIn` (returns an `account.Principal`) + `mcpserver.Options.Context` | `pkg/oauth`, `pkg/mcpserver` |
| Command-line access to the monitor API (the `sancho` CLI): OAuth tokens for the `/api` resource become the request's Principal | `apiauth.Middleware` in front of your session middleware, with `oauth.Options.Resources: apiauth.Resource()` and `oauth.Options.NativeClients: apiauth.CLIClient` | `pkg/apiauth`, `pkg/oauth` |
| Scopes for a distribution's own RPCs when the caller is an OAuth grant (every monitor RPC already has one) | `monitor.Options.ProcedureScopes` | `pkg/monitor` |
| Which sign-in provider the user picked (`provider=google|github` from `sancho login --provider`), and which one they used | `oauth.ProviderHint(r)` in `SignIn.StartSignIn`; set `account.Principal.Provider` (shown by `whoami`) | `pkg/oauth`, `pkg/account` |
| Usage of the Sancho MCP server itself (e.g. reported to a Sancho collector with the Go SDK's `Client.Record`) | `mcpserver.Options.Observer` (`mcp.Observer`) | `pkg/mcpserver`, `pkg/mcp` |
| Quotas or rate limits on ingest | wrap `collector.Verifier` (e.g. around `collector.TokenVerifier`) | `pkg/collector` |
| Accepting events without storing them, e.g. at a storage limit (counted as ignored per day) ([ADR 0026](adr/0026-storage-usage.md)) | set `collector.Identity.Discard` in your `Verifier` | `pkg/collector` |
| A storage limit shown on the Usage page and as a banner; the team's stored bytes for checking it | `monitor.Options.StorageQuota` (`account.StorageQuota`), `monitor.StoredBytes` | `pkg/monitor`, `pkg/account` |
| Removing a deleted team's events from ClickHouse | `retention.Purge` | `pkg/retention` |
| Extra tables | `migrations.Set` + `PostgresSet` / `ClickHouseSet` (versions recorded as `<namespace>/<version>`) | `pkg/migrations` |
| Running an HTTP service with health checks and graceful shutdown | `httpserver.Run` | `pkg/httpserver` |
| The version and commit `/healthz` and the web UI report | `-ldflags "-X …/pkg/buildinfo.Version=… -X …/pkg/buildinfo.Commit=…"` | `pkg/buildinfo` |
| Environment config, logging, DB connections | `config`, `db` | `pkg/config`, `pkg/db` |

### Signing users in with browser sessions

The web UI works with a distribution's cookie sessions without changes when the distribution
follows these conventions ([ADR 0009](adr/0009-organizations-and-invitations.md)):

- Put the CSRF token in a readable `__Host-sancho_csrf` cookie (`sancho_csrf` on plain HTTP);
  the UI echoes it in the `X-Sancho-CSRF` header of every API request.
- Answer unauthenticated API requests with 401 and `X-Sancho-Sign-In: /your/sign-in/page`; the
  UI navigates there. Without the header it shows the admin-token form.
- Add `X-Sancho-Sign-Out: /your/sign-out` to authenticated responses; the UI's "Sign out"
  sends `POST` there with the CSRF header.
- Honour `X-Sancho-Org` (the organization the user picked) when the user is a member of it,
  and fall back to your default organization otherwise. A distribution that gives every
  organization its own address sets `monitor.Options.PinOrganization` instead.
- A user who belongs to no organization yet gets a Principal with `OrgID == uuid.Nil`; the UI
  then shows onboarding (create an organization or accept an invitation). `Principal.Email`
  must be verified: invitations addressed to it can be accepted.

[`examples/custom-monitor`](../examples/custom-monitor/main.go) is a compiled example of a
monitor with its own authentication, authorization and routes. `TestNewHandlerExtensionPoints`
in `pkg/monitor` guards the hooks.

If you need a hook that does not exist, open an issue or PR here: adding a small, general
extension point is preferred over carrying a patch in a distribution.

### Stability

The engine is pre-1.0. Protocols follow the buf compatibility rules (wire-compatible
changes only). The Go API in `pkg/` may change between minor versions; breaking changes are
listed in the release notes. Distributions should pin a released version.

## Building a distribution

A distribution (for example a hosted service) is its own Go module that depends on a tagged
engine release, wires its own authentication, quotas and extra services through the
extension points above, and keeps its own migrations and protos in separate namespaces.

How it consumes the engine:

- **Go**: a normal module dependency on a tagged release. For local work on both at once,
  use a `go.work` file (not committed) or a temporary `replace` directive.
- **Protobuf**: distribution-only protos import the engine's protos (vendor `proto/` at the pinned
  tag, or depend on a published buf module). Use a separate package
  so the engine's packages are never redefined.
- **Container images**: build the distribution's binaries from its own repository with the same
  Dockerfile pattern (`deploy/docker/go.Dockerfile`). Engine-only images (exporter) can be
  used as published.
- **Web UI**: either serve the engine's UI as is (the default), or build it from the pinned
  engine source with the distribution's pages added. Upstream UI changes that are useful to self-hosters.
- **Migrations**: run the engine's `migrations.Postgres`/`ClickHouse` first, then the distribution's
  `Set`. Its tables may reference engine tables; never alter engine tables from that
  set. Propose the change upstream instead.

### Working across both

1. Fix bugs and build general features in the engine first (public PR), then bump the
   version in the distribution.
2. Keep the distribution free of engine copies: if you find yourself copying a file from
   here, add an extension point instead.
3. Never push private branches to the public repository. Keep them in the distribution's
   own remote.
