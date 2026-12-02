package mcptools

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

// MCP Apps: tools whose results MCP Apps hosts (Claude, ChatGPT, …) render inline as a
// small interactive dashboard (ui://sancho/dashboard.html). The page is self-contained (no
// external scripts, fonts or requests) and talks to the host over postMessage (the MCP
// Apps JSON-RPC dialect). It refreshes itself by calling the same tool again through the
// host, so it never reaches Sancho directly and needs no extra CSP. Hosts without MCP Apps
// show the text summary instead.

// DashboardURI is the UI resource of the inline dashboard.
const DashboardURI = "ui://sancho/dashboard.html"

//go:embed ui/dashboard.html
var dashboardHTML string

// Resources returns the resources served with the tools (the MCP Apps UI).
func Resources() []mcp.Resource {
	return []mcp.Resource{{
		URI:         DashboardURI,
		Name:        "sancho-dashboard",
		Title:       "Sancho live dashboard",
		Description: "Compact live analytics view for one MCP server or tool, sized for a chat.",
		MimeType:    mcp.UIMimeType,
		Text:        dashboardHTML,
		Meta:        map[string]any{"ui": map[string]any{"prefersBorder": true}},
	}}
}

// Extensions is the capabilities.extensions entry for the MCP Apps UI.
func Extensions() map[string]any {
	return map[string]any{mcp.UIExtension: map[string]any{"mimeTypes": []string{mcp.UIMimeType}}}
}

// uiMeta links a tool to the dashboard. "ui/resourceUri" is the older flat key some hosts
// still read.
func uiMeta() map[string]any {
	return map[string]any{"ui": map[string]any{"resourceUri": DashboardURI}, "ui/resourceUri": DashboardURI}
}

const refreshSeconds = 30

func (t *tools) appTools() []mcp.Tool {
	optServer := str("MCP server id (UUID) from list_servers. Default: the server that sent data most recently.")
	last := str(`Window ending now: number + m/h/d/w. Default "24h". The view offers 1h, 6h, 24h and 7d.`)
	return []mcp.Tool{
		{
			Name:  "show_live_dashboard",
			Title: "Show live dashboard",
			Description: "Shows the person a small live dashboard of an MCP server inline in the chat: health status, calls, " +
				"error rate, p95 latency and clients compared with the previous period, a calls/errors chart, top findings " +
				"and the busiest tools. It refreshes itself every 30 seconds; the person can change the range, switch " +
				"servers and tap a tool for details. Use it when someone wants to see or watch their analytics. " +
				"You get a short text summary; do not repeat the dashboard as a table.",
			InputSchema: object(obj{"server_id": optServer, "last": last}),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Meta: uiMeta(), Handler: t.showLiveDashboard,
		},
		{
			Name:  "show_tool_details",
			Title: "Show tool details",
			Description: "Shows the person a small live view of one tool (or prompt/resource) of an MCP server inline in the chat: " +
				"calls, error rate and latency percentiles against the previous period, a chart, top error patterns, " +
				"the clients calling it and which tools agents call before and after it. Refreshes itself.",
			InputSchema: object(obj{"server_id": optServer, "tool": str("Tool, prompt or resource name."), "last": last}, "tool"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Meta: uiMeta(), Handler: t.showToolDetails,
		},
	}
}

type liveArgs struct {
	ServerID string `json:"server_id,omitempty"`
	Tool     string `json:"tool,omitempty"`
	Last     string `json:"last,omitempty"`
}

type seriesData struct {
	StepSeconds uint32    `json:"step_seconds"`
	Start       int64     `json:"start"` // unix seconds of the first bucket
	Calls       []uint64  `json:"calls"`
	Errors      []uint64  `json:"errors"`
	P95Ms       []float64 `json:"p95_ms,omitempty"`
}

// chartStep picks a bucket size giving about 40 bars: enough to see a trend at phone width.
func chartStep(span time.Duration) uint32 {
	step := uint32(span.Seconds() / 40)
	step = (step + 59) / 60 * 60
	return max(step, 60)
}

func (t *tools) series(ctx context.Context, serverID string, tr *monitorv1.TimeRange, fs []*monitorv1.Filter, withP95 bool) (*seriesData, error) {
	span := tr.GetEnd().AsTime().Sub(tr.GetStart().AsTime())
	res, err := t.analytics.GetTimeSeries(ctx, connect.NewRequest(&monitorv1.GetTimeSeriesRequest{
		ServerId: serverID, Range: tr, Filters: fs, StepSeconds: chartStep(span),
	}))
	if err != nil {
		return nil, apiErr(err)
	}
	out := &seriesData{StepSeconds: res.Msg.GetStepSeconds(), Calls: []uint64{}, Errors: []uint64{}}
	if s := res.Msg.GetSeries(); len(s) > 0 {
		pts := s[0].GetPoints()
		if len(pts) > 0 {
			out.Start = pts[0].GetTime().AsTime().Unix()
		}
		for _, p := range pts {
			out.Calls = append(out.Calls, p.GetStats().GetCalls())
			out.Errors = append(out.Errors, p.GetStats().GetErrors())
			if withP95 {
				out.P95Ms = append(out.P95Ms, round(p.GetStats().GetP95Ms()))
			}
		}
	}
	return out, nil
}

func (t *tools) serverList(ctx context.Context) []serverRef {
	res, err := t.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
	if err != nil {
		return nil
	}
	out := []serverRef{}
	for _, s := range res.Msg.GetServers() {
		out = append(out, serverRef{ID: s.GetId(), Name: s.GetName()})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}

func (a *liveArgs) period() (period, string, error) {
	if a.Last == "" {
		a.Last = "24h"
	}
	p, err := periods(rangeArgs{Last: a.Last}, "", "", time.Now())
	return p, a.Last, err
}

func (t *tools) showLiveDashboard(ctx context.Context, args json.RawMessage) (any, error) {
	var a liveArgs
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if a.Tool != "" {
		return nil, mcp.Errorf("show_live_dashboard has no tool argument; use show_tool_details")
	}
	p, last, err := a.period()
	if err != nil {
		return nil, err
	}
	srv, _, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	var rep *healthReport
	var ser *seriesData
	var servers []serverRef
	err = parallel(
		func() (err error) { rep, err = t.health(ctx, srv, p, 30); return err },
		func() (err error) { ser, err = t.series(ctx, srv.ID, p.cur, nil, false); return err },
		func() error { servers = t.serverList(ctx); return nil },
	)
	if err != nil {
		return nil, err
	}
	var top []cmpRow
	for _, r := range rep.Tools {
		if r.Calls > 0 {
			top = append(top, r)
		}
	}
	sort.SliceStable(top, func(i, j int) bool { return top[i].Calls > top[j].Calls })
	if len(top) > 6 {
		top = top[:6]
	}
	fs := rep.Findings
	if len(fs) > 3 {
		fs = fs[:3]
	}
	h := rep.Headline
	text := fmt.Sprintf("Showing the live Sancho dashboard for %s (%s). Status %s: %s requests%s, error rate %s (was %s), p95 %s, %d clients.",
		srv.Name, last, rep.Status, num(h.Calls), change(h.CallsChange), pct(h.ErrorRate), pct(h.ErrorRatePrev), ms(h.P95Ms), h.Clients)
	for _, f := range fs {
		text += fmt.Sprintf("\n- [%s] %s", f.Severity, f.Message)
	}
	return &mcp.Result{Text: text, Structured: map[string]any{
		"view": "overview", "server": srv, "servers": servers, "last": last, "range": p.curShown,
		"generated_at": time.Now().UTC().Format(time.RFC3339), "refresh_seconds": refreshSeconds,
		"status": rep.Status, "kpis": h, "series": ser, "tools": top, "findings": fs,
	}}, nil
}

type countRow struct {
	Key   string `json:"key"`
	Count uint64 `json:"count"`
}

func (t *tools) showToolDetails(ctx context.Context, args json.RawMessage) (any, error) {
	var a liveArgs
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	a.Tool = strings.TrimSpace(a.Tool)
	if a.Tool == "" {
		return nil, mcp.Errorf("tool is required; get_breakdown with dimension tool lists the names")
	}
	p, last, err := a.period()
	if err != nil {
		return nil, err
	}
	srv, _, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	fs := []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_TARGET, Values: []string{a.Tool}}}
	var cur, prev *monitorv1.GetOverviewResponse
	var ser *seriesData
	var clients *monitorv1.GetBreakdownResponse
	var groups []*errorGroup
	var trans *monitorv1.GetToolTransitionsResponse
	err = parallel(
		func() (err error) { cur, err = t.overview(ctx, srv.ID, p.cur, fs); return err },
		func() (err error) { prev, err = t.overview(ctx, srv.ID, p.prev, fs); return err },
		func() (err error) { ser, err = t.series(ctx, srv.ID, p.cur, fs, true); return err },
		func() (err error) {
			clients, err = t.breakdown(ctx, srv.ID, p.cur, monitorv1.Dimension_DIMENSION_CLIENT_NAME, fs, 4)
			return err
		},
		func() (err error) { groups, _, _, err = t.errorGroups(ctx, srv.ID, p.cur, a.Tool, 200); return err },
		func() error {
			res, err := t.analytics.GetToolTransitions(ctx, connect.NewRequest(&monitorv1.GetToolTransitionsRequest{ServerId: srv.ID, Range: p.cur, Limit: 200}))
			if err != nil {
				return apiErr(err)
			}
			trans = res.Msg
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	cs, ps := cur.GetStats(), prev.GetStats()
	kpis := map[string]any{
		"calls": cs.GetCalls(), "calls_prev": ps.GetCalls(), "calls_change_pct": pctChange(float64(cs.GetCalls()), float64(ps.GetCalls())),
		"errors": cs.GetErrors(), "error_rate": rate(cs.GetErrorRate()), "error_rate_prev": rate(ps.GetErrorRate()),
		"p50_ms": round(cs.GetP50Ms()), "p95_ms": round(cs.GetP95Ms()), "p99_ms": round(cs.GetP99Ms()), "p95_ms_prev": round(ps.GetP95Ms()),
		"clients": cur.GetDistinctClients(),
	}
	clientRows := []map[string]any{}
	for _, r := range clients.GetRows() {
		clientRows = append(clientRows, map[string]any{"key": r.GetKey(), "calls": r.GetStats().GetCalls(), "error_rate": rate(r.GetStats().GetErrorRate())})
	}
	before, after := []countRow{}, []countRow{}
	for _, tr := range trans.GetTransitions() {
		switch {
		case tr.GetTo() == a.Tool && len(before) < 3:
			from := tr.GetFrom()
			if from == "" {
				from = "(session start)"
			}
			before = append(before, countRow{from, tr.GetCount()})
		case tr.GetFrom() == a.Tool && len(after) < 3:
			after = append(after, countRow{tr.GetTo(), tr.GetCount()})
		}
	}
	errs := []map[string]any{}
	for _, g := range groups {
		if len(errs) == 3 {
			break
		}
		errs = append(errs, map[string]any{"status": g.Status, "pattern": g.Pattern, "count": g.Count, "last_seen": g.LastSeen})
	}

	text := fmt.Sprintf("Showing live details of %s on %s (%s): %s calls%s, error rate %s (was %s), p50 %s, p95 %s, p99 %s.",
		a.Tool, srv.Name, last, num(cs.GetCalls()), change(pctChange(float64(cs.GetCalls()), float64(ps.GetCalls()))),
		pct(cs.GetErrorRate()), pct(ps.GetErrorRate()), ms(cs.GetP50Ms()), ms(cs.GetP95Ms()), ms(cs.GetP99Ms()))
	if len(groups) > 0 {
		text += fmt.Sprintf(" Top error: %s ×%d: %s.", groups[0].Status, groups[0].Count, groups[0].Pattern)
	}
	if cs.GetCalls() == 0 {
		text += " It was not called in this window; check the name with get_breakdown (dimension tool)."
	}
	return &mcp.Result{Text: text, Structured: map[string]any{
		"view": "tool", "tool": a.Tool, "server": srv, "last": last, "range": p.curShown,
		"generated_at": time.Now().UTC().Format(time.RFC3339), "refresh_seconds": refreshSeconds,
		"kpis": kpis, "series": ser, "clients": clientRows, "errors": errs, "before": before, "after": after,
	}}, nil
}
