package sancho_test

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	sancho "github.com/nomukaiki/sancho-observer/sdk/go"
)

type greetIn struct {
	Name string `json:"name"`
}

type greetOut struct {
	Greeting string `json:"greeting"`
}

func greet(ctx context.Context, req *mcp.CallToolRequest, in greetIn) (*mcp.CallToolResult, greetOut, error) {
	return nil, greetOut{Greeting: "Hello, " + in.Name}, nil
}

// A stdio MCP server instrumented with one line. Run it with SANCHO_TOKEN and
// SANCHO_ENDPOINT set; without them it behaves exactly as before.
func ExampleInstrument() {
	server := mcp.NewServer(&mcp.Implementation{Name: "greeter", Version: "1.0.0"}, nil)
	defer sancho.Instrument(server, nil).Shutdown(context.Background())

	mcp.AddTool(server, &mcp.Tool{Name: "greet", Description: "Say hello"}, greet)

	// Log to stderr, never to stdout: stdout carries the stdio transport.
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Print(err)
	}
}

// A streamable HTTP server that creates a server per request shares one client and adds
// only its middleware to each server.
func ExampleClient_Middleware() {
	client := sancho.NewClient(&sancho.Options{ServerName: "greeter", ServerVersion: "1.0.0"})
	defer client.Shutdown(context.Background())

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		server := mcp.NewServer(&mcp.Implementation{Name: "greeter", Version: "1.0.0"}, nil)
		server.AddReceivingMiddleware(client.Middleware())
		mcp.AddTool(server, &mcp.Tool{Name: "greet"}, greet)
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	_ = (&http.Server{Addr: ":8080", Handler: handler, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe()
}

// Servers that are not built with the Go MCP SDK record events themselves.
func ExampleClient_Record() {
	client := sancho.NewClient(nil) // configured from SANCHO_* environment variables
	defer client.Shutdown(context.Background())

	start := time.Now()
	// ... handle a tools/call request ...
	client.Record(sancho.Event{
		StartTime: start,
		Duration:  time.Since(start),
		Method:    "tools/call",
		Target:    "greet",
		Status:    sancho.StatusOK,
		Client:    sancho.ClientInfo{Name: "some-agent", Version: "1.0.0"},
		Transport: sancho.TransportStreamableHTTP,
	})
}
