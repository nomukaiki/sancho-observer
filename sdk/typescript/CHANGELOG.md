# Changelog

All notable changes to the `sancho-observer` npm package. Versions follow
[Semantic Versioning](https://semver.org/); releases are tagged `sdk/typescript/vX.Y.Z`.

## Unreleased

## 0.2.0 — 2026-12-04

- User and account context (ADR 0012): `identify` option (resolver called once per request with
  method, target, params, `authInfo`, HTTP headers and session id) and `setIdentity()` for
  handlers (per request via `AsyncLocalStorage`; overrides the resolver field by field).
  Sends `userId`, `accountId` and up to 8 `traits`; ids are hashed by default
  (HMAC-SHA256 with `identitySalt` / `SANCHO_IDENTITY_SALT`, else SHA-256; first 32 hex chars),
  `hashIdentities: false` sends them raw. Hashing runs before `beforeSend`. New exports:
  `setIdentity`, `hashIdentity`, `Identity`, `IdentifyContext`; `SanchoClient.identityFields()`.
- Client capabilities on every event (`clientCapabilities`, `clientCapabilitiesKnown`): the
  capability keys from `_meta["io.modelcontextprotocol/clientCapabilities"]` (2026-07-28) or
  `initialize` (ADR 0015). `capabilityKeys()` is exported.
- `feedback({ eventId | requestId, rating, reason?, attributes? })` and `SanchoClient.feedback()`
  report outcome feedback through `CollectorService/ExportFeedback`; `currentEventId()` gives the
  event id of the request being handled.

## 0.1.0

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
