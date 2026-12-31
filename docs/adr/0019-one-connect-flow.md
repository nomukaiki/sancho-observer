# ADR 0019 — One place to connect an MCP server, with the token in the person's hands

- Status: **Accepted**
- Date: 2026-12-08

## Context
Connecting an MCP server had two separate pages with different instructions: the "Add MCP
server" card (an agent prompt by default, a manual form behind a toggle) and the server's
"Setup & tokens" tab (a per-language agent prompt plus a token table). The default agent flow
had the coding agent create the ingest token through the Sancho MCP server and store it in the
server's environment. When the agent was not allowed to write where that environment lives
(for example a production secret store), the token was stuck in a temporary file and the
person had to finish with shell commands.

## Decision
1. **One set of steps** (`web/src/pages/Connect.tsx`), shown in both places: put the token in
   the server's environment, add the SDK, restart and wait for the first event. "Add MCP
   server" puts "Name your server" in front of them; the Setup tab offers "Create token" in
   the first step for a server that already exists. The token table there only lists and
   revokes tokens.
2. **The person holds the token.** It is shown once, to the signed-in person, as
   `SANCHO_TOKEN` and `SANCHO_ENDPOINT` fields with copy buttons, and is kept only in
   component state. The token is masked (only its public prefix is readable) until the person
   chooses "View"; "Copy" works without revealing it. The SDK prompt for the coding agent
   leaves the variables' values alone.
3. **One SDK prompt for every language.** The agent works out the server's language and picks
   the matching SDK from the list in the prompt, so the person no longer picks a language
   first. Per-language instructions stay under "Do it by hand".
4. The full agent flow (register through the Sancho MCP server) stays as a secondary option,
   "Let a coding agent do it". Its prompt now tells the agent to stop and say where the
   variables go when it cannot write there, instead of leaving the token in a file.
5. Step 4 polls `GetServer` every 3 s until `last_event_time` is set, so the person sees the
   integration work without leaving the page.

## Consequences
- Web-only change; no API or proto change.
- `TokenReveal` is gone; any new place that creates a token should render `EnvFields`.
