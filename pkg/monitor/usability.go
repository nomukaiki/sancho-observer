package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

// Tool usability (ADR 0013): how well agents understand each tool, computed from raw events
// and catalog versions. Definitions and thresholds are documented in the ADR; keep both in sync.

const (
	defaultFollowUp = 60 * time.Second
	maxFollowUp     = time.Hour

	// Thresholds for UsabilityFlag. Rates are fractions.
	usabilityMinCalls      = 20 // fewer calls are too noisy to judge
	usabilityMinFailed     = 10 // failed calls in sessions needed to judge retries and hops
	invalidParamsWarn      = 0.05
	invalidParamsCrit      = 0.20
	retryRateWarn          = 0.50
	hopRateInfo            = 0.30
	inputRequiredInfo      = 0.20
	largeResultTokensWarn  = 10000
	largeResultTokensCrit  = 25000 // common default limit of MCP hosts for one tool result
	bytesPerToken          = 4
	changeWindowMax        = 7 * 24 * time.Hour
	changeWindowMin        = 10 * time.Minute
	maxComparedChanges     = 10
	maxChanges             = 50
	maxHops                = 50
	maxCatalogVersionsRead = 200
)

// sessionGroupSQL is the session a call belongs to (ADR 0013 / open question 6): the
// SDK-provided session_key, else the trace id. Calls without either belong to no session (”).
// GetToolTransitions inlines the same expression; session-based analyses should converge on this.
const sessionGroupSQL = "if(session_key != '', session_key, trace_id)"

// toolCallsWithNextInSession returns a subquery over the tool calls matched by q: one row per
// call with its session group (grp), whether it failed, and the next tool call in the same
// session (next_target, next_status) with the gap from the end of this call to the start of
// the next one in microseconds (next_gap_us; NULL when there is no next call).
//
// It reads `events FINAL` so SDK retries of a batch (duplicate event ids not merged yet) are
// not mistaken for agent retries.
func toolCallsWithNextInSession(q *where) string {
	return `SELECT target, status, error_code, response_bytes,
			status IN ('tool_error', 'protocol_error', 'timeout') AS failed,
			` + sessionGroupSQL + ` AS grp,
			leadInFrame(target, 1, '') OVER w AS next_target,
			leadInFrame(status, 1, '') OVER w AS next_status,
			if(next_target = '', NULL,
				leadInFrame(toUnixTimestamp64Micro(timestamp), 1, 0) OVER w - toUnixTimestamp64Micro(timestamp) - toInt64(duration_us)) AS next_gap_us
		FROM events FINAL
		WHERE ` + q.String() + ` AND method = 'tools/call' AND target != ''
		WINDOW w AS (PARTITION BY grp ORDER BY timestamp, event_id ROWS BETWEEN CURRENT ROW AND 1 FOLLOWING)`
}

func (s *AnalyticsService) GetToolUsability(ctx context.Context, req *connect.Request[monitorv1.GetToolUsabilityRequest]) (*connect.Response[monitorv1.GetToolUsabilityResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	follow := defaultFollowUp
	if f := m.GetFollowUpSeconds(); f > 0 {
		follow = min(time.Duration(f)*time.Second, maxFollowUp)
	}
	limit := int(m.GetLimit())
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	u := usabilityQuery{ch: s, serverID: m.GetServerId(), tools: m.GetTools(), follow: follow}
	if _, err := newWhere(u.serverID, "timestamp", w, nil); err != nil {
		return nil, err
	}
	res := &monitorv1.GetToolUsabilityResponse{FollowUpSeconds: uint32(follow / time.Second)}
	err = parallelErr(
		func() (err error) { res.Tools, res.Total, err = u.metrics(ctx, w, limit); return err },
		func() (err error) { res.Hops, err = u.hops(ctx, w); return err },
		func() (err error) { res.Changes, err = u.changes(ctx, w, s.now()); return err },
	)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

type usabilityQuery struct {
	ch       *AnalyticsService
	serverID string
	tools    []string
	follow   time.Duration
}

// metrics returns per-tool usability (most calls first, at most limit) and the total.
func (u usabilityQuery) metrics(ctx context.Context, w window, limit int) ([]*monitorv1.ToolUsability, *monitorv1.ToolUsability, error) {
	q, err := newWhere(u.serverID, "timestamp", w, nil)
	if err != nil {
		return nil, nil, err
	}
	// Placeholders in the order they appear: follow-up (×3), the subquery's, tools filter (×2).
	follow := u.follow.Microseconds()
	query := fmt.Sprintf(`SELECT target,
			count() AS s_calls,
			countIf(failed) AS s_errs,
			countIf(status = 'protocol_error' AND error_code = -32602) AS s_invalid,
			countIf(status = 'input_required') AS s_input,
			countIf(grp != '') AS s_in_sess,
			countIf(failed AND grp != '') AS s_failed_sess,
			countIf(failed AND grp != '' AND next_target = target AND next_gap_us <= ?) AS s_retries,
			countIf(failed AND grp != '' AND next_target = target AND next_gap_us <= ? AND next_status = 'ok') AS s_recovered,
			countIf(failed AND grp != '' AND next_target != '' AND next_target != target AND next_gap_us <= ?) AS s_hops,
			arrayMap(x -> toFloat64(x), quantilesTDigestIf(0.5, 0.95)(response_bytes, status = 'ok')) AS s_rb
		FROM (%s)
		WHERE (empty(?) OR has(?, target))
		GROUP BY target WITH ROLLUP
		ORDER BY target = '' DESC, s_calls DESC, target
		LIMIT %d`, toolCallsWithNextInSession(q), limit+1)
	args := append(append([]any{follow, follow, follow}, q.args...), u.toolsArg(), u.toolsArg())
	rows, err := u.ch.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var tools []*monitorv1.ToolUsability
	total := &monitorv1.ToolUsability{}
	for rows.Next() {
		t := &monitorv1.ToolUsability{}
		var rb []float64
		if err := rows.Scan(&t.Tool, &t.Calls, &t.Errors, &t.InvalidParams, &t.InputRequired, &t.CallsInSessions,
			&t.FailedInSessions, &t.Retries, &t.RetriesRecovered, &t.Hops, &rb); err != nil {
			return nil, nil, err
		}
		if len(rb) == 2 {
			t.ResponseBytesP50, t.ResponseBytesP95 = finite(rb[0]), finite(rb[1])
		}
		finishUsability(t)
		if t.Tool == "" {
			total = t
			continue
		}
		tools = append(tools, t)
	}
	return tools, total, rows.Err()
}

func (u usabilityQuery) toolsArg() []string {
	if u.tools == nil {
		return []string{}
	}
	return u.tools
}

// hops counts which tool agents call right after a failed call of another tool.
func (u usabilityQuery) hops(ctx context.Context, w window) ([]*monitorv1.ToolHop, error) {
	q, err := newWhere(u.serverID, "timestamp", w, nil)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT target, next_target, count() AS n FROM (%s)
		WHERE failed AND grp != '' AND next_target != '' AND next_target != target AND next_gap_us <= ?
			AND (empty(?) OR has(?, target))
		GROUP BY target, next_target ORDER BY n DESC, target, next_target LIMIT %d`, toolCallsWithNextInSession(q), maxHops)
	args := append(append([]any{}, q.args...), u.follow.Microseconds(), u.toolsArg(), u.toolsArg())
	rows, err := u.ch.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*monitorv1.ToolHop
	for rows.Next() {
		h := &monitorv1.ToolHop{}
		if err := rows.Scan(&h.From, &h.To, &h.Count); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func finite(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// finishUsability derives rates, token estimates and flags from the counts.
func finishUsability(t *monitorv1.ToolUsability) {
	ratio := func(a, b uint64) float64 {
		if b == 0 {
			return 0
		}
		return float64(a) / float64(b)
	}
	t.InvalidParamsRate = ratio(t.InvalidParams, t.Calls)
	t.InputRequiredRate = ratio(t.InputRequired, t.Calls)
	t.RetryRate = ratio(t.Retries, t.FailedInSessions)
	t.HopRate = ratio(t.Hops, t.FailedInSessions)
	t.ResponseTokensP50 = math.Round(t.ResponseBytesP50 / bytesPerToken)
	t.ResponseTokensP95 = math.Round(t.ResponseBytesP95 / bytesPerToken)
	t.Flags = usabilityFlags(t)
}

// usabilityFlags applies the thresholds of ADR 0013.
func usabilityFlags(t *monitorv1.ToolUsability) []*monitorv1.UsabilityFlag {
	var out []*monitorv1.UsabilityFlag
	add := func(kind, sev string) { out = append(out, &monitorv1.UsabilityFlag{Kind: kind, Severity: sev}) }
	if t.Calls >= usabilityMinCalls {
		switch {
		case t.InvalidParamsRate >= invalidParamsCrit:
			add("invalid_params", "critical")
		case t.InvalidParamsRate >= invalidParamsWarn:
			add("invalid_params", "warning")
		}
	}
	if t.FailedInSessions >= usabilityMinFailed {
		if t.RetryRate >= retryRateWarn {
			add("retries", "warning")
		}
		if t.HopRate >= hopRateInfo {
			add("wrong_tool_hops", "info")
		}
	}
	if t.Calls >= usabilityMinCalls && t.InputRequiredRate >= inputRequiredInfo {
		add("input_required", "info")
	}
	if t.Calls >= usabilityMinCalls {
		switch {
		case t.ResponseTokensP95 >= largeResultTokensCrit:
			add("large_results", "critical")
		case t.ResponseTokensP95 >= largeResultTokensWarn:
			add("large_results", "warning")
		}
	}
	return out
}

// Catalog change timeline.

// toolDef is the part of a catalog tool whose changes matter to agents.
type toolDef struct {
	Name         string `json:"name"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	InputSchema  string `json:"input_schema"`
	OutputSchema string `json:"output_schema"`
}

type catalogVersion struct {
	hash      string
	firstSeen time.Time
	tools     map[string]toolDef // nil when the snapshot's content has expired
}

// changes lists tool definition changes in w, newest first, with before/after metrics for
// the most recent ones.
func (u usabilityQuery) changes(ctx context.Context, w window, now time.Time) ([]*monitorv1.ToolChange, error) {
	versions, err := u.catalogVersions(ctx, w.end)
	if err != nil {
		return nil, err
	}
	all := diffCatalogVersions(versions)
	want := map[string]bool{}
	for _, t := range u.tools {
		want[t] = true
	}
	var out []*monitorv1.ToolChange
	for i := len(all) - 1; i >= 0 && len(out) < maxChanges; i-- {
		c := all[i]
		at := c.GetTime().AsTime()
		if at.Before(w.start) || at.After(w.end) || (len(want) > 0 && !want[c.GetTool()]) {
			continue
		}
		out = append(out, c)
	}
	// Before/after windows: equal length, bounded by the tool's previous and next change and now.
	type job struct {
		c             *monitorv1.ToolChange
		before, after window
	}
	var jobs []job
	for _, c := range out {
		if len(jobs) == maxComparedChanges {
			break
		}
		at := c.GetTime().AsTime()
		d := min(changeWindowMax, now.Sub(at))
		for _, o := range all {
			if o.GetTool() != c.GetTool() || o == c {
				continue
			}
			ot := o.GetTime().AsTime()
			if ot.Before(at) {
				d = min(d, at.Sub(ot))
			} else if ot.After(at) {
				d = min(d, ot.Sub(at))
			}
		}
		if d < changeWindowMin {
			continue
		}
		jobs = append(jobs, job{c: c, before: window{at.Add(-d), at}, after: window{at, at.Add(d)}})
	}
	sub := usabilityQuery{ch: u.ch, serverID: u.serverID, follow: u.follow}
	var fns []func() error
	for _, j := range jobs {
		sub := sub
		sub.tools = []string{j.c.GetTool()}
		j.c.BeforeRange = &monitorv1.TimeRange{Start: timestamppb.New(j.before.start), End: timestamppb.New(j.before.end)}
		j.c.AfterRange = &monitorv1.TimeRange{Start: timestamppb.New(j.after.start), End: timestamppb.New(j.after.end)}
		for _, side := range []struct {
			w   window
			dst **monitorv1.ToolUsability
		}{{j.before, &j.c.Before}, {j.after, &j.c.After}} {
			fns = append(fns, func() error {
				// The window's end is exclusive in spirit; a call exactly at the change belongs after.
				ww := side.w
				if side.dst == &j.c.Before {
					ww.end = ww.end.Add(-time.Microsecond)
				}
				tools, _, err := sub.metrics(ctx, ww, 1)
				if err != nil {
					return err
				}
				*side.dst = &monitorv1.ToolUsability{Tool: j.c.GetTool()}
				if len(tools) > 0 {
					*side.dst = tools[0]
				}
				return nil
			})
		}
	}
	if err := parallelErr(fns...); err != nil {
		return nil, err
	}
	return out, nil
}

// catalogVersions returns the server's catalog versions first seen up to end, oldest first,
// with their tools.
func (u usabilityQuery) catalogVersions(ctx context.Context, end time.Time) ([]catalogVersion, error) {
	rows, err := u.ch.ch.Query(ctx, fmt.Sprintf(`SELECT hash, min(first_seen) AS f FROM catalog_versions
		WHERE server_id = toUUID(?) GROUP BY hash HAVING f <= fromUnixTimestamp64Milli(?, 'UTC')
		ORDER BY f DESC, hash LIMIT %d`, maxCatalogVersionsRead), u.serverID, end.UnixMilli())
	if err != nil {
		return nil, err
	}
	var versions []catalogVersion
	for rows.Next() {
		var v catalogVersion
		if err := rows.Scan(&v.hash, &v.firstSeen); err != nil {
			rows.Close()
			return nil, err
		}
		versions = append(versions, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(versions) == 0 {
		return nil, nil
	}
	hashes := make([]string, len(versions))
	for i, v := range versions {
		hashes[i] = v.hash
	}
	rows, err = u.ch.ch.Query(ctx, `SELECT hash, tools_json FROM catalog_snapshots
		WHERE server_id = toUUID(?) AND has(?, hash) ORDER BY time DESC LIMIT 1 BY hash`, u.serverID, hashes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	content := map[string]map[string]toolDef{}
	for rows.Next() {
		var hash, raw string
		if err := rows.Scan(&hash, &raw); err != nil {
			return nil, err
		}
		content[hash] = parseCatalogTools(raw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(versions, func(i, j int) bool {
		if !versions[i].firstSeen.Equal(versions[j].firstSeen) {
			return versions[i].firstSeen.Before(versions[j].firstSeen)
		}
		return versions[i].hash < versions[j].hash
	})
	out := versions[:0]
	for _, v := range versions {
		if v.tools = content[v.hash]; v.tools != nil {
			out = append(out, v)
		}
	}
	return out, nil
}

func parseCatalogTools(raw string) map[string]toolDef {
	var list []toolDef
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil
	}
	m := make(map[string]toolDef, len(list))
	for _, t := range list {
		m[t.Name] = t
	}
	return m
}

// canonicalJSON re-encodes a JSON document with sorted keys and no insignificant whitespace,
// so schemas that differ only in formatting or key order compare equal.
func canonicalJSON(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return s
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return s
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// diffCatalogVersions compares consecutive catalog versions (oldest first) and returns one
// change per tool whose definition differs, oldest first. The first version is the baseline
// and yields no changes. A version identical in all tools (e.g. only prompts changed) yields
// none either.
func diffCatalogVersions(versions []catalogVersion) []*monitorv1.ToolChange {
	var out []*monitorv1.ToolChange
	for i := 1; i < len(versions); i++ {
		prev, cur := versions[i-1], versions[i]
		names := map[string]bool{}
		for n := range prev.tools {
			names[n] = true
		}
		for n := range cur.tools {
			names[n] = true
		}
		sorted := make([]string, 0, len(names))
		for n := range names {
			sorted = append(sorted, n)
		}
		sort.Strings(sorted)
		for _, n := range sorted {
			a, hadA := prev.tools[n]
			b, hasB := cur.tools[n]
			var changed []string
			switch {
			case !hadA:
				changed = []string{"added"}
			case !hasB:
				changed = []string{"removed"}
			default:
				if a.Title != b.Title {
					changed = append(changed, "title")
				}
				if a.Description != b.Description {
					changed = append(changed, "description")
				}
				if canonicalJSON(a.InputSchema) != canonicalJSON(b.InputSchema) {
					changed = append(changed, "input_schema")
				}
				if canonicalJSON(a.OutputSchema) != canonicalJSON(b.OutputSchema) {
					changed = append(changed, "output_schema")
				}
			}
			if len(changed) == 0 {
				continue
			}
			out = append(out, &monitorv1.ToolChange{
				Tool: n, Time: timestamppb.New(cur.firstSeen), Changed: changed,
				CatalogHash: cur.hash, PreviousCatalogHash: prev.hash,
				DescriptionBefore: a.Description, DescriptionAfter: b.Description,
				InputSchemaBefore: a.InputSchema, InputSchemaAfter: b.InputSchema,
			})
		}
	}
	return out
}

// parallelErr runs fns concurrently (at most 4 at a time) and returns the first error.
func parallelErr(fns ...func() error) error {
	errs := make([]error, len(fns))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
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
