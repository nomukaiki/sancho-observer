package sancho

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHashIdentityVectors(t *testing.T) {
	cases := []struct{ id, salt, want string }{
		{"user-123", "", "fcdec6df4d44dbc637c7c5b58efface5"},
		{" user-123\n", "pepper", "b2960a128fd2b0ea78f70f2f435c5279"},
		{"acct-9", "pepper", "6106b707a4a05b17b8baff47bc6af9b3"},
		{"   ", "pepper", ""},
	}
	for _, c := range cases {
		if got := HashIdentity(c.id, c.salt); got != c.want {
			t.Errorf("HashIdentity(%q, %q) = %q, want %q", c.id, c.salt, got, c.want)
		}
	}
}

// whoami sets the account and a trait from inside the handler.
func addWhoami(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{Name: "whoami"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
			SetIdentity(ctx, Identity{AccountID: "acct-9", Traits: map[string]string{"role": "admin"}})
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
}

func TestIdentifyAndSetIdentity(t *testing.T) {
	fc := newFakeCollector(t)
	ctx := context.Background()
	var calls atomic.Int32
	c, _ := testClient(t, fc, Options{
		DisableCatalog: true,
		IdentitySalt:   "pepper",
		Identify: func(ctx context.Context, req mcp.Request) Identity {
			calls.Add(1)
			return Identity{UserID: "user-123", AccountID: "resolver-account", Traits: map[string]string{"plan": "pro", "role": "member"}}
		},
	})
	server := newTestServer()
	c.Attach(server)
	addWhoami(server)
	addFeatures(server)
	cs := connectInMemory(t, server)
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "whoami", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_issues", Arguments: map[string]any{"query": "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	evs := fc.events()
	who := findEvent(evs, "tools/call", "whoami")
	if who == nil {
		t.Fatalf("no whoami event in %+v", evs)
	}
	if who.UserID != "b2960a128fd2b0ea78f70f2f435c5279" || who.AccountID != "6106b707a4a05b17b8baff47bc6af9b3" {
		t.Errorf("ids not hashed/overridden: user=%q account=%q", who.UserID, who.AccountID)
	}
	if who.Traits["plan"] != "pro" || who.Traits["role"] != "admin" {
		t.Errorf("traits not merged: %v", who.Traits)
	}
	search := findEvent(evs, "tools/call", "search_issues")
	if search == nil || search.AccountID != HashIdentity("resolver-account", "pepper") || search.Traits["role"] != "member" {
		t.Errorf("setter leaked into another request: %+v", search)
	}
	if calls.Load() == 0 {
		t.Error("Identify never called")
	}
}

func connectInMemory(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// TestIdentifyFromOAuthTokenInfo: an HTTP server behind the SDK's bearer-token middleware
// resolves the user from TokenInfo; raw ids are sent when hashing is turned off.
func TestIdentifyFromOAuthTokenInfo(t *testing.T) {
	fc := newFakeCollector(t)
	ctx := context.Background()
	c, _ := testClient(t, fc, Options{
		DisableCatalog: true,
		HashIdentities: Bool(false),
		Identify: func(ctx context.Context, req mcp.Request) Identity {
			if ti := req.GetExtra().TokenInfo; ti != nil {
				org, _ := ti.Extra["org"].(string)
				return Identity{UserID: ti.UserID, AccountID: org}
			}
			return Identity{}
		},
	})
	server := newTestServer()
	c.Attach(server)
	addFeatures(server)
	verify := func(ctx context.Context, token string, req *http.Request) (*auth.TokenInfo, error) {
		return &auth.TokenInfo{UserID: "u-42", Extra: map[string]any{"org": "acme"}, Expiration: time.Now().Add(time.Hour)}, nil
	}
	handler := auth.RequireBearerToken(verify, nil)(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	hs := httptest.NewServer(handler)
	defer hs.Close()

	tr := &mcp.StreamableClientTransport{Endpoint: hs.URL, HTTPClient: &http.Client{Transport: bearer{"secret-token"}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "http-agent", Version: "1"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_issues", Arguments: map[string]any{"query": "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	e := findEvent(fc.events(), "tools/call", "search_issues")
	if e == nil || e.UserID != "u-42" || e.AccountID != "acme" {
		t.Fatalf("event: %+v", e)
	}
	for _, r := range fc.snapshot() {
		if b, _ := json.Marshal(r.raw); strings.Contains(string(b), "secret-token") {
			t.Fatal("bearer token was sent to the collector")
		}
	}
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestIdentifyPanicIsRecovered(t *testing.T) {
	fc := newFakeCollector(t)
	ctx := context.Background()
	c, stderr := testClient(t, fc, Options{DisableCatalog: true, Debug: Bool(true),
		Identify: func(context.Context, mcp.Request) Identity { panic("boom") }})
	server := newTestServer()
	c.Attach(server)
	addFeatures(server)
	cs := connectInMemory(t, server)
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_issues", Arguments: map[string]any{"query": "x"}}); err != nil {
		t.Fatalf("host broken by a panicking Identify: %v", err)
	}
	_ = c.Flush(ctx)
	e := findEvent(fc.events(), "tools/call", "search_issues")
	if e == nil || e.UserID != "" {
		t.Fatalf("event: %+v", e)
	}
	if !strings.Contains(stderr.String(), "Identify panicked") {
		t.Errorf("panic not logged: %q", stderr.String())
	}
}

func TestRecordIdentityLimits(t *testing.T) {
	fc := newFakeCollector(t)
	t.Setenv("SANCHO_IDENTITY_SALT", "pepper")
	c, _ := testClient(t, fc, Options{})
	traits := map[string]string{" plan ": "pro", "": "x", "empty": " "}
	for i := range 12 {
		traits["k"+strings.Repeat("x", i)] = strings.Repeat("v", 300)
	}
	c.Record(Event{Method: "tools/call", UserID: "user-123", Traits: traits})
	raw, _ := testClient(t, fc, Options{HashIdentities: Bool(false)})
	raw.Record(Event{Method: "ping", UserID: strings.Repeat("é", 100), AccountID: "  acct  "})
	_ = c.Flush(context.Background())
	_ = raw.Flush(context.Background())

	var hashed, plain *wireEvent
	for _, e := range fc.events() {
		e := e
		if e.Method == "tools/call" {
			hashed = &e
		} else {
			plain = &e
		}
	}
	if hashed == nil || hashed.UserID != "b2960a128fd2b0ea78f70f2f435c5279" || hashed.AccountID != "" {
		t.Fatalf("hashed event: %+v", hashed)
	}
	if len(hashed.Traits) != maxTraits || hashed.Traits["plan"] != "pro" {
		t.Errorf("traits: %v", hashed.Traits)
	}
	if _, ok := hashed.Traits["empty"]; ok {
		t.Error("empty trait value kept")
	}
	for k, v := range hashed.Traits {
		if len(k) > maxTraitKey || len(v) > maxTraitValue {
			t.Errorf("trait %q not truncated", k)
		}
	}
	if plain == nil || len(plain.UserID) > maxIdentityLen || !utf8Valid(plain.UserID) || plain.AccountID != "acct" {
		t.Fatalf("raw event: %+v", plain)
	}
}

func TestIdentifyNotCalledWhenDisabled(t *testing.T) {
	t.Setenv("SANCHO_TOKEN", "")
	called := false
	c := NewClient(&Options{Identify: func(context.Context, mcp.Request) Identity { called = true; return Identity{} }})
	server := newTestServer()
	c.Attach(server)
	addWhoami(server)
	cs := connectInMemory(t, server)
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("Identify called without a token")
	}
	SetIdentity(context.Background(), Identity{UserID: "x"}) // outside a request: no-op
}
