# Open questions

## Decided

| Question | Decision |
|---|---|
| Event store | ClickHouse + Postgres — [ADR 0001](adr/0001-event-store.md) |
| Protocols | Protobuf + Connect, own collection protocol; OTLP deferred — [ADR 0002](adr/0002-ingest-protocol.md) |
| Platform language / split | Go services + React UI, five independent deployables — [ADR 0003](adr/0003-services-and-stack.md) |
| BigQuery | Periodic load jobs of raw events (no payloads) — [ADR 0003](adr/0003-services-and-stack.md) |
| Retention granularity | Global: raw events and rollups separately (per-server not yet) |
| License | Apache-2.0, DCO sign-off, no CLA — [ADR 0005](adr/0005-open-core.md) |
| Open source vs hosted | Engine here; hosted service (website, admin, billing, hosted sign-in) in a private repository — [ADR 0005](adr/0005-open-core.md) |
| Multi-tenancy | Organizations and tenant isolation belong to the engine (in progress) — [ADR 0005](adr/0005-open-core.md) |

## Still open (current behaviour in **bold**)

1. **SDK languages for v1** — **TypeScript and Python** next. Go/Rust/C# later?
2. **Auth for the web app** — **single admin token from env** today. Which sign-in methods ship in the engine (local users, generic OIDC) vs. only in the hosted service? The engine exposes `monitor.Options.Middleware` either way.
3. **Capturing arguments/results** — **off by default**; the protocol supports opt-in,
   already-redacted payloads. Is that needed for v1 SDKs?
4. **SDK default endpoint** — hosted Sancho, or always self-hosted (**`SANCHO_ENDPOINT` required**)?
5. **Sessions** — MCP 2026-07-28 removed protocol sessions. Tool sequences group by
   **`session_key`, else `trace_id`**. Add an idle-gap heuristic per client instance?
6. **OTLP ingest** — build the OTLP/HTTP endpoint now or after the SDKs?
