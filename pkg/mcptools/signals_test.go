package mcptools

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

type fakeSignals struct {
	monitorv1connect.UnimplementedSignalsServiceHandler
	caps *monitorv1.GetClientCapabilitiesRequest
	sum  *monitorv1.GetFeedbackSummaryRequest
	list *monitorv1.ListFeedbackRequest
}

func (f *fakeSignals) GetClientCapabilities(ctx context.Context, req *connect.Request[monitorv1.GetClientCapabilitiesRequest]) (*connect.Response[monitorv1.GetClientCapabilitiesResponse], error) {
	if ctx.Value(callerKey{}) != "alice" {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("caller identity did not reach the API"))
	}
	f.caps = req.Msg
	return connect.NewResponse(&monitorv1.GetClientCapabilitiesResponse{TotalCalls: 10, KnownCalls: 8, Rows: []*monitorv1.ClientCapabilityRow{
		{Capability: "extensions.io.modelcontextprotocol/ui", Calls: 6, Share: 0.75, Clients: 1, TopClients: []string{"claude"}},
	}}), nil
}

func (f *fakeSignals) GetFeedbackSummary(_ context.Context, req *connect.Request[monitorv1.GetFeedbackSummaryRequest]) (*connect.Response[monitorv1.GetFeedbackSummaryResponse], error) {
	f.sum = req.Msg
	row := &monitorv1.FeedbackSummaryRow{Target: "search", Feedback: 4, Positive: 3, Negative: 1, RatedCalls: 4, Calls: 40, FeedbackRate: 0.1, PositiveShare: 0.75}
	return connect.NewResponse(&monitorv1.GetFeedbackSummaryResponse{Total: row, Rows: []*monitorv1.FeedbackSummaryRow{row}}), nil
}

func (f *fakeSignals) ListFeedback(_ context.Context, req *connect.Request[monitorv1.ListFeedbackRequest]) (*connect.Response[monitorv1.ListFeedbackResponse], error) {
	f.list = req.Msg
	return connect.NewResponse(&monitorv1.ListFeedbackResponse{Feedback: []*monitorv1.FeedbackItem{
		{FeedbackId: "f1", Rating: "negative", Reason: "stale data", Target: "search", EventId: "e1"},
	}}), nil
}

func TestSignalTools(t *testing.T) {
	fs := &fakeSignals{}
	mux := http.NewServeMux()
	mux.Handle(monitorv1connect.NewSignalsServiceHandler(fs))
	tools := map[string]mcp.Tool{}
	for _, tool := range Tools(Options{API: mux}) {
		tools[tool.Name] = tool
	}

	out, err := run(t, tools, "get_client_capabilities", `{"server_id":"`+serverID+`","last":"7d","filters":{"method":["tools/call"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if fs.caps.GetLimit() != 30 || len(fs.caps.GetFilters()) != 1 {
		t.Fatalf("request: %v", fs.caps)
	}
	row := out["capabilities"].([]any)[0].(map[string]any)
	if out["known_requests"] != float64(8) || row["share"] != 0.75 || row["capability"] != "extensions.io.modelcontextprotocol/ui" {
		t.Fatalf("out: %v", out)
	}

	out, err = run(t, tools, "get_feedback", `{"server_id":"`+serverID+`","tool":"search","rating":"negative","recent":5}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.sum.GetTargets()) != 1 || fs.list.GetRating() != "negative" || fs.list.GetTarget() != "search" || fs.list.GetPageSize() != 5 {
		t.Fatalf("requests: %v %v", fs.sum, fs.list)
	}
	if out["total"].(map[string]any)["positive_share"] != 0.75 || out["recent"].([]any)[0].(map[string]any)["reason"] != "stale data" {
		t.Fatalf("out: %v", out)
	}

	for _, bad := range []string{`{"server_id":"` + serverID + `","rating":"meh"}`, `{"server_id":"` + serverID + `","typo":1}`, `{}`} {
		if _, err := run(t, tools, "get_feedback", bad); err == nil {
			t.Errorf("%s: accepted", bad)
		} else if _, ok := mcp.AsToolError(err); !ok {
			t.Errorf("%s: want a tool error, got %v", bad, err)
		}
	}
}
