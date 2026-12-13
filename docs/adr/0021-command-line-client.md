# ADR 0021 — The sancho command-line client, and tokens that skip the chat

- Status: **Proposed**
- Date: 2026-12-13

## Context
Everything the Sancho MCP server does from a chat (health reports, errors, dashboards,
registering servers) had no terminal equivalent. Worse, `create_ingest_token` returned the new
ingest token to the model: the secret passed through the conversation, and a person then copied
it by hand into a secret store such as Google Secret Manager.

We want a `sancho` command that does what the MCP tools do, signs in with the same accounts as
the web app, and creates ingest tokens that go straight into a secret store without appearing
on screen or in a chat.

## Decision

### Where the CLI lives and what it shares with the MCP server
1. **The CLI is written in Go, in this repository** (`cmd/sancho`, `pkg/cli`). Self-hosters
   need it as much as the hosted service, so it belongs in the engine (ADR 0005).
2. **One client library, no copied logic.** The MCP tools (`pkg/mcptools`) already call the
   monitor API through Connect clients, in process. They now also accept a network client
   (`mcptools.Options.Client` + `BaseURL`). The CLI runs the very same tool handlers against
   `<origin>/api` and prints their structured results: `sancho health` *is* `get_health_report`,
   `sancho errors` *is* `investigate_errors`, and so on. `--json` prints the tool's
   `structuredContent`, so the JSON output is the one documented for the tools in
   [docs/mcp-server.md](../mcp-server.md) and is covered by the same tests. Token commands
   call `ServerService` directly with the same clients.
   A TypeScript CLI would have had to re-implement the insight logic (findings, thresholds,
   grouping) or call the MCP endpoint as an MCP client; neither keeps one implementation.
3. **Shipped on npm as prebuilt binaries.** The package is `sancho-cli` (the name `sancho` is
   taken on npm); its binary is `sancho`, so `npx sancho-cli …` and `npm i -g sancho-cli`
   work. Like esbuild, the main package has one optional dependency per platform
   (`sancho-cli-darwin-arm64`, `sancho-cli-linux-x64`, …) holding the Go binary, and a small
   Node launcher that execs it. No postinstall script and no download at run time. Homebrew can
   follow from the same release artifacts.

### Sign-in
4. **Sancho is the authorization server**; Google, GitHub or the operator token only prove who
   the person is, through the deployment's existing sign-in (`oauth.SignIn`). A person who signs
   in with Google on the web and on the CLI is the same user because both go through the same
   sign-in and the same `users` row.
5. **A built-in native client.** `oauth.Options.NativeClients` declares first-party public
   clients. The CLI is `sancho-cli` (`apiauth.CLIClient`). It needs no registration and may
   redirect only to `http://127.0.0.1/callback` or `http://[::1]/callback` on any port (RFC 8252
   §7.3). PKCE S256 and `state` are required as for every client. The consent page names it and
   says the redirect goes to "this computer".
6. **Device flow** (RFC 8628) for machines without a browser: `POST /oauth/device_authorization`,
   the verification page `/oauth/device` (sign-in, then the code, the scopes and a phishing
   warning, then Allow/Deny), and the `urn:ietf:params:oauth:grant-type:device_code` grant with
   `authorization_pending` / `slow_down` / `access_denied` / `expired_token`. Device and user
   codes are stored hashed (`oauth_device_codes`), expire after 10 minutes and work once. Only
   native clients may use it.
7. **Provider hint.** `provider=google|github` on the authorization request (or device
   verification URL) is carried through `StartSignIn`'s return path; `oauth.ProviderHint`
   reads it so a sign-in page can skip the choice. The engine does not interpret it.
8. **A second resource with its own audience.** The authorization server protects
   `<origin>/mcp` and, new, `<origin>/api` (`oauth.Options.Resources`, `apiauth.Resource()`).
   Only native clients may ask for `/api`. MCP tokens are rejected by the API and API tokens by
   `/mcp`. `apiauth.Middleware` turns an API access token into the user's `account.Principal`
   (membership checked on every request, as for MCP) and keeps the `oauth.Grant` in the context.
   Requests without an OAuth access token go on to the deployment's own authentication
   (sessions, the operator token) unchanged.
9. **Tokens the CLI keeps.** Access tokens last 1 hour, refresh tokens 30 days, rotating on
   every use with reuse detection that revokes the whole sign-in (unchanged from ADR 0008).
   The CLI stores them in the OS keychain (macOS Keychain, libsecret, Windows Credential
   Manager), or in a 0600 file with a warning when there is none. `sancho logout` revokes the
   refresh token (RFC 7009) and deletes them. Profiles (`--profile`, `SANCHO_PROFILE`) keep
   several accounts or deployments apart.

### Scopes
10. A new scope, **`tokens:write`**, is needed to create and revoke ingest tokens, and it is the
    only scope under which the API returns a token's secret. `CreateServer` issues a first
    token only when the caller has it; otherwise the caller sets `without_token`.
11. **Scopes are enforced by the API**, not only by the MCP server: `monitor.ScopeInterceptor`
    always runs after the tenant check and limits callers that carry an OAuth grant (MCP tools
    and the CLI) to the RPCs in `procedureScopes`, with the scope listed there. Settings,
    members, invitations and organizations stay web-only. Web sessions and the operator token
    carry no grant and keep their role-based access. Distributions list the scopes of their own
    RPCs in `monitor.Options.ProcedureScopes`. A test fails when an RPC is added without
    classifying it.

### Ingest tokens
12. Tokens may **expire** (`CreateTokenRequest.expire_time`, `sancho tokens create --expires 90d`)
    and a revocation may be **scheduled** (`RevokeTokenRequest.revoke_time`, at most 30 days
    ahead) so `sancho tokens rotate --grace 24h` can revoke the old token after deployments
    picked up the new one. The collector accepts a token until the earlier of the two, also
    from its cache. It records `last_used_at`, at most once a minute per token, in the
    background. Creation and revocation stay in the audit log with the prefix, name and times.
13. A token can only ingest, for one server (unchanged). Only a SHA-256 hash of its secret is
    stored, and the secret is shown once.

### The MCP tools stop handing tokens to the model
14. `create_ingest_token` no longer creates a token by default. It checks the server and
    returns the exact `sancho tokens create --server <id> --name <label> …` commands, one per
    destination (Secret Manager, GitHub secret, `.env`, a pipe), plus `SANCHO_ENDPOINT` and the
    SDK steps. `register_server` registers without a token and returns the same commands.
    Returning the raw token stays possible only with an explicit `return_token: true` and the
    `tokens:write` scope, for clients that cannot run commands.

### What the CLI does with a token
15. `sancho tokens create` writes the token to stdout only when stdout is not a terminal (a
    pipe); on a terminal it refuses unless `--reveal` is given and explains how to pipe it or
    use `--to`. `--to gcp-secret:<project>/<secret>` (Application Default Credentials),
    `--to github-secret:<owner>/<repo>/<NAME>` (sealed with the repository's public key, using
    `GH_TOKEN`/`GITHUB_TOKEN` or `gh auth token`) and `--to env-file:<path>` (mode 0600) write it
    from inside the process. Tokens never reach logs, errors or `--verbose` output: everything
    after the token prefix is masked by one redaction layer that all output goes through.

## Later, without breaking changes
- **Automation without a person** (CI): the CLI reads `SANCHO_API_KEY` as a bearer credential
  next to the profile's sign-in, today accepted for the operator token. Scoped, organization-level
  API keys can be added behind the same variable and the same `apiauth.Middleware` (a new token
  prefix), and workload identity federation as an RFC 8693 token-exchange grant on
  `/oauth/token` (`subject_token` = a Google, GitHub Actions or AWS identity token, checked
  against the issuer's keys) that returns the same `/api` access tokens. Neither changes the
  CLI's commands or the API.
- Homebrew formula from the release artifacts.

## Consequences
- The CLI and the MCP server can't drift apart: they run the same code against the same API
  with the same scope checks.
- Distributions must chain `apiauth.Middleware` in front of their own API authentication and
  add `apiauth.Resource()` and `apiauth.CLIClient` to their `oauth.Options` to support the CLI.
- MCP clients connected before this change have no `tokens:write`. Only `return_token` needs it;
  everything else works as before.
