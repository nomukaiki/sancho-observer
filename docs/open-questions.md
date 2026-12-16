# Open questions

## Decided

| Question | Decision |
|---|---|
| Event store | ClickHouse + Postgres — [ADR 0001](adr/0001-event-store.md) |
| Protocols | Protobuf + Connect, own collection protocol; OTLP deferred — [ADR 0002](adr/0002-ingest-protocol.md) |
| Platform language / split | Go services + React UI, five independent deployables — [ADR 0003](adr/0003-services-and-stack.md) |
| BigQuery | Periodic load jobs of raw events (no payloads) — [ADR 0003](adr/0003-services-and-stack.md) |
| Retention granularity | Per organization, raw events and rollups separately — [ADR 0007](adr/0007-per-org-retention.md) |
| License | Apache-2.0, DCO sign-off, no CLA — [ADR 0005](adr/0005-open-core.md) |
| Open source vs hosted | Engine here; hosted service (website, admin, billing, hosted sign-in) in a private repository — [ADR 0005](adr/0005-open-core.md) |
| Agent access to analytics | Sancho MCP server at `/mcp` on the app's origin; OAuth 2.1 with the app's sign-in, tokens bound to one organization; analytics + dashboard tools — [ADR 0008](adr/0008-mcp-server.md) (Proposed) |
| End-user / account identity | Explicit SDK identify API only, ids hashed in the SDK by default, rollup keeps `uniq` states, not user dimensions — [ADR 0012](adr/0012-user-and-account-context.md) (Proposed) |
| Command line and ingest tokens | `sancho` CLI in Go in this repository, running the MCP tools' code against `/api`; npm package `sancho-cli`; OAuth native client with loopback and device flows; MCP returns token commands, not tokens — [ADR 0021](adr/0021-command-line-client.md) (Proposed) |
| Agents improving MCP servers | Improvement experiments: hypothesis, own questions, Newcombe-interval verdict with guardrails, reverse ask; agents plan, people start by default; opt-out research sharing set per distribution and a reviewed survey library — [ADR 0023](adr/0023-improvement-experiments.md) |
| Multi-tenancy | Organizations own servers, tokens, retention, export; users with owner/member roles; isolation in the engine — [ADR 0006](adr/0006-tenancy.md) |

## Still open (current behaviour in **bold**)

1. **SDK languages for v1** — **TypeScript and Python** next. Go/Rust/C# later?
2. **Auth for the web app** — **single admin token from env** today; the operator can act in
   any organization (`X-Sancho-Org`). Which user sign-in methods ship in the engine (local
   users, generic OIDC) vs. only in the hosted service? The engine exposes
   `monitor.Options.Middleware` either way.
3. **Member management** — roles exist (**owner/member**), but users and members can only be
   added through `account.Store` (or the database) today. RPCs for it, invitations?
4. **Capturing arguments/results** — **off by default**; the protocol supports opt-in,
   already-redacted payloads. Is that needed for v1 SDKs?
5. **SDK default endpoint** — hosted Sancho, or always self-hosted (**`SANCHO_ENDPOINT` required**)?
6. **Sessions** — MCP 2026-07-28 removed protocol sessions. Tool sequences group by
   **`session_key`, else `trace_id`**. Session outcomes ([ADR 0014](adr/0014-session-outcomes.md),
   Proposed) add **stdio instance as a fallback and a 30-minute idle gap**; stateless HTTP calls
   without keys stay ungrouped. Should tool transitions use the same grouping, and should SDKs
   derive a `session_key` from host conversation ids?
7. **OTLP ingest** — build the OTLP/HTTP endpoint now or after the SDKs? An ingest token
   resolves to server **and** organization (`collector.Identity`), so the endpoint can accept
   `Authorization: Bearer sancho_…` (OTLP exporters set it via `OTEL_EXPORTER_OTLP_HEADERS`)
   and write into the same tenant-scoped tables. Open: map spans without a Sancho server (one
   token per OTel `service.name`?).
8. **Deleting an organization** — not built. It should delete its servers (cascade) and its
   events (ClickHouse mutation).
