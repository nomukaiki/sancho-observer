# Sancho MCP server

Sancho is itself an MCP server: agents can query your MCP analytics and build the dashboards
you see in the web app. Decision record: [ADR 0008](adr/0008-mcp-server.md).

- **URL**: `https://<your Sancho domain>/mcp` (same origin as the web app). Locally:
  `http://localhost:8080/mcp`.
- **Transport**: Streamable HTTP, stateless, JSON responses. Protocol revisions 2026-07-28
  and 2025-11-25 (also 2025-06-18 / 2025-03-26).
- **Sign-in**: OAuth 2.1. Your MCP client opens the browser, you sign in exactly as in the
  web app, then approve the client on a consent page. The connection acts in the
  organization you were working in when you approved it; connect again to use another one.
  Static alternative for clients that support headers: `Authorization: Bearer
  $SANCHO_ADMIN_TOKEN` (operator; default organization, or the one named by `X-Sancho-Org`).
- **Enable it**: set `SANCHO_PUBLIC_URL` on the monitor to the origin people open (Compose sets
  `http://localhost:8080`; the production overlay sets `https://$SANCHO_DOMAIN`), and
  `SANCHO_COLLECTOR_URL` if MCP servers reach the collector elsewhere.

## Connect a client

```bash
claude mcp add --transport http sancho https://sancho.example.com/mcp
```

In Claude (web/desktop): *Settings → Connectors → Add custom connector* with the same URL.
Any client that implements MCP authorization discovers everything from the URL.

## Tools

| Tool | Scope | What it does |
|---|---|---|
| `list_servers` | `analytics:read` | MCP servers with ids and last event time |
| `get_overview` | `analytics:read` | Requests, errors, error rate, latency percentiles, distinct clients/tools |
| `get_timeseries` | `analytics:read` | Metrics per time bucket, optionally split by a dimension |
| `get_breakdown` | `analytics:read` | Top values of a dimension (tool, client, status, …) with stats |
| `get_catalog_usage` | `analytics:read` | Catalog items with usage, including never-called tools |
| `get_tool_transitions` | `analytics:read` | Which tool agents call after which |
| `get_client_capabilities` | `analytics:read` | Share of requests whose client supports elicitation, sampling, roots, MCP Apps UI, … (ADR 0015) |
| `get_feedback` | `analytics:read` | Outcome feedback per tool (feedback rate, positive share) and recent reasons (ADR 0015); `source` splits model ratings (`agent_tool`) from code or view ratings (`sdk_api`, ADR 0017) |
| `get_agent_feedback` | `analytics:read` | What agents said about each tool through the agent companion's surveys, per tool, server version and campaign (ADR 0016) |
| `get_improvement_brief` | `analytics:read` | A Markdown brief for the agent that maintains the server: ranked problems, agents' words, the current definitions and what to deliver |
| `get_companion_config` | `analytics:read` | The server's agent companion settings and the SDK instances applying them |
| `update_companion_config` | `servers:write` | Change what the SDK collects and the agent surveys (feedback tool, campaigns, questions, result rating) |
| `plan_experiment` | `servers:write` | Plan an improvement experiment: hypothesis, tools, the metric that should move, guardrails and up to three of the agent's own survey questions; returns what agents will see, baseline numbers and an estimate (ADR 0023) |
| `start_experiment` | `servers:write` | Start a draft: its survey campaign joins the companion settings (refused unless the server lets agents start experiments) |
| `get_experiment_result` | `analytics:read` | Baseline vs candidate version per metric with 95 % intervals, guardrails, a verdict when ready and when to check again |
| `list_experiments` | `analytics:read` | A server's experiments with outcomes, lessons and whether the conclusion matched the data |
| `conclude_experiment` | `servers:write` | End an experiment with an outcome, a lesson and Sancho's reverse ask (did it meet your objective, did Sancho help) |
| `get_survey_library` | `analytics:read` | Starter questions and reviewed questions from experiments that improved servers |
| `list_events` | `analytics:read` | Raw requests, newest first (never arguments/results) |
| `get_health_report` | `analytics:read` | For agents: status, headline numbers vs the previous period, ranked findings, next calls |
| `compare_periods` | `analytics:read` | For agents: per-tool (or any dimension) before/after with flags; judges a release |
| `investigate_errors` | `analytics:read` | For agents: failed requests grouped into problems (tool, status, code, message pattern) |
| `get_tool_usability` | `analytics:read` | For agents: how well agents understand each tool (invalid params, retries/hops after errors, input_required, result tokens) and description/schema changes with before/after metrics |
| `get_session_outcomes` | `analytics:read` | For agents: how sessions end (clean, struggling, abandoned), per client and tool, example sessions with links |
| `show_live_dashboard` | `analytics:read` | Inline live dashboard of a server (MCP Apps), text summary for the model |
| `show_tool_details` | `analytics:read` | Inline live view of one tool: latency, errors, clients, before/after tools |
| `list_dashboards`, `get_dashboard` | `analytics:read` | Dashboards and their widgets |
| `create_dashboard`, `update_dashboard`, `delete_dashboard` | `dashboards:write` | Manage dashboards |
| `add_widget`, `update_widget`, `remove_widget` | `dashboards:write` | Edit widgets |
| `register_server` | `servers:write` | Register an MCP server; returns its id, `SANCHO_ENDPOINT` and the `sancho tokens create` commands that put its token in a secret store |
| `create_ingest_token` | `servers:write` | The `sancho tokens create` commands for a registered server (the token itself only with `return_token: true`, which needs `tokens:write`) |

Common arguments: `server_id`; time range `last` (`"1h"`, `"24h"`, `"7d"`) or RFC 3339
`start`/`end`; `filters` such as `{"tool": ["search"], "status": ["tool_error"]}`. Dimensions:
`tool`, `method`, `status`, `client`, `client_version`, `protocol_version`, `transport`,
`server_version`, `user`, `account` (pseudonymous ids set by the server author, [ADR 0012](adr/0012-user-and-account-context.md);
filters and splits by them read raw events). Stats include `active_users` / `active_accounts`
when the server sends them.

`server_id` is optional on the agent and inline-view tools: they default to the server that
sent data most recently.

Widgets: `stat`, `time_series`, `breakdown`, `transitions`, `catalog`, `events`, each with
optional `metric`, `dimension`, `filters`, `limit`, `width` (1–12 grid columns) and
`server_id`. Dashboard tools return the dashboard's web URL (`/#/dashboards/<id>`).

## Prompts

`improve_mcp_server` (arguments `server_id`, optional `server_version`, `tool`, `last`) returns
the improvement brief as a user message, so a person can start the work from their client's
prompt menu. The web app's *Agent feedback* tab has the same brief behind a copy button.

`run_improvement_loop` (argument `server_id`) returns the steps of the improvement loop (brief,
plan, start before release, release with a new version, measure, conclude) followed by the
brief, for a coding agent that should improve the server one tested change at a time (ADR 0023).

## Tools written for agents

`get_health_report`, `compare_periods` and `investigate_errors` answer the questions agents get
asked ("is my server OK?", "did the release break anything?", "why does `search` fail?") in one
call. Their text result is a short summary the model can quote (status, numbers with the
previous period, findings ranked critical → warning → info, and suggested next calls); the full
data is in `structuredContent`. Findings need at least 20 calls per tool, so quiet tools do not
raise alarms: a tool fails when ≥ 10 % of its calls fail (critical from 25 %), gets slower when
its p95 is ≥ 1.5× and ≥ 100 ms above the baseline. `investigate_errors` reads up to 1,000 failed
requests (newest first) and groups messages after replacing ids, numbers and quoted values.

`get_tool_usability` ([ADR 0013](adr/0013-tool-usability-metrics.md)) tells a server owner which
tools agents misunderstand: the share of calls rejected as invalid params (-32602), how often
agents call the same tool again (retry) or another tool (hop) within 60 s of a failure in the
same session, the input_required rate, and result size as p50/p95 tokens (bytes ÷ 4). It lists
when a tool's description or schema changed, with the same metrics in equal windows before and
after, so an agent can check whether a rewrite helped. Default range: 7 days. Flags need 20
calls (or 10 failures in sessions); `get_health_report` repeats them as `usability_*` findings
with severity `info`, which never change the server's status.
`get_session_outcomes` classifies agent sessions ([ADR 0014](adr/0014-session-outcomes.md)):
calls grouped by session key, else trace id, else stdio server instance, split after 30 idle
minutes (`idle_minutes`). A session is *abandoned* when it ends right after a failure, timeout
or cancellation, *struggling* when a tool failed 3+ times, the same tool ran 8+ times in a row or
it made 20+ calls with at most 2 tools, otherwise *clean*; sessions still inside the idle window
are *ongoing*. It returns the mix with shares of ended sessions, calls and duration per session,
the tools that most often end abandoned sessions, per-client outcomes and example sessions
(filter with `outcome`, `tool`, `client`) whose `url` opens their events in the web app.
`get_health_report` adds a sessions line and raises a finding when at least 20 sessions ended and
≥ 15 % were abandoned (critical from 35 %) or ≥ 20 % struggled.

## Inline live dashboards (MCP Apps)

`show_live_dashboard` and `show_tool_details` carry `_meta.ui.resourceUri =
ui://sancho/dashboard.html`. Hosts that support the MCP Apps extension
(`io.modelcontextprotocol/ui`; Claude, ChatGPT and others) render that page in a sandboxed
iframe inside the chat; the model only gets a one-paragraph summary. Other hosts show the
summary as text.

The page is built for a chat column (one column on a phone, four KPIs in a row from 520 px):
status, calls, error rate, p95 and clients compared with the previous period, a calls/errors
bar chart with tap-to-read values, up to three findings and the busiest tools. Tapping a tool
opens its details (latency percentiles, top error patterns, which tools come before and after
it, clients). People can switch the range (1h, 6h, 24h, 7d) and the server, ask Claude about
what they see (`ui/message`), and open the page in Sancho (`ui/open-link`).

- **Live**: the view calls its own tool again through the host every 30 s (`tools/call`), so it
  never reaches Sancho directly and needs no CSP exceptions. It pauses while hidden, after
  20 minutes without interaction, and when a newer view in the same chat goes live.
- **Theme**: follows the host (`hostContext.theme` and its style variables), Sancho's palette
  otherwise.
- **Self-contained**: one HTML file (`pkg/mcptools/ui/dashboard.html`, embedded in the binary)
  with no external scripts, fonts or images. It implements the MCP Apps postMessage protocol
  (`ui/initialize`, tool input/result notifications, size changes) itself, so the engine keeps
  no JavaScript dependencies. Names from MCP traffic are inserted as text, never as HTML.
- When a widget changes what the person looks at (range, tool), it tells the model with
  `ui/update-model-context`.

## Let an agent connect an MCP server

*MCP servers → Add MCP server* in the web app shows a prompt to paste into the coding agent
that works on the MCP server's code (Claude Code, Cursor, …). With Sancho connected as above,
the agent finds the server's name and repository, calls `list_servers`, then
`register_server` (or `create_ingest_token` if it is already registered), and sets
`SANCHO_ENDPOINT` in the server's environment. The token never passes through the model: the
result carries a `commands` object with the exact [`sancho tokens create`](cli.md) command for
each destination (`pipe`, `gcp_secret`, `github_secret`, `env_file`, plus `login`), which the
agent runs or shows to the person, and the storage instructions (`next_steps`), so the prompt
stays short and the steps can change with the SDKs ([ADR 0021](adr/0021-command-line-client.md)).

`return_token: true` returns the raw token in the result as before. It needs the
`tokens:write` scope, which the consent page lists separately ("Create ingest tokens and show
them to the application"); use it only where no command line is available.

Tokens are ordinary ingest tokens (write-only, listed and revocable on the server's Setup
tab, optionally expiring). `SANCHO_ENDPOINT` is the monitor's `SANCHO_COLLECTOR_URL` (default
`SANCHO_PUBLIC_URL`, right when the collector shares the web origin as in production;
Compose sets `http://localhost:8081`). Connections approved before `servers:write` existed
lack the scope: the tools answer `insufficient_scope` and the client asks to approve again.

## Endpoints on the public origin

| Path | Purpose |
|---|---|
| `POST /mcp` | MCP endpoint (GET/DELETE answer 405) |
| `GET /.well-known/oauth-protected-resource[/mcp]` | RFC 9728 resource metadata |
| `GET /.well-known/oauth-authorization-server` | RFC 8414 authorization-server metadata |
| `/oauth/authorize` | Authorization + consent (PKCE S256 required) |
| `POST /oauth/token` | Code exchange, refresh (rotating) |
| `POST /oauth/register` | Dynamic client registration (for 2025-era clients) |
| `POST /oauth/revoke` | Token revocation |
| `POST /oauth/device_authorization` | Device authorization (RFC 8628), for the `sancho` CLI's `login --device` |
| `/oauth/device` | Page where a person enters and approves a device code |
| `GET /.well-known/oauth-protected-resource/api` | Resource metadata of the monitor API (`/api`), used by the CLI |
| `/oauth/login` | Admin-token sign-in page (single-tenant build only) |

`serverInfo.icons` points clients to the windmill logo served by the web UI on the same
origin: `<origin>/icon-256.png` first (PNG, which every client renders), then
`<origin>/logo.svg`. Clients fetch it themselves, so it must be reachable without signing in.
Distributions can report other icons with `mcpserver.Options.Icons`.

Clients may also identify themselves with a Client ID Metadata Document (an https
`client_id`); Sancho fetches it from public addresses only.

## Security notes

- Access tokens last 1 hour, refresh tokens 30 days; refresh tokens rotate, and reuse of an
  old one revokes the whole grant. Postgres stores only SHA-256 hashes.
- Tokens are bound to one resource (RFC 8707): `<origin>/mcp` for MCP clients, or
  `<origin>/api` for the built-in `sancho-cli` client. An `/mcp` token is not accepted by the
  monitor API and an `/api` token not by `/mcp`. Only native clients (loopback redirect URIs,
  RFC 8252) may ask for `/api`.
- Every monitor RPC needs a scope when the caller is an OAuth grant
  (`monitor.ScopeInterceptor`); settings and member management stay web-only.
- Codes and tokens store the organization they were granted in (`org_id`, deleted with the
  organization). Every MCP request rebuilds the caller (`account.Principal`) from the grant
  and checks the membership again, so removing a member revokes their agents' access.
- The tools call the monitor API in-process with the same tenant check and interceptors as
  the web app, so the agent can see and change exactly what the signed-in user can in that
  organization.
- `Origin` is checked on `/mcp` and on the consent/sign-in forms; the pages cannot be framed.

## Building a distribution

`pkg/mcpserver.Register` mounts everything. A distribution with its own sign-in passes an
`oauth.SignIn` whose `CurrentUser` returns the `account.Principal` of the app session (user
and active organization) and whose `StartSignIn` redirects to the app's sign-in page with a
return path. By default `mcpserver` turns each grant back into a Principal with
`mcpserver.PrincipalContext` (membership checked with `account.Store`); a distribution can
replace that with `mcpserver.Options.Context`. See [open-core.md](open-core.md).

To see how agents use a hosted Sancho MCP server, pass `mcpserver.Options.Observer`: it gets
the tool list once (`Started`) and one `mcp.Observation` per answered request (method, tool,
resource URI, status, error, client, protocol version, sizes, duration, traceparent). It gets no arguments
or results. The stock `cmd/monitor` sets none.
