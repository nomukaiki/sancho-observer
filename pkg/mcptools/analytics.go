package mcptools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

var readOnly = &mcp.Annotations{ReadOnlyHint: mcp.Bool(true), OpenWorldHint: mcp.Bool(false)}

func (t *tools) analyticsTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Name:        "list_servers",
			Title:       "List MCP servers",
			Description: "Lists the MCP servers monitored by Sancho, with their ids and when each last sent data.",
			InputSchema: object(obj{}),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.listServers,
		},
		{
			Name:        "get_overview",
			Title:       "Get usage overview",
			Description: "Headline numbers for one MCP server over a time range: requests, errors, error rate, latency percentiles, distinct clients and tools, tool calls, input-required round trips.",
			InputSchema: object(withRange(obj{"server_id": serverIDSchema, "filters": filtersSchema()}), "server_id"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getOverview,
		},
		{
			Name:  "get_timeseries",
			Title: "Get metrics over time",
			Description: "Bucketed metrics over time for one MCP server, optionally split by a dimension (top values plus \"other\"). " +
				"Use it to see trends, spikes and the effect of a release.",
			InputSchema: object(withRange(obj{
				"server_id": serverIDSchema,
				"metrics": obj{"type": "array", "items": obj{"type": "string", "enum": seriesMetrics},
					"description": `Metrics per bucket. Default ["calls", "errors"].`},
				"group_by":     enum("Split into one series per value of this dimension.", dimensionList()),
				"limit":        integer("Max series when grouping (default 8).", 1, 20),
				"step_seconds": integer("Bucket size in seconds (minimum 60). Default: about 120 buckets.", 60, 86400*7),
				"filters":      filtersSchema(),
			}), "server_id"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getTimeSeries,
		},
		{
			Name:  "get_breakdown",
			Title: "Break down by dimension",
			Description: "Top values of a dimension with their stats, for example calls, errors and latency per tool, per client or per status. " +
				`To rank tools only, filter {"method": ["tools/call"]}.`,
			InputSchema: object(withRange(obj{
				"server_id": serverIDSchema,
				"dimension": enum("Dimension to break down.", dimensionList()),
				"limit":     integer("Rows (default 20, max 100).", 1, 100),
				"filters":   filtersSchema(),
			}), "server_id", "dimension"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getBreakdown,
		},
		{
			Name:        "get_catalog_usage",
			Title:       "Get catalog usage",
			Description: "The server's latest tool/prompt/resource catalog with usage per item, including items never called and items called but no longer in the catalog.",
			InputSchema: object(withRange(obj{
				"server_id":   serverIDSchema,
				"unused_only": obj{"type": "boolean", "description": "Only items in the catalog that were never called in the range."},
			}), "server_id"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getCatalogUsage,
		},
		{
			Name:        "get_tool_transitions",
			Title:       "Get tool call sequences",
			Description: "Which tool agents call after which, within the same session or trace. An empty \"from\" means the first call of a session.",
			InputSchema: object(withRange(obj{
				"server_id": serverIDSchema,
				"limit":     integer("Transitions (default 30, max 200).", 1, 200),
			}), "server_id"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getTransitions,
		},
		{
			Name:  "list_events",
			Title: "List raw events",
			Description: "Individual MCP requests, newest first, with status, duration, error and client. " +
				"Use filters to find failing calls; pass next_page_token to continue. Arguments and results are never returned.",
			InputSchema: object(withRange(obj{
				"server_id":  serverIDSchema,
				"filters":    filtersSchema(),
				"page_size":  integer("Events per page (default 50, max 200).", 1, 200),
				"page_token": str("next_page_token from a previous call."),
			}), "server_id"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.listEvents,
		},
	}
}

func (t *tools) listServers(ctx context.Context, args json.RawMessage) (any, error) {
	if err := decode(args, &struct{}{}); err != nil {
		return nil, err
	}
	res, err := t.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
	if err != nil {
		return nil, apiErr(err)
	}
	out := []map[string]any{}
	for _, s := range res.Msg.GetServers() {
		row := map[string]any{"id": s.GetId(), "name": s.GetName(), "created": ts(s.GetCreateTime())}
		if s.GetUrl() != "" {
			row["url"] = s.GetUrl()
		}
		if s.GetLastEventTime() != nil {
			row["last_event"] = ts(s.GetLastEventTime())
		}
		out = append(out, row)
	}
	return map[string]any{"servers": out}, nil
}

type queryArgs struct {
	rangeArgs
	ServerID string              `json:"server_id"`
	Filters  map[string][]string `json:"filters,omitempty"`
}

func (q *queryArgs) prepare() (*monitorv1.TimeRange, map[string]string, []*monitorv1.Filter, error) {
	if q.ServerID == "" {
		return nil, nil, nil, mcp.Errorf("server_id is required; call list_servers to find it")
	}
	tr, shown, err := q.resolve(time.Now())
	if err != nil {
		return nil, nil, nil, err
	}
	fs, err := parseFilters(q.Filters)
	return tr, shown, fs, err
}

func (t *tools) getOverview(ctx context.Context, args json.RawMessage) (any, error) {
	var a queryArgs
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	tr, shown, fs, err := a.prepare()
	if err != nil {
		return nil, err
	}
	res, err := t.analytics.GetOverview(ctx, connect.NewRequest(&monitorv1.GetOverviewRequest{ServerId: a.ServerID, Range: tr, Filters: fs}))
	if err != nil {
		return nil, apiErr(err)
	}
	m := res.Msg
	return map[string]any{
		"range": shown, "stats": statsJSON(m.GetStats()),
		"distinct_clients": m.GetDistinctClients(), "distinct_targets": m.GetDistinctTargets(),
		"tool_calls": m.GetToolCalls(), "input_required": m.GetInputRequired(),
	}, nil
}

func (t *tools) getTimeSeries(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		queryArgs
		Metrics     []string `json:"metrics,omitempty"`
		GroupBy     string   `json:"group_by,omitempty"`
		Limit       uint32   `json:"limit,omitempty"`
		StepSeconds uint32   `json:"step_seconds,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	tr, shown, fs, err := a.prepare()
	if err != nil {
		return nil, err
	}
	if len(a.Metrics) == 0 {
		a.Metrics = []string{"calls", "errors"}
	}
	for _, m := range a.Metrics {
		if !slices.Contains(seriesMetrics, m) {
			return nil, mcp.Errorf("unknown metric %q", m)
		}
	}
	req := &monitorv1.GetTimeSeriesRequest{ServerId: a.ServerID, Range: tr, Filters: fs, Limit: min(a.Limit, 20), StepSeconds: a.StepSeconds}
	if a.GroupBy != "" {
		if req.GroupBy, err = parseDimension(a.GroupBy); err != nil {
			return nil, err
		}
	}
	res, err := t.analytics.GetTimeSeries(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, apiErr(err)
	}
	series := []map[string]any{}
	for _, s := range res.Msg.GetSeries() {
		points := make([][]any, 0, len(s.GetPoints()))
		for _, p := range s.GetPoints() {
			row := []any{ts(p.GetTime())}
			for _, m := range a.Metrics {
				row = append(row, statValue(p.GetStats(), m))
			}
			points = append(points, row)
		}
		entry := map[string]any{"points": points}
		if a.GroupBy != "" {
			entry["key"] = s.GetKey()
		}
		series = append(series, entry)
	}
	return map[string]any{
		"range": shown, "step_seconds": res.Msg.GetStepSeconds(),
		"columns": append([]string{"time"}, a.Metrics...), "series": series,
	}, nil
}

func (t *tools) getBreakdown(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		queryArgs
		Dimension string `json:"dimension"`
		Limit     uint32 `json:"limit,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	tr, shown, fs, err := a.prepare()
	if err != nil {
		return nil, err
	}
	d, err := parseDimension(a.Dimension)
	if err != nil {
		return nil, err
	}
	if a.Limit == 0 {
		a.Limit = 20
	}
	res, err := t.analytics.GetBreakdown(ctx, connect.NewRequest(&monitorv1.GetBreakdownRequest{ServerId: a.ServerID, Range: tr, Filters: fs, Dimension: d, Limit: min(a.Limit, 100)}))
	if err != nil {
		return nil, apiErr(err)
	}
	rows := []map[string]any{}
	for _, r := range res.Msg.GetRows() {
		row := map[string]any{"key": r.GetKey()}
		for k, v := range statsJSON(r.GetStats()) {
			row[k] = v
		}
		rows = append(rows, row)
	}
	return map[string]any{"range": shown, "dimension": dimensionName(d), "rows": rows}, nil
}

var kindNames = map[monitorv1.CatalogItemKind]string{
	monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_TOOL:     "tool",
	monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_PROMPT:   "prompt",
	monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_RESOURCE: "resource",
}

func (t *tools) getCatalogUsage(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		rangeArgs
		ServerID   string `json:"server_id"`
		UnusedOnly bool   `json:"unused_only,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	q := queryArgs{rangeArgs: a.rangeArgs, ServerID: a.ServerID}
	tr, shown, _, err := q.prepare()
	if err != nil {
		return nil, err
	}
	res, err := t.analytics.GetCatalogUsage(ctx, connect.NewRequest(&monitorv1.GetCatalogUsageRequest{ServerId: a.ServerID, Range: tr}))
	if err != nil {
		return nil, apiErr(err)
	}
	items := []map[string]any{}
	for _, it := range res.Msg.GetItems() {
		calls := it.GetStats().GetCalls()
		if a.UnusedOnly && (!it.GetInCatalog() || calls > 0) {
			continue
		}
		items = append(items, map[string]any{
			"kind": kindNames[it.GetKind()], "name": it.GetName(), "description": it.GetDescription(),
			"in_catalog": it.GetInCatalog(), "calls": calls, "errors": it.GetStats().GetErrors(),
			"p95_ms": round(it.GetStats().GetP95Ms()),
		})
	}
	out := map[string]any{"range": shown, "items": items}
	if res.Msg.GetCatalogTime() != nil {
		out["catalog_time"] = ts(res.Msg.GetCatalogTime())
	} else {
		out["note"] = "The server's SDK has not sent a catalog snapshot; only called items are listed."
	}
	return out, nil
}

func (t *tools) getTransitions(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		rangeArgs
		ServerID string `json:"server_id"`
		Limit    uint32 `json:"limit,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	q := queryArgs{rangeArgs: a.rangeArgs, ServerID: a.ServerID}
	tr, shown, _, err := q.prepare()
	if err != nil {
		return nil, err
	}
	if a.Limit == 0 {
		a.Limit = 30
	}
	res, err := t.analytics.GetToolTransitions(ctx, connect.NewRequest(&monitorv1.GetToolTransitionsRequest{ServerId: a.ServerID, Range: tr, Limit: min(a.Limit, 200)}))
	if err != nil {
		return nil, apiErr(err)
	}
	rows := []map[string]any{}
	for _, tr := range res.Msg.GetTransitions() {
		rows = append(rows, map[string]any{"from": tr.GetFrom(), "to": tr.GetTo(), "count": tr.GetCount()})
	}
	return map[string]any{"range": shown, "transitions": rows}, nil
}

func (t *tools) listEvents(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		queryArgs
		PageSize  uint32 `json:"page_size,omitempty"`
		PageToken string `json:"page_token,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	tr, shown, fs, err := a.prepare()
	if err != nil {
		return nil, err
	}
	if a.PageSize == 0 {
		a.PageSize = 50
	}
	res, err := t.analytics.ListEvents(ctx, connect.NewRequest(&monitorv1.ListEventsRequest{
		ServerId: a.ServerID, Range: tr, Filters: fs, PageSize: min(a.PageSize, 200), PageToken: a.PageToken,
	}))
	if err != nil {
		return nil, apiErr(err)
	}
	events := []map[string]any{}
	for _, e := range res.Msg.GetEvents() {
		// Payloads (arguments_json/result_json) are deliberately not exposed to agents.
		ev := map[string]any{
			"time": ts(e.GetTime()), "method": e.GetMethod(), "status": statusName(e.GetStatus().String()),
			"duration_ms": round(e.GetDurationMs()), "client": e.GetClient().GetName(),
		}
		optional := map[string]string{
			"target": e.GetTarget(), "client_version": e.GetClient().GetVersion(), "error_message": e.GetErrorMessage(),
			"protocol_version": e.GetProtocolVersion(), "session_key": e.GetSessionKey(), "trace_id": e.GetTraceId(),
			"server_version": e.GetServerVersion(),
		}
		for k, v := range optional {
			if v != "" {
				ev[k] = v
			}
		}
		if e.ErrorCode != nil {
			ev["error_code"] = e.GetErrorCode()
		}
		if e.GetClientInferred() {
			ev["client_inferred"] = true // the request did not identify its client; guessed from the User-Agent
		}
		if e.GetClientCapabilitiesKnown() {
			ev["client_capabilities"] = append([]string{}, e.GetClientCapabilities()...)
		}
		for _, f := range e.GetFeedback() {
			fb, _ := ev["feedback"].([]map[string]any)
			item := map[string]any{"rating": f.GetRating()}
			if f.GetReason() != "" {
				item["reason"] = f.GetReason()
			}
			ev["feedback"] = append(fb, item)
		}
		events = append(events, ev)
	}
	out := map[string]any{"range": shown, "events": events}
	if res.Msg.GetNextPageToken() != "" {
		out["next_page_token"] = res.Msg.GetNextPageToken()
	}
	return out, nil
}

// statusName turns CALL_STATUS_TOOL_ERROR into tool_error.
func statusName(enum string) string {
	return strings.ToLower(strings.TrimPrefix(enum, "CALL_STATUS_"))
}
