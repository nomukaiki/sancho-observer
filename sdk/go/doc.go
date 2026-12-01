// Package sancho records how an MCP server is used and sends it to a Sancho collector.
//
// Add one line to a server built with the official Go MCP SDK
// (github.com/modelcontextprotocol/go-sdk/mcp):
//
//	server := mcp.NewServer(&mcp.Implementation{Name: "issues", Version: "1.4.0"}, nil)
//	defer sancho.Instrument(server, nil).Shutdown(context.Background())
//
// [Instrument] installs a receiving middleware that turns every MCP request and its
// response into one event (method, tool / prompt / resource name, status, duration,
// client, trace ids, sizes) and batches the events to the collector in the background.
// It also sends a snapshot of the server's tools, prompts and resources at start-up and
// whenever they change.
//
// # Configuration
//
// Environment variables, overridden by the matching [Options] fields:
//
//	SANCHO_TOKEN            server token; without it the package does nothing at all
//	SANCHO_ENDPOINT         collector base URL, e.g. https://collector.example.com
//	SANCHO_SERVER_NAME      defaults to the server's Implementation.Name
//	SANCHO_SERVER_VERSION   defaults to the server's Implementation.Version
//	SANCHO_CAPTURE_PAYLOADS "true" to also send redacted, truncated arguments and results
//	SANCHO_DEBUG            "true" to log diagnostics to stderr
//
// # Safety
//
// The package never panics into the host server, never writes to stdout (so it is safe
// with the stdio transport), and never makes a request wait on the network: events are
// queued in memory (bounded, dropping the oldest) and sent by a background goroutine.
// Delivery is at-least-once; failed batches are retried with the same event ids.
//
// Servers that are not built with the Go MCP SDK can use [NewClient], [Client.Record] and
// [Client.RecordCatalog] directly.
package sancho
