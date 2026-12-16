package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/eventmodel"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

// Agent-oriented tools: they compare periods and turn the numbers into findings with
// severities and a short plain-text summary, so an agent can answer "is my server OK?" in
// one call instead of stitching several queries together. The model reads the summary
// (mcp.Result.Text); the full data is in structuredContent.

// Thresholds for findings. Rates are fractions.
const (
	minCallsForFinding = 20   // tools with fewer calls are too noisy to judge
	warnErrorRate      = 0.05 // overall or per tool
	critErrorRate      = 0.25
	toolWarnErrorRate  = 0.10
	slowerFactor       = 1.5 // p95 at least 1.5× the baseline …
	slowerMinDeltaMs   = 100 // … and at least 100 ms slower
)

func (t *tools) insightTools() []mcp.Tool {
	optServer := str("MCP server id (UUID) from list_servers. Default: the server that sent data most recently.")
	return []mcp.Tool{
		{
			Name:  "get_health_report",
			Title: "Health report",
			Description: "One-call health check of an MCP server, written for agents: status (healthy, degraded, failing, idle), " +
				"headline numbers compared with the previous period of the same length, and ranked findings " +
				"(failing or slower tools, error-rate jumps, traffic drops, new or vanished tools, unused catalog items, " +
				"agent sessions abandoned after failures or struggling) " +
				"with suggested next calls. Start here when asked whether a server works or what changed.",
			InputSchema: object(withRange(obj{"server_id": optServer})),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getHealthReport,
		},
		{
			Name:  "compare_periods",
			Title: "Compare two periods",
			Description: "Compares a period with a baseline per dimension value (default per tool): calls, error rate and p95 latency " +
				"before and after, with flags such as error_rate_up, slower, new, gone, traffic_up and traffic_down. " +
				"Use it to judge a release: set start to the release time, or give baseline_start/baseline_end. " +
				"The baseline defaults to the period of the same length just before.",
			InputSchema: object(withRange(obj{
				"server_id":      optServer,
				"dimension":      enum(`Compare per value of this dimension. Default "tool" (tool calls only).`, dimensionList()),
				"baseline_start": str("Baseline start, RFC 3339. Default: the period just before."),
				"baseline_end":   str("Baseline end, RFC 3339. Default: the start of the compared period."),
				"limit":          integer("Rows (default 20, max 100).", 1, 100),
				"filters":        filtersSchema(),
			})),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.comparePeriods,
		},
		{
			Name:  "investigate_errors",
			Title: "Investigate errors",
			Description: "Groups recent failed requests (tool errors, protocol errors, timeouts) into distinct problems: " +
				"tool, status, error code and a normalized message pattern, with counts, first/last seen and affected clients. " +
				"Use it to explain why a server or a tool fails. Arguments and results are never returned.",
			InputSchema: object(withRange(obj{
				"server_id": optServer,
				"tool":      str("Only this tool (or prompt/resource) name."),
				"limit":     integer("Problem groups (default 10, max 50).", 1, 50),
			})),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.investigateErrors,
		},
	}
}

// Server resolution.

type serverRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url,omitempty"` // web app page
}

// resolveServer returns the server with id, or when id is empty the one that sent data
// most recently. others lists the names of the other servers (for the summary).
func (t *tools) resolveServer(ctx context.Context, id string) (serverRef, []string, error) {
	res, err := t.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
	if err != nil {
		return serverRef{}, nil, apiErr(err)
	}
	ss := res.Msg.GetServers()
	var pick *monitorv1.McpServer
	if id != "" {
		for _, s := range ss {
			if s.GetId() == id {
				pick = s
			}
		}
		if pick == nil {
			return serverRef{}, nil, mcp.Errorf("not_found: no MCP server %q in this organization; call list_servers", id)
		}
	} else {
		if len(ss) == 0 {
			return serverRef{}, nil, mcp.Errorf("no MCP servers are registered yet; use register_server to connect one")
		}
		for _, s := range ss {
			if pick == nil || s.GetLastEventTime().AsTime().After(pick.GetLastEventTime().AsTime()) {
				pick = s
			}
		}
	}
	var others []string
	for _, s := range ss {
		if s != pick {
			others = append(others, s.GetName())
		}
	}
	ref := serverRef{ID: pick.GetId(), Name: pick.GetName()}
	if t.publicURL != "" {
		ref.URL = t.publicURL + "/#/servers/" + ref.ID + "/overview"
	}
	return ref, others, nil
}

// Periods.

type period struct {
	cur, prev           *monitorv1.TimeRange
	curShown, prevShown map[string]string
	label               string // "the last 24h" or "2026-11-29 12:00 – 2026-11-30 12:00 UTC"
}

func shownRange(r *monitorv1.TimeRange) map[string]string {
	return map[string]string{"start": ts(r.GetStart()), "end": ts(r.GetEnd())}
}

// periods resolves the compared range and its baseline (the same length just before,
// unless given).
func periods(r rangeArgs, baselineStart, baselineEnd string, now time.Time) (period, error) {
	cur, shown, err := r.resolve(now)
	if err != nil {
		return period{}, err
	}
	p := period{cur: cur, curShown: shown}
	s, e := cur.GetStart().AsTime(), cur.GetEnd().AsTime()
	bs, be := s.Add(-e.Sub(s)), s
	if baselineEnd != "" {
		if be, err = time.Parse(time.RFC3339, baselineEnd); err != nil {
			return period{}, mcp.Errorf("baseline_end must be an RFC 3339 time")
		}
		bs = be.Add(-e.Sub(s))
	}
	if baselineStart != "" {
		if bs, err = time.Parse(time.RFC3339, baselineStart); err != nil {
			return period{}, mcp.Errorf("baseline_start must be an RFC 3339 time")
		}
	}
	if !bs.Before(be) {
		return period{}, mcp.Errorf("baseline_start must be before baseline_end")
	}
	if be.Sub(bs) > maxSpan {
		return period{}, mcp.Errorf("ranges are limited to 400 days")
	}
	p.prev = &monitorv1.TimeRange{Start: timestamppb.New(bs.UTC()), End: timestamppb.New(be.UTC())}
	p.prevShown = shownRange(p.prev)
	if r.Start == "" && r.End == "" {
		last := r.Last
		if last == "" {
			last = "24h"
		}
		p.label = "the last " + last
	} else {
		p.label = s.UTC().Format("2006-01-02 15:04") + " – " + e.UTC().Format("2006-01-02 15:04") + " UTC"
	}
	return p, nil
}

// Comparison rows.

type cmpRow struct {
	Key           string   `json:"key"`
	Calls         uint64   `json:"calls"`
	CallsPrev     uint64   `json:"calls_prev"`
	CallsChange   *float64 `json:"calls_change_pct,omitempty"` // nil when the baseline had none
	ErrorRate     float64  `json:"error_rate"`
	ErrorRatePrev float64  `json:"error_rate_prev"`
	Errors        uint64   `json:"errors"`
	P95Ms         float64  `json:"p95_ms"`
	P95MsPrev     float64  `json:"p95_ms_prev"`
	Flags         []string `json:"flags,omitempty"`
}

// pctChange returns the change from prev to cur in percent, nil when prev is 0.
func pctChange(cur, prev float64) *float64 {
	if prev == 0 {
		return nil
	}
	v := math.Round((cur-prev)/prev*1000) / 10
	return &v
}

func rate(v float64) float64 { return math.Round(v*10000) / 10000 }

// compareBreakdown fetches the same breakdown for both periods and joins them by key.
// Rows present only in the baseline are kept (flag "gone").
func (t *tools) compareBreakdown(ctx context.Context, serverID string, p period, d monitorv1.Dimension, fs []*monitorv1.Filter, limit uint32) ([]cmpRow, error) {
	var cur, prev *monitorv1.GetBreakdownResponse
	err := parallel(
		func() (err error) {
			cur, err = t.breakdown(ctx, serverID, p.cur, d, fs, limit)
			return err
		},
		func() (err error) {
			prev, err = t.breakdown(ctx, serverID, p.prev, d, fs, limit)
			return err
		},
	)
	if err != nil {
		return nil, err
	}
	byKey := map[string]*cmpRow{}
	var rows []*cmpRow
	for _, r := range cur.GetRows() {
		s := r.GetStats()
		row := &cmpRow{Key: r.GetKey(), Calls: s.GetCalls(), Errors: s.GetErrors(), ErrorRate: rate(s.GetErrorRate()), P95Ms: round(s.GetP95Ms())}
		byKey[row.Key] = row
		rows = append(rows, row)
	}
	for _, r := range prev.GetRows() {
		s := r.GetStats()
		row, ok := byKey[r.GetKey()]
		if !ok {
			row = &cmpRow{Key: r.GetKey()}
			byKey[row.Key] = row
			rows = append(rows, row)
		}
		row.CallsPrev, row.ErrorRatePrev, row.P95MsPrev = s.GetCalls(), rate(s.GetErrorRate()), round(s.GetP95Ms())
	}
	out := make([]cmpRow, 0, len(rows))
	for _, r := range rows {
		r.CallsChange = pctChange(float64(r.Calls), float64(r.CallsPrev))
		r.Flags = flagsFor(*r)
		out = append(out, *r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if len(out[i].Flags) > 0 != (len(out[j].Flags) > 0) {
			return len(out[i].Flags) > 0
		}
		return max(out[i].Calls, out[i].CallsPrev) > max(out[j].Calls, out[j].CallsPrev)
	})
	return out, nil
}

func flagsFor(r cmpRow) []string {
	var f []string
	switch {
	case r.CallsPrev == 0 && r.Calls > 0:
		f = append(f, "new")
	case r.Calls == 0 && r.CallsPrev >= minCallsForFinding:
		f = append(f, "gone")
	case r.CallsPrev >= minCallsForFinding && float64(r.Calls) >= 2*float64(r.CallsPrev):
		f = append(f, "traffic_up")
	case r.CallsPrev >= minCallsForFinding && float64(r.Calls) <= 0.5*float64(r.CallsPrev):
		f = append(f, "traffic_down")
	}
	if r.Calls >= minCallsForFinding {
		if r.ErrorRate >= warnErrorRate && r.ErrorRate >= 2*r.ErrorRatePrev && r.ErrorRate-r.ErrorRatePrev >= 0.02 {
			f = append(f, "error_rate_up")
		}
		if r.ErrorRatePrev >= warnErrorRate && r.ErrorRate <= r.ErrorRatePrev/2 {
			f = append(f, "error_rate_down")
		}
		if r.CallsPrev >= minCallsForFinding && r.P95MsPrev > 0 && r.P95Ms >= slowerFactor*r.P95MsPrev && r.P95Ms-r.P95MsPrev >= slowerMinDeltaMs {
			f = append(f, "slower")
		}
	}
	return f
}

func (t *tools) breakdown(ctx context.Context, serverID string, tr *monitorv1.TimeRange, d monitorv1.Dimension, fs []*monitorv1.Filter, limit uint32) (*monitorv1.GetBreakdownResponse, error) {
	res, err := t.analytics.GetBreakdown(ctx, connect.NewRequest(&monitorv1.GetBreakdownRequest{ServerId: serverID, Range: tr, Filters: fs, Dimension: d, Limit: limit}))
	if err != nil {
		return nil, apiErr(err)
	}
	return res.Msg, nil
}

func (t *tools) overview(ctx context.Context, serverID string, tr *monitorv1.TimeRange, fs []*monitorv1.Filter) (*monitorv1.GetOverviewResponse, error) {
	res, err := t.analytics.GetOverview(ctx, connect.NewRequest(&monitorv1.GetOverviewRequest{ServerId: serverID, Range: tr, Filters: fs}))
	if err != nil {
		return nil, apiErr(err)
	}
	return res.Msg, nil
}

// parallel runs fns concurrently and returns the first error.
func parallel(fns ...func() error) error {
	errs := make([]error, len(fns))
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = fn()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

var toolCallsOnly = []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_METHOD, Values: []string{"tools/call"}}}

// Health report.

type finding struct {
	Severity string  `json:"severity"` // critical, warning, info
	Kind     string  `json:"kind"`
	Tool     string  `json:"tool,omitempty"`
	Message  string  `json:"message"`
	Current  float64 `json:"current,omitempty"`
	Previous float64 `json:"previous,omitempty"`
}

var severityRank = map[string]int{"critical": 0, "warning": 1, "info": 2}

type headline struct {
	Calls          uint64   `json:"calls"`
	CallsPrev      uint64   `json:"calls_prev"`
	CallsChange    *float64 `json:"calls_change_pct,omitempty"`
	Errors         uint64   `json:"errors"`
	ErrorRate      float64  `json:"error_rate"`
	ErrorRatePrev  float64  `json:"error_rate_prev"`
	P95Ms          float64  `json:"p95_ms"`
	P95MsPrev      float64  `json:"p95_ms_prev"`
	Clients        uint64   `json:"clients"`
	ClientsPrev    uint64   `json:"clients_prev"`
	ToolCalls      uint64   `json:"tool_calls"`
	DistinctTools  uint64   `json:"distinct_tools"`
	InputRequired  uint64   `json:"input_required,omitempty"`
	ToolsInCatalog int      `json:"tools_in_catalog,omitempty"`
	UnusedTools    []string `json:"unused_tools,omitempty"`
}

type healthReport struct {
	Server      serverRef         `json:"server"`
	Range       map[string]string `json:"range"`
	Baseline    map[string]string `json:"baseline"`
	Status      string            `json:"status"`
	Headline    headline          `json:"headline"`
	Findings    []finding         `json:"findings"`
	Tools       []cmpRow          `json:"tools"`
	NextSteps   []string          `json:"next_steps,omitempty"`
	OtherServer []string          `json:"other_servers,omitempty"`
	Sessions    *sessionHeadline  `json:"sessions,omitempty"`
	label       string
}

// health gathers the data of a health report: overview of both periods, per-tool
// comparison and catalog usage.
func (t *tools) health(ctx context.Context, srv serverRef, p period, toolLimit uint32) (*healthReport, error) {
	var cur, prev *monitorv1.GetOverviewResponse
	var tools []cmpRow
	var catalog *monitorv1.GetCatalogUsageResponse
	err := parallel(
		func() (err error) { cur, err = t.overview(ctx, srv.ID, p.cur, nil); return err },
		func() (err error) { prev, err = t.overview(ctx, srv.ID, p.prev, nil); return err },
		func() (err error) {
			tools, err = t.compareBreakdown(ctx, srv.ID, p, monitorv1.Dimension_DIMENSION_TARGET, toolCallsOnly, toolLimit)
			return err
		},
		func() error {
			res, err := t.analytics.GetCatalogUsage(ctx, connect.NewRequest(&monitorv1.GetCatalogUsageRequest{ServerId: srv.ID, Range: p.cur}))
			if err != nil {
				return apiErr(err)
			}
			catalog = res.Msg
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	cs, ps := cur.GetStats(), prev.GetStats()
	h := headline{
		Calls: cs.GetCalls(), CallsPrev: ps.GetCalls(), CallsChange: pctChange(float64(cs.GetCalls()), float64(ps.GetCalls())),
		Errors: cs.GetErrors(), ErrorRate: rate(cs.GetErrorRate()), ErrorRatePrev: rate(ps.GetErrorRate()),
		P95Ms: round(cs.GetP95Ms()), P95MsPrev: round(ps.GetP95Ms()),
		Clients: cur.GetDistinctClients(), ClientsPrev: prev.GetDistinctClients(),
		ToolCalls: cur.GetToolCalls(), DistinctTools: cur.GetDistinctTargets(), InputRequired: cur.GetInputRequired(),
	}
	if catalog.GetCatalogTime() != nil {
		for _, it := range catalog.GetItems() {
			if it.GetKind() != monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_TOOL || !it.GetInCatalog() {
				continue
			}
			h.ToolsInCatalog++
			if it.GetStats().GetCalls() == 0 {
				h.UnusedTools = append(h.UnusedTools, it.GetName())
			}
		}
		sort.Strings(h.UnusedTools)
	}
	rep := &healthReport{Server: srv, Range: p.curShown, Baseline: p.prevShown, Headline: h, Tools: tools, label: p.label}
	rep.Findings = findings(h, tools)
	rep.Status = status(h, rep.Findings)
	rep.NextSteps = nextSteps(rep)
	return rep, nil
}

func findings(h headline, tools []cmpRow) []finding {
	var out []finding
	add := func(sev, kind, tool, msg string, cur, prev float64) {
		out = append(out, finding{Severity: sev, Kind: kind, Tool: tool, Message: msg, Current: cur, Previous: prev})
	}
	if h.Calls >= minCallsForFinding && h.ErrorRate >= warnErrorRate {
		sev := "warning"
		if h.ErrorRate >= critErrorRate {
			sev = "critical"
		}
		add(sev, "error_rate", "", fmt.Sprintf("%s of all requests fail (previous period %s).", pct(h.ErrorRate), pct(h.ErrorRatePrev)), h.ErrorRate, h.ErrorRatePrev)
	}
	if h.CallsPrev >= 100 && float64(h.Calls) < 0.5*float64(h.CallsPrev) {
		add("warning", "traffic_drop", "", fmt.Sprintf("Traffic fell to %s requests from %s.", num(h.Calls), num(h.CallsPrev)), float64(h.Calls), float64(h.CallsPrev))
	} else if h.CallsPrev >= 100 && float64(h.Calls) > 3*float64(h.CallsPrev) {
		add("info", "traffic_spike", "", fmt.Sprintf("Traffic rose to %s requests from %s.", num(h.Calls), num(h.CallsPrev)), float64(h.Calls), float64(h.CallsPrev))
	}
	for _, r := range tools {
		if r.Calls >= minCallsForFinding && r.ErrorRate >= toolWarnErrorRate {
			sev := "warning"
			if r.ErrorRate >= critErrorRate {
				sev = "critical"
			}
			msg := fmt.Sprintf("%s fails %s of %s calls", r.Key, pct(r.ErrorRate), num(r.Calls))
			if slices.Contains(r.Flags, "error_rate_up") {
				msg += fmt.Sprintf(", up from %s", pct(r.ErrorRatePrev))
			}
			add(sev, "tool_errors", r.Key, msg+".", r.ErrorRate, r.ErrorRatePrev)
		} else if slices.Contains(r.Flags, "error_rate_up") {
			add("warning", "tool_errors", r.Key, fmt.Sprintf("%s error rate rose to %s from %s.", r.Key, pct(r.ErrorRate), pct(r.ErrorRatePrev)), r.ErrorRate, r.ErrorRatePrev)
		}
		if slices.Contains(r.Flags, "slower") {
			add("warning", "latency", r.Key, fmt.Sprintf("%s got slower: p95 %s, was %s.", r.Key, ms(r.P95Ms), ms(r.P95MsPrev)), r.P95Ms, r.P95MsPrev)
		}
		if slices.Contains(r.Flags, "gone") {
			add("warning", "tool_gone", r.Key, fmt.Sprintf("%s is no longer called (%s calls in the previous period).", r.Key, num(r.CallsPrev)), 0, float64(r.CallsPrev))
		}
		if slices.Contains(r.Flags, "new") && r.Calls >= minCallsForFinding {
			add("info", "tool_new", r.Key, fmt.Sprintf("%s is new: %s calls, none before.", r.Key, num(r.Calls)), float64(r.Calls), 0)
		}
	}
	if n := len(h.UnusedTools); n > 0 {
		add("info", "unused_tools", "", fmt.Sprintf("%d of %d catalog tools were never called: %s.", n, h.ToolsInCatalog, listNames(h.UnusedTools, 5)), float64(n), 0)
	}
	sort.SliceStable(out, func(i, j int) bool { return severityRank[out[i].Severity] < severityRank[out[j].Severity] })
	return out
}

func status(h headline, fs []finding) string {
	if h.Calls == 0 {
		return "idle"
	}
	worst := "info"
	for _, f := range fs {
		if severityRank[f.Severity] < severityRank[worst] {
			worst = f.Severity
		}
	}
	switch {
	case h.ErrorRate >= critErrorRate || worst == "critical":
		return "failing"
	case h.ErrorRate >= warnErrorRate || worst == "warning":
		return "degraded"
	}
	return "healthy"
}

func nextSteps(r *healthReport) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range r.Findings {
		var s string
		switch f.Kind {
		case "tool_errors":
			s = fmt.Sprintf(`investigate_errors {"server_id": %q, "tool": %q}`, r.Server.ID, f.Tool)
		case "error_rate":
			s = fmt.Sprintf(`investigate_errors {"server_id": %q}`, r.Server.ID)
		case "latency", "tool_gone", "traffic_drop":
			s = fmt.Sprintf(`compare_periods {"server_id": %q}`, r.Server.ID)
		case "abandoned_sessions", "struggling_sessions":
			s = fmt.Sprintf(`get_session_outcomes {"server_id": %q}`, r.Server.ID)
		}
		if s != "" && !seen[s] && len(out) < 3 {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (r *healthReport) summary() string {
	var b strings.Builder
	h := r.Headline
	fmt.Fprintf(&b, "%s is %s over %s (compared with the period before).\n", r.Server.Name, strings.ToUpper(r.Status), r.label)
	if h.Calls == 0 {
		fmt.Fprintf(&b, "No requests were received (previous period: %s).\n", num(h.CallsPrev))
	} else {
		fmt.Fprintf(&b, "%s requests%s, error rate %s (was %s), p95 %s (was %s), %d clients, %d tools called.\n",
			num(h.Calls), change(h.CallsChange), pct(h.ErrorRate), pct(h.ErrorRatePrev), ms(h.P95Ms), ms(h.P95MsPrev), h.Clients, h.DistinctTools)
	}
	if sh := r.Sessions; sh != nil {
		fmt.Fprintf(&b, "%s agent sessions: %s clean, %s struggling, %s abandoned (of ended sessions).\n",
			num(sh.Sessions), pct(sh.CleanShare), pct(sh.StrugglingShare), pct(sh.AbandonedShare))
	}
	if len(r.Findings) == 0 {
		b.WriteString("No findings.\n")
	} else {
		b.WriteString("Findings:\n")
		for _, f := range r.Findings {
			fmt.Fprintf(&b, "- [%s] %s\n", f.Severity, f.Message)
		}
	}
	if len(r.NextSteps) > 0 {
		b.WriteString("Next: " + strings.Join(r.NextSteps, "; ") + "\n")
	}
	if len(r.OtherServer) > 0 {
		fmt.Fprintf(&b, "Other servers: %s (pass server_id to check them).\n", listNames(r.OtherServer, 5))
	}
	if r.Server.URL != "" {
		b.WriteString("Web: " + r.Server.URL + "\n")
	}
	return strings.TrimSpace(b.String())
}

type serverRangeArgs struct {
	rangeArgs
	ServerID string `json:"server_id,omitempty"`
}

func (t *tools) getHealthReport(ctx context.Context, args json.RawMessage) (any, error) {
	var a serverRangeArgs
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	p, err := periods(a.rangeArgs, "", "", time.Now())
	if err != nil {
		return nil, err
	}
	srv, others, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	var rep *healthReport
	var usab *monitorv1.GetToolUsabilityResponse
	err = parallel(
		func() (err error) { rep, err = t.health(ctx, srv, p, 50); return err },
		func() error {
			// Best effort: usability findings are informational and never block the report.
			usab, _ = t.usability(ctx, srv.ID, p.cur, nil, 0, 50)
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	addUsabilityFindings(rep, usab)
	// Not part of health(): the live dashboard refreshes that every 30 s, and session
	// analysis reads raw events.
	t.addSessionFindings(ctx, rep, p.cur)
	t.addAgentFeedbackFindings(ctx, rep, p.cur)
	t.addExperimentFindings(ctx, rep)
	if a.ServerID == "" {
		rep.OtherServer = others
	}
	if len(rep.Tools) > 15 {
		rep.Tools = rep.Tools[:15]
	}
	return &mcp.Result{Text: rep.summary(), Structured: rep}, nil
}

// addUsabilityFindings adds the tool usability flags (ADR 0013) to a health report as info
// findings: they say how well agents understand the tools, not whether the server works, so
// they never change its status.
func addUsabilityFindings(rep *healthReport, res *monitorv1.GetToolUsabilityResponse) {
	fs := usabilityFindings(res)
	if len(fs) == 0 {
		return
	}
	for _, f := range fs {
		f.Message = "Usability (" + f.Severity + "): " + f.Message
		f.Severity = "info"
		rep.Findings = append(rep.Findings, f)
	}
	if len(rep.NextSteps) < 4 {
		rep.NextSteps = append(rep.NextSteps, fmt.Sprintf(`get_tool_usability {"server_id": %q}`, rep.Server.ID))
	}
}

// Agent feedback findings (ADR 0016): tools that agents often call unhelpful.
const (
	agentFeedbackMinAnswers  = 20
	agentFeedbackUnhelpfulAt = 0.3
)

func (t *tools) addAgentFeedbackFindings(ctx context.Context, rep *healthReport, tr *monitorv1.TimeRange) {
	res, err := t.signals.GetAgentFeedback(ctx, connect.NewRequest(&monitorv1.GetAgentFeedbackRequest{ServerId: rep.Server.ID, Range: tr}))
	if err != nil {
		return // best effort, like the usability findings
	}
	n := 0
	for _, r := range res.Msg.GetTools() {
		if r.GetTool() == "*" || r.GetAnswers() < agentFeedbackMinAnswers || r.GetUnhelpfulShare() < agentFeedbackUnhelpfulAt {
			continue
		}
		rep.Findings = append(rep.Findings, finding{
			Severity: "info", Kind: "agent_feedback_unhelpful", Tool: r.GetTool(), Current: round(r.GetUnhelpfulShare()),
			Message: fmt.Sprintf("Agent feedback: %.0f %% of %d answers say %s was not useful or the wrong tool.", 100*r.GetUnhelpfulShare(), r.GetAnswers(), r.GetTool()),
		})
		n++
	}
	if n > 0 && len(rep.NextSteps) < 4 {
		rep.NextSteps = append(rep.NextSteps, fmt.Sprintf(`get_improvement_brief {"server_id": %q}`, rep.Server.ID))
	}
}

// addExperimentFindings reports running improvement experiments (ADR 0023) whose result is
// ready, or whose guardrails got worse, so the agent that runs them knows to look.
func (t *tools) addExperimentFindings(ctx context.Context, rep *healthReport) {
	if t.experiments == nil {
		return
	}
	list, err := t.experiments.ListExperiments(ctx, connect.NewRequest(&monitorv1.ListExperimentsRequest{ServerId: rep.Server.ID,
		Statuses: []monitorv1.ExperimentStatus{monitorv1.ExperimentStatus_EXPERIMENT_STATUS_RUNNING}}))
	if err != nil {
		return // best effort
	}
	for _, e := range list.Msg.GetExperiments() {
		res, err := t.experiments.GetExperiment(ctx, connect.NewRequest(&monitorv1.GetExperimentRequest{ServerId: rep.Server.ID, ExperimentId: e.GetId()}))
		if err != nil {
			continue
		}
		r := res.Msg.GetResult()
		var worse []string
		for _, m := range r.GetMetrics() {
			if m.GetRole() == "guardrail" && m.GetCall() == monitorv1.MetricCall_METRIC_CALL_WORSE {
				worse = append(worse, metricString(m.GetMetric()))
			}
		}
		switch {
		case len(worse) > 0:
			rep.Findings = append(rep.Findings, finding{Severity: "warning", Kind: "experiment_guardrail",
				Message: fmt.Sprintf("Experiment %q: %s got worse on version %s.", e.GetSpec().GetTitle(), strings.Join(worse, ", "), r.GetCandidateVersion())})
		case r.GetReady():
			rep.Findings = append(rep.Findings, finding{Severity: "info", Kind: "experiment_ready",
				Message: fmt.Sprintf("Experiment %q is ready: %s.", e.GetSpec().GetTitle(), lowerEnum(r.GetVerdict(), "EXPERIMENT_OUTCOME_"))})
		default:
			continue
		}
		if len(rep.NextSteps) < 4 {
			rep.NextSteps = append(rep.NextSteps, fmt.Sprintf(`get_experiment_result {"server_id": %q, "experiment_id": %q}`, rep.Server.ID, e.GetId()))
		}
	}
}

// compare_periods.

func (t *tools) comparePeriods(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		serverRangeArgs
		Dimension     string              `json:"dimension,omitempty"`
		BaselineStart string              `json:"baseline_start,omitempty"`
		BaselineEnd   string              `json:"baseline_end,omitempty"`
		Limit         uint32              `json:"limit,omitempty"`
		Filters       map[string][]string `json:"filters,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	p, err := periods(a.rangeArgs, a.BaselineStart, a.BaselineEnd, time.Now())
	if err != nil {
		return nil, err
	}
	fs, err := parseFilters(a.Filters)
	if err != nil {
		return nil, err
	}
	dim := monitorv1.Dimension_DIMENSION_TARGET
	if a.Dimension != "" {
		if dim, err = parseDimension(a.Dimension); err != nil {
			return nil, err
		}
	}
	if dim == monitorv1.Dimension_DIMENSION_TARGET && len(fs) == 0 {
		fs = toolCallsOnly
	}
	if a.Limit == 0 {
		a.Limit = 20
	}
	srv, _, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	var cur, prev *monitorv1.GetOverviewResponse
	var rows []cmpRow
	err = parallel(
		func() (err error) { cur, err = t.overview(ctx, srv.ID, p.cur, fs); return err },
		func() (err error) { prev, err = t.overview(ctx, srv.ID, p.prev, fs); return err },
		func() (err error) {
			rows, err = t.compareBreakdown(ctx, srv.ID, p, dim, fs, min(a.Limit, 100))
			return err
		},
	)
	if err != nil {
		return nil, err
	}
	if len(rows) > int(a.Limit) {
		rows = rows[:a.Limit]
	}
	total := cmpRow{Key: "(all)", Calls: cur.GetStats().GetCalls(), CallsPrev: prev.GetStats().GetCalls(),
		Errors: cur.GetStats().GetErrors(), ErrorRate: rate(cur.GetStats().GetErrorRate()), ErrorRatePrev: rate(prev.GetStats().GetErrorRate()),
		P95Ms: round(cur.GetStats().GetP95Ms()), P95MsPrev: round(prev.GetStats().GetP95Ms())}
	total.CallsChange = pctChange(float64(total.Calls), float64(total.CallsPrev))
	total.Flags = flagsFor(total)

	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s vs baseline %s – %s, per %s.\n", srv.Name, p.label, p.prevShown["start"], p.prevShown["end"], dimensionName(dim))
	fmt.Fprintf(&b, "All: %s\n", cmpLine(total))
	flagged := 0
	for _, r := range rows {
		if len(r.Flags) > 0 {
			if flagged == 0 {
				b.WriteString("Changed:\n")
			}
			flagged++
			fmt.Fprintf(&b, "- %s: %s\n", r.Key, cmpLine(r))
		}
	}
	if flagged == 0 {
		b.WriteString("No notable changes per " + dimensionName(dim) + ".\n")
	}
	if n := len(rows) - flagged; n > 0 {
		fmt.Fprintf(&b, "%d unchanged rows are in structuredContent.\n", n)
	}
	return &mcp.Result{Text: strings.TrimSpace(b.String()), Structured: map[string]any{
		"server": srv, "range": p.curShown, "baseline": p.prevShown, "dimension": dimensionName(dim),
		"total": total, "rows": rows,
	}}, nil
}

func cmpLine(r cmpRow) string {
	s := fmt.Sprintf("%s calls (was %s), errors %s (was %s), p95 %s (was %s)",
		num(r.Calls), num(r.CallsPrev), pct(r.ErrorRate), pct(r.ErrorRatePrev), ms(r.P95Ms), ms(r.P95MsPrev))
	if len(r.Flags) > 0 {
		s += " [" + strings.Join(r.Flags, ", ") + "]"
	}
	return s
}

// investigate_errors.

var failedStatuses = eventmodel.ErrorStatuses

type errorGroup struct {
	Tool      string   `json:"tool"`
	Method    string   `json:"method"`
	Status    string   `json:"status"`
	ErrorCode *int32   `json:"error_code,omitempty"`
	Pattern   string   `json:"pattern"`
	Example   string   `json:"example"`
	Count     int      `json:"count"`
	Share     float64  `json:"share"`
	FirstSeen string   `json:"first_seen"`
	LastSeen  string   `json:"last_seen"`
	Clients   []string `json:"clients"`
	TraceID   string   `json:"example_trace_id,omitempty"`
	first     time.Time
	last      time.Time
	clients   map[string]bool
}

var (
	reUUID   = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	reQuoted = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	reHex    = regexp.MustCompile(`\b0x[0-9a-fA-F]+\b|\b[0-9a-fA-F]{16,}\b`)
	reNum    = regexp.MustCompile(`\d+(\.\d+)?`)
	reSpace  = regexp.MustCompile(`\s+`)
)

// errorPattern normalizes an error message so occurrences of the same problem group
// together: ids, quoted values and numbers become placeholders.
func errorPattern(msg string) string {
	s := reUUID.ReplaceAllString(msg, "<id>")
	s = reQuoted.ReplaceAllString(s, "<str>")
	s = reHex.ReplaceAllString(s, "<hex>")
	s = reNum.ReplaceAllString(s, "<n>")
	s = strings.TrimSpace(reSpace.ReplaceAllString(s, " "))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	if s == "" {
		s = "(no message)"
	}
	return s
}

const maxErrorScan = 1000

// errorGroups scans up to maxScan failed events (newest first) and groups them.
func (t *tools) errorGroups(ctx context.Context, serverID string, tr *monitorv1.TimeRange, tool string, maxScan int) (groups []*errorGroup, scanned int, more bool, err error) {
	fs := []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_STATUS, Values: failedStatuses}}
	if tool != "" {
		fs = append(fs, &monitorv1.Filter{Dimension: monitorv1.Dimension_DIMENSION_TARGET, Values: []string{tool}})
	}
	byKey := map[string]*errorGroup{}
	token := ""
	for scanned < maxScan {
		res, err := t.analytics.ListEvents(ctx, connect.NewRequest(&monitorv1.ListEventsRequest{
			ServerId: serverID, Range: tr, Filters: fs, PageSize: uint32(min(200, maxScan-scanned)), PageToken: token,
		}))
		if err != nil {
			return nil, 0, false, apiErr(err)
		}
		for _, e := range res.Msg.GetEvents() {
			scanned++
			st := statusName(e.GetStatus().String())
			pat := errorPattern(e.GetErrorMessage())
			code := ""
			if e.ErrorCode != nil {
				code = fmt.Sprint(e.GetErrorCode())
			}
			key := e.GetTarget() + "\x00" + e.GetMethod() + "\x00" + st + "\x00" + code + "\x00" + pat
			g, ok := byKey[key]
			at := e.GetTime().AsTime()
			if !ok {
				g = &errorGroup{Tool: e.GetTarget(), Method: e.GetMethod(), Status: st, ErrorCode: e.ErrorCode, Pattern: pat,
					Example: e.GetErrorMessage(), TraceID: e.GetTraceId(), first: at, last: at, clients: map[string]bool{}}
				byKey[key] = g
				groups = append(groups, g)
			}
			g.Count++
			if at.Before(g.first) {
				g.first = at
			}
			if at.After(g.last) {
				g.last = at
			}
			if c := e.GetClient().GetName(); c != "" {
				g.clients[c] = true
			}
		}
		token = res.Msg.GetNextPageToken()
		if token == "" || len(res.Msg.GetEvents()) == 0 {
			break
		}
	}
	for _, g := range groups {
		g.Share = math.Round(float64(g.Count)/float64(max(scanned, 1))*1000) / 1000
		g.FirstSeen, g.LastSeen = g.first.UTC().Format(time.RFC3339), g.last.UTC().Format(time.RFC3339)
		g.Clients = sortedKeys(g.clients)
		if len(g.Example) > 300 {
			g.Example = g.Example[:300] + "…"
		}
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].Count > groups[j].Count })
	return groups, scanned, token != "", nil
}

func (t *tools) investigateErrors(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		serverRangeArgs
		Tool  string `json:"tool,omitempty"`
		Limit int    `json:"limit,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	tr, shown, err := a.resolve(time.Now())
	if err != nil {
		return nil, err
	}
	if a.Limit <= 0 {
		a.Limit = 10
	}
	a.Limit = min(a.Limit, 50)
	srv, _, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	groups, scanned, more, err := t.errorGroups(ctx, srv.ID, tr, a.Tool, maxErrorScan)
	if err != nil {
		return nil, err
	}
	total := len(groups)
	if len(groups) > a.Limit {
		groups = groups[:a.Limit]
	}
	subject := srv.Name
	if a.Tool != "" {
		subject += " / " + a.Tool
	}
	var b strings.Builder
	switch {
	case scanned == 0:
		fmt.Fprintf(&b, "%s: no failed requests between %s and %s.", subject, shown["start"], shown["end"])
	default:
		sample := ""
		if more {
			sample = fmt.Sprintf(" (the newest %d; there are more)", scanned)
		}
		fmt.Fprintf(&b, "%s: %d failed requests%s in %d distinct problems.\n", subject, scanned, sample, total)
		for i, g := range groups {
			code := ""
			if g.ErrorCode != nil {
				code = fmt.Sprintf(" code %d", *g.ErrorCode)
			}
			name := g.Tool
			if name == "" {
				name = g.Method
			}
			fmt.Fprintf(&b, "%d. %s – %s%s ×%d (%s), last %s, clients %s: %s\n", i+1, name, g.Status, code, g.Count,
				pct(g.Share), g.LastSeen, listNames(g.Clients, 3), g.Pattern)
		}
	}
	return &mcp.Result{Text: strings.TrimSpace(b.String()), Structured: map[string]any{
		"server": srv, "range": shown, "tool": a.Tool, "scanned": scanned, "truncated": more,
		"distinct_problems": total, "groups": groups,
	}}, nil
}

// Formatting for summaries.

func num(n uint64) string {
	s := fmt.Sprint(n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func pct(f float64) string {
	v := f * 100
	switch {
	case v == 0:
		return "0%"
	case v < 0.1:
		return "<0.1%"
	case v < 10:
		return fmt.Sprintf("%.1f%%", v)
	}
	return fmt.Sprintf("%.0f%%", v)
}

func ms(v float64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.2f s", v/1000)
	}
	return fmt.Sprintf("%.0f ms", v)
}

func change(p *float64) string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf(" (%+.0f%%)", *p)
}

func listNames(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:n], ", ") + fmt.Sprintf(" and %d more", len(names)-n)
}
