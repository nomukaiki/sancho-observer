package monitor

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/eventmodel"
)

// dimensionColumns maps API dimensions to columns of events and of rollup-shaped sources
// (events_1m, or rawRollup for the raw-only dimensions).
var dimensionColumns = map[monitorv1.Dimension]string{
	monitorv1.Dimension_DIMENSION_METHOD:           "method",
	monitorv1.Dimension_DIMENSION_TARGET:           "target",
	monitorv1.Dimension_DIMENSION_STATUS:           "status",
	monitorv1.Dimension_DIMENSION_CLIENT_NAME:      "client_name",
	monitorv1.Dimension_DIMENSION_CLIENT_VERSION:   "client_version",
	monitorv1.Dimension_DIMENSION_PROTOCOL_VERSION: "protocol_version",
	monitorv1.Dimension_DIMENSION_TRANSPORT:        "transport",
	monitorv1.Dimension_DIMENSION_SERVER_VERSION:   "server_version",
	monitorv1.Dimension_DIMENSION_USER:             "user_id",
	monitorv1.Dimension_DIMENSION_ACCOUNT:          "account_id",
}

// rawOnlyDimensions are not in the per-minute rollup (one row per user per minute would
// multiply its size, ADR 0012); aggregates filtered or split by them read raw events through
// rawRollup, so they cover the raw-event retention only.
var rawOnlyDimensions = map[monitorv1.Dimension]bool{
	monitorv1.Dimension_DIMENSION_USER:    true,
	monitorv1.Dimension_DIMENSION_ACCOUNT: true,
}

// rawRollup pre-aggregates raw events into the shape of events_1m (plus the raw-only
// dimension columns), so statsSelect and the dimension columns work on it unchanged. The
// time conditions of a "minute" where clause apply to the minute alias.
const rawRollup = `SELECT server_id, toStartOfMinute(timestamp) AS minute, method, target, status,
	client_name, client_version, protocol_version, transport, server_version, user_id, account_id,
	count() AS calls,
	countIf(status IN ('tool_error', 'protocol_error', 'timeout')) AS errors,
	sum(duration_us) AS duration_sum_us,
	quantilesTDigestState(0.5, 0.95, 0.99)(duration_us) AS duration_q,
	sum(toUInt64(request_bytes)) AS request_bytes,
	sum(toUInt64(response_bytes)) AS response_bytes,
	uniqStateIf(user_id, user_id != '') AS users,
	uniqStateIf(account_id, account_id != '') AS accounts
	FROM events WHERE %s
	GROUP BY server_id, minute, method, target, status, client_name, client_version, protocol_version,
	transport, server_version, user_id, account_id`

func dimensionColumn(d monitorv1.Dimension) (string, error) {
	c, ok := dimensionColumns[d]
	if !ok {
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported dimension %v", d))
	}
	return c, nil
}

// window is a resolved [start, end] time range.
type window struct{ start, end time.Time }

const defaultRange = 24 * time.Hour

func resolveRange(r *monitorv1.TimeRange, now time.Time) (window, error) {
	w := window{end: now, start: now.Add(-defaultRange)}
	if r.GetEnd() != nil {
		w.end = r.GetEnd().AsTime()
	}
	if r.GetStart() != nil {
		w.start = r.GetStart().AsTime()
	}
	if !w.start.Before(w.end) {
		return w, connect.NewError(connect.CodeInvalidArgument, errors.New("range start must be before end"))
	}
	return w, nil
}

// where builds a WHERE clause for server, time window and filters. timeCol is the time
// column of the table being queried ("minute" for events_1m, "timestamp" for events).
type where struct {
	sql  []string
	args []any
	// raw is set when a filter needs a dimension that only raw events have.
	raw bool
}

func newWhere(serverID string, timeCol string, w window, filters []*monitorv1.Filter) (*where, error) {
	if _, err := uuid.Parse(serverID); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id must be a UUID"))
	}
	q := &where{}
	q.add("server_id = toUUID(?)", serverID)
	start, end := w.start, w.end
	if timeCol == "minute" {
		start = start.Truncate(time.Minute)
	}
	q.add(timeCol+" >= fromUnixTimestamp64Milli(?, 'UTC')", start.UnixMilli())
	q.add(timeCol+" <= fromUnixTimestamp64Milli(?, 'UTC')", end.UnixMilli())
	for _, f := range filters {
		col, err := dimensionColumn(f.GetDimension())
		if err != nil {
			return nil, err
		}
		if len(f.GetValues()) == 0 {
			continue
		}
		q.raw = q.raw || rawOnlyDimensions[f.GetDimension()]
		q.add("has(?, "+col+")", f.GetValues())
	}
	return q, nil
}

func (q *where) add(cond string, args ...any) {
	q.sql = append(q.sql, cond)
	q.args = append(q.args, args...)
}

func (q *where) String() string { return strings.Join(q.sql, " AND ") }

// needRaw makes rollup queries read raw events, for a split by a raw-only dimension.
func (q *where) needRaw(d monitorv1.Dimension) {
	q.raw = q.raw || rawOnlyDimensions[d]
}

// rollupFrom is the FROM clause (with the conditions) of a query over per-minute
// aggregates: events_1m, or rawRollup when a raw-only dimension is involved. Built for a
// "minute" where clause.
func (q *where) rollupFrom() string {
	if q.raw {
		return "(" + fmt.Sprintf(rawRollup, q.String()) + ")"
	}
	return "events_1m WHERE " + q.String()
}

// statsSelect aggregates events_1m rows into the columns scanned by scanStats.
// Aliases are prefixed so they never shadow events_1m columns used elsewhere in a query.
const statsSelect = `sum(calls) AS s_calls, sum(errors) AS s_errs, sum(duration_sum_us) AS s_dsum,
	arrayMap(x -> toFloat64(x), quantilesTDigestMerge(0.5, 0.95, 0.99)(duration_q)) AS s_q,
	sum(request_bytes) AS s_reqb, sum(response_bytes) AS s_respb,
	uniqMerge(users) AS s_users, uniqMerge(accounts) AS s_accts`

type statsRow struct {
	calls, errs, dsum, reqb, respb uint64
	users, accounts                uint64
	q                              []float64
}

func (r *statsRow) dest() []any {
	return []any{&r.calls, &r.errs, &r.dsum, &r.q, &r.reqb, &r.respb, &r.users, &r.accounts}
}

func (r *statsRow) proto() *monitorv1.Stats {
	s := &monitorv1.Stats{Calls: r.calls, Errors: r.errs, RequestBytes: r.reqb, ResponseBytes: r.respb,
		ActiveUsers: r.users, ActiveAccounts: r.accounts}
	if r.calls > 0 {
		s.ErrorRate = float64(r.errs) / float64(r.calls)
		s.AvgMs = float64(r.dsum) / float64(r.calls) / 1000
	}
	if len(r.q) == 3 {
		s.P50Ms, s.P95Ms, s.P99Ms = usToMs(r.q[0]), usToMs(r.q[1]), usToMs(r.q[2])
	}
	return s
}

func usToMs(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v / 1000
}

// eventColumns are selected from the raw events table and scanned by scanEvent.
const eventColumns = `toString(event_id), timestamp, ingested_at, duration_us, method, target, status, error_code, error_message,
	client_name, client_version, client_title, protocol_version, transport, trace_id, session_key,
	request_bytes, response_bytes, server_version, instance_id, attributes, arguments_json, result_json,
	user_agent, client_inferred, user_id, account_id, traits, client_capabilities, client_capabilities_known`

type scanner interface{ Scan(dest ...any) error }

func scanEvent(rows scanner) (*monitorv1.Event, time.Time, time.Time, error) {
	var (
		id, method, target, status, errMsg                       string
		clientName, clientVersion, clientTitle, proto, transport string
		traceID, session, serverVersion, instance, args, result  string
		userAgent, userID, accountID                             string
		clientInferred, capsKnown                                bool
		traits                                                   map[string]string
		caps                                                     []string
		ts, ingested                                             time.Time
		dur                                                      uint64
		errCode                                                  *int32
		reqb, respb                                              uint32
		attrs                                                    map[string]string
	)
	if err := rows.Scan(&id, &ts, &ingested, &dur, &method, &target, &status, &errCode, &errMsg,
		&clientName, &clientVersion, &clientTitle, &proto, &transport, &traceID, &session,
		&reqb, &respb, &serverVersion, &instance, &attrs, &args, &result,
		&userAgent, &clientInferred, &userID, &accountID, &traits, &caps, &capsKnown); err != nil {
		return nil, ts, ingested, err
	}
	return &monitorv1.Event{
		EventId: id, Time: timestamppb.New(ts), IngestTime: timestamppb.New(ingested),
		DurationMs: float64(dur) / 1000, Method: method, Target: target,
		Status: eventmodel.ParseStatus(status), ErrorCode: errCode, ErrorMessage: errMsg,
		Client:          &mcpv1.ClientInfo{Name: clientName, Version: clientVersion, Title: clientTitle},
		ProtocolVersion: proto, Transport: eventmodel.ParseTransport(transport),
		TraceId: traceID, SessionKey: session, RequestBytes: reqb, ResponseBytes: respb,
		ServerVersion: serverVersion, InstanceId: instance, Attributes: attrs,
		ArgumentsJson: args, ResultJson: result,
		UserAgent: userAgent, ClientInferred: clientInferred,
		UserId: userID, AccountId: accountID, Traits: traits,
		ClientCapabilities: caps, ClientCapabilitiesKnown: capsKnown,
	}, ts, ingested, nil
}

// autoStep picks a bucket size giving roughly 120 buckets.
func autoStep(w window, requested uint32) uint32 {
	if requested >= 60 {
		return requested
	}
	span := w.end.Sub(w.start).Seconds()
	for _, s := range []uint32{60, 300, 600, 900, 1800, 3600, 3 * 3600, 6 * 3600, 12 * 3600, 86400, 7 * 86400} {
		if span/float64(s) <= 150 {
			return s
		}
	}
	return 7 * 86400
}
