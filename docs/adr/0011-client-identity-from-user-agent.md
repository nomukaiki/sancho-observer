# ADR 0011 — Identify clients from the HTTP User-Agent

- Status: **Proposed**
- Date: 2026-12-03

## Context
Before MCP 2026-07-28, a client names itself once, in `initialize.clientInfo`. SDKs keep that per
transport and attach it to the session's later requests. MCP servers on **stateless streamable
HTTP** create a new transport (often a new server) for every request. This is the documented
pattern for serverless hosts and the one in the SDK READMEs. The client name recorded at
`initialize` is lost, and every later request (`tools/list`, `tools/call`, …) is stored with an
empty client. On a real server, all 196 `initialize` requests had a client and none of the other
299 did, so most traffic appeared as "(none)".

Asking server authors to switch to stateful sessions is the wrong fix. Stateless is a valid
design and where the protocol is going. In truly stateless mode there is no `Mcp-Session-Id` to
link requests to their `initialize` either. Clients on 2026-07-28 send
`_meta["io.modelcontextprotocol/clientInfo"]` on every request, which the SDKs already read, so
the gap affects today's clients only. docs/research/01-mcp-landscape.md already planned a
`User-Agent` fallback.

## Decision
1. **SDKs record the request's `User-Agent`** (`McpEvent.user_agent`, field 21, at most 256
   bytes) on HTTP transports. They do nothing else with it. Server code needs no change. The
   .NET SDK reads it through ASP.NET Core's `IHttpContextAccessor`, which `WithSanchoObserver()`
   registers with `TryAdd`.
2. **The collector fills in a missing client** (`pkg/collector/useragent.go`), in this order:
   1. *Learned*: an event that identified its client and carried a User-Agent teaches the
      collector that this User-Agent, on this MCP server, belongs to that client. Learning runs
      over the batch before resolving, so an `initialize` and the requests that follow it in the
      same batch resolve without prior state. A User-Agent seen with two different client names
      is marked ambiguous and never used. When two versions or titles appear behind one
      User-Agent, only the name is kept. The table is per process, bounded at 10,000 entries, and
      cleared when full.
   2. *Product token*: the first `name/version` token of the User-Agent, unless it names a
      generic HTTP library, runtime or browser (`node`, `python-httpx`, `Mozilla`, …), which says
      nothing about the MCP client.
3. **Inferred rows are marked**: ClickHouse `events.client_inferred` (Bool) and `events.user_agent`
   (migration 0003). The monitor API serves both on `Event`. The UI shows "(inferred)" with an
   explanation and the User-Agent in the event details. Requests that still have no client are
   labelled "unidentified", with a tooltip, instead of "(none)"/"(unknown)".
4. **Rollups are unchanged**. The inferred client goes into `client_name`, so the per-minute
   rollup and every breakdown use it with no schema or query change.

## Consequences
- Stateless servers show most of their traffic under the right client without any change.
  Learned hints are lost when a collector restarts, and replicas learn separately. Until the next
  `initialize` reaches a replica, its events fall back to the product token or stay unidentified.
- An inference can be wrong: two clients behind one non-generic User-Agent, before the second is
  seen. That is why inferred rows are marked and the raw User-Agent is kept.
- Rows stored before this change keep an empty client. Nothing is backfilled.
- The User-Agent is low-sensitivity client metadata. It is stored with the event, follows the
  organization's event retention (ADR 0007), and is not part of payload capture.
