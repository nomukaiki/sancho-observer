package monitor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/eventmodel"
)

// Session outcome RPCs (ADR 0014). Sessions are computed at query time from raw events:
// ClickHouse returns the calls ordered by session group, Go splits them at idle gaps and
// classifies them (sessionize.go).

// sessionMethods are the methods that count as calls of a session. Discovery and
// housekeeping requests (initialize, tools/list, ping, …) neither help nor hurt an agent,
// and a trailing ping must not hide that the last real call failed.
const sessionMethods = `('tools/call', 'prompts/get', 'resources/read')`

// sessionGroupExpr and sessionKeyExpr name a call's session group; sessionGrouped keeps
// only calls that have one. Instances group only stdio servers, which serve one client
// per process; a Streamable HTTP instance serves many clients at once.
const (
	sessionGroupExpr = `multiIf(session_key != '', 1, trace_id != '', 2, 3)`
	sessionKeyExpr   = `multiIf(session_key != '', session_key, trace_id != '', trace_id, instance_id)`
	sessionGrouped   = `(session_key != '' OR trace_id != '' OR (transport = 'stdio' AND instance_id != ''))`
)

// sessionFilterDimensions are the dimensions that are constant within a session. Filtering
// by tool or status would cut sessions apart and change their outcome.
var sessionFilterDimensions = map[monitorv1.Dimension]bool{
	monitorv1.Dimension_DIMENSION_CLIENT_NAME:      true,
	monitorv1.Dimension_DIMENSION_CLIENT_VERSION:   true,
	monitorv1.Dimension_DIMENSION_PROTOCOL_VERSION: true,
	monitorv1.Dimension_DIMENSION_TRANSPORT:        true,
	monitorv1.Dimension_DIMENSION_SERVER_VERSION:   true,
}

func checkSessionFilters(fs []*monitorv1.Filter) error {
	for _, f := range fs {
		if !sessionFilterDimensions[f.GetDimension()] {
			return connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("sessions cannot be filtered by %v; use client, client version, protocol, transport or server version", f.GetDimension()))
		}
	}
	return nil
}

func resolveIdle(seconds uint32) (time.Duration, error) {
	if seconds == 0 {
		return defaultIdleWindow, nil
	}
	d := time.Duration(seconds) * time.Second
	if d < minIdleWindow || d > maxIdleWindow {
		return 0, connect.NewError(connect.CodeInvalidArgument, errors.New("idle_seconds must be between 60 and 86400"))
	}
	return d, nil
}

// sessionQuery is the resolved common part of the session requests.
type sessionQuery struct {
	serverID string
	w        window
	where    *where
	idle     time.Duration
	horizon  time.Time // end of the range, at most now
}

func (s *AnalyticsService) prepareSessions(serverID string, r *monitorv1.TimeRange, fs []*monitorv1.Filter, idleSeconds uint32) (*sessionQuery, error) {
	now := s.now()
	w, err := resolveRange(r, now)
	if err != nil {
		return nil, err
	}
	if err := checkSessionFilters(fs); err != nil {
		return nil, err
	}
	idle, err := resolveIdle(idleSeconds)
	if err != nil {
		return nil, err
	}
	q, err := newWhere(serverID, "timestamp", w, fs)
	if err != nil {
		return nil, err
	}
	h := w.end
	if now.Before(h) {
		h = now
	}
	return &sessionQuery{serverID: serverID, w: w, where: q, idle: idle, horizon: h}, nil
}

// loadSessions reads the range's calls and returns its classified sessions. truncated is
// set when the range held more than maxSessionRowsScan calls.
func (s *AnalyticsService) loadSessions(ctx context.Context, sq *sessionQuery) (sessions []*session, truncated bool, err error) {
	query := fmt.Sprintf(`SELECT %s AS s_kind, %s AS s_key, timestamp, duration_us, toString(event_id), target, status, client_name, client_version
		FROM events WHERE %s AND method IN %s AND %s
		ORDER BY s_kind, s_key, timestamp, event_id LIMIT %d`,
		sessionGroupExpr, sessionKeyExpr, sq.where, sessionMethods, sessionGrouped, maxSessionRowsScan+1)
	rows, err := s.ch.Query(ctx, query, sq.where.args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	z := &sessionizer{idle: sq.idle, emit: func(x *session) {
		classify(x, sq.horizon, sq.idle)
		sessions = append(sessions, x)
	}}
	n := 0
	for rows.Next() {
		var c sessionCall
		var dur uint64
		if err := rows.Scan(&c.kind, &c.key, &c.at, &dur, &c.eventID, &c.target, &c.status, &c.client, &c.version); err != nil {
			return nil, false, err
		}
		if n++; n > maxSessionRowsScan {
			truncated = true
			break
		}
		c.dur = time.Duration(dur) * time.Microsecond
		z.add(c)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if truncated {
		z.drop() // the last group may be incomplete
	} else {
		z.flush()
	}
	return sessions, truncated, nil
}

func (s *AnalyticsService) GetSessionOutcomes(ctx context.Context, req *connect.Request[monitorv1.GetSessionOutcomesRequest]) (*connect.Response[monitorv1.GetSessionOutcomesResponse], error) {
	m := req.Msg
	sq, err := s.prepareSessions(m.GetServerId(), m.GetRange(), m.GetFilters(), m.GetIdleSeconds())
	if err != nil {
		return nil, err
	}
	step := autoStep(sq.w, m.GetStepSeconds())
	if sq.w.end.Sub(sq.w.start)/time.Duration(step)/time.Second > 2000 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many buckets; increase step_seconds"))
	}
	limit := int(m.GetLimit())
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	sessions, truncated, err := s.loadSessions(ctx, sq)
	if err != nil {
		return nil, err
	}
	var ungrouped uint64
	if err := s.ch.QueryRow(ctx, fmt.Sprintf(`SELECT count() FROM events WHERE %s AND method IN %s AND NOT %s`,
		sq.where, sessionMethods, sessionGrouped), sq.where.args...).Scan(&ungrouped); err != nil {
		return nil, err
	}
	res := summarizeSessions(sessions, sq.w, step, limit)
	res.IdleSeconds = uint32(sq.idle / time.Second)
	res.UngroupedCalls = ungrouped
	res.Truncated = truncated
	return connect.NewResponse(res), nil
}

// summarizeSessions builds the outcome mix, its series and the per-client and per-tool rows.
func summarizeSessions(sessions []*session, w window, step uint32, limit int) *monitorv1.GetSessionOutcomesResponse {
	res := &monitorv1.GetSessionOutcomesResponse{Totals: sessionStats(sessions), StepSeconds: step}

	// Series by the bucket of each session's first call, zero-filled.
	first := w.start.Unix() - w.start.Unix()%int64(step)
	buckets := map[int64]*monitorv1.SessionOutcomeCounts{}
	for _, x := range sessions {
		t := x.start().Unix() - x.start().Unix()%int64(step)
		if buckets[t] == nil {
			buckets[t] = &monitorv1.SessionOutcomeCounts{}
		}
		countOutcome(buckets[t], x.outcome)
	}
	for t := first; t <= w.end.Unix(); t += int64(step) {
		c := buckets[t]
		if c == nil {
			c = &monitorv1.SessionOutcomeCounts{}
		}
		res.Series = append(res.Series, &monitorv1.SessionOutcomeBucket{Time: timestamppb.New(time.Unix(t, 0)), Outcomes: c})
	}

	// Per client (of the first call).
	byClient := map[string][]*session{}
	for _, x := range sessions {
		byClient[x.calls[0].client] = append(byClient[x.calls[0].client], x)
	}
	for k, ss := range byClient {
		res.ByClient = append(res.ByClient, &monitorv1.SessionOutcomeRow{Key: k, Stats: sessionStats(ss)})
	}
	sort.Slice(res.ByClient, func(i, j int) bool {
		a, b := res.ByClient[i].GetStats().GetOutcomes().GetSessions(), res.ByClient[j].GetStats().GetOutcomes().GetSessions()
		if a != b {
			return a > b
		}
		return res.ByClient[i].GetKey() < res.ByClient[j].GetKey()
	})
	if len(res.ByClient) > limit {
		res.ByClient = res.ByClient[:limit]
	}

	// Per tool.
	tools := map[string]*monitorv1.SessionToolRow{}
	row := func(t string) *monitorv1.SessionToolRow {
		r := tools[t]
		if r == nil {
			r = &monitorv1.SessionToolRow{Tool: t, Ended: &monitorv1.SessionOutcomeCounts{}}
			tools[t] = r
		}
		return r
	}
	for _, x := range sessions {
		seen := map[string]bool{}
		for _, c := range x.calls {
			if !seen[c.target] {
				seen[c.target] = true
				row(c.target).Sessions++
			}
		}
		countOutcome(row(x.last().target).Ended, x.outcome)
		if x.struggleTool != "" && (x.outcome == outcomeStruggling || x.outcome == outcomeAbandoned) {
			row(x.struggleTool).Struggled++
		}
	}
	for _, r := range tools {
		res.ByTool = append(res.ByTool, r)
	}
	sort.Slice(res.ByTool, func(i, j int) bool {
		a, b := res.ByTool[i], res.ByTool[j]
		if a.GetEnded().GetAbandoned() != b.GetEnded().GetAbandoned() {
			return a.GetEnded().GetAbandoned() > b.GetEnded().GetAbandoned()
		}
		if a.GetStruggled() != b.GetStruggled() {
			return a.GetStruggled() > b.GetStruggled()
		}
		if a.GetSessions() != b.GetSessions() {
			return a.GetSessions() > b.GetSessions()
		}
		return a.GetTool() < b.GetTool()
	})
	if len(res.ByTool) > limit {
		res.ByTool = res.ByTool[:limit]
	}
	return res
}

func countOutcome(c *monitorv1.SessionOutcomeCounts, o sessionOutcome) {
	c.Sessions++
	switch o {
	case outcomeClean:
		c.Clean++
	case outcomeStruggling:
		c.Struggling++
	case outcomeAbandoned:
		c.Abandoned++
	case outcomeOngoing:
		c.Ongoing++
	}
}

func sessionStats(sessions []*session) *monitorv1.SessionStats {
	st := &monitorv1.SessionStats{Outcomes: &monitorv1.SessionOutcomeCounts{}}
	if len(sessions) == 0 {
		return st
	}
	calls := make([]float64, 0, len(sessions))
	durs := make([]float64, 0, len(sessions))
	var sumCalls, sumDur float64
	for _, x := range sessions {
		countOutcome(st.Outcomes, x.outcome)
		n := float64(len(x.calls))
		d := float64(x.duration()) / float64(time.Millisecond)
		calls, durs = append(calls, n), append(durs, d)
		sumCalls += n
		sumDur += d
	}
	slices.Sort(calls)
	slices.Sort(durs)
	n := float64(len(sessions))
	st.Calls = uint64(sumCalls)
	st.AvgCalls = sumCalls / n
	st.P50Calls, st.P95Calls = uint32(percentile(calls, 0.5)), uint32(percentile(calls, 0.95))
	st.AvgDurationMs = sumDur / n
	st.P50DurationMs, st.P95DurationMs = percentile(durs, 0.5), percentile(durs, 0.95)
	return st
}

// percentile returns the nearest-rank percentile of sorted values.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

var outcomeProto = map[sessionOutcome]monitorv1.SessionOutcome{
	outcomeClean:      monitorv1.SessionOutcome_SESSION_OUTCOME_CLEAN,
	outcomeStruggling: monitorv1.SessionOutcome_SESSION_OUTCOME_STRUGGLING,
	outcomeAbandoned:  monitorv1.SessionOutcome_SESSION_OUTCOME_ABANDONED,
	outcomeOngoing:    monitorv1.SessionOutcome_SESSION_OUTCOME_ONGOING,
}

var signalProto = map[sessionSignal]monitorv1.SessionSignal{
	signalRepeatedFailures: monitorv1.SessionSignal_SESSION_SIGNAL_REPEATED_FAILURES,
	signalLoop:             monitorv1.SessionSignal_SESSION_SIGNAL_LOOP,
	signalLowDiversity:     monitorv1.SessionSignal_SESSION_SIGNAL_LOW_DIVERSITY,
	signalRecovered:        monitorv1.SessionSignal_SESSION_SIGNAL_RECOVERED,
	signalEndedOnFailure:   monitorv1.SessionSignal_SESSION_SIGNAL_ENDED_ON_FAILURE,
}

func (x *session) proto() *monitorv1.SessionSummary {
	first, last := x.calls[0], x.last()
	out := &monitorv1.SessionSummary{
		Ref: &monitorv1.SessionRef{Kind: monitorv1.SessionKeyKind(x.kind), Key: x.key,
			Start: timestamppb.New(first.at), End: timestamppb.New(last.at)},
		Outcome: outcomeProto[x.outcome], Calls: uint32(len(x.calls)), Failures: uint32(x.failures),
		DistinctTools: uint32(x.distinct), DurationMs: float64(x.duration()) / float64(time.Millisecond),
		Client:    &mcpv1.ClientInfo{Name: first.client, Version: first.version},
		FirstTool: first.target, LastTool: last.target, LastStatus: eventmodel.ParseStatus(last.status),
		StruggleTool: x.struggleTool,
	}
	for _, sg := range x.signals {
		out.Signals = append(out.Signals, signalProto[sg])
	}
	return out
}

func (s *AnalyticsService) ListSessions(ctx context.Context, req *connect.Request[monitorv1.ListSessionsRequest]) (*connect.Response[monitorv1.ListSessionsResponse], error) {
	m := req.Msg
	sq, err := s.prepareSessions(m.GetServerId(), m.GetRange(), m.GetFilters(), m.GetIdleSeconds())
	if err != nil {
		return nil, err
	}
	limit := int(m.GetLimit())
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 500)
	sessions, truncated, err := s.loadSessions(ctx, sq)
	if err != nil {
		return nil, err
	}
	res := &monitorv1.ListSessionsResponse{Truncated: truncated, IdleSeconds: uint32(sq.idle / time.Second)}
	res.Sessions = filterSessions(sessions, m.GetOutcomes(), m.GetTool(), limit, &res.Total)
	return connect.NewResponse(res), nil
}

// filterSessions keeps sessions with one of outcomes (all when empty) that called tool (any
// when empty), most recently active first, and returns the first limit of them.
func filterSessions(sessions []*session, outcomes []monitorv1.SessionOutcome, tool string, limit int, total *uint64) []*monitorv1.SessionSummary {
	var keep []*session
	for _, x := range sessions {
		if len(outcomes) > 0 && !slices.Contains(outcomes, outcomeProto[x.outcome]) {
			continue
		}
		if tool != "" && !slices.ContainsFunc(x.calls, func(c sessionCall) bool { return c.target == tool }) {
			continue
		}
		keep = append(keep, x)
	}
	sort.SliceStable(keep, func(i, j int) bool { return keep[i].last().at.After(keep[j].last().at) })
	*total = uint64(len(keep))
	out := make([]*monitorv1.SessionSummary, 0, min(len(keep), limit))
	for _, x := range keep[:min(len(keep), limit)] {
		out = append(out, x.proto())
	}
	return out
}

func (s *AnalyticsService) ListSessionEvents(ctx context.Context, req *connect.Request[monitorv1.ListSessionEventsRequest]) (*connect.Response[monitorv1.ListSessionEventsResponse], error) {
	m := req.Msg
	ref := m.GetRef()
	if ref.GetKey() == "" || ref.GetStart() == nil || ref.GetEnd() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("ref needs kind, key, start and end (from ListSessions)"))
	}
	// The end is the last call's timestamp (microseconds); the filter has millisecond precision.
	w := window{start: ref.GetStart().AsTime(), end: ref.GetEnd().AsTime().Add(time.Millisecond)}
	if !w.start.Before(w.end) || w.end.Sub(w.start) > 31*24*time.Hour {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("ref start must be before end, at most 31 days apart"))
	}
	q, err := newWhere(m.GetServerId(), "timestamp", w, nil)
	if err != nil {
		return nil, err
	}
	switch ref.GetKind() {
	case monitorv1.SessionKeyKind_SESSION_KEY_KIND_SESSION_KEY:
		q.add("session_key = ?", ref.GetKey())
	case monitorv1.SessionKeyKind_SESSION_KEY_KIND_TRACE:
		q.add("session_key = '' AND trace_id = ?", ref.GetKey())
	case monitorv1.SessionKeyKind_SESSION_KEY_KIND_INSTANCE:
		q.add("session_key = '' AND trace_id = '' AND transport = 'stdio' AND instance_id = ?", ref.GetKey())
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("unknown session kind"))
	}
	limit := int(m.GetLimit())
	if limit <= 0 {
		limit = 500
	}
	limit = min(limit, 1000)
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT %s FROM events WHERE %s ORDER BY timestamp, event_id LIMIT %d`,
		eventColumns, q, limit+1), q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.ListSessionEventsResponse{}
	seen := map[string]bool{}
	for rows.Next() {
		ev, _, _, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		if seen[ev.GetEventId()] { // SDK retry not merged yet
			continue
		}
		seen[ev.GetEventId()] = true
		if len(res.Events) == limit {
			res.Truncated = true
			break
		}
		res.Events = append(res.Events, ev)
	}
	return connect.NewResponse(res), rows.Err()
}
