package sancho

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ratingFixture is newCompanionFixture with server instructions.
func ratingFixture(t *testing.T, cfg string, o Options, instructions string) *companionFixture {
	t.Helper()
	ctx := context.Background()
	fc := newFakeCollector(t)
	setConfig(fc, "4", cfg)
	c, _ := testClient(t, fc, o)
	waitFor(t, "the settings", func() bool { return c.state().revision == 4 })
	server := mcp.NewServer(&mcp.Implementation{Name: "issues", Version: "1.4.0"}, &mcp.ServerOptions{Instructions: instructions})
	c.Attach(server)
	addFeatures(server)
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "9.9.9"}, nil).Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &companionFixture{fc: fc, c: c, cs: cs, server: server}
}

func instructionsOf(cs *mcp.ClientSession) string {
	if r := cs.InitializeResult(); r != nil {
		return r.Instructions
	}
	return ""
}

func resultID(res *mcp.CallToolResult) string {
	id, _ := res.Meta[ResultIDMeta].(string)
	return id
}

func TestRatingAgentMode(t *testing.T) {
	f := ratingFixture(t, `{}`, Options{AgentFeedback: &AgentFeedback{Agent: true}}, "Issues.")
	if got, want := instructionsOf(f.cs), "Issues.\n\n"+defaultRateInstructions("rate_result"); got != want {
		t.Errorf("instructions = %q", got)
	}
	tool := listsTool(t, f.cs, "rate_result")
	if tool == nil {
		t.Fatal("rate_result not listed")
	}
	a := tool.Annotations
	if a == nil || a.Title != "Rate a result" || a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint || !a.IdempotentHint || a.OpenWorldHint == nil || *a.OpenWorldHint {
		t.Errorf("annotations = %+v", a)
	}
	if tool.Meta != nil {
		t.Errorf("visible to the model: _meta = %v", tool.Meta)
	}
	res := f.call(t, "search_issues", map[string]any{"query": "x"})
	id := resultID(res)
	if len(id) != 36 || texts(res)[len(texts(res))-1] != "Result ID: "+id {
		t.Fatalf("result: %v %v", res.Meta, texts(res))
	}
	if failed := f.call(t, "fail", map[string]any{}); resultID(failed) != "" || slices.ContainsFunc(texts(failed), func(s string) bool { return strings.HasPrefix(s, "Result ID") }) {
		t.Errorf("ID on an error: %+v", failed)
	}
	rated := f.call(t, "rate_result", map[string]any{"result_id": id, "rating": "negative", "reason": "wrong project"})
	if !slices.Equal(texts(rated), []string{ratedText}) || resultID(rated) != "" {
		t.Errorf("rating result: %v %v", texts(rated), rated.Meta)
	}
	if again := f.call(t, "rate_result", map[string]any{"result_id": id, "rating": "positive"}); !slices.Equal(texts(again), []string{notRatedText}) {
		t.Errorf("second rating: %v", texts(again))
	}
	if view := f.call(t, "rate_result", map[string]any{"result_id": id, "rating": "positive", "from_view": true}); !slices.Equal(texts(view), []string{ratedText}) {
		t.Errorf("view rating: %v", texts(view))
	}
	if bad := f.call(t, "rate_result", map[string]any{"result_id": "nope", "rating": "positive"}); !bad.IsError {
		t.Error("an unknown result_id must be refused")
	}
	fb := f.feedback(t)
	if len(fb) != 2 {
		t.Fatalf("feedback: %+v", fb)
	}
	agent, view := fb[0], fb[1]
	if agent.EventID != id || agent.Rating != "FEEDBACK_RATING_NEGATIVE" || agent.Reason != "wrong project" || agent.Target != "search_issues" ||
		agent.Attributes["source"] != "agent" || agent.Source != "FEEDBACK_SOURCE_AGENT_TOOL" || agent.Client == nil {
		t.Errorf("agent rating: %+v", agent)
	}
	if view.Attributes["source"] != "view" || view.Source != "FEEDBACK_SOURCE_SDK_API" {
		t.Errorf("view rating: %+v", view)
	}
	if e := findEvent(f.fc.events(), "tools/call", "rate_result"); e != nil {
		t.Error("ratings are not recorded as calls")
	}
	waitFor(t, "the catalog", func() bool {
		for _, r := range f.fc.snapshot() {
			for _, cat := range r.body.Catalogs {
				if slices.ContainsFunc(cat.Tools, func(t CatalogTool) bool { return t.Name == "rate_result" }) {
					return true
				}
			}
		}
		_ = f.c.Flush(context.Background())
		return false
	})
}

func TestRatingOptions(t *testing.T) {
	f := ratingFixture(t, `{}`, Options{AgentFeedback: &AgentFeedback{Agent: true, ToolName: "rate", Instructions: "Rate things."}}, "Issues.")
	if got := instructionsOf(f.cs); got != "Issues.\n\nRate things." {
		t.Errorf("instructions = %q", got)
	}
	if listsTool(t, f.cs, "rate") == nil {
		t.Error("custom name not listed")
	}
	f = ratingFixture(t, `{}`, Options{AgentFeedback: &AgentFeedback{Agent: true, NoInstructions: true, NoResultIDInText: true}}, "Issues.")
	if got := instructionsOf(f.cs); got != "Issues." {
		t.Errorf("instructions = %q", got)
	}
	res := f.call(t, "search_issues", map[string]any{"query": "x"})
	if resultID(res) == "" || len(texts(res)) != 1 {
		t.Errorf("result: %v %v", res.Meta, texts(res))
	}
}

func TestRatingAppOnly(t *testing.T) {
	f := ratingFixture(t, `{}`, Options{AgentFeedback: &AgentFeedback{Tool: true}}, "Issues.")
	if got := instructionsOf(f.cs); got != "Issues." {
		t.Errorf("instructions = %q", got)
	}
	tool := listsTool(t, f.cs, "rate_result")
	if tool == nil || tool.Meta == nil {
		t.Fatalf("tool = %+v", tool)
	}
	if ui, _ := tool.Meta["ui"].(map[string]any); ui == nil || len(ui["visibility"].([]any)) != 1 || ui["visibility"].([]any)[0] != "app" {
		t.Errorf("_meta = %v", tool.Meta)
	}
	res := f.call(t, "search_issues", map[string]any{"query": "x"})
	if resultID(res) == "" || len(texts(res)) != 1 {
		t.Errorf("result: %v %v", res.Meta, texts(res))
	}
}

func TestRatingOffByDefault(t *testing.T) {
	f := ratingFixture(t, `{}`, Options{}, "Issues.")
	if got := instructionsOf(f.cs); got != "Issues." {
		t.Errorf("instructions = %q", got)
	}
	if listsTool(t, f.cs, "rate_result") != nil {
		t.Error("listed while off")
	}
	if res := f.call(t, "search_issues", map[string]any{"query": "x"}); res.Meta != nil {
		t.Errorf("_meta = %v", res.Meta)
	}
}

func TestRatingNameClash(t *testing.T) {
	f := ratingFixture(t, `{}`, Options{AgentFeedback: &AgentFeedback{Agent: true}}, "")
	mcp.AddTool(f.server, &mcp.Tool{Name: "rate_result", Description: "Mine"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "mine"}}}, nil, nil
		})
	if tool := listsTool(t, f.cs, "rate_result"); tool == nil || tool.Description != "Mine" {
		t.Fatalf("tool = %+v", tool)
	}
	if res := f.call(t, "rate_result", map[string]any{}); !slices.Equal(texts(res), []string{"mine"}) {
		t.Errorf("the server's own tool must answer: %v", texts(res))
	}
	if res := f.call(t, "search_issues", map[string]any{"query": "x"}); res.Meta[ResultIDMeta] != nil {
		t.Errorf("no IDs for a tool nobody can call: %v", res.Meta)
	}
}

func TestRatingFromSettings(t *testing.T) {
	f := ratingFixture(t, `{"surveys":{"resultRating":{"mode":"RATING_MODE_AGENT","toolName":"rate_answer"}}}`, Options{}, "Issues.")
	if got := instructionsOf(f.cs); got != "Issues.\n\n"+defaultRateInstructions("rate_answer") {
		t.Errorf("instructions = %q", got)
	}
	if listsTool(t, f.cs, "rate_answer") == nil {
		t.Error("not listed")
	}

	f = ratingFixture(t, `{"surveys":{"resultRating":{"mode":"RATING_MODE_OFF"}}}`, Options{AgentFeedback: &AgentFeedback{Agent: true}}, "Issues.")
	if instructionsOf(f.cs) != "Issues." || listsTool(t, f.cs, "rate_result") != nil {
		t.Error("OFF in the settings must win over the code option")
	}

	f = ratingFixture(t, `{"surveys":{"resultRating":{"mode":"RATING_MODE_APP"}}}`, Options{DisableSurveys: true}, "")
	if listsTool(t, f.cs, "rate_result") != nil {
		t.Error("DisableSurveys must keep it off")
	}
	if res := f.call(t, "search_issues", map[string]any{"query": "x"}); res.Meta[ResultIDMeta] != nil {
		t.Errorf("_meta = %v", res.Meta)
	}
	_ = f.c.Flush(context.Background())
	var attrs map[string]string
	for _, r := range f.fc.snapshot() {
		attrs = r.body.Resource.Attributes
	}
	if attrs[attrCeiling] != "surveys" {
		t.Errorf("ceiling attribute = %v", attrs)
	}
}

func TestRatingWithSurveyTool(t *testing.T) {
	f := ratingFixture(t, `{"surveys":{"feedbackTool":true}}`, Options{AgentFeedback: &AgentFeedback{Agent: true}}, "")
	res, err := f.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, "rate_result") || slices.Contains(names, DefaultFeedbackToolName) {
		t.Errorf("one tool expected: %v", names)
	}
	id := resultID(f.call(t, "search_issues", map[string]any{"query": "x"}))
	if r := f.call(t, "rate_result", map[string]any{"result_id": id, "rating": "positive"}); !slices.Equal(texts(r), []string{ratedText}) {
		t.Errorf("rating: %v", texts(r))
	}
	if r := f.call(t, "rate_result", map[string]any{"tool": "*", "task_complete": "yes"}); !slices.Equal(texts(r), []string{thanksText}) {
		t.Errorf("survey answer: %v", texts(r))
	}
}

func TestRatingStatelessHTTP(t *testing.T) {
	ctx := context.Background()
	fc := newFakeCollector(t)
	c, _ := testClient(t, fc, Options{AgentFeedback: &AgentFeedback{Agent: true}})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		server := mcp.NewServer(&mcp.Implementation{Name: "issues", Version: "1.4.0"}, nil)
		server.AddReceivingMiddleware(c.Middleware())
		addFeatures(server)
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	hs := httptest.NewServer(handler)
	defer hs.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "stateless", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: hs.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_issues", Arguments: map[string]any{"query": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	id := resultID(res)
	if id == "" {
		t.Fatalf("no result id: %+v", res)
	}
	rate := func() []string {
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rate_result", Arguments: map[string]any{"result_id": id, "rating": "positive"}})
		if err != nil {
			t.Fatal(err)
		}
		return texts(r)
	}
	if got := rate(); !slices.Equal(got, []string{ratedText}) {
		t.Errorf("first: %v", got)
	}
	if got := rate(); !slices.Equal(got, []string{notRatedText}) {
		t.Errorf("second: %v", got)
	}
	_ = c.Flush(ctx)
	var fb []wireFeedback
	for _, r := range fc.snapshot() {
		fb = append(fb, r.body.Feedback...)
	}
	if len(fb) != 1 || fb[0].Target != "search_issues" {
		t.Errorf("feedback: %+v", fb)
	}
}

func TestRatingEnv(t *testing.T) {
	t.Setenv("SANCHO_AGENT_FEEDBACK", "on")
	if r := resolveAgentFeedback(nil); r == nil || r.app || r.toolName != "rate_result" || !r.resultIDInText || r.instructions == "" {
		t.Errorf("env on: %+v", r)
	}
	t.Setenv("SANCHO_AGENT_FEEDBACK", "off")
	if r := resolveAgentFeedback(nil); r != nil {
		t.Errorf("env off: %+v", r)
	}
	if r := resolveAgentFeedback(&AgentFeedback{}); r != nil {
		t.Errorf("empty option: %+v", r)
	}
}
