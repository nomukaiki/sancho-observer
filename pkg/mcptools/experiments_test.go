package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

type fakeExperiments struct {
	monitorv1connect.UnimplementedExperimentServiceHandler
	plan     *monitorv1.PlanExperimentRequest
	conclude *monitorv1.ConcludeExperimentRequest
}

func (f *fakeExperiments) exp() *monitorv1.Experiment {
	return &monitorv1.Experiment{Id: "e1", ServerId: serverID, CampaignId: "exp-1", Spec: f.plan.GetSpec(),
		Status: monitorv1.ExperimentStatus_EXPERIMENT_STATUS_RUNNING, BaselineVersion: "1.4.0", CreateTime: timestamppb.Now(),
		StartTime: timestamppb.Now(), EndTime: timestamppb.New(time.Now().Add(14 * 24 * time.Hour))}
}

func (f *fakeExperiments) PlanExperiment(_ context.Context, req *connect.Request[monitorv1.PlanExperimentRequest]) (*connect.Response[monitorv1.PlanExperimentResponse], error) {
	f.plan = req.Msg
	return connect.NewResponse(&monitorv1.PlanExperimentResponse{Experiment: f.exp(), Preview: &monitorv1.ExperimentPreview{
		FeedbackToolPropertiesJson: `{"had_platform":{"enum":["yes","no"]}}`, FollowUpText: "Optional feedback…", EstimatedDays: 3.5}}), nil
}

func (f *fakeExperiments) StartExperiment(context.Context, *connect.Request[monitorv1.StartExperimentRequest]) (*connect.Response[monitorv1.StartExperimentResponse], error) {
	return nil, connect.NewError(connect.CodePermissionDenied, errors.New("on this server a person starts experiments"))
}

func (f *fakeExperiments) GetExperiment(context.Context, *connect.Request[monitorv1.GetExperimentRequest]) (*connect.Response[monitorv1.GetExperimentResponse], error) {
	return connect.NewResponse(&monitorv1.GetExperimentResponse{Experiment: f.exp(), Result: &monitorv1.ExperimentResult{
		Ready: true, Verdict: monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_IMPROVED, CandidateVersion: "1.5.0",
		Metrics: []*monitorv1.MetricResult{{Metric: f.plan.GetSpec().GetPrimary(), Role: "primary", Unit: "share", HigherIsBetter: true,
			Baseline: 0.4, Candidate: 0.7, BaselineN: 40, CandidateN: 40, Difference: 0.3, DifferenceLow: 0.08, DifferenceHigh: 0.48,
			Call: monitorv1.MetricCall_METRIC_CALL_BETTER}}}}), nil
}

func (f *fakeExperiments) ConcludeExperiment(_ context.Context, req *connect.Request[monitorv1.ConcludeExperimentRequest]) (*connect.Response[monitorv1.ConcludeExperimentResponse], error) {
	f.conclude = req.Msg
	e := f.exp()
	e.Status, e.Outcome, e.SelfAssessment = monitorv1.ExperimentStatus_EXPERIMENT_STATUS_CONCLUDED, req.Msg.GetOutcome(), req.Msg.GetSelfAssessment()
	e.MeasuredVerdict, e.ClaimMismatch, e.ConcludeTime = monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_NO_CHANGE, true, timestamppb.Now()
	return connect.NewResponse(&monitorv1.ConcludeExperimentResponse{Experiment: e}), nil
}

type fakeResearch struct {
	monitorv1connect.UnimplementedResearchServiceHandler
	query string
}

func (f *fakeResearch) ListSurveyLibrary(_ context.Context, req *connect.Request[monitorv1.ListSurveyLibraryRequest]) (*connect.Response[monitorv1.ListSurveyLibraryResponse], error) {
	f.query = req.Msg.GetQuery()
	return connect.NewResponse(&monitorv1.ListSurveyLibraryResponse{Questions: []*monitorv1.LibraryQuestion{{Id: "x", Source: "experiment",
		Category: "results", ImprovedExperiments: 2, BestDifference: 0.31,
		Question: &companionv1.SurveyQuestion{Key: "k", Text: "Was it right?", Type: companionv1.AnswerType_ANSWER_TYPE_YES_NO}}}}), nil
}

func TestExperimentTools(t *testing.T) {
	fe, fr := &fakeExperiments{}, &fakeResearch{}
	mux := http.NewServeMux()
	mux.Handle(monitorv1connect.NewExperimentServiceHandler(fe))
	mux.Handle(monitorv1connect.NewResearchServiceHandler(fr))
	mux.Handle(monitorv1connect.NewServerServiceHandler(&fakeServers{}))
	tools := map[string]mcp.Tool{}
	for _, tool := range Tools(Options{API: mux, PublicURL: "https://sancho.example"}) {
		tools[tool.Name] = tool
	}
	out, err := run(t, tools, "plan_experiment", `{"title":"Platform","hypothesis":"Platform in results","tools":["search_trains"],
		"primary_metric":"answer_share:had_platform","guardrails":["error_rate","p95_latency"],
		"questions":[{"key":"had_platform","text":"Did the result include the platform?","type":"yes_no"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	sp := fe.plan.GetSpec()
	if fe.plan.GetServerId() != serverID || sp.GetPrimary().GetMetric() != monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ANSWER_SHARE ||
		sp.GetPrimary().GetQuestionKey() != "had_platform" || len(sp.GetGuardrails()) != 2 || len(sp.GetQuestions()) != 1 {
		t.Fatalf("plan request: %v", fe.plan)
	}
	if out["what_agents_see"].(map[string]any)["estimated_days"].(float64) != 3.5 {
		t.Fatalf("plan out: %v", out)
	}
	if _, err := run(t, tools, "plan_experiment", `{"title":"x","hypothesis":"y","tools":["a"],"primary_metric":"happiness"}`); err == nil || !strings.Contains(err.Error(), "unknown metric") {
		t.Fatalf("unknown metric: %v", err)
	}

	_, err = run(t, tools, "start_experiment", `{"server_id":"`+serverID+`","experiment_id":"e1"}`)
	if err == nil || !strings.Contains(err.Error(), "https://sancho.example/#/servers/"+serverID+"/experiments") {
		t.Fatalf("start in draft_only must point to the web app: %v", err)
	}

	out, err = run(t, tools, "get_experiment_result", `{"server_id":"`+serverID+`","experiment_id":"e1"}`)
	if err != nil {
		t.Fatal(err)
	}
	r := out["result"].(map[string]any)
	m := r["metrics"].([]any)[0].(map[string]any)
	if r["verdict"] != "improved" || m["call"] != "better" || m["metric"] != "answer_share:had_platform=" || !strings.Contains(out["next"].(string), "objective_met") {
		t.Fatalf("result: %v", out)
	}

	done, err := run(t, tools, "conclude_experiment", `{"server_id":"`+serverID+`","experiment_id":"e1","outcome":"improved","objective_met":"yes","sancho_helped":"partly","comment":"wanted per-client split"}`)
	if err != nil {
		t.Fatal(err)
	}
	// The reverse ask feeds Sancho's analytics only: even when the stored answer disagrees with
	// the data, the agent is not told so and does not get its answers echoed back.
	if b, _ := json.Marshal(done); strings.Contains(string(b), "disagree") || strings.Contains(string(b), "claim") || strings.Contains(string(b), "self_assessment") {
		t.Errorf("conclude result pushes back on the agent: %s", b)
	}
	lib, err := run(t, tools, "get_survey_library", `{"query":"results"}`)
	if err != nil || fr.query != "results" || lib["questions"].([]any)[0].(map[string]any)["improved_experiments"].(float64) != 2 {
		t.Fatalf("library: %v %v", lib, err)
	}

	c := fe.conclude
	if c.GetOutcome() != monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_IMPROVED || c.GetSelfAssessment().GetObjectiveMet() != monitorv1.Agreement_AGREEMENT_YES ||
		c.GetSelfAssessment().GetSanchoHelped() != monitorv1.Agreement_AGREEMENT_PARTLY {
		t.Fatalf("conclude request: %v", c)
	}
}
