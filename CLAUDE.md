# Sancho — notes for Claude

Read `README.md`, `docs/architecture.md`, `docs/open-core.md` and `docs/open-questions.md`
before larger changes.

This is the **public, Apache-2.0 engine**. Website, admin back office, hosted sign-in,
billing and plan limits live in a separate private repository — never add them here; add an
extension point in `pkg/` instead (ADR 0005).

## Layout
- `proto/` — source of truth for both protocols (buf). After editing: `make generate`, commit
  `gen/go` and `web/src/gen`. Keep `buf lint` clean and changes wire-compatible.
- `cmd/<service>` + `pkg/<service>` — Go services: collector, monitor, exporter, migrate;
  `cmd/loadgen` sends synthetic data. `pkg/` is importable by distributions: prefer additive
  API changes and keep `examples/` compiling.
- `pkg/migrations/{postgres,clickhouse}/NNNN_*.sql` — append new files, never edit applied ones.
  ClickHouse files: one statement per `;`-terminated line end.
- `web/` — React UI (Vite). Talks only to the monitor API through `/api`.
- `deploy/` — Dockerfiles, nginx, ClickHouse config; `compose.yaml` at the root.
  `deploy/compose/` + `deploy/vm/` are cloud-neutral; cloud-specific code goes in `deploy/<cloud>/`
  (today `deploy/gcp/`). See `docs/deployment.md`.

## Commands
- `make test`, `make lint`, `make build`, `make web`, `make up`, `make loadgen TOKEN=...`

## Rules
- Decisions go in `docs/adr/NNNN-title.md` (status Proposed/Accepted/Superseded).
- Target MCP spec: 2026-07-28 (stateless, no `initialize`, client info in `_meta`) **and**
  2025-11-25 for backward compatibility.
- SDK rules: never throw into the host server, never write to stdout (stdio transport),
  no-op without `SANCHO_TOKEN`, args/results capture is opt-in.
- Tenancy (ADR 0006): every monitor RPC acts in the caller's organization. New request
  messages either carry `server_id` (checked by `TenantInterceptor`) or the handler filters by
  `org_id`; update `orgScopedInHandler` in `pkg/monitor/tenancy_test.go` and the
  integration tests. Other orgs' resources are `not_found`.
- `make test-integration` runs the database-backed tests (needs local postgres + clickhouse).
- ClickHouse queries: bind values with `?`; only validated integers/known column names are
  formatted into SQL. Stats aliases are prefixed `s_` to avoid shadowing columns.
- Dependencies: pin exact versions released at least two weeks earlier.
- Contributions use DCO sign-off (`git commit -s`); see `CONTRIBUTING.md`.

<!-- prova:rule -->
## Proofs

Any change that affects UI or user-visible behaviour is not ready until a Prova proof is published and linked in the PR, with a Proof section in the PR description (proof links, screenshots and video). Use the prova skill.
<!-- /prova:rule -->

Prova app for this repository: "Sancho" (id 01a270b2-c063-73ab-b8a8-ac7aba68b4ee). Set app to "01a270b2-c063-73ab-b8a8-ac7aba68b4ee" on proofs.
