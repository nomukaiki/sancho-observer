# sancho-observer (Rust)

Request-level observability for MCP servers built with [rmcp](https://crates.io/crates/rmcp),
the official Rust MCP SDK. Every MCP request becomes one event (method, tool / prompt /
resource, status, latency, client, sizes, trace ids) that is batched to a
[Sancho](https://github.com/nomukaiki/sancho-observer) collector.

```bash
cargo add sancho-observer
```

Requires Rust 1.89+ and a tokio runtime. Works with rmcp 3.11+.

## Usage

Wrap your `ServerHandler` and serve the result exactly as before:

```rust
let server = sancho_observer::instrument(MyServer::new(), Default::default());
let sancho = server.client().clone();
server.serve(rmcp::transport::stdio()).await?.waiting().await?;
sancho.shutdown().await; // best-effort final flush
```

Streamable HTTP: create one `Client` and instrument each session's handler with it:

```rust
let sancho = sancho_observer::Client::from_env();
let service = StreamableHttpService::new(
    { let sancho = sancho.clone(); move || Ok(sancho.instrument(MyServer::new())) },
    Default::default(),
    StreamableHttpServerConfig::default(),
);
```

A complete stdio server is in [`examples/stdio_server.rs`](examples/stdio_server.rs).

Without the default `rmcp` feature (`default-features = false`), the crate is only the
transport: build `McpEvent`s yourself and pass them to `Client::record`.

## Configuration

Environment variables, each overridable in code through `Options`:

| Variable | Default | Meaning |
|---|---|---|
| `SANCHO_TOKEN` | — | Ingest token. **Without it the SDK does nothing**: no network, no background task. |
| `SANCHO_ENDPOINT` | — | Collector URL, e.g. `https://collector.example.com`. Required; there is no default. |
| `SANCHO_SERVER_NAME` | `serverInfo.name` | Name shown in Sancho. |
| `SANCHO_SERVER_VERSION` | `serverInfo.version` | Version shown in Sancho. |
| `SANCHO_CAPTURE_PAYLOADS` | off | Also send arguments and results (redacted, 64 KiB max each). |
| `SANCHO_DEBUG` | off | Log SDK activity to stderr. |

```rust
let server = sancho_observer::instrument(MyServer::new(), sancho_observer::Options {
    server_name: Some("issue-tracker".into()),
    capture_payloads: Some(true),
    ..Default::default()
});
```

### Self-hosting

The same crate works with a self-hosted Sancho: point `SANCHO_ENDPOINT` at your collector
(for the Docker Compose stack, `http://localhost:8081`) and use a token created in your
instance.

## What is captured

One event per request (`tools/call`, `tools/list`, `resources/read`, `prompts/get`,
`initialize`, ...):

- method and target (tool name, prompt name or resource URI)
- status: OK, tool error (`isError: true`), protocol error with its JSON-RPC code,
  input required, cancelled; plus the error message (1 KiB max)
- start time and duration
- client name and version, from `_meta["io.modelcontextprotocol/clientInfo"]`
  (MCP 2026-07-28) or the `initialize` handshake (2025-11-25), and the protocol version
- transport (stdio or streamable HTTP) and session key (`Mcp-Session-Id`, or one per stdio
  connection)
- trace and span ids, continuing `_meta.traceparent` when the client sent one
- request and response sizes in bytes

It also sends a snapshot of the server's catalog (tools with their schemas, prompts,
resources) at start-up and whenever it changes.

Arguments and results are **not** sent unless `SANCHO_CAPTURE_PAYLOADS` is on. When it is,
values of keys that look like credentials (`password`, `secret`, `apiKey`, `*token`,
`authorization`, `cookie`, ...) are replaced with `[REDACTED]` and each payload is cut to
64 KiB.

## Guarantees

- Never panics into your server and never writes to stdout (stdio servers use it for the
  protocol). Diagnostics go to stderr, only with `SANCHO_DEBUG`, except one line when the
  collector rejects the token.
- Never makes a request wait on the network: events go to a bounded in-memory queue (oldest
  dropped when full) sent every 2 s or every 100 events, at most 1000 per request.
- Retries transient failures with exponential backoff, resending the same event ids so the
  collector deduplicates them; honours the collector's `backoffMs`. Stops for good when the
  token is rejected.

## License

Apache-2.0
