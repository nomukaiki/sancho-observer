# Changelog

All notable changes to `Sancho.Observer` are documented here. Versions follow
[Semantic Versioning](https://semver.org/); releases are tagged `sdk/dotnet/vX.Y.Z`.

## Planned

- User and account context (ADR 0012): an identify resolver and a per-request setter that
  attach hashed user/account ids and traits (`userId`, `accountId`, `traits`), as in the
  TypeScript, Go and Python SDKs. Until then, events from this SDK carry no user context.

## [0.1.0] - Unreleased

### Added

- `WithSanchoObserver()` for `IMcpServerBuilder`: records one event per MCP request over
  stdio, streams and the ASP.NET Core streamable HTTP transport.
- `McpServerOptions.AddSanchoObserver()` for servers created with `McpServer.Create`.
- `SanchoClient` with `Record`, `RecordCatalog`, `FlushAsync` and `ShutdownAsync`.
- `McpEvent.UserAgent`: the HTTP `User-Agent` of each request (`userAgent`), so the collector can identify the client of requests that do not carry clientInfo (stateless HTTP, ADR 0011). Read through
  ASP.NET Core's `IHttpContextAccessor`, which `WithSanchoObserver()` registers if the app has not.
- Catalog snapshots of tools, prompts and resources at start-up and on change.
- Batching, bounded queue, retries with backoff and stable event ids, stop on a rejected token.
- Opt-in payload capture with redaction and 64 KiB truncation.
