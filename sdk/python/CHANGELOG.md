# Changelog

All notable changes to the `sancho-observer` Python package are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the package
uses [Semantic Versioning](https://semver.org/). Releases are tagged `sdk/python/vX.Y.Z`.

## [0.3.0] - 2026-12-05

### Added

- Built-in result rating (ADR 0017), switched on in the Sancho companion settings
  (`surveys.resultRating`) or with `agent_feedback=AgentFeedback(...)` (env
  `SANCHO_AGENT_FEEDBACK=on`), on mcp 1.x and 2.x: successful tool results carry
  `_meta["io.sancho/eventId"]` (`RESULT_ID_META`; a `Result ID:` line in agent mode), a
  `rate_result` tool records ratings with `attributes.source` `agent` or `view`, and agent mode
  adds a paragraph to the server instructions. Off by default.

- The Sancho agent companion (ADR 0016): the client fetches per-server settings from the
  collector (`GetCompanionConfig`, on a daemon thread) and applies them within the code's
  ceiling. Collection switches (payload capture, identities, client capabilities, catalog,
  calls only); agent surveys: the `report_tool_feedback` tool (answered by the SDK, never
  recorded as an event), sampled follow-up asks on tool results and task debriefs, for mcp 2.x
  and 1.x. New options `capture_payloads="remote"`, `surveys`, `remote_config` (env
  `SANCHO_CAPTURE_PAYLOADS=remote`, `SANCHO_SURVEYS`, `SANCHO_REMOTE_CONFIG`).
- Feedback items carry `source`, `outcome`, `answers`, `client`, `catalogHash` and `toolHash`.

## [0.2.0] - 2026-12-04

### Added

- Events carry the HTTP `User-Agent` of each request (`userAgent`), so the collector can identify the client of requests that do not carry clientInfo (stateless HTTP, ADR 0011).
- User and account context (ADR 0012): an `identify` option (`fn(IdentifyContext) -> Identity | None`,
  called once per request with its method, target, params, headers, session id and the mcp
  `AccessToken` when present) and `set_identity(user_id=, account_id=, traits=)` for use inside
  handlers fill the new `userId`, `accountId` and `traits` event fields. Ids are hashed by
  default (first 32 hex chars of HMAC-SHA256 with `identity_salt` / `SANCHO_IDENTITY_SALT`, or
  SHA-256 without a salt; opt out with `hash_identities=False`); traits are limited to 8 entries.
  `hash_identity(id, salt)` exposes the same hash. Nothing is captured unless you provide it.
- Events carry the client's capability keys (`clientCapabilities`, `clientCapabilitiesKnown`),
  from the request's `_meta` (2026-07-28) or the session's `initialize` (ADR 0015). New
  `capability_keys()` helper.
- Outcome feedback (ADR 0015): `sancho_observer.feedback()` / `Client.feedback()` report a
  positive or negative rating for a request, by event id or JSON-RPC request id, sent in
  batches through the collector's `ExportFeedback` RPC (dropped when the collector does not
  implement it). `sancho_observer.current_event_id()` returns the event id of the request
  being handled; the event id is now assigned when a request begins.

## [0.1.0] - 2026-12-01

### Added

- `instrument(server)` for servers built with the official `mcp` package: the low-level
  `Server` and `MCPServer` (mcp 2.x), and the low-level `Server` and `FastMCP` (mcp 1.x),
  over stdio and streamable HTTP.
- One event per request with method, target, status (`OK`, `TOOL_ERROR`,
  `PROTOCOL_ERROR` + error code, `INPUT_REQUIRED`, `CANCELLED`), duration, client identity
  (2026-07-28 `_meta` or the 2025-11-25 `initialize` handshake), protocol version,
  transport, W3C trace context, session key, JSON-RPC id and message sizes.
- Catalog snapshots (tools, prompts, resources, resource templates) with a stable hash,
  sent at start-up and whenever the catalog changes.
- Opt-in payload capture (`SANCHO_CAPTURE_PAYLOADS`), redacted and truncated to 64 KiB.
- Low-level `Client` with `record()`, `record_catalog()`, `flush()` and `shutdown()`:
  batching (every 2 s or 100 events, at most 1000 per request), bounded queue that drops
  the oldest events, retries with exponential backoff that reuse the same event ids and
  honour `backoffMs` / `Retry-After`, stop on `unauthenticated`, drop on
  `invalid_argument`, best-effort flush at exit.
- No-op without `SANCHO_TOKEN`; no runtime dependencies beyond the standard library.
