package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

// Tool usability (ADR 0013): how well agents understand each tool of a server.

func (t *tools) usabilityTools() []mcp.Tool {
	return []mcp.Tool{{
		Name:  "get_tool_usability",
		Title: "Tool usability",
		Description: "How well agents understand each tool of an MCP server, written for agents: invalid-params rate " +
			"(JSON-RPC -32602), how often agents retry a tool or hop to another tool right after it fails, input_required rate, " +
			"result size with a token estimate (p50/p95, bytes / 4), and when a tool's description or input schema changed " +
			"with the metrics before and after. Use it to decide which tool descriptions or schemas to improve, and to check " +
			"whether a change helped. Default range: the last 7 days.",
		InputSchema: object(withRange(obj{
			"server_id":         str("MCP server id (UUID) from list_servers. Default: the server that sent data most recently."),
			"tools":             obj{"type": "array", "items": obj{"type": "string"}, "description": "Only these tools. Default: all."},
			"follow_up_seconds": integer("A call within this many seconds after a failed call counts as a retry or hop (default 60).", 1, 3600),
			"limit":             integer("Tools (default 20, max 100).", 1, 100),
		})),
		Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getToolUsability,
	}}
}

type usabilityRow struct {
	Tool              string   `json:"tool,omitempty"`
	Calls             uint64   `json:"calls"`
	Errors            uint64   `json:"errors"`
	InvalidParams     uint64   `json:"invalid_params"`
	InvalidParamsRate float64  `json:"invalid_params_rate"`
	InputRequired     uint64   `json:"input_required"`
	InputRequiredRate float64  `json:"input_required_rate"`
	FailedInSessions  uint64   `json:"failed_in_sessions"`
	Retries           uint64   `json:"retries"`
	RetriesRecovered  uint64   `json:"retries_recovered"`
	RetryRate         float64  `json:"retry_rate"`
	Hops              uint64   `json:"hops"`
	HopRate           float64  `json:"hop_rate"`
	ResultBytesP50    float64  `json:"result_bytes_p50"`
	ResultBytesP95    float64  `json:"result_bytes_p95"`
	ResultTokensP50   float64  `json:"result_tokens_p50"`
	ResultTokensP95   float64  `json:"result_tokens_p95"`
	Flags             []string `json:"flags,omitempty"` // kind:severity
}

func usabilityRowOf(u *monitorv1.ToolUsability) usabilityRow {
	r := usabilityRow{
		Tool: u.GetTool(), Calls: u.GetCalls(), Errors: u.GetErrors(),
		InvalidParams: u.GetInvalidParams(), InvalidParamsRate: rate(u.GetInvalidParamsRate()),
		InputRequired: u.GetInputRequired(), InputRequiredRate: rate(u.GetInputRequiredRate()),
		FailedInSessions: u.GetFailedInSessions(), Retries: u.GetRetries(), RetriesRecovered: u.GetRetriesRecovered(),
		RetryRate: rate(u.GetRetryRate()), Hops: u.GetHops(), HopRate: rate(u.GetHopRate()),
		ResultBytesP50: round(u.GetResponseBytesP50()), ResultBytesP95: round(u.GetResponseBytesP95()),
		ResultTokensP50: u.GetResponseTokensP50(), ResultTokensP95: u.GetResponseTokensP95(),
	}
	for _, f := range u.GetFlags() {
		r.Flags = append(r.Flags, f.GetKind()+":"+f.GetSeverity())
	}
	return r
}

type changeRow struct {
	Tool              string            `json:"tool"`
	Time              string            `json:"time"`
	Changed           []string          `json:"changed"`
	DescriptionBefore string            `json:"description_before,omitempty"`
	DescriptionAfter  string            `json:"description_after,omitempty"`
	InputSchemaBefore string            `json:"input_schema_before,omitempty"`
	InputSchemaAfter  string            `json:"input_schema_after,omitempty"`
	BeforeRange       map[string]string `json:"before_range,omitempty"`
	AfterRange        map[string]string `json:"after_range,omitempty"`
	Before            *usabilityRow     `json:"before,omitempty"`
	After             *usabilityRow     `json:"after,omitempty"`
}

const maxSchemaShown = 2000

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func changeRowOf(c *monitorv1.ToolChange) changeRow {
	r := changeRow{Tool: c.GetTool(), Time: ts(c.GetTime()), Changed: c.GetChanged(),
		DescriptionBefore: c.GetDescriptionBefore(), DescriptionAfter: c.GetDescriptionAfter(),
		InputSchemaBefore: clip(c.GetInputSchemaBefore(), maxSchemaShown), InputSchemaAfter: clip(c.GetInputSchemaAfter(), maxSchemaShown)}
	if c.GetBefore() != nil && c.GetAfter() != nil {
		b, a := usabilityRowOf(c.GetBefore()), usabilityRowOf(c.GetAfter())
		r.Before, r.After = &b, &a
		r.BeforeRange, r.AfterRange = shownRange(c.GetBeforeRange()), shownRange(c.GetAfterRange())
	}
	return r
}

// usabilityFindingMessage explains a flag of the monitor API in one sentence.
func usabilityFindingMessage(u *monitorv1.ToolUsability, kind string, followUp uint32, hops []*monitorv1.ToolHop) string {
	n := u.GetTool()
	switch kind {
	case "invalid_params":
		return fmt.Sprintf("%s: %s of %s calls are rejected as invalid params (-32602); agents misread its input schema or description.",
			n, pct(u.GetInvalidParamsRate()), num(u.GetCalls()))
	case "retries":
		return fmt.Sprintf("%s: after it fails, agents call it again within %d s in %s of cases (%s retries, %s succeeded).",
			n, followUp, pct(u.GetRetryRate()), num(u.GetRetries()), num(u.GetRetriesRecovered()))
	case "wrong_tool_hops":
		msg := fmt.Sprintf("%s: after it fails, agents switch to another tool in %s of cases", n, pct(u.GetHopRate()))
		for _, h := range hops {
			if h.GetFrom() == n {
				return msg + fmt.Sprintf(", most often %s (%s×).", h.GetTo(), num(h.GetCount()))
			}
		}
		return msg + "."
	case "input_required":
		return fmt.Sprintf("%s: %s of calls end with input_required.", n, pct(u.GetInputRequiredRate()))
	case "large_results":
		return fmt.Sprintf("%s: large results, p95 ≈ %s tokens (%s bytes) per call.", n, num(uint64(u.GetResponseTokensP95())), num(uint64(u.GetResponseBytesP95())))
	}
	return n + ": " + kind
}

// usabilityFindings turns the flags of a usability response into findings, most severe first.
func usabilityFindings(res *monitorv1.GetToolUsabilityResponse) []finding {
	var out []finding
	for _, u := range res.GetTools() {
		for _, f := range u.GetFlags() {
			out = append(out, finding{Severity: f.GetSeverity(), Kind: "usability_" + f.GetKind(), Tool: u.GetTool(),
				Message: usabilityFindingMessage(u, f.GetKind(), res.GetFollowUpSeconds(), res.GetHops())})
		}
	}
	slices.SortStableFunc(out, func(a, b finding) int { return severityRank[a.Severity] - severityRank[b.Severity] })
	return out
}

func (t *tools) usability(ctx context.Context, serverID string, tr *monitorv1.TimeRange, tools []string, followUp, limit uint32) (*monitorv1.GetToolUsabilityResponse, error) {
	res, err := t.analytics.GetToolUsability(ctx, connect.NewRequest(&monitorv1.GetToolUsabilityRequest{
		ServerId: serverID, Range: tr, Tools: tools, FollowUpSeconds: followUp, Limit: limit}))
	if err != nil {
		return nil, apiErr(err)
	}
	return res.Msg, nil
}

func (t *tools) getToolUsability(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		serverRangeArgs
		Tools           []string `json:"tools,omitempty"`
		FollowUpSeconds uint32   `json:"follow_up_seconds,omitempty"`
		Limit           uint32   `json:"limit,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if a.Last == "" && a.Start == "" {
		a.Last = "7d"
	}
	tr, shown, err := a.resolve(time.Now())
	if err != nil {
		return nil, err
	}
	if a.Limit == 0 {
		a.Limit = 20
	}
	srv, _, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	res, err := t.usability(ctx, srv.ID, tr, a.Tools, a.FollowUpSeconds, min(a.Limit, 100))
	if err != nil {
		return nil, err
	}
	label := "the last " + a.Last
	if a.Last == "" {
		label = shown["start"] + " – " + shown["end"]
	}

	var b strings.Builder
	tot := res.GetTotal()
	fmt.Fprintf(&b, "%s tool usability over %s: %s tool calls, %s invalid params (%s), %s input_required.\n",
		srv.Name, label, num(tot.GetCalls()), num(tot.GetInvalidParams()), pct(tot.GetInvalidParamsRate()), pct(tot.GetInputRequiredRate()))
	if tot.GetFailedInSessions() > 0 {
		fmt.Fprintf(&b, "After a failed call agents retried the same tool within %d s in %s of cases and switched to another tool in %s.\n",
			res.GetFollowUpSeconds(), pct(tot.GetRetryRate()), pct(tot.GetHopRate()))
	}
	fs := usabilityFindings(res)
	if len(fs) == 0 {
		b.WriteString("No usability findings (tools need at least 20 calls, or 10 failures in sessions for retries and hops).\n")
	} else {
		b.WriteString("Findings:\n")
		for _, f := range fs {
			fmt.Fprintf(&b, "- [%s] %s\n", f.Severity, f.Message)
		}
	}
	changes := make([]changeRow, 0, len(res.GetChanges()))
	for i, c := range res.GetChanges() {
		cr := changeRowOf(c)
		changes = append(changes, cr)
		if i == 0 {
			b.WriteString("Tool definition changes (newest first):\n")
		}
		if i < 5 {
			fmt.Fprintf(&b, "- %s %s: %s", cr.Time, cr.Tool, strings.Join(cr.Changed, ", "))
			if cr.Before != nil {
				fmt.Fprintf(&b, "; invalid params %s → %s, retries %s → %s, calls %s → %s",
					pct(cr.Before.InvalidParamsRate), pct(cr.After.InvalidParamsRate),
					pct(cr.Before.RetryRate), pct(cr.After.RetryRate), num(cr.Before.Calls), num(cr.After.Calls))
			}
			b.WriteString("\n")
		}
	}
	if n := len(changes) - 5; n > 0 {
		fmt.Fprintf(&b, "%d more changes are in structuredContent.\n", n)
	}
	rows := make([]usabilityRow, 0, len(res.GetTools()))
	for _, u := range res.GetTools() {
		rows = append(rows, usabilityRowOf(u))
	}
	hops := make([]hopRow, 0, len(res.GetHops()))
	for _, h := range res.GetHops() {
		hops = append(hops, hopRow{From: h.GetFrom(), To: h.GetTo(), Count: h.GetCount()})
	}
	if srv.URL != "" {
		b.WriteString("Web: " + strings.TrimSuffix(srv.URL, "/overview") + "/usability\n")
	}
	return &mcp.Result{Text: strings.TrimSpace(b.String()), Structured: map[string]any{
		"server": srv, "range": shown, "follow_up_seconds": res.GetFollowUpSeconds(),
		"total": usabilityRowOf(tot), "tools": rows, "findings": fs, "hops_after_errors": hops, "changes": changes,
	}}, nil
}

// hopRow is a hop after an error in structured content.
type hopRow struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Count uint64 `json:"count"`
}
