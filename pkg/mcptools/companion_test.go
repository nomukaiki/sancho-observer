package mcptools

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"

	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

type fakeAgentSignals struct {
	monitorv1connect.UnimplementedSignalsServiceHandler
	fb    *monitorv1.GetAgentFeedbackRequest
	brief *monitorv1.GetImprovementBriefRequest
}

func (f *fakeAgentSignals) GetAgentFeedback(_ context.Context, req *connect.Request[monitorv1.GetAgentFeedbackRequest]) (*connect.Response[monitorv1.GetAgentFeedbackResponse], error) {
	f.fb = req.Msg
	row := &monitorv1.AgentFeedbackRow{Tool: "search", Answers: 4, Useful: 1, NotUseful: 3, UnhelpfulShare: 0.75,
		DataFit: []*monitorv1.ChoiceCount{{Choice: "too_much", Count: 3}}, Missing: []*monitorv1.CountedText{{Text: "date filter", Count: 2}}}
	return connect.NewResponse(&monitorv1.GetAgentFeedbackResponse{Total: row, Tools: []*monitorv1.AgentFeedbackRow{row},
		Versions:  []*monitorv1.VersionFeedbackRow{{ServerVersion: "2.0.0", Answers: 4, UsefulShare: 0.25}},
		Campaigns: []*monitorv1.CampaignStats{{CampaignId: "v2", Asks: 10, Answers: 4, ResponseRate: 0.4}}}), nil
}

func (f *fakeAgentSignals) GetImprovementBrief(_ context.Context, req *connect.Request[monitorv1.GetImprovementBriefRequest]) (*connect.Response[monitorv1.GetImprovementBriefResponse], error) {
	f.brief = req.Msg
	return connect.NewResponse(&monitorv1.GetImprovementBriefResponse{Markdown: "# Improve the MCP server", ServerVersion: "2.0.0", Answers: 4}), nil
}

type fakeCompanion struct {
	monitorv1connect.UnimplementedCompanionServiceHandler
	updated *monitorv1.UpdateCompanionConfigRequest
}

func (f *fakeCompanion) GetCompanionConfig(context.Context, *connect.Request[monitorv1.GetCompanionConfigRequest]) (*connect.Response[monitorv1.GetCompanionConfigResponse], error) {
	return connect.NewResponse(&monitorv1.GetCompanionConfigResponse{Revision: 3, Config: &companionv1.CompanionConfig{Surveys: &companionv1.Surveys{FeedbackTool: true}},
		Instances: []*monitorv1.CompanionInstances{{Revision: 3, Instances: 2, Ceiling: []string{"capture_payloads"}}}}), nil
}

func (f *fakeCompanion) UpdateCompanionConfig(_ context.Context, req *connect.Request[monitorv1.UpdateCompanionConfigRequest]) (*connect.Response[monitorv1.UpdateCompanionConfigResponse], error) {
	f.updated = req.Msg
	return connect.NewResponse(&monitorv1.UpdateCompanionConfigResponse{Config: req.Msg.GetConfig(), Revision: req.Msg.GetRevision() + 1}), nil
}

func TestCompanionTools(t *testing.T) {
	fs, fc := &fakeAgentSignals{}, &fakeCompanion{}
	mux := http.NewServeMux()
	mux.Handle(monitorv1connect.NewSignalsServiceHandler(fs))
	mux.Handle(monitorv1connect.NewCompanionServiceHandler(fc))
	mux.Handle(monitorv1connect.NewServerServiceHandler(&fakeServers{}))
	tools := map[string]mcp.Tool{}
	for _, tool := range Tools(Options{API: mux}) {
		tools[tool.Name] = tool
	}

	out, err := run(t, tools, "get_agent_feedback", `{"server_version":"2.0.0","tools":["search"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if fs.fb.GetServerId() != serverID || fs.fb.GetServerVersion() != "2.0.0" || len(fs.fb.GetTools()) != 1 {
		t.Fatalf("request: %v", fs.fb)
	}
	rows := out["tools"].([]any)
	row := rows[0].(map[string]any)
	if row["not_useful"].(float64) != 3 || row["data_fit"].(map[string]any)["too_much"].(float64) != 3 || len(out["campaigns"].([]any)) != 1 {
		t.Fatalf("out: %v", out)
	}

	res, err := tools["get_improvement_brief"].Handler(context.Background(), []byte(`{"tool":"search"}`))
	if err != nil {
		t.Fatal(err)
	}
	if r := res.(*mcp.Result); !strings.HasPrefix(r.Text, "# Improve") || fs.brief.GetTool() != "search" {
		t.Fatalf("brief: %v %v", r, fs.brief)
	}
	// 30 days by default.
	if d := fs.brief.GetRange().GetEnd().AsTime().Sub(fs.brief.GetRange().GetStart().AsTime()); d.Hours() != 720 {
		t.Fatalf("brief range: %v", d)
	}

	out, err = run(t, tools, "get_companion_config", `{}`)
	if err != nil || out["revision"].(float64) != 3 || !out["config"].(map[string]any)["surveys"].(map[string]any)["feedback_tool"].(bool) {
		t.Fatalf("get config: %v %v", out, err)
	}
	out, err = run(t, tools, "update_companion_config", `{"server_id":"`+serverID+`","revision":3,"config":{"surveys":{"feedback_tool":true,"campaigns":[{"id":"v2","enabled":true,"follow_up":true,"sample_rate":0.05}]}}}`)
	if err != nil || out["revision"].(float64) != 4 || fc.updated.GetConfig().GetSurveys().GetCampaigns()[0].GetId() != "v2" {
		t.Fatalf("update: %v %v", out, err)
	}
	if _, err := run(t, tools, "update_companion_config", `{"server_id":"`+serverID+`","revision":3,"config":{"surveys":{"nope":1}}}`); err == nil {
		t.Fatal("unknown config field accepted")
	}

	prompts := Prompts(Options{API: mux})
	if len(prompts) != 2 || prompts[0].Name != "improve_mcp_server" || prompts[1].Name != "run_improvement_loop" {
		t.Fatalf("prompts: %v", prompts)
	}
	pr, err := prompts[0].Handler(context.Background(), map[string]string{"server_version": "2.0.0", "last": "7d"})
	if err != nil || len(pr.Messages) != 1 || !strings.HasPrefix(pr.Messages[0].Text, "# Improve") || fs.brief.GetServerVersion() != "2.0.0" {
		t.Fatalf("prompt: %v %v", pr, err)
	}
}
