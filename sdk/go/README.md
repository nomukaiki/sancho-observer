# Sancho SDK for Go

Records how your MCP server is used — which tools, prompts and resources are called, by
which clients, how fast and how often they fail — and sends it to a
[Sancho](https://github.com/nomukaiki/sancho-observer) collector. Works with servers built
on the official [Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk), over stdio
and streamable HTTP, for MCP 2026-07-28 and 2025-11-25 clients.

## Install

```bash
go get github.com/nomukaiki/sancho-observer/sdk/go@latest
```

Requires Go 1.25+ and `github.com/modelcontextprotocol/go-sdk` v1.8.0 or later. The SDK
uses only the standard library besides the MCP SDK.

## Use

One line after creating the server:

```go
import sancho "github.com/nomukaiki/sancho-observer/sdk/go"

server := mcp.NewServer(&mcp.Implementation{Name: "issues", Version: "1.4.0"}, nil)
defer sancho.Instrument(server, nil).Shutdown(context.Background())
```

Then run the server with a token and the collector URL:

```bash
SANCHO_TOKEN=sancho_... SANCHO_ENDPOINT=https://collector.example.com ./my-mcp-server
```

Without `SANCHO_TOKEN` nothing happens: no middleware, no goroutines, no network.

`Instrument` adds a receiving middleware (`server.AddReceivingMiddleware`) and watches the
server's catalog. Servers created per HTTP request should share one client and add only its
middleware:

```go
client := sancho.NewClient(nil)
defer client.Shutdown(context.Background())
handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
	server := mcp.NewServer(impl, nil)
	server.AddReceivingMiddleware(client.Middleware())
	// add tools...
	return server
}, nil)
```

Servers not built with the Go MCP SDK can call `client.Record(sancho.Event{...})` and
`client.RecordCatalog(...)` directly. See the [examples](example_test.go) and the
[package documentation](https://pkg.go.dev/github.com/nomukaiki/sancho-observer/sdk/go).

## Configuration

Every variable has a matching `sancho.Options` field; values set in code win.

| Variable | Default | |
|---|---|---|
| `SANCHO_TOKEN` | — | Server token. Without it the SDK is a no-op. |
| `SANCHO_ENDPOINT` | — | Collector base URL. Required; there is no default. |
| `SANCHO_SERVER_NAME` | `Implementation.Name` | Server name shown in Sancho. |
| `SANCHO_SERVER_VERSION` | `Implementation.Version` | Server version. |
| `SANCHO_CAPTURE_PAYLOADS` | `false` | Also send arguments and results (redacted, 64 KiB max each). `remote`: the agent companion settings decide (`CapturePayloadsRemote`). |
| `SANCHO_SURVEYS` | `on` | `off` never asks agents (`DisableSurveys`). See [Agent companion](#agent-companion). |
| `SANCHO_REMOTE_CONFIG` | `on` | `off` stops fetching the agent companion settings (`DisableRemoteConfig`). |
| `SANCHO_DEBUG` | `false` | Log diagnostics to stderr. |
| `SANCHO_IDENTITY_SALT` | — | Key for hashing user and account ids (see below). Recommended when you set them. |

Options only available in code: `Attributes` (labels such as environment or region),
`RedactKey`, `Transport`, `DisableCatalog`, `HTTPClient`, `FlushInterval`, `FlushAt`,
`MaxQueue`, `Identify`, `HashIdentities`.

### User and account context

MCP does not say who the end user is, but your server often knows it (from its own OAuth, an
API key, a session). Tell Sancho, and it shows active users and accounts and lets you filter
and split every chart by user or account
([ADR 0012](../../docs/adr/0012-user-and-account-context.md)). The SDK never collects this on
its own: only what you pass is sent.

```go
sancho.Instrument(server, &sancho.Options{
	// Called once per request; req.GetExtra().TokenInfo is set by auth.RequireBearerToken.
	Identify: func(ctx context.Context, req mcp.Request) sancho.Identity {
		ti := req.GetExtra().TokenInfo
		if ti == nil {
			return sancho.Identity{}
		}
		org, _ := ti.Extra["org_id"].(string)
		return sancho.Identity{UserID: ti.UserID, AccountID: org, Traits: map[string]string{"plan": planOf(org)}}
	},
})

// Or from inside a handler, for the request it is handling (wins over Identify, traits merge):
sancho.SetIdentity(ctx, sancho.Identity{AccountID: workspace.ID})
```

- **Hashed by default.** `UserID` and `AccountID` leave the process as `sancho.HashIdentity(id, salt)`:
  the first 32 hex characters of HMAC-SHA256 keyed with `SANCHO_IDENTITY_SALT` (or SHA-256
  without a salt). Set a salt: an unsalted hash of an e-mail address or a small number can be
  recovered by guessing. Keep it secret and stable, and use the same salt in every SDK of one
  server (all Sancho SDKs hash the same way). To send ids as they are, set
  `HashIdentities: sancho.Bool(false)`.
- **Traits** are sent as given: at most 8, keys up to 64 bytes, values up to 128 bytes. Keep
  them low-cardinality (`plan`, `region`, `role`) and free of personal data.
- Raw ids (with hashing off) are cut to 128 bytes. A panic in `Identify` is recovered and the
  event is sent without identity. Without a token, `Identify` is never called.
- `Client.Record` hashes `Event.UserID` / `Event.AccountID` the same way.

### Agent companion

Inside your MCP server this SDK is the **Sancho agent companion**: it rides along with the
server, records how agents use it and, when you ask it to, asks the agents how it went
([ADR 0016](https://github.com/nomukaiki/sancho-observer/blob/main/docs/adr/0016-agent-companion-and-agent-surveys.md)).
You configure it per server on the server's **Agent companion** page in Sancho (or with the
Sancho MCP tool `update_companion_config`); the SDK fetches the settings at start-up and polls
for changes, so no release is needed.

What the settings control:

- **Collection**: payload capture (off, arguments only, arguments and results), user and
  account ids, client capabilities, catalog snapshots, and recording only calls
  (`tools/call`, `prompts/get`, `resources/read`).
- **Agent surveys**, all off until you switch them on:
  - a feedback tool, `report_tool_feedback`, that agents can call to say whether a tool helped,
    what they used instead, whether the data was too much or too little, and what was missing;
  - campaigns that append a short, sampled question to tool results (at most 20 % of calls,
    3 asks per session by default) and a debrief after a task-finishing tool.

  The SDK answers the feedback tool itself: your handlers never see those calls and they are
  not counted as usage. Each answer carries the server version and a hash of the tool
  definition the agent saw, so feedback on 1.3 is never mixed with feedback on 1.4. Set
  `SANCHO_SERVER_VERSION` to your release version or git SHA.

Your code stays the ceiling:

- Payload capture is off unless the code allows it: with `CapturePayloadsRemote: true` (or `SANCHO_CAPTURE_PAYLOADS=remote`) the settings decide; with
  `CapturePayloads: sancho.Bool(true)` they can only turn it down.
- `DisableSurveys: true` (or `SANCHO_SURVEYS=off`) never offers the feedback tool or asks agents, whatever the settings say.
- `DisableRemoteConfig: true` (or `SANCHO_REMOTE_CONFIG=off`) stops fetching settings; only local options apply.

The SDK reports the settings revision it applied, and anything your code blocked, so the
settings page shows each running instance.

### Self-hosting

The SDK talks to any Sancho collector. For a self-hosted Sancho, point `SANCHO_ENDPOINT` at
your collector (for the bundled `compose.yaml`, `http://localhost:8081`) and use a token
created in your Sancho UI. Nothing else changes.

## What is captured

One event per MCP request, sent when the response is ready:

- method (`tools/call`, `resources/read`, …) and target: tool name, prompt name, or resource
  URI (mapped to its URI template when it matches one)
- status: OK, tool error (`isError`), protocol error with JSON-RPC code, input required,
  cancelled; error messages are truncated to 1 KiB
- start time and duration
- client name and version (from `_meta` on 2026-07-28, from `initialize` on 2025-11-25) and
  protocol version
- the client's capabilities as keys (`elicitation`, `elicitation.url`, `sampling`, `roots`,
  `extensions.io.modelcontextprotocol/ui`, …; never their values), from
  `_meta["io.modelcontextprotocol/clientCapabilities"]` or `initialize`
- transport (stdio or streamable HTTP) and session key (`Mcp-Session-Id`; the process for
  stdio)
- W3C trace context from `_meta.traceparent`, or generated ids
- user id, account id and traits **only** when your code sets them (hashed ids by default)
- approximate request and response sizes (re-encoded JSON)
- arguments and results **only** with `SANCHO_CAPTURE_PAYLOADS=true`: values of keys that
  look like secrets (containing password, secret, credential, API key, private key or cookie,
  or ending in token, auth, authorization, session id, access key or signature — so
  `access_token` is redacted but `max_tokens` is not) are replaced with `[REDACTED]`, and
  each field is cut to 64 KiB. Use `Options.RedactKey` to change the rule

Notifications are not recorded. The catalog (tool, prompt and resource names, descriptions
and schemas) is sent at start-up and whenever it changes, with a stable hash. To read it,
the SDK opens one in-process client session to your server, named `sancho-catalog`; its
requests are not recorded, but it is visible in `server.Sessions()`.

## Feedback

Latency and errors say whether a tool worked, not whether its result helped. Report outcome
signals from your own code, for example from a "rate this" tool or thumbs in your MCP App.
`sancho.EventID(ctx)` returns the id of the event recorded for the request being handled;
hand it to your UI and send it back with the rating:

```go
c := sancho.Instrument(server, nil)

mcp.AddTool(server, &mcp.Tool{Name: "search"}, func(ctx context.Context, req *mcp.CallToolRequest, in SearchIn) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{
		Meta:    mcp.Meta{"example.com/eventId": sancho.EventID(ctx)},
		Content: []mcp.Content{&mcp.TextContent{Text: "..."}},
	}, nil, nil
})

type RateIn struct {
	EventID string `json:"eventId"`
	Rating  string `json:"rating" jsonschema:"positive or negative"`
	Reason  string `json:"reason,omitempty"`
}

mcp.AddTool(server, &mcp.Tool{Name: "rate_result"}, func(ctx context.Context, req *mcp.CallToolRequest, in RateIn) (*mcp.CallToolResult, any, error) {
	c.Feedback(sancho.Feedback{EventID: in.EventID, Rating: sancho.Rating(in.Rating), Reason: in.Reason})
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "Thanks!"}}}, nil, nil
})
```

`Client.Feedback` returns the feedback id, or `""` when nothing was queued (disabled client,
invalid rating); it never blocks or panics. The tool name and session are filled in from the
rated event when this client recorded it (the last 10,000 events). Events recorded by hand
with `Event.RequestID` can also be named by `Feedback.RequestID` (+ `SessionKey`). Keep
`Reason` short (max 1 KiB) and free of personal data. Feedback is sent with the events to
`…/CollectorService/ExportFeedback`; a collector without that RPC drops it.

### Built-in feedback

The SDK can offer a ready-made rating tool instead
([ADR 0017](https://github.com/nomukaiki/sancho-observer/blob/main/docs/adr/0017-built-in-result-rating.md)).
Switch it on in Sancho (the server's **Agent companion** page, "Result rating"), with no code
change, or in code as the default:

```go
sancho.Instrument(server, &sancho.Options{AgentFeedback: &sancho.AgentFeedback{Agent: true}}) // or SANCHO_AGENT_FEEDBACK=on
```

With `Agent: true`:

- every successful tool result gets its event id in `_meta["io.sancho/eventId"]`
  (`sancho.ResultIDMeta`) and a last text line `Result ID: <id>` (`NoResultIDInText` leaves the
  line out);
- a tool `rate_result` (`ToolName` to rename it) takes `result_id`, `rating`
  (`positive`/`negative`), an optional `reason` (≤ 300 characters) and `from_view`; it answers
  `Thanks, recorded.`, or `Not recorded.` when that result was already rated;
- one paragraph is added after your server's own instructions, asking the model to rate the
  results it answered from (`Instructions` replaces it, `NoInstructions` drops it).

`AgentFeedback{Tool: true}` offers the tool only to your MCP App view
(`_meta.ui.visibility: ["app"]`): no result line and no instructions. The view calls
`rate_result` with the id from `_meta` and `from_view: true`.

Ratings show up in Sancho's feedback with `attributes.source` `agent` or `view`. The settings in
Sancho win over the code option (Off turns it off); turning surveys off in code keeps it off.
If your server already has a tool with that name, the SDK adds nothing. Some MCP directories
review server instructions that ask the model to call a tool; use the app-only mode or no
instructions there.

## Guarantees

- Never panics into your server and never writes to stdout (safe for stdio servers).
- Never makes a request wait on the network: events go to a bounded in-memory queue (10 000
  events, oldest dropped first) and are sent in the background every 2 s or every 100
  events, up to 1000 per request.
- Failed batches are retried with exponential backoff and the same event ids (the collector
  deduplicates), honouring the collector's backoff hint. An invalid batch is dropped. A
  rejected token stops all sending and is reported once on stderr.
- `Shutdown` makes a final best-effort flush within its context.

## License

Apache-2.0
