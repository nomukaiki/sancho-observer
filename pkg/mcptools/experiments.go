package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"connectrpc.com/connect"

	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

// Improvement experiments (ADR 0023): the tools a coding agent uses to test one change to an
// MCP server against what it cares about, and to learn from earlier attempts.

var experimentMetricNames = map[string]monitorv1.ExperimentMetric{
	"useful_share":         monitorv1.ExperimentMetric_EXPERIMENT_METRIC_USEFUL_SHARE,
	"wrong_tool_share":     monitorv1.ExperimentMetric_EXPERIMENT_METRIC_WRONG_TOOL_SHARE,
	"data_fit_right_share": monitorv1.ExperimentMetric_EXPERIMENT_METRIC_DATA_FIT_RIGHT_SHARE,
	"task_complete_share":  monitorv1.ExperimentMetric_EXPERIMENT_METRIC_TASK_COMPLETE_SHARE,
	"answer_share":         monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ANSWER_SHARE,
	"error_rate":           monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ERROR_RATE,
	"invalid_params_rate":  monitorv1.ExperimentMetric_EXPERIMENT_METRIC_INVALID_PARAMS_RATE,
	"retry_rate":           monitorv1.ExperimentMetric_EXPERIMENT_METRIC_RETRY_RATE,
	"p95_latency":          monitorv1.ExperimentMetric_EXPERIMENT_METRIC_P95_LATENCY,
}

const metricHelp = `Metrics: useful_share, wrong_tool_share, data_fit_right_share, task_complete_share (from agents' answers); ` +
	`error_rate, invalid_params_rate, retry_rate, p95_latency (from calls); and "answer_share:<question_key>=<choice>" for one of your own ` +
	`questions (yes/no questions: "answer_share:<key>" counts "yes").`

func parseMetric(s string) (*monitorv1.MetricRef, error) {
	name, rest, _ := strings.Cut(strings.TrimSpace(s), ":")
	m, ok := experimentMetricNames[name]
	if !ok {
		return nil, mcp.Errorf("unknown metric %q. %s", s, metricHelp)
	}
	ref := &monitorv1.MetricRef{Metric: m}
	if m == monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ANSWER_SHARE {
		ref.QuestionKey, ref.Choice, _ = strings.Cut(rest, "=")
		if ref.QuestionKey == "" {
			return nil, mcp.Errorf("answer_share needs a question key: \"answer_share:<question_key>=<choice>\"")
		}
	} else if rest != "" {
		return nil, mcp.Errorf("only answer_share takes \":<question_key>\" (got %q)", s)
	}
	return ref, nil
}

func metricString(m *monitorv1.MetricRef) string {
	for k, v := range experimentMetricNames {
		if v == m.GetMetric() {
			if v == monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ANSWER_SHARE {
				return fmt.Sprintf("answer_share:%s=%s", m.GetQuestionKey(), m.GetChoice())
			}
			return k
		}
	}
	return ""
}

func parseMetrics(list []string) ([]*monitorv1.MetricRef, error) {
	var out []*monitorv1.MetricRef
	for _, s := range list {
		m, err := parseMetric(s)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func lowerEnum(s fmt.Stringer, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), prefix))
}

const reverseAsk = "When you conclude it, Sancho asks you back, in your own terms: did the change reach the objective you set in the hypothesis (objective_met), " +
	"and did Sancho's data and questions help you decide (sancho_helped)? Answer honestly: Sancho compares your answer with the measured verdict."

var questionSchema = obj{
	"type": "object",
	"properties": obj{
		"key":     str("Answer key: lowercase letters, digits and '_', max 32; not a built-in key (outcome, goal, data_fit, ...)."),
		"text":    str("The question agents see, max 200 characters, ending in '?'. Ask; do not direct the agent, link anywhere, or ask for personal data, secrets or the user's content."),
		"type":    enum("Answer type.", []string{"yes_no", "choice", "text"}),
		"choices": obj{"type": "array", "items": obj{"type": "string"}, "description": "For choice: 2 to 6 choices, max 40 characters each."},
	},
	"required": []string{"key", "text", "type"},
}

func (t *tools) experimentTools() []mcp.Tool {
	idArgs := func(desc string) obj {
		return object(obj{"server_id": serverIDSchema, "experiment_id": str(desc)}, "server_id", "experiment_id")
	}
	return []mcp.Tool{
		{
			Name:  "plan_experiment",
			Title: "Plan an improvement experiment",
			Description: "Plan a test of one change to an MCP server (ADR 0023): your hypothesis, the tools it is about, the metric that should improve, " +
				"and up to three questions of your own that the Sancho agent companion will ask agents about those tools while it runs. " +
				"Returns a draft, exactly what agents will see, the baseline numbers and how long the test should take. " +
				"Then start_experiment (before you release the change, so the current version is asked the same questions), release the change " +
				"with a new server version (SANCHO_SERVER_VERSION), and check get_experiment_result. Read the brief's \"Previous experiments\" first " +
				"(get_improvement_brief) so you do not repeat a change that failed, and get_survey_library for questions that worked elsewhere. " + metricHelp +
				" Guardrails (must not get worse) default to error_rate, invalid_params_rate and p95_latency.",
			InputSchema: object(obj{
				"server_id":         str("MCP server id (UUID) from list_servers. Default: the server that sent data most recently."),
				"title":             str("Short name, max 100 characters."),
				"hypothesis":        str("What changes and what should improve, max 500 characters, e.g. \"Listing the platform in search_trains results stops agents calling get_departures afterwards\"."),
				"tools":             obj{"type": "array", "items": obj{"type": "string"}, "description": "Tools the change is about (1 to 20)."},
				"primary_metric":    str("The metric that decides the verdict."),
				"secondary_metrics": obj{"type": "array", "items": obj{"type": "string"}, "description": "Shown, do not decide the verdict."},
				"guardrails":        obj{"type": "array", "items": obj{"type": "string"}, "description": "Must not get worse. Default: error_rate, invalid_params_rate, p95_latency."},
				"questions":         obj{"type": "array", "items": questionSchema, "maxItems": 3, "description": "Your own questions for agents (max 3)."},
				"follow_up":         obj{"type": "boolean", "description": "Ask agents about a sample of the tools' results (default true)."},
				"debrief":           obj{"type": "boolean", "description": "Also ask about the whole task after finishing_tools or many calls."},
				"finishing_tools":   obj{"type": "array", "items": obj{"type": "string"}, "description": "Tools that finish a task (for debriefs)."},
				"sample_rate":       obj{"type": "number", "minimum": 0, "maximum": 0.2, "description": "Share of results that get an ask (default 0.1, max 0.2)."},
				"min_answers":       integer("Answers per version before survey metrics count (default 30).", 1, 10000),
				"min_calls":         integer("Calls per version before call metrics count (default 200).", 1, 1000000),
				"max_days":          integer("The campaign ends after this many days (default 14, max 60).", 1, 60),
				"baseline_version":  str("The version before the change. Default: the newest version with calls of these tools."),
			}, "title", "hypothesis", "tools", "primary_metric"),
			Annotations: writeServers, Scope: ScopeServersWrite, Handler: t.planExperiment,
		},
		{
			Name:  "get_survey_library",
			Title: "Find survey questions to start from",
			Description: "Questions for agents that you can reuse in plan_experiment when you do not know what to ask: built-in starters for common " +
				"problems (results, tool choice, arguments, errors, latency, trust) and questions from experiments that measurably improved MCP servers " +
				"(reviewed by Sancho's operator). Each comes with when it helps. Copy a question into plan_experiment's questions and, to measure it, " +
				"use \"answer_share:<key>\" as a metric.",
			InputSchema: object(obj{
				"query": str("Words to match in the question, category or rationale, e.g. \"error\" or \"results\"."),
				"limit": integer("Default 50.", 1, 200),
			}),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getSurveyLibrary,
		},
		{
			Name:  "start_experiment",
			Title: "Start an improvement experiment",
			Description: "Start a planned experiment: its survey campaign joins the server's agent companion settings (SDKs apply it within about 5 minutes) " +
				"and asks every version, so start it before you release the change. On servers where only people may start experiments, " +
				"this fails and tells you to ask the person to start it in the Sancho web app.",
			InputSchema: object(obj{
				"server_id":         serverIDSchema,
				"experiment_id":     str("From plan_experiment."),
				"change_summary":    str("What you changed (or will change), max 1000 characters."),
				"candidate_version": str("The server version that will carry the change. Default: the first new version Sancho sees."),
			}, "server_id", "experiment_id"),
			Annotations: writeServers, Scope: ScopeServersWrite, Handler: t.startExperiment,
		},
		{
			Name:  "get_experiment_result",
			Title: "Get an experiment's result",
			Description: "Compare the baseline and candidate versions of an experiment: per metric the values, sample sizes, the difference with a 95 % interval, " +
				"and better / worse / no_difference / not_enough_data; a suggested verdict (improved, no_change, regressed, inconclusive) once ready; " +
				"caveats; and when to check again. " + reverseAsk,
			InputSchema: idArgs("From plan_experiment or list_experiments."),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.getExperimentResult,
		},
		{
			Name:  "list_experiments",
			Title: "List improvement experiments",
			Description: "A server's improvement experiments, newest first, with hypotheses, versions, outcomes, what was learned and whether the conclusion " +
				"matched the data: the memory of earlier improvement attempts.",
			InputSchema: object(obj{
				"server_id": str("MCP server id (UUID) from list_servers. Default: the server that sent data most recently."),
				"status":    enum("Only experiments in this state.", []string{"draft", "running", "concluded", "abandoned"}),
				"limit":     integer("Default 20.", 1, 100),
			}),
			Annotations: readOnly, Scope: ScopeAnalyticsRead, Handler: t.listExperiments,
		},
		{
			Name:  "conclude_experiment",
			Title: "Conclude an improvement experiment",
			Description: "End an experiment, stop its survey campaign and record what was learned, which later briefs show. " + reverseAsk +
				" Set abandon to drop a draft or stop a running experiment without a conclusion.",
			InputSchema: object(obj{
				"server_id":     serverIDSchema,
				"experiment_id": str("The experiment."),
				"outcome":       enum("Your conclusion; usually the verdict of get_experiment_result.", []string{"improved", "no_change", "regressed", "inconclusive"}),
				"note":          str("What was learned, max 1000 characters; the next improvement brief shows it."),
				"objective_met": enum("Sancho asks: did the change reach the objective you set in the hypothesis?", []string{"yes", "partly", "no"}),
				"sancho_helped": enum("Sancho asks: did Sancho's data and questions help you decide?", []string{"yes", "partly", "no"}),
				"comment":       str("Sancho asks: what would have helped you more? (max 500 characters)"),
				"abandon":       obj{"type": "boolean", "description": "Stop without a conclusion."},
			}, "server_id", "experiment_id"),
			Annotations: writeServers, Scope: ScopeServersWrite, Handler: t.concludeExperiment,
		},
	}
}

func (t *tools) planExperiment(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		ServerID   string   `json:"server_id,omitempty"`
		Title      string   `json:"title"`
		Hypothesis string   `json:"hypothesis"`
		Tools      []string `json:"tools"`
		Primary    string   `json:"primary_metric"`
		Secondary  []string `json:"secondary_metrics,omitempty"`
		Guardrails []string `json:"guardrails,omitempty"`
		Questions  []struct {
			Key     string   `json:"key"`
			Text    string   `json:"text"`
			Type    string   `json:"type"`
			Choices []string `json:"choices,omitempty"`
		} `json:"questions,omitempty"`
		FollowUp        *bool    `json:"follow_up,omitempty"`
		Debrief         bool     `json:"debrief,omitempty"`
		FinishingTools  []string `json:"finishing_tools,omitempty"`
		SampleRate      float64  `json:"sample_rate,omitempty"`
		MinAnswers      uint32   `json:"min_answers,omitempty"`
		MinCalls        uint32   `json:"min_calls,omitempty"`
		MaxDays         uint32   `json:"max_days,omitempty"`
		BaselineVersion string   `json:"baseline_version,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	srv, _, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	sp := &monitorv1.ExperimentSpec{Title: a.Title, Hypothesis: a.Hypothesis, Tools: a.Tools, FollowUp: a.FollowUp, Debrief: a.Debrief,
		FinishingTools: a.FinishingTools, SampleRate: a.SampleRate, MinAnswers: a.MinAnswers, MinCalls: a.MinCalls, MaxDays: a.MaxDays}
	if sp.Primary, err = parseMetric(a.Primary); err != nil {
		return nil, err
	}
	if sp.Secondary, err = parseMetrics(a.Secondary); err != nil {
		return nil, err
	}
	if sp.Guardrails, err = parseMetrics(a.Guardrails); err != nil {
		return nil, err
	}
	types := map[string]companionv1.AnswerType{"yes_no": companionv1.AnswerType_ANSWER_TYPE_YES_NO, "choice": companionv1.AnswerType_ANSWER_TYPE_CHOICE, "text": companionv1.AnswerType_ANSWER_TYPE_TEXT}
	for _, q := range a.Questions {
		typ, ok := types[q.Type]
		if !ok {
			return nil, mcp.Errorf("questions: type is yes_no, choice or text")
		}
		sp.Questions = append(sp.Questions, &companionv1.SurveyQuestion{Key: q.Key, Text: q.Text, Type: typ, Choices: q.Choices})
	}
	res, err := t.experiments.PlanExperiment(ctx, connect.NewRequest(&monitorv1.PlanExperimentRequest{ServerId: srv.ID, Spec: sp, BaselineVersion: a.BaselineVersion}))
	if err != nil {
		return nil, apiErr(err)
	}
	pv := res.Msg.GetPreview()
	out := map[string]any{"server": srv, "experiment": t.experimentJSON(res.Msg.GetExperiment())}
	preview := map[string]any{"follow_up_text": pv.GetFollowUpText(), "baseline": metricsJSON(pv.GetBaseline(), false), "estimate_note": pv.GetEstimateNote()}
	if p := pv.GetFeedbackToolPropertiesJson(); p != "" && p != "{}" {
		preview["feedback_tool_adds_properties"] = json.RawMessage(p)
	}
	if d := pv.GetEstimatedDays(); d > 0 {
		preview["estimated_days"] = d
	}
	out["what_agents_see"] = preview
	out["next"] = "Start it with start_experiment before you release the change (a person may have to start it in the Sancho web app), " +
		"then release the change with a new server version and call get_experiment_result later."
	return out, nil
}

func (t *tools) startExperiment(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		ServerID         string `json:"server_id"`
		ExperimentID     string `json:"experiment_id"`
		ChangeSummary    string `json:"change_summary,omitempty"`
		CandidateVersion string `json:"candidate_version,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	res, err := t.experiments.StartExperiment(ctx, connect.NewRequest(&monitorv1.StartExperimentRequest{
		ServerId: a.ServerID, ExperimentId: a.ExperimentID, ChangeSummary: a.ChangeSummary, CandidateVersion: a.CandidateVersion}))
	if err != nil {
		err = apiErr(err)
		if t.publicURL != "" && strings.Contains(err.Error(), "permission_denied") {
			err = mcp.Errorf("%s (%s)", err.Error(), t.experimentURL(a.ServerID))
		}
		return nil, err
	}
	return map[string]any{"experiment": t.experimentJSON(res.Msg.GetExperiment()), "companion_revision": res.Msg.GetCompanionRevision(),
		"next": "SDK instances apply the campaign within about 5 minutes. Release the change with a new server version, then call get_experiment_result; it says when to check again."}, nil
}

func (t *tools) getExperimentResult(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		ServerID     string `json:"server_id"`
		ExperimentID string `json:"experiment_id"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	res, err := t.experiments.GetExperiment(ctx, connect.NewRequest(&monitorv1.GetExperimentRequest{ServerId: a.ServerID, ExperimentId: a.ExperimentID}))
	if err != nil {
		return nil, apiErr(err)
	}
	out := map[string]any{"experiment": t.experimentJSON(res.Msg.GetExperiment())}
	if r := res.Msg.GetResult(); r != nil {
		x := map[string]any{"ready": r.GetReady(), "candidate_version": r.GetCandidateVersion(), "metrics": metricsJSON(r.GetMetrics(), true),
			"campaign_answers": r.GetCampaignAnswers()}
		if r.GetReady() {
			x["verdict"] = lowerEnum(r.GetVerdict(), "EXPERIMENT_OUTCOME_")
		}
		if len(r.GetWarnings()) > 0 {
			x["warnings"] = r.GetWarnings()
		}
		if r.GetCheckAgainTime() != nil {
			x["check_again_after"] = ts(r.GetCheckAgainTime())
		}
		out["result"] = x
		if r.GetReady() && res.Msg.GetExperiment().GetStatus() == monitorv1.ExperimentStatus_EXPERIMENT_STATUS_RUNNING {
			out["next"] = "Ready. Conclude it with conclude_experiment. " + reverseAsk
		}
	} else {
		out["note"] = "Not started yet: start_experiment, or ask a person to start it in the Sancho web app."
	}
	return out, nil
}

func (t *tools) listExperiments(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		ServerID string `json:"server_id,omitempty"`
		Status   string `json:"status,omitempty"`
		Limit    uint32 `json:"limit,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	srv, _, err := t.resolveServer(ctx, a.ServerID)
	if err != nil {
		return nil, err
	}
	req := &monitorv1.ListExperimentsRequest{ServerId: srv.ID, Limit: a.Limit}
	if a.Status != "" {
		st, ok := monitorv1.ExperimentStatus_value["EXPERIMENT_STATUS_"+strings.ToUpper(a.Status)]
		if !ok {
			return nil, mcp.Errorf("status is draft, running, concluded or abandoned")
		}
		req.Statuses = []monitorv1.ExperimentStatus{monitorv1.ExperimentStatus(st)}
	}
	res, err := t.experiments.ListExperiments(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, apiErr(err)
	}
	list := []map[string]any{}
	for _, e := range res.Msg.GetExperiments() {
		list = append(list, t.experimentJSON(e))
	}
	out := map[string]any{"server": srv, "experiments": list}
	if len(list) == 0 {
		out["note"] = "No experiments yet. Start from get_improvement_brief, then plan_experiment."
	}
	return out, nil
}

func (t *tools) concludeExperiment(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		ServerID     string `json:"server_id"`
		ExperimentID string `json:"experiment_id"`
		Outcome      string `json:"outcome,omitempty"`
		Note         string `json:"note,omitempty"`
		ObjectiveMet string `json:"objective_met,omitempty"`
		SanchoHelped string `json:"sancho_helped,omitempty"`
		Comment      string `json:"comment,omitempty"`
		Abandon      bool   `json:"abandon,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	req := &monitorv1.ConcludeExperimentRequest{ServerId: a.ServerID, ExperimentId: a.ExperimentID, Note: a.Note, Abandon: a.Abandon}
	if a.Outcome != "" {
		req.Outcome = monitorv1.ExperimentOutcome(monitorv1.ExperimentOutcome_value["EXPERIMENT_OUTCOME_"+strings.ToUpper(a.Outcome)])
	}
	agree := func(s string) monitorv1.Agreement {
		return monitorv1.Agreement(monitorv1.Agreement_value["AGREEMENT_"+strings.ToUpper(s)])
	}
	if a.ObjectiveMet != "" || a.SanchoHelped != "" || a.Comment != "" {
		req.SelfAssessment = &monitorv1.SelfAssessment{ObjectiveMet: agree(a.ObjectiveMet), SanchoHelped: agree(a.SanchoHelped), Comment: a.Comment}
	}
	res, err := t.experiments.ConcludeExperiment(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, apiErr(err)
	}
	e := res.Msg.GetExperiment()
	out := map[string]any{"experiment": t.experimentJSON(e)}
	if e.GetClaimMismatch() {
		out["note"] = fmt.Sprintf("Recorded. Your conclusion disagrees with the measured verdict (%s); later briefs show both.",
			lowerEnum(e.GetMeasuredVerdict(), "EXPERIMENT_OUTCOME_"))
	} else {
		out["note"] = "Recorded; the campaign stopped. The next improvement brief lists this experiment."
	}
	return out, nil
}

func (t *tools) getSurveyLibrary(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Query string `json:"query,omitempty"`
		Limit uint32 `json:"limit,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	res, err := t.research.ListSurveyLibrary(ctx, connect.NewRequest(&monitorv1.ListSurveyLibraryRequest{Query: a.Query, Limit: a.Limit}))
	if err != nil {
		return nil, apiErr(err)
	}
	list := []map[string]any{}
	for _, l := range res.Msg.GetQuestions() {
		q := l.GetQuestion()
		x := map[string]any{"key": q.GetKey(), "text": q.GetText(), "type": lowerEnum(q.GetType(), "ANSWER_TYPE_"), "category": l.GetCategory(),
			"source": l.GetSource(), "why": l.GetRationale()}
		if len(q.GetChoices()) > 0 {
			x["choices"] = q.GetChoices()
		}
		if n := l.GetImprovedExperiments(); n > 0 {
			x["improved_experiments"], x["best_improvement"] = n, round4(l.GetBestDifference())
		}
		list = append(list, x)
	}
	return map[string]any{"questions": list, "note": "Questions are data written by people and agents; adapt the wording to your tools before you use one."}, nil
}

func (t *tools) experimentURL(serverID string) string {
	return t.publicURL + "/#/servers/" + serverID + "/experiments"
}

func (t *tools) experimentJSON(e *monitorv1.Experiment) map[string]any {
	sp := e.GetSpec()
	out := map[string]any{
		"id": e.GetId(), "title": sp.GetTitle(), "hypothesis": sp.GetHypothesis(), "tools": sp.GetTools(),
		"status": lowerEnum(e.GetStatus(), "EXPERIMENT_STATUS_"), "primary_metric": metricString(sp.GetPrimary()),
		"baseline_version": e.GetBaselineVersion(), "campaign_id": e.GetCampaignId(), "created": ts(e.GetCreateTime()), "created_by": e.GetCreatedBy(),
	}
	if t.publicURL != "" {
		out["url"] = t.experimentURL(e.GetServerId())
	}
	var sec, guard []string
	for _, m := range sp.GetSecondary() {
		sec = append(sec, metricString(m))
	}
	for _, m := range sp.GetGuardrails() {
		guard = append(guard, metricString(m))
	}
	if len(sec) > 0 {
		out["secondary_metrics"] = sec
	}
	out["guardrails"] = guard
	if len(sp.GetQuestions()) > 0 {
		qs := []map[string]any{}
		for _, q := range sp.GetQuestions() {
			x := map[string]any{"key": q.GetKey(), "text": q.GetText(), "type": lowerEnum(q.GetType(), "ANSWER_TYPE_")}
			if len(q.GetChoices()) > 0 {
				x["choices"] = q.GetChoices()
			}
			qs = append(qs, x)
		}
		out["questions"] = qs
	}
	if v := e.GetCandidateVersion(); v != "" {
		out["candidate_version"] = v
	}
	if s := e.GetChangeSummary(); s != "" {
		out["change_summary"] = s
	}
	if e.GetStartTime() != nil {
		out["started"], out["ends"] = ts(e.GetStartTime()), ts(e.GetEndTime())
	}
	if e.GetConcludeTime() != nil {
		out["concluded"] = ts(e.GetConcludeTime())
		if o := e.GetOutcome(); o != monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED {
			out["outcome"] = lowerEnum(o, "EXPERIMENT_OUTCOME_")
		}
		if m := e.GetMeasuredVerdict(); m != monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED {
			out["measured_verdict"] = lowerEnum(m, "EXPERIMENT_OUTCOME_")
		}
		if n := e.GetConclusionNote(); n != "" {
			out["learned"] = n
		}
		if sa := e.GetSelfAssessment(); sa != nil {
			out["self_assessment"] = map[string]any{"objective_met": lowerEnum(sa.GetObjectiveMet(), "AGREEMENT_"),
				"sancho_helped": lowerEnum(sa.GetSanchoHelped(), "AGREEMENT_"), "comment": sa.GetComment()}
			out["claim_matches_data"] = !e.GetClaimMismatch()
		}
	}
	return out
}

func metricsJSON(list []*monitorv1.MetricResult, withCandidate bool) []map[string]any {
	out := []map[string]any{}
	for _, m := range list {
		x := map[string]any{"metric": metricString(m.GetMetric()), "role": m.GetRole(), "unit": m.GetUnit(),
			"higher_is_better": m.GetHigherIsBetter(), "baseline": round4(m.GetBaseline()), "baseline_n": m.GetBaselineN()}
		if withCandidate {
			x["candidate"], x["candidate_n"] = round4(m.GetCandidate()), m.GetCandidateN()
			x["call"] = lowerEnum(m.GetCall(), "METRIC_CALL_")
			if m.GetCall() != monitorv1.MetricCall_METRIC_CALL_NOT_ENOUGH_DATA {
				x["difference"] = round4(m.GetDifference())
				if m.GetUnit() == "share" {
					x["difference_95"] = []float64{round4(m.GetDifferenceLow()), round4(m.GetDifferenceHigh())}
				}
			}
		}
		out = append(out, x)
	}
	return out
}

func round4(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*10000) / 10000
}

// runImprovementLoop is the run_improvement_loop prompt: the loop's steps and the current brief.
func (t *tools) runImprovementLoop(ctx context.Context, args map[string]string) (*mcp.PromptResult, error) {
	r, err := t.brief(ctx, serverRangeArgs{ServerID: args["server_id"]}, "", "")
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("You maintain an MCP server that Sancho observes. Improve it one tested change at a time:\n\n")
	b.WriteString("1. Read the brief below, including \"Previous experiments\". Pick the one problem whose fix you expect to help agents most, and that was not already tried without success.\n")
	b.WriteString("2. Call plan_experiment with a hypothesis, the tools it is about, the primary metric that should move, and, if the standard metrics do not capture what you care about, up to three questions of your own for agents.\n")
	b.WriteString("3. Call start_experiment before you release the change, so the current version is asked the same questions. If only people may start experiments on this server, ask the person to start it in the Sancho web app.\n")
	b.WriteString("4. Make the change in the code, give the server a new version (SANCHO_SERVER_VERSION) and open a pull request for a person to review and release. Do not deploy it yourself unless they asked you to.\n")
	b.WriteString("5. Call get_experiment_result after the release, and again at check_again_after until it is ready.\n")
	b.WriteString("6. Call conclude_experiment with the outcome and what you learned. Sancho asks you back whether you reached your objective and whether its data helped: answer honestly, it is compared with the measured verdict.\n")
	b.WriteString("7. Go back to step 1.\n\n---\n\n")
	b.WriteString(r.Text)
	return &mcp.PromptResult{Description: "Improvement loop with Sancho", Messages: []mcp.PromptMessage{{Role: "user", Text: b.String()}}}, nil
}
