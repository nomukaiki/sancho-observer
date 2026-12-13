# Sancho — Agent Analytics for MCP servers

Sancho tells MCP server authors **what agents actually do with their server**: which tools
get called, by which clients/agents, how often, how fast, how often they fail, which tools
are never used, and what agents call next.

- **Sancho SDKs** live inside MCP servers, read `SANCHO_TOKEN` and `SANCHO_ENDPOINT` from
  the environment, and send batches of events to the collector. Each server's **Setup** page
  in the UI has a copy & paste prompt that has a coding agent add the SDK for its language.
- **Sancho platform** is self-hosted with Docker: a collector, a monitor API, a web UI, a
  BigQuery exporter, on ClickHouse (events) and Postgres (configuration).

Sancho is open source under the [Apache License 2.0](LICENSE). Contributions are welcome —
see [CONTRIBUTING.md](CONTRIBUTING.md). This repository is the engine; hosted offerings
build on it through the extension points described in [docs/open-core.md](docs/open-core.md).

- **Sancho MCP server** at `https://<domain>/mcp`: agents query analytics, get health reports
  and error investigations, show live dashboards inline in the chat (MCP Apps) and build dashboards,
  signing in with the same account as the web app ([docs/mcp-server.md](docs/mcp-server.md)).

See [docs/architecture.md](docs/architecture.md) for the diagram and data flow.

## Quick start

```bash
cp .env.example .env        # set SANCHO_ADMIN_TOKEN and SANCHO_SECRET_KEY
docker compose up -d --build
```

- Web UI: http://localhost:8080 — sign in with `SANCHO_ADMIN_TOKEN`, add an MCP server
  (name + optional URL), copy its token.
- Collector (the MCP servers' `SANCHO_ENDPOINT`): http://localhost:8081

Try it without an SDK — send synthetic traffic from several fake agents:

```bash
make loadgen TOKEN=sancho_xxxxxxxxxxxxxxxx_...
```

For production (HTTPS, persistent disk, generated secrets) see [docs/deployment.md](docs/deployment.md):
portable Compose overlay for any cloud, plus Terraform + Cloud Build automation for GCP.

## Services

Each is its own image and can be deployed and scaled on its own ([ADR 0003](docs/adr/0003-services-and-stack.md)).

| Service | Port | Purpose | Expose publicly? |
|---|---|---|---|
| `collector` | 8081 | Receives SDK batches (`sancho.collector.v1`), writes ClickHouse | Yes (to MCP servers) |
| `web` | 8080 | UI; proxies `/api`, `/mcp`, `/oauth/` to monitor | Yes (to people), behind TLS |
| `monitor` | 8082 | Monitor API (`sancho.monitor.v1`, `sancho.account.v1`): servers, tokens, analytics, live, settings, organizations, dashboards; MCP server + OAuth | No |
| `exporter` | – | Periodic BigQuery load jobs when enabled in Settings | No |
| `migrate` | – | One-shot schema migrations | – |
| `clickhouse`, `postgres` | – | Event store, control plane | No |

### Configuration

| Variable | Used by | Default |
|---|---|---|
| `SANCHO_POSTGRES_URL` | all | `postgres://sancho:sancho@localhost:5432/sancho?sslmode=disable` |
| `SANCHO_CLICKHOUSE_URL` | all | `clickhouse://sancho:sancho@localhost:9000/sancho` |
| `SANCHO_ADMIN_TOKEN` | monitor | empty = API unauthenticated (dev only) |
| `SANCHO_SECRET_KEY` | monitor, exporter | empty = BigQuery credentials can't be stored |
| `SANCHO_PUBLIC_URL` | monitor | empty = MCP server disabled; origin of the web app (OAuth issuer) |
| `SANCHO_COLLECTOR_URL` | monitor | `SANCHO_PUBLIC_URL`; collector address handed to MCP servers by the MCP tools (Compose: `http://localhost:8081`) |
| `SANCHO_COLLECTOR_ADDR` / `SANCHO_MONITOR_ADDR` | collector / monitor | `:8081` / `:8082` |
| `SANCHO_TOKEN_CACHE_TTL` | collector | `60s` (revocation delay) |
| `SANCHO_MAX_BODY_BYTES` | collector | 8 MiB |
| `SANCHO_LIVE_POLL` | monitor | `1s` |
| `SANCHO_EXPORT_CHECK` | exporter | `30s` |
| `SANCHO_LOG_FORMAT=json`, `SANCHO_LOG_LEVEL=debug` | all | text, info |

## Repository layout

```
proto/sancho/            Protobuf: collector/v1 (SDK→collector), monitor/v1 + account/v1 (UI→monitor), mcp/v1 (shared)
gen/go/                  Generated Go (committed)
cmd/                     collector, monitor, exporter, migrate, loadgen (stock wiring)
pkg/                     Service code, migrations (SQL), tokens, secrets — importable by distributions
examples/                How to extend the engine (custom auth on the monitor API)
web/                     React UI (Vite); web/src/gen = generated TypeScript
sdk/<language>/          SDKs for MCP servers (TypeScript, Python, Go, Rust, .NET), each released on its own
deploy/                  Dockerfiles, nginx, ClickHouse config, compose/ (production overlay), vm/ (any host), gcp/ (Terraform, Cloud Build)
docs/                    Architecture, protocols, ADRs, research
```

## SDKs

One line in the MCP server, no-op without `SANCHO_TOKEN`; the same packages work with any
collector, hosted or self-hosted (set `SANCHO_ENDPOINT`). Each SDK is versioned and released on
its own from a tag `sdk/<language>/vX.Y.Z`.

Engine releases are automatic: after every merge to `main` whose CI passes, the release
workflow publishes a GitHub release and tag for the next patch version (`vX.Y.Z`) with its
notes. Minor and major bumps happen only when asked for: label the pull request
`release:minor` or `release:major`, or run the release workflow by hand.

| Language | Package | Install | Built on |
|---|---|---|---|
| TypeScript | [`sdk/typescript`](sdk/typescript) | `npm install sancho-observer` | `@modelcontextprotocol/sdk` |
| Python | [`sdk/python`](sdk/python) | `pip install sancho-observer` | `mcp` |
| Go | [`sdk/go`](sdk/go) | `go get github.com/nomukaiki/sancho-observer/sdk/go@latest` | `github.com/modelcontextprotocol/go-sdk` |
| Rust | [`sdk/rust`](sdk/rust) | `cargo add sancho-observer` | `rmcp` |
| .NET | `sdk/dotnet` | `dotnet add package Sancho.Observer` | `ModelContextProtocol` |

## Command-line client

`sancho` (npm package [`sancho-cli`](cli/npm/sancho-cli)) runs the Sancho MCP tools from a
terminal and creates ingest tokens without showing them: piped, it prints only the token, so it
can go straight into a secret store.

```bash
npm install -g sancho-cli
sancho login --url https://sancho.example.com      # browser sign-in; --device for a code
sancho health --server my-server --last 24h

# Cloud Run + Secret Manager: the token never appears on screen or in a chat.
sancho tokens create --server my-server --name "production (Cloud Run)" \
  | gcloud secrets versions add my-sancho-token --data-file=- --project my-project
gcloud run services update my-mcp-server --region europe-west1 --project my-project \
  --update-secrets SANCHO_TOKEN=my-sancho-token:latest

sancho tokens rotate --server my-server --name "production (Cloud Run)" \
  --to gcp-secret:my-project/my-sancho-token --grace 24h
```

`--to` also writes GitHub Actions secrets (`github-secret:<owner>/<repo>/<NAME>`) and env files
(`env-file:.env`). See [docs/cli.md](docs/cli.md).

## Development

```bash
make tools        # buf + protoc plugins
make generate     # after editing proto/
make test lint
make test-integration   # also runs database-backed tests (tenant isolation) against local postgres/clickhouse
docker compose up -d postgres clickhouse && go run ./cmd/migrate
go run ./cmd/collector & go run ./cmd/monitor &
cd web && npm install && npm run dev      # http://localhost:5173, proxies /api to :8082
```

## Documentation

| Doc | |
|---|---|
| [docs/architecture.md](docs/architecture.md) | Components, data flow, storage, security |
| [docs/protocols.md](docs/protocols.md) | Collection protocol (for SDK authors) and monitor API |
| [docs/mcp-server.md](docs/mcp-server.md) | The Sancho MCP server: connecting clients, tools, OAuth endpoints |
| [docs/cli.md](docs/cli.md) | The `sancho` command-line client: sign-in, commands, ingest tokens |
| [docs/deployment.md](docs/deployment.md) | Production on any VM; automated GCP deployment (`deploy/gcp/`) |
| [docs/open-core.md](docs/open-core.md) | What belongs in the engine, extension points, building a distribution |
| [docs/adr/](docs/adr/) | Decisions |
| [docs/open-questions.md](docs/open-questions.md) | Decided and still open |
| [docs/research/](docs/research/) | MCP landscape, storage evaluation |

## Status

Platform v0: collector, monitor API, UI, exporter and schemas work end to end with synthetic
data; organizations with tenant isolation, per-organization retention and BigQuery export.
SDKs for TypeScript, Python, Go, Rust and .NET. Not yet built: OTLP ingest, user sign-in.

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) (sign off
your commits with `git commit -s`), follow the [Code of Conduct](CODE_OF_CONDUCT.md), and
report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## License

Apache License 2.0 — see [LICENSE](LICENSE) and [NOTICE](NOTICE).
