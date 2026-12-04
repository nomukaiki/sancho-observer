# ADR 0014 — Session outcomes as a proxy for agent satisfaction

- Status: **Proposed**
- Date: 2026-12-03

## Context
Error rates and latency say whether single requests work, not whether an agent got its job
done. An agent that retries a failing tool five times and then gives up looks, per request,
like a 5 % error rate; to the person who asked the agent, it was a failure. MCP has no
feedback channel from the agent's user, so the closest observable signal is how a *session*
of calls ends.

MCP 2026-07-28 is stateless: there is no protocol session and no `Mcp-Session-Id`. Sancho
already groups tool sequences by the SDK-provided `session_key` (old session id, task
handle or an SDK heuristic), else by `trace_id` (from `_meta.traceparent`); open question 6
asked whether to add an idle-gap heuristic.

## Decision
1. **Grouping** (`pkg/monitor/sessionize.go`, kept free of ClickHouse and protobuf so it can
   later be shared with the tool-usability metrics of ADR 0013):
   - Calls are `tools/call`, `prompts/get` and `resources/read`. Discovery and housekeeping
     requests (`initialize`, `tools/list`, `ping`, …) do not count: a trailing `ping` must not
     hide that the last real call failed.
   - Group key, in order: `session_key`; else `trace_id`; else, **for stdio servers only**,
     `instance_id` (a stdio process serves exactly one client). Streamable HTTP calls with
     neither key are *ungrouped*: one instance serves many clients, so instance + client name
     would merge unrelated agents. Their count is returned (`ungrouped_calls`) so the
     coverage is visible.
   - **Idle gap: yes.** Within a group, a gap of more than the idle window (default **30 min**,
     60 s – 24 h per request) between the end of one call and the start of the next starts a
     new session. Long-lived session keys and stdio processes would otherwise turn a day of
     work into one session, and abandonment needs an end.
2. **Outcomes**, in this precedence. A call *fails* when its status is `tool_error`,
   `protocol_error`, `timeout` or `cancelled` (cancellation counts here, unlike the error
   rate: the agent did not get what it asked for). `input_required` is not a failure.
   - **ongoing** — less than the idle window passed between the session's last call and the
     end of the range (or now). Not classified yet.
   - **abandoned** — the last call failed and nothing followed within the idle window.
   - **struggling** — did not end on a failure, but any of: one tool failed **≥ 3** times
     (`repeated_failures`); the same tool was called **≥ 8** times in a row (`loop`); **≥ 20**
     calls for **≤ 2** distinct tools (`low_diversity`).
   - **clean** — everything else, including sessions that recovered from failures
     (`recovered` signal).
   Every session also carries its signals (including `ended_on_failure`, `recovered`) and the
   tool behind a struggle, so the classification is explainable.
3. **Query time, no new tables.** `AnalyticsService.GetSessionOutcomes`, `ListSessions` and
   `ListSessionEvents` read raw `events` ordered by (group, key, time) and classify in Go. Up
   to 200,000 calls are analysed per request; beyond that the result is marked `truncated`
   (and the last, possibly partial group is dropped). No ClickHouse migration and no Postgres
   change. Requests carry `server_id`, so `TenantInterceptor` scopes them like every other
   analytics RPC.
4. **Views**: outcome mix over time (sessions counted in the bucket of their first call),
   calls and duration per session (avg, p50, p95), per client (client of the first call) and
   per tool: sessions that called it, sessions *ending* on it by outcome (which tool most
   often ends abandoned sessions) and sessions that struggled with it. Filters are limited to
   dimensions that are constant within a session (client, client version, protocol,
   transport, server version); filtering by tool or status would cut sessions apart.
   `ListSessionEvents` returns all requests of a session's key between its first and last
   call, including `tools/list` and friends, for the click-through.
5. **Agents**: the `get_session_outcomes` MCP tool, and `get_health_report` adds a session
   line and findings when at least 20 sessions ended: *abandoned* ≥ 15 % (warning, critical
   from 35 %), *struggling* ≥ 20 % (warning). The live dashboard (`show_live_dashboard`) does
   not run the session query on its 30-second refresh.

## Consequences
- Session outcomes are a heuristic proxy, not satisfaction. A session that ends on a
  failure may have been finished anyway (the agent answered from what it had), and a clean
  session may have produced a useless answer. The thresholds are documented constants; tune
  them (or make them per-organization settings) once real data shows where they mislead.
- Quality depends on keys. With trace ids per request (some clients start a trace per tool
  call), sessions degrade to single calls and "abandoned" approaches the failure rate;
  stateless HTTP servers without SDK session keys are ungrouped altogether. `ungrouped_calls`
  and the calls-per-session distribution make this visible. SDK heuristics for `session_key`
  (client instance id in `_meta`, conversation ids where hosts send them) improve it without
  engine changes.
- Sessions that started before the range are cut at its start; a session whose last call is
  near the end of a *past* range is reported ongoing even if it continued later.
- Query cost grows with raw events in the range. If it becomes a problem: a session table
  filled by a periodic job (ClickHouse migration `0006`), not a materialized view, because
  sessions only end after the idle window.
- ReplacingMergeTree duplicates of SDK retries are dropped while sessionizing (same event id
  as the previous call), so they do not fake loops.
