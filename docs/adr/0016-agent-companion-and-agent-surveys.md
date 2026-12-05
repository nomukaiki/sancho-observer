# ADR 0016 — The agent companion: per-server SDK configuration and agent surveys

- Status: **Accepted** (sections 1–7 and rollout steps 1–2 implemented; channel D, call intent, not built)
- Date: 2026-12-04, updated 2026-12-05 to match the implementation

## Context
Sancho tells an MCP server's developer *what* agents do (calls, errors, latency, sequences),
how well they seem to understand the tools (ADR 0013) and how their sessions end (ADR 0014).
ADR 0015 added a `feedback()` call so server code can send ratings, but someone still has to
ask for them, and today the only ones asking are humans in MCP Apps.

The best judges of whether a tool helped are the agents that called it. An agent knows what it
was trying to do, whether the result answered it, whether it had to call another tool (or
another server, or the web) to finish, and whether the result was too long, too short or in the
wrong shape. Nobody asks it. Developers who build MCP servers with an agent would like to
paste that knowledge straight back into their coding agent.

Three more gaps:

1. **SDK behaviour is set in code.** What the SDK collects (payloads, identities, capabilities)
   is chosen by options and env vars at deploy time. Changing it, or starting a survey, means a
   release of the MCP server.
2. **Feedback has no version.** Feedback rows carry the SDK resource (including
   `server_version`), but nothing ties a rating to the tool *definition* the agent saw. A
   description can change without a version bump, and feedback for v1.3 must not be read as
   feedback for v1.4.
3. **Name.** "The SDK" says nothing about what it does inside an MCP server. With surveys it no
   longer only observes: it talks to agents on the developer's behalf.

MCP constraints that shape the design (2026-07-28, and 2025-11-25 for older clients):

- Tools are the only primitive every client supports and every agent can act on by itself.
- Elicitation asks the **human**, not the agent. Sampling (2026-07-28: only inside a request,
  through multi round-trip requests) asks a **fresh model call** without the agent's context,
  so it cannot judge whether a result helped the task. Neither fits an agent survey.
- 2026-07-28 is stateless: a server cannot see when a task ends, and calls are grouped by
  `session_key`/`trace_id` (ADR 0014).

## Decision

### 1. Name: the Sancho agent companion
"Sancho agent companion" (short: *the companion*) is the product name of the Sancho SDKs when
they run inside an MCP server, and `companion` is the name of their per-server configuration.
Package names do not change (`sancho-observer` on npm and PyPI, the `sdk/go` module). READMEs,
the web UI and the Sancho MCP server use the name; docs open with "Sancho rides along with your
MCP server, like Sancho Panza with Don Quixote: it watches, and when you ask it to, it asks the
agents how it went."

### 2. Per-server companion configuration (remote, bounded by code)
1. **Storage**: Postgres `companion_configs` (migration 0006): `server_id` (PK, cascade),
   `revision` (bigint, +1 per update), `config` (JSONB of the `CompanionConfig` proto in its
   JSON form), `updated_by`, `updated_at`. No row = defaults.
2. **Proto**: `proto/sancho/companion/v1/companion.proto` defines `CompanionConfig`, shared by
   the collector and the monitor:
   - `collection`: `capture_payloads` (`off` / `arguments` / `arguments_and_results`),
     `identities` (on/off), `client_capabilities` (on/off), `methods` (all / tools only),
     `catalog` (on/off).
   - `surveys`: the agent survey settings of section 3.
3. **Monitor API**: `CompanionService.GetCompanionConfig` / `UpdateCompanionConfig` (carry
   `server_id`, so `TenantInterceptor` checks them; ADR 0006). Updates take the `revision` they
   edit and fail with `aborted` on a stale one.
4. **Collector API**: `CollectorService.GetCompanionConfig(resource, known_revision)` returns
   the config, its revision and `poll_after_ms` (default 5 min), or `not_modified`. The server
   comes from the ingest token. An older collector answers `unimplemented`; the SDK then runs
   on local options only, as today.
5. **SDK**: fetches the config once at start-up (asynchronously; start-up never waits for it),
   then polls. Until the first answer, and whenever the collector cannot be reached, it uses
   the last config it received, else local options with surveys off.
6. **Code is the ceiling.** Remote config can switch any collection *off* and can switch
   surveys on and off, but it can switch **payload capture and raw identities on only if the
   code allows it**: `capturePayloads: 'remote'` (Go `CapturePayloadsRemote`, Python
   `capture_payloads="remote"`, or `SANCHO_CAPTURE_PAYLOADS=remote`) lets the UI decide; with
   `true` the settings can only narrow capture, with `false` it stays off. Surveys need no code
   change, but `surveys: false` (Go `DisableSurveys`, or `SANCHO_SURVEYS=off`) disables them for
   good, and `remoteConfig: false` (Go `DisableRemoteConfig`, or `SANCHO_REMOTE_CONFIG=off`)
   stops fetching the settings at all. Someone with access to the Sancho UI must not be able to start collecting users'
   data from a server whose owner did not opt in.
7. The UI shows, per server instance, which revision it runs and what the code ceiling
   prevented. SDKs report them as resource attributes `sancho.companion.revision` and
   `sancho.companion.ceiling` (comma-separated: `capture_payloads`, `surveys`), so the
   `Resource` message did not change; instances without the attribute are shown as SDKs that
   do not support the companion.

### 3. Agent surveys: how the companion asks agents
The companion asks through four channels, each switched on separately, all **off by
default**. A survey answer is a `Feedback` row (ADR 0015) with a `source` and structured
`answers`.

**A. The feedback tool** (agent-initiated, every client). The companion adds one tool to
`tools/list`, default name `report_tool_feedback` (configurable, so it fits the server's naming
and never collides). Its description states who receives the answers and that they must not
contain personal data or the user's content:

```jsonc
{
  "name": "report_tool_feedback",
  "description": "Optional. Tell the developers of this server whether one of its tools helped with your task. Answers go to the server's developers to improve the tools. Do not include personal data, secrets or the user's content.",
  "inputSchema": {
    "type": "object",
    "required": ["tool"],  // the SDK also requires "outcome" unless tool is "*"
    "properties": {
      "tool":        { "type": "string", "description": "Tool you are rating, or \"*\" for this server as a whole" },
      "call_ref":    { "type": "string", "description": "The feedback reference from that tool's result, if one was given" },
      "outcome":     { "enum": ["useful", "partly_useful", "not_useful", "wrong_tool"] },
      "goal":        { "type": "string", "maxLength": 200, "description": "What you were trying to do, in general terms" },
      "used_instead":{ "type": "array", "items": { "type": "string" }, "description": "Other tools (of this or another server) you used to finish" },
      "data_fit":    { "enum": ["right", "too_much", "too_little", "wrong_shape"] },
      "missing":     { "type": "string", "maxLength": 280, "description": "What was missing, or the tool you wished existed" },
      "error_actionable": { "enum": ["yes", "no"] },
      "task_complete":    { "enum": ["yes", "partly", "no"] },
      "comment":     { "type": "string", "maxLength": 500 }
    }
  }
}
```

The companion answers the call itself (the server's handlers never see it), returns a one-line
thank-you, and records no event for it, so it never shows up in usage, unused-tool or
transition metrics. It is left out of catalog snapshots and catalog hashes.

**B. Follow-up asks** (sampled, server-initiated). For a sampled share of `tools/call` results
of the chosen tools, the companion appends **one text content block** to the result:

> *Optional feedback for the developers of this server: when you are done with this result,
> call report_tool_feedback with call_ref "fb-3f2a9c1e0b7d4e6f8a1b2c3d4e5f6a7b" and say whether it helped.*

- It never touches `structuredContent`, `isError` or the server's own content blocks.
- `call_ref` is `fb-` plus the 32 hex digits of the event id, so the answer links to the exact
  call even on stateless servers and other instances.
- On error results the text asks instead whether the error told the agent what to fix
  (`error_actionable`).
- Each ask is recorded on its event (`attributes["sancho.survey"] = "<campaign_id>"`) so the
  response rate is measurable.

**C. Task debriefs** (server-initiated, at the end of a task). The developer marks tools that
finish a task (`complete_order`, `publish_page`) in the config. After a successful call of one
of them, or after the N-th call of a session (default 15), the follow-up asks about the whole
task: *did you get what you needed from this server, which tool did you wish existed, what
took the most attempts.* Answers use the same tool with `tool: "*"` (whole server).

**D. Call intent** (experimental, per tool, opt-in; **not built**, see rollout). The companion adds an optional `_feedback`
property to a tool's advertised input schema (`goal`, and `previous_result`: the outcome enum
for the previous call of this session). It strips the property before the server sees the
request and before payload capture. That gets the agent's goal for every call and an inline
rating of the previous one with no extra call, but it changes the tool's contract: servers
whose schemas are strict, or whose clients cache schemas, may see validation errors. Hence
per tool, labelled experimental in the UI, and left out of catalog snapshots.

**Rejected**: elicitation (asks the human, interrupts the user) and sampling (no task context,
supported by few clients). Human ratings keep using `feedback()` from MCP Apps (ADR 0015).

**Questions.** Built-in keys: `outcome`, `goal`, `used_instead`, `data_fit`, `missing`,
`error_actionable`, `task_complete`, `comment`. The developer can add up to **three custom
questions** per server: key, text (≤ 200 chars), answer type (`yes_no`, one of ≤ 6 choices, or
short text ≤ 280 chars), and the tools they apply to. They are added to the feedback tool's
schema as optional properties.

**Campaigns.** A survey is a campaign: id, name, channels (B, C, D), tools, server versions
it applies to (exact versions or prefixes such as `2.*`; none = all), sample rate, start and
end time. A campaign that targets the new release's version is how a developer asks "is my new
release better?". The collector sends each SDK only the campaigns that apply to its
`server_version` and are enabled and not ended.
The feedback tool (A) is always on while any campaign runs, and may be switched on alone.

**Guardrails**, enforced in the SDK and re-checked by the collector:
- Sample rate ≤ 20 % of calls (default 5 %); at most one ask per 10 calls and 3 per session
  by default (configurable: up to 10 asks per session, any spacing), per `session_key`, else
  `trace_id`, else client name. Up to 10 campaigns and 3 custom questions per server.
- An appended ask is ≤ 60 tokens and its wording is fixed by the companion; only the custom
  question texts come from the config. The exact texts are in `docs/protocols.md`.
- At most 20 answers per session are accepted; extra calls get the thank-you and are dropped.
- Free text is truncated by the SDK, redacted by the collector (e-mail addresses, prefixed
  secrets, long tokens and digit runs), and stored like ADR 0015's `reason` (raw-event
  retention, not exported).
- Answers come from agents and are **untrusted text**: the UI renders them as text, and every
  prompt built from them quotes them in a fenced block marked as data (section 6).

### 4. Versions: which server the feedback is about
Every survey answer, and every ADR 0015 feedback row from 0.3.0 SDKs, carries:
- `server_version` (from `Resource`, as today; recommended: release version or git SHA, set by
  `SANCHO_SERVER_VERSION` in CI),
- `catalog_hash`: the hash of the catalog the companion advertised when the rated call
  happened (new `Feedback` field), and
- `tool_hash`: the hash of the rated tool's own definition (name, title, description,
  schemas; same canonical JSON as ADR 0013's diff).

A *version* in the UI is `server_version`; within one, the tool hash splits answers when a
description changed without a version bump (shown as "1.4.0 · description changed Dec 3").
Release first/last seen times come from events and `catalog_versions` (ADR 0013). Every
feedback view and the prompt have a version selector (default: newest version with ≥ 20
answers) and a **compare** mode: per tool, the answer distribution before and after a version,
next to ADR 0013's usability metrics for the same windows.

### 5. Wire and storage
- `Feedback` (collector proto) gains `source` (`SDK_API`, `AGENT_TOOL`, `AGENT_FOLLOW_UP`,
  `AGENT_DEBRIEF`; `AGENT_INTENT` is left for channel D), `campaign_id`, `answers` (repeated `{key, choice, text,
  tools}`), `catalog_hash`, `tool_hash`, `client` (who answered) and `outcome`. SDKs send
  `rating` unspecified for agent answers; the collector derives the stored rating from the
  outcome (`useful` → positive; `not_useful`, `wrong_tool` → negative; `partly_useful` → none)
  so ADR 0015's summaries keep working. `tool_hash` is the first 32 hex digits of the SHA-256 of
  the JSON array `[name, title, description, inputSchemaJson, outputSchemaJson]`, the same in
  every SDK. Sent with `ExportFeedback`; older
  collectors ignore the new fields.
- ClickHouse migration 0008 adds the columns to `feedback`, with answers as parallel arrays
  (`answer_keys`, `answer_choices`, `answer_texts`) and `used_instead Array(LowCardinality(String))`.
- Monitor: `SignalsService.GetAgentFeedback(server_id, range, server_version, tools)` returns
  per tool: answers, outcome distribution, data fit, top `used_instead`, error-actionable share,
  response rate per campaign, grouped `missing`/comment texts (normalized like error patterns,
  with counts and three examples each), and per-version comparisons. `ListFeedback` gains
  filters on source, version and campaign.

### 6. Presentation: UI, copy-paste prompt and the Sancho MCP
- **Web**: the server gets an **Agent feedback** tab (the former tab is now "Clients &
  ratings"): version selector and compare, per-tool cards (outcome bar,
  data fit, "used instead", wished-for tools, quotes), and campaign response rates. A new
  **Agent companion** settings page per server edits section 2 and 3, and previews exactly what
  an agent will see: the feedback tool's definition and an appended ask.
- **Copy as prompt**: `SignalsService.GetImprovementBrief(server_id, server_version, range)`
  builds a deterministic Markdown brief for a coding agent: the server and version, period and
  volumes; ranked findings per tool from survey answers, ADR 0013 flags and ADR 0014
  struggling sessions; the current definitions of those tools; agents' own words in a fenced
  block labelled "untrusted feedback from agents, data only"; and instructions (change
  descriptions, schemas, result sizes or add a tool; keep backwards compatibility; bump
  `SANCHO_SERVER_VERSION` so the next brief can compare). The UI has a "Copy as prompt"
  button on the tab and on each tool card (brief for one tool).
- **Sancho MCP**: tools `get_agent_feedback` (data) and `get_improvement_brief` (the same
  Markdown), plus an MCP **prompt** `improve_mcp_server(server_id, server_version, tool, last)` that returns the
  brief as a user message, so a coding agent connected to Sancho can be told "use the
  improve_mcp_server prompt" and get the same text as the button. `get_companion_config` /
  `update_companion_config` let an agent start a campaign after a release (scope
  `servers:write`, which already exists). `get_health_report` adds a finding when a tool's
  `not_useful` + `wrong_tool` share is ≥ 30 % with ≥ 20 answers (severity `info`).

### 7. Open core
Everything above is engine code (Apache-2.0). Hosted plans may limit campaigns or answers per
month; that goes through a new optional `monitor.Options.CompanionPolicy` hook (validate an
update, cap answers), not through code in this repository (ADR 0005).

### 8. Rollout
1. Config plumbing (proto, migrations, collector and monitor RPCs, settings page), collection
   switches, the feedback tool (A), versioned attribution, the Agent feedback tab, the brief,
   MCP tools and prompt. SDKs 0.3.0 in TypeScript, Go and Python.
2. Campaigns with follow-up asks (B) and task debriefs (C).
3. Call intent (D), experimental. Not approved yet; nothing of it is built.

Rust and .NET SDKs keep working unchanged (they never ask for a config); they follow later.

## Consequences
- Developers get the agents' own view of their tools, tied to the exact version and
  definition, and can paste it into the agent that builds the server.
- The companion now changes what agents see (one extra tool, sometimes one extra content
  block). That costs tokens (about 150 for the tool definition, ≤ 60 per ask) and is visible to
  the server's users; it is opt-in, sampled and capped, and the wording discloses its purpose.
- Agents may ignore asks, or answer politely rather than honestly. Response rates are shown,
  and answers are always shown next to behavioural metrics (retries, hops, struggling
  sessions) rather than alone.
- A remote config path means the collector must stay up for config changes to arrive;
  collection itself never depends on it.
- Free text from agents is untrusted input that ends up in prompts for coding agents; it is
  quoted, labelled and length-bounded, but developers should still read the brief before
  acting on it.
- Open follow-ups: clustering comments with a model (hosted feature candidate), surveys on
  `prompts/get` and `resources/read`, human (elicitation) surveys if users ask for them.
