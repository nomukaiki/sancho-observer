package monitor

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

type sessionRow struct {
	ago                       time.Duration
	method, target, status    string
	session, trace, transport string
	instance, client          string
}

func (e *env) insertSessionEvents(serverID string, rows []sessionRow) {
	e.t.Helper()
	ctx := context.Background()
	batch, err := e.ch.PrepareBatch(ctx, `INSERT INTO events (server_id, event_id, timestamp, duration_us, method, target, status,
		client_name, session_key, trace_id, transport, instance_id)`)
	if err != nil {
		e.t.Fatal(err)
	}
	sid := uuid.MustParse(serverID)
	now := time.Now().UTC()
	for _, r := range rows {
		if r.method == "" {
			r.method = "tools/call"
		}
		if r.transport == "" {
			r.transport = "streamable-http"
		}
		if err := batch.Append(sid, uuid.New(), now.Add(-r.ago), uint64(2000), r.method, r.target, r.status,
			r.client, r.session, r.trace, r.transport, r.instance); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := batch.Send(); err != nil {
		e.t.Fatal(err)
	}
}

func TestSessionOutcomes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice, bob := e.newUser("alice@example.com"), e.newUser("bob@example.com")
	created, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "sessions"}))
	if err != nil {
		t.Fatal(err)
	}
	srv := created.Msg.GetServer().GetId()
	h := time.Hour
	e.insertSessionEvents(srv, []sessionRow{
		// Clean: session key, recovered from one error; tools/list does not count as a call.
		{ago: 5 * h, method: "tools/list", status: "ok", session: "s-clean", client: "claude-code"},
		{ago: 5*h - time.Minute, target: "search", status: "tool_error", session: "s-clean", client: "claude-code"},
		{ago: 5*h - 2*time.Minute, target: "search", status: "ok", session: "s-clean", client: "claude-code"},
		// Abandoned: trace only, ends on a timeout of fetch.
		{ago: 4 * h, target: "search", status: "ok", trace: "t-abandoned", client: "cursor"},
		{ago: 4*h - time.Minute, target: "fetch", status: "timeout", trace: "t-abandoned", client: "cursor"},
		// Struggling: stdio instance without keys, book fails three times, then works.
		{ago: 3 * h, target: "book", status: "tool_error", transport: "stdio", instance: "i-1", client: "claude-code"},
		{ago: 3*h - time.Minute, target: "book", status: "tool_error", transport: "stdio", instance: "i-1", client: "claude-code"},
		{ago: 3*h - 2*time.Minute, target: "book", status: "tool_error", transport: "stdio", instance: "i-1", client: "claude-code"},
		{ago: 3*h - 3*time.Minute, target: "book", status: "ok", transport: "stdio", instance: "i-1", client: "claude-code"},
		// Same session key after a two-hour gap: a second, clean session.
		{ago: 2*h - 30*time.Minute, target: "search", status: "ok", session: "s-clean", client: "claude-code"},
		// Ongoing: last call a minute ago.
		{ago: time.Minute, target: "fetch", status: "tool_error", session: "s-now", client: "claude-code"},
		// Ungrouped: HTTP without any key.
		{ago: 2 * h, target: "search", status: "ok", instance: "i-http", client: "other"},
	})
	rng := &monitorv1.TimeRange{Start: timestamppb.New(time.Now().Add(-24 * time.Hour))}

	out, err := alice.stats.GetSessionOutcomes(ctx, connect.NewRequest(&monitorv1.GetSessionOutcomesRequest{ServerId: srv, Range: rng}))
	if err != nil {
		t.Fatal(err)
	}
	o := out.Msg.GetTotals().GetOutcomes()
	if o.GetSessions() != 5 || o.GetClean() != 2 || o.GetAbandoned() != 1 || o.GetStruggling() != 1 || o.GetOngoing() != 1 {
		t.Fatalf("outcomes: %v", o)
	}
	if out.Msg.GetUngroupedCalls() != 1 || out.Msg.GetIdleSeconds() != 1800 || out.Msg.GetTruncated() {
		t.Errorf("ungrouped %d idle %d truncated %v", out.Msg.GetUngroupedCalls(), out.Msg.GetIdleSeconds(), out.Msg.GetTruncated())
	}
	if top := out.Msg.GetByTool()[0]; top.GetTool() != "fetch" || top.GetEnded().GetAbandoned() != 1 {
		t.Errorf("top tool: %v", top)
	}

	// Filter by client.
	cur, err := alice.stats.GetSessionOutcomes(ctx, connect.NewRequest(&monitorv1.GetSessionOutcomesRequest{ServerId: srv, Range: rng,
		Filters: []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_CLIENT_NAME, Values: []string{"cursor"}}}}))
	if err != nil || cur.Msg.GetTotals().GetOutcomes().GetSessions() != 1 {
		t.Fatalf("cursor sessions: %v %v", err, cur)
	}
	_, err = alice.stats.GetSessionOutcomes(ctx, connect.NewRequest(&monitorv1.GetSessionOutcomesRequest{ServerId: srv, Range: rng,
		Filters: []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_STATUS, Values: []string{"ok"}}}}))
	if codeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("status filter: %v", err)
	}

	// List the struggling session and open its events.
	ls, err := alice.stats.ListSessions(ctx, connect.NewRequest(&monitorv1.ListSessionsRequest{ServerId: srv, Range: rng,
		Outcomes: []monitorv1.SessionOutcome{monitorv1.SessionOutcome_SESSION_OUTCOME_STRUGGLING}}))
	if err != nil || ls.Msg.GetTotal() != 1 {
		t.Fatalf("list: %v %v", err, ls)
	}
	s := ls.Msg.GetSessions()[0]
	if s.GetRef().GetKind() != monitorv1.SessionKeyKind_SESSION_KEY_KIND_INSTANCE || s.GetStruggleTool() != "book" || s.GetCalls() != 4 {
		t.Errorf("struggling session: %v", s)
	}
	evs, err := alice.stats.ListSessionEvents(ctx, connect.NewRequest(&monitorv1.ListSessionEventsRequest{ServerId: srv, Ref: s.GetRef()}))
	if err != nil || len(evs.Msg.GetEvents()) != 4 || evs.Msg.GetEvents()[3].GetStatus().String() != "CALL_STATUS_OK" {
		t.Fatalf("session events: %v %v", err, evs)
	}

	// The first s-clean session includes its tools/list in the event view.
	all, err := alice.stats.ListSessions(ctx, connect.NewRequest(&monitorv1.ListSessionsRequest{ServerId: srv, Range: rng, Tool: "search"}))
	if err != nil || all.Msg.GetTotal() != 3 {
		t.Fatalf("sessions with search: %v %v", err, all)
	}
	var first *monitorv1.SessionSummary
	for _, x := range all.Msg.GetSessions() {
		if x.GetRef().GetKey() == "s-clean" && x.GetCalls() == 2 {
			first = x
		}
	}
	if first == nil {
		t.Fatalf("s-clean first session missing: %v", all.Msg.GetSessions())
	}
	first.Ref.Start = timestamppb.New(first.GetRef().GetStart().AsTime().Add(-time.Minute)) // widen to include tools/list
	evs, err = alice.stats.ListSessionEvents(ctx, connect.NewRequest(&monitorv1.ListSessionEventsRequest{ServerId: srv, Ref: first.GetRef()}))
	if err != nil || len(evs.Msg.GetEvents()) != 3 || evs.Msg.GetEvents()[0].GetMethod() != "tools/list" {
		t.Fatalf("s-clean events: %v %v", err, evs)
	}

	// Other organizations get not_found.
	for name, call := range map[string]func() error{
		"GetSessionOutcomes": func() error {
			_, err := bob.stats.GetSessionOutcomes(ctx, connect.NewRequest(&monitorv1.GetSessionOutcomesRequest{ServerId: srv}))
			return err
		},
		"ListSessions": func() error {
			_, err := bob.stats.ListSessions(ctx, connect.NewRequest(&monitorv1.ListSessionsRequest{ServerId: srv}))
			return err
		},
		"ListSessionEvents": func() error {
			_, err := bob.stats.ListSessionEvents(ctx, connect.NewRequest(&monitorv1.ListSessionEventsRequest{ServerId: srv, Ref: s.GetRef()}))
			return err
		},
	} {
		if err := call(); codeOf(err) != connect.CodeNotFound {
			t.Errorf("bob %s: want not_found, got %v", name, err)
		}
	}
}
