# sancho-observer (TypeScript)

Sancho SDK for MCP servers built with the official TypeScript SDK
([`@modelcontextprotocol/sdk`](https://www.npmjs.com/package/@modelcontextprotocol/sdk)).
It records one event per MCP request — which tool, prompt or resource was used, by which
client, how long it took and whether it failed — and sends them in batches to a Sancho
collector.

- One line to add, works with `McpServer` and the low-level `Server`.
- stdio and streamable HTTP (stateful and stateless).
- Zero runtime dependencies. Node.js 22 or later.
- Safe by design: never throws into your server, never writes to stdout, never makes a
  request wait for the network, and does nothing at all without a token.

## Install

```bash
npm install sancho-observer
```

## Usage

```ts
import { McpServer } from '@modelcontextprotocol/sdk/server/mcp.js';
import { StdioServerTransport } from '@modelcontextprotocol/sdk/server/stdio.js';
import { instrument } from 'sancho-observer';

const server = instrument(new McpServer({ name: 'issue-tracker', version: '1.4.0' }));

server.registerTool('search_issues', { /* ... */ }, async (args) => { /* ... */ });

await server.connect(new StdioServerTransport());
```

Then set the token and the collector address in the server's environment:

```bash
SANCHO_TOKEN=sancho_... SANCHO_ENDPOINT=https://collector.example.com node server.js
```

`instrument()` returns the same server, so it can wrap the constructor as above or be called
on an existing server — before or after `connect()`. With streamable HTTP it works the same,
including the stateless pattern that creates a new server per request:

```ts
app.post('/mcp', async (req, res) => {
  const server = instrument(buildServer()); // cheap; all servers share one batching client
  const transport = new StreamableHTTPServerTransport({ sessionIdGenerator: undefined });
  res.on('close', () => { transport.close(); server.close(); });
  await server.connect(transport);
  await transport.handleRequest(req, res, req.body);
});
```

In the stateless pattern only `initialize` carries the client's name, so the SDK also records
each request's `User-Agent`. The collector uses it to attribute the other requests to the right
client and marks them as inferred. No change to the server is needed.

The low-level `Server` is instrumented the same way: `instrument(new Server(info, options))`.

### Options

Every option can also be set with an environment variable; values passed in code win.

| Option | Environment variable | Default | |
|---|---|---|---|
| `token` | `SANCHO_TOKEN` | — | Ingest token of this MCP server. **Without it the SDK is a no-op.** |
| `endpoint` | `SANCHO_ENDPOINT` | — | Collector base URL. Required. |
| `serverName` | `SANCHO_SERVER_NAME` | the server's `name` | |
| `serverVersion` | `SANCHO_SERVER_VERSION` | the server's `version` | |
| `capturePayloads` | `SANCHO_CAPTURE_PAYLOADS` | `false` | Record arguments and results (redacted, max 64 KiB each). `'remote'`: the agent companion settings decide. |
| `surveys` | `SANCHO_SURVEYS` | `true` | Allow agent surveys when they are switched on in Sancho (see [Agent companion](#agent-companion)). |
| `remoteConfig` | `SANCHO_REMOTE_CONFIG` | `true` | Fetch the agent companion settings from the collector. |
| `debug` | `SANCHO_DEBUG` | `false` | Log what the SDK does to stderr. |
| `attributes` | | | Labels sent with every batch, e.g. `{ env: 'prod' }`. |
| `eventAttributes` | | | Labels added to every event of this server. |
| `beforeSend` | | | `(event) => event \| null` to change or drop events. |
| `identify` | | | `(ctx) => ({ userId, accountId, traits }) \| null`: user and account context of a request. See [User and account context](#user-and-account-context). |
| `hashIdentities` | | `true` | Hash `userId` / `accountId` before sending. `false` sends the raw ids (code only, no env var). |
| `identitySalt` | `SANCHO_IDENTITY_SALT` | — | Secret key for hashing the ids (HMAC-SHA256). Recommended. |
| `flushIntervalMs`, `maxBatchSize`, `maxQueueSize` | | 2000, 100, 10000 | Batching. |

```ts
instrument(server, {
  attributes: { env: 'production', region: 'eu-west-1' },
  beforeSend: (event) => (event.method === 'ping' ? null : event),
});
```

### User and account context

MCP carries no user identity, so Sancho knows nothing about your users unless you tell it.
You can attach a pseudonymous **user id**, an **account id** (customer, tenant, workspace) and
a few low-cardinality **traits** (e.g. `plan: 'pro'`) to events. The SDK never captures any of
this by itself: it does not read tokens, auth info or headers on its own — only what you return
or set is sent.

Resolve it per request with `identify`. It gets the request context the SDK already has:
`method`, `target`, `params`, `authInfo` (what the transport attaches, e.g. `req.auth` set by
bearer-auth middleware with streamable HTTP), HTTP `headers` and `sessionId`. It runs once per
request, synchronously, when the request arrives; if it throws, the error is logged with
`debug` and the event is sent without identity.

```ts
instrument(server, {
  identify: (ctx) => ({
    userId: ctx.authInfo?.extra?.sub as string | undefined,
    accountId: ctx.authInfo?.extra?.org as string | undefined,
    traits: { plan: 'pro' },
  }),
});
```

Or set it from inside a tool, prompt or resource handler, where you usually know who the user
is. `setIdentity()` applies to the request being handled (it uses `AsyncLocalStorage`, so it
also works after `await`); its fields override the resolver's field by field, traits are
merged. Outside a request, or without a token, it does nothing.

```ts
import { setIdentity } from 'sancho-observer';

server.registerTool('search_issues', { /* ... */ }, async (args) => {
  const user = await loadUser(args);
  setIdentity({ userId: user.id, accountId: user.workspaceId, traits: { plan: user.plan } });
  /* ... */
});
```

Privacy model:

- **Hashed by default.** `userId` and `accountId` are sent as the first 32 hex characters of
  HMAC-SHA256(salt, id), or of SHA-256(id) without a salt. Set a secret, stable
  `SANCHO_IDENTITY_SALT`: unsalted hashes of guessable ids (emails, sequential numbers) can be
  reversed by trying candidates. The same salt gives the same hashes in every Sancho SDK;
  changing it re-keys all users. `hashIdentity(id, salt?)` computes the same value, e.g. to look
  a user up in the dashboard.
- **Opt-out** with `hashIdentities: false` to send the raw ids — only for ids that are already
  pseudonymous.
- **Traits are never hashed:** don't put personal data in them, and keep them low-cardinality
  (plan, region, role — not names or timestamps).
- Limits: ids are trimmed, raw ids are cut to 128 bytes; at most 8 traits, keys up to 64 bytes,
  values up to 128 bytes; numbers and booleans become strings, other values are dropped.
  Empty values are left out.
- Hashing happens before `beforeSend`, which sees the hashed `userId` / `accountId` / `traits`
  and can still change or delete them.

With `SanchoClient`, `sancho.identityFields({ userId, accountId, traits })` returns the same
limited and hashed fields to spread into an event recorded by hand.

### Recording events by hand

For servers not built on `@modelcontextprotocol/sdk`, use the client directly:

```ts
import { randomUUID } from 'node:crypto';
import { SanchoClient } from 'sancho-observer';

const sancho = new SanchoClient({ serverName: 'my-server', serverVersion: '1.0.0' });
sancho.record({
  eventId: randomUUID(),
  startTimeUnixNano: String(BigInt(Date.now()) * 1_000_000n),
  durationUs: '1530',
  method: 'tools/call',
  target: 'search_issues',
  status: 'CALL_STATUS_OK',
  transport: 'TRANSPORT_STDIO',
});
await sancho.shutdown(); // flushes
```

### Shutdown

Events are flushed every 2 seconds, and once more when the process is about to exit
naturally (for example when a stdio client closes stdin). If your server exits with
`process.exit()` or on a signal, flush first:

```ts
import { shutdown } from 'sancho-observer';

process.on('SIGTERM', async () => {
  await shutdown(); // best effort, at most 5 s
  process.exit(0);
});
```

### Feedback

Latency and errors say whether a tool worked, not whether its result helped. Report outcome
signals from your own code, for example from a "rate this" tool or thumbs in your MCP App:

```ts
import { currentEventId, feedback } from 'sancho-observer';

server.registerTool('search', { /* ... */ }, async (args) => ({
  content: [/* ... */],
  // Hand the call's event id to your UI so it can rate this result later.
  _meta: { 'example.com/eventId': currentEventId() },
}));

server.registerTool(
  'rate_result',
  { description: 'Rate a search result', inputSchema: { eventId: z.string(), rating: z.enum(['positive', 'negative']), reason: z.string().optional() } },
  async ({ eventId, rating, reason }) => {
    feedback({ eventId, rating, reason });
    return { content: [{ type: 'text', text: 'Thanks!' }] };
  },
);
```

`feedback({ rating, eventId?, requestId?, sessionKey?, target?, reason?, attributes? })` returns
the feedback id, or `undefined` when nothing was queued (no token, invalid rating). It never
throws. `currentEventId()` returns the id of the event recorded for the request being handled
(inside a handler of an instrumented server). Instead of an event id you can pass the rated
call's JSON-RPC `requestId` (the handler's `extra.requestId`, plus `sessionKey` = `extra.sessionId`
when several sessions share ids); it is matched against the last 10 000 calls of this process.
The tool name is filled in from the rated call. Keep `reason` short (max 1 KiB) and free of
personal data. Feedback is sent with the events to
`…/CollectorService/ExportFeedback`; a collector without that RPC drops it.

#### Built-in feedback

The SDK can offer a ready-made rating tool instead
([ADR 0017](https://github.com/nomukaiki/sancho-observer/blob/main/docs/adr/0017-built-in-result-rating.md)).
Switch it on in Sancho (the server's **Agent companion** page, "Result rating"), with no code
change, or in code as the default:

```ts
instrument(server, { feedback: { agent: true } }); // or SANCHO_AGENT_FEEDBACK=on
```

With `agent: true`:

- every successful tool result gets its event id in `_meta["io.sancho/eventId"]` and a last
  text line `Result ID: <id>` (`resultIdInText: false` leaves the line out);
- a tool `rate_result` (`toolName` to rename it) takes `result_id`, `rating`
  (`positive`/`negative`), an optional `reason` (≤ 300 characters) and `from_view`; it answers
  `Thanks, recorded.`, or `Not recorded.` when that result was already rated;
- one paragraph is added after your server's own instructions, asking the model to rate the
  results it answered from (`instructions: '…'` replaces it, `instructions: false` drops it).

`{ tool: true }` without `agent` offers the tool only to your MCP App view
(`_meta.ui.visibility: ["app"]`): no result line and no instructions. A view rates a result with
the id from `_meta`:

```ts
await app.callServerTool({ name: 'rate_result', arguments: { result_id: eventId, rating: 'positive', from_view: true } });
```

Ratings show up in Sancho's feedback with `attributes.source` `agent` or `view`. The settings in
Sancho win over the code option (Off turns it off); `surveys: false` keeps it off. If your server
already has a tool with that name, the SDK adds nothing. Some MCP directories review server
instructions that ask the model to call a tool; use the app-only mode or `instructions: false`
there.

## Agent companion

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

- Payload capture is off unless the code allows it: with `capturePayloads: 'remote'` (or `SANCHO_CAPTURE_PAYLOADS=remote`) the settings decide; with
  `capturePayloads: true` they can only turn it down.
- `surveys: false` (or `SANCHO_SURVEYS=off`) never offers the feedback tool or asks agents, whatever the settings say.
- `remoteConfig: false` (or `SANCHO_REMOTE_CONFIG=off`) stops fetching settings; only local options apply.

The SDK reports the settings revision it applied, and anything your code blocked, so the
settings page shows each running instance.

## Self-hosting

The SDK has no built-in default endpoint. Point `SANCHO_ENDPOINT` at your own collector (for
example `http://localhost:8081` with the repository's `compose.yaml`) and create a token for the
server in the Sancho UI. The same package works for a hosted collector; only `SANCHO_ENDPOINT`
changes.

## What is captured

For every request the server answers (`tools/call`, `resources/read`, `prompts/get`, the list
methods, `initialize`, …) one event with:

- method and target (tool or prompt name; resource URI, or its URI template when it matches one)
- status: OK, tool error (`isError: true`), protocol error with its JSON-RPC code, input
  required, cancelled, or timeout; a short error message (max 1 KiB)
- start time and duration
- client name, version and title — from `_meta["io.modelcontextprotocol/clientInfo"]`
  (MCP 2026-07-28) or the `initialize` request (2025-11-25 and earlier)
- the client's capabilities as keys (`elicitation`, `elicitation.url`, `sampling`, `roots`,
  `extensions.io.modelcontextprotocol/ui`, …; never their values), from
  `_meta["io.modelcontextprotocol/clientCapabilities"]` or `initialize`
- protocol version, transport, session key (`Mcp-Session-Id`, or one per stdio connection)
- W3C trace context: `_meta.traceparent` when the client sends one, otherwise generated ids
- JSON-RPC request id, request and response sizes in bytes
- only when you provide them: hashed user and account ids and traits
  ([User and account context](#user-and-account-context))

Plus a catalog snapshot (tools with their JSON Schemas, prompts, resources and templates)
at start-up and whenever the server announces a list change.

**Not captured** unless you opt in with `SANCHO_CAPTURE_PAYLOADS=true`: tool arguments and
results. When enabled, values under keys that look secret (`password`, `token`, `apiKey`,
`authorization`, `cookie`, …) are replaced with `[REDACTED]` and each field is truncated to
64 KiB. Use `beforeSend` for anything more specific.

## Delivery

Events are batched (every 2 s or 100 events, at most 1000 per request) and posted as JSON to
`$SANCHO_ENDPOINT/sancho.collector.v1.CollectorService/Export`. Failed batches are retried
with exponential backoff and the same event ids (the collector deduplicates). If the queue
fills up (10 000 events) the oldest are dropped. If the collector rejects the token, the SDK
logs one line to stderr and stops sending.

## Development

```bash
npm ci
npm run lint
npm test
```

## License

Apache-2.0
