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

type fixedVerifier collector.Identity

func (v fixedVerifier) Verify(context.Context, string) (collector.Identity, error) {
	return collector.Identity(v), nil
}

// TestClientInferredFromUserAgent: a stateless HTTP server sends one initialize that names its
// client and later requests that carry only the User-Agent. The collector stores the later
// requests under the learned client, marked inferred, and the API serves both fields.
func TestClientInferredFromUserAgent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice := e.newUser("alice@example.com")
	created, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "stateless"}))
	if err != nil {
		t.Fatal(err)
	}
	srv := created.Msg.GetServer().GetId()
	svc := collector.NewService(fixedVerifier{ServerID: srv, EventRetentionDays: 30, RollupRetentionDays: 400}, e.ch,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	now := time.Now()
	ev := func(method, ua string, client *mcpv1.ClientInfo, ago time.Duration) *collectorv1.McpEvent {
		return &collectorv1.McpEvent{
			EventId: uuid.NewString(), StartTimeUnixNano: uint64(now.Add(-ago).UnixNano()), Method: method,
			Status: mcpv1.CallStatus_CALL_STATUS_OK, Transport: mcpv1.Transport_TRANSPORT_STREAMABLE_HTTP,
			Client: client, UserAgent: ua,
		}
	}
	export := func(events ...*collectorv1.McpEvent) {
		t.Helper()
		res, err := svc.Export(ctx, connect.NewRequest(&collectorv1.ExportRequest{Resource: &collectorv1.Resource{}, Events: events}))
		if err != nil || res.Msg.GetAcceptedEvents() != uint32(len(events)) {
			t.Fatalf("export: %v %v", err, res)
		}
	}
	export(ev("initialize", "node", &mcpv1.ClientInfo{Name: "Anthropic/ClaudeAI", Version: "1.0.0"}, 4*time.Second))
	export(
		ev("tools/list", "node", nil, 3*time.Second),
		ev("tools/call", "claude-code/2.1.3 (cli)", nil, 2*time.Second),
		ev("resources/list", "", nil, time.Second),
	)

	res, err := alice.stats.ListEvents(ctx, connect.NewRequest(&monitorv1.ListEventsRequest{ServerId: srv}))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*monitorv1.Event{}
	for _, x := range res.Msg.GetEvents() {
		got[x.GetMethod()] = x
	}
	check := func(method, name, version, ua string, inferred bool) {
		t.Helper()
		x := got[method]
		if x == nil {
			t.Fatalf("%s missing", method)
		}
		if x.GetClient().GetName() != name || x.GetClient().GetVersion() != version || x.GetUserAgent() != ua || x.GetClientInferred() != inferred {
			t.Errorf("%s: client=%v ua=%q inferred=%v", method, x.GetClient(), x.GetUserAgent(), x.GetClientInferred())
		}
	}
	check("initialize", "Anthropic/ClaudeAI", "1.0.0", "node", false)
	check("tools/list", "Anthropic/ClaudeAI", "1.0.0", "node", true)             // learned from initialize
	check("tools/call", "claude-code", "2.1.3", "claude-code/2.1.3 (cli)", true) // from the product token
	check("resources/list", "", "", "", false)                                   // nothing to go on
}
