# ADR 0015 — Client capabilities and outcome feedback

- Status: **Proposed**
- Date: 2026-12-03

## Context
Server owners ask two questions Sancho cannot answer yet:

1. **Which client features can I rely on?** Elicitation, sampling, roots, tasks and the MCP Apps
   UI extension (`io.modelcontextprotocol/ui`) are optional client capabilities. Before building
   a form, an inline UI or a sampling-based tool, an owner wants to know what share of their
   traffic comes from clients that support it. Clients declare capabilities in
   `_meta["io.modelcontextprotocol/clientCapabilities"]` on every request (2026-07-28) or once,
   in `initialize.params.capabilities` (2025-11-25 and earlier). The SDKs already read
   `clientInfo` from the same two places but drop the capabilities.
2. **Did the call help?** Latency and errors say whether a tool *worked*, not whether its result
   was *useful*. Server authors can collect explicit signals (a "rate this" tool, thumbs in an
   MCP App, a support flow), but there is nowhere to send them and no way to tie them to the call
   they rate.

Other in-flight work uses McpEvent fields 22–24, Event fields 24–27, Dimension values 9–10 and
ClickHouse migrations 0004–0006 (ADR 0012–0014); this ADR stays out of those ranges.

## Decision

### A. Client capabilities
1. **Compact form: capability keys.** SDKs send `McpEvent.client_capabilities` (field 25), the
   keys of the client's capabilities object one level deep: every top-level key, plus
   `parent.child` for each key of an object value. Examples: `elicitation`, `elicitation.form`,
   `elicitation.url`, `sampling`, `sampling.tools`, `roots`, `roots.listChanged`, `tasks`,
   `tasks.requests`, `extensions`, `extensions.io.modelcontextprotocol/ui`. Keys whose value is
   `null` or `false` are left out. Values (settings objects, MIME type lists) are not sent: keys
   are enough to answer "supports X", stay low-cardinality and never carry user data.
   `McpEvent.client_capabilities_known` (field 26) is true when the SDK saw a capabilities object
   for the request, so "declared nothing" (known, empty) is distinguished from "not visible"
   (stateless HTTP with a pre-2026-07-28 client, where only `initialize` carries them).
2. **Source**, per request: `_meta` first (2026-07-28), else the session's `initialize`
   capabilities (2025-11-25 and earlier), else unknown. Same precedence as `clientInfo`.
3. **The collector normalizes** (`pkg/collector/capabilities.go`): trims, drops empty or
   oversize keys (> 128 bytes) and control characters, deduplicates, sorts, keeps at most 64.
   Following the 2025-11-25 spec, an `elicitation` without sub-keys also gets
   `elicitation.form` (an empty object means form mode). Sending keys without the `known` flag
   sets it, so simple SDKs only need the list.
4. **Storage**: ClickHouse `events.client_capabilities Array(LowCardinality(String))` and
   `events.client_capabilities_known Bool` (migration 0007). The rollup is unchanged: adding an
   array to the `events_1m` sort key is not possible in place, and the breakdown is not a
   dashboard-latency query.
5. **API**: `SignalsService.GetClientCapabilities(server_id, range, filters)` scans raw events
   and returns, per capability key, the calls from clients that declared it, its share of the
   calls whose capabilities are known, distinct clients and the top client names; plus total
   and known call counts (so the UI can say how representative the shares are). Raw-event
   retention bounds the range. `Event` serves the keys (field 28) and the flag (field 29); the
   Events page shows them in the detail panel.

### B. Feedback
6. **SDK call**: `feedback({ eventId | requestId, rating: 'positive' | 'negative', reason?,
   attributes?, target? })`. It never throws, is a no-op without `SANCHO_TOKEN`, and returns the
   feedback id (or nothing when dropped). To let server code and MCP Apps name the call they
   rate, SDKs expose the id of the event being recorded for the current request
   (`currentEventId()` in TypeScript via `AsyncLocalStorage`, `sancho.EventID(ctx)` in Go,
   `current_event_id()` in Python via `contextvars`).
   Authors can return it to their UI, e.g. in a result's `_meta`; Sancho never changes results
   itself. A `requestId` (JSON-RPC id, optionally with a session key) is resolved against the
   SDK's recent events in this process (bounded, last 10,000); ambiguous or unknown ids are sent
   unlinked. When the event is known, the SDK fills `target` and `session_key` from it.
7. **Wire: a new RPC, `CollectorService.ExportFeedback`**, rather than a field in
   `ExportRequest`. Feedback rides the same client-side queue, flush timer, retry and backoff
   rules as events, but is sent in its own request when there is any. An older collector answers
   `unimplemented` (or 404), which the SDK treats like `invalid_argument` (drop the feedback batch, debug log) instead
   of silently ignoring an unknown field and reporting it as accepted. It also keeps feedback
   limits and validation separate from the hot event path. Idempotent per `feedback_id`.
8. **Storage**: ClickHouse `feedback` table (ReplacingMergeTree on `feedback_id`, migration
   0007) with `event_id` (zero UUID when unlinked), `target`, `session_key`,
   `jsonrpc_request_id`, `rating`, `reason` (≤ 1 KiB), `attributes` (same bounds as event
   attributes), SDK resource columns and `retention_days` = the organization's raw-event
   retention, re-stamped with events when it changes (ADR 0007). Multiple feedback per event
   is allowed (each row counts); readers deduplicate by `feedback_id`.
   The monitor API lives in a new `SignalsService` (`proto/sancho/monitor/v1/signals.proto`)
   rather than `AnalyticsService`: it reads raw tables instead of the rollup, and a separate
   file keeps it independent of concurrent changes to `analytics.proto`.
9. **API**: `SignalsService.GetFeedbackSummary(server_id, range, targets)` returns per
   target: feedback count, positive / negative, rated calls, calls, feedback rate (rated calls /
   calls) and positive share (positive / feedback). Feedback without a target takes the target
   of its event. `SignalsService.ListFeedback` returns recent feedback (with reasons), newest
   first. `ListEvents` attaches up to 10 feedback items per event (`Event.feedback`, field 30),
   shown in the event detail. The Sancho MCP server gets `get_client_capabilities` and
   `get_feedback` tools.
10. **Tenancy**: every new monitor request carries `server_id` and goes through
    `TenantInterceptor`; queries filter by `server_id` like the other analytics. The collector
    takes the server from the token, never from the payload; `event_id` references to another
    server's events simply never join.

## Consequences
- Owners see "62 % of calls (of those with known capabilities) come from clients that support
  elicitation" and can see which clients those are. Stateless HTTP servers with
  pre-2026-07-28 clients report most calls as unknown; inferring capabilities from the
  `initialize` behind the same User-Agent (as ADR 0011 does for the client name) is a possible
  follow-up.
- The capability breakdown reads raw events, so it is slower than rollup queries on long
  ranges and limited to raw retention. A `client_capabilities_1m` rollup can be added later
  without API changes.
- `reason` is free text written by the server author's code. It is not payload capture, but
  it can contain whatever the author puts there; the SDK docs say not to put personal data in
  it. It follows event retention and is not exported to BigQuery yet (follow-up, with
  capabilities).
- SDKs: TypeScript, Go and Python implement both parts. Rust and .NET are follow-ups; they keep
  working unchanged (the new fields are optional).
