package mcptools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

// A scenario for the insight and app tools: "search" started failing and got slower,
// "oldtool" vanished, "newtool" appeared, "unused" is in the catalog but never called.

func isCurrent(r *monitorv1.TimeRange) bool { return time.Since(r.GetEnd().AsTime()) < time.Minute }

func stats(calls, errors uint64, p95 float64) *monitorv1.Stats {
	return &monitorv1.Stats{Calls: calls, Errors: errors, ErrorRate: float64(errors) / float64(max(calls, 1)), P95Ms: p95, P50Ms: p95 / 4, P99Ms: p95 * 2}
}

func scenarioRows(req *monitorv1.GetBreakdownRequest) []*monitorv1.BreakdownRow {
	if req.GetDimension() == monitorv1.Dimension_DIMENSION_CLIENT_NAME {
		return []*monitorv1.BreakdownRow{{Key: "claude-code", Stats: stats(80, 28, 0)}}
	}
	if isCurrent(req.GetRange()) {
		return []*monitorv1.BreakdownRow{
			{Key: "search", Stats: stats(100, 30, 500)},
			{Key: "fetch", Stats: stats(50, 0, 100)},
			{Key: "newtool", Stats: stats(25, 0, 50)},
		}
	}
	return []*monitorv1.BreakdownRow{
		{Key: "search", Stats: stats(100, 2, 200)},
		{Key: "fetch", Stats: stats(60, 0, 100)},
		{Key: "oldtool", Stats: stats(40, 0, 80)},
	}
}

func (f *fakeAnalytics) GetOverview(_ context.Context, req *connect.Request[monitorv1.GetOverviewRequest]) (*connect.Response[monitorv1.GetOverviewResponse], error) {
	s := stats(200, 2, 180)
	if isCurrent(req.Msg.GetRange()) {
		s = stats(175, 30, 450)
	}
	return connect.NewResponse(&monitorv1.GetOverviewResponse{Stats: s, DistinctClients: 3, DistinctTargets: 3, ToolCalls: s.GetCalls()}), nil
}

func (f *fakeAnalytics) GetTimeSeries(_ context.Context, req *connect.Request[monitorv1.GetTimeSeriesRequest]) (*connect.Response[monitorv1.GetTimeSeriesResponse], error) {
	start := req.Msg.GetRange().GetStart().AsTime()
	var pts []*monitorv1.TimeSeriesPoint
	for i := range 3 {
		pts = append(pts, &monitorv1.TimeSeriesPoint{Time: timestamppb.New(start.Add(time.Duration(i) * time.Hour)), Stats: stats(uint64(10*i), uint64(i), 100)})
	}
	return connect.NewResponse(&monitorv1.GetTimeSeriesResponse{StepSeconds: req.Msg.GetStepSeconds(), Series: []*monitorv1.TimeSeries{{Points: pts}}}), nil
}

func (f *fakeAnalytics) GetCatalogUsage(context.Context, *connect.Request[monitorv1.GetCatalogUsageRequest]) (*connect.Response[monitorv1.GetCatalogUsageResponse], error) {
	tool := monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_TOOL
	return connect.NewResponse(&monitorv1.GetCatalogUsageResponse{CatalogTime: timestamppb.Now(), Items: []*monitorv1.CatalogItemUsage{
		{Kind: tool, Name: "search", InCatalog: true, Stats: stats(100, 30, 500)},
		{Kind: tool, Name: "fetch", InCatalog: true, Stats: stats(50, 0, 100)},
		{Kind: tool, Name: "unused", InCatalog: true, Stats: &monitorv1.Stats{}},
	}}), nil
}

func (f *fakeAnalytics) GetToolTransitions(context.Context, *connect.Request[monitorv1.GetToolTransitionsRequest]) (*connect.Response[monitorv1.GetToolTransitionsResponse], error) {
	return connect.NewResponse(&monitorv1.GetToolTransitionsResponse{Transitions: []*monitorv1.ToolTransition{
		{From: "", To: "search", Count: 10}, {From: "search", To: "fetch", Count: 7}, {From: "fetch", To: "search", Count: 5},
	}}), nil
}

func (f *fakeAnalytics) ListEvents(_ context.Context, req *connect.Request[monitorv1.ListEventsRequest]) (*connect.Response[monitorv1.ListEventsResponse], error) {
	var status []string
	for _, fl := range req.Msg.GetFilters() {
		if fl.GetDimension() == monitorv1.Dimension_DIMENSION_STATUS {
			status = fl.GetValues()
		}
	}
	if strings.Join(status, ",") != "tool_error,protocol_error,timeout" {
		return nil, connect.NewError(connect.CodeInvalidArgument, nil)
	}
	now := time.Now()
	ev := func(ago time.Duration, st mcpv1.CallStatus, msg, client string) *monitorv1.Event {
		return &monitorv1.Event{Time: timestamppb.New(now.Add(-ago)), Method: "tools/call", Target: "search", Status: st,
			ErrorMessage: msg, Client: &mcpv1.ClientInfo{Name: client}}
	}
	if req.Msg.GetPageToken() == "" {
		return connect.NewResponse(&monitorv1.ListEventsResponse{NextPageToken: "p2", Events: []*monitorv1.Event{
			ev(time.Minute, mcpv1.CallStatus_CALL_STATUS_TIMEOUT, "upstream timeout after 30s (request 123)", "claude-code"),
			ev(2*time.Minute, mcpv1.CallStatus_CALL_STATUS_TIMEOUT, "upstream timeout after 31s (request 456)", "cursor"),
		}}), nil
	}
	return connect.NewResponse(&monitorv1.ListEventsResponse{Events: []*monitorv1.Event{
		ev(3*time.Minute, mcpv1.CallStatus_CALL_STATUS_TOOL_ERROR, `unknown city "Atlantis"`, "claude-code"),
		ev(4*time.Minute, mcpv1.CallStatus_CALL_STATUS_TIMEOUT, "upstream timeout after 29s (request 789)", "claude-code"),
	}}), nil
}

func (f *fakeServers) ListServers(context.Context, *connect.Request[monitorv1.ListServersRequest]) (*connect.Response[monitorv1.ListServersResponse], error) {
	return connect.NewResponse(&monitorv1.ListServersResponse{Servers: []*monitorv1.McpServer{
		{Id: "99999999-9999-9999-9999-999999999999", Name: "Stale", LastEventTime: timestamppb.New(time.Now().Add(-48 * time.Hour))},
		{Id: serverID, Name: "Weather", LastEventTime: timestamppb.Now()},
	}}), nil
}

func scenario(t *testing.T) map[string]mcp.Tool {
	t.Helper()
	tools, fa, _, _ := setupWith(t, Options{PublicURL: "https://app.example.com"})
	fa.rows = scenarioRows
	return tools
}

func runResult(t *testing.T, tools map[string]mcp.Tool, name, args string) (*mcp.Result, map[string]any) {
	t.Helper()
	ctx := context.WithValue(t.Context(), callerKey{}, "alice")
	out, err := tools[name].Handler(ctx, []byte(args))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	r, ok := out.(*mcp.Result)
	if !ok {
		t.Fatalf("%s: want *mcp.Result, got %T", name, out)
	}
	b, err := json.Marshal(r.Structured)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return r, m
}

func asSlice(v any) []any { s, _ := v.([]any); return s }

func TestHealthReport(t *testing.T) {
	tools := scenario(t)
	r, m := runResult(t, tools, "get_health_report", `{"last":"24h"}`)
	if m["server"].(map[string]any)["name"] != "Weather" {
		t.Fatalf("default server must be the most recently active: %v", m["server"])
	}
	if m["status"] != "failing" {
		t.Fatalf("status %v", m["status"])
	}
	kinds := map[string]string{}
	for _, f := range m["findings"].([]any) {
		f := f.(map[string]any)
		kinds[f["kind"].(string)+":"+str2(f["tool"])] = f["severity"].(string)
	}
	want := map[string]string{
		"tool_errors:search": "critical", "error_rate:": "warning", "latency:search": "warning",
		"tool_gone:oldtool": "warning", "tool_new:newtool": "info", "unused_tools:": "info",
	}
	for k, sev := range want {
		if kinds[k] != sev {
			t.Errorf("finding %s: got %q, want %q (all: %v)", k, kinds[k], sev, kinds)
		}
	}
	if first := m["findings"].([]any)[0].(map[string]any); first["severity"] != "critical" {
		t.Errorf("findings must be sorted by severity: %v", first)
	}
	for _, s := range []string{"Weather is FAILING over the last 24h", "search fails 30% of 100 calls, up from 2.0%", "unused",
		`investigate_errors {"server_id": "` + serverID + `", "tool": "search"}`, "Other servers: Stale", "https://app.example.com/#/servers/" + serverID} {
		if !strings.Contains(r.Text, s) {
			t.Errorf("summary lacks %q:\n%s", s, r.Text)
		}
	}
	if _, err := run(t, tools, "get_health_report", `{"server_id":"00000000-0000-0000-0000-000000000000"}`); err == nil || !strings.Contains(err.Error(), "not_found") {
		t.Errorf("unknown server: %v", err)
	}
}

func str2(v any) string { s, _ := v.(string); return s }

func TestComparePeriods(t *testing.T) {
	tools := scenario(t)
	r, m := runResult(t, tools, "compare_periods", `{"server_id":"`+serverID+`","start":"`+time.Now().Add(-6*time.Hour).UTC().Format(time.RFC3339)+`"}`)
	rows := m["rows"].([]any)
	flags := map[string]string{}
	for _, row := range rows {
		row := row.(map[string]any)
		var fs []string
		for _, f := range asSlice(row["flags"]) {
			fs = append(fs, f.(string))
		}
		flags[row["key"].(string)] = strings.Join(fs, ",")
	}
	if flags["search"] != "error_rate_up,slower" || flags["oldtool"] != "gone" || flags["newtool"] != "new" || flags["fetch"] != "" {
		t.Fatalf("flags %v", flags)
	}
	if rows[len(rows)-1].(map[string]any)["key"] != "fetch" {
		t.Errorf("unflagged rows go last: %v", rows)
	}
	if b := m["baseline"].(map[string]any); b["end"] != m["range"].(map[string]any)["start"] {
		t.Errorf("baseline must end where the range starts: %v", m)
	}
	if !strings.Contains(r.Text, "search: 100 calls (was 100), errors 30% (was 2.0%), p95 500 ms (was 200 ms) [error_rate_up, slower]") {
		t.Errorf("summary:\n%s", r.Text)
	}
	if _, err := run(t, tools, "compare_periods", `{"baseline_start":"2026-01-02T00:00:00Z","baseline_end":"2026-01-01T00:00:00Z"}`); err == nil {
		t.Error("inverted baseline accepted")
	}
}

func TestInvestigateErrors(t *testing.T) {
	tools := scenario(t)
	r, m := runResult(t, tools, "investigate_errors", `{"tool":"search","last":"1h"}`)
	if m["scanned"] != float64(4) || m["distinct_problems"] != float64(2) || m["truncated"] != false {
		t.Fatalf("result %v", m)
	}
	g := m["groups"].([]any)[0].(map[string]any)
	if g["count"] != float64(3) || g["status"] != "timeout" || g["pattern"] != "upstream timeout after <n>s (request <n>)" ||
		strings.Join([]string{asSlice(g["clients"])[0].(string), asSlice(g["clients"])[1].(string)}, ",") != "claude-code,cursor" {
		t.Fatalf("group %v", g)
	}
	if !strings.Contains(r.Text, "Weather / search: 4 failed requests in 2 distinct problems") ||
		!strings.Contains(r.Text, "unknown city <str>") {
		t.Errorf("summary:\n%s", r.Text)
	}
	if p := errorPattern("id 3f2a9c1e-1111-2222-3333-444455556666 failed at 0xdeadbeef: 'x'"); p != "id <id> failed at <hex>: <str>" {
		t.Errorf("pattern %q", p)
	}
}

func TestAppTools(t *testing.T) {
	tools := scenario(t)
	for _, name := range []string{"show_live_dashboard", "show_tool_details"} {
		ui, _ := tools[name].Meta["ui"].(map[string]any)
		if ui["resourceUri"] != DashboardURI || tools[name].Meta["ui/resourceUri"] != DashboardURI {
			t.Errorf("%s: _meta %v", name, tools[name].Meta)
		}
	}
	res := Resources()
	if len(res) != 1 || res[0].URI != DashboardURI || res[0].MimeType != mcp.UIMimeType ||
		!strings.Contains(res[0].Text, "ui/initialize") || strings.Contains(res[0].Text, "<script src") {
		t.Fatalf("resource %+v", res[0].URI)
	}

	r, m := runResult(t, tools, "show_live_dashboard", `{"last":"7d"}`)
	if m["view"] != "overview" || m["last"] != "7d" || m["status"] != "failing" || len(asSlice(m["servers"])) != 2 ||
		len(asSlice(m["findings"])) != 3 || m["refresh_seconds"] != float64(30) {
		t.Fatalf("overview %v", m)
	}
	if top := asSlice(m["tools"]); top[0].(map[string]any)["key"] != "search" || len(top) != 3 {
		t.Errorf("top tools by calls: %v", top)
	}
	ser := m["series"].(map[string]any)
	if ser["step_seconds"] != float64(15120) || len(asSlice(ser["calls"])) != 3 {
		t.Errorf("series %v", ser)
	}
	if !strings.Contains(r.Text, "Showing the live Sancho dashboard for Weather (7d). Status failing") {
		t.Errorf("text %s", r.Text)
	}

	r, m = runResult(t, tools, "show_tool_details", `{"server_id":"`+serverID+`","tool":"search"}`)
	if m["view"] != "tool" || m["tool"] != "search" || len(asSlice(m["errors"])) != 2 || len(asSlice(m["clients"])) != 1 {
		t.Fatalf("tool %v", m)
	}
	before, after := asSlice(m["before"]), asSlice(m["after"])
	if len(before) != 2 || before[0].(map[string]any)["key"] != "(session start)" || len(after) != 1 || after[0].(map[string]any)["key"] != "fetch" {
		t.Errorf("flow %v %v", before, after)
	}
	if asSlice(m["series"].(map[string]any)["p95_ms"]) == nil || !strings.Contains(r.Text, "Top error: timeout ×3") {
		t.Errorf("tool details %v\n%s", m["series"], r.Text)
	}
	if _, err := run(t, tools, "show_tool_details", `{"tool":" "}`); err == nil {
		t.Error("empty tool accepted")
	}
	if chartStep(time.Hour) != 120 || chartStep(time.Minute) != 60 {
		t.Error("chartStep")
	}
}

// Tool usability scenario: agents send invalid params to search and hop to fetch after it fails;
// search's description changed and invalid params dropped afterwards.
func (f *fakeAnalytics) GetToolUsability(_ context.Context, req *connect.Request[monitorv1.GetToolUsabilityRequest]) (*connect.Response[monitorv1.GetToolUsabilityResponse], error) {
	warn := func(k string) *monitorv1.UsabilityFlag { return &monitorv1.UsabilityFlag{Kind: k, Severity: "warning"} }
	search := &monitorv1.ToolUsability{Tool: "search", Calls: 100, Errors: 30, InvalidParams: 20, InvalidParamsRate: 0.2,
		FailedInSessions: 30, Retries: 18, RetriesRecovered: 9, RetryRate: 0.6, Hops: 9, HopRate: 0.3,
		ResponseBytesP50: 2000, ResponseBytesP95: 48000, ResponseTokensP50: 500, ResponseTokensP95: 12000,
		Flags: []*monitorv1.UsabilityFlag{{Kind: "invalid_params", Severity: "critical"}, warn("retries"), {Kind: "wrong_tool_hops", Severity: "info"}, warn("large_results")}}
	fetch := &monitorv1.ToolUsability{Tool: "fetch", Calls: 50, ResponseBytesP50: 400, ResponseTokensP50: 100}
	at := time.Now().Add(-48 * time.Hour)
	res := &monitorv1.GetToolUsabilityResponse{
		FollowUpSeconds: max(req.Msg.GetFollowUpSeconds(), 60),
		Total:           &monitorv1.ToolUsability{Calls: 150, InvalidParams: 20, InvalidParamsRate: 0.1333, FailedInSessions: 30, RetryRate: 0.6, HopRate: 0.3},
		Tools:           []*monitorv1.ToolUsability{search, fetch},
		Hops:            []*monitorv1.ToolHop{{From: "search", To: "fetch", Count: 9}},
		Changes: []*monitorv1.ToolChange{{
			Tool: "search", Time: timestamppb.New(at), Changed: []string{"description"},
			DescriptionBefore: "Search.", DescriptionAfter: "Search the web. Quote exact phrases.",
			BeforeRange: &monitorv1.TimeRange{Start: timestamppb.New(at.Add(-48 * time.Hour)), End: timestamppb.New(at)},
			AfterRange:  &monitorv1.TimeRange{Start: timestamppb.New(at), End: timestamppb.New(at.Add(48 * time.Hour))},
			Before:      &monitorv1.ToolUsability{Tool: "search", Calls: 80, InvalidParamsRate: 0.3, RetryRate: 0.7},
			After:       &monitorv1.ToolUsability{Tool: "search", Calls: 100, InvalidParamsRate: 0.2, RetryRate: 0.6},
		}},
	}
	if ts := req.Msg.GetTools(); len(ts) > 0 && ts[0] == "fetch" {
		res.Tools, res.Hops, res.Changes = res.Tools[1:], nil, nil
	}
	return connect.NewResponse(res), nil
}

func TestToolUsabilityTool(t *testing.T) {
	tools := scenario(t)
	r, m := runResult(t, tools, "get_tool_usability", `{}`)
	if m["range"] == nil || m["follow_up_seconds"] != float64(60) || len(asSlice(m["tools"])) != 2 || len(asSlice(m["hops_after_errors"])) != 1 {
		t.Fatalf("result %v", m)
	}
	fs := asSlice(m["findings"])
	if len(fs) != 4 || fs[0].(map[string]any)["kind"] != "usability_invalid_params" || fs[0].(map[string]any)["severity"] != "critical" {
		t.Fatalf("findings %v", fs)
	}
	c := asSlice(m["changes"])[0].(map[string]any)
	if c["before"].(map[string]any)["invalid_params_rate"] != 0.3 || c["description_after"] != "Search the web. Quote exact phrases." {
		t.Errorf("change %v", c)
	}
	for _, s := range []string{
		"Weather tool usability over the last 7d: 150 tool calls, 20 invalid params (13%)",
		"search: 20% of 100 calls are rejected as invalid params (-32602)",
		"switch to another tool in 30% of cases, most often fetch (9×)",
		"large results, p95 ≈ 12,000 tokens (48,000 bytes)",
		"search: description; invalid params 30% → 20%, retries 70% → 60%, calls 80 → 100",
		"https://app.example.com/#/servers/" + serverID + "/usability",
	} {
		if !strings.Contains(r.Text, s) {
			t.Errorf("summary lacks %q:\n%s", s, r.Text)
		}
	}
	_, m = runResult(t, tools, "get_tool_usability", `{"server_id":"`+serverID+`","tools":["fetch"],"last":"24h","follow_up_seconds":120}`)
	if len(asSlice(m["tools"])) != 1 || m["follow_up_seconds"] != float64(120) || len(asSlice(m["findings"])) != 0 {
		t.Errorf("fetch only: %v", m)
	}
	if _, err := run(t, tools, "get_tool_usability", `{"follow_up_seconds":"x"}`); err == nil {
		t.Error("bad argument accepted")
	}

	// The health report carries usability flags as info findings that do not change its status.
	r, m = runResult(t, tools, "get_health_report", `{"last":"24h"}`)
	n := 0
	for _, f := range asSlice(m["findings"]) {
		f := f.(map[string]any)
		if strings.HasPrefix(f["kind"].(string), "usability_") {
			n++
			if f["severity"] != "info" {
				t.Errorf("usability finding must be info: %v", f)
			}
		}
	}
	if n != 4 || m["status"] != "failing" || !strings.Contains(r.Text, "Usability (critical): search: 20% of 100 calls") ||
		!strings.Contains(r.Text, `get_tool_usability {"server_id": "`+serverID+`"}`) {
		t.Errorf("health report: %d usability findings, status %v\n%s", n, m["status"], r.Text)
	}
}
