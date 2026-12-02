# ADR 0010 — Inline live dashboards (MCP Apps) and agent-oriented insight tools

- Status: **Proposed**
- Date: 2026-12-02

## Context
The MCP server (ADR 0008) exposes the monitor API almost one to one: an agent that is asked
"is my server OK?" needs four or five calls and has to compare the numbers itself, and the
person only ever sees the agent's retelling of JSON. Chat hosts (Claude, ChatGPT and others)
now implement the MCP Apps extension (`io.modelcontextprotocol/ui`): a tool names a `ui://`
HTML resource in `_meta.ui.resourceUri`, and the host renders it in a sandboxed iframe that
talks to the host over postMessage. Chat columns and phones leave little room.

## Decision
1. **Agent-oriented tools** (`pkg/mcptools/insights.go`): `get_health_report`,
   `compare_periods`, `investigate_errors`. They compare with the previous period of the same
   length (or a given baseline), rank findings by severity with fixed, documented thresholds
   (minimum 20 calls per tool), group error messages by a normalized pattern, and suggest next
   calls. The **text** content is a short summary for the model; the full data is in
   `structuredContent` (`mcp.Result`). `server_id` defaults to the most recently active server.
2. **Inline views** (`pkg/mcptools/apps.go`): `show_live_dashboard` and `show_tool_details`
   share one resource, `ui://sancho/dashboard.html` (`text/html;profile=mcp-app`), which renders
   by `structuredContent.view`. The tool text tells the model a view is shown, so it does not
   repeat it.
3. **No JavaScript dependency**: the page is one self-contained HTML file embedded with
   `go:embed` and implements the MCP Apps postMessage protocol (protocol `2026-01-26`) itself,
   like `pkg/mcp` implements MCP without an SDK. No external scripts, fonts or images; the
   resource declares no CSP domains.
4. **Live = the host calls the tool again**: the view refreshes through `tools/call` via the
   host every 30 s, so tenancy and scopes are enforced exactly as for the agent, and the
   iframe never reaches Sancho. It pauses when hidden, after 20 minutes without interaction,
   and when a newer view in the same chat goes live (`BroadcastChannel`, where available).
   Hosts without `serverTools` get a static view.
5. **Protocol layer** (`pkg/mcp`): static resources (`resources/list`, `resources/read`,
   `resources/templates/list`), tool `_meta`, result `_meta`, `capabilities.extensions`, and
   `mcp.Result` (separate model text and structured content). Resource methods exist only when
   resources are configured; `Mcp-Name` on `resources/read` is checked against the URI when
   sent.

## Consequences
- 22 tools instead of 17. Every new tool is read-only and needs `analytics:read`; no new API,
  proto or tenancy surface (they call the existing AnalyticsService/ServerService RPCs).
- A live view costs about six monitor queries per refresh per open chat view; the pauses above
  bound it. Rate limits per grant would bound it further (follow-up, with ADR 0008's).
- Hosts cache UI resources; changing the page's message contract needs a new resource URI.
- Thresholds are heuristics; per-organization tuning would be a settings feature later.
- Follow-ups: render saved dashboards (all widget types) inline; elicitation-free "pin this
  view as a dashboard" button that calls `create_dashboard` (needs `dashboards:write`).
