package sancho

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type searchIn struct {
	Query  string `json:"query"`
	APIKey string `json:"apiKey,omitempty"`
}

type searchOut struct {
	Hits []string `json:"hits"`
}

func newTestServer() *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: "issues", Version: "1.4.0"}, nil)
}

func addFeatures(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "search_issues", Description: "Search issues"},
		func(ctx context.Context, req *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
			return nil, searchOut{Hits: []string{"#1 " + in.Query}}, nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "fail"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
			return nil, nil, errors.New("the tracker is down")
		})
	server.AddPrompt(&mcp.Prompt{Name: "triage"}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: "triage"}}}}, nil
	})
	server.AddResourceTemplate(&mcp.ResourceTemplate{Name: "issue", URITemplate: "issues://{project}/{id}"},
		func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "issue"}}}, nil
		})
}

// captureStdout redirects os.Stdout while f runs and returns what was written.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = orig }()
	f()
	os.Stdout = orig
	_ = w.Close()
	return <-done
}

func findEvent(events []wireEvent, method, target string) *wireEvent {
	for i := range events {
		if events[i].Method == method && events[i].Target == target {
			return &events[i]
		}
	}
	return nil
}

// TestInstrumentEndToEnd runs a real go-sdk server and client over in-memory transports,
// once per protocol revision, and checks what reaches the collector.
func TestInstrumentEndToEnd(t *testing.T) {
	for _, version := range []string{"2026-07-28", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			fc := newFakeCollector(t)
			stdout := captureStdout(t, func() { runEndToEnd(t, fc, version) })
			if stdout != "" {
				t.Errorf("wrote to stdout: %q", stdout)
			}
		})
	}
}

func runEndToEnd(t *testing.T, fc *fakeCollector, version string) {
	ctx := context.Background()
	server := newTestServer()
	c, stderr := testClient(t, fc, Options{Debug: Bool(true), CapturePayloads: Bool(true)})
	c.Attach(server)
	addFeatures(server) // registered after Attach, as most servers do

	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "9.9.9"}, nil)
	cs, err := client.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	const traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Meta: mcp.Meta{"traceparent": traceparent},
		Name: "search_issues", Arguments: map[string]any{"query": "login", "apiKey": "s3cr3t"},
	})
	if err != nil || res.IsError {
		t.Fatalf("search_issues: %v %+v", err, res)
	}
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fail", Arguments: map[string]any{}}); err != nil || !res.IsError {
		t.Fatalf("fail: %v %+v", err, res)
	}
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "missing"}); err == nil {
		t.Fatal("calling an unknown tool should fail")
	}
	if _, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "triage"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the catalog", func() bool {
		for _, r := range fc.snapshot() {
			for _, cat := range r.body.Catalogs {
				if len(cat.Tools) == 2 {
					return true
				}
			}
		}
		_ = c.Flush(ctx)
		return false
	})
	if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "issues://sancho/42"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	events := fc.events()

	ok := findEvent(events, "tools/call", "search_issues")
	if ok == nil {
		t.Fatalf("no search_issues event in %+v", events)
	}
	if ok.Status != StatusOK || ok.Client == nil || ok.Client.Name != "test-agent" || ok.Client.Version != "9.9.9" ||
		ok.ProtocolVersion != version || ok.Transport != TransportStdio || ok.SessionKey == "" {
		t.Errorf("search_issues event: %+v client=%+v", ok, ok.Client)
	}
	if ok.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || ok.ParentSpanID != "00f067aa0ba902b7" || len(ok.SpanID) != 16 || ok.SpanID == ok.ParentSpanID {
		t.Errorf("trace context: trace=%s span=%s parent=%s", ok.TraceID, ok.SpanID, ok.ParentSpanID)
	}
	if ok.RequestBytes == 0 || ok.ResponseBytes == 0 || ok.DurationUs == "" {
		t.Errorf("sizes/duration missing: %+v", ok)
	}
	if ok.Payload == nil || !strings.Contains(ok.Payload.ArgumentsJSON, `"query":"login"`) ||
		strings.Contains(ok.Payload.ArgumentsJSON, "s3cr3t") || !strings.Contains(ok.Payload.ResultJSON, "#1 login") {
		t.Errorf("payload: %+v", ok.Payload)
	}

	if e := findEvent(events, "tools/call", "fail"); e == nil || e.Status != StatusToolError || !strings.Contains(e.ErrorMessage, "the tracker is down") {
		t.Errorf("fail event: %+v", e)
	}
	if e := findEvent(events, "tools/call", "missing"); e == nil || e.Status != StatusProtocolError || e.ErrorCode == nil || *e.ErrorCode != -32602 {
		t.Errorf("missing-tool event: %+v", e)
	}
	if e := findEvent(events, "prompts/get", "triage"); e == nil || e.Status != StatusOK {
		t.Errorf("prompt event: %+v", e)
	}
	if e := findEvent(events, "resources/read", "issues://{project}/{id}"); e == nil {
		t.Errorf("resources/read should be keyed by its URI template: %+v", events)
	}
	for _, e := range events {
		if e.Client != nil && e.Client.Name == "sancho-catalog" {
			t.Errorf("recorded the catalog watcher's own request: %+v", e)
		}
		if strings.HasPrefix(e.Method, "notifications/") {
			t.Errorf("recorded a notification: %s", e.Method)
		}
	}

	last := fc.snapshot()[len(fc.snapshot())-1]
	if last.body.Resource.ServerName != "issues" || last.body.Resource.ServerVersion != "1.4.0" {
		t.Errorf("server identity not taken from the server: %+v", last.body.Resource)
	}
	var cat *wireCatalog
	for _, r := range fc.snapshot() {
		for i := range r.body.Catalogs {
			cat = &r.body.Catalogs[i]
		}
	}
	if cat == nil || len(cat.Tools) != 2 || len(cat.Prompts) != 1 || len(cat.Resources) != 1 || !cat.Resources[0].IsTemplate || len(cat.Hash) != 64 {
		t.Fatalf("catalog: %+v", cat)
	}
	if cat.Tools[0].Name != "fail" || !strings.Contains(cat.Tools[1].InputSchemaJSON, `"query"`) {
		t.Errorf("catalog tools: %+v", cat.Tools)
	}

	// Changing the catalog sends a new snapshot.
	server.RemoveTools("fail")
	waitFor(t, "an updated catalog", func() bool {
		_ = c.Flush(ctx)
		reqs := fc.snapshot()
		for _, r := range reqs {
			for _, cat := range r.body.Catalogs {
				if len(cat.Tools) == 1 {
					return true
				}
			}
		}
		return false
	})

	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "sancho: sent") {
		t.Errorf("debug log should go to stderr: %q", stderr.String())
	}
}

func TestInstrumentStreamableHTTP(t *testing.T) {
	fc := newFakeCollector(t)
	ctx := context.Background()
	server := newTestServer()
	addFeatures(server)
	c, _ := testClient(t, fc, Options{DisableCatalog: true})
	c.Attach(server)
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer httpServer.Close()

	for _, version := range []string{"2026-07-28", "2025-11-25"} {
		client := mcp.NewClient(&mcp.Implementation{Name: "http-agent", Version: "1.0.0"}, nil)
		cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, &mcp.ClientSessionOptions{ProtocolVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_issues", Arguments: map[string]any{"query": version}}); err != nil {
			t.Fatal(err)
		}
		_ = cs.Close()
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var calls []wireEvent
	for _, e := range fc.events() {
		if e.Method == "tools/call" {
			calls = append(calls, e)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("got %d tools/call events, want 2", len(calls))
	}
	for _, e := range calls {
		if e.Transport != TransportStreamableHTTP || e.Client == nil || e.Client.Name != "http-agent" {
			t.Errorf("event: %+v client=%+v", e, e.Client)
		}
		if !strings.HasPrefix(e.UserAgent, "Go-http-client/") {
			t.Errorf("user agent = %q, want the HTTP client's", e.UserAgent)
		}
		if e.ProtocolVersion == "2025-11-25" && e.SessionKey == "" {
			t.Error("2025-11-25 session over HTTP should use Mcp-Session-Id as the session key")
		}
	}
}

// TestInstrumentWithoutTokenIsNoop checks that, without a token, Instrument starts no
// goroutines, sends nothing and leaves the server working.
func TestInstrumentWithoutTokenIsNoop(t *testing.T) {
	fc := newFakeCollector(t)
	t.Setenv("SANCHO_TOKEN", "")
	t.Setenv("SANCHO_ENDPOINT", fc.URL)
	ctx := context.Background()

	server := newTestServer()
	addFeatures(server)
	// Goroutines from earlier tests may still be exiting, so wait for the count to settle
	// back: anything Instrument started would stay alive and keep it above before.
	before := runtime.NumGoroutine()
	c := Instrument(server, nil)
	if c.Enabled() {
		t.Fatal("enabled without a token")
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines: %d before, %d after", before, after)
	}
	if stdout := captureStdout(t, func() { Instrument(newTestServer(), nil) }); stdout != "" {
		t.Errorf("wrote to stdout: %q", stdout)
	}

	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_issues", Arguments: map[string]any{"query": "x"}}); err != nil {
		t.Fatal(err)
	}
	_ = c.Flush(ctx)
	_ = c.Shutdown(ctx)
	time.Sleep(50 * time.Millisecond)
	if n := len(fc.snapshot()); n != 0 {
		t.Errorf("sent %d requests without a token", n)
	}
}

// TestCollectorDownDoesNotBlockRequests checks that a hanging collector never delays
// the server's responses.
func TestCollectorDownDoesNotBlockRequests(t *testing.T) {
	fc := newFakeCollector(t)
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	fc.setRespond(func(int, http.ResponseWriter) { <-block })
	ctx := context.Background()
	server := newTestServer()
	addFeatures(server)
	c, _ := testClient(t, fc, Options{FlushAt: 1, DisableCatalog: true})
	c.Attach(server)
	st, ct := mcp.NewInMemoryTransports()
	ss, _ := server.Connect(ctx, st, nil)
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	start := time.Now()
	for range 50 {
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_issues", Arguments: map[string]any{"query": "x"}}); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("50 calls took %s with a hanging collector", d)
	}
	sctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_ = c.Shutdown(sctx)
}
