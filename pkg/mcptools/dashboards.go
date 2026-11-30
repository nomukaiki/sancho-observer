package mcptools

import (
	"context"
	"encoding/json"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
	"github.com/nomukaiki/sancho-observer/pkg/monitor"
)

var widgetTypeNames = map[string]monitorv1.WidgetType{
	"stat":        monitorv1.WidgetType_WIDGET_TYPE_STAT,
	"time_series": monitorv1.WidgetType_WIDGET_TYPE_TIME_SERIES,
	"breakdown":   monitorv1.WidgetType_WIDGET_TYPE_BREAKDOWN,
	"transitions": monitorv1.WidgetType_WIDGET_TYPE_TRANSITIONS,
	"catalog":     monitorv1.WidgetType_WIDGET_TYPE_CATALOG,
	"events":      monitorv1.WidgetType_WIDGET_TYPE_EVENTS,
}

func widgetTypeName(w monitorv1.WidgetType) string {
	for k, v := range widgetTypeNames {
		if v == w {
			return k
		}
	}
	return ""
}

const widgetGuide = `Widget types: "stat" (one number: metric, e.g. calls, error_rate, p95_ms, distinct_clients, tool_calls), ` +
	`"time_series" (line chart of metric, optionally split by dimension), "breakdown" (top values of dimension ranked by metric; dimension required), ` +
	`"transitions" (tool call sequences), "catalog" (tools with usage, incl. never called), "events" (latest requests). ` +
	`width is grid columns out of 12 (default 6). filters narrow any widget, e.g. {"method": ["tools/call"]}.`

func widgetSchema(required bool) obj {
	metrics := append(append([]string{}, seriesMetrics...), "distinct_clients", "distinct_targets", "tool_calls")
	props := obj{
		"type":      enum("Widget type.", sortedKeys(widgetTypeNames)),
		"title":     str("Title shown above the widget."),
		"metric":    enum("Metric for stat, time_series and breakdown widgets (default calls). distinct_* and tool_calls: stat only.", metrics),
		"dimension": enum("breakdown: dimension to rank (required). time_series: optional split.", dimensionList()),
		"filters":   filtersSchema(),
		"limit":     integer("Rows or series shown (0 = default).", 0, 100),
		"width":     integer("Grid columns out of 12 (default 6).", 1, 12),
		"server_id": str("MCP server id, if different from the dashboard's server."),
	}
	if required {
		return object(props, "type")
	}
	return object(props)
}

type widgetArgs struct {
	Type      string              `json:"type"`
	Title     string              `json:"title,omitempty"`
	Metric    string              `json:"metric,omitempty"`
	Dimension string              `json:"dimension,omitempty"`
	Filters   map[string][]string `json:"filters,omitempty"`
	Limit     uint32              `json:"limit,omitempty"`
	Width     uint32              `json:"width,omitempty"`
	ServerID  string              `json:"server_id,omitempty"`
}

func (a *widgetArgs) proto() (*monitorv1.Widget, error) {
	w := &monitorv1.Widget{Title: a.Title, Limit: a.Limit, Width: a.Width, ServerId: a.ServerID}
	p := widgetPatch{Type: &a.Type, Metric: &a.Metric, Dimension: &a.Dimension, Filters: a.Filters}
	if a.Filters == nil {
		p.Filters = map[string][]string{}
	}
	return w, p.apply(w)
}

// widgetPatch changes the fields that are set.
type widgetPatch struct {
	Type      *string             `json:"type,omitempty"`
	Title     *string             `json:"title,omitempty"`
	Metric    *string             `json:"metric,omitempty"`
	Dimension *string             `json:"dimension,omitempty"`
	Filters   map[string][]string `json:"filters,omitempty"`
	Limit     *uint32             `json:"limit,omitempty"`
	Width     *uint32             `json:"width,omitempty"`
	ServerID  *string             `json:"server_id,omitempty"`
}

func (p *widgetPatch) apply(w *monitorv1.Widget) error {
	if p.Type != nil {
		t, ok := widgetTypeNames[*p.Type]
		if !ok {
			return mcp.Errorf("unknown widget type %q; use one of %v", *p.Type, sortedKeys(widgetTypeNames))
		}
		w.Type = t
	}
	if p.Title != nil {
		w.Title = *p.Title
	}
	if p.Metric != nil {
		if *p.Metric == "" {
			w.Metric = monitorv1.Metric_METRIC_UNSPECIFIED
		} else if m, ok := metricNames[*p.Metric]; ok {
			w.Metric = m
		} else {
			return mcp.Errorf("unknown metric %q", *p.Metric)
		}
	}
	if p.Dimension != nil {
		w.Dimension = monitorv1.Dimension_DIMENSION_UNSPECIFIED
		if *p.Dimension != "" {
			d, err := parseDimension(*p.Dimension)
			if err != nil {
				return err
			}
			w.Dimension = d
		}
	}
	if p.Filters != nil {
		fs, err := parseFilters(p.Filters)
		if err != nil {
			return err
		}
		w.Filters = fs
	}
	if p.Limit != nil {
		w.Limit = *p.Limit
	}
	if p.Width != nil {
		w.Width = *p.Width
	}
	if p.ServerID != nil {
		w.ServerId = *p.ServerID
	}
	return nil
}

func widgetJSON(w *monitorv1.Widget) map[string]any {
	out := map[string]any{"id": w.GetId(), "type": widgetTypeName(w.GetType()), "width": w.GetWidth()}
	if w.GetTitle() != "" {
		out["title"] = w.GetTitle()
	}
	if m := metricName(w.GetMetric()); m != "" {
		out["metric"] = m
	}
	if d := dimensionName(w.GetDimension()); d != "" {
		out["dimension"] = d
	}
	if f := filtersMap(w.GetFilters()); f != nil {
		out["filters"] = f
	}
	if w.GetLimit() != 0 {
		out["limit"] = w.GetLimit()
	}
	if w.GetServerId() != "" {
		out["server_id"] = w.GetServerId()
	}
	return out
}

func (t *tools) dashboardURL(id string) string {
	if t.publicURL == "" {
		return ""
	}
	return t.publicURL + "/#/dashboards/" + id
}

func (t *tools) dashboardJSON(d *monitorv1.Dashboard, withWidgets bool) map[string]any {
	out := map[string]any{
		"id": d.GetId(), "name": d.GetName(), "range": formatSpan(d.GetRangeSeconds()),
		"version": d.GetVersion(), "updated": ts(d.GetUpdateTime()),
	}
	if d.GetDescription() != "" {
		out["description"] = d.GetDescription()
	}
	if d.GetServerId() != "" {
		out["server_id"] = d.GetServerId()
	}
	if u := t.dashboardURL(d.GetId()); u != "" {
		out["url"] = u
	}
	if withWidgets {
		ws := []map[string]any{}
		for _, w := range d.GetWidgets() {
			ws = append(ws, widgetJSON(w))
		}
		out["widgets"] = ws
	}
	return out
}

var (
	dashboardIDSchema = str("Dashboard id from list_dashboards.")
	widgetIDSchema    = str("Widget id from get_dashboard.")
	versionSchema     = obj{"type": "integer", "minimum": 0, "description": "Expected dashboard version; the change fails if someone else changed the dashboard since. Omit to apply to the latest version."}
	writeHint         = &mcp.Annotations{ReadOnlyHint: mcp.Bool(false), DestructiveHint: mcp.Bool(false), IdempotentHint: mcp.Bool(false), OpenWorldHint: mcp.Bool(false)}
	updateHint        = &mcp.Annotations{ReadOnlyHint: mcp.Bool(false), DestructiveHint: mcp.Bool(false), IdempotentHint: mcp.Bool(true), OpenWorldHint: mcp.Bool(false)}
	deleteHint        = &mcp.Annotations{ReadOnlyHint: mcp.Bool(false), DestructiveHint: mcp.Bool(true), IdempotentHint: mcp.Bool(true), OpenWorldHint: mcp.Bool(false)}
)

func (t *tools) dashboardTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Name: "list_dashboards", Title: "List dashboards",
			Description: "Lists the dashboards of the Sancho web app (without widgets).",
			InputSchema: object(obj{}), Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.listDashboards,
		},
		{
			Name: "get_dashboard", Title: "Get dashboard",
			Description: "A dashboard with its widgets in display order, its version and its web url.",
			InputSchema: object(obj{"dashboard_id": dashboardIDSchema}, "dashboard_id"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getDashboard,
		},
		{
			Name: "create_dashboard", Title: "Create dashboard",
			Description: "Creates a dashboard in the Sancho web app and returns it with its url. " + widgetGuide,
			InputSchema: object(obj{
				"name":        str("Dashboard name."),
				"description": str("What the dashboard is for."),
				"server_id":   str("Default MCP server for the widgets."),
				"range":       str(`Default time window, e.g. "24h", "7d" (default "24h").`),
				"widgets":     obj{"type": "array", "items": widgetSchema(true), "maxItems": monitor.MaxWidgets},
			}, "name"),
			Annotations: writeHint, Scope: ScopeDashboardsWrite, Handler: t.createDashboard,
		},
		{
			Name: "update_dashboard", Title: "Update dashboard",
			Description: "Changes a dashboard's name, description, default server or range. Passing widgets replaces all widgets (use it to reorder); prefer add_widget/update_widget/remove_widget for single changes.",
			InputSchema: object(obj{
				"dashboard_id": dashboardIDSchema,
				"name":         str("New name."),
				"description":  str("New description."),
				"server_id":    str(`New default MCP server ("" to clear).`),
				"range":        str(`New default time window, e.g. "7d".`),
				"widgets":      obj{"type": "array", "items": widgetSchema(true), "maxItems": monitor.MaxWidgets, "description": "Full replacement widget list, in display order."},
				"version":      versionSchema,
			}, "dashboard_id"),
			Annotations: updateHint, Scope: ScopeDashboardsWrite, Handler: t.updateDashboard,
		},
		{
			Name: "delete_dashboard", Title: "Delete dashboard",
			Description: "Deletes a dashboard permanently. Analytics data is not affected.",
			InputSchema: object(obj{"dashboard_id": dashboardIDSchema}, "dashboard_id"),
			Annotations: deleteHint, Scope: ScopeDashboardsWrite, Handler: t.deleteDashboard,
		},
		{
			Name: "add_widget", Title: "Add widget",
			Description: "Adds a widget to a dashboard. " + widgetGuide,
			InputSchema: object(obj{
				"dashboard_id": dashboardIDSchema,
				"widget":       widgetSchema(true),
				"position":     integer("0-based index to insert at (default: at the end).", 0, monitor.MaxWidgets),
				"version":      versionSchema,
			}, "dashboard_id", "widget"),
			Annotations: writeHint, Scope: ScopeDashboardsWrite, Handler: t.addWidget,
		},
		{
			Name: "update_widget", Title: "Update widget",
			Description: "Changes the given fields of a widget (others are kept) and optionally moves it to position.",
			InputSchema: object(withProps(widgetSchema(false), obj{
				"dashboard_id": dashboardIDSchema,
				"widget_id":    widgetIDSchema,
				"position":     integer("Move the widget to this 0-based index.", 0, monitor.MaxWidgets),
				"version":      versionSchema,
			}), "dashboard_id", "widget_id"),
			Annotations: updateHint, Scope: ScopeDashboardsWrite, Handler: t.updateWidget,
		},
		{
			Name: "remove_widget", Title: "Remove widget",
			Description: "Removes a widget from a dashboard.",
			InputSchema: object(obj{"dashboard_id": dashboardIDSchema, "widget_id": widgetIDSchema, "version": versionSchema}, "dashboard_id", "widget_id"),
			Annotations: deleteHint, Scope: ScopeDashboardsWrite, Handler: t.removeWidget,
		},
	}
}

func withProps(schema obj, extra obj) obj {
	props := obj{}
	for k, v := range schema["properties"].(obj) {
		props[k] = v
	}
	for k, v := range extra {
		props[k] = v
	}
	return props
}

func (t *tools) listDashboards(ctx context.Context, args json.RawMessage) (any, error) {
	if err := decode(args, &struct{}{}); err != nil {
		return nil, err
	}
	res, err := t.dashboards.ListDashboards(ctx, connect.NewRequest(&monitorv1.ListDashboardsRequest{}))
	if err != nil {
		return nil, apiErr(err)
	}
	out := []map[string]any{}
	for _, d := range res.Msg.GetDashboards() {
		out = append(out, t.dashboardJSON(d, false))
	}
	return map[string]any{"dashboards": out}, nil
}

func (t *tools) get(ctx context.Context, id string) (*monitorv1.Dashboard, error) {
	if id == "" {
		return nil, mcp.Errorf("dashboard_id is required; call list_dashboards to find it")
	}
	res, err := t.dashboards.GetDashboard(ctx, connect.NewRequest(&monitorv1.GetDashboardRequest{Id: id}))
	if err != nil {
		return nil, apiErr(err)
	}
	return res.Msg.GetDashboard(), nil
}

func (t *tools) getDashboard(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		DashboardID string `json:"dashboard_id"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	d, err := t.get(ctx, a.DashboardID)
	if err != nil {
		return nil, err
	}
	return t.dashboardJSON(d, true), nil
}

func widgetsFrom(in []widgetArgs) ([]*monitorv1.Widget, error) {
	out := make([]*monitorv1.Widget, 0, len(in))
	for i := range in {
		w, err := in[i].proto()
		if err != nil {
			return nil, mcp.Errorf("widget %d: %s", i, err.Error())
		}
		out = append(out, w)
	}
	return out, nil
}

func rangeSeconds(s string) (uint32, error) {
	if s == "" {
		return 0, nil
	}
	d, err := parseSpan(s)
	if err != nil {
		return 0, err
	}
	return uint32(d.Seconds()), nil
}

func (t *tools) createDashboard(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Name        string       `json:"name"`
		Description string       `json:"description,omitempty"`
		ServerID    string       `json:"server_id,omitempty"`
		Range       string       `json:"range,omitempty"`
		Widgets     []widgetArgs `json:"widgets,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	secs, err := rangeSeconds(a.Range)
	if err != nil {
		return nil, err
	}
	ws, err := widgetsFrom(a.Widgets)
	if err != nil {
		return nil, err
	}
	d := &monitorv1.Dashboard{Name: a.Name, Description: a.Description, ServerId: a.ServerID, RangeSeconds: secs, Widgets: ws}
	if err := monitor.NormalizeDashboard(d); err != nil {
		return nil, apiErr(err)
	}
	res, err := t.dashboards.CreateDashboard(ctx, connect.NewRequest(&monitorv1.CreateDashboardRequest{Dashboard: d}))
	if err != nil {
		return nil, apiErr(err)
	}
	return t.dashboardJSON(res.Msg.GetDashboard(), true), nil
}

// mutate applies change to the latest dashboard and saves it, retrying on concurrent
// updates unless the caller pinned a version.
func (t *tools) mutate(ctx context.Context, id string, version uint64, change func(*monitorv1.Dashboard) error) (any, error) {
	for attempt := 0; ; attempt++ {
		d, err := t.get(ctx, id)
		if err != nil {
			return nil, err
		}
		if version != 0 && d.GetVersion() != version {
			return nil, mcp.Errorf("the dashboard is at version %d, not %d: someone changed it; call get_dashboard and retry", d.GetVersion(), version)
		}
		if err := change(d); err != nil {
			return nil, err
		}
		res, err := t.dashboards.UpdateDashboard(ctx, connect.NewRequest(&monitorv1.UpdateDashboardRequest{Dashboard: d}))
		if connect.CodeOf(err) == connect.CodeAborted && version == 0 && attempt < 2 {
			continue
		}
		if err != nil {
			return nil, apiErr(err)
		}
		return t.dashboardJSON(res.Msg.GetDashboard(), true), nil
	}
}

func (t *tools) updateDashboard(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		DashboardID string        `json:"dashboard_id"`
		Name        *string       `json:"name,omitempty"`
		Description *string       `json:"description,omitempty"`
		ServerID    *string       `json:"server_id,omitempty"`
		Range       *string       `json:"range,omitempty"`
		Widgets     *[]widgetArgs `json:"widgets,omitempty"`
		Version     uint64        `json:"version,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	var ws []*monitorv1.Widget
	if a.Widgets != nil {
		var err error
		if ws, err = widgetsFrom(*a.Widgets); err != nil {
			return nil, err
		}
	}
	return t.mutate(ctx, a.DashboardID, a.Version, func(d *monitorv1.Dashboard) error {
		if a.Name != nil {
			d.Name = *a.Name
		}
		if a.Description != nil {
			d.Description = *a.Description
		}
		if a.ServerID != nil {
			d.ServerId = *a.ServerID
		}
		if a.Range != nil {
			secs, err := rangeSeconds(*a.Range)
			if err != nil {
				return err
			}
			d.RangeSeconds = secs
		}
		if a.Widgets != nil {
			d.Widgets = ws
		}
		return nil
	})
}

func (t *tools) deleteDashboard(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		DashboardID string `json:"dashboard_id"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if a.DashboardID == "" {
		return nil, mcp.Errorf("dashboard_id is required")
	}
	if _, err := t.dashboards.DeleteDashboard(ctx, connect.NewRequest(&monitorv1.DeleteDashboardRequest{Id: a.DashboardID})); err != nil {
		return nil, apiErr(err)
	}
	return map[string]any{"deleted": a.DashboardID}, nil
}

func clampPosition(p *int, n int) int {
	if p == nil || *p > n {
		return n
	}
	if *p < 0 {
		return 0
	}
	return *p
}

func findWidget(d *monitorv1.Dashboard, id string) (int, error) {
	for i, w := range d.GetWidgets() {
		if w.GetId() == id {
			return i, nil
		}
	}
	return -1, mcp.Errorf("widget %q not found on dashboard %q; call get_dashboard for widget ids", id, d.GetId())
}

func (t *tools) addWidget(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		DashboardID string     `json:"dashboard_id"`
		Widget      widgetArgs `json:"widget"`
		Position    *int       `json:"position,omitempty"`
		Version     uint64     `json:"version,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	w, err := a.Widget.proto()
	if err != nil {
		return nil, err
	}
	return t.mutate(ctx, a.DashboardID, a.Version, func(d *monitorv1.Dashboard) error {
		w := cloneWidget(w) // fresh per attempt
		i := clampPosition(a.Position, len(d.Widgets))
		d.Widgets = append(d.Widgets[:i], append([]*monitorv1.Widget{w}, d.Widgets[i:]...)...)
		return nil
	})
}

func cloneWidget(w *monitorv1.Widget) *monitorv1.Widget {
	return proto.Clone(w).(*monitorv1.Widget)
}

func (t *tools) updateWidget(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		widgetPatch
		DashboardID string `json:"dashboard_id"`
		WidgetID    string `json:"widget_id"`
		Position    *int   `json:"position,omitempty"`
		Version     uint64 `json:"version,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	return t.mutate(ctx, a.DashboardID, a.Version, func(d *monitorv1.Dashboard) error {
		i, err := findWidget(d, a.WidgetID)
		if err != nil {
			return err
		}
		w := d.Widgets[i]
		if err := a.apply(w); err != nil {
			return err
		}
		if a.Position != nil {
			d.Widgets = append(d.Widgets[:i], d.Widgets[i+1:]...)
			j := clampPosition(a.Position, len(d.Widgets))
			d.Widgets = append(d.Widgets[:j], append([]*monitorv1.Widget{w}, d.Widgets[j:]...)...)
		}
		return nil
	})
}

func (t *tools) removeWidget(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		DashboardID string `json:"dashboard_id"`
		WidgetID    string `json:"widget_id"`
		Version     uint64 `json:"version,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	return t.mutate(ctx, a.DashboardID, a.Version, func(d *monitorv1.Dashboard) error {
		i, err := findWidget(d, a.WidgetID)
		if err != nil {
			return err
		}
		d.Widgets = append(d.Widgets[:i], d.Widgets[i+1:]...)
		return nil
	})
}
