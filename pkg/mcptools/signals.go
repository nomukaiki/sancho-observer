package mcptools

import (
	"context"
	"encoding/json"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

// Client capabilities and feedback (ADR 0015).
func (t *tools) signalTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Name:  "get_client_capabilities",
			Title: "Get client capabilities",
			Description: "Which optional MCP features the server's clients support, as the share of requests whose client declared each capability: " +
				"elicitation (elicitation.form, elicitation.url), sampling, roots, tasks, MCP Apps UI (extensions.io.modelcontextprotocol/ui) and others. " +
				"Shares are of the requests whose capabilities are known (known_requests); use it before relying on a feature.",
			InputSchema: object(withRange(obj{
				"server_id": serverIDSchema,
				"filters":   filtersSchema(),
				"limit":     integer("Capabilities (default 30, max 100).", 1, 100),
			}), "server_id"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getClientCapabilities,
		},
		{
			Name:  "get_feedback",
			Title: "Get result feedback",
			Description: "Outcome feedback the MCP server reported on its calls (positive / negative ratings from the server's own users or UI): " +
				"per tool the feedback count, the share of calls rated and the positive share, plus the most recent feedback with reasons.",
			InputSchema: object(withRange(obj{
				"server_id": serverIDSchema,
				"tool":      str("Only this tool (or prompt / resource)."),
				"rating":    enum("Only recent feedback with this rating.", []string{"positive", "negative"}),
				"recent":    integer("Recent feedback items to include (default 10, max 50).", 0, 50),
				"source": enum(`Only feedback from this source: "sdk_api" (the server's code or its own view; built-in ratings from a view carry attributes source "view"), `+
					`"agent_tool" (the model, through the feedback or rating tool), "agent_follow_up", "agent_debrief".`,
					[]string{"sdk_api", "agent_tool", "agent_follow_up", "agent_debrief"}),
			}), "server_id"),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getFeedback,
		},
	}
}

func (t *tools) getClientCapabilities(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		queryArgs
		Limit uint32 `json:"limit,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	tr, shown, fs, err := a.prepare()
	if err != nil {
		return nil, err
	}
	if a.Limit == 0 {
		a.Limit = 30
	}
	res, err := t.signals.GetClientCapabilities(ctx, connect.NewRequest(&monitorv1.GetClientCapabilitiesRequest{
		ServerId: a.ServerID, Range: tr, Filters: fs, Limit: min(a.Limit, 100),
	}))
	if err != nil {
		return nil, apiErr(err)
	}
	m := res.Msg
	rows := []map[string]any{}
	for _, r := range m.GetRows() {
		rows = append(rows, map[string]any{
			"capability": r.GetCapability(), "requests": r.GetCalls(), "share": round(r.GetShare()),
			"clients": r.GetClients(), "top_clients": r.GetTopClients(),
		})
	}
	out := map[string]any{"range": shown, "requests": m.GetTotalCalls(), "known_requests": m.GetKnownCalls(), "capabilities": rows}
	if m.GetKnownCalls() == 0 {
		out["note"] = "No request in the range carried client capabilities: the server's Sancho SDK may predate them, or its clients send them only in initialize over stateless HTTP."
	}
	return out, nil
}

func (t *tools) getFeedback(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		rangeArgs
		ServerID string  `json:"server_id"`
		Tool     string  `json:"tool,omitempty"`
		Rating   string  `json:"rating,omitempty"`
		Recent   *uint32 `json:"recent,omitempty"`
		Source   string  `json:"source,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if a.Rating != "" && a.Rating != "positive" && a.Rating != "negative" {
		return nil, mcp.Errorf(`rating must be "positive" or "negative"`)
	}
	q := queryArgs{rangeArgs: a.rangeArgs, ServerID: a.ServerID}
	tr, shown, _, err := q.prepare()
	if err != nil {
		return nil, err
	}
	var targets []string
	if a.Tool != "" {
		targets = []string{a.Tool}
	}
	sum, err := t.signals.GetFeedbackSummary(ctx, connect.NewRequest(&monitorv1.GetFeedbackSummaryRequest{ServerId: a.ServerID, Range: tr, Targets: targets, Source: a.Source}))
	if err != nil {
		return nil, apiErr(err)
	}
	row := func(r *monitorv1.FeedbackSummaryRow) map[string]any {
		return map[string]any{
			"feedback": r.GetFeedback(), "positive": r.GetPositive(), "negative": r.GetNegative(),
			"calls": r.GetCalls(), "rated_calls": r.GetRatedCalls(),
			"feedback_rate": round(r.GetFeedbackRate()), "positive_share": round(r.GetPositiveShare()),
		}
	}
	tools := []map[string]any{}
	for _, r := range sum.Msg.GetRows() {
		x := row(r)
		x["tool"] = r.GetTarget()
		tools = append(tools, x)
	}
	out := map[string]any{"range": shown, "total": row(sum.Msg.GetTotal()), "tools": tools}
	n := uint32(10)
	if a.Recent != nil {
		n = min(*a.Recent, 50)
	}
	if n > 0 && sum.Msg.GetTotal().GetFeedback() > 0 {
		list, err := t.signals.ListFeedback(ctx, connect.NewRequest(&monitorv1.ListFeedbackRequest{
			ServerId: a.ServerID, Range: tr, Target: a.Tool, Rating: a.Rating, PageSize: n, Source: a.Source,
		}))
		if err != nil {
			return nil, apiErr(err)
		}
		recent := []map[string]any{}
		for _, f := range list.Msg.GetFeedback() {
			item := map[string]any{"time": ts(f.GetTime()), "rating": f.GetRating(), "tool": f.GetTarget()}
			if f.GetReason() != "" {
				item["reason"] = f.GetReason()
			}
			if f.GetEventId() != "" {
				item["event_id"] = f.GetEventId()
			}
			if src := f.GetSource(); src != "" {
				item["source"] = src
			}
			if attrs := f.GetAttributes(); len(attrs) > 0 {
				item["attributes"] = attrs
			}
			recent = append(recent, item)
		}
		out["recent"] = recent
	}
	if sum.Msg.GetTotal().GetFeedback() == 0 {
		out["note"] = "No feedback in the range. Servers report it with the Sancho SDK's feedback call (see the SDK README)."
	}
	return out, nil
}
