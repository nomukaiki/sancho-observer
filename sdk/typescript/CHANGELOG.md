# Changelog

All notable changes to the `sancho-observer` npm package. Versions follow
[Semantic Versioning](https://semver.org/); releases are tagged `sdk/typescript/vX.Y.Z`.

## 0.1.0 — unreleased

- Client capabilities on every event (`clientCapabilities`, `clientCapabilitiesKnown`): the
  capability keys from `_meta["io.modelcontextprotocol/clientCapabilities"]` (2026-07-28) or
  `initialize` (ADR 0015). `capabilityKeys()` is exported.
- `feedback({ eventId | requestId, rating, reason?, attributes? })` and `SanchoClient.feedback()`
  report outcome feedback through `CollectorService/ExportFeedback`; `currentEventId()` gives the
  event id of the request being handled.

- `instrument(server)` for `McpServer` and the low-level `Server` from `@modelcontextprotocol/sdk`
  (1.24 or later), on stdio and streamable HTTP, before or after `connect()`.
- One event per request: method, target, status (OK, tool error, protocol error + code,
  input required, cancelled, timeout), duration, client info (`_meta` or `initialize`),
  protocol version, transport, W3C trace ids (`_meta.traceparent` or generated), session key,
  request/response sizes.
- The HTTP `User-Agent` of each request (`userAgent`), so the collector can identify the client of requests that do not carry clientInfo (stateless HTTP, ADR 0011).
- Catalog snapshots (tools, prompts, resources, templates) at start-up and on list changes.
- Opt-in payload capture, redacted and truncated to 64 KiB.
- Batching (2 s / 100 events, max 1000 per request), bounded queue, retries with the same
  event ids and exponential backoff, stop on `unauthenticated`, flush on exit.
- `SanchoClient` for recording events by hand; `flush()` and `shutdown()`.
