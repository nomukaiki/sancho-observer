# Protocols

Both protocols are protobuf services in `proto/`, served with [Connect](https://connectrpc.com):
the same endpoint accepts the Connect protocol (HTTP/1.1 or 2, JSON or binary), gRPC and
gRPC-Web. Generated code: Go in `gen/go`, TypeScript in `web/src/gen`.

| Package | Direction | Services |
|---|---|---|
| `sancho.collector.v1` | SDK → collector | `CollectorService.Export`, `CollectorService.ExportFeedback`, `CollectorService.GetCompanionConfig` |
| `sancho.monitor.v1` | UI → monitor | `ServerService`, `AnalyticsService`, `SignalsService`, `LiveService`, `SettingsService`, `CompanionService` |
| `sancho.companion.v1` | shared | `CompanionConfig`: agent companion settings (ADR 0016) |
| `sancho.account.v1` | UI → monitor | `AccountService`: current user, organization, members, audit log |
| `sancho.mcp.v1` | shared | `CallStatus`, `Transport`, `ClientInfo` |

## Collection protocol (for SDK authors)

An SDK needs nothing but an HTTP client:

```bash
curl -X POST "$SANCHO_ENDPOINT/sancho.collector.v1.CollectorService/Export" \
  -H "Authorization: Bearer $SANCHO_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "resource": {"sdkName": "sancho-python", "sdkVersion": "0.1.0", "sdkLanguage": "python",
                 "serverName": "issue-tracker", "serverVersion": "1.4.0", "instanceId": "8f0c…"},
    "events": [{
      "eventId": "0f9d6b1e-6f53-4a7e-9a0e-3c1b7c2f1d11",
      "startTimeUnixNano": "1795944255105404000",
      "durationUs": "1530",
      "method": "tools/call",
      "target": "search_issues",
      "status": "CALL_STATUS_OK",
      "client": {"name": "claude-code", "version": "2.3.1"},
      "protocolVersion": "2026-07-28",
      "transport": "TRANSPORT_STDIO",
      "traceId": "4bf92f3577b34da6a3ce929d0e0e4736",
      "spanId": "00f067aa0ba902b7",
      "requestBytes": 412,
      "responseBytes": 9811
    }]
  }'
# → {"acceptedEvents": 1}
```

Binary protobuf (`Content-Type: application/proto`) is smaller and preferred when the SDK
has a protobuf runtime. 64-bit integers are strings in JSON; enums are their names.

### What an SDK must do

| Concern | Rule |
|---|---|
| Config | `SANCHO_TOKEN` (no token → no-op), `SANCHO_ENDPOINT`. |
| Event per request | One `McpEvent` per completed request (request + response). Notifications optional. |
| Client identity | `_meta["io.modelcontextprotocol/clientInfo"]` on each request (2026-07-28); `initialize.clientInfo` for older sessions. SDKs also send the request's HTTP `User-Agent` (`user_agent`); when a request has no client (stateless HTTP), the collector infers it from that and marks the event `client_inferred` (ADR 0011). |
| User context | Only what the server author sets (identify resolver / per-request setter): `userId`, `accountId` (hashed by default: first 32 hex chars of HMAC-SHA256 keyed with `SANCHO_IDENTITY_SALT`, else SHA-256; raw only after an explicit opt-out), up to 8 low-cardinality `traits`. Never captured automatically (ADR 0012). |
| Client capabilities | `client_capabilities`: the keys of the client's capabilities object one level deep (`elicitation`, `elicitation.url`, `sampling`, `extensions.io.modelcontextprotocol/ui`, …; never values), from `_meta["io.modelcontextprotocol/clientCapabilities"]` or `initialize`; `client_capabilities_known: true` when a capabilities object was seen (ADR 0015). |
| Tracing | Use `_meta.traceparent` when present, else generate trace/span ids. |
| Session key | `Mcp-Session-Id` (pre-2026-07-28), task handle, or an SDK heuristic; may be empty. |
| Status | `isError: true` → `TOOL_ERROR`; JSON-RPC error → `PROTOCOL_ERROR` + `errorCode`; `resultType: "input_required"` → `INPUT_REQUIRED`. |
| Batching | Flush every ~2–5 s or 100 events, max 1000 per request; bounded queue, drop oldest. |
| Retries | `unavailable` / `resource_exhausted` / network errors: retry the same batch (same `eventId`s) with exponential backoff, honour `backoffMs`. `unauthenticated`: stop sending, log once to stderr. `invalid_argument`: drop the batch. |
| Catalog | Send a `CatalogSnapshot` (tools/prompts/resources + a stable hash) at start-up and when it changes. |
| Feedback (optional) | A `feedback()` call queues a `Feedback` (rating, event id or JSON-RPC id, reason ≤ 1 KiB, attributes); send it in the same flush cycle via `ExportFeedback` (max 1000 per request, same retry rules). `unimplemented`/404 (older collector): drop. Expose the current request's event id to handlers so authors can name the call (ADR 0015). |
| Payloads | Only with explicit opt-in; redact, truncate (64 KiB each). |
| Agent companion (optional) | Fetch `GetCompanionConfig` and apply it within the code's ceiling; see below (ADR 0016). |
| Safety | Never throw into the host, never write to stdout, flush on shutdown best-effort. |

Collector limits: 8 MiB body, 1000 events and 5 catalogs per batch, timestamps within
7 days back / 1 hour ahead. Rejected events are listed in `rejectedEvents` with a reason;
the rest of the batch is stored.

### Agent companion (ADR 0016)

The SDKs are called the **Sancho agent companion** in user-facing text. The companion settings
are stored per server in Sancho and fetched by the SDK:

```bash
curl -X POST "$SANCHO_ENDPOINT/sancho.collector.v1.CollectorService/GetCompanionConfig" \
  -H "Authorization: Bearer $SANCHO_TOKEN" -H "Content-Type: application/json" \
  -d '{"resource": {…same as Export…}, "knownRevision": "0"}'
# → {"revision": "4", "config": {"collection": {…}, "surveys": {…}}, "pollAfterMs": 300000}
#   or {"notModified": true, "pollAfterMs": 300000}
```

The collector returns the *effective* configuration for the resource's `serverVersion`:
disabled, ended and other-version campaigns are left out. Fetch at start-up, again when the
server version becomes known (with `knownRevision: "0"`), then every `pollAfterMs` (clamped to
1 min – 1 h; 5 min after a failure). `unimplemented`/404: stop fetching and use local options.

| Concern | Rule |
|---|---|
| Ceiling | Code options win: payload capture `true` / `false` / `remote` (default `false`; `remote` lets the settings decide), surveys on/off (`SANCHO_SURVEYS=off`), remote settings on/off (`SANCHO_REMOTE_CONFIG=off`). The settings can only narrow `true`, never widen `false`. |
| Reporting | Resource attributes `sancho.companion.revision` (applied revision, `"0"` before the first fetch) and `sancho.companion.ceiling` (comma-separated settings the code blocked: `capture_payloads`, `surveys`). |
| Collection switches | `capturePayloads` (`OFF`, `ARGUMENTS`, `ARGUMENTS_AND_RESULTS`), `identities`, `clientCapabilities`, `catalog` (unset = on), `methods: METHOD_SCOPE_CALLS_ONLY` (record only `tools/call`, `prompts/get`, `resources/read`). |
| Feedback tool | When `surveys.feedbackTool` is on or a campaign is active, add the tool `report_tool_feedback` (or `surveys.toolName`) to the first page of `tools/list` unless the server has a tool of that name. Answer its calls in the SDK (never reach the server, never recorded as events) and queue a `Feedback` with `source`, `outcome`, `answers`, `client`, `catalogHash`, `toolHash` (first 32 hex of SHA-256 of the JSON array `[name, title, description, inputSchemaJson, outputSchemaJson]`). At most 20 answers per agent session. |
| Follow-up asks | For an active campaign with `followUp`, append one text block to a sampled `tools/call` result (rate `sampleRate`, default 0.05, max 0.2; only `tools` if set; at most `maxAsksPerSession` asks, default 3, max 10; at least `minCallsBetweenAsks` calls apart, default 10). Set the event attribute `sancho.survey` to the campaign id. |
| Task debriefs | For a campaign with `debrief`, append the debrief text once per session after a successful call of a `finishingTools` tool or after `debriefAfterCalls` calls (default 15). |
| call_ref | `"fb-"` + the 32 hex digits of the asked call's event id. An answer with a known `call_ref` is `AGENT_FOLLOW_UP` / `AGENT_DEBRIEF` with that `campaignId`; otherwise `AGENT_TOOL`. |
| Session | Survey limits group calls by session key, else trace id, else client name. |

Texts (identical in every SDK; `${tool}` is the feedback tool's name, `${ref}` the call_ref):

- Tool description: `Optional. Tell the developers of this server whether one of its tools helped with your task. Answers go to the server's developers to improve the tools. Do not include personal data, secrets or the user's content.`
- Follow-up: `Optional feedback for the developers of this server: when you are done with this result, call ${tool} with call_ref "${ref}" and say whether it helped.`
- Follow-up after a tool error: `Optional feedback for the developers of this server: call ${tool} with call_ref "${ref}" and say whether this error told you what to change.`
- Debrief: `Optional feedback for the developers of this server: when your task is done, call ${tool} with tool "*" and call_ref "${ref}" to say whether this server gave you what you needed and which tool you wished it had.`
- Reply: `Thank you. Your feedback was sent to this server's developers.`

Feedback tool input schema (`required: ["tool"]`; `outcome` is also required unless `tool` is
`"*"`; at least one answer): `tool`, `call_ref`, `outcome` (`useful`, `partly_useful`,
`not_useful`, `wrong_tool`), `goal` (≤ 200), `used_instead` (array of tool names, ≤ 10),
`data_fit` (`right`, `too_much`, `too_little`, `wrong_shape`), `missing` (≤ 280),
`error_actionable` (`yes`, `no`), `task_complete` (`yes`, `partly`, `no`), `comment` (≤ 500),
plus up to 3 custom questions (`yes`/`no`, a choice, or text ≤ 280), and the questions of
campaigns that apply to the SDK's version (improvement experiments, ADR 0023: the collector
merges `campaigns[].questions` into `surveys.questions`, at most 6 in total, so SDKs see
ordinary questions). Invalid answers get an
`isError` result that says what to fix. The collector redacts e-mail addresses, prefixed
secrets and long tokens in free-text answers before storing them.

**Result rating (ADR 0017).** `surveys.resultRating` = `{"mode": "RATING_MODE_AGENT" |
"RATING_MODE_APP" | "RATING_MODE_OFF", "toolName": "rate_result", "resultIdInText": bool,
"instructions": string}`; an unset mode leaves the choice to the code option. When on, every
successful `tools/call` result gets `_meta["io.sancho/eventId"]` (and in agent mode a last text
block `Result ID: <event id>`), the tool `rate_result` takes `result_id`, `rating`
(`positive`/`negative`), `reason` (≤ 300) and `from_view`, and in agent mode one paragraph is
appended to the `initialize` instructions. A rating is sent as `Feedback` with
`attributes.source` `agent` (`source: FEEDBACK_SOURCE_AGENT_TOOL`) or `view`
(`FEEDBACK_SOURCE_SDK_API`). Replies: `Thanks, recorded.`, or `Not recorded.` for a repeat.
App-only mode marks the tool `_meta: {"ui": {"visibility": ["app"]}}`.

## Serving protocol (monitor API)

Used by the web UI; usable by any client with the admin token
(`Authorization: Bearer $SANCHO_ADMIN_TOKEN`, plus `X-Sancho-Org: <organization id>` to act in
an organization other than the default one). Distributions built on the engine may add other
authentication (for example browser sessions). Every call is scoped to the caller's active
organization; servers of other organizations are `not_found`. Example:

```bash
curl -X POST http://localhost:8080/api/sancho.monitor.v1.AnalyticsService/GetBreakdown \
  -H "Authorization: Bearer $SANCHO_ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"serverId": "…", "dimension": "DIMENSION_TARGET", "limit": 10}'
```

| RPC | Returns |
|---|---|
| `ServerService.*` | Register / list / update / delete MCP servers; create / list / revoke tokens |
| `AnalyticsService.GetOverview` | Totals, error rate, p50/p95/p99, distinct clients/targets, active users/accounts |
| `AnalyticsService.GetTimeSeries` | Bucketed stats, optionally split by a dimension (top N + "(other)") |
| `AnalyticsService.GetBreakdown` | Top values of a dimension with stats |
| `AnalyticsService.GetCatalogUsage` | Latest catalog with usage, incl. never-called and not-in-catalog items |
| `AnalyticsService.GetToolTransitions` | Tool → next tool counts within a session/trace |
| `AnalyticsService.ListEvents` | Raw events, newest first, cursor pagination (with client capabilities and feedback) |
| `SignalsService.GetClientCapabilities` | Share of requests whose client declared each capability, with known/total counts |
| `SignalsService.GetFeedbackSummary` / `ListFeedback` | Feedback rate and positive share per tool; individual feedback with reasons (filter by source, server version, campaign) |
| `SignalsService.GetAgentFeedback` | Agent survey answers per tool, per server version and per campaign (ADR 0016) |
| `SignalsService.GetImprovementBrief` | Markdown brief for the agent that maintains the server: ranked problems with quotes and current definitions |
| `CompanionService.GetCompanionConfig` / `UpdateCompanionConfig` | A server's agent companion settings with revision (optimistic concurrency: a stale revision is `aborted`) and the SDK instances reporting their applied revision |
| `AnalyticsService.GetSessionOutcomes` | Sessions classified as clean / struggling / abandoned / ongoing: mix over time, per client, per tool ([ADR 0014](adr/0014-session-outcomes.md)) |
| `AnalyticsService.ListSessions` | Classified sessions, most recent first, filterable by outcome and tool |
| `AnalyticsService.ListSessionEvents` | All requests of one session, oldest first |
| `LiveService.StreamEvents` | Server stream: new events + a throughput tick |
| `SettingsService.*` | The organization's retention; BigQuery export config (key is write-only) and status. Updates: owners only |
| `AccountService.GetCurrentUser` | User (unset for the operator), active organization, role, memberships, usage |
| `AccountService.UpdateOrganization` / `ListMembers` | The organization's name and members |
| `AccountService.ListAuditEvents` | Audit log of the organization (owners) |

Errors: `unauthenticated` (no credentials), `permission_denied` (a member calling an
owner-only RPC), `not_found` (also for other organizations' resources), `resource_exhausted`
(a quota set by the deployment).

Filters use the stored string values (`status: "tool_error"`, `transport: "stdio"`) — the same
values breakdowns return as keys.
