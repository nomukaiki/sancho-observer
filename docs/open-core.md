# Open core: the engine and distributions built on it

This repository is the **Sancho engine**, licensed Apache-2.0. Anyone can self-host it, and
anyone can build a distribution on top of it, including a hosted (SaaS) service. The hosted
Sancho service is one such distribution: it lives in a separate, private repository and
depends on this one like any other consumer would. Decision record:
[ADR 0005](adr/0005-open-core.md).

## What goes where

| In this repository (engine, public) | In a distribution (for example the private SaaS repository) |
|---|---|
| Protocols: `sancho.collector.v1`, `sancho.monitor.v1`, `sancho.mcp.v1` | Commercial website, pricing, docs-site theme |
| Collector, monitor API, exporter, migrate, loadgen | Operator/admin back office (users, invites, plans, support tools) |
| Event and control-plane schemas | Hosted sign-in (Google/OIDC providers, sessions), billing, plan limits and quotas |
| Organizations, memberships and tenant-scoped queries | Its own Postgres/ClickHouse tables (namespaced migrations) |
| Web UI for analytics and settings | Its own branding and web build, if it differs |
| Self-host deployment: Compose, any-VM, GCP automation | Production infrastructure for the hosted service, secrets, domains |
| SDKs and the protocol docs SDK authors need | Customer data, internal runbooks |

Rule of thumb: **if a self-hosted user would need it to run Sancho for their own team, it
belongs in the engine.** Features that only make sense when you operate Sancho for paying
customers belong in the distribution.

When the line is unclear, prefer making the engine *extensible* (an interface, a hook, an
option) over putting product-specific code in it.

## Extension points

Distributions import the engine as a Go module and use these hooks instead of forking.
Everything under `pkg/` is importable; the `cmd/` binaries are the stock wiring.

| Need | Hook | Package |
|---|---|---|
| Authentication for the monitor API (sessions, OIDC, API keys): store an `account.Principal` with `account.WithPrincipal` | `monitor.Options.Middleware` (put it before `account.AdminAuth` to keep the operator token) | `pkg/monitor`, `pkg/account` |
| Authorization, audit logging, rate limits on every RPC (they run after the engine's own tenant check, which is always on) | `monitor.Options.Interceptors` (Connect interceptors) | `pkg/monitor` |
| Quotas on servers, tokens and retention (plan limits), enforced inside the engine's transactions | `monitor.Options.Limits` | `pkg/monitor` |
| Organizations, users, memberships, audit entries | `account.Store` | `pkg/account` |
| Extra RPC services or HTTP routes on the monitor (accounts, billing) | `monitor.Options.Register` | `pkg/monitor` |
| The app's sign-in for MCP clients (OAuth consent); principal of MCP requests | `oauth.SignIn` (returns an `account.Principal`) + `mcpserver.Options.Context` | `pkg/oauth`, `pkg/mcpserver` |
| Quotas or rate limits on ingest | wrap `collector.Verifier` (e.g. around `collector.TokenVerifier`) | `pkg/collector` |
| Extra tables | `migrations.Set` + `PostgresSet` / `ClickHouseSet` (versions recorded as `<namespace>/<version>`) | `pkg/migrations` |
| Running an HTTP service with health checks and graceful shutdown | `httpserver.Run` | `pkg/httpserver` |
| Environment config, logging, DB connections | `config`, `db` | `pkg/config`, `pkg/db` |

[`examples/custom-monitor`](../examples/custom-monitor/main.go) is a compiled example of a
monitor with its own authentication, authorization and routes. `TestNewHandlerExtensionPoints`
in `pkg/monitor` guards the hooks.

If you need a hook that does not exist, open an issue or PR here: adding a small, general
extension point is preferred over carrying a patch in a distribution.

### Stability

The engine is pre-1.0. Protocols follow the buf compatibility rules (wire-compatible
changes only). The Go API in `pkg/` may change between minor versions; breaking changes are
listed in the release notes. Distributions should pin a released version.

## Building the private SaaS repository

Suggested layout of the private repository:

```
sancho-cloud/                      (private)
  go.mod                           requires github.com/nomukaiki/sancho-observer vX.Y.Z
  cmd/monitor/main.go              monitor.NewHandler + cloud auth middleware/interceptors
  cmd/collector/main.go            collector.NewService with a quota-enforcing Verifier
  cmd/migrate/main.go              engine migrations, then migrations.Set{Namespace: "cloud"}
  cmd/admin/                       operator back office (service)
  internal/auth, internal/billing  hosted-only code
  migrations/{postgres,clickhouse} cloud tables (NNNN_name.sql)
  proto/sancho/cloud/v1/           cloud-only APIs (accounts, billing, admin)
  admin/                           admin web app
  site/                            marketing website
  web/                             optional: branded build of the engine UI
  deploy/                          production infrastructure
```

How it consumes the engine:

- **Go**: a normal module dependency on a tagged release. For local work on both at once,
  use a `go.work` file (not committed) or a temporary `replace` directive.
- **Protobuf**: cloud-only protos import the engine's protos (vendor `proto/` at the pinned
  tag, or depend on a published buf module). Use a separate package (`sancho.cloud.v1`)
  so the engine's packages are never redefined.
- **Container images**: build the cloud binaries from the private repo with the same
  Dockerfile pattern (`deploy/docker/go.Dockerfile`). Engine-only images (exporter) can be
  used as published.
- **Web UI**: either serve the engine's UI as is (the default), or build it from the pinned
  engine source with cloud pages added. Upstream UI changes that are useful to self-hosters.
- **Migrations**: run the engine's `migrations.Postgres`/`ClickHouse` first, then the cloud
  `Set`. Cloud tables may reference engine tables; never alter engine tables from the cloud
  set. Propose the change upstream instead.

### Workflow between the two

1. Fix bugs and build general features in the engine first (public PR), then bump the
   version in the private repo.
2. Keep the private repo free of engine copies: if you find yourself copying a file from
   here, add an extension point instead.
3. Never push private branches to the public repository. Keep them in the private remote
   only.
