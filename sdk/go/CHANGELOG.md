# Changelog

All notable changes to the Go SDK. Versions are released with tags `sdk/go/vX.Y.Z`.

## [0.3.1] - 2026-12-05

### Added

- Built-in result rating (ADR 0017), switched on in the Sancho companion settings
  (`surveys.resultRating`) or with `Options.AgentFeedback` (env `SANCHO_AGENT_FEEDBACK=on`):
  successful tool results carry `_meta["io.sancho/eventId"]` (`ResultIDMeta`; a `Result ID:`
  line in agent mode), a `rate_result` tool records ratings with `attributes.source` `agent` or
  `view`, and agent mode adds a paragraph to the server instructions. Off by default.

- The Sancho agent companion (ADR 0016): the client fetches per-server settings from the
  collector (`GetCompanionConfig`) and applies them within the code's ceiling. Collection
  switches (payload capture, identities, client capabilities, catalog, calls only); agent
  surveys: the `report_tool_feedback` tool (answered by the middleware, never recorded as an
  event), sampled follow-up asks on tool results and task debriefs. New options
  `CapturePayloadsRemote`, `DisableSurveys`, `DisableRemoteConfig` (env
  `SANCHO_CAPTURE_PAYLOADS=remote`, `SANCHO_SURVEYS=off`, `SANCHO_REMOTE_CONFIG=off`).
- Feedback items carry `source`, `outcome`, `answers`, `client`, `catalogHash` and `toolHash`.

## [0.2.0] - 2026-12-04

### Added

- User and account context (ADR 0012): `Options.Identify` (resolver called per request, e.g.
  from `req.GetExtra().TokenInfo`), `SetIdentity(ctx, Identity)` in handlers, `Event.UserID`,
  `Event.AccountID`, `Event.Traits` for `Record`. Ids are hashed by default (`HashIdentity`,
  HMAC-SHA256 with `Options.IdentitySalt` / `SANCHO_IDENTITY_SALT`); `HashIdentities: Bool(false)`
  sends raw ids. Nothing is captured unless the server sets it.
- Client capabilities on every event (`Event.ClientCapabilities`, sent as `clientCapabilities` /
  `clientCapabilitiesKnown`): keys from `_meta["io.modelcontextprotocol/clientCapabilities"]`
  (2026-07-28) or `initialize` (ADR 0015). `CapabilityKeys` is exported.
- `Client.Feedback` reports outcome feedback through `CollectorService/ExportFeedback`;
  `EventID(ctx)` gives the event id of the request being handled.
- `Event.UserAgent`: the middleware records the HTTP `User-Agent` of each request (`userAgent`), so the collector can identify the client of requests that do not carry clientInfo (stateless HTTP, ADR 0011).

## [0.1.0]

### Added

- `Instrument(server, opts)` for servers built with `github.com/modelcontextprotocol/go-sdk`:
  a receiving middleware that records one event per MCP request over stdio and streamable
  HTTP, for MCP 2026-07-28 and 2025-11-25 clients.
- Catalog snapshots (tools, prompts, resources and templates, with a stable hash) at
  start-up and on every list change.
- `Client` with `Record`, `RecordCatalog`, `Middleware`, `Flush` and `Shutdown` for custom
  integrations.
- Batching, bounded queue, retries with the same event ids, stop on a rejected token.
- Opt-in payload capture with redaction and 64 KiB truncation.
- Configuration through `SANCHO_*` environment variables or `Options`.
