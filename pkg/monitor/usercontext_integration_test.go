package monitor

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/collector"
)

// TestUserAndAccountContext (ADR 0012): events carry user/account ids and traits; the API
// serves them on events, counts active users/accounts from the rollup, and filters and splits
// by user or account from raw events.
func TestUserAndAccountContext(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice := e.newUser("alice@example.com")
	created, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "identified"}))
	if err != nil {
		t.Fatal(err)
	}
	srv := created.Msg.GetServer().GetId()
	svc := collector.NewService(fixedVerifier{ServerID: srv, EventRetentionDays: 30, RollupRetentionDays: 400}, e.ch,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	now := time.Now()
	ev := func(tool, user, account string, status mcpv1.CallStatus, ago time.Duration) *collectorv1.McpEvent {
		return &collectorv1.McpEvent{
			EventId: uuid.NewString(), StartTimeUnixNano: uint64(now.Add(-ago).UnixNano()), Method: "tools/call",
			Target: tool, Status: status, Transport: mcpv1.Transport_TRANSPORT_STREAMABLE_HTTP, DurationUs: 2000,
			Client: &mcpv1.ClientInfo{Name: "claude-code"}, UserId: user, AccountId: account,
			Traits: map[string]string{"plan": "pro"},
		}
	}
	ok, fail := mcpv1.CallStatus_CALL_STATUS_OK, mcpv1.CallStatus_CALL_STATUS_TOOL_ERROR
	res, err := svc.Export(ctx, connect.NewRequest(&collectorv1.ExportRequest{Resource: &collectorv1.Resource{}, Events: []*collectorv1.McpEvent{
		ev("search", "u1", "acme", ok, 5*time.Minute),
		ev("search", "u1", "acme", fail, 4*time.Minute),
		ev("search", "u2", "acme", ok, 3*time.Minute),
		ev("create", "u3", "globex", ok, 2*time.Minute),
		ev("create", "", "", ok, time.Minute), // anonymous
	}}))
	if err != nil || res.Msg.GetAcceptedEvents() != 5 {
		t.Fatalf("export: %v %v", err, res)
	}
	rng := &monitorv1.TimeRange{}

	ov, err := alice.stats.GetOverview(ctx, connect.NewRequest(&monitorv1.GetOverviewRequest{ServerId: srv, Range: rng}))
	if err != nil {
		t.Fatal(err)
	}
	if s := ov.Msg.GetStats(); s.GetCalls() != 5 || s.GetActiveUsers() != 3 || s.GetActiveAccounts() != 2 {
		t.Fatalf("overview: %+v", s)
	}

	// Filter by account (raw events): only acme's calls and users.
	acme := []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_ACCOUNT, Values: []string{"acme"}}}
	ov, err = alice.stats.GetOverview(ctx, connect.NewRequest(&monitorv1.GetOverviewRequest{ServerId: srv, Range: rng, Filters: acme}))
	if err != nil {
		t.Fatal(err)
	}
	if s := ov.Msg.GetStats(); s.GetCalls() != 3 || s.GetErrors() != 1 || s.GetActiveUsers() != 2 || s.GetActiveAccounts() != 1 || ov.Msg.GetDistinctClients() != 1 {
		t.Fatalf("overview for acme: %+v clients=%d", s, ov.Msg.GetDistinctClients())
	}

	// Breakdown by user, also combined with a rollup dimension filter.
	bd, err := alice.stats.GetBreakdown(ctx, connect.NewRequest(&monitorv1.GetBreakdownRequest{ServerId: srv, Range: rng,
		Dimension: monitorv1.Dimension_DIMENSION_USER,
		Filters:   []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_TARGET, Values: []string{"search"}}}}))
	if err != nil {
		t.Fatal(err)
	}
	if rows := bd.Msg.GetRows(); len(rows) != 2 || rows[0].GetKey() != "u1" || rows[0].GetStats().GetCalls() != 2 || rows[0].GetStats().GetErrors() != 1 {
		t.Fatalf("breakdown by user: %v", rows)
	}

	// Breakdown by tool (rollup) carries active users per tool.
	bd, err = alice.stats.GetBreakdown(ctx, connect.NewRequest(&monitorv1.GetBreakdownRequest{ServerId: srv, Range: rng,
		Dimension: monitorv1.Dimension_DIMENSION_TARGET}))
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]uint64{}
	for _, r := range bd.Msg.GetRows() {
		users[r.GetKey()] = r.GetStats().GetActiveUsers()
	}
	if users["search"] != 2 || users["create"] != 1 {
		t.Fatalf("active users per tool: %v", users)
	}

	// Time series split by account.
	ts, err := alice.stats.GetTimeSeries(ctx, connect.NewRequest(&monitorv1.GetTimeSeriesRequest{ServerId: srv,
		Range: &monitorv1.TimeRange{}, GroupBy: monitorv1.Dimension_DIMENSION_ACCOUNT}))
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]uint64{}
	for _, s := range ts.Msg.GetSeries() {
		for _, p := range s.GetPoints() {
			calls[s.GetKey()] += p.GetStats().GetCalls()
		}
	}
	if calls["acme"] != 3 || calls["globex"] != 1 || calls[""] != 1 {
		t.Fatalf("series by account: %v", calls)
	}

	// Events carry the context, and list filters by user.
	le, err := alice.stats.ListEvents(ctx, connect.NewRequest(&monitorv1.ListEventsRequest{ServerId: srv,
		Filters: []*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_USER, Values: []string{"u3"}}}}))
	if err != nil {
		t.Fatal(err)
	}
	if evs := le.Msg.GetEvents(); len(evs) != 1 || evs[0].GetUserId() != "u3" || evs[0].GetAccountId() != "globex" || evs[0].GetTraits()["plan"] != "pro" {
		t.Fatalf("events for u3: %v", evs)
	}
}
