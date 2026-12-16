package monitor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
)

// SignalsService answers what clients support and how calls were rated (ADR 0015) from raw
// events and the feedback table. Every request carries server_id, which TenantInterceptor
// checks, and every query filters by it.
type SignalsService struct {
	ch  driver.Conn
	now func() time.Time
	// pg, if set, lets the improvement brief list the server's experiments (ADR 0023).
	pg *pgxpool.Pool
}

var _ monitorv1connect.SignalsServiceHandler = (*SignalsService)(nil)

func NewSignalsService(ch driver.Conn) *SignalsService {
	return &SignalsService{ch: ch, now: time.Now}
}

// WithExperiments lets the improvement brief list the server's improvement experiments.
func (s *SignalsService) WithExperiments(pg *pgxpool.Pool) *SignalsService {
	s.pg = pg
	return s
}

const (
	maxTopClients = 5
	nilUUID       = "00000000-0000-0000-0000-000000000000"
	// feedbackLookback is how far before a feedback range events are looked up to find the
	// target of feedback that names only its event (feedback may arrive up to the
	// collector's accepted past window after the call).
	feedbackLookback = 7 * 24 * time.Hour
	// maxEventFeedback bounds Event.feedback.
	maxEventFeedback = 10
)

func (s *SignalsService) GetClientCapabilities(ctx context.Context, req *connect.Request[monitorv1.GetClientCapabilitiesRequest]) (*connect.Response[monitorv1.GetClientCapabilitiesResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	q, err := newWhere(m.GetServerId(), "timestamp", w, m.GetFilters())
	if err != nil {
		return nil, err
	}
	limit := int(m.GetLimit())
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	res := &monitorv1.GetClientCapabilitiesResponse{}
	if err := s.ch.QueryRow(ctx, `SELECT count() AS s_total, countIf(client_capabilities_known) AS s_known
		FROM events WHERE `+q.String(), q.args...).Scan(&res.TotalCalls, &res.KnownCalls); err != nil {
		return nil, err
	}
	if res.KnownCalls == 0 {
		return connect.NewResponse(res), nil
	}
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT s_cap, count() AS s_calls,
			uniqExactIf(client_name, client_name != '') AS s_clients,
			topKIf(%d)(client_name, client_name != '') AS s_top
		FROM events ARRAY JOIN client_capabilities AS s_cap
		WHERE %s AND client_capabilities_known
		GROUP BY s_cap ORDER BY s_calls DESC, s_cap LIMIT %d`, maxTopClients, q, limit), q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r := &monitorv1.ClientCapabilityRow{}
		if err := rows.Scan(&r.Capability, &r.Calls, &r.Clients, &r.TopClients); err != nil {
			return nil, err
		}
		r.Share = float64(r.Calls) / float64(res.KnownCalls)
		res.Rows = append(res.Rows, r)
	}
	return connect.NewResponse(res), rows.Err()
}

// resolvedFeedback returns a subquery over the server's feedback in w with columns s_id,
// s_time, s_rating, s_reason, s_target, s_event, s_session, s_attrs and the agent survey
// columns (s_source, s_outcome, s_campaign, s_version, s_client, s_keys, s_choices, s_texts,
// s_used; ADR 0016). Feedback without a
// target takes the target of the event it names.
func resolvedFeedback(serverID string, w window) (string, []any) {
	from, to := w.start.UnixMilli(), w.end.UnixMilli()
	lookback := w.start.Add(-feedbackLookback).UnixMilli()
	sql := `SELECT toString(f.feedback_id) AS s_id, f.timestamp AS s_time, f.rating AS s_rating, f.reason AS s_reason,
			if(f.target != '', f.target, e.s_event_target) AS s_target,
			if(f.event_id = toUUID('` + nilUUID + `'), '', toString(f.event_id)) AS s_event,
			f.session_key AS s_session, f.attributes AS s_attrs,
			if(f.source = '', 'sdk_api', f.source) AS s_source, f.outcome AS s_outcome, f.campaign_id AS s_campaign,
			f.server_version AS s_version, f.client_name AS s_client,
			f.answer_keys AS s_keys, f.answer_choices AS s_choices, f.answer_texts AS s_texts, f.used_instead AS s_used
		FROM feedback AS f
		LEFT JOIN (
			SELECT event_id AS s_join_id, any(target) AS s_event_target FROM events
			WHERE server_id = toUUID(?)
				AND timestamp >= fromUnixTimestamp64Milli(?, 'UTC') AND timestamp <= fromUnixTimestamp64Milli(?, 'UTC')
				AND event_id IN (
					SELECT event_id FROM feedback
					WHERE server_id = toUUID(?) AND target = '' AND event_id != toUUID('` + nilUUID + `')
						AND timestamp >= fromUnixTimestamp64Milli(?, 'UTC') AND timestamp <= fromUnixTimestamp64Milli(?, 'UTC'))
			GROUP BY event_id
		) AS e ON f.event_id = e.s_join_id
		WHERE f.server_id = toUUID(?)
			AND f.timestamp >= fromUnixTimestamp64Milli(?, 'UTC') AND f.timestamp <= fromUnixTimestamp64Milli(?, 'UTC')`
	return sql, []any{serverID, lookback, to, serverID, from, to, serverID, from, to}
}

const feedbackStats = `uniqExact(s_id) AS s_fb,
	uniqExactIf(s_id, s_rating = 'positive') AS s_pos,
	uniqExactIf(s_id, s_rating = 'negative') AS s_neg,
	uniqExactIf(s_event, s_event != '') AS s_rated`

func (s *SignalsService) GetFeedbackSummary(ctx context.Context, req *connect.Request[monitorv1.GetFeedbackSummaryRequest]) (*connect.Response[monitorv1.GetFeedbackSummaryResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	// Validates server_id; also used for the call counts from the rollup.
	calls, err := newWhere(m.GetServerId(), "minute", w, nil)
	if err != nil {
		return nil, err
	}
	limit := int(m.GetLimit())
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	sub, args := resolvedFeedback(m.GetServerId(), w)
	cond := "1"
	if len(m.GetTargets()) > 0 {
		cond = "has(?, s_target)"
		args = append(args, m.GetTargets())
	}
	if src := m.GetSource(); src != "" {
		if !validFeedbackSource(src) {
			return nil, errFeedbackSource
		}
		cond += " AND s_source = ?"
		args = append(args, src)
	}
	calls.add("target != ''")
	if len(m.GetTargets()) > 0 {
		calls.add("has(?, target)", m.GetTargets())
	}

	res := &monitorv1.GetFeedbackSummaryResponse{Total: &monitorv1.FeedbackSummaryRow{}}
	t := res.Total
	if err := s.ch.QueryRow(ctx, `SELECT `+feedbackStats+` FROM (`+sub+`) WHERE `+cond, args...).
		Scan(&t.Feedback, &t.Positive, &t.Negative, &t.RatedCalls); err != nil {
		return nil, err
	}
	if t.Feedback == 0 {
		return connect.NewResponse(res), nil
	}
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT s_target, %s FROM (%s) WHERE %s
		GROUP BY s_target ORDER BY s_fb DESC, s_target LIMIT %d`, feedbackStats, sub, cond, limit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byTarget := map[string]*monitorv1.FeedbackSummaryRow{}
	for rows.Next() {
		r := &monitorv1.FeedbackSummaryRow{}
		if err := rows.Scan(&r.Target, &r.Feedback, &r.Positive, &r.Negative, &r.RatedCalls); err != nil {
			return nil, err
		}
		res.Rows = append(res.Rows, r)
		byTarget[r.Target] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	crows, err := s.ch.Query(ctx, `SELECT target, sum(calls) AS s_calls FROM events_1m WHERE `+calls.String()+` GROUP BY target`, calls.args...)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	for crows.Next() {
		var target string
		var n uint64
		if err := crows.Scan(&target, &n); err != nil {
			return nil, err
		}
		t.Calls += n
		if r := byTarget[target]; r != nil {
			r.Calls = n
		}
	}
	if err := crows.Err(); err != nil {
		return nil, err
	}
	for _, r := range append(res.Rows, t) {
		fillFeedbackRates(r)
	}
	return connect.NewResponse(res), nil
}

var errFeedbackSource = connect.NewError(connect.CodeInvalidArgument, errors.New(`source must be "sdk_api", "agent_tool", "agent_follow_up", "agent_debrief" or empty`))

func validFeedbackSource(s string) bool {
	switch s {
	case "sdk_api", "agent_tool", "agent_follow_up", "agent_debrief":
		return true
	}
	return false
}

func fillFeedbackRates(r *monitorv1.FeedbackSummaryRow) {
	if r.Calls > 0 {
		r.FeedbackRate = min(float64(r.RatedCalls)/float64(r.Calls), 1)
	}
	if n := r.Positive + r.Negative; n > 0 {
		r.PositiveShare = float64(r.Positive) / float64(n)
	}
}

func (s *SignalsService) ListFeedback(ctx context.Context, req *connect.Request[monitorv1.ListFeedbackRequest]) (*connect.Response[monitorv1.ListFeedbackResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	if _, err := newWhere(m.GetServerId(), "timestamp", w, nil); err != nil {
		return nil, err
	}
	switch m.GetRating() {
	case "", "positive", "negative":
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(`rating must be "positive", "negative" or empty`))
	}
	size := int(m.GetPageSize())
	if size <= 0 {
		size = 50
	}
	size = min(size, 500)
	sub, args := resolvedFeedback(m.GetServerId(), w)
	q := &where{}
	q.add("1")
	if m.GetTarget() != "" {
		q.add("s_target = ?", m.GetTarget())
	}
	if m.GetRating() != "" {
		q.add("s_rating = ?", m.GetRating())
	}
	if src := m.GetSource(); src != "" {
		if !validFeedbackSource(src) {
			return nil, errFeedbackSource
		}
		q.add("s_source = ?", src)
	}
	if m.GetServerVersion() != "" {
		q.add("s_version = ?", m.GetServerVersion())
	}
	if m.GetCampaignId() != "" {
		q.add("s_campaign = ?", m.GetCampaignId())
	}
	if tok := m.GetPageToken(); tok != "" {
		ts, id, err := decodePageToken(tok)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
		q.add("(s_time, s_id) < (fromUnixTimestamp64Micro(?, 'UTC'), ?)", ts, id)
	}
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT s_id, s_time, s_rating, s_reason, s_target, s_event, s_session, s_attrs,
			s_source, s_outcome, s_campaign, s_version, s_client, s_keys, s_choices, s_texts, s_used
		FROM (%s) WHERE %s ORDER BY s_time DESC, s_id DESC LIMIT 1 BY s_id LIMIT %d`, sub, q, size+1), append(args, q.args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.ListFeedbackResponse{}
	var lastTS time.Time
	for rows.Next() {
		it := &monitorv1.FeedbackItem{}
		var ts time.Time
		var keys, choices, texts, used []string
		if err := rows.Scan(&it.FeedbackId, &ts, &it.Rating, &it.Reason, &it.Target, &it.EventId, &it.SessionKey, &it.Attributes,
			&it.Source, &it.Outcome, &it.CampaignId, &it.ServerVersion, &it.ClientName, &keys, &choices, &texts, &used); err != nil {
			return nil, err
		}
		it.Answers = agentAnswers(keys, choices, texts, used)
		if len(res.Feedback) == size {
			res.NextPageToken = encodePageToken(lastTS, res.Feedback[size-1].FeedbackId)
			break
		}
		it.Time = timestamppb.New(ts)
		res.Feedback = append(res.Feedback, it)
		lastTS = ts
	}
	return connect.NewResponse(res), rows.Err()
}

// attachFeedback fills Event.feedback for a page of the server's events.
func attachFeedback(ctx context.Context, ch driver.Conn, serverID string, events []*monitorv1.Event) error {
	if len(events) == 0 {
		return nil
	}
	ids := make([]string, len(events))
	byID := make(map[string]*monitorv1.Event, len(events))
	oldest := events[0].GetTime().AsTime()
	for i, e := range events {
		ids[i] = e.GetEventId()
		byID[e.GetEventId()] = e
		if t := e.GetTime().AsTime(); t.Before(oldest) {
			oldest = t
		}
	}
	rows, err := ch.Query(ctx, fmt.Sprintf(`SELECT toString(event_id) AS s_event, toString(feedback_id) AS s_id, timestamp, rating, reason, attributes
		FROM feedback
		WHERE server_id = toUUID(?) AND timestamp >= fromUnixTimestamp64Milli(?, 'UTC')
			AND has(arrayMap(x -> toUUID(x), ?), event_id)
		ORDER BY timestamp DESC, s_id DESC LIMIT %d BY s_event`, maxEventFeedback),
		serverID, oldest.Add(-time.Hour).UnixMilli(), ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{} // SDK retries can leave duplicates until ClickHouse merges them
	for rows.Next() {
		var eventID string
		var ts time.Time
		f := &monitorv1.EventFeedback{}
		if err := rows.Scan(&eventID, &f.FeedbackId, &ts, &f.Rating, &f.Reason, &f.Attributes); err != nil {
			return err
		}
		if seen[f.FeedbackId] {
			continue
		}
		seen[f.FeedbackId] = true
		f.Time = timestamppb.New(ts)
		if e := byID[eventID]; e != nil {
			e.Feedback = append(e.Feedback, f)
		}
	}
	return rows.Err()
}

// agentAnswers rebuilds survey answers from the stored parallel arrays; used_instead tools
// are attached to the used_instead answer.
func agentAnswers(keys, choices, texts, used []string) []*monitorv1.AgentAnswer {
	if len(choices) != len(keys) || len(texts) != len(keys) {
		return nil
	}
	out := make([]*monitorv1.AgentAnswer, len(keys))
	for i, k := range keys {
		out[i] = &monitorv1.AgentAnswer{Key: k, Choice: choices[i], Text: texts[i]}
		if k == "used_instead" {
			out[i].Tools = used
		}
	}
	return out
}
