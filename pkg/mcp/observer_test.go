package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu      sync.Mutex
	info    Implementation
	tools   []ToolInfo
	started int
	obs     []Observation
	panic   bool
}

func (r *recorder) Started(info Implementation, tools []ToolInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.info, r.tools = info, tools
	r.started++
}

func (r *recorder) Observe(_ context.Context, o Observation) {
	r.mu.Lock()
	r.obs = append(r.obs, o)
	p := r.panic
	r.mu.Unlock()
	if p {
		panic("observer bug")
	}
}

func (r *recorder) last(t *testing.T) Observation {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.obs) == 0 {
		t.Fatal("no observation")
	}
	return r.obs[len(r.obs)-1]
}

func observedServer(t *testing.T, rec *recorder) *Server {
	t.Helper()
	s, err := NewServer(Options{
		Info:        Implementation{Name: "test", Version: "1.0.0"},
		Resources:   []Resource{{URI: "ui://test/view.html", Name: "view", MimeType: "text/html", Text: "<p>hi</p>"}},
		Observer:    rec,
		ToolTimeout: 50 * time.Millisecond,
		Scopes: func(ctx context.Context) []string {
			s, _ := ctx.Value(ctxKey{}).([]string)
			return s
		},
		Tools: []Tool{
			{Name: "echo", Handler: func(_ context.Context, args json.RawMessage) (any, error) { return args, nil }},
			{Name: "fail", Handler: func(context.Context, json.RawMessage) (any, error) { return nil, Errorf("bad input") }},
			{Name: "slow", Handler: func(ctx context.Context, _ json.RawMessage) (any, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}},
			{Name: "write", Scope: "write", Handler: func(context.Context, json.RawMessage) (any, error) { return nil, nil }},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestObserverStarted(t *testing.T) {
	rec := &recorder{}
	observedServer(t, rec)
	if rec.started != 1 || rec.info.Name != "test" || len(rec.tools) != 4 || rec.tools[0].Name != "echo" || rec.tools[3].Name != "write" {
		t.Fatalf("Started: %d %+v %+v", rec.started, rec.info, rec.tools)
	}
	if rec.tools[0].InputSchema == nil {
		t.Fatal("default input schema missing")
	}
}

func TestObserverRequests(t *testing.T) {
	rec := &recorder{}
	s := observedServer(t, rec)
	callBody := func(name string) string {
		return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + name + `","arguments":{"q":1},` +
			`"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"claude-code","version":"2.1"},` +
			`"traceparent":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}}}`
	}

	r := do(t, s, "POST", modern("tools/call", "echo"), callBody("echo"))
	o := rec.last(t)
	if r.status != 200 || o.Method != "tools/call" || o.Tool != "echo" || o.RequestID != "7" || o.ProtocolVersion != Version20260728 ||
		o.Client.Name != "claude-code" || o.Client.Version != "2.1" || o.ErrorCode != 0 || o.ToolError || o.HTTPStatus != 200 ||
		o.RequestBytes != len(callBody("echo")) || o.ResponseBytes == 0 || o.Duration <= 0 || o.Start.IsZero() ||
		o.Traceparent != "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01" {
		t.Fatalf("ok call: %+v", o)
	}

	do(t, s, "POST", modern("tools/call", "fail"), callBody("fail"))
	if o := rec.last(t); !o.ToolError || o.ErrorMessage != "bad input" || o.ErrorCode != 0 {
		t.Fatalf("tool error: %+v", o)
	}

	do(t, s, "POST", modern("tools/call", "slow"), callBody("slow"))
	if o := rec.last(t); !o.ToolError || !o.TimedOut || o.Cancelled {
		t.Fatalf("timeout: %+v", o)
	}

	do(t, s, "POST", modern("tools/call", "write"), callBody("write"))
	if o := rec.last(t); o.Tool != "write" || o.ErrorCode != CodeInvalidRequest || o.HTTPStatus != http.StatusForbidden {
		t.Fatalf("insufficient scope: %+v", o)
	}

	// Header mismatch: rejected in negotiation, still observed with the tool name.
	do(t, s, "POST", modern("tools/call", "other"), callBody("echo"))
	if o := rec.last(t); o.Tool != "echo" || o.ErrorCode != CodeHeaderMismatch || o.HTTPStatus != 400 {
		t.Fatalf("header mismatch: %+v", o)
	}

	do(t, s, "POST", nil, `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"cursor","version":"1"}}}`)
	if o := rec.last(t); o.Method != "initialize" || o.RequestID != `"a"` || o.ProtocolVersion != Version20250618 || o.Client.Name != "cursor" {
		t.Fatalf("initialize: %+v", o)
	}

	do(t, s, "POST", map[string]string{"MCP-Protocol-Version": Version20250618}, `{"jsonrpc":"2.0","id":2,"method":"prompts/list"}`)
	if o := rec.last(t); o.ErrorCode != CodeMethodNotFound || o.ProtocolVersion != Version20250618 {
		t.Fatalf("unknown method: %+v", o)
	}

	do(t, s, "POST", map[string]string{"MCP-Protocol-Version": Version20250618}, `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"ui://test/view.html"}}`)
	if o := rec.last(t); o.Method != "resources/read" || o.Resource != "ui://test/view.html" || o.Tool != "" || o.ErrorCode != 0 {
		t.Fatalf("resources/read: %+v", o)
	}

	// Not observed: notifications and bodies that are not JSON-RPC requests.
	n := len(rec.obs)
	do(t, s, "POST", nil, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	do(t, s, "POST", nil, `not json`)
	do(t, s, "POST", nil, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if len(rec.obs) != n {
		t.Fatalf("observed %d unexpected requests", len(rec.obs)-n)
	}
}

func TestObserverPanicDoesNotBreakServer(t *testing.T) {
	rec := &recorder{panic: true}
	s := observedServer(t, rec)
	r := do(t, s, "POST", map[string]string{"MCP-Protocol-Version": Version20250618}, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if r.status != 200 || r.body["result"] == nil || len(rec.obs) != 1 {
		t.Fatalf("ping with a panicking observer: %d %v", r.status, r.body)
	}
}
