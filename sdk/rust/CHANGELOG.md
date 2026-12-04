# Changelog

All notable changes to the `sancho-observer` crate. Releases are tagged `sdk/rust/vX.Y.Z`.

## Planned

- User and account context (ADR 0012): an identify resolver and a per-request setter that
  attach hashed user/account ids and traits (`userId`, `accountId`, `traits`), as in the
  TypeScript, Go and Python SDKs. Until then, events from this SDK carry no user context.

## 0.1.0 (unreleased)

First release.

- `instrument(server, options)` / `Client::instrument` wrap any rmcp `ServerHandler`
  (stdio and streamable HTTP) and record one event per MCP request.
- Client info and protocol version from `_meta` (MCP 2026-07-28) or `initialize`
  (2025-11-25); `_meta.traceparent` propagation; `Mcp-Session-Id` session keys.
- `McpEvent::user_agent`: the HTTP `User-Agent` of each request (`userAgent`), so the collector can identify the client of requests that do not carry clientInfo (stateless HTTP, ADR 0011).
- Status mapping: OK, tool error, protocol error with code, input required, cancelled.
- Catalog snapshots (tools, prompts, resources) at start-up and on change.
- Batching (2 s / 100 events, max 1000 per request), bounded queue, retries with the same
  event ids, `backoffMs`, stop on unauthenticated.
- Opt-in payload capture, redacted and truncated to 64 KiB.
- `rmcp` feature (default) can be turned off to use `Client::record` alone.
