package mcp

import (
	"context"
	"strings"
	"testing"
)

func promptServer(t *testing.T) *Server {
	t.Helper()
	s, err := NewServer(Options{
		Info: Implementation{Name: "test", Version: "1.0.0"},
		Scopes: func(ctx context.Context) []string {
			s, _ := ctx.Value(ctxKey{}).([]string)
			return s
		},
		Prompts: []Prompt{{
			Name: "improve", Title: "Improve", Description: "Brief", Scope: "read",
			Arguments: []PromptArgument{{Name: "server_id", Required: true}, {Name: "version"}},
			Handler: func(_ context.Context, args map[string]string) (*PromptResult, error) {
				if args["server_id"] == "bad" {
					return nil, Errorf("unknown server")
				}
				return &PromptResult{Description: "d", Messages: []PromptMessage{{Text: "brief for " + args["server_id"] + " " + args["version"]}}}, nil
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPrompts(t *testing.T) {
	s := promptServer(t)
	r := do(t, s, "POST", modern("prompts/list", ""), `{"jsonrpc":"2.0","id":1,"method":"prompts/list","params":{`+meta+`}}`, "read")
	list, _ := resultOf(r)["prompts"].([]any)
	if r.status != 200 || len(list) != 1 {
		t.Fatalf("list: %d %v", r.status, r.body)
	}
	r = do(t, s, "POST", modern("prompts/get", "improve"), `{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"improve","arguments":{"server_id":"s1","version":"2"},`+meta+`}}`, "read")
	msgs, _ := resultOf(r)["messages"].([]any)
	if r.status != 200 || len(msgs) != 1 {
		t.Fatalf("get: %d %v", r.status, r.body)
	}
	m := msgs[0].(map[string]any)
	c := m["content"].(map[string]any)
	if m["role"] != "user" || !strings.Contains(c["text"].(string), "brief for s1 2") {
		t.Fatalf("message: %v", m)
	}
	// Legacy client, capabilities advertise prompts.
	r = do(t, s, "POST", nil, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"old","version":"1"}}}`)
	caps := resultOf(r)["capabilities"].(map[string]any)
	if caps["prompts"] == nil {
		t.Fatalf("capabilities: %v", caps)
	}
	for name, tc := range map[string]struct {
		h      map[string]string
		body   string
		scopes []string
		code   float64
	}{
		"missing arg":   {modern("prompts/get", "improve"), `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"improve",` + meta + `}}`, []string{"read"}, CodeInvalidParams},
		"unknown":       {modern("prompts/get", "nope"), `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"nope",` + meta + `}}`, []string{"read"}, CodeInvalidParams},
		"handler error": {modern("prompts/get", "improve"), `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"improve","arguments":{"server_id":"bad"},` + meta + `}}`, []string{"read"}, CodeInvalidParams},
		"scope":         {modern("prompts/get", "improve"), `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"improve","arguments":{"server_id":"s1"},` + meta + `}}`, []string{"other"}, CodeInvalidRequest},
		"name mismatch": {modern("prompts/get", "other"), `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"improve","arguments":{"server_id":"s1"},` + meta + `}}`, []string{"read"}, CodeHeaderMismatch},
	} {
		if r := do(t, s, "POST", tc.h, tc.body, tc.scopes...); errCode(r) != tc.code {
			t.Errorf("%s: %d %v", name, r.status, r.body)
		}
	}
	// A server without prompts does not have the methods.
	if r := do(t, testServer(t), "POST", modern("prompts/list", ""), `{"jsonrpc":"2.0","id":1,"method":"prompts/list","params":{`+meta+`}}`, "read"); errCode(r) != CodeMethodNotFound {
		t.Fatalf("no prompts: %v", r.body)
	}
}
