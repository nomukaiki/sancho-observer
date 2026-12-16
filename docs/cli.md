# The `sancho` command-line client

`sancho` does from a terminal what the [Sancho MCP server](mcp-server.md) does from a chat:
analytics for your MCP servers, dashboards, agent companion settings, and **ingest tokens that
go straight into a secret store** without appearing on screen or in a chat transcript.

Design and security decisions: [ADR 0021](adr/0021-command-line-client.md).

## Install

```bash
npm install -g sancho-cli     # installs the `sancho` command
npx sancho-cli --help         # or run it without installing
```

The npm package carries a prebuilt binary for macOS, Linux and Windows (x64 and arm64); npm
installs only the one for your machine. Node.js 18 or newer. From source:
`go install github.com/nomukaiki/sancho-observer/cmd/sancho@latest`.

## Sign in

```bash
sancho login --url https://sancho.example.com    # first time: the Sancho web app's origin
sancho login                                     # later: the profile remembers the URL
sancho login --device                            # no browser here: a link and a code to open elsewhere
sancho login --provider github                   # skip the provider choice page
sancho whoami                                    # account, sign-in provider, organization
sancho logout                                    # revokes the sign-in on the server and forgets it
```

You sign in with the same account as the web app. Sancho is the OAuth authorization server
(the same one MCP clients use); the CLI is the built-in public client `sancho-cli`:

- **Browser flow (default, RFC 8252):** the CLI listens on `127.0.0.1` on a random port, opens
  `/oauth/authorize` with PKCE (S256) and a random `state`, and checks both when the browser
  comes back. Redirect URIs are accepted only on the loopback address.
- **Device flow (`--device`, RFC 8628):** prints a URL and an `XXXX-XXXX` code; open it on any
  device, sign in and confirm the code. The CLI polls until you approve or deny.
- The CLI keeps a short-lived access token (1 hour) and a refresh token that rotates on every use
  (reusing an old one revokes the whole sign-in). Both are stored in the system keychain (macOS
  Keychain, Secret Service/libsecret on Linux, Windows Credential Manager). Where no keychain is
  available they go to a file only you can read (`credentials-<profile>.json`, mode 0600), with a
  warning.
- Tokens are bound to the `/api` resource with scopes `analytics:read`, `dashboards:write`,
  `servers:write` and `tokens:write`. A sign-in for the MCP server (`/mcp`) can't call `/api`,
  and the other way round.

### Profiles

Each profile is one account on one Sancho. `--profile <name>` or `SANCHO_PROFILE` picks one;
`sancho profiles` lists them. The first profile you sign in to becomes the default.

## Analytics commands

| Command | MCP tool |
|---|---|
| `sancho servers list` / `servers register` | `list_servers` / `register_server` |
| `sancho servers use <id or name>` | sets the profile's default `--server` |
| `sancho health` | `get_health_report` |
| `sancho overview` | `get_overview` |
| `sancho errors` | `investigate_errors` |
| `sancho breakdown --dimension tool` | `get_breakdown` |
| `sancho compare` | `compare_periods` |
| `sancho usability` | `get_tool_usability` |
| `sancho transitions` | `get_tool_transitions` |
| `sancho sessions` | `get_session_outcomes` |
| `sancho feedback` | `get_feedback` |
| `sancho agent-feedback` | `get_agent_feedback` |
| `sancho brief` | `get_improvement_brief` |
| `sancho companion get` / `companion set` | `get_companion_config` / `update_companion_config` |
| `sancho experiments list|plan|start|result|conclude|library` | `list_experiments`, `plan_experiment`, `start_experiment`, `get_experiment_result`, `conclude_experiment`, `get_survey_library` |
| `sancho dashboards list|get|create|delete` | `list_dashboards`, `get_dashboard`, `create_dashboard`, `delete_dashboard` |
| `sancho capabilities` | `get_client_capabilities` |
| `sancho events` | `list_events` |
| `sancho timeseries` | `get_timeseries` |
| `sancho catalog` | `get_catalog_usage` |

The commands run the MCP tools' own code (`pkg/mcptools`) against the monitor API, so the CLI
and the MCP server always answer the same way. Flags come from the tools' input schemas; every
command has `--help`.

- `--server <id or name>`: defaults to `SANCHO_SERVER`, then the profile's default
  (`sancho servers use`). Without any, analytics commands pick the most recently active
  server, as the MCP tools do; token commands ask for one.
- `--last 24h|7d|…` or `--start` / `--end` in RFC 3339. Times are UTC.
- `--filter dimension=value`, repeatable.
- Output is a table (or the tool's text summary). `--json` prints the tool's structured
  result, the same JSON the MCP tool returns as `structuredContent`; field names follow the
  monitor API ([protocols.md](protocols.md)) and only gain fields over time.

## Ingest tokens

An ingest token lets one MCP server's SDK send usage data for that server, and nothing else:
it can't read analytics or change settings. Sancho stores only a hash, shows a token once when
it is created, and records creating and revoking it in the audit log. Creating and revoking
tokens needs the `tokens:write` scope.

### Create

```bash
# Pipe: only the token and a newline go to stdout.
sancho tokens create --server my-server --name "production (Cloud Run)" \
  | gcloud secrets versions add my-sancho-token --data-file=- --project my-project

# Or let the CLI write it:
sancho tokens create --server my-server --name prod --to gcp-secret:my-project/my-sancho-token
sancho tokens create --server my-server --name ci   --to github-secret:acme/my-mcp/SANCHO_TOKEN
sancho tokens create --server my-server --name dev  --to env-file:.env --expires 90d
```

On a terminal, `sancho tokens create` refuses to print the token unless you add `--reveal`,
and explains the pipe and `--to` instead. `--expires` takes a duration (`90d`, `12h`) or an RFC
3339 time.

| `--to` | Writes | Credentials |
|---|---|---|
| `gcp-secret:<project>/<secret>` | a new Secret Manager version (with a CRC32C checksum); the secret must exist | Application Default Credentials (`gcloud auth application-default login`, or the workload's service account); needs `roles/secretmanager.secretVersionAdder` |
| `github-secret:<owner>/<repo>/<NAME>` | a GitHub Actions repository secret, sealed with the repository's public key | `GH_TOKEN`, `GITHUB_TOKEN`, or the `gh` CLI's sign-in; `GITHUB_API_URL` for GitHub Enterprise |
| `env-file:<path>` | `SANCHO_TOKEN=…` in that file (replaced or appended; mode 0600) | none; warns when the file isn't ignored by git |

If writing to the destination fails, the CLI revokes the token it just created and tells you
why, so no unused token is left behind.

### List, revoke, rotate

```bash
sancho tokens list [--server my-server | --all]     # name, prefix, server, created, expires, last used, state
sancho tokens revoke sancho_AbCdEf12                 # by prefix or id; --in 24h to schedule it
sancho tokens rotate --server my-server --name "production (Cloud Run)" \
  --to gcp-secret:my-project/my-sancho-token --grace 24h
```

`tokens list` never shows a token, only its prefix. `tokens rotate` creates a new token with
the same name, stores it, then revokes the server's other active tokens with that name after
`--grace` (default 24h, at most 30d; `0` revokes them now), so running deployments keep
working until they pick up the new secret. If storing the new token fails, nothing is revoked.

### Example: Cloud Run with Secret Manager

```bash
# Once: a secret, and the Cloud Run service reads it as SANCHO_TOKEN.
gcloud secrets create my-sancho-token --replication-policy=automatic --project my-project
sancho tokens create --server my-server --name "production (Cloud Run)" \
  | gcloud secrets versions add my-sancho-token --data-file=- --project my-project
gcloud run services update my-mcp-server --region europe-west1 --project my-project \
  --update-secrets SANCHO_TOKEN=my-sancho-token:latest \
  --update-env-vars SANCHO_ENDPOINT=https://ingest.sancho.example.com

# Later: rotate. The old token keeps working for a day while new revisions roll out.
sancho tokens rotate --server my-server --name "production (Cloud Run)" \
  --to gcp-secret:my-project/my-sancho-token
gcloud run services update my-mcp-server --region europe-west1 --project my-project \
  --update-secrets SANCHO_TOKEN=my-sancho-token:latest
```

`sancho servers register` prints the `SANCHO_ENDPOINT` for your Sancho.

## The MCP server never sees the token

The MCP tools `register_server` and `create_ingest_token` no longer return a raw token. They
return the token's server, the environment variables to set, and a `commands` object with the
exact `sancho tokens create …` command for each destination (pipe, Secret Manager, GitHub,
env file), for the agent to run or show you. Passing `return_token: true` keeps the old
behaviour (the token in the result), and needs the `tokens:write` scope on the MCP sign-in.

## Security

- The CLI never prints a token except on the pipe or with `--reveal`. Everything else it writes
  (messages, errors, `--verbose` request logs) goes through a filter that masks every Sancho
  token after its prefix (`sancho_AbCdEf12_****`, `sat_****`, `Bearer ****`).
- `--verbose` logs requests and responses to stderr, masked the same way.
- Errors say what to do next (`Run: sancho login`, the missing IAM role, the secret to create).

## Automation and CI

For now, a script can set `SANCHO_API_KEY` to a bearer token the server accepts (a self-hosted
Sancho's operator token). Scoped, revocable API keys for CI and workload identity federation
(exchanging a GitHub Actions or Google OIDC token, RFC 8693) are planned in ADR 0021 and fit
into the same `/api` resource and scopes without changes to the commands.

## Environment

| Variable | |
|---|---|
| `SANCHO_URL` | Sancho web app origin (instead of `--url`) |
| `SANCHO_PROFILE` | profile to use |
| `SANCHO_SERVER` | default `--server` |
| `SANCHO_API_KEY` | bearer token to use instead of the sign-in (automation) |
| `SANCHO_CONFIG_DIR` | where `config.json` lives (default: the OS config dir + `/sancho`) |

## Exit codes

`0` success, `1` an error (the message says what to do), `2` wrong usage (unknown command or
flag, missing `--name`, a token that would go to a terminal).

## Releasing (maintainers)

The CLI is versioned on its own: bump `cli/npm/sancho-cli/package.json`, merge, and push a tag
`cli/vX.Y.Z`. The `release-cli` workflow builds the six platform packages
(`sancho-cli-<os>-<cpu>`) and the `sancho-cli` launcher and publishes them with npm trusted
publishing and provenance. Each package needs a trusted publisher on npmjs.com pointing at
that workflow; npm can only add one to a package that exists, so the very first version of
each package is published by hand (`cli/npm/build.sh X.Y.Z`, then `npm publish` in every
`dist/npm/*` directory, platform packages first).
