# ADR 0013 — Tool usability metrics

- Status: **Proposed**
- Date: 2026-12-03

## Context
Error rates and latency say whether a tool works. They do not say whether agents
*understand* it: whether the description and input schema lead them to the right call with the
right arguments, and whether the result fits their context. Sancho already stores everything
needed to estimate that (status, JSON-RPC error code, session key / trace id, timestamps,
response size, catalog snapshots with descriptions and schemas), so it can be answered without
SDK changes.

## Decision
1. **Metrics per tool** (`tools/call` only, raw `events`, read with `FINAL` so batches the SDK
   re-sent are not mistaken for agent retries):

   | Metric | Definition |
   |---|---|
   | Invalid params rate | calls with `status = protocol_error` and `error_code = -32602` ÷ calls |
   | input_required rate | calls with `status = input_required` ÷ calls |
   | Retry after error | failed calls (tool_error, protocol_error, timeout) followed by a call of the **same** tool in the same session within the follow-up window ÷ failed calls in sessions; `retries_recovered` counts those retries that succeeded |
   | Wrong-tool hop | failed calls followed by a call of **another** tool in the same session within the window ÷ failed calls in sessions; the hops themselves (A → B, count) are listed |
   | Result size | p50/p95 of `response_bytes` of successful calls (t-digest), and a token estimate = bytes ÷ 4 |

   Retry + hop + "nothing within the window" add up to 100 % of failed calls in sessions.
2. **Sessions**: calls are grouped by `session_key`, else `trace_id` (as tool transitions
   already do, open question 6); calls with neither count for the per-call rates but cannot be
   followed. "Next call" is the next `tools/call` of the group ordered by `(timestamp,
   event_id)`. The grouping lives in `toolCallsWithNextInSession` / `sessionGroupSQL`
   (`pkg/monitor/usability.go`) so session-outcome classification (ADR 0014) can share it.
3. **Follow-up window**: 60 s from the **end** of the failed call (`timestamp + duration`) to the
   start of the next one; configurable per request (1 s – 1 h). A next call that starts before
   the failed call ended (parallel calls) counts as within the window.
4. **Flags** (fixed thresholds, like ADR 0010's findings; computed by the monitor so the UI and
   the MCP tools agree):

   | Flag | Needs | Severity |
   |---|---|---|
   | `invalid_params` | ≥ 20 calls | warning ≥ 5 %, critical ≥ 20 % |
   | `retries` | ≥ 10 failed calls in sessions | warning, retry rate ≥ 50 % |
   | `wrong_tool_hops` | ≥ 10 failed calls in sessions | info, hop rate ≥ 30 % |
   | `input_required` | ≥ 20 calls | info ≥ 20 % |
   | `large_results` | ≥ 20 calls | warning p95 ≥ 10k tokens, critical ≥ 25k (a common host limit per tool result) |

5. **Change timeline**: ClickHouse migration 0005 adds `catalog_versions` (AggregatingMergeTree,
   min/max time per catalog hash, filled by a materialized view from `catalog_snapshots`).
   `catalog_snapshots` alone cannot tell when a version appeared: SDKs re-send the catalog at
   every start-up and the ReplacingMergeTree keeps the latest time. Versions are ordered by
   first seen; consecutive versions are diffed per tool: `added`, `removed`, `title`,
   `description`, `input_schema`, `output_schema` (schemas compared as canonical JSON). The first
   catalog is the baseline. For the 10 newest changes in the range, the tool's metrics are
   compared in two windows of equal length before and after the change: up to 7 days, never
   past the tool's previous or next change or now, at least 10 minutes. It uses the rollup
   retention and is re-stamped with the other tables (ADR 0007).
6. **API**: `AnalyticsService.GetToolUsability` with new messages only; it carries `server_id`,
   so `TenantInterceptor` checks it (ADR 0006). **MCP**: a new `get_tool_usability` tool
   (default range 7 days), and `get_health_report` adds the flags as `usability_*` findings with
   severity `info` (they say how well agents understand the tools, not whether the server works,
   so they never change the status). `show_live_dashboard` does not query them (cost per
   refresh). **Web**: a *Usability* tab on the server page.

## Consequences
- No SDK or ingest change. Metrics read raw events, so they are limited to the event retention
  (default 30 days) and cost a `FINAL` scan with a window function per request (three scans,
  plus two per compared change); fine for one server's tool calls, worth a rollup if large
  servers find it slow.
- Heuristics: an agent may retry after a timeout for good reasons, and hopping can be a valid
  fallback. That is why hops are `info` and thresholds need minimum samples. Synthetic traffic
  with random sessions (loadgen) shows hops on every tool.
- Sessions are approximate: without `session_key`, trace ids often change per request, so each
  call is its own group with no next call, and retry/hop rates of such servers read too low.
- bytes ÷ 4 underestimates tokens for non-Latin text and overestimates for dense JSON; it is a
  context-cost proxy, not a tokenizer.
- Ordering versions by first seen hides reverts (A → B → A shows only A → B) and keeps rolling
  deploys with mixed versions from flapping. Catalogs stored before migration 0005 are backfilled
  with their latest re-send time, so old changes may appear later than they happened.
- Per-organization tuning of thresholds and windows would be a settings feature later.
