# ADR 0002 — Collection and serving protocols

- Status: **Accepted**
- Date: 2026-11-21, revised 2026-11-29

## Context
Collection happens in code-native SDKs embedded in MCP servers (many languages). The
monitoring UI needs a typed API including a live stream. Collector, monitor API, exporter
and UI must be independently deployable, so the contracts between them must be explicit
and versioned. OpenTelemetry has MCP semantic conventions (still "Development" status);
see [research 01](../research/01-mcp-landscape.md#2-opentelemetry-already-defines-mcp-conventions).

## Decision
1. Both protocols are defined in **protobuf** under `proto/`, managed with **buf**
   (lint: STANDARD, breaking: WIRE_JSON):
   - `sancho.collector.v1` — SDK → collector (`CollectorService.Export`).
   - `sancho.monitor.v1` — monitor API → UI (`ServerService`, `AnalyticsService`,
     `LiveService`, `SettingsService`).
   - `sancho.mcp.v1` — small shared vocabulary (status, transport, client info).
2. Served with **Connect** (connectrpc.com), which speaks the Connect protocol, gRPC and
   gRPC-Web on the same port. SDKs can send a plain `POST` with JSON or binary protobuf —
   no gRPC stack needed in the MCP server.
3. Auth: `Authorization: Bearer <token>` — ingest tokens for the collector, the admin token
   for the monitor API.
4. Delivery is at-least-once; `event_id` (UUID chosen by the SDK) is the dedupe key.
5. An **OTLP/HTTP** endpoint on the collector (mapping OTel MCP spans to Sancho events) is
   deferred, not rejected: it lets OTel-instrumented servers report without the Sancho SDK.

## Consequences
- One schema generates Go server code and TypeScript client code (`gen/go`,
  `web/src/gen`); SDKs generate their own copy.
- JSON field names follow proto3 JSON mapping (lowerCamelCase; 64-bit ints as strings).
- Wire compatibility is enforced by `buf breaking` against the main branch.
