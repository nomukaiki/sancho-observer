# Sancho.Observer — Sancho SDK for .NET

Observability for MCP servers built with the official C# MCP SDK
([`ModelContextProtocol`](https://www.nuget.org/packages/ModelContextProtocol)). It records one
event per MCP request — method, tool / prompt / resource, status, latency, client, sizes,
trace ids — and sends them in batches to a Sancho collector. Requests never wait on the network.

## Install

```bash
dotnet add package Sancho.Observer
```

Targets .NET 8 and .NET 10.

## Use

Add one call to your server builder:

```csharp
builder.Services.AddMcpServer()
    .WithStdioServerTransport()          // or .WithHttpTransport() with ModelContextProtocol.AspNetCore
    .WithTools<MyTools>()
    .WithSanchoObserver();
```

Then set the token and the collector address:

```bash
export SANCHO_TOKEN=...                      # from the Sancho UI: your server → tokens
export SANCHO_ENDPOINT=https://collector.example.com
```

Without `SANCHO_TOKEN` the SDK does nothing: no network, no background work.

Works with the stdio and stream transports and the ASP.NET Core streamable HTTP transport.
Options in code win over the environment:

```csharp
.WithSanchoObserver(o =>
{
    o.ServerName = "issue-tracker";
    o.Attributes["environment"] = "prod";
    o.CapturePayloads = true;
});
```

Servers created without dependency injection (`McpServer.Create`) can instrument their options
directly and dispose the returned client on shutdown to flush:

```csharp
var options = new McpServerOptions { /* tools, prompts, … */ };
await using var sancho = options.AddSanchoObserver();
await using var server = McpServer.Create(transport, options);
```

The lower-level `SanchoClient` (`Record(McpEvent)`, `RecordCatalog`, `FlushAsync`,
`ShutdownAsync`) is public for custom integrations.

## Configuration

| Variable | Option | Default | |
|---|---|---|---|
| `SANCHO_TOKEN` | `Token` | — | Collector token. Missing → SDK disabled. |
| `SANCHO_ENDPOINT` | `Endpoint` | — | Collector base URL. Required. |
| `SANCHO_SERVER_NAME` | `ServerName` | `serverInfo.name` | |
| `SANCHO_SERVER_VERSION` | `ServerVersion` | `serverInfo.version` | |
| `SANCHO_CAPTURE_PAYLOADS` | `CapturePayloads` | off | Record arguments and results (redacted, max 64 KiB each). |
| `SANCHO_DEBUG` | `Debug` | off | Diagnostics on stderr. |
| | `Attributes` | | Low-cardinality labels for every batch. |
| | `RedactKeys` | | Extra JSON keys to redact. |
| | `FlushInterval`, `FlushBatchSize`, `MaxQueueSize` | 2 s, 100, 10 000 | |

## Self-hosting

Run the Sancho engine yourself (see the repository root) and point `SANCHO_ENDPOINT` at your
collector, e.g. `http://localhost:8081` for the Docker Compose setup. The package is the same for hosted and self-hosted use.

## What is captured

For every request the server answers (`tools/call`, `tools/list`, `resources/read`,
`prompts/get`, `initialize`, …):

- method and target (tool name, prompt name, or resource URI template)
- status: OK, tool error (`isError`), protocol error (with JSON-RPC code), input required,
  cancelled
- start time and duration; request and response size in bytes
- client name and version (`_meta["io.modelcontextprotocol/clientInfo"]`, or `initialize`)
- protocol version, transport, session id (`Mcp-Session-Id` over HTTP)
- trace and span ids (from `_meta.traceparent`, the current `Activity`, or generated)
- a catalog of the server's tools, prompts and resources at start-up and whenever it changes

Arguments and results are **not** captured unless `SANCHO_CAPTURE_PAYLOADS` is on. Then values of
keys that look secret (password, token, api key, authorization, cookie, secret, credential, …)
are replaced by `[REDACTED]` and each payload is cut to 64 KiB.

## Guarantees

- Never throws into your server; failures are swallowed (and logged with `SANCHO_DEBUG`).
- Never writes to stdout, which carries the stdio transport. Diagnostics go to stderr.
- Events are queued in memory (bounded, oldest dropped) and sent every 2 s or 100 events, at
  most 1000 per request. Transient failures are retried with exponential backoff and the same
  event ids, so the collector deduplicates. A rejected token stops sending for the process.
- On host shutdown queued events are flushed, best effort, for up to 5 seconds.

## Sample

`samples/Sancho.Observer.Sample` is a small server: `dotnet run -- --stdio` or `dotnet run`
(streamable HTTP on `/mcp`).

## License

Apache-2.0
