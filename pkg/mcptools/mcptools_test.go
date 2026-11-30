package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
)

const serverID = "11111111-1111-1111-1111-111111111111"

type callerKey struct{}

type fakeAnalytics struct {
	monitorv1connect.UnimplementedAnalyticsServiceHandler
	last *monitorv1.GetBreakdownRequest
}

func (f *fakeAnalytics) GetBreakdown(ctx context.Context, req *connect.Request[monitorv1.GetBreakdownRequest]) (*connect.Response[monitorv1.GetBreakdownResponse], error) {
	if ctx.Value(callerKey{}) != "alice" {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("caller identity did not reach the API"))
	}
	f.last = req.Msg
	return connect.NewResponse(&monitorv1.GetBreakdownResponse{Rows: []*monitorv1.BreakdownRow{
		{Key: "search", Stats: &monitorv1.Stats{Calls: 10, Errors: 1, ErrorRate: 0.1, P95Ms: 12.3456}},
	}}), nil
}

// fakeDashboards is an in-memory DashboardService with the real validation.
type fakeDashboards struct {
	monitorv1connect.UnimplementedDashboardServiceHandler
	mu sync.Mutex
	d  map[string]*monitorv1.Dashboard
}

func (f *fakeDashboards) CreateDashboard(_ context.Context, req *connect.Request[monitorv1.CreateDashboardRequest]) (*connect.Response[monitorv1.CreateDashboardResponse], error) {
	d := req.Msg.GetDashboard()
	if err := monitor.NormalizeDashboard(d); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	d.Id, d.Version = "22222222-2222-2222-2222-222222222222", 1
	f.d[d.Id] = proto.Clone(d).(*monitorv1.Dashboard)
	return connect.NewResponse(&monitorv1.CreateDashboardResponse{Dashboard: d}), nil
}

func (f *fakeDashboards) GetDashboard(_ context.Context, req *connect.Request[monitorv1.GetDashboardRequest]) (*connect.Response[monitorv1.GetDashboardResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.d[req.Msg.GetId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("dashboard not found"))
	}
	return connect.NewResponse(&monitorv1.GetDashboardResponse{Dashboard: proto.Clone(d).(*monitorv1.Dashboard)}), nil
}

func (f *fakeDashboards) UpdateDashboard(_ context.Context, req *connect.Request[monitorv1.UpdateDashboardRequest]) (*connect.Response[monitorv1.UpdateDashboardResponse], error) {
	d := req.Msg.GetDashboard()
	if err := monitor.NormalizeDashboard(d); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := f.d[d.GetId()]
	if d.GetVersion() != 0 && d.GetVersion() != cur.GetVersion() {
		return nil, connect.NewError(connect.CodeAborted, errors.New("conflict"))
	}
	d.Version = cur.GetVersion() + 1
	f.d[d.Id] = proto.Clone(d).(*monitorv1.Dashboard)
	return connect.NewResponse(&monitorv1.UpdateDashboardResponse{Dashboard: d}), nil
}

func setup(t *testing.T) (map[string]mcp.Tool, *fakeAnalytics, *fakeDashboards) {
	t.Helper()
	fa := &fakeAnalytics{}
	fd := &fakeDashboards{d: map[string]*monitorv1.Dashboard{}}
	mux := http.NewServeMux()
	mux.Handle(monitorv1connect.NewAnalyticsServiceHandler(fa))
	mux.Handle(monitorv1connect.NewDashboardServiceHandler(fd))
	byName := map[string]mcp.Tool{}
	for _, tool := range Tools(Options{API: mux, PublicURL: "https://app.example.com"}) {
		byName[tool.Name] = tool
	}
	return byName, fa, fd
}

func run(t *testing.T, tools map[string]mcp.Tool, name, args string) (map[string]any, error) {
	t.Helper()
	ctx := context.WithValue(t.Context(), callerKey{}, "alice")
	out, err := tools[name].Handler(ctx, json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(out)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m, nil
}

func TestToolDefinitions(t *testing.T) {
	tools, _, _ := setup(t)
	if len(tools) != 15 {
		t.Fatalf("got %d tools", len(tools))
	}
	if _, err := mcp.NewServer(mcp.Options{Info: mcp.Implementation{Name: "s", Version: "1"}, Tools: Tools(Options{API: http.NewServeMux()})}); err != nil {
		t.Fatal(err)
	}
	for name, tool := range tools {
		if tool.Scope != ScopeAnalyticsRead && tool.Scope != ScopeDashboardsWrite {
			t.Errorf("%s: scope %q", name, tool.Scope)
		}
		ro := tool.Annotations != nil && tool.Annotations.ReadOnlyHint != nil && *tool.Annotations.ReadOnlyHint
		if ro != (tool.Scope == ScopeAnalyticsRead) {
			t.Errorf("%s: read-only hint must match the read scope", name)
		}
		if _, err := json.Marshal(tool.InputSchema); err != nil || tool.InputSchema["type"] != "object" {
			t.Errorf("%s: bad schema", name)
		}
	}
}

func TestBreakdownTool(t *testing.T) {
	tools, fa, _ := setup(t)
	out, err := run(t, tools, "get_breakdown", `{"server_id":"`+serverID+`","dimension":"tool","last":"7d","filters":{"method":["tools/call"]},"limit":500}`)
	if err != nil {
		t.Fatal(err)
	}
	if fa.last.GetDimension() != monitorv1.Dimension_DIMENSION_TARGET || fa.last.GetLimit() != 100 ||
		len(fa.last.GetFilters()) != 1 || fa.last.GetFilters()[0].GetDimension() != monitorv1.Dimension_DIMENSION_METHOD {
		t.Fatalf("request: %v", fa.last)
	}
	if d := fa.last.GetRange().GetEnd().AsTime().Sub(fa.last.GetRange().GetStart().AsTime()); d.Hours() != 7*24 {
		t.Fatalf("range: %v", d)
	}
	row := out["rows"].([]any)[0].(map[string]any)
	if row["key"] != "search" || row["p95_ms"] != 12.35 || row["calls"] != float64(10) {
		t.Fatalf("row: %v", row)
	}

	for _, bad := range []string{
		`{"dimension":"tool"}`,
		`{"server_id":"` + serverID + `","dimension":"colour"}`,
		`{"server_id":"` + serverID + `","dimension":"tool","last":"forever"}`,
		`{"server_id":"` + serverID + `","dimension":"tool","typo":1}`,
		`{"server_id":"` + serverID + `","dimension":"tool","last":"1h","start":"2026-01-01T00:00:00Z"}`,
	} {
		_, err := run(t, tools, "get_breakdown", bad)
		if _, ok := mcp.AsToolError(err); !ok {
			t.Errorf("%s: want a tool error, got %v", bad, err)
		}
	}
}

func TestDashboardTools(t *testing.T) {
	tools, _, fd := setup(t)
	out, err := run(t, tools, "create_dashboard", `{"name":"Agents","server_id":"`+serverID+`","range":"7d",
		"widgets":[{"type":"stat","metric":"error_rate"},{"type":"breakdown","dimension":"client","width":12}]}`)
	if err != nil {
		t.Fatal(err)
	}
	id := out["id"].(string)
	if out["url"] != "https://app.example.com/#/dashboards/"+id || out["range"] != "7d" || len(out["widgets"].([]any)) != 2 {
		t.Fatalf("create: %v", out)
	}
	first := out["widgets"].([]any)[0].(map[string]any)
	if first["metric"] != "error_rate" || first["width"] != float64(6) {
		t.Fatalf("defaults: %v", first)
	}

	out, err = run(t, tools, "add_widget", `{"dashboard_id":"`+id+`","position":0,"widget":{"type":"time_series","metric":"p95_ms","dimension":"tool","title":"Latency"}}`)
	if err != nil {
		t.Fatal(err)
	}
	ws := out["widgets"].([]any)
	if len(ws) != 3 || ws[0].(map[string]any)["title"] != "Latency" || out["version"] != float64(2) {
		t.Fatalf("add_widget: %v", out)
	}
	wid := ws[0].(map[string]any)["id"].(string)

	out, err = run(t, tools, "update_widget", `{"dashboard_id":"`+id+`","widget_id":"`+wid+`","width":12,"dimension":"","position":5}`)
	if err != nil {
		t.Fatal(err)
	}
	ws = out["widgets"].([]any)
	last := ws[len(ws)-1].(map[string]any)
	if last["id"] != wid || last["width"] != float64(12) || last["dimension"] != nil || last["title"] != "Latency" {
		t.Fatalf("update_widget: %v", ws)
	}

	if _, err := run(t, tools, "remove_widget", `{"dashboard_id":"`+id+`","widget_id":"`+wid+`","version":1}`); err == nil ||
		!strings.Contains(err.Error(), "version") {
		t.Fatalf("stale version must fail: %v", err)
	}
	out, err = run(t, tools, "remove_widget", `{"dashboard_id":"`+id+`","widget_id":"`+wid+`"}`)
	if err != nil || len(out["widgets"].([]any)) != 2 {
		t.Fatalf("remove_widget: %v %v", out, err)
	}

	// Validation errors from the monitor reach the model as tool errors.
	_, err = run(t, tools, "add_widget", `{"dashboard_id":"`+id+`","widget":{"type":"breakdown"}}`)
	if te, ok := mcp.AsToolError(err); !ok || !strings.Contains(te.Message, "dimension") {
		t.Fatalf("invalid widget: %v", err)
	}
	_, err = run(t, tools, "add_widget", `{"dashboard_id":"`+id+`","widget":{"type":"stat","metric":"distinct_clients","dimension":"tool"}}`)
	if _, ok := mcp.AsToolError(err); !ok {
		t.Fatalf("dimension on stat: %v", err)
	}
	if _, err := run(t, tools, "get_dashboard", `{"dashboard_id":"33333333-3333-3333-3333-333333333333"}`); err == nil {
		t.Fatal("missing dashboard")
	}
	if n := len(fd.d[id].GetWidgets()); n != 2 {
		t.Fatalf("stored widgets: %d", n)
	}
}

func TestSpans(t *testing.T) {
	for in, secs := range map[string]uint32{"90m": 5400, "24h": 86400, "7d": 604800, "2w": 1209600} {
		d, err := parseSpan(in)
		if err != nil || uint32(d.Seconds()) != secs {
			t.Errorf("%s: %v %v", in, d, err)
		}
	}
	for _, bad := range []string{"", "0m", "401d", "1y", "-1h", "1.5h"} {
		if _, err := parseSpan(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if formatSpan(86400) != "1d" || formatSpan(5400) != "90m" || formatSpan(604800) != "7d" || formatSpan(7200) != "2h" {
		t.Error("formatSpan")
	}
}
