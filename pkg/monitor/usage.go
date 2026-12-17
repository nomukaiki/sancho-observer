package monitor

import (
	"context"
	"sort"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
)

// Storage usage (ADR 0026). Storage is the logical size of the raw events an organization
// keeps, recorded per server, day and method kind in usage_daily as events arrive; rows leave
// with the events they measure. Activity comes from the per-minute rollups.

// UsageService implements sancho.monitor.v1.UsageService.
type UsageService struct {
	pg  *pgxpool.Pool
	ch  driver.Conn
	now func() time.Time
}

var _ monitorv1connect.UsageServiceHandler = (*UsageService)(nil)

func NewUsageService(pg *pgxpool.Pool, ch driver.Conn) *UsageService {
	return &UsageService{pg: pg, ch: ch, now: time.Now}
}

// usageAges are the age buckets of the breakdown: what a retention of that many days removes.
var usageAges = []uint32{7, 30, 90, 365}

// weeklyAfter is the history length (days) past which growth is shown per week.
const weeklyAfter = 90

var kindLabels = map[string]string{"tools": "Tool calls", "resources": "Resources", "prompts": "Prompts", "other": "Other"}

type usageRow struct {
	server  uuid.UUID
	day     time.Time
	kind    string
	events  uint64
	bytes   uint64
	payload uint64
	ignored uint64
}

type serverInfo struct {
	id   uuid.UUID
	name string
}

func (s *UsageService) servers(ctx context.Context, orgID uuid.UUID) ([]serverInfo, error) {
	rows, err := s.pg.Query(ctx, `SELECT id, name FROM mcp_servers WHERE org_id = $1 ORDER BY name, id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []serverInfo
	for rows.Next() {
		var si serverInfo
		if err := rows.Scan(&si.id, &si.name); err != nil {
			return nil, err
		}
		out = append(out, si)
	}
	return out, rows.Err()
}

// StoredBytes returns the logical size of the raw events the given servers keep now: what a
// distribution compares with a storage limit (ADR 0026).
func StoredBytes(ctx context.Context, ch driver.Conn, serverIDs []uuid.UUID) (uint64, error) {
	if len(serverIDs) == 0 {
		return 0, nil
	}
	var total uint64
	err := ch.QueryRow(ctx, `SELECT toUInt64(sum(s_bytes)) FROM (
		SELECT sum(bytes) AS s_bytes, max(retention_days) AS s_ret FROM usage_daily
		WHERE has(arrayMap(x -> toUUID(x), ?), server_id) GROUP BY server_id, day, kind, client_name
		HAVING toDateTime(day) + toIntervalDay(s_ret) > now())`, uuidStrings(serverIDs)).Scan(&total)
	return total, err
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

func (s *UsageService) GetUsage(ctx context.Context, req *connect.Request[monitorv1.GetUsageRequest]) (*connect.Response[monitorv1.GetUsageResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	days := req.Msg.GetDays()
	if days == 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	var retention uint32
	if err := s.pg.QueryRow(ctx, `SELECT event_retention_days FROM organizations WHERE id = $1`, p.OrgID).Scan(&retention); err != nil {
		return nil, err
	}
	servers, err := s.servers(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	res := &monitorv1.GetUsageResponse{EventRetentionDays: retention, Days: days}
	if len(servers) == 0 {
		return connect.NewResponse(res), nil
	}
	ids := make([]uuid.UUID, len(servers))
	names := map[uuid.UUID]string{}
	for i, si := range servers {
		ids[i] = si.id
		names[si.id] = si.name
	}
	idArg := uuidStrings(ids)

	// Storage: the rows still present (their events are kept).
	rows, err := s.ch.Query(ctx, `SELECT server_id, day, kind, toUInt64(sum(s_events)), toUInt64(sum(s_bytes)), toUInt64(sum(s_payload)), toUInt64(sum(s_ignored)) FROM (
		SELECT server_id, day, kind, sum(events) AS s_events, sum(bytes) AS s_bytes, sum(payload_bytes) AS s_payload,
			sum(ignored_events) AS s_ignored, max(retention_days) AS s_ret
		FROM usage_daily WHERE has(arrayMap(x -> toUUID(x), ?), server_id)
		GROUP BY server_id, day, kind, client_name
		HAVING toDateTime(day) + toIntervalDay(s_ret) > now())
		GROUP BY server_id, day, kind ORDER BY day`, idArg)
	if err != nil {
		return nil, err
	}
	var stored []usageRow
	for rows.Next() {
		var r usageRow
		if err := rows.Scan(&r.server, &r.day, &r.kind, &r.events, &r.bytes, &r.payload, &r.ignored); err != nil {
			rows.Close()
			return nil, err
		}
		stored = append(stored, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	today := s.now().UTC().Truncate(24 * time.Hour)
	start := today.AddDate(0, 0, -int(days)+1)
	byServer, byKind := map[uuid.UUID]*monitorv1.UsageSlice{}, map[string]*monitorv1.UsageSlice{}
	actServer := map[uuid.UUID]uint64{}
	perDay := map[time.Time]*monitorv1.UsagePoint{}
	ages := make([]*monitorv1.UsageAge, len(usageAges))
	for i, a := range usageAges {
		ages[i] = &monitorv1.UsageAge{OlderThanDays: a}
	}
	for _, r := range stored {
		d := r.day.UTC().Truncate(24 * time.Hour)
		if !d.Before(start) {
			res.IgnoredEvents += r.ignored
		}
		pt := perDay[d]
		if pt == nil {
			pt = &monitorv1.UsagePoint{Day: d.Format(time.DateOnly)}
			perDay[d] = pt
		}
		pt.StoredBytes += r.bytes
		pt.Events += r.events
		pt.IgnoredEvents += r.ignored
		if r.events == 0 && r.bytes == 0 {
			continue // only ignored events: nothing stored
		}
		res.StoredBytes += r.bytes
		res.StoredEvents += r.events
		res.PayloadBytes += r.payload
		sv := byServer[r.server]
		if sv == nil {
			sv = &monitorv1.UsageSlice{Key: r.server.String(), Label: names[r.server]}
			byServer[r.server] = sv
		}
		sv.Bytes += r.bytes
		sv.Events += r.events
		k := byKind[r.kind]
		if k == nil {
			label := kindLabels[r.kind]
			if label == "" {
				label = r.kind
			}
			k = &monitorv1.UsageSlice{Key: r.kind, Label: label}
			byKind[r.kind] = k
		}
		k.Bytes += r.bytes
		k.Events += r.events
		for _, a := range ages {
			if d.Before(today.AddDate(0, 0, -int(a.OlderThanDays))) {
				a.Bytes += r.bytes
				a.Events += r.events
			}
		}
		if !d.Before(start) {
			actServer[r.server] += r.bytes
		}
	}
	res.ByServer = sortedSlices(byServer)
	res.ByKind = sortedSlices(byKind)
	res.ByAge = ages
	res.Growth, res.GrowthWeekly = growth(perDay, today, int(retention))

	// Activity: events per day, server and client in the period, from the rollups (kept
	// longer than raw events), plus the ignored events per day.
	activity := map[time.Time]*monitorv1.UsagePoint{}
	for d := start; !d.After(today); d = d.AddDate(0, 0, 1) {
		pt := &monitorv1.UsagePoint{Day: d.Format(time.DateOnly)}
		if st := perDay[d]; st != nil {
			pt.IgnoredEvents = st.IgnoredEvents
		}
		activity[d] = pt
		res.Activity = append(res.Activity, pt)
	}
	arows, err := s.ch.Query(ctx, `SELECT toDate(minute) AS s_day, server_id, toUInt64(sum(calls)) AS s_calls FROM events_1m
		WHERE has(arrayMap(x -> toUUID(x), ?), server_id) AND minute >= ? GROUP BY s_day, server_id`, idArg, start)
	if err != nil {
		return nil, err
	}
	actEvents := map[uuid.UUID]uint64{}
	for arows.Next() {
		var d time.Time
		var sid uuid.UUID
		var n uint64
		if err := arows.Scan(&d, &sid, &n); err != nil {
			arows.Close()
			return nil, err
		}
		if pt := activity[d.UTC().Truncate(24*time.Hour)]; pt != nil {
			pt.Events += n
		}
		actEvents[sid] += n
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return nil, err
	}
	for _, si := range servers {
		if actEvents[si.id] == 0 && actServer[si.id] == 0 {
			continue
		}
		res.ActivityByServer = append(res.ActivityByServer, &monitorv1.UsageSlice{Key: si.id.String(), Label: si.name, Events: actEvents[si.id], Bytes: actServer[si.id]})
	}
	sort.SliceStable(res.ActivityByServer, func(i, j int) bool { return res.ActivityByServer[i].Events > res.ActivityByServer[j].Events })
	crows, err := s.ch.Query(ctx, `SELECT client_name, toUInt64(sum(calls)) AS s_calls FROM events_1m
		WHERE has(arrayMap(x -> toUUID(x), ?), server_id) AND minute >= ? GROUP BY client_name ORDER BY s_calls DESC LIMIT 12`, idArg, start)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	for crows.Next() {
		sl := &monitorv1.UsageSlice{}
		if err := crows.Scan(&sl.Key, &sl.Events); err != nil {
			return nil, err
		}
		sl.Label = sl.Key
		if sl.Label == "" {
			sl.Label = "Unknown client"
		}
		res.ActivityByClient = append(res.ActivityByClient, sl)
	}
	return connect.NewResponse(res), crows.Err()
}

func sortedSlices[K comparable](m map[K]*monitorv1.UsageSlice) []*monitorv1.UsageSlice {
	out := make([]*monitorv1.UsageSlice, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bytes != out[j].Bytes {
			return out[i].Bytes > out[j].Bytes
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// growth returns the storage at the end of each day, from the oldest day still kept to today:
// the bytes of the days within the retention window ending that day. Past weeklyAfter days of
// history it returns one point per week (the value at the week's last day).
func growth(perDay map[time.Time]*monitorv1.UsagePoint, today time.Time, retention int) ([]*monitorv1.UsagePoint, bool) {
	if len(perDay) == 0 {
		return nil, false
	}
	first := today
	for d := range perDay {
		if d.Before(first) {
			first = d
		}
	}
	if retention < 1 {
		retention = 1
	}
	var daily []*monitorv1.UsagePoint
	for d := first; !d.After(today); d = d.AddDate(0, 0, 1) {
		pt := &monitorv1.UsagePoint{Day: d.Format(time.DateOnly)}
		for back := 0; back < retention; back++ {
			if v := perDay[d.AddDate(0, 0, -back)]; v != nil {
				pt.StoredBytes += v.StoredBytes
				pt.Events += v.Events
			}
		}
		if v := perDay[d]; v != nil {
			pt.IgnoredEvents = v.IgnoredEvents
		}
		daily = append(daily, pt)
	}
	if len(daily) <= weeklyAfter {
		return daily, false
	}
	var weekly []*monitorv1.UsagePoint
	for i := 0; i < len(daily); i += 7 {
		end := min(i+6, len(daily)-1)
		pt := &monitorv1.UsagePoint{Day: daily[i].Day, StoredBytes: daily[end].StoredBytes, Events: daily[end].Events}
		for j := i; j <= end; j++ {
			pt.IgnoredEvents += daily[j].IgnoredEvents
		}
		weekly = append(weekly, pt)
	}
	return weekly, true
}
