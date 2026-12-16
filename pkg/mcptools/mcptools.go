// Package mcptools defines the tools of the Sancho MCP server (ADR 0008): analytics
// queries and dashboard configuration. Tools call the monitor API in-process through
// Connect clients, so the same interceptors (authorization, tenant checks) apply as for
// the web UI.
package mcptools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

// Scopes used by the tools.
const (
	ScopeAnalyticsRead   = account.ScopeAnalyticsRead
	ScopeDashboardsWrite = account.ScopeDashboardsWrite
	ScopeServersWrite    = account.ScopeServersWrite
	ScopeTokensWrite     = account.ScopeTokensWrite
)

// Options configures the tools.
//
// The MCP server runs them in process (API); the sancho command-line client runs the same
// tools against the monitor API over the network (Client and BaseURL), so both share one
// implementation (ADR 0021).
type Options struct {
	// API is the monitor API handler without authentication middleware (but with the
	// interceptors). The caller's identity must already be in the request context.
	API http.Handler
	// Client and BaseURL call a remote monitor API instead of API, for example
	// https://sancho.example.com/api with a client that adds the caller's credentials.
	Client  *http.Client
	BaseURL string
	// PublicURL is the web app's origin, used for links to dashboards. Optional.
	PublicURL string
	// CollectorURL is the collector address MCP servers send events to (SANCHO_ENDPOINT),
	// returned with new ingest tokens. Optional.
	CollectorURL string
}

// Instructions is the server-level guidance sent to clients.
const Instructions = `Sancho shows how AI agents use MCP servers: tool calls, clients, errors, latency, unused tools and call sequences.
Start with list_servers to get server ids, or get_health_report (it picks the most recently active server) to check whether a server works and what changed; investigate_errors and compare_periods dig deeper; get_tool_usability shows which tools agents misunderstand (invalid params, retries, result size) and whether description changes helped; get_session_outcomes shows whether agent sessions end cleanly, struggle or are abandoned after failures.
To show analytics to the person, call show_live_dashboard or show_tool_details: hosts with MCP Apps render a small live view in the chat, so answer in a sentence or two instead of repeating it. Times are UTC. Ranges are given as "last" (for example "1h", "24h", "7d") or as RFC 3339 start/end.
get_client_capabilities shows which optional features (elicitation, sampling, MCP Apps UI, ...) clients support; get_feedback shows how the server's users rated results.
The Sancho agent companion (the SDK inside an MCP server) can ask agents whether tools helped: get_agent_feedback shows their answers per tool and server version, get_improvement_brief (or the improve_mcp_server prompt) turns them into a brief for the coding agent that builds the server, and get_companion_config / update_companion_config control what the SDK collects and which surveys run.
To improve a server one tested change at a time (or the run_improvement_loop prompt): plan_experiment states a hypothesis, the metric that should move and up to three of your own questions for agents; start_experiment runs its survey; get_experiment_result compares the versions before and after the change with intervals and guardrails; conclude_experiment records what was learned (Sancho asks whether you met your objective) and list_experiments shows earlier attempts; get_survey_library suggests questions that worked elsewhere.
Dimensions: tool (tool, prompt or resource name), method, status, client, client_version, protocol_version, transport, server_version, user, account (pseudonymous ids the server author sets, usually hashed; filters and splits by them cover raw-event retention only).
Dashboards are what people see in the Sancho web app: use the dashboard tools to build or change them and share the returned url.
To connect an MCP server to Sancho, check list_servers, then call register_server (or create_ingest_token for a server already registered) and put the returned env variables in the MCP server's environment.`

type tools struct {
	servers     monitorv1connect.ServerServiceClient
	analytics   monitorv1connect.AnalyticsServiceClient
	signals     monitorv1connect.SignalsServiceClient
	dashboards  monitorv1connect.DashboardServiceClient
	companion   monitorv1connect.CompanionServiceClient
	experiments monitorv1connect.ExperimentServiceClient
	research    monitorv1connect.ResearchServiceClient
	publicURL   string
	// collectorURL is SANCHO_ENDPOINT for new tokens.
	collectorURL string
}

func newTools(o Options) *tools {
	hc, base := o.Client, strings.TrimSuffix(o.BaseURL, "/")
	if o.API != nil || hc == nil {
		hc, base = &http.Client{Transport: handlerTransport{o.API}}, "http://monitor.internal"
	}
	return &tools{
		servers:     monitorv1connect.NewServerServiceClient(hc, base),
		analytics:   monitorv1connect.NewAnalyticsServiceClient(hc, base),
		signals:     monitorv1connect.NewSignalsServiceClient(hc, base),
		dashboards:  monitorv1connect.NewDashboardServiceClient(hc, base),
		companion:   monitorv1connect.NewCompanionServiceClient(hc, base),
		experiments: monitorv1connect.NewExperimentServiceClient(hc, base),
		research:    monitorv1connect.NewResearchServiceClient(hc, base),
		publicURL:   strings.TrimSuffix(o.PublicURL, "/"),

		collectorURL: strings.TrimSuffix(o.CollectorURL, "/"),
	}
}

// Tools returns the tool definitions.
func Tools(o Options) []mcp.Tool {
	t := newTools(o)
	var out []mcp.Tool
	for _, ts := range [][]mcp.Tool{t.analyticsTools(), t.signalTools(), t.companionTools(), t.experimentTools(), t.insightTools(), t.usabilityTools(), t.sessionTools(), t.appTools(), t.dashboardTools(), t.serverTools()} {
		out = append(out, ts...)
	}
	return out
}

// handlerTransport serves requests with an in-process handler, keeping the request
// context (and the caller identity in it).
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	res := rec.Result()
	res.Request = req
	return res, nil
}

// decode parses tool arguments, rejecting unknown fields so typos are reported.
func decode(args json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return mcp.Errorf("invalid arguments: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

// apiErr turns monitor API errors the caller can act on into tool errors.
func apiErr(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		switch ce.Code() {
		case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAborted, connect.CodeAlreadyExists,
			connect.CodePermissionDenied, connect.CodeFailedPrecondition, connect.CodeResourceExhausted, connect.CodeUnauthenticated:
			return mcp.Errorf("%s: %s", ce.Code(), ce.Message())
		}
	}
	return err
}

// Dimensions.

var dimensionNames = map[string]monitorv1.Dimension{
	"method":           monitorv1.Dimension_DIMENSION_METHOD,
	"tool":             monitorv1.Dimension_DIMENSION_TARGET,
	"status":           monitorv1.Dimension_DIMENSION_STATUS,
	"client":           monitorv1.Dimension_DIMENSION_CLIENT_NAME,
	"client_version":   monitorv1.Dimension_DIMENSION_CLIENT_VERSION,
	"protocol_version": monitorv1.Dimension_DIMENSION_PROTOCOL_VERSION,
	"transport":        monitorv1.Dimension_DIMENSION_TRANSPORT,
	"server_version":   monitorv1.Dimension_DIMENSION_SERVER_VERSION,
	"user":             monitorv1.Dimension_DIMENSION_USER,
	"account":          monitorv1.Dimension_DIMENSION_ACCOUNT,
}

func dimensionList() []string { return sortedKeys(dimensionNames) }

func parseDimension(s string) (monitorv1.Dimension, error) {
	if s == "target" {
		s = "tool"
	}
	d, ok := dimensionNames[s]
	if !ok {
		return 0, mcp.Errorf("unknown dimension %q; use one of %s", s, strings.Join(dimensionList(), ", "))
	}
	return d, nil
}

func dimensionName(d monitorv1.Dimension) string {
	for k, v := range dimensionNames {
		if v == d {
			return k
		}
	}
	return ""
}

func parseFilters(f map[string][]string) ([]*monitorv1.Filter, error) {
	var out []*monitorv1.Filter
	for _, k := range sortedKeys(f) {
		d, err := parseDimension(k)
		if err != nil {
			return nil, err
		}
		if len(f[k]) == 0 {
			continue
		}
		out = append(out, &monitorv1.Filter{Dimension: d, Values: f[k]})
	}
	return out, nil
}

func filtersMap(fs []*monitorv1.Filter) map[string][]string {
	if len(fs) == 0 {
		return nil
	}
	out := map[string][]string{}
	for _, f := range fs {
		k := dimensionName(f.GetDimension())
		out[k] = append(out[k], f.GetValues()...)
	}
	return out
}

// Metrics.

var metricNames = map[string]monitorv1.Metric{
	"calls":            monitorv1.Metric_METRIC_CALLS,
	"errors":           monitorv1.Metric_METRIC_ERRORS,
	"error_rate":       monitorv1.Metric_METRIC_ERROR_RATE,
	"p50_ms":           monitorv1.Metric_METRIC_LATENCY_P50,
	"p95_ms":           monitorv1.Metric_METRIC_LATENCY_P95,
	"p99_ms":           monitorv1.Metric_METRIC_LATENCY_P99,
	"avg_ms":           monitorv1.Metric_METRIC_LATENCY_AVG,
	"request_bytes":    monitorv1.Metric_METRIC_REQUEST_BYTES,
	"response_bytes":   monitorv1.Metric_METRIC_RESPONSE_BYTES,
	"distinct_clients": monitorv1.Metric_METRIC_DISTINCT_CLIENTS,
	"distinct_targets": monitorv1.Metric_METRIC_DISTINCT_TARGETS,
	"tool_calls":       monitorv1.Metric_METRIC_TOOL_CALLS,
}

// seriesMetrics are the metrics available per bucket / per row (from Stats).
var seriesMetrics = []string{"calls", "errors", "error_rate", "p50_ms", "p95_ms", "p99_ms", "avg_ms", "request_bytes", "response_bytes"}

func metricName(m monitorv1.Metric) string {
	for k, v := range metricNames {
		if v == m {
			return k
		}
	}
	return ""
}

func round(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}

func statValue(s *monitorv1.Stats, metric string) float64 {
	switch metric {
	case "calls":
		return float64(s.GetCalls())
	case "errors":
		return float64(s.GetErrors())
	case "error_rate":
		return math.Round(s.GetErrorRate()*10000) / 10000
	case "p50_ms":
		return round(s.GetP50Ms())
	case "p95_ms":
		return round(s.GetP95Ms())
	case "p99_ms":
		return round(s.GetP99Ms())
	case "avg_ms":
		return round(s.GetAvgMs())
	case "request_bytes":
		return float64(s.GetRequestBytes())
	case "response_bytes":
		return float64(s.GetResponseBytes())
	}
	return 0
}

func statsJSON(s *monitorv1.Stats) map[string]float64 {
	out := make(map[string]float64, len(seriesMetrics))
	for _, m := range seriesMetrics {
		out[m] = statValue(s, m)
	}
	// Distinct users / accounts (ADR 0012); only when the server sends them.
	if s.GetActiveUsers() > 0 || s.GetActiveAccounts() > 0 {
		out["active_users"] = float64(s.GetActiveUsers())
		out["active_accounts"] = float64(s.GetActiveAccounts())
	}
	return out
}

// Time ranges.

var durationRe = regexp.MustCompile(`^(\d{1,4})(m|h|d|w)$`)

const maxSpan = 400 * 24 * time.Hour

func parseSpan(s string) (time.Duration, error) {
	m := durationRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, mcp.Errorf("invalid duration %q; use a number followed by m, h, d or w, for example 24h or 7d", s)
	}
	n, _ := strconv.Atoi(m[1])
	unit := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[2]]
	d := time.Duration(n) * unit
	if d < time.Minute || d > maxSpan {
		return 0, mcp.Errorf("duration %q must be between 1m and 400d", s)
	}
	return d, nil
}

func formatSpan(secs uint32) string {
	d := time.Duration(secs) * time.Second
	switch {
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	default:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
}

type rangeArgs struct {
	Last  string `json:"last,omitempty"`
	Start string `json:"start,omitempty"`
	End   string `json:"end,omitempty"`
}

func (r rangeArgs) resolve(now time.Time) (*monitorv1.TimeRange, map[string]string, error) {
	end := now
	if r.End != "" {
		t, err := time.Parse(time.RFC3339, r.End)
		if err != nil {
			return nil, nil, mcp.Errorf("end must be an RFC 3339 time, for example 2026-11-29T12:00:00Z")
		}
		end = t
	}
	var start time.Time
	switch {
	case r.Start != "" && r.Last != "":
		return nil, nil, mcp.Errorf("give either last or start, not both")
	case r.Start != "":
		t, err := time.Parse(time.RFC3339, r.Start)
		if err != nil {
			return nil, nil, mcp.Errorf("start must be an RFC 3339 time, for example 2026-11-28T12:00:00Z")
		}
		start = t
	default:
		last := r.Last
		if last == "" {
			last = "24h"
		}
		d, err := parseSpan(last)
		if err != nil {
			return nil, nil, err
		}
		start = end.Add(-d)
	}
	if !start.Before(end) {
		return nil, nil, mcp.Errorf("start must be before end")
	}
	if end.Sub(start) > maxSpan {
		return nil, nil, mcp.Errorf("ranges are limited to 400 days")
	}
	start, end = start.UTC(), end.UTC()
	return &monitorv1.TimeRange{Start: timestamppb.New(start), End: timestamppb.New(end)},
		map[string]string{"start": start.Format(time.RFC3339), "end": end.Format(time.RFC3339)}, nil
}

func ts(t *timestamppb.Timestamp) string {
	if t == nil {
		return ""
	}
	return t.AsTime().UTC().Format(time.RFC3339)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// JSON Schema helpers.

type obj = map[string]any

func str(desc string) obj { return obj{"type": "string", "description": desc} }

func enum(desc string, values []string) obj {
	return obj{"type": "string", "description": desc, "enum": values}
}

func integer(desc string, min, max int) obj {
	return obj{"type": "integer", "description": desc, "minimum": min, "maximum": max}
}

func object(props obj, required ...string) obj {
	o := obj{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

var serverIDSchema = str("MCP server id (UUID) from list_servers.")

var rangeSchema = obj{
	"last":  str(`Relative window ending now (or at end): number + m/h/d/w, e.g. "1h", "24h", "7d". Default "24h".`),
	"start": str("Window start, RFC 3339 (instead of last)."),
	"end":   str("Window end, RFC 3339. Default now."),
}

func filtersSchema() obj {
	props := obj{}
	for _, d := range dimensionList() {
		props[d] = obj{"type": "array", "items": obj{"type": "string"}, "description": "Keep only these " + d + " values."}
	}
	return obj{"type": "object", "properties": props, "additionalProperties": false,
		"description": `Equality filters, ANDed across dimensions, ORed within one. Status values: ok, tool_error, protocol_error, input_required, cancelled, timeout. Example: {"tool": ["search"], "status": ["tool_error"]}.`}
}

func withRange(props obj) obj {
	for k, v := range rangeSchema {
		props[k] = v
	}
	return props
}
