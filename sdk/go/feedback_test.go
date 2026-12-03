package sancho

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const uiExtension = "io.modelcontextprotocol/ui"

func TestCapabilityKeys(t *testing.T) {
	var caps map[string]any
	_ = json.Unmarshal([]byte(`{"sampling":{},"elicitation":{"form":{},"url":{}},"roots":{"listChanged":true},
		"extensions":{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"]}},"experimental":null,"tasks":false}`), &caps)
	want := []string{"elicitation", "elicitation.form", "elicitation.url", "extensions", "extensions." + uiExtension, "roots", "roots.listChanged", "sampling"}
	if got := CapabilityKeys(caps); !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
	many := map[string]any{}
	for i := range 100 {
		many[strings.Repeat("k", i+1)] = map[string]any{}
	}
	if got := CapabilityKeys(many); len(got) != maxCapabilityKeys {
		t.Fatalf("not bounded: %d", len(got))
	}
	// The go-sdk's deprecated Roots struct always marshals; it must not count as declared.
	if got := typedCapabilityKeys(&mcp.ClientCapabilities{}); got == nil || len(got) != 0 {
		t.Fatalf("empty typed capabilities: %q", got)
	}
}

// TestCapabilitiesAndFeedbackEndToEnd: a real go-sdk client with elicitation and the MCP Apps
// extension calls a tool; the event carries the capability keys, the handler sees the event
// id, and feedback on it reaches ExportFeedback with the tool name filled in.
func TestCapabilitiesAndFeedbackEndToEnd(t *testing.T) {
	for _, version := range []string{"2026-07-28", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			ctx := context.Background()
			fc := newFakeCollector(t)
			c, _ := testClient(t, fc, Options{DisableCatalog: true})
			server := newTestServer()
			c.Attach(server)
			mcp.AddTool(server, &mcp.Tool{Name: "search"},
				func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
					return &mcp.CallToolResult{
						Meta:    mcp.Meta{"example.com/eventId": EventID(ctx)},
						Content: []mcp.Content{&mcp.TextContent{Text: "ok"}},
					}, nil, nil
				})
			st, ct := mcp.NewInMemoryTransports()
			ss, err := server.Connect(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ss.Close()
			caps := &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}}}
			caps.AddExtension(uiExtension, nil)
			client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, &mcp.ClientOptions{Capabilities: caps})
			cs, err := client.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: version})
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: map[string]any{}})
			if err != nil {
				t.Fatal(err)
			}
			eventID, _ := res.Meta["example.com/eventId"].(string)
			if len(eventID) != 36 {
				t.Fatalf("EventID(ctx) in the handler: %q", eventID)
			}
			if err := c.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			e := findEvent(fc.events(), "tools/call", "search")
			if e == nil || e.EventID != eventID {
				t.Fatalf("event %+v, want id %s", e, eventID)
			}
			for _, k := range []string{"elicitation", "elicitation.form", "extensions." + uiExtension} {
				if !slices.Contains(e.ClientCapabilities, k) {
					t.Errorf("capabilities %q lack %q", e.ClientCapabilities, k)
				}
			}
			if !e.ClientCapabilitiesKnown || slices.Contains(e.ClientCapabilities, "roots") {
				t.Errorf("capabilities %q known=%v", e.ClientCapabilities, e.ClientCapabilitiesKnown)
			}

			id := c.Feedback(Feedback{EventID: eventID, Rating: RatingNegative, Reason: " wrong ", Attributes: map[string]string{"source": "app"}})
			if len(id) != 36 {
				t.Fatalf("feedback id %q", id)
			}
			if err := c.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			var got *wireFeedback
			for _, r := range fc.snapshot() {
				if r.path == "/sancho.collector.v1.CollectorService/ExportFeedback" && len(r.body.Feedback) == 1 {
					got = &r.body.Feedback[0]
					if r.header.Get("Authorization") != "Bearer test-token" || r.body.Resource.SDKName != "sancho-go" || len(r.body.Events) != 0 {
						t.Errorf("feedback request: %+v", r)
					}
				}
			}
			if got == nil || got.FeedbackID != id || got.EventID != eventID || got.Target != "search" || got.SessionKey != e.SessionKey ||
				got.Rating != "FEEDBACK_RATING_NEGATIVE" || got.Reason != "wrong" || got.Attributes["source"] != "app" || got.TimeUnixNano == "" {
				t.Fatalf("feedback: %+v", got)
			}
		})
	}
}

func TestFeedbackByRequestID(t *testing.T) {
	fc := newFakeCollector(t)
	c, _ := testClient(t, fc, Options{})
	c.Record(Event{EventID: "00000000-0000-4000-8000-000000000001", Method: "tools/call", Target: "a", RequestID: "1", SessionKey: "s1"})
	c.Record(Event{EventID: "00000000-0000-4000-8000-000000000002", Method: "tools/call", Target: "b", RequestID: "1", SessionKey: "s2"})
	c.Record(Event{EventID: "00000000-0000-4000-8000-000000000003", Method: "tools/call", Target: "c", RequestID: "7", SessionKey: "s1"})
	c.Feedback(Feedback{RequestID: "7", Rating: RatingPositive})                    // unique
	c.Feedback(Feedback{RequestID: "1", Rating: RatingPositive})                    // ambiguous
	c.Feedback(Feedback{RequestID: "1", SessionKey: "s2", Rating: RatingPositive}) // disambiguated
	if c.Feedback(Feedback{Rating: "meh"}) != "" {
		t.Fatal("invalid rating accepted")
	}
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	var fb []wireFeedback
	for _, r := range fc.snapshot() {
		fb = append(fb, r.body.Feedback...)
	}
	if len(fb) != 3 {
		t.Fatalf("feedback: %+v", fb)
	}
	if fb[0].EventID != "00000000-0000-4000-8000-000000000003" || fb[0].Target != "c" {
		t.Errorf("unique: %+v", fb[0])
	}
	if fb[1].EventID != "" || fb[1].JSONRPCRequestID != "1" || fb[1].Target != "" {
		t.Errorf("ambiguous must stay unlinked: %+v", fb[1])
	}
	if fb[2].EventID != "00000000-0000-4000-8000-000000000002" || fb[2].Target != "b" {
		t.Errorf("session key: %+v", fb[2])
	}

	var r recentEvents
	for range maxRecentEvents + 5 {
		r.add(newUUID(), recentEvent{requestID: "x"})
	}
	if len(r.byID) != maxRecentEvents || len(r.byRequest["x"]) != maxRecentEvents {
		t.Fatalf("recent events not bounded: %d %d", len(r.byID), len(r.byRequest["x"]))
	}
}

func TestFeedbackWithoutCollectorSupport(t *testing.T) {
	fc := newFakeCollector(t)
	c, stderr := testClient(t, fc, Options{Debug: Bool(true)})
	fc.setRespond(func(n int, w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = io.WriteString(w, `{"code":"unimplemented","message":"no such procedure"}`)
	})
	c.Feedback(Feedback{Target: "search", Rating: RatingPositive})
	_ = c.Flush(context.Background())
	fc.setRespond(nil)
	c.Record(Event{Method: "ping"})
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := fc.snapshot()
	if len(reqs) != 2 || !strings.HasSuffix(reqs[0].path, "/ExportFeedback") || len(reqs[1].body.Events) != 1 || !c.Enabled() {
		t.Fatalf("requests: %+v", reqs)
	}
	if !strings.Contains(stderr.String(), "dropping batch of 1 feedback items") {
		t.Errorf("stderr: %s", stderr.String())
	}

	var disabled *Client
	if disabled.Feedback(Feedback{Rating: RatingPositive}) != "" || NewClient(&Options{Token: ""}).Feedback(Feedback{Rating: RatingPositive}) != "" {
		t.Fatal("disabled clients must return an empty id")
	}
	if EventID(context.Background()) != "" || EventID(nil) != "" { //nolint:staticcheck // nil ctx is tolerated
		t.Fatal("EventID outside a handler")
	}
}
