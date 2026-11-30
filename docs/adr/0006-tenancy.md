# ADR 0006 — Multi-tenancy: organizations own all data

- Status: **Accepted**
- Date: 2026-11-29

## Context
One Sancho deployment should be able to serve several teams, each seeing only its own MCP
servers, tokens, analytics and export settings: a company running Sancho for several
departments, or a hosted service built on the engine (ADR 0005). Single-tenant
deployments must keep working unchanged.

## Decision
1. **Organizations** are the tenant. `users` belong to organizations through `memberships`
   with a role: `owner` (settings, members, everything below) or `member` (servers, tokens,
   analytics).
2. **Everything belongs to an organization**: `mcp_servers.org_id` (NOT NULL), and through
   the server its ingest tokens and events; retention lives on `organizations` (ADR 0007);
   the BigQuery export is `org_bigquery_exports` (one row per organization, credentials
   encrypted with a key derived per organization). ClickHouse rows stay keyed by
   `server_id`: a server never changes organization, so `server_id` is the tenant key there.
3. **The caller is a `Principal`** (`pkg/account`) with an active organization and a role,
   stored in the request context by authentication middleware. The engine authenticates only
   the operator: `Authorization: Bearer $SANCHO_ADMIN_TOKEN`, acting in the default
   organization or the one named by `X-Sancho-Org` (`account.AdminAuth`). **How users sign
   in is not part of the engine**: a distribution authenticates them in
   `monitor.Options.Middleware` (sessions, OpenID Connect, API keys) and calls
   `account.WithPrincipal`. Requests without a Principal are rejected.
4. **Isolation in the monitor API**, checked by `TestEveryRPCIsTenantScoped`:
   - Requests with a `server_id` field (all analytics RPCs, `ListEvents`, the live stream,
     `ListTokens`, `CreateToken`) pass through `TenantInterceptor`, which checks
     `mcp_servers.org_id` before the handler runs (for streams: on every received message).
     `monitor.NewHandler` always installs it, before `Options.Interceptors`; it cannot be
     left out by a distribution.
   - `ServerService`, `SettingsService` and `AccountService` scope their SQL by `org_id`
     themselves.
   Resources of other organizations are reported as `not_found`, never
   `permission_denied`, so ids cannot be probed.
5. **Default organization** (fixed id `00000000-0000-0000-0000-000000000001`) holds
   pre-existing single-tenant data and is where the operator works by default.
6. **Quotas are an extension point**, not engine policy: `monitor.Options.Limits` is called
   inside the transaction that creates a server or token (after locking the organization
   row, so concurrent requests cannot overshoot) and bounds retention per organization.
   Without it the only bounds are the storage-wide ones (retention 1..3650 days).
7. **Audit log** (`audit_log`) records server, token and settings changes with the actor
   and client IP; owners read it with `AccountService.ListAuditEvents`.
8. Ingest tokens resolve to server **and** organization (`collector.Identity`). The future
   OTLP/HTTP endpoint (ADR 0002) uses the same tokens in `Authorization: Bearer`.

## Consequences
- A missing `org_id` filter in a new handler is the main risk; the structural test forces a
  decision for every new RPC, and the integration tests (`pkg/monitor/integration_test.go`)
  exercise every RPC across two organizations.
- Without a distribution's sign-in, a self-hosted deployment has one operator who can work
  in any organization; organizations and memberships are created through `account.Store`.
  A built-in user sign-in for self-hosters is an open question (docs/open-questions.md).
- Deleting a server makes its events unreachable immediately; they age out with retention.
