# sancho-cli

The `sancho` command: [Sancho](https://github.com/nomukaiki/sancho-observer) analytics for
your MCP servers from a terminal, and ingest tokens that go straight into a secret store
without appearing on screen.

```bash
npm install -g sancho-cli
sancho login --url https://sancho.example.com
sancho health --server my-server --last 24h

# The token goes into Secret Manager; your terminal never shows it.
sancho tokens create --server my-server --name "production (Cloud Run)" \
  | gcloud secrets versions add my-sancho-token --data-file=- --project my-project
```

Full documentation: [docs/cli.md](https://github.com/nomukaiki/sancho-observer/blob/main/docs/cli.md).

Apache-2.0.
