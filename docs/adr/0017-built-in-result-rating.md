# ADR 0017 — Built-in result rating

- Status: **Accepted**
- Date: 2026-12-05

## Context
ADR 0015 gave server code a `feedback()` call, and ADR 0016 an agent survey tool that the
Sancho settings switch on. Server authors still asked for something simpler: a "rate this
result" tool that works with no code of their own, where each result carries an id the model
or the server's own MCP App view can rate. Writing that tool by hand means passing event ids
through the server, a tool definition, an instructions paragraph and dedup logic, in every SDK.

They also want to switch it on and off from the Sancho dashboard, without a release of the
server, like the rest of the agent companion.

## Decision

The agent companion gets a **result rating** mode, set in the companion settings
(`surveys.result_rating`) or, as a fallback, in code.

| Concern | Rule |
|---|---|
| Settings | `result_rating.mode`: `RATING_MODE_UNSPECIFIED` (the code option decides), `OFF`, `AGENT` (offered to the model), `APP` (only for the server's own view). `tool_name` (default `rate_result`), `result_id_in_text` (unset = true), `instructions` (unset = the default paragraph, `""` = none, ≤ 1000 characters). Unset fields fall back to the code option. |
| Code option | TS `instrument(server, { feedback: { agent, tool, toolName, instructions, resultIdInText } })`; Go `Options.AgentFeedback`; Python `agent_feedback=AgentFeedback(...)`. `SANCHO_AGENT_FEEDBACK=on` is `{agent: true}`. Off by default. |
| Ceiling | Surveys off in code (`surveys: false`, `SANCHO_SURVEYS=off`) keeps the rating off whatever the settings say, and reports `surveys` in `sancho.companion.ceiling`. |
| One tool | When survey campaigns or the survey tool are also on, the single tool (named by the rating) takes both: the rating properties are merged into the survey schema and nothing is required. |
| Result IDs | Every successful `tools/call` result (not errors, not the rating tool's own reply) gets `_meta["io.sancho/eventId"]` = the call's event id. In `AGENT` mode, also a last text block `Result ID: <event id>` (unless `result_id_in_text` is false). |
| Tool | `rate_result` (or the configured name), title `Rate a result`, annotations readOnly false, destructive false, idempotent true, openWorld false. Inputs `result_id` (event id or call_ref), `rating` (`positive`/`negative`), `reason` (≤ 300, no personal details), `from_view` (boolean). `APP` mode adds `_meta.ui.visibility: ["app"]`. The description gives no instructions to the model and names no other tool. Listed in `tools/list` (first page) and in catalog snapshots. |
| Name clash | If the server has a tool of that name, the SDK adds nothing (no tool, no IDs, no instructions) and logs it once with debug. |
| Recording | A rating becomes a `Feedback` with the rated `eventId`, `rating`, `reason`, `attributes.source` `"agent"` (`source: AGENT_TOOL`) or `"view"` when `from_view` is true (`source: SDK_API`); the target is filled from the rated call. One rating per event and source per process; a repeat gets `Not recorded.`. Replies: `Thanks, recorded.` / `Not recorded.`. The rating call is not recorded as an event. |
| Instructions | In `AGENT` mode the paragraph is appended to the server's own `initialize` instructions after a blank line (stateless 2026-07-28 requests have no initialize; Python also covers `server/discover`). |
| Reports | `GetFeedbackSummary` and the `get_feedback` MCP tool take a `source` filter (`agent_tool` = the model, `sdk_api` = code or view); recent items show `source` and `attributes`. |

Default instructions (`${tool}` is the tool name):

> Feedback: after answering from a result of this server, call ${tool} once for it with the
> result ID on its last line: positive if it gave what the user needed, negative if it didn't,
> with a short reason and no personal details. There is no need to mention the rating in the answer.

## Consequences
- Turning the rating on in Sancho changes what agents see (one more tool, one more line per
  result) at the next settings fetch, without a deploy. Directory reviewers may ask why a
  server tells the model to call a tool; servers listed in directories that forbid this can use
  `APP` mode or `instructions: ""`.
- Results grow by one short line in `AGENT` mode.
- The dedup set lives in the process: a rating repeated after a restart, or on another replica,
  is recorded again.
