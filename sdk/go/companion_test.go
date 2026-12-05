package sancho

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCallRef(t *testing.T) {
	id := "3f2a9c1e-0b7d-4e6f-8a1b-2c3d4e5f6a7b"
	if got := callRef(id); got != "fb-3f2a9c1e0b7d4e6f8a1b2c3d4e5f6a7b" {
		t.Errorf("callRef = %q", got)
	}
	if got := eventIDFromRef(callRef(id)); got != id {
		t.Errorf("eventIDFromRef = %q", got)
	}
	if got := eventIDFromRef("fb-xyz"); got != "" {
		t.Errorf("bad ref decoded to %q", got)
	}
}

func TestToolHashMatchesOtherSDKs(t *testing.T) {
	// The TypeScript SDK hashes JSON.stringify([name, title, description, input, output]).
	got := toolHash(CatalogTool{Name: "search", Description: "Find <things> & more", InputSchemaJSON: `{"type":"object"}`})
	if want := "1d8fcc2b61482443109b5bf7eec0b608"; got != want {
		t.Errorf("toolHash = %q, want %q", got, want)
	}
	if toolHash(CatalogTool{Name: "search"}) == toolHash(CatalogTool{Name: "search", Description: "x"}) {
		t.Error("the description must change the hash")
	}
}

// companionFixture is a server with two tools, instrumented by a client whose collector
// serves the given agent companion settings.
type companionFixture struct {
	fc     *fakeCollector
	c      *Client
	cs     *mcp.ClientSession
	server *mcp.Server
}

func setConfig(fc *fakeCollector, revision string, cfg string) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.configRespond = func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"revision":"`+revision+`","pollAfterMs":300000,"config":`+cfg+`}`)
	}
}

func newCompanionFixture(t *testing.T, version string, cfg string, o Options) *companionFixture {
	t.Helper()
	ctx := context.Background()
	fc := newFakeCollector(t)
	setConfig(fc, "4", cfg)
	c, _ := testClient(t, fc, o)
	if !o.DisableRemoteConfig {
		waitFor(t, "the settings", func() bool { return c.state().revision == 4 })
	}
	c.surveys.random = func() float64 { return 0 }
	server := newTestServer()
	c.Attach(server)
	addFeatures(server)
	mcp.AddTool(server, &mcp.Tool{Name: "checkout"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ordered"}}}, nil, nil
		})
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "9.9.9"}, nil)
	cs, err := client.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &companionFixture{fc: fc, c: c, cs: cs, server: server}
}

func (f *companionFixture) call(t *testing.T, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := f.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func (f *companionFixture) feedback(t *testing.T) []wireFeedback {
	t.Helper()
	if err := f.c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	var out []wireFeedback
	for _, r := range f.fc.snapshot() {
		out = append(out, r.body.Feedback...)
	}
	return out
}

func texts(res *mcp.CallToolResult) []string {
	var out []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			out = append(out, tc.Text)
		}
	}
	return out
}

func listsTool(t *testing.T, cs *mcp.ClientSession, name string) *mcp.Tool {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name == name {
			return tool
		}
	}
	return nil
}

func TestFeedbackTool(t *testing.T) {
	for _, version := range []string{"2026-07-28", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			f := newCompanionFixture(t, version, `{"surveys":{"feedbackTool":true,"questions":[{"key":"found_it","text":"Found it?","type":"ANSWER_TYPE_YES_NO"}]}}`, Options{})
			tool := listsTool(t, f.cs, DefaultFeedbackToolName)
			if tool == nil {
				t.Fatal("tools/list does not offer the feedback tool")
			}
			schema, _ := json.Marshal(tool.InputSchema)
			for _, want := range []string{`"required":["tool"]`, `"found_it"`, `"used_instead"`} {
				if !strings.Contains(string(schema), want) {
					t.Errorf("schema lacks %s: %s", want, schema)
				}
			}
			// Wait for the catalog so the answer carries its hashes.
			waitFor(t, "the catalog", func() bool { h, _ := f.c.hashes("*"); return h != "" })

			bad := f.call(t, DefaultFeedbackToolName, map[string]any{"tool": "search_issues"})
			if !bad.IsError || !strings.Contains(strings.Join(texts(bad), ""), `"outcome"`) {
				t.Errorf("missing outcome: %+v", texts(bad))
			}
			res := f.call(t, DefaultFeedbackToolName, map[string]any{
				"tool": "search_issues", "outcome": "partly_useful", "data_fit": "too_much",
				"used_instead": []string{"grep"}, "found_it": "yes", "comment": "  ok  ",
			})
			if res.IsError || texts(res)[0] != thanksText {
				t.Fatalf("answer: %+v", texts(res))
			}
			fbs := f.feedback(t)
			if len(fbs) != 1 {
				t.Fatalf("feedback = %+v", fbs)
			}
			fb := fbs[0]
			if fb.Source != "FEEDBACK_SOURCE_AGENT_TOOL" || fb.Outcome != "FEEDBACK_OUTCOME_PARTLY_USEFUL" || fb.Target != "search_issues" ||
				fb.Rating != "FEEDBACK_RATING_UNSPECIFIED" || fb.Client == nil || fb.Client.Name != "test-agent" ||
				fb.CatalogHash == "" || len(fb.ToolHash) != 32 || fb.SessionKey == "" {
				t.Errorf("feedback: %+v", fb)
			}
			got := map[string]string{}
			for _, a := range fb.Answers {
				got[a.Key] = a.Choice + a.Text + strings.Join(a.Tools, ",")
			}
			want := map[string]string{"data_fit": "too_much", "used_instead": "grep", "found_it": "yes", "comment": "ok"}
			for k, v := range want {
				if got[k] != v {
					t.Errorf("answer %s = %q, want %q (all: %v)", k, got[k], v, got)
				}
			}
			// The feedback tool's own calls are not recorded as events.
			if e := findEvent(f.fc.events(), "tools/call", DefaultFeedbackToolName); e != nil {
				t.Errorf("feedback tool call recorded: %+v", e)
			}
			var attrs map[string]string
			for _, r := range f.fc.snapshot() {
				attrs = r.body.Resource.Attributes
			}
			if attrs[attrRevision] != "4" {
				t.Errorf("resource attributes = %v", attrs)
			}
		})
	}
}

func TestFollowUpAndDebrief(t *testing.T) {
	f := newCompanionFixture(t, "2026-07-28", `{"surveys":{"minCallsBetweenAsks":1,"campaigns":[
		{"id":"c1","enabled":true,"followUp":true,"debrief":true,"tools":["search_issues"],"finishingTools":["checkout"],"sampleRate":0.2}]}}`, Options{})
	if listsTool(t, f.cs, DefaultFeedbackToolName) == nil {
		t.Fatal("an active campaign must offer the feedback tool")
	}
	res := f.call(t, "search_issues", map[string]any{"query": "x"})
	tx := texts(res)
	if len(tx) != 2 || !strings.Contains(tx[1], "call report_tool_feedback with call_ref \"fb-") {
		t.Fatalf("no follow-up ask: %q", tx)
	}
	ref := tx[1][strings.Index(tx[1], "fb-") : strings.Index(tx[1], "fb-")+35]
	done := f.call(t, "checkout", nil)
	dt := texts(done)
	if len(dt) != 2 || !strings.Contains(dt[1], `with tool "*"`) {
		t.Fatalf("no debrief: %q", dt)
	}
	debriefRef := dt[1][strings.Index(dt[1], "fb-") : strings.Index(dt[1], "fb-")+35]

	f.call(t, DefaultFeedbackToolName, map[string]any{"tool": "search_issues", "call_ref": ref, "outcome": "useful"})
	f.call(t, DefaultFeedbackToolName, map[string]any{"tool": "*", "call_ref": debriefRef, "task_complete": "partly"})
	fbs := f.feedback(t)
	if len(fbs) != 2 {
		t.Fatalf("feedback = %+v", fbs)
	}
	if fbs[0].Source != "FEEDBACK_SOURCE_AGENT_FOLLOW_UP" || fbs[0].CampaignID != "c1" || fbs[0].EventID != eventIDFromRef(ref) {
		t.Errorf("follow-up answer: %+v", fbs[0])
	}
	if fbs[1].Source != "FEEDBACK_SOURCE_AGENT_DEBRIEF" || fbs[1].Outcome != "" || fbs[1].ToolHash != "" {
		t.Errorf("debrief answer: %+v", fbs[1])
	}
	e := findEvent(f.fc.events(), "tools/call", "search_issues")
	if e == nil || e.Attributes[attrSurvey] != "c1" || e.EventID != eventIDFromRef(ref) {
		t.Errorf("asked call's event: %+v", e)
	}
}

func TestSurveysOffInCode(t *testing.T) {
	f := newCompanionFixture(t, "2026-07-28", `{"surveys":{"feedbackTool":true}}`, Options{DisableSurveys: true})
	if listsTool(t, f.cs, DefaultFeedbackToolName) != nil {
		t.Error("DisableSurveys must hide the feedback tool")
	}
	if _, err := f.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: DefaultFeedbackToolName, Arguments: map[string]any{"tool": "*"}}); err == nil {
		t.Error("the feedback tool must not answer when surveys are off")
	}
	f.call(t, "search_issues", map[string]any{"query": "x"})
	_ = f.c.Flush(context.Background())
	var attrs map[string]string
	for _, r := range f.fc.snapshot() {
		attrs = r.body.Resource.Attributes
	}
	if attrs[attrCeiling] != "surveys" {
		t.Errorf("ceiling attribute = %v", attrs)
	}
}

func TestCollectionSwitches(t *testing.T) {
	f := newCompanionFixture(t, "2026-07-28", `{"collection":{"capturePayloads":"PAYLOAD_CAPTURE_ARGUMENTS","methods":"METHOD_SCOPE_CALLS_ONLY","identities":false,"clientCapabilities":false}}`,
		Options{CapturePayloadsRemote: true, Identify: func(context.Context, mcp.Request) Identity { return Identity{UserID: "u1"} }})
	f.call(t, "search_issues", map[string]any{"query": "x"})
	if _, err := f.cs.ListTools(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	_ = f.c.Flush(context.Background())
	events := f.fc.events()
	if e := findEvent(events, "tools/list", ""); e != nil {
		t.Errorf("calls only: tools/list recorded")
	}
	e := findEvent(events, "tools/call", "search_issues")
	if e == nil || e.Payload == nil || !strings.Contains(e.Payload.ArgumentsJSON, "query") || e.Payload.ResultJSON != "" {
		t.Fatalf("arguments only: %+v", e)
	}
	if e.UserID != "" || e.ClientCapabilitiesKnown {
		t.Errorf("identities and capabilities must be off: %+v", e)
	}
}

func TestCodeCeilingWins(t *testing.T) {
	f := newCompanionFixture(t, "2026-07-28", `{"collection":{"capturePayloads":"PAYLOAD_CAPTURE_ARGUMENTS_AND_RESULTS"}}`, Options{CapturePayloads: Bool(false)})
	f.call(t, "search_issues", map[string]any{"query": "x"})
	_ = f.c.Flush(context.Background())
	e := findEvent(f.fc.events(), "tools/call", "search_issues")
	if e == nil || e.Payload != nil {
		t.Fatalf("payload captured against the code's choice: %+v", e)
	}
	var attrs map[string]string
	for _, r := range f.fc.snapshot() {
		attrs = r.body.Resource.Attributes
	}
	if attrs[attrCeiling] != "capture_payloads" {
		t.Errorf("ceiling attribute = %v", attrs)
	}
}

func TestRemoteConfigOff(t *testing.T) {
	f := newCompanionFixture(t, "2026-07-28", `{"surveys":{"feedbackTool":true}}`, Options{DisableRemoteConfig: true})
	if listsTool(t, f.cs, DefaultFeedbackToolName) != nil {
		t.Error("settings were applied with DisableRemoteConfig")
	}
	f.fc.mu.Lock()
	n := len(f.fc.configRequests)
	f.fc.mu.Unlock()
	if n != 0 {
		t.Errorf("fetched settings %d times", n)
	}
}
