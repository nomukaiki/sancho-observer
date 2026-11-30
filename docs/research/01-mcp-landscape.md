# Research 01 — MCP landscape (as of November 2026)

What in the MCP ecosystem shapes how the Sancho SDK collects data.

## 1. The current spec (2026-07-28) changed what "a session" is

The latest MCP specification revision is **2026-07-28** (previous: 2025-11-25). Changes that
matter for analytics:

| Change | Consequence for Sancho |
|---|---|
| **No more `initialize` handshake**; protocol is stateless. Every request carries `io.modelcontextprotocol/protocolVersion` and `io.modelcontextprotocol/clientCapabilities` in `_meta`. Clients **SHOULD** send `io.modelcontextprotocol/clientInfo` on each request. | Client/agent identity (name + version, e.g. "claude-code 2.x") is read **per request** from `_meta`, not once per connection. It may be missing — treat it as optional and fall back to transport hints (HTTP `User-Agent`). |
| **`Mcp-Session-Id` header and protocol-level sessions removed** from Streamable HTTP. | There is no protocol session to group calls by. "Sessions" in Sancho must be *derived*: by trace id (see §2), by client-supplied correlation, or by heuristic (same client + same caller within an idle gap). |
| New **`server/discover`** RPC that servers MUST implement. | Useful low-cardinality event: who probes the server, with which versions. |
| Streamable HTTP POSTs must carry **`Mcp-Method` and `Mcp-Name` headers**. | An HTTP-layer collector (proxy/middleware) can classify calls without parsing JSON bodies. |
| **MRTR**: results carry `resultType: "complete" \| "input_required"`; servers no longer send `elicitation/create`/`sampling` requests, they return `inputRequests` and the client retries. | A single logical tool call may span several requests. Track `resultType` so analytics can show "tool X needed user input N% of the time" and not double-count retries. |
| Tasks moved to an extension (`io.modelcontextprotocol/tasks`), `tasks/get` polling. | Long-running work shows up as polling traffic; group by task handle. |
| Logging, Sampling, Roots **deprecated**; spec recommends **OpenTelemetry** for logging. | Strong signal that OTel is the intended observability path. |
| Trace context propagation via `_meta.traceparent` / `tracestate` / `baggage` (SEP-414) is now documented. | Calls from the same agent run can be stitched together if the client propagates context. |
| `tools/list` should be returned in deterministic order; list results carry `ttlMs`/`cacheScope`. | Less `tools/list` noise to analyse; catalog snapshots can be cached. |

**The SDK must support both worlds**: servers still on 2025-11-25 (with `initialize`,
`clientInfo` once per session, `Mcp-Session-Id`) and servers on 2026-07-28. Normalize both
into the same event shape.

Sources: [2026-07-28 changelog](https://modelcontextprotocol.io/specification/2026-07-28/changelog.md),
[MCP blog: 2026-07-28 release](https://blog.modelcontextprotocol.io/posts/2026-07-28/).

## 2. OpenTelemetry already defines MCP conventions

The OTel GenAI semantic conventions (now in
[open-telemetry/semantic-conventions-genai](https://github.com/open-telemetry/semantic-conventions-genai/blob/main/docs/gen-ai/mcp.md),
status *Development*, added around semconv v1.39) define:

- **Spans** named `{mcp.method.name} {target}` (e.g. `tools/call get_weather`), kind `SERVER`
  on the server side.
- **Attributes**: `mcp.method.name` (required), `gen_ai.tool.name`, `gen_ai.prompt.name`,
  `mcp.resource.uri`, `jsonrpc.request.id`, `error.type` (`tool_error` when the result has
  `isError: true`), `rpc.status_code`, `mcp.protocol.version`, `mcp.session.id`,
  `network.transport`, `client.address`. Arguments/results (`gen_ai.tool.call.arguments`,
  `gen_ai.tool.call.result`) are **opt-in** because they're sensitive.
- **Metrics**: `mcp.server.operation.duration` and `mcp.server.session.duration` histograms
  (seconds, buckets `0.01 … 300`).
- **Context propagation** through `params._meta` with unprefixed `traceparent`/`tracestate`/`baggage`.

The **official Python SDK v2 already emits an OTel span per message** via a built-in middleware
(no-op until an exporter is installed). FastMCP v3 has telemetry too.

### Implication — a key design choice

If Sancho's ingest endpoint **accepts OTLP/HTTP**, then:

- Any MCP server already instrumented with OTel (Python SDK v2, FastMCP, Go/Rust libs following
  the semconv) can send data to Sancho **with zero Sancho code** — just
  `OTEL_EXPORTER_OTLP_ENDPOINT` + a header with the Sancho token.
- The Sancho SDK becomes a thin, opinionated layer: set up the exporter from `SANCHO_TOKEN`,
  add MCP fields OTel doesn't cover (client info from `_meta`, `resultType`, payload sizes,
  tool catalog snapshots), and enforce safe defaults (batching, sampling, redaction).

Sancho can additionally offer a simpler JSON events endpoint for its own SDK. See
[ADR 0002](../adr/0002-ingest-protocol.md).

## 3. Where an SDK can hook into MCP servers

| SDK | Hook point | Notes |
|---|---|---|
| Python SDK v2 (`mcp`) | `server.middleware.append(fn)` / `MCPServer(..., middleware=[...])`; `async (ctx, call_next)` with `ctx.method`, `ctx.params`, `ctx.request_id` | Marked *provisional*. Built-in OTel middleware exists. |
| Python SDK v1 / FastMCP | Wrap handlers or FastMCP middleware | Need to support for a while. |
| TypeScript SDK v2 (`@modelcontextprotocol/server` 2.x) | No documented request middleware found. `Server` routes JSON-RPC by method string; HTTP handler may create a server per request. | Most robust option: **wrap the `Transport`** (intercept `onmessage` and `send`) — works on v1 and v2, sees every request/response pair with ids. Alternatively wrap registered handlers. |
| Any language, HTTP transport | HTTP middleware / reverse proxy reading `Mcp-Method`, `Mcp-Name` headers and the JSON body | Zero code changes; can't see stdio servers. |

**Recommended SDK strategy**: transport-level interception as the universal mechanism
(request ↔ response correlation by JSON-RPC id, timing, sizes, errors), plus native middleware
where the SDK offers it. Ship TypeScript and Python first (they cover most MCP servers).

SDK non-negotiables:
- Never throw into the host; all failures swallowed and counted.
- Async, batched sends (e.g. flush every 2–5 s or 100 events), bounded in-memory queue,
  drop-oldest on overflow.
- Flush on shutdown (stdio servers exit abruptly — use `beforeExit`/`atexit`, best effort).
- **stdio servers: never write to stdout** (it's the protocol channel). Diagnostics to stderr only.
- No-op when `SANCHO_TOKEN` is absent.
- Arguments/results not captured by default; opt-in with redaction hooks.

Sources: [Python SDK v2 middleware](https://py.sdk.modelcontextprotocol.io/v2/advanced/middleware/),
[Python SDK OpenTelemetry](https://py.sdk.modelcontextprotocol.io/run/opentelemetry/index.md),
[TS SDK v2 server API](https://ts.sdk.modelcontextprotocol.io/v2/api/@modelcontextprotocol/server/),
[FastMCP telemetry](https://gofastmcp.com/docs/v3/servers/telemetry.md).

## 4. Existing tools (competitive landscape)

| Tool | What it is | Takeaway |
|---|---|---|
| [MCPcat](https://github.com/mcpcat/mcpcat-python-sdk) | Hosted analytics for MCP server owners; session replay / trace debugging; forwards to OTel, Datadog, Sentry. Python + TS SDKs. | Closest competitor. SaaS-first. Sancho differentiates by being **self-hosted** with your own storage + BigQuery. |
| [Shinzo](https://pypi.org/project/shinzo) | "Complete observability for MCP servers", one `instrument_server` call; FastMCP + classic SDK. | One-line instrumentation is the expected UX bar. |
| [mcpstat](https://github.com/tekkidev/mcpstat) | Small stdlib-only usage tracker for Python MCP servers. | Shows demand for minimal, local-first stats. |
| Generic APMs (Elastic, Coralogix, Last9, Sentry) | MCP tracing via OTel. | They do latency/errors well but not *agent-usage analytics* (which agents, tool adoption, sequences, catalog coverage). That's Sancho's niche. |

## 5. MCP-specific analytics worth building (initial list)

- Calls per tool / prompt / resource over time; never-used tools in the catalog.
- Breakdown by **client/agent** (`clientInfo.name`/`version`) and protocol version.
- Latency p50/p95/p99 per tool; error rate split into protocol errors vs `isError` tool errors.
- `input_required` rate (tools needing elicitation) and retry counts.
- Tool **sequences** within a derived session/trace ("after `search` agents call `get_item` 80%").
- Payload sizes (args/result bytes) — a proxy for token cost to the agent.
- Catalog drift: when `tools/list` changes, and how usage shifts afterwards.
- Live view: rolling feed of calls + per-second rates.
