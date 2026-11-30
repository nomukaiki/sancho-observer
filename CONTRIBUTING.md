# Contributing to Sancho

Thanks for helping! Sancho is the open-source engine for agent analytics on MCP servers:
collector, monitor API, web UI, exporter, schemas and protocols. Bug reports, docs fixes,
SDKs, queries, UI improvements and new exporters are all welcome.

## Before you start

- **Small fixes** (typos, docs, obvious bugs): open a pull request directly.
- **Features or behaviour changes**: open an issue first so we can agree on the approach.
  Changes to the protocols (`proto/`) or the storage schema need a short design note, and
  larger decisions get an ADR in `docs/adr/`.
- Read [docs/architecture.md](docs/architecture.md) and [docs/open-core.md](docs/open-core.md)
  (what belongs in this repository, and the extension points other distributions use).

## Development setup

You need Go (version in `go.mod`), Node 22, Docker, and `make`.

```bash
make tools                                   # buf + protoc plugins
docker compose up -d postgres clickhouse
go run ./cmd/migrate
go run ./cmd/collector & go run ./cmd/monitor &
cd web && npm install && npm run dev         # http://localhost:5173
make loadgen TOKEN=sancho_...                # synthetic traffic
```

Or run everything in containers with `make up`.

## Making a change

- `make test lint` must pass. CI also checks generated code, builds every image and
  validates the deployment config.
- **Protobuf** (`proto/`): run `make generate` and commit `gen/go` and `web/src/gen`. Keep
  `buf lint` clean and changes wire-compatible (add fields, never renumber or reuse).
- **Migrations** (`pkg/migrations/{postgres,clickhouse}`): add a new `NNNN_name.sql` file,
  never edit one that has been released. ClickHouse files: one statement per
  `;`-terminated line end.
- **ClickHouse queries**: bind values with `?`; only validated integers and known column
  names may be formatted into SQL.
- **Go API** (`pkg/`): exported packages are used by other distributions. Prefer additive
  changes; call out breaking ones in the PR description.
- **Dependencies**: pin exact versions released at least two weeks before you add them.
- Add or update tests with the change, and update docs when behaviour or configuration
  changes.

## Commits and sign-off (DCO)

We use the [Developer Certificate of Origin](https://developercertificate.org/) instead of
a CLA. Sign off every commit to certify you wrote it or have the right to submit it under
the Apache-2.0 license:

```bash
git commit -s -m "collector: reject events with empty method"
```

This adds a `Signed-off-by: Your Name <you@example.com>` line. Pull requests with
unsigned commits can't be merged; fix them with `git rebase --signoff main`.

Write commit subjects in the imperative, prefixed with the area when it helps
(`monitor:`, `web:`, `proto:`, `deploy:`, `docs:`).

## Pull requests

- Keep them focused: one logical change per PR.
- Fill in the template: what changed, why, and how you tested it.
- A maintainer reviews within a few days. Be ready to iterate; we squash or rebase-merge.

## Reporting security issues

Do **not** open a public issue. See [SECURITY.md](SECURITY.md).

## Code of conduct

Everyone taking part is expected to follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## License

By contributing you agree that your contributions are licensed under the
[Apache License 2.0](LICENSE).
