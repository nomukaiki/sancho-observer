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

type usabilityEvent struct {
	id       uuid.UUID
	at       time.Time
	dur      time.Duration
	target   string
	status   string
	code     *int32
	session  string
	trace    string
	respSize uint32
}

func (e *env) insertUsabilityEvents(serverID string, evs []usabilityEvent) {
	e.t.Helper()
	ctx := context.Background()
	batch, err := e.ch.PrepareBatch(ctx, `INSERT INTO events (server_id, event_id, timestamp, duration_us, method, target, status,
		error_code, client_name, session_key, trace_id, response_bytes)`)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, ev := range evs {
		if err := batch.Append(uuid.MustParse(serverID), ev.id, ev.at, uint64(ev.dur.Microseconds()), "tools/call", ev.target, ev.status,
			ev.code, "claude-code", ev.session, ev.trace, ev.respSize); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := batch.Send(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) insertCatalog(serverID, hash string, at time.Time, toolsJSON string) {
	e.t.Helper()
	if err := e.ch.Exec(context.Background(), `INSERT INTO catalog_snapshots (server_id, hash, time, tools_json, prompts_json, resources_json)
		VALUES (toUUID(?), ?, fromUnixTimestamp64Milli(?, 'UTC'), ?, '[]', '[]')`, serverID, hash, at.UnixMilli(), toolsJSON); err != nil {
		e.t.Fatal(err)
	}
}

// TestToolUsability: an agent sends invalid params and retries, fails and hops to another tool,
// times out and comes back only minutes later; the catalog changed search's description and
// schema two hours ago.
func TestToolUsability(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice, bob := e.newUser("alice@example.com"), e.newUser("bob@example.com")
	created, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "usability"}))
	if err != nil {
		t.Fatal(err)
	}
	srv := created.Msg.GetServer().GetId()

	now := time.Now().UTC()
	t0 := now.Add(-30 * time.Minute)
	invalid := int32(-32602)
	dup := uuid.New()
	evs := []usabilityEvent{
		// Session s1: invalid params → retry ok; tool error → hop to fetch.
		{id: dup, at: t0, dur: time.Millisecond, target: "search", status: "protocol_error", code: &invalid, session: "s1"},
		{id: uuid.New(), at: t0.Add(5 * time.Second), dur: time.Millisecond, target: "search", status: "ok", session: "s1", respSize: 400},
		{id: uuid.New(), at: t0.Add(10 * time.Second), dur: time.Millisecond, target: "search", status: "tool_error", session: "s1"},
		{id: uuid.New(), at: t0.Add(15 * time.Second), dur: time.Millisecond, target: "fetch", status: "ok", session: "s1", respSize: 4000},
		// Trace tr2 (no session key): timeout, the next call five minutes later is no retry.
		{id: uuid.New(), at: t0, dur: 2 * time.Second, target: "search", status: "timeout", trace: "tr2"},
		{id: uuid.New(), at: t0.Add(5 * time.Minute), dur: time.Millisecond, target: "search", status: "ok", trace: "tr2", respSize: 800},
		// No session at all.
		{id: uuid.New(), at: t0, dur: time.Millisecond, target: "search", status: "input_required"},
	}
	e.insertUsabilityEvents(srv, evs)
	// A batch the SDK sent twice: the duplicate must not count as a retry.
	e.insertUsabilityEvents(srv, evs[:1])

	e.insertCatalog(srv, "h1", now.Add(-72*time.Hour), `[{"name":"search","description":"Search."},{"name":"fetch","description":"Fetch a URL."}]`)
	e.insertCatalog(srv, "h1", now.Add(-24*time.Hour), `[{"name":"search","description":"Search."},{"name":"fetch","description":"Fetch a URL."}]`) // restart
	e.insertCatalog(srv, "h2", now.Add(-2*time.Hour), `[{"name":"search","description":"Search the web. Quote exact phrases.","input_schema":"{\"type\":\"object\"}"},`+
		`{"name":"fetch","description":"Fetch a URL."},{"name":"summarize","description":"Summarize."}]`)

	rng := &monitorv1.TimeRange{Start: timestamppb.New(now.Add(-24 * time.Hour))}
	res, err := alice.stats.GetToolUsability(ctx, connect.NewRequest(&monitorv1.GetToolUsabilityRequest{ServerId: srv, Range: rng}))
	if err != nil {
		t.Fatal(err)
	}
	m := res.Msg
	if m.GetFollowUpSeconds() != 60 || len(m.GetTools()) != 2 || m.GetTotal().GetCalls() != 7 {
		t.Fatalf("response: %v", m)
	}
	s := m.GetTools()[0]
	if s.GetTool() != "search" || s.GetCalls() != 6 || s.GetErrors() != 3 || s.GetInvalidParams() != 1 || s.GetInputRequired() != 1 ||
		s.GetCallsInSessions() != 5 || s.GetFailedInSessions() != 3 || s.GetRetries() != 1 || s.GetRetriesRecovered() != 1 || s.GetHops() != 1 {
		t.Fatalf("search: %v", s)
	}
	if s.GetRetryRate() != 1.0/3 || s.GetHopRate() != 1.0/3 || s.GetInvalidParamsRate() != 1.0/6 {
		t.Errorf("search rates: %v", s)
	}
	f := m.GetTools()[1]
	if f.GetTool() != "fetch" || f.GetResponseBytesP50() != 4000 || f.GetResponseTokensP95() != 1000 {
		t.Errorf("fetch: %v", f)
	}
	if len(m.GetHops()) != 1 || m.GetHops()[0].GetFrom() != "search" || m.GetHops()[0].GetTo() != "fetch" || m.GetHops()[0].GetCount() != 1 {
		t.Errorf("hops: %v", m.GetHops())
	}

	changes := map[string]*monitorv1.ToolChange{}
	for _, c := range m.GetChanges() {
		changes[c.GetTool()] = c
	}
	if len(changes) != 2 {
		t.Fatalf("changes: %v", m.GetChanges())
	}
	c := changes["search"]
	if c == nil || len(c.GetChanged()) != 2 || c.GetChanged()[0] != "description" || c.GetChanged()[1] != "input_schema" ||
		c.GetDescriptionBefore() != "Search." || c.GetPreviousCatalogHash() != "h1" || c.GetCatalogHash() != "h2" ||
		c.GetTime().AsTime().Sub(now.Add(-2*time.Hour)).Abs() > time.Second {
		t.Fatalf("search change: %v", c)
	}
	if c.GetBefore().GetCalls() != 0 || c.GetAfter().GetCalls() != 6 || c.GetAfterRange() == nil ||
		c.GetBeforeRange().GetEnd().AsTime() != c.GetAfterRange().GetStart().AsTime() {
		t.Errorf("search before/after: %v", c)
	}
	if a := changes["summarize"]; a == nil || a.GetChanged()[0] != "added" {
		t.Errorf("summarize: %v", a)
	}

	// Only fetch: hops start at fetch, changes are fetch's (none).
	res, err = alice.stats.GetToolUsability(ctx, connect.NewRequest(&monitorv1.GetToolUsabilityRequest{ServerId: srv, Range: rng, Tools: []string{"fetch"}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Msg.GetTools()) != 1 || res.Msg.GetTotal().GetCalls() != 1 || len(res.Msg.GetHops()) != 0 || len(res.Msg.GetChanges()) != 0 {
		t.Errorf("fetch only: %v", res.Msg)
	}

	// A longer follow-up window turns the late call into a retry.
	res, err = alice.stats.GetToolUsability(ctx, connect.NewRequest(&monitorv1.GetToolUsabilityRequest{ServerId: srv, Range: rng, FollowUpSeconds: 600}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.GetTools()[0].GetRetries() != 2 || res.Msg.GetFollowUpSeconds() != 600 {
		t.Errorf("follow-up 600 s: %v", res.Msg.GetTools()[0])
	}

	// Other organizations get not_found.
	if _, err := bob.stats.GetToolUsability(ctx, connect.NewRequest(&monitorv1.GetToolUsabilityRequest{ServerId: srv})); codeOf(err) != connect.CodeNotFound {
		t.Errorf("bob: %v", err)
	}
}
