package monitor

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/collector"
)

// TestCapabilitiesAndFeedback (ADR 0015): events with client capabilities and feedback go
// through the collector; the monitor serves the capability shares, the feedback summary and
// list, and the feedback on each event. Another organization's feedback that names one of
// these events never shows up.
func TestCapabilitiesAndFeedback(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice, bob := e.newUser("alice@example.com"), e.newUser("bob@example.com")
	mk := func(u *user, name string) (string, *collector.Service) {
		created, err := u.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: name}))
		if err != nil {
			t.Fatal(err)
		}
		id := created.Msg.GetServer().GetId()
		return id, collector.NewService(fixedVerifier{ServerID: id, EventRetentionDays: 30, RollupRetentionDays: 400}, e.ch,
			slog.New(slog.NewTextHandler(io.Discard, nil)))
	}
	srvA, colA := mk(alice, "alice-mcp")
	_, colB := mk(bob, "bob-mcp")

	now := time.Now()
	call := func(target, client string, caps []string, known bool) *collectorv1.McpEvent {
		return &collectorv1.McpEvent{
			EventId: uuid.NewString(), StartTimeUnixNano: uint64(now.Add(-time.Minute).UnixNano()), Method: "tools/call",
			Target: target, Status: mcpv1.CallStatus_CALL_STATUS_OK, Transport: mcpv1.Transport_TRANSPORT_STDIO,
			Client: &mcpv1.ClientInfo{Name: client}, ClientCapabilities: caps, ClientCapabilitiesKnown: known,
		}
	}
	ui := "extensions.io.modelcontextprotocol/ui"
	events := []*collectorv1.McpEvent{
		call("search", "claude", []string{"elicitation", ui}, true),
		call("search", "claude", []string{"elicitation", ui}, true),
		call("search", "cursor", []string{"roots"}, true),
		call("fetch", "other", nil, true),   // declared nothing
		call("fetch", "legacy", nil, false), // unknown
	}
	if res, err := colA.Export(ctx, connect.NewRequest(&collectorv1.ExportRequest{Resource: &collectorv1.Resource{}, Events: events})); err != nil || res.Msg.GetAcceptedEvents() != 5 {
		t.Fatalf("export: %v %v", err, res)
	}

	fb := func(eventID, target string, r collectorv1.FeedbackRating, reason string) *collectorv1.Feedback {
		return &collectorv1.Feedback{FeedbackId: uuid.NewString(), TimeUnixNano: uint64(now.UnixNano()), EventId: eventID, Target: target, Rating: r, Reason: reason}
	}
	pos, neg := collectorv1.FeedbackRating_FEEDBACK_RATING_POSITIVE, collectorv1.FeedbackRating_FEEDBACK_RATING_NEGATIVE
	dup := fb(events[0].GetEventId(), "", pos, "great") // target from the event
	items := []*collectorv1.Feedback{
		dup, dup, // an SDK retry
		fb(events[1].GetEventId(), "search", neg, "wrong result"),
		fb("", "fetch", pos, ""), // not linked to a call
		{FeedbackId: "bad"},
	}
	res, err := colA.ExportFeedback(ctx, connect.NewRequest(&collectorv1.ExportFeedbackRequest{Resource: &collectorv1.Resource{}, Feedback: items}))
	if err != nil || res.Msg.GetAcceptedFeedback() != 4 || len(res.Msg.GetRejectedFeedback()) != 1 {
		t.Fatalf("export feedback: %v %v", err, res)
	}
	// Bob's server reports feedback naming Alice's event: stored under Bob's server only.
	if _, err := colB.ExportFeedback(ctx, connect.NewRequest(&collectorv1.ExportFeedbackRequest{
		Feedback: []*collectorv1.Feedback{fb(events[0].GetEventId(), "", neg, "spoofed")}})); err != nil {
		t.Fatal(err)
	}

	caps, err := alice.signals.GetClientCapabilities(ctx, connect.NewRequest(&monitorv1.GetClientCapabilitiesRequest{ServerId: srvA}))
	if err != nil {
		t.Fatal(err)
	}
	if caps.Msg.GetTotalCalls() != 5 || caps.Msg.GetKnownCalls() != 4 {
		t.Fatalf("totals: %v", caps.Msg)
	}
	byCap := map[string]*monitorv1.ClientCapabilityRow{}
	for _, r := range caps.Msg.GetRows() {
		byCap[r.GetCapability()] = r
	}
	if r := byCap[ui]; r == nil || r.GetCalls() != 2 || r.GetShare() != 0.5 || r.GetClients() != 1 || !slices.Equal(r.GetTopClients(), []string{"claude"}) {
		t.Errorf("ui row: %v", r)
	}
	if r := byCap["elicitation.form"]; r == nil || r.GetCalls() != 2 {
		t.Errorf("elicitation.form (implied) row: %v", r)
	}
	if r := byCap["roots"]; r == nil || r.GetCalls() != 1 || r.GetShare() != 0.25 {
		t.Errorf("roots row: %v", r)
	}

	sum, err := alice.signals.GetFeedbackSummary(ctx, connect.NewRequest(&monitorv1.GetFeedbackSummaryRequest{ServerId: srvA}))
	if err != nil {
		t.Fatal(err)
	}
	tot := sum.Msg.GetTotal()
	if tot.GetFeedback() != 3 || tot.GetPositive() != 2 || tot.GetNegative() != 1 || tot.GetRatedCalls() != 2 || tot.GetCalls() != 5 {
		t.Fatalf("total: %v", tot)
	}
	rows := map[string]*monitorv1.FeedbackSummaryRow{}
	for _, r := range sum.Msg.GetRows() {
		rows[r.GetTarget()] = r
	}
	if r := rows["search"]; r == nil || r.GetFeedback() != 2 || r.GetCalls() != 3 || r.GetRatedCalls() != 2 || r.GetPositiveShare() != 0.5 {
		t.Errorf("search row: %v", r)
	}
	if r := rows["fetch"]; r == nil || r.GetFeedback() != 1 || r.GetRatedCalls() != 0 || r.GetFeedbackRate() != 0 || r.GetPositiveShare() != 1 {
		t.Errorf("fetch row: %v", r)
	}

	list, err := alice.signals.ListFeedback(ctx, connect.NewRequest(&monitorv1.ListFeedbackRequest{ServerId: srvA, Rating: "negative"}))
	if err != nil || len(list.Msg.GetFeedback()) != 1 || list.Msg.GetFeedback()[0].GetReason() != "wrong result" || list.Msg.GetFeedback()[0].GetTarget() != "search" {
		t.Fatalf("list negative: %v %v", err, list)
	}
	page, err := alice.signals.ListFeedback(ctx, connect.NewRequest(&monitorv1.ListFeedbackRequest{ServerId: srvA, PageSize: 2}))
	if err != nil || len(page.Msg.GetFeedback()) != 2 || page.Msg.GetNextPageToken() == "" {
		t.Fatalf("page 1: %v %v", err, page)
	}
	page2, err := alice.signals.ListFeedback(ctx, connect.NewRequest(&monitorv1.ListFeedbackRequest{ServerId: srvA, PageSize: 2, PageToken: page.Msg.GetNextPageToken()}))
	if err != nil || len(page2.Msg.GetFeedback()) != 1 {
		t.Fatalf("page 2: %v %v", err, page2)
	}
	if _, err := alice.signals.ListFeedback(ctx, connect.NewRequest(&monitorv1.ListFeedbackRequest{ServerId: srvA, Rating: "meh"})); codeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad rating: %v", err)
	}

	evs, err := alice.stats.ListEvents(ctx, connect.NewRequest(&monitorv1.ListEventsRequest{ServerId: srvA}))
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range evs.Msg.GetEvents() {
		switch x.GetEventId() {
		case events[0].GetEventId():
			if len(x.GetFeedback()) != 1 || x.GetFeedback()[0].GetReason() != "great" {
				t.Errorf("event 0 feedback (deduplicated, without bob's): %v", x.GetFeedback())
			}
			if !x.GetClientCapabilitiesKnown() || !slices.Equal(x.GetClientCapabilities(), []string{"elicitation", "elicitation.form", ui}) {
				t.Errorf("event 0 capabilities: %v %v", x.GetClientCapabilities(), x.GetClientCapabilitiesKnown())
			}
		case events[4].GetEventId():
			if x.GetClientCapabilitiesKnown() || len(x.GetFeedback()) != 0 {
				t.Errorf("event 4: %v", x)
			}
		}
	}
}
