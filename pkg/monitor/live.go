package monitor

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
)

// LiveService streams newly stored events by polling ClickHouse on ingested_at. This keeps
// the monitor independent of the collector (no shared message bus). Latency is
// poll interval + ClickHouse async-insert flush (~1-2 s).
type LiveService struct {
	ch           driver.Conn
	pollInterval time.Duration
}

var _ monitorv1connect.LiveServiceHandler = (*LiveService)(nil)

func NewLiveService(ch driver.Conn, pollInterval time.Duration) *LiveService {
	return &LiveService{ch: ch, pollInterval: pollInterval}
}

// liveLookback bounds the scan by event time; events arriving later than this after they
// happened are not shown live (they still appear in history).
const liveLookback = 15 * time.Minute

const maxLiveBatch = 500

func (s *LiveService) StreamEvents(ctx context.Context, req *connect.Request[monitorv1.StreamEventsRequest], stream *connect.ServerStream[monitorv1.StreamEventsResponse]) error {
	m := req.Msg
	// Validate filters and server id once.
	if _, err := newWhere(m.GetServerId(), "timestamp", window{start: time.Unix(0, 0), end: time.Unix(1, 0)}, m.GetFilters()); err != nil {
		return err
	}
	tickEvery := time.Duration(m.GetTickSeconds()) * time.Second
	if tickEvery <= 0 {
		tickEvery = 5 * time.Second
	}
	if tickEvery < time.Second {
		tickEvery = time.Second
	}

	var cursor time.Time
	if err := s.ch.QueryRow(ctx, `SELECT now64(3, 'UTC')`).Scan(&cursor); err != nil {
		return err
	}
	seenAtCursor := map[string]bool{}

	if err := s.sendTick(ctx, m, stream); err != nil {
		return err
	}
	poll := time.NewTicker(s.pollInterval)
	defer poll.Stop()
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if err := s.sendTick(ctx, m, stream); err != nil {
				return err
			}
		case <-poll.C:
			events, next, seen, err := s.poll(ctx, m, cursor, seenAtCursor)
			if err != nil {
				return err
			}
			cursor, seenAtCursor = next, seen
			if len(events) > 0 {
				if err := stream.Send(&monitorv1.StreamEventsResponse{
					Message: &monitorv1.StreamEventsResponse_Events{Events: &monitorv1.EventBatch{Events: events}},
				}); err != nil {
					return err
				}
			}
		}
	}
}

// poll returns events with ingested_at >= cursor, skipping ids already sent at exactly the
// cursor time (ingested_at has millisecond resolution).
func (s *LiveService) poll(ctx context.Context, m *monitorv1.StreamEventsRequest, cursor time.Time, seen map[string]bool) ([]*monitorv1.Event, time.Time, map[string]bool, error) {
	now := time.Now()
	q, err := newWhere(m.GetServerId(), "timestamp", window{start: now.Add(-liveLookback), end: now.Add(time.Hour)}, m.GetFilters())
	if err != nil {
		return nil, cursor, seen, err
	}
	q.add("ingested_at >= fromUnixTimestamp64Milli(?, 'UTC')", cursor.UnixMilli())
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT %s FROM events WHERE %s ORDER BY ingested_at, timestamp LIMIT %d`,
		eventColumns, q, maxLiveBatch), q.args...)
	if err != nil {
		return nil, cursor, seen, err
	}
	defer rows.Close()
	var out []*monitorv1.Event
	next, nextSeen := cursor, seen
	for rows.Next() {
		ev, _, ingested, err := scanEvent(rows)
		if err != nil {
			return nil, cursor, seen, err
		}
		if ingested.Equal(cursor) && seen[ev.EventId] {
			continue
		}
		if ingested.After(next) {
			next = ingested
			nextSeen = map[string]bool{}
		}
		if ingested.Equal(next) {
			nextSeen[ev.EventId] = true
		}
		out = append(out, ev)
	}
	return out, next, nextSeen, rows.Err()
}

func (s *LiveService) sendTick(ctx context.Context, m *monitorv1.StreamEventsRequest, stream *connect.ServerStream[monitorv1.StreamEventsResponse]) error {
	now := time.Now()
	q, err := newWhere(m.GetServerId(), "timestamp", window{start: now.Add(-time.Minute), end: now}, m.GetFilters())
	if err != nil {
		return err
	}
	var calls, errs uint64
	var p95 float64
	if err := s.ch.QueryRow(ctx, `SELECT count(), countIf(status IN ('tool_error', 'protocol_error', 'timeout')),
		if(count() = 0, 0, toFloat64(quantile(0.95)(duration_us)))
		FROM events WHERE `+q.String(), q.args...).Scan(&calls, &errs, &p95); err != nil {
		return err
	}
	return stream.Send(&monitorv1.StreamEventsResponse{Message: &monitorv1.StreamEventsResponse_Tick{Tick: &monitorv1.LiveTick{
		Time:            timestamppb.New(now),
		CallsPerSecond:  float64(calls) / 60,
		ErrorsPerSecond: float64(errs) / 60,
		P95Ms:           p95 / 1000,
	}}})
}
