package monitor

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
)

// AnalyticsService answers historical queries from ClickHouse. Aggregates come from the
// per-minute rollup (events_1m); event lists and transitions read raw events.
type AnalyticsService struct {
	ch  driver.Conn
	now func() time.Time
}

var _ monitorv1connect.AnalyticsServiceHandler = (*AnalyticsService)(nil)

func NewAnalyticsService(ch driver.Conn) *AnalyticsService {
	return &AnalyticsService{ch: ch, now: time.Now}
}

func (s *AnalyticsService) GetOverview(ctx context.Context, req *connect.Request[monitorv1.GetOverviewRequest]) (*connect.Response[monitorv1.GetOverviewResponse], error) {
	w, err := resolveRange(req.Msg.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	q, err := newWhere(req.Msg.GetServerId(), "minute", w, req.Msg.GetFilters())
	if err != nil {
		return nil, err
	}
	var st statsRow
	var clients, targets, toolCalls, inputRequired uint64
	query := `SELECT ` + statsSelect + `,
		uniqExact(client_name) AS clients,
		uniqExactIf(target, target != '') AS targets,
		sumIf(calls, method = 'tools/call') AS tool_calls,
		sumIf(calls, status = 'input_required') AS input_required
		FROM ` + q.rollupFrom()
	dest := append(st.dest(), &clients, &targets, &toolCalls, &inputRequired)
	if err := s.ch.QueryRow(ctx, query, q.args...).Scan(dest...); err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.GetOverviewResponse{
		Stats: st.proto(), DistinctClients: clients, DistinctTargets: targets,
		ToolCalls: toolCalls, InputRequired: inputRequired,
	}), nil
}

func (s *AnalyticsService) topKeys(ctx context.Context, q *where, col string, limit int) ([]string, error) {
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT %s AS k FROM %s GROUP BY k ORDER BY sum(calls) DESC LIMIT %d`, col, q.rollupFrom(), limit), q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// OtherKey is the series key that merges values beyond the requested limit.
const OtherKey = "(other)"

func (s *AnalyticsService) GetTimeSeries(ctx context.Context, req *connect.Request[monitorv1.GetTimeSeriesRequest]) (*connect.Response[monitorv1.GetTimeSeriesResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	step := autoStep(w, m.GetStepSeconds())
	if w.end.Sub(w.start)/time.Duration(step)/time.Second > 2000 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many buckets; increase step_seconds"))
	}
	q, err := newWhere(m.GetServerId(), "minute", w, m.GetFilters())
	if err != nil {
		return nil, err
	}

	keyExpr := "''"
	args := []any{}
	if m.GetGroupBy() != monitorv1.Dimension_DIMENSION_UNSPECIFIED {
		col, err := dimensionColumn(m.GetGroupBy())
		if err != nil {
			return nil, err
		}
		q.needRaw(m.GetGroupBy())
		limit := int(m.GetLimit())
		if limit <= 0 || limit > 50 {
			limit = 8
		}
		keys, err := s.topKeys(ctx, q, col, limit)
		if err != nil {
			return nil, err
		}
		keyExpr = fmt.Sprintf("if(has(?, %s), %s, '%s')", col, col, OtherKey)
		args = append(args, keys)
	}
	args = append(args, q.args...)
	query := fmt.Sprintf(`SELECT toUnixTimestamp(toStartOfInterval(minute, INTERVAL %d SECOND)) AS t, %s AS k, %s
		FROM %s GROUP BY t, k ORDER BY k, t`, step, keyExpr, statsSelect, q.rollupFrom())
	rows, err := s.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byKey := map[string]map[int64]*monitorv1.Stats{}
	for rows.Next() {
		var t uint32
		var k string
		var st statsRow
		if err := rows.Scan(append([]any{&t, &k}, st.dest()...)...); err != nil {
			return nil, err
		}
		if byKey[k] == nil {
			byKey[k] = map[int64]*monitorv1.Stats{}
		}
		byKey[k][int64(t)] = st.proto()
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Emit dense series (zero-filled) so clients can plot directly.
	first := w.start.Unix() - w.start.Unix()%int64(step)
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	res := &monitorv1.GetTimeSeriesResponse{StepSeconds: step}
	for _, k := range keys {
		ser := &monitorv1.TimeSeries{Key: k}
		for t := first; t <= w.end.Unix(); t += int64(step) {
			st := byKey[k][t]
			if st == nil {
				st = &monitorv1.Stats{}
			}
			ser.Points = append(ser.Points, &monitorv1.TimeSeriesPoint{Time: timestamppb.New(time.Unix(t, 0)), Stats: st})
		}
		res.Series = append(res.Series, ser)
	}
	return connect.NewResponse(res), nil
}

func (s *AnalyticsService) GetBreakdown(ctx context.Context, req *connect.Request[monitorv1.GetBreakdownRequest]) (*connect.Response[monitorv1.GetBreakdownResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	col, err := dimensionColumn(m.GetDimension())
	if err != nil {
		return nil, err
	}
	q, err := newWhere(m.GetServerId(), "minute", w, m.GetFilters())
	if err != nil {
		return nil, err
	}
	q.needRaw(m.GetDimension())
	limit := int(m.GetLimit())
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT %s AS k, %s FROM %s GROUP BY k ORDER BY s_calls DESC, k LIMIT %d`,
		col, statsSelect, q.rollupFrom(), limit), q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.GetBreakdownResponse{}
	for rows.Next() {
		var k string
		var st statsRow
		if err := rows.Scan(append([]any{&k}, st.dest()...)...); err != nil {
			return nil, err
		}
		res.Rows = append(res.Rows, &monitorv1.BreakdownRow{Key: k, Stats: st.proto()})
	}
	return connect.NewResponse(res), rows.Err()
}

type catalogEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

var catalogMethods = map[string]monitorv1.CatalogItemKind{
	"tools/call":     monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_TOOL,
	"prompts/get":    monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_PROMPT,
	"resources/read": monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_RESOURCE,
}

func (s *AnalyticsService) GetCatalogUsage(ctx context.Context, req *connect.Request[monitorv1.GetCatalogUsageRequest]) (*connect.Response[monitorv1.GetCatalogUsageResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	q, err := newWhere(m.GetServerId(), "minute", w, nil)
	if err != nil {
		return nil, err
	}
	res := &monitorv1.GetCatalogUsageResponse{}
	type key struct {
		kind monitorv1.CatalogItemKind
		name string
	}
	items := map[key]*monitorv1.CatalogItemUsage{}
	var order []key

	// Latest catalog snapshot.
	var hash, toolsJSON, promptsJSON, resourcesJSON string
	var ctime time.Time
	err = s.ch.QueryRow(ctx, `SELECT hash, time, tools_json, prompts_json, resources_json FROM catalog_snapshots
		WHERE server_id = toUUID(?) ORDER BY time DESC LIMIT 1`, m.GetServerId()).Scan(&hash, &ctime, &toolsJSON, &promptsJSON, &resourcesJSON)
	if err == nil {
		res.CatalogHash = hash
		res.CatalogTime = timestamppb.New(ctime)
		for kind, raw := range map[monitorv1.CatalogItemKind]string{
			monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_TOOL:     toolsJSON,
			monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_PROMPT:   promptsJSON,
			monitorv1.CatalogItemKind_CATALOG_ITEM_KIND_RESOURCE: resourcesJSON,
		} {
			var entries []catalogEntry
			_ = json.Unmarshal([]byte(raw), &entries)
			for _, e := range entries {
				k := key{kind, e.Name}
				items[k] = &monitorv1.CatalogItemUsage{Kind: kind, Name: e.Name, Description: e.Description, InCatalog: true, Stats: &monitorv1.Stats{}}
				order = append(order, k)
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	rows, err := s.ch.Query(ctx, `SELECT method, target, `+statsSelect+` FROM events_1m
		WHERE `+q.String()+` AND method IN ('tools/call', 'prompts/get', 'resources/read') AND target != ''
		GROUP BY method, target`, q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var method, target string
		var st statsRow
		if err := rows.Scan(append([]any{&method, &target}, st.dest()...)...); err != nil {
			return nil, err
		}
		k := key{catalogMethods[method], target}
		it, ok := items[k]
		if !ok {
			it = &monitorv1.CatalogItemUsage{Kind: k.kind, Name: target}
			items[k] = it
			order = append(order, k)
		}
		it.Stats = st.proto()
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, k := range order {
		res.Items = append(res.Items, items[k])
	}
	sort.SliceStable(res.Items, func(i, j int) bool {
		a, b := res.Items[i], res.Items[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Stats.GetCalls() != b.Stats.GetCalls() {
			return a.Stats.GetCalls() > b.Stats.GetCalls()
		}
		return a.Name < b.Name
	})
	return connect.NewResponse(res), nil
}

func (s *AnalyticsService) GetToolTransitions(ctx context.Context, req *connect.Request[monitorv1.GetToolTransitionsRequest]) (*connect.Response[monitorv1.GetToolTransitionsResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	q, err := newWhere(m.GetServerId(), "timestamp", w, nil)
	if err != nil {
		return nil, err
	}
	limit := int(m.GetLimit())
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	query := fmt.Sprintf(`SELECT prev, target, count() AS n FROM (
		SELECT target,
			if(session_key != '', session_key, trace_id) AS grp,
			lagInFrame(target, 1, '') OVER (PARTITION BY grp ORDER BY timestamp ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) AS prev
		FROM events
		WHERE %s AND method = 'tools/call' AND (session_key != '' OR trace_id != '')
	) GROUP BY prev, target ORDER BY n DESC, prev, target LIMIT %d`, q, limit)
	rows, err := s.ch.Query(ctx, query, q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.GetToolTransitionsResponse{}
	for rows.Next() {
		var from, to string
		var n uint64
		if err := rows.Scan(&from, &to, &n); err != nil {
			return nil, err
		}
		res.Transitions = append(res.Transitions, &monitorv1.ToolTransition{From: from, To: to, Count: n})
	}
	return connect.NewResponse(res), rows.Err()
}

func (s *AnalyticsService) ListEvents(ctx context.Context, req *connect.Request[monitorv1.ListEventsRequest]) (*connect.Response[monitorv1.ListEventsResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	q, err := newWhere(m.GetServerId(), "timestamp", w, m.GetFilters())
	if err != nil {
		return nil, err
	}
	size := int(m.GetPageSize())
	if size <= 0 {
		size = 100
	}
	if size > 1000 {
		size = 1000
	}
	if tok := m.GetPageToken(); tok != "" {
		ts, id, err := decodePageToken(tok)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
		q.add("(timestamp, event_id) < (fromUnixTimestamp64Micro(?, 'UTC'), toUUID(?))", ts, id)
	}
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT %s FROM events WHERE %s ORDER BY timestamp DESC, event_id DESC LIMIT %d`,
		eventColumns, q, size+1), q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &monitorv1.ListEventsResponse{}
	var lastTS time.Time
	for rows.Next() {
		ev, ts, _, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		if len(res.Events) == size {
			last := res.Events[size-1]
			res.NextPageToken = encodePageToken(lastTS, last.EventId)
			break
		}
		res.Events = append(res.Events, ev)
		lastTS = ts
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := attachFeedback(ctx, s.ch, m.GetServerId(), res.Events); err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func encodePageToken(ts time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(ts.UnixMicro(), 10) + "|" + id))
}

func decodePageToken(tok string) (int64, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return 0, "", err
	}
	tsStr, id, ok := strings.Cut(string(b), "|")
	if !ok {
		return 0, "", errors.New("bad token")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return 0, "", err
	}
	if _, err := uuid.Parse(id); err != nil {
		return 0, "", err
	}
	return ts, id, nil
}
