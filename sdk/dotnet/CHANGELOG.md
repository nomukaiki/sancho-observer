# Changelog

All notable changes to `Sancho.Observer` are documented here. Versions follow
[Semantic Versioning](https://semver.org/); releases are tagged `sdk/dotnet/vX.Y.Z`.

## [0.1.0] - Unreleased

### Added

- `WithSanchoObserver()` for `IMcpServerBuilder`: records one event per MCP request over
  stdio, streams and the ASP.NET Core streamable HTTP transport.
- `McpServerOptions.AddSanchoObserver()` for servers created with `McpServer.Create`.
- `SanchoClient` with `Record`, `RecordCatalog`, `FlushAsync` and `ShutdownAsync`.
- Catalog snapshots of tools, prompts and resources at start-up and on change.
- Batching, bounded queue, retries with backoff and stable event ids, stop on a rejected token.
- Opt-in payload capture with redaction and 64 KiB truncation.
