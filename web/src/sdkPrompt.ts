// The prompt people paste into the coding agent that works on their MCP server, so the agent
// adds the Sancho SDK (sdk/<language> in this repository) for whichever language it uses.
// The token never appears in the prompt: the person copies it into the server's environment.

export const SDK_REPO = "https://github.com/nomukaiki/sancho-observer";

export interface Sdk {
  id: "typescript" | "python" | "go" | "rust" | "dotnet";
  label: string;
  /** Package as published to the language's registry. */
  pkg: string;
  /** Shell command that adds the package. */
  install: string;
  /** What the MCP server must be built with. */
  requires: string;
  /** The one change in the server's code, as the agent should make it. */
  instrument: string;
  /** Code that shows the change. */
  example: string;
}

export const SDKS: Sdk[] = [
  {
    id: "typescript",
    label: "TypeScript",
    pkg: "sancho-observer (npm)",
    install: "npm install sancho-observer",
    requires: "@modelcontextprotocol/sdk (McpServer or the low-level Server), Node.js 22+",
    instrument:
      "Wrap the server where it is created with instrument() from sancho-observer. With streamable HTTP servers created per request, wrap each one; they share one batching client.",
    example: `import { instrument } from "sancho-observer";
const server = instrument(new McpServer({ name: "my-server", version: "1.0.0" }));`,
  },
  {
    id: "python",
    label: "Python",
    pkg: "sancho-observer (PyPI)",
    install: "pip install sancho-observer",
    requires: "the official mcp package (FastMCP, MCPServer or the low-level Server), Python 3.10+",
    instrument: "Call sancho_observer.instrument(server) once, right after creating the server and before it starts serving.",
    example: `import sancho_observer
mcp = FastMCP("my-server")
sancho_observer.instrument(mcp)`,
  },
  {
    id: "go",
    label: "Go",
    pkg: "github.com/nomukaiki/sancho-observer/sdk/go",
    install: "go get github.com/nomukaiki/sancho-observer/sdk/go@latest",
    requires: "github.com/modelcontextprotocol/go-sdk v1.8.0+, Go 1.25+",
    instrument:
      "Call sancho.Instrument(server, nil) after mcp.NewServer and Shutdown the returned client on exit. For servers created per HTTP request, create one sancho.NewClient(nil) and add client.Middleware() to each server.",
    example: `import sancho "github.com/nomukaiki/sancho-observer/sdk/go"
server := mcp.NewServer(&mcp.Implementation{Name: "my-server", Version: "1.0.0"}, nil)
defer sancho.Instrument(server, nil).Shutdown(context.Background())`,
  },
  {
    id: "rust",
    label: "Rust",
    pkg: "sancho-observer (crates.io)",
    install: "cargo add sancho-observer",
    requires: "rmcp 3.11+ on tokio, Rust 1.89+",
    instrument:
      "Wrap the ServerHandler with sancho_observer::instrument(handler, Default::default()) and serve the result as before; call shutdown() on its client at exit. For streamable HTTP, create one sancho_observer::Client::from_env() and instrument each session's handler with it.",
    example: `let server = sancho_observer::instrument(MyServer::new(), Default::default());
let sancho = server.client().clone();
server.serve(rmcp::transport::stdio()).await?.waiting().await?;
sancho.shutdown().await;`,
  },
  {
    id: "dotnet",
    label: ".NET",
    pkg: "Sancho.Observer (NuGet)",
    install: "dotnet add package Sancho.Observer",
    requires: "the official ModelContextProtocol package, .NET 8+",
    instrument: "Add .WithSanchoObserver() to the AddMcpServer() builder chain.",
    example: `builder.Services.AddMcpServer()
    .WithStdioServerTransport()
    .WithTools<MyTools>()
    .WithSanchoObserver();`,
  },
];

/**
 * One prompt for every SDK: the agent picks the one that matches the server's language, so
 * the person doesn't have to choose first. The person sets the token themselves (it is shown
 * once in the UI), so the prompt leaves the variables' values alone.
 */
export function sdkInstallPrompt(server: { id: string; name: string }): string {
  const sdks = SDKS.map(
    (sdk) => `### ${sdk.label}
- Install: \`${sdk.install}\` (needs ${sdk.requires})
- ${sdk.instrument}

${sdk.example}

Docs: ${SDK_REPO}/tree/main/sdk/${sdk.id}`,
  ).join("\n\n");
  return `Add the Sancho SDK to the MCP server in this project, so Sancho (analytics for MCP servers) records how it is used. It is registered in Sancho as "${server.name}" (server id ${server.id}).

1. Work out the language and MCP library the server is built with, and use the matching SDK below. If none matches, stop and tell me.
2. Install the package and make the one change to the server's code that the SDK describes.
3. The SDK reads SANCHO_TOKEN and SANCHO_ENDPOINT from the environment and does nothing while SANCHO_TOKEN is unset. I set their values myself: don't create, write or ask me for a token. List both names without values in the example env file, if there is one, and tell me where the server reads its environment (a .env file, the deployment's secret store, or the MCP client config that launches it).
4. Build and run the tests. Then tell me what you changed.

${sdks}`;
}
