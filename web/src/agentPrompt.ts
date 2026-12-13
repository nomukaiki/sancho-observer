// The prompt people paste into the coding agent that works on their MCP server, so the
// agent registers the server through the Sancho MCP server (tools register_server and
// create_ingest_token, docs/mcp-server.md). The tools return sancho command-line commands
// that write a new token straight into the server's secret store (ADR 0021), so the token
// never passes through the conversation; the details come back in the tool result
// (commands, next_steps), so this text stays short and stable.

/** URL of the Sancho MCP server for this web app. */
export function mcpUrl(origin: string = window.location.origin): string {
  return `${origin.replace(/\/$/, "")}/mcp`;
}

/**
 * Collector address MCP servers send events to. Production serves the collector on the same
 * origin; the plain compose setup publishes it on port 8081 next to the UI on 8080 (or Vite
 * on 5173).
 */
export function collectorEndpoint(loc: Pick<Location, "protocol" | "hostname" | "port" | "origin"> = window.location): string {
  const { protocol, hostname, port, origin } = loc;
  return port === "8080" || port === "5173" ? `${protocol}//${hostname}:8081` : origin;
}

/** Claude Code command that connects the Sancho MCP server. */
export function connectCommand(url: string = mcpUrl()): string {
  return `claude mcp add --transport http sancho ${url}`;
}

export function agentSetupPrompt(url: string = mcpUrl()): string {
  return `Connect the MCP server in this project to Sancho, the analytics service for MCP servers, using the Sancho MCP server (${url}).

1. Check that you have the Sancho tools list_servers and register_server. If not, stop and ask me to connect Sancho to you (Claude Code: \`${connectCommand(url)}\`, then restart the session; other clients: add ${url} as a remote MCP server) and approve all scopes when the browser opens.
2. Work out this MCP server's name (from its server info or package manifest) and its repository URL as https (from the git remote), if it has one.
3. Call list_servers. If a server with the same name or URL is already registered, call create_ingest_token with its id; otherwise call register_server with the name and URL.
4. Follow next_steps in the result: pick the sancho command from "commands" that writes SANCHO_TOKEN straight into where this server's environment lives (a secret store or a git-ignored .env), and set SANCHO_ENDPOINT next to it. Run it if you can run commands here (sancho login opens my browser once); otherwise give me the exact command to run. Never ask me for the token or print it.
5. Tell me the server id, where you put the variables, and the dashboard_url.`;
}
