package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type ctxKey struct{}

func testServer(t *testing.T) *Server {
	t.Helper()
	s, err := NewServer(Options{
		Info: Implementation{Name: "test", Version: "1.0.0", Icons: []Icon{
			{Src: "https://app.example.com/icon-256.png", MimeType: "image/png", Sizes: []string{"256x256"}},
		}},
		Instructions:   "hello",
		AllowedOrigins: []string{"https://app.example.com"},
		Scopes: func(ctx context.Context) []string {
			s, _ := ctx.Value(ctxKey{}).([]string)
			return s
		},
		ResourceMetadataURL: "https://app.example.com/.well-known/oauth-protected-resource/mcp",
		Tools: []Tool{
			{Name: "echo", Scope: "read", Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
				ri, _ := RequestInfoFrom(ctx)
				return map[string]any{"args": args, "client": ri.Client.Name, "version": ri.ProtocolVersion}, nil
			}},
			{Name: "fail", Scope: "read", Handler: func(context.Context, json.RawMessage) (any, error) {
				return nil, Errorf("bad input %d", 7)
			}},
			{Name: "crash", Handler: func(context.Context, json.RawMessage) (any, error) {
				return nil, errors.New("secret internal detail")
			}},
			{Name: "write", Scope: "write", Handler: func(context.Context, json.RawMessage) (any, error) { return map[string]any{}, nil }},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type result struct {
	status int
	header http.Header
	body   map[string]any
}

func do(t *testing.T, s *Server, method string, headers map[string]string, body string, scopes ...string) result {
	t.Helper()
	req := httptest.NewRequest(method, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if scopes != nil {
		req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, scopes))
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return result{rec.Code, rec.Header(), m}
}

func modern(method, name string) map[string]string {
	h := map[string]string{"MCP-Protocol-Version": Version20260728, "Mcp-Method": method}
	if name != "" {
		h["Mcp-Name"] = name
	}
	return h
}

const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"claude-code","version":"2.1"}}`

func errCode(r result) float64 {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(float64)
	return c
}

func resultOf(r result) map[string]any {
	m, _ := r.body["result"].(map[string]any)
	return m
}

func TestLegacyInitializeAndCall(t *testing.T) {
	s := testServer(t)
	r := do(t, s, "POST", nil, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"old","version":"1"}}}`)
	if r.status != 200 || resultOf(r)["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize: %d %v", r.status, r.body)
	}
	if r.header.Get("Mcp-Session-Id") != "" {
		t.Fatal("stateless server must not issue sessions")
	}
	if icon := firstIcon(resultOf(r)["serverInfo"]); icon["src"] != "https://app.example.com/icon-256.png" || icon["mimeType"] != "image/png" {
		t.Fatalf("serverInfo.icons: %v", resultOf(r)["serverInfo"])
	}
	r = do(t, s, "POST", nil, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2099-01-01","capabilities":{},"clientInfo":{"name":"new"}}}`)
	if resultOf(r)["protocolVersion"] != Version20251125 {
		t.Fatalf("unknown version must negotiate to latest legacy: %v", r.body)
	}
	if r := do(t, s, "POST", map[string]string{"MCP-Protocol-Version": "2025-11-25"}, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); r.status != 202 {
		t.Fatalf("notification: %d", r.status)
	}
	r = do(t, s, "POST", map[string]string{"MCP-Protocol-Version": "2025-11-25"}, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}`, "read")
	res := resultOf(r)
	if r.status != 200 || res["isError"] != false || res["resultType"] != nil {
		t.Fatalf("legacy tools/call: %d %v", r.status, r.body)
	}
	sc := res["structuredContent"].(map[string]any)
	if sc["version"] != "2025-11-25" {
		t.Fatalf("structuredContent: %v", sc)
	}
}

func TestModernDiscoverAndList(t *testing.T) {
	s := testServer(t)
	r := do(t, s, "POST", modern("server/discover", ""), `{"jsonrpc":"2.0","id":"d","method":"server/discover","params":{`+meta+`}}`)
	res := resultOf(r)
	if r.status != 200 || res["resultType"] != "complete" || res["cacheScope"] != "public" || res["ttlMs"] == nil {
		t.Fatalf("discover: %d %v", r.status, r.body)
	}
	if v := res["supportedVersions"].([]any); v[0] != Version20260728 {
		t.Fatalf("supportedVersions: %v", v)
	}
	if info, ok := res["_meta"].(map[string]any)[MetaServerInfo]; !ok || firstIcon(info)["src"] == nil {
		t.Fatalf("serverInfo with icons missing: %v", res)
	}
	r = do(t, s, "POST", modern("tools/list", ""), `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+meta+`}}`)
	tools := resultOf(r)["tools"].([]any)
	if len(tools) != 4 || tools[0].(map[string]any)["name"] != "crash" {
		t.Fatalf("tools/list must be sorted: %v", tools)
	}
	if resultOf(r)["ttlMs"] == nil {
		t.Fatal("modern tools/list needs ttlMs")
	}
}

func TestModernHeaderValidation(t *testing.T) {
	s := testServer(t)
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{},` + meta + `}}`
	cases := []struct {
		name    string
		headers map[string]string
		body    string
		status  int
		code    float64
	}{
		{"missing Mcp-Name", modern("tools/call", ""), call, 400, CodeHeaderMismatch},
		{"wrong Mcp-Name", modern("tools/call", "other"), call, 400, CodeHeaderMismatch},
		{"wrong Mcp-Method", modern("tools/list", "echo"), call, 400, CodeHeaderMismatch},
		{"missing version header", map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "echo"}, call, 400, CodeHeaderMismatch},
		{"unsupported meta version", modern("ping", ""), `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2030-01-01"}}}`, 400, CodeUnsupportedVersion},
		{"unsupported legacy header", map[string]string{"MCP-Protocol-Version": "1999-01-01"}, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, 400, CodeUnsupportedVersion},
		{"modern header without meta", modern("ping", ""), `{"jsonrpc":"2.0","id":1,"method":"ping"}`, 400, CodeInvalidParams},
		{"unknown method", modern("resources/list", ""), `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{` + meta + `}}`, 404, CodeMethodNotFound},
		{"batch", nil, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, 400, CodeInvalidRequest},
	}
	for _, c := range cases {
		r := do(t, s, "POST", c.headers, c.body, "read")
		if r.status != c.status || errCode(r) != c.code {
			t.Errorf("%s: got %d %v, want %d %v", c.name, r.status, r.body, c.status, c.code)
		}
	}
	// Base64 sentinel in Mcp-Name is decoded before comparing.
	h := modern("tools/call", "=?base64?ZWNobw==?=")
	if r := do(t, s, "POST", h, call, "read"); r.status != 200 || resultOf(r)["resultType"] != "complete" {
		t.Errorf("base64 Mcp-Name: %d %v", r.status, r.body)
	}
}

func TestToolErrorsAndScopes(t *testing.T) {
	s := testServer(t)
	call := func(name string, scopes ...string) result {
		return do(t, s, "POST", modern("tools/call", name), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`",`+meta+`}}`, scopes...)
	}
	r := call("fail", "read")
	if resultOf(r)["isError"] != true || !strings.Contains(r.body["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "bad input 7") {
		t.Fatalf("tool error: %v", r.body)
	}
	r = call("crash", "read")
	if text := resultOf(r)["content"].([]any)[0].(map[string]any)["text"]; text != "internal error" {
		t.Fatalf("internal errors must not leak: %v", text)
	}
	r = call("write", "read")
	if r.status != 403 || !strings.Contains(r.header.Get("WWW-Authenticate"), `error="insufficient_scope", scope="write"`) ||
		!strings.Contains(r.header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("insufficient scope: %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	if r := call("nope", "read"); errCode(r) != CodeInvalidParams {
		t.Fatalf("unknown tool: %v", r.body)
	}
	r = call("echo", "read")
	if sc := resultOf(r)["structuredContent"].(map[string]any); sc["client"] != "claude-code" || string(mustJSON(sc["args"])) != "{}" {
		t.Fatalf("client info / default args: %v", sc)
	}
}

func TestTransportRules(t *testing.T) {
	s := testServer(t)
	if r := do(t, s, "GET", nil, ""); r.status != 405 || r.header.Get("Allow") != "POST" {
		t.Fatalf("GET: %d", r.status)
	}
	if r := do(t, s, "DELETE", nil, ""); r.status != 405 {
		t.Fatalf("DELETE: %d", r.status)
	}
	if r := do(t, s, "POST", map[string]string{"Origin": "https://evil.example"}, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); r.status != 403 {
		t.Fatalf("bad origin: %d", r.status)
	}
	if r := do(t, s, "POST", map[string]string{"Origin": "https://app.example.com"}, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); r.status != 200 {
		t.Fatalf("allowed origin: %d", r.status)
	}
	if r := do(t, s, "POST", nil, `{not json`); r.status != 400 || errCode(r) != CodeParseError {
		t.Fatalf("parse error: %d %v", r.status, r.body)
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestResourcesAndRichResults(t *testing.T) {
	s, err := NewServer(Options{
		Info:       Implementation{Name: "test", Version: "1.0.0"},
		Extensions: map[string]any{UIExtension: map[string]any{"mimeTypes": []string{UIMimeType}}},
		Resources: []Resource{{URI: "ui://test/app.html", Name: "app", MimeType: UIMimeType, Text: "<p>hi</p>",
			Meta: map[string]any{"ui": map[string]any{"prefersBorder": true}}}},
		Tools: []Tool{{Name: "show", Meta: map[string]any{"ui": map[string]any{"resourceUri": "ui://test/app.html"}},
			Handler: func(context.Context, json.RawMessage) (any, error) {
				return &Result{Text: "3 calls", Structured: map[string]any{"calls": 3}, Meta: map[string]any{"k": "v"}}, nil
			}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := do(t, s, "POST", nil, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c"}}}`)
	caps := resultOf(r)["capabilities"].(map[string]any)
	if caps["resources"] == nil || caps["extensions"].(map[string]any)[UIExtension] == nil {
		t.Fatalf("capabilities: %v", caps)
	}
	r = do(t, s, "POST", modern("tools/list", ""), `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+meta+`}}`)
	tool := resultOf(r)["tools"].([]any)[0].(map[string]any)
	if tool["_meta"].(map[string]any)["ui"].(map[string]any)["resourceUri"] != "ui://test/app.html" {
		t.Fatalf("tool _meta: %v", tool)
	}
	r = do(t, s, "POST", modern("resources/list", ""), `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{`+meta+`}}`)
	if rs := resultOf(r)["resources"].([]any); len(rs) != 1 || rs[0].(map[string]any)["mimeType"] != UIMimeType {
		t.Fatalf("resources/list: %v", r.body)
	}
	h := modern("resources/read", "ui://test/app.html")
	r = do(t, s, "POST", h, `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"ui://test/app.html",`+meta+`}}`)
	c := resultOf(r)["contents"].([]any)[0].(map[string]any)
	if c["text"] != "<p>hi</p>" || c["_meta"] == nil {
		t.Fatalf("resources/read: %v", r.body)
	}
	r = do(t, s, "POST", modern("resources/read", "ui://other"), `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"ui://test/app.html",`+meta+`}}`)
	if errCode(r) != CodeHeaderMismatch {
		t.Fatalf("Mcp-Name mismatch: %v", r.body)
	}
	r = do(t, s, "POST", nil, `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"ui://nope"}}`)
	if errCode(r) != CodeResourceNotFound {
		t.Fatalf("unknown resource: %v", r.body)
	}
	r = do(t, s, "POST", modern("tools/call", "show"), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"show",`+meta+`}}`)
	res := resultOf(r)
	m := res["_meta"].(map[string]any)
	if res["content"].([]any)[0].(map[string]any)["text"] != "3 calls" || res["structuredContent"].(map[string]any)["calls"] != float64(3) ||
		m["k"] != "v" || m[MetaServerInfo] == nil {
		t.Fatalf("rich result: %v", res)
	}
}

func firstIcon(serverInfo any) map[string]any {
	info, _ := serverInfo.(map[string]any)
	icons, _ := info["icons"].([]any)
	if len(icons) == 0 {
		return map[string]any{}
	}
	icon, _ := icons[0].(map[string]any)
	return icon
}
