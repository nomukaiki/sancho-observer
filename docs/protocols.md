# Protocols

Both protocols are protobuf services in `proto/`, served with [Connect](https://connectrpc.com):
the same endpoint accepts the Connect protocol (HTTP/1.1 or 2, JSON or binary), gRPC and
gRPC-Web. Generated code: Go in `gen/go`, TypeScript in `web/src/gen`.

| Package | Direction | Services |
|---|---|---|
| `sancho.collector.v1` | SDK → collector | `CollectorService.Export`, `CollectorService.ExportFeedback` |
| `sancho.monitor.v1` | UI → monitor | `ServerService`, `AnalyticsService`, `SignalsService`, `LiveService`, `SettingsService` |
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
| Safety | Never throw into the host, never write to stdout, flush on shutdown best-effort. |

Collector limits: 8 MiB body, 1000 events and 5 catalogs per batch, timestamps within
7 days back / 1 hour ahead. Rejected events are listed in `rejectedEvents` with a reason;
the rest of the batch is stored.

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
| `SignalsService.GetFeedbackSummary` / `ListFeedback` | Feedback rate and positive share per tool; individual feedback with reasons |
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
