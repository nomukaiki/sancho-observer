package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

// Session outcomes (ADR 0014): whether agents get through their sessions cleanly, struggle
// or give up right after a failure.

// Thresholds for session findings in get_health_report. Shares are of ended sessions.
const (
	minSessionsForFinding = 20
	warnAbandonedShare    = 0.15
	critAbandonedShare    = 0.35
	warnStrugglingShare   = 0.20
)

var outcomeNames = map[monitorv1.SessionOutcome]string{
	monitorv1.SessionOutcome_SESSION_OUTCOME_CLEAN:      "clean",
	monitorv1.SessionOutcome_SESSION_OUTCOME_STRUGGLING: "struggling",
	monitorv1.SessionOutcome_SESSION_OUTCOME_ABANDONED:  "abandoned",
	monitorv1.SessionOutcome_SESSION_OUTCOME_ONGOING:    "ongoing",
}

var keyKindNames = map[monitorv1.SessionKeyKind]string{
	monitorv1.SessionKeyKind_SESSION_KEY_KIND_SESSION_KEY: "session",
	monitorv1.SessionKeyKind_SESSION_KEY_KIND_TRACE:       "trace",
	monitorv1.SessionKeyKind_SESSION_KEY_KIND_INSTANCE:    "instance",
}

func signalName(s monitorv1.SessionSignal) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "SESSION_SIGNAL_"))
}

func (t *tools) sessionTools() []mcp.Tool {
	return []mcp.Tool{{
		Name:  "get_session_outcomes",
		Title: "Session outcomes",
		Description: "How agent sessions end, as a proxy for agent satisfaction: clean (no failures, or recovered), " +
			"struggling (a tool failed 3+ times, the same tool 8+ times in a row, or 20+ calls for at most 2 tools) and " +
			"abandoned (the session ended right after a failure, timeout or cancellation). Sessions group calls by session key, " +
			"else trace id, else stdio server instance, split after 30 idle minutes. Returns the mix, calls and duration per session, " +
			"the tools that most often end abandoned sessions, per-client outcomes and example sessions with links to their events.",
		InputSchema: object(withRange(obj{
			"server_id":    str("MCP server id (UUID) from list_servers. Default: the server that sent data most recently."),
			"client":       str("Only sessions of this client name."),
			"outcome":      enum("Example sessions of this outcome only. Default: abandoned and struggling.", []string{"clean", "struggling", "abandoned", "ongoing"}),
			"tool":         str("Example sessions that called this tool only."),
			"idle_minutes": integer("Idle window that ends a session (default 30).", 1, 1440),
			"examples":     integer("Example sessions (default 5, max 20).", 0, 20),
		})),
		Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getSessionOutcomes,
	}}
}

type outcomeShares struct {
	Sessions   uint64 `json:"sessions"`
	Clean      uint64 `json:"clean"`
	Struggling uint64 `json:"struggling"`
	Abandoned  uint64 `json:"abandoned"`
	Ongoing    uint64 `json:"ongoing"`
	// Shares of ended (not ongoing) sessions.
	CleanShare      float64 `json:"clean_share"`
	StrugglingShare float64 `json:"struggling_share"`
	AbandonedShare  float64 `json:"abandoned_share"`
}

func sharesOf(c *monitorv1.SessionOutcomeCounts) outcomeShares {
	s := outcomeShares{Sessions: c.GetSessions(), Clean: c.GetClean(), Struggling: c.GetStruggling(), Abandoned: c.GetAbandoned(), Ongoing: c.GetOngoing()}
	if ended := float64(s.Sessions - s.Ongoing); ended > 0 {
		s.CleanShare, s.StrugglingShare, s.AbandonedShare = rate(float64(s.Clean)/ended), rate(float64(s.Struggling)/ended), rate(float64(s.Abandoned)/ended)
	}
	return s
}

func (s outcomeShares) ended() uint64 { return s.Sessions - s.Ongoing }

// sessionURL links to a session's events in the web app.
func (t *tools) sessionURL(serverID string, ref *monitorv1.SessionRef) string {
	if t.publicURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/#/servers/%s/sessions/%s/%s/%d/%d", t.publicURL, serverID, keyKindNames[ref.GetKind()],
		url.PathEscape(ref.GetKey()), ref.GetStart().AsTime().UnixMilli(), ref.GetEnd().AsTime().UnixMilli())
}

func (t *tools) sessionExample(serverID string, s *monitorv1.SessionSummary) map[string]any {
	ex := map[string]any{
		"outcome": outcomeNames[s.GetOutcome()], "key_kind": keyKindNames[s.GetRef().GetKind()], "key": s.GetRef().GetKey(),
		"start": ts(s.GetRef().GetStart()), "end": ts(s.GetRef().GetEnd()), "calls": s.GetCalls(), "failures": s.GetFailures(),
		"distinct_tools": s.GetDistinctTools(), "duration_ms": round(s.GetDurationMs()), "client": s.GetClient().GetName(),
		"last_tool": s.GetLastTool(), "last_status": statusName(s.GetLastStatus().String()),
	}
	var sig []string
	for _, x := range s.GetSignals() {
		sig = append(sig, signalName(x))
	}
	if len(sig) > 0 {
		ex["signals"] = sig
	}
	if s.GetStruggleTool() != "" {
		ex["struggle_tool"] = s.GetStruggleTool()
	}
	if u := t.sessionURL(serverID, s.GetRef()); u != "" {
		ex["url"] = u
	}
	return ex
}

func (t *tools) getSessionOutcomes(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		serverRangeArgs
		Client      string `json:"client,omitempty"`
		Outcome     string `json:"outcome,omitempty"`
		Tool        string `json:"tool,omitempty"`
		IdleMinutes uint32 `json:"idle_minutes,omitempty"`
		Examples    *int   `json:"examples,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	tr, shown, err := a.resolve(time.Now())
	if err != nil {
		return nil, err
	}
	var outcomes []monitorv1.SessionOutcome
	if a.Outcome != "" {
		o, ok := monitorv1.SessionOutcome_value["SESSION_OUTCOME_"+strings.ToUpper(a.Outcome)]
		if !ok || o == 0 {
			return nil, mcp.Errorf("unknown outcome %q", a.Outcome)
		}
		outcomes = []monitorv1.SessionOutcome{monitorv1.SessionOutcome(o)}
	} else {
		outcomes = []monitorv1.SessionOutcome{monitorv1.SessionOutcome_SESSION_OUTCOME_ABANDONED, monitorv1.SessionOutcome_SESSION_OUTCOME_STRUGGLING}
	}
	examples := 5
	if a.Examples != nil {
		examples = min(max(*a.Examples, 0), 20)
	}
	var fs []*monitorv1.Filter
	if a.Client != "" {
		fs = []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_CLIENT_NAME, Values: []string{a.Client}}}
	}
	srv, _, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	idle := min(a.IdleMinutes, 1440) * 60
	var out *monitorv1.GetSessionOutcomesResponse
	var list *monitorv1.ListSessionsResponse
	err = parallel(
		func() error {
			res, err := t.analytics.GetSessionOutcomes(ctx, connect.NewRequest(&monitorv1.GetSessionOutcomesRequest{
				ServerId: srv.ID, Range: tr, Filters: fs, Limit: 10, IdleSeconds: idle}))
			if err != nil {
				return apiErr(err)
			}
			out = res.Msg
			return nil
		},
		func() error {
			if examples == 0 {
				list = &monitorv1.ListSessionsResponse{}
				return nil
			}
			res, err := t.analytics.ListSessions(ctx, connect.NewRequest(&monitorv1.ListSessionsRequest{
				ServerId: srv.ID, Range: tr, Filters: fs, Outcomes: outcomes, Tool: a.Tool, Limit: uint32(examples), IdleSeconds: idle}))
			if err != nil {
				return apiErr(err)
			}
			list = res.Msg
			return nil
		},
	)
	if err != nil {
		return nil, err
	}

	tot := out.GetTotals()
	shares := sharesOf(tot.GetOutcomes())
	var tools []map[string]any
	for _, r := range out.GetByTool() {
		tools = append(tools, map[string]any{
			"tool": r.GetTool(), "sessions": r.GetSessions(), "ended_abandoned": r.GetEnded().GetAbandoned(),
			"ended_sessions": r.GetEnded().GetSessions(), "struggled": r.GetStruggled(),
		})
	}
	var clients []map[string]any
	for _, r := range out.GetByClient() {
		clients = append(clients, map[string]any{"client": r.GetKey(), "outcomes": sharesOf(r.GetStats().GetOutcomes()),
			"avg_calls": round(r.GetStats().GetAvgCalls())})
	}
	var series [][]any
	for _, b := range out.GetSeries() {
		o := b.GetOutcomes()
		series = append(series, []any{ts(b.GetTime()), o.GetClean(), o.GetStruggling(), o.GetAbandoned(), o.GetOngoing()})
	}
	var exs []map[string]any
	for _, s := range list.GetSessions() {
		exs = append(exs, t.sessionExample(srv.ID, s))
	}
	structured := map[string]any{
		"server": srv, "range": shown, "idle_minutes": out.GetIdleSeconds() / 60, "outcomes": shares,
		"calls_per_session":       map[string]any{"avg": round(tot.GetAvgCalls()), "p50": tot.GetP50Calls(), "p95": tot.GetP95Calls()},
		"duration_ms_per_session": map[string]any{"avg": round(tot.GetAvgDurationMs()), "p50": round(tot.GetP50DurationMs()), "p95": round(tot.GetP95DurationMs())},
		"tools":                   tools, "clients": clients,
		"series":   map[string]any{"step_seconds": out.GetStepSeconds(), "columns": []string{"time", "clean", "struggling", "abandoned", "ongoing"}, "points": series},
		"examples": exs, "examples_total": list.GetTotal(), "ungrouped_calls": out.GetUngroupedCalls(), "truncated": out.GetTruncated() || list.GetTruncated(),
	}

	var b strings.Builder
	subject := srv.Name
	if a.Client != "" {
		subject += " / " + a.Client
	}
	if shares.Sessions == 0 {
		fmt.Fprintf(&b, "%s: no sessions between %s and %s.", subject, shown["start"], shown["end"])
		if out.GetUngroupedCalls() > 0 {
			fmt.Fprintf(&b, " %s calls had no session key, trace id or stdio instance to group them by.", num(out.GetUngroupedCalls()))
		}
		return &mcp.Result{Text: b.String(), Structured: structured}, nil
	}
	fmt.Fprintf(&b, "%s: %s sessions (%s ongoing). Of the ended ones %s clean, %s struggling, %s abandoned.\n",
		subject, num(shares.Sessions), num(shares.Ongoing), pct(shares.CleanShare), pct(shares.StrugglingShare), pct(shares.AbandonedShare))
	fmt.Fprintf(&b, "Per session: %.1f calls on average (p95 %d), duration p50 %s, p95 %s.\n",
		tot.GetAvgCalls(), tot.GetP95Calls(), ms(tot.GetP50DurationMs()), ms(tot.GetP95DurationMs()))
	var ending []string
	for _, r := range out.GetByTool() {
		if r.GetEnded().GetAbandoned() > 0 && len(ending) < 3 {
			ending = append(ending, fmt.Sprintf("%s (%s)", r.GetTool(), num(r.GetEnded().GetAbandoned())))
		}
	}
	if len(ending) > 0 {
		b.WriteString("Abandoned sessions most often end after: " + strings.Join(ending, ", ") + ".\n")
	}
	if len(exs) > 0 {
		fmt.Fprintf(&b, "%d example sessions (of %s) are in structuredContent", len(exs), num(list.GetTotal()))
		if t.publicURL != "" {
			b.WriteString(" with links to their events")
		}
		b.WriteString(".\n")
	}
	if n := out.GetUngroupedCalls(); n > 0 {
		fmt.Fprintf(&b, "%s calls could not be grouped into sessions (no session key, trace id or stdio instance).\n", num(n))
	}
	if out.GetTruncated() {
		b.WriteString("The range has too many calls to analyse at once; narrow it for complete numbers.\n")
	}
	return &mcp.Result{Text: strings.TrimSpace(b.String()), Structured: structured}, nil
}

// sessionHeadline is the session part of the health report.
type sessionHeadline struct {
	outcomeShares
	AvgCalls   float64 `json:"avg_calls"`
	EndingTool string  `json:"top_abandoning_tool,omitempty"`
	Struggle   string  `json:"top_struggle_tool,omitempty"`
	Ungrouped  uint64  `json:"ungrouped_calls,omitempty"`
}

// addSessionFindings adds the session outcome of the period to a health report. It is
// optional: the report stands without it (for example on an engine without session data),
// so errors are ignored.
func (t *tools) addSessionFindings(ctx context.Context, rep *healthReport, tr *monitorv1.TimeRange) {
	res, err := t.analytics.GetSessionOutcomes(ctx, connect.NewRequest(&monitorv1.GetSessionOutcomesRequest{ServerId: rep.Server.ID, Range: tr, Limit: 5}))
	if err != nil || res.Msg.GetTotals().GetOutcomes().GetSessions() == 0 {
		return
	}
	m := res.Msg
	h := &sessionHeadline{outcomeShares: sharesOf(m.GetTotals().GetOutcomes()), AvgCalls: round(m.GetTotals().GetAvgCalls()), Ungrouped: m.GetUngroupedCalls()}
	var topStruggle uint64
	for _, r := range m.GetByTool() {
		if h.EndingTool == "" && r.GetEnded().GetAbandoned() > 0 {
			h.EndingTool = r.GetTool()
		}
		if r.GetStruggled() > topStruggle {
			h.Struggle, topStruggle = r.GetTool(), r.GetStruggled()
		}
	}
	rep.Sessions = h
	rep.Findings = append(rep.Findings, sessionFindings(h)...)
	sort.SliceStable(rep.Findings, func(i, j int) bool {
		return severityRank[rep.Findings[i].Severity] < severityRank[rep.Findings[j].Severity]
	})
	rep.Status = status(rep.Headline, rep.Findings)
	rep.NextSteps = nextSteps(rep)
}

func sessionFindings(h *sessionHeadline) []finding {
	if h.ended() < minSessionsForFinding {
		return nil
	}
	var out []finding
	if h.AbandonedShare >= warnAbandonedShare {
		sev := "warning"
		if h.AbandonedShare >= critAbandonedShare {
			sev = "critical"
		}
		msg := fmt.Sprintf("%s of %s sessions were abandoned right after a failure", pct(h.AbandonedShare), num(h.ended()))
		if h.EndingTool != "" {
			msg += ", most often after " + h.EndingTool
		}
		out = append(out, finding{Severity: sev, Kind: "abandoned_sessions", Tool: h.EndingTool, Message: msg + ".", Current: h.AbandonedShare})
	}
	if h.StrugglingShare >= warnStrugglingShare {
		msg := fmt.Sprintf("%s of %s sessions struggled (repeated failures, loops or many calls for few tools)", pct(h.StrugglingShare), num(h.ended()))
		if h.Struggle != "" {
			msg += ", most often with " + h.Struggle
		}
		out = append(out, finding{Severity: "warning", Kind: "struggling_sessions", Tool: h.Struggle, Message: msg + ".", Current: h.StrugglingShare})
	}
	return out
}
