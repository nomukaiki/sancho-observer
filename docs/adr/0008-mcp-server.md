# ADR 0008 — Sancho MCP server: analytics and dashboard tools at `/mcp`, OAuth from the app

- Status: **Proposed**
- Date: 2026-11-30

## Context
People want to ask an agent about their MCP analytics ("which tools fail most since
yesterday's release?") and to have the agent build the dashboards they look at. MCP clients
(Claude, Claude Code, IDEs) connect to remote MCP servers over Streamable HTTP and
authenticate with OAuth 2.1 as described in the MCP authorization spec. The owner wants the
MCP server to live on the same domain as the app, under `/mcp`, and to use the same sign-in
as the app.

## Decision
1. **Served by the monitor** at `https://<domain>/mcp` (nginx proxies `/mcp`, `/oauth/` and
   the OAuth `/.well-known/` documents to the monitor next to `/api/`). No new service: the
   MCP server is a thin layer over the monitor API.
2. **Protocol**: stateless Streamable HTTP, JSON responses only (`pkg/mcp`, no SDK
   dependency). Supports **2026-07-28** (`server/discover`, per-request `_meta`, required
   `MCP-Protocol-Version`/`Mcp-Method`/`Mcp-Name` headers validated against the body,
   `resultType`, `ttlMs`/`cacheScope`) **and 2025-11-25** (plus 2025-06-18/2025-03-26:
   `initialize`, `notifications/initialized`) without server-side sessions. GET/DELETE answer
   405. `Origin` must be the public origin when present.
3. **Tools call the monitor API in-process** through Connect clients over an in-memory
   transport, against the same handler and **interceptors** as the UI. Authorization and
   tenant checks therefore apply identically to the UI and to agents; the MCP layer only
   turns the OAuth grant into the caller identity the interceptors expect
   (`mcpserver.Options.Context`).
4. **Tools** (`pkg/mcptools`): analytics (`list_servers`, `get_overview`, `get_timeseries`,
   `get_breakdown`, `get_catalog_usage`, `get_tool_transitions`, `list_events`) and
   dashboards (`list_dashboards`, `get_dashboard`, `create_dashboard`, `update_dashboard`,
   `delete_dashboard`, `add_widget`, `update_widget`, `remove_widget`), and server setup
   (`register_server`, `create_ingest_token`). Read-only tools carry
   `readOnlyHint`; deletes carry `destructiveHint`. Arguments/results capture rules of the
   SDK do not apply here: tool results contain analytics, never raw payloads
   (`arguments_json`/`result_json` are dropped from `list_events`).
5. **Dashboards are a monitor feature**, not MCP-only: `sancho.monitor.v1.DashboardService`
   stores dashboards in Postgres (`dashboards`, widgets as protojson in `jsonb`, an
   optimistic-concurrency `version`) and the web UI renders them. Widgets are declarative
   queries over the existing analytics RPCs (stat, time series, breakdown, transitions,
   catalog, events), so the UI and agents share one model.
6. **OAuth: Sancho is the authorization server for its own MCP endpoint** (`pkg/oauth`):
   - RFC 9728 protected-resource metadata at `/.well-known/oauth-protected-resource/mcp`
     (and the root form); `401` carries `WWW-Authenticate: Bearer resource_metadata=…, scope=…`;
     missing scope → `403 insufficient_scope`.
   - RFC 8414 metadata at `/.well-known/oauth-authorization-server`; issuer = public origin;
     `iss` in authorization responses (RFC 9207).
   - Authorization code + **PKCE S256 only**, public clients, `resource` (RFC 8707) bound into
     codes and tokens and checked on every MCP request (audience = `<origin>/mcp`).
   - Client registration: **Client ID Metadata Documents** (fetched with an SSRF-safe client:
     public IPs only, no redirects, 64 KiB, 5 s) and **Dynamic Client Registration** for
     2025-era clients. Redirect URIs: https, loopback http (any port, RFC 8252), or a private
     app scheme.
   - Opaque tokens (`sat_…` access 1 h, `srt_…` refresh 30 d with rotation and reuse
     detection that revokes the family); Postgres stores only SHA-256 hashes. Revocation
     endpoint (RFC 7009).
   - Scopes: `analytics:read`, `dashboards:write`, `servers:write` (registering MCP servers
     and creating ingest tokens, so a coding agent can connect the server it works on; the
     web app offers a prompt for that). An explicit **consent page** shows the
     client, its redirect host, the account and the scopes (CSRF token + Origin check,
     `frame-ancestors 'none'`).
7. **"The same OAuth as the app"**: the authorization endpoint never authenticates users
   itself; it asks a `oauth.SignIn` hook for the user signed in to the app in this browser,
   and if there is none, sends the browser through the app's own sign-in and back.
   - Stock engine (admin-token mode): `oauth.AdminTokenSignIn` — a sign-in form for
     `SANCHO_ADMIN_TOKEN`, remembered in a short-lived signed cookie.
   - With accounts (a distribution's sign-in, for example Google in the hosted service): a
     `SignIn` backed by the app's session that returns the session's `account.Principal`
     and redirects to the app's sign-in page with a return path when there is none.
   - On every MCP request `mcpserver` rebuilds the `Principal` (user, organization, role)
     from the grant and checks the membership again (`account.Store.MemberRole`), so
     removed members and disabled organizations lose access immediately.
   - `Authorization: Bearer $SANCHO_ADMIN_TOKEN` is also accepted on `/mcp` (operator), for
     clients configured with a static header.
   - With neither an admin token nor a sign-in provider (local development), `/mcp` is open,
     like the API.

## Consequences
- `SANCHO_PUBLIC_URL` (the origin users open, e.g. `https://app.sancho.observer`) is required
  for MCP; it is the OAuth issuer and the token audience.
- One more path set on the public origin: `/mcp`, `/oauth/*`, `/.well-known/oauth-*`.
- Tenancy ([ADR 0006](0006-tenancy.md)): `dashboards` has an `org_id` and every
  `DashboardService` RPC is scoped to the caller's organization like `mcp_servers`. The
  OAuth `SignIn` hook returns an `account.Principal`; its organization is stored in
  `org_id` on codes and tokens (deleted with the organization), so one authorization acts
  in exactly one organization. To use another organization, the user connects again after
  switching. The operator signs in to the default organization; with the admin token as a
  static bearer, `X-Sancho-Org` picks another one, as on the API.
- DCR is deprecated in 2026-07-28 but kept for older clients; it can be disabled later.
- Follow-ups: UI to list/revoke connected MCP clients, rate limits on `/oauth/register` and
  `/oauth/token`. MCP Apps (inline dashboard widgets) and agent-oriented insight tools:
  [ADR 0010](0010-mcp-apps-and-agent-insights.md).
