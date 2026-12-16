package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
	"github.com/nomukaiki/sancho-observer/pkg/account"
	"github.com/nomukaiki/sancho-observer/pkg/companion"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
	"github.com/nomukaiki/sancho-observer/pkg/research"
)

// Improvement experiments (ADR 0023). An experiment is a row in Postgres `experiments`; while
// it runs, its survey campaign (id = campaign_id, with the experiment's own questions) is part
// of the server's companion configuration, so SDKs ask agents through ADR 0016's channels and
// need no support for experiments. Every request carries server_id (TenantInterceptor) and
// every query filters by it.

// Limits and defaults (ADR 0023).
const (
	maxRunningExperiments   = 3
	maxDraftExperiments     = 20
	maxExperimentTools      = 20
	maxExperimentTitle      = 100
	maxHypothesis           = 500
	maxExperimentNote       = 1000
	maxSelfAssessment       = 500
	defaultExperimentSample = 0.1
	defaultMinAnswers       = 30
	defaultMinCalls         = 200
	defaultMaxDays          = 14
	maxMaxDays              = 60
	// baselineLookback is how far before the plan baseline data is read.
	baselineLookback = 14 * 24 * time.Hour
	// assumedAnswerRate is the share of follow-up asks agents answer, for estimates only.
	assumedAnswerRate = 0.3
)

// ExperimentService implements monitorv1connect.ExperimentServiceHandler.
type ExperimentService struct {
	pg     *pgxpool.Pool
	ch     driver.Conn
	policy CompanionPolicy
	// agentDefault is the agent access of servers without a stored setting.
	agentDefault monitorv1.AgentExperimentAccess
	// research offers the questions of improving experiments to the survey library.
	research *research.Store
	log      *slog.Logger
	now      func() time.Time
}

var _ monitorv1connect.ExperimentServiceHandler = (*ExperimentService)(nil)

func NewExperimentService(pg *pgxpool.Pool, ch driver.Conn, policy CompanionPolicy, rs *research.Store, log *slog.Logger) *ExperimentService {
	if log == nil {
		log = slog.Default()
	}
	return &ExperimentService{pg: pg, ch: ch, policy: policy, research: rs, log: log, now: time.Now,
		agentDefault: monitorv1.AgentExperimentAccess_AGENT_EXPERIMENT_ACCESS_DRAFT_ONLY}
}

var specJSON = protojson.MarshalOptions{UseProtoNames: true}

// caller describes who makes a request: a person in the web app, or an agent through an
// OAuth client (the Sancho MCP server or the CLI).
type caller struct {
	name  string
	agent bool
}

func callerOf(ctx context.Context) (caller, error) {
	p, err := account.Require(ctx)
	if err != nil {
		return caller{}, err
	}
	c := caller{name: p.Actor()}
	if c.name == "" {
		c.name = "operator"
	}
	if g, ok := oauth.GrantFrom(ctx); ok {
		c.agent = true
		if g.ClientID != "" {
			c.name += " via " + g.ClientID
		}
	}
	return c, nil
}

// --- settings ---

var accessNames = map[monitorv1.AgentExperimentAccess]string{
	monitorv1.AgentExperimentAccess_AGENT_EXPERIMENT_ACCESS_OFF:        "off",
	monitorv1.AgentExperimentAccess_AGENT_EXPERIMENT_ACCESS_DRAFT_ONLY: "draft_only",
	monitorv1.AgentExperimentAccess_AGENT_EXPERIMENT_ACCESS_ON:         "on",
}

func accessFromName(s string) monitorv1.AgentExperimentAccess {
	for k, v := range accessNames {
		if v == s {
			return k
		}
	}
	return monitorv1.AgentExperimentAccess_AGENT_EXPERIMENT_ACCESS_UNSPECIFIED
}

func (s *ExperimentService) agentAccess(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, sid uuid.UUID) (monitorv1.AgentExperimentAccess, string, time.Time, error) {
	var name, by string
	var at time.Time
	err := q.QueryRow(ctx, `SELECT agent_access, updated_by, updated_at FROM experiment_settings WHERE server_id = $1`, sid).Scan(&name, &by, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.agentDefault, "", time.Time{}, nil
	}
	if err != nil {
		return 0, "", time.Time{}, err
	}
	return accessFromName(name), by, at, nil
}

func (s *ExperimentService) GetExperimentSettings(ctx context.Context, req *connect.Request[monitorv1.GetExperimentSettingsRequest]) (*connect.Response[monitorv1.GetExperimentSettingsResponse], error) {
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	a, by, at, err := s.agentAccess(ctx, s.pg, sid)
	if err != nil {
		return nil, err
	}
	res := &monitorv1.GetExperimentSettingsResponse{AgentAccess: a, UpdatedBy: by}
	if !at.IsZero() {
		res.UpdatedTime = timestamppb.New(at)
	}
	return connect.NewResponse(res), nil
}

func (s *ExperimentService) UpdateExperimentSettings(ctx context.Context, req *connect.Request[monitorv1.UpdateExperimentSettingsRequest]) (*connect.Response[monitorv1.UpdateExperimentSettingsResponse], error) {
	p, err := account.Require(ctx)
	if err != nil {
		return nil, err
	}
	// Agents must not widen their own access (the RPC is also missing from procedureScopes).
	if _, ok := oauth.GrantFrom(ctx); ok {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only a person in the Sancho web app can change who may run experiments"))
	}
	if !p.IsOwner() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only organization owners can change who may run experiments"))
	}
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	name, ok := accessNames[req.Msg.GetAgentAccess()]
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("agent_access is required"))
	}
	if _, err := s.pg.Exec(ctx, `INSERT INTO experiment_settings (server_id, agent_access, updated_by, updated_at) VALUES ($1, $2, $3, now())
		ON CONFLICT (server_id) DO UPDATE SET agent_access = EXCLUDED.agent_access, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		sid, name, p.Actor()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.UpdateExperimentSettingsResponse{AgentAccess: req.Msg.GetAgentAccess()}), nil
}

// --- spec ---

func defaultGuardrails() []*monitorv1.MetricRef {
	return []*monitorv1.MetricRef{
		{Metric: monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ERROR_RATE},
		{Metric: monitorv1.ExperimentMetric_EXPERIMENT_METRIC_INVALID_PARAMS_RATE},
		{Metric: monitorv1.ExperimentMetric_EXPERIMENT_METRIC_P95_LATENCY},
	}
}

func metricKey(m *monitorv1.MetricRef) string {
	if m.GetMetric() == monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ANSWER_SHARE {
		return fmt.Sprintf("answer_share:%s=%s", m.GetQuestionKey(), m.GetChoice())
	}
	return strings.ToLower(strings.TrimPrefix(m.GetMetric().String(), "EXPERIMENT_METRIC_"))
}

// surveyMetric reports whether a metric is computed from survey answers (else from calls).
func surveyMetric(m monitorv1.ExperimentMetric) bool { return m >= 1 && m < 10 }

// normalizeSpec validates a spec and fills defaults. It returns a user-facing error.
func normalizeSpec(sp *monitorv1.ExperimentSpec) error {
	sp.Title = strings.TrimSpace(sp.GetTitle())
	sp.Hypothesis = strings.TrimSpace(sp.GetHypothesis())
	switch {
	case sp.Title == "" || utf8.RuneCountInString(sp.Title) > maxExperimentTitle:
		return fmt.Errorf("spec.title: 1-%d characters", maxExperimentTitle)
	case sp.Hypothesis == "" || utf8.RuneCountInString(sp.Hypothesis) > maxHypothesis:
		return fmt.Errorf("spec.hypothesis: 1-%d characters: what changes and what should improve", maxHypothesis)
	case len(sp.GetTools()) == 0 || len(sp.GetTools()) > maxExperimentTools:
		return fmt.Errorf("spec.tools: 1 to %d tools the change is about", maxExperimentTools)
	case sp.GetPrimary() == nil:
		return errors.New("spec.primary: the metric that decides the verdict is required")
	case len(sp.GetSecondary()) > 5 || len(sp.GetGuardrails()) > 5:
		return errors.New("spec.secondary, spec.guardrails: at most 5 each")
	case sp.GetSampleRate() < 0 || sp.GetSampleRate() > companion.MaxSampleRate:
		return fmt.Errorf("spec.sample_rate: between 0 and %.2f", companion.MaxSampleRate)
	case sp.GetMaxDays() > maxMaxDays:
		return fmt.Errorf("spec.max_days: at most %d", maxMaxDays)
	case sp.GetMinAnswers() > 10000 || sp.GetMinCalls() > 1_000_000:
		return errors.New("spec.min_answers / min_calls: too large")
	}
	for _, t := range append(slices.Clone(sp.GetTools()), sp.GetFinishingTools()...) {
		if t == "" || len(t) > companion.MaxToolName {
			return fmt.Errorf("spec.tools: names of 1-%d bytes", companion.MaxToolName)
		}
	}
	if len(sp.GetQuestions()) > companion.MaxQuestions {
		return fmt.Errorf("spec.questions: at most %d", companion.MaxQuestions)
	}
	// Questions are checked as campaign questions (the companion's rules plus the text
	// checks); scope each to the experiment's tools.
	keys := map[string]bool{}
	cp := &companionv1.Campaign{Id: "check", Questions: sp.GetQuestions()}
	if err := companion.Validate(&companionv1.CompanionConfig{Surveys: &companionv1.Surveys{Campaigns: []*companionv1.Campaign{cp}}}); err != nil {
		return errors.New(strings.Replace(err.Error(), "surveys.campaigns[0].questions", "spec.questions", 1))
	}
	for _, q := range sp.GetQuestions() {
		keys[q.GetKey()] = true
		if len(q.GetTools()) == 0 {
			q.Tools = slices.Clone(sp.GetTools())
		}
	}
	if sp.Guardrails == nil {
		// Defaults skip metrics the spec already tracks as primary or secondary.
		tracked := map[monitorv1.ExperimentMetric]bool{sp.GetPrimary().GetMetric(): true}
		for _, m := range sp.GetSecondary() {
			tracked[m.GetMetric()] = true
		}
		sp.Guardrails = []*monitorv1.MetricRef{}
		for _, g := range defaultGuardrails() {
			if !tracked[g.GetMetric()] {
				sp.Guardrails = append(sp.Guardrails, g)
			}
		}
	}
	seen := map[string]bool{}
	for _, m := range append(append([]*monitorv1.MetricRef{sp.GetPrimary()}, sp.GetSecondary()...), sp.GetGuardrails()...) {
		if _, ok := monitorv1.ExperimentMetric_name[int32(m.GetMetric())]; !ok || m.GetMetric() == monitorv1.ExperimentMetric_EXPERIMENT_METRIC_UNSPECIFIED {
			return errors.New("spec metrics: unknown metric")
		}
		if m.GetMetric() == monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ANSWER_SHARE {
			if !keys[m.GetQuestionKey()] {
				return fmt.Errorf("spec metrics: answer_share needs question_key of one of the experiment's questions, got %q", m.GetQuestionKey())
			}
			q := questionByKey(sp, m.GetQuestionKey())
			switch q.GetType() {
			case companionv1.AnswerType_ANSWER_TYPE_YES_NO:
				if m.Choice == "" {
					m.Choice = "yes"
				}
				if m.Choice != "yes" && m.Choice != "no" {
					return errors.New("spec metrics: answer_share choice of a yes/no question is yes or no")
				}
			case companionv1.AnswerType_ANSWER_TYPE_CHOICE:
				if !slices.Contains(q.GetChoices(), m.GetChoice()) {
					return fmt.Errorf("spec metrics: answer_share choice must be one of %v", q.GetChoices())
				}
			default:
				return errors.New("spec metrics: answer_share needs a yes/no or choice question")
			}
		} else if m.GetQuestionKey() != "" || m.GetChoice() != "" {
			return errors.New("spec metrics: question_key and choice are only for answer_share")
		}
		k := metricKey(m)
		if seen[k] {
			return fmt.Errorf("spec metrics: %s is listed twice", k)
		}
		seen[k] = true
	}
	return nil
}

func questionByKey(sp *monitorv1.ExperimentSpec, key string) *companionv1.SurveyQuestion {
	for _, q := range sp.GetQuestions() {
		if q.GetKey() == key {
			return q
		}
	}
	return nil
}

func specDefaults(sp *monitorv1.ExperimentSpec) (sample float64, minAnswers, minCalls uint64, maxDays int) {
	sample, minAnswers, minCalls, maxDays = sp.GetSampleRate(), uint64(sp.GetMinAnswers()), uint64(sp.GetMinCalls()), int(sp.GetMaxDays())
	if sample == 0 {
		sample = defaultExperimentSample
	}
	if minAnswers == 0 {
		minAnswers = defaultMinAnswers
	}
	if minCalls == 0 {
		minCalls = defaultMinCalls
	}
	if maxDays == 0 {
		maxDays = defaultMaxDays
	}
	return
}

// campaignFor is the survey campaign that runs an experiment. It targets every version, so
// the baseline is asked the same questions while it still serves traffic (start the
// experiment before deploying the change).
func campaignFor(e *monitorv1.Experiment) *companionv1.Campaign {
	sp := e.GetSpec()
	sample, _, _, _ := specDefaults(sp)
	follow := sp.FollowUp == nil || sp.GetFollowUp()
	return &companionv1.Campaign{
		Id: e.GetCampaignId(), Name: truncate("Experiment: "+sp.GetTitle(), 100), Enabled: true,
		FollowUp: follow, Debrief: sp.GetDebrief(), Tools: sp.GetTools(), FinishingTools: sp.GetFinishingTools(),
		SampleRate: sample, StartTime: e.GetStartTime(), EndTime: e.GetEndTime(),
		Questions: sp.GetQuestions(),
	}
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// --- storage ---

const experimentColumns = `id, server_id, campaign_id, spec, baseline_version, candidate_version, change_summary, status, outcome,
	measured_verdict, conclusion_note, self_assessment, created_by, created_by_agent, started_by, created_at, started_at, ends_at, concluded_at`

var statusNames = map[monitorv1.ExperimentStatus]string{
	monitorv1.ExperimentStatus_EXPERIMENT_STATUS_DRAFT:     "draft",
	monitorv1.ExperimentStatus_EXPERIMENT_STATUS_RUNNING:   "running",
	monitorv1.ExperimentStatus_EXPERIMENT_STATUS_CONCLUDED: "concluded",
	monitorv1.ExperimentStatus_EXPERIMENT_STATUS_ABANDONED: "abandoned",
}

func outcomeName(o monitorv1.ExperimentOutcome) string {
	if o == monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(o.String(), "EXPERIMENT_OUTCOME_"))
}

func outcomeFromName(s string) monitorv1.ExperimentOutcome {
	return monitorv1.ExperimentOutcome(monitorv1.ExperimentOutcome_value["EXPERIMENT_OUTCOME_"+strings.ToUpper(s)])
}

func scanExperiment(row pgx.Row) (*monitorv1.Experiment, error) {
	var (
		e                         monitorv1.Experiment
		id, sid                   uuid.UUID
		spec, self                []byte
		status, outcome, measured string
		created                   time.Time
		started, ends, concluded  *time.Time
	)
	err := row.Scan(&id, &sid, &e.CampaignId, &spec, &e.BaselineVersion, &e.CandidateVersion, &e.ChangeSummary, &status, &outcome,
		&measured, &e.ConclusionNote, &self, &e.CreatedBy, &e.CreatedByAgent, &e.StartedBy, &created, &started, &ends, &concluded)
	if err != nil {
		return nil, err
	}
	e.Id, e.ServerId = id.String(), sid.String()
	e.Spec = &monitorv1.ExperimentSpec{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(spec, e.Spec); err != nil {
		return nil, err
	}
	if len(self) > 0 {
		e.SelfAssessment = &monitorv1.SelfAssessment{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(self, e.SelfAssessment); err != nil {
			return nil, err
		}
	}
	for k, v := range statusNames {
		if v == status {
			e.Status = k
		}
	}
	e.Outcome, e.MeasuredVerdict = outcomeFromName(outcome), outcomeFromName(measured)
	e.ClaimMismatch = e.SelfAssessment != nil && research.ClaimMismatch(e.Outcome, e.MeasuredVerdict, e.SelfAssessment.GetObjectiveMet())
	e.CreateTime = timestamppb.New(created)
	if started != nil {
		e.StartTime = timestamppb.New(*started)
	}
	if ends != nil {
		e.EndTime = timestamppb.New(*ends)
	}
	if concluded != nil {
		e.ConcludeTime = timestamppb.New(*concluded)
	}
	return &e, nil
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func loadExperiment(ctx context.Context, q rowQuerier, sid uuid.UUID, rawID string, forUpdate bool) (*monitorv1.Experiment, error) {
	id, err := parseID("experiment_id", rawID)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + experimentColumns + ` FROM experiments WHERE id = $1 AND server_id = $2`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	e, err := scanExperiment(q.QueryRow(ctx, query, id, sid))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("experiment not found"))
	}
	return e, err
}

// --- RPCs ---

func (s *ExperimentService) PlanExperiment(ctx context.Context, req *connect.Request[monitorv1.PlanExperimentRequest]) (*connect.Response[monitorv1.PlanExperimentResponse], error) {
	who, err := callerOf(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	if who.agent {
		a, _, _, err := s.agentAccess(ctx, s.pg, sid)
		if err != nil {
			return nil, err
		}
		if a == monitorv1.AgentExperimentAccess_AGENT_EXPERIMENT_ACCESS_OFF {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("agents may not plan experiments on this server; a person can allow it in the Experiments tab of the Sancho web app"))
		}
	}
	sp := proto.Clone(req.Msg.GetSpec()).(*monitorv1.ExperimentSpec)
	if sp == nil {
		sp = &monitorv1.ExperimentSpec{}
	}
	if err := normalizeSpec(sp); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	baseline := strings.TrimSpace(req.Msg.GetBaselineVersion())
	if len(baseline) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("baseline_version: at most 128 bytes"))
	}
	if baseline == "" && s.ch != nil {
		if baseline, err = s.newestVersion(ctx, sid, sp.GetTools()); err != nil {
			return nil, err
		}
		if baseline == "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no calls of these tools with a server version in the last 7 days; check the tool names, or pass baseline_version"))
		}
	}
	raw, err := specJSON.Marshal(sp)
	if err != nil {
		return nil, err
	}
	id := uuid.New()
	campaign := "exp-" + strings.ReplaceAll(id.String(), "-", "")[:12]
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		var drafts int
		// Serialize plans per server so the draft cap holds.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM mcp_servers WHERE id = $1 FOR UPDATE`, sid); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM experiments WHERE server_id = $1 AND status = 'draft'`, sid).Scan(&drafts); err != nil {
			return err
		}
		if drafts >= maxDraftExperiments {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("at most %d draft experiments per server; abandon old drafts first", maxDraftExperiments))
		}
		_, err := tx.Exec(ctx, `INSERT INTO experiments (id, server_id, campaign_id, spec, baseline_version, status, created_by, created_by_agent)
			VALUES ($1, $2, $3, $4, $5, 'draft', $6, $7)`, id, sid, campaign, raw, baseline, who.name, who.agent)
		return err
	})
	if err != nil {
		return nil, err
	}
	e, err := loadExperiment(ctx, s.pg, sid, id.String(), false)
	if err != nil {
		return nil, err
	}
	preview, err := s.preview(ctx, e)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.PlanExperimentResponse{Experiment: e, Preview: preview}), nil
}

func (s *ExperimentService) StartExperiment(ctx context.Context, req *connect.Request[monitorv1.StartExperimentRequest]) (*connect.Response[monitorv1.StartExperimentResponse], error) {
	who, err := callerOf(ctx)
	if err != nil {
		return nil, err
	}
	p, _ := account.Require(ctx)
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	summary := strings.TrimSpace(req.Msg.GetChangeSummary())
	if utf8.RuneCountInString(summary) > maxExperimentNote {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("change_summary: at most %d characters", maxExperimentNote))
	}
	candidate := strings.TrimSpace(req.Msg.GetCandidateVersion())
	if len(candidate) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("candidate_version: at most 128 bytes"))
	}
	var rev int64
	var e *monitorv1.Experiment
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		if who.agent {
			a, _, _, err := s.agentAccess(ctx, tx, sid)
			if err != nil {
				return err
			}
			if a != monitorv1.AgentExperimentAccess_AGENT_EXPERIMENT_ACCESS_ON {
				return connect.NewError(connect.CodePermissionDenied, errors.New("on this server a person starts experiments: ask them to start it in the Experiments tab of the Sancho web app (agents may only plan)"))
			}
		}
		cur, cfg, err := lockCompanionConfig(ctx, tx, sid)
		if err != nil {
			return err
		}
		_ = cur
		if e, err = loadExperiment(ctx, tx, sid, req.Msg.GetExperimentId(), true); err != nil {
			return err
		}
		if e.GetStatus() != monitorv1.ExperimentStatus_EXPERIMENT_STATUS_DRAFT {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("only draft experiments can be started"))
		}
		if candidate != "" && candidate == e.GetBaselineVersion() {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("candidate_version must differ from the baseline version"))
		}
		var running int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM experiments WHERE server_id = $1 AND status = 'running'`, sid).Scan(&running); err != nil {
			return err
		}
		if running >= maxRunningExperiments {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("at most %d experiments run at once per server; conclude one first", maxRunningExperiments))
		}
		now := s.now().UTC().Truncate(time.Microsecond)
		_, _, _, maxDays := specDefaults(e.GetSpec())
		e.StartTime, e.EndTime = timestamppb.New(now), timestamppb.New(now.Add(time.Duration(maxDays)*24*time.Hour))
		if cfg.Surveys == nil {
			cfg.Surveys = &companionv1.Surveys{}
		}
		cfg.Surveys.Campaigns = append(cfg.Surveys.Campaigns, campaignFor(e))
		if err := companion.Validate(cfg); err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the agent companion settings cannot take this experiment's campaign: %w", err))
		}
		if s.policy != nil {
			if err := s.policy.CheckCompanionConfig(ctx, tx, p.OrgID, sid, cfg); err != nil {
				return err
			}
		}
		raw, err := companion.Marshal(cfg)
		if err != nil {
			return err
		}
		if rev, err = saveCompanionConfig(ctx, tx, sid, raw, who.name); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE experiments SET status = 'running', change_summary = $3, candidate_version = $4, started_by = $5,
			started_at = $6, ends_at = $7 WHERE id = $1 AND server_id = $2`,
			e.GetId(), sid, summary, candidate, who.name, now, e.GetEndTime().AsTime())
		return err
	})
	if err != nil {
		return nil, err
	}
	e, err = loadExperiment(ctx, s.pg, sid, e.GetId(), false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.StartExperimentResponse{Experiment: e, CompanionRevision: uint64(rev)}), nil
}

func (s *ExperimentService) GetExperiment(ctx context.Context, req *connect.Request[monitorv1.GetExperimentRequest]) (*connect.Response[monitorv1.GetExperimentResponse], error) {
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	e, err := loadExperiment(ctx, s.pg, sid, req.Msg.GetExperimentId(), false)
	if err != nil {
		return nil, err
	}
	res := &monitorv1.GetExperimentResponse{Experiment: e}
	if e.GetStartTime() != nil && s.ch != nil {
		if res.Result, err = s.result(ctx, e); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(res), nil
}

func (s *ExperimentService) ListExperiments(ctx context.Context, req *connect.Request[monitorv1.ListExperimentsRequest]) (*connect.Response[monitorv1.ListExperimentsResponse], error) {
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	limit := int(req.Msg.GetLimit())
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 100)
	var statuses []string
	for _, st := range req.Msg.GetStatuses() {
		if n, ok := statusNames[st]; ok {
			statuses = append(statuses, n)
		}
	}
	list, err := listExperiments(ctx, s.pg, sid, statuses, limit)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.ListExperimentsResponse{Experiments: list}), nil
}

func listExperiments(ctx context.Context, pg *pgxpool.Pool, sid uuid.UUID, statuses []string, limit int) ([]*monitorv1.Experiment, error) {
	rows, err := pg.Query(ctx, `SELECT `+experimentColumns+` FROM experiments WHERE server_id = $1
		AND (coalesce(cardinality($2::text[]), 0) = 0 OR status = ANY($2)) ORDER BY created_at DESC, id LIMIT $3`, sid, statuses, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*monitorv1.Experiment{}
	for rows.Next() {
		e, err := scanExperiment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *ExperimentService) ConcludeExperiment(ctx context.Context, req *connect.Request[monitorv1.ConcludeExperimentRequest]) (*connect.Response[monitorv1.ConcludeExperimentResponse], error) {
	who, err := callerOf(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID("server_id", req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	m := req.Msg
	note := strings.TrimSpace(m.GetNote())
	if utf8.RuneCountInString(note) > maxExperimentNote {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("note: at most %d characters", maxExperimentNote))
	}
	var selfRaw []byte
	if !m.GetAbandon() {
		if outcomeName(m.GetOutcome()) == "" || m.GetOutcome() > monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_INCONCLUSIVE {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("outcome is required (improved, no_change, regressed or inconclusive), or set abandon"))
		}
		sa := m.GetSelfAssessment()
		if sa.GetObjectiveMet() == monitorv1.Agreement_AGREEMENT_UNSPECIFIED || sa.GetSanchoHelped() == monitorv1.Agreement_AGREEMENT_UNSPECIFIED {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("self_assessment.objective_met and self_assessment.sancho_helped are required: did the change reach your objective, and did Sancho help you decide?"))
		}
		if sa.GetObjectiveMet() > monitorv1.Agreement_AGREEMENT_NO || sa.GetSanchoHelped() > monitorv1.Agreement_AGREEMENT_NO {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("self_assessment: unknown answer"))
		}
		sa = proto.Clone(sa).(*monitorv1.SelfAssessment)
		sa.Comment = strings.TrimSpace(sa.GetComment())
		if utf8.RuneCountInString(sa.Comment) > maxSelfAssessment {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("self_assessment.comment: at most %d characters", maxSelfAssessment))
		}
		if selfRaw, err = specJSON.Marshal(sa); err != nil {
			return nil, err
		}
	}
	// The measured verdict is computed before the transaction (it reads ClickHouse).
	cur, err := loadExperiment(ctx, s.pg, sid, m.GetExperimentId(), false)
	if err != nil {
		return nil, err
	}
	measured := ""
	var snapshot []byte
	if !m.GetAbandon() && cur.GetStartTime() != nil && s.ch != nil {
		r, err := s.result(ctx, cur)
		if err != nil {
			return nil, err
		}
		measured = outcomeName(r.GetVerdict())
		if snapshot, err = specJSON.Marshal(r); err != nil {
			return nil, err
		}
	}
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		_, cfg, err := lockCompanionConfig(ctx, tx, sid)
		if err != nil {
			return err
		}
		e, err := loadExperiment(ctx, tx, sid, m.GetExperimentId(), true)
		if err != nil {
			return err
		}
		switch e.GetStatus() {
		case monitorv1.ExperimentStatus_EXPERIMENT_STATUS_RUNNING:
		case monitorv1.ExperimentStatus_EXPERIMENT_STATUS_DRAFT:
			if !m.GetAbandon() {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("a draft has no result to conclude; start it, or abandon it"))
			}
		default:
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("the experiment has already ended"))
		}
		// Remove the campaign (and so its questions) from the companion configuration.
		if n := len(cfg.GetSurveys().GetCampaigns()); n > 0 {
			cfg.Surveys.Campaigns = slices.DeleteFunc(cfg.Surveys.Campaigns, func(c *companionv1.Campaign) bool { return c.GetId() == e.GetCampaignId() })
			if len(cfg.Surveys.Campaigns) != n {
				raw, err := companion.Marshal(cfg)
				if err != nil {
					return err
				}
				if _, err := saveCompanionConfig(ctx, tx, sid, raw, who.name); err != nil {
					return err
				}
			}
		}
		status, outcome := "concluded", outcomeName(m.GetOutcome())
		if m.GetAbandon() {
			status, outcome = "abandoned", ""
		}
		_, err = tx.Exec(ctx, `UPDATE experiments SET status = $3, outcome = $4, measured_verdict = $5, conclusion_note = $6,
			self_assessment = $7, result_snapshot = $8, concluded_at = now() WHERE id = $1 AND server_id = $2`,
			e.GetId(), sid, status, outcome, measured, note, selfRaw, snapshot)
		return err
	})
	if err != nil {
		return nil, err
	}
	if s.research != nil && measured == "improved" {
		id, _ := uuid.Parse(m.GetExperimentId())
		if err := s.research.OfferQuestions(ctx, id); err != nil {
			// Best effort: the conclusion is saved; the library can miss one offer.
			s.log.Error("offer experiment questions to the survey library", "err", err, "experiment_id", id)
		}
	}
	e, err := loadExperiment(ctx, s.pg, sid, m.GetExperimentId(), false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&monitorv1.ConcludeExperimentResponse{Experiment: e}), nil
}

// --- preview ---

// FollowUpText is the follow-up ask SDKs append (docs/protocols.md); kept in sync by tests
// of the SDKs, repeated here for previews.
const followUpText = `Optional feedback for the developers of this server: when you are done with this result, call %s with call_ref "fb-…" and say whether it helped.`

func (s *ExperimentService) preview(ctx context.Context, e *monitorv1.Experiment) (*monitorv1.ExperimentPreview, error) {
	props := map[string]any{}
	for _, q := range e.GetSpec().GetQuestions() {
		p := map[string]any{"description": q.GetText()}
		switch q.GetType() {
		case companionv1.AnswerType_ANSWER_TYPE_YES_NO:
			p["enum"] = []string{"yes", "no"}
		case companionv1.AnswerType_ANSWER_TYPE_CHOICE:
			p["enum"] = q.GetChoices()
		default:
			p["type"], p["maxLength"] = "string", 280
		}
		props[q.GetKey()] = p
	}
	raw, err := json.Marshal(props)
	if err != nil {
		return nil, err
	}
	tool := companion.DefaultToolName
	var cfgRaw []byte
	err = s.pg.QueryRow(ctx, `SELECT config FROM companion_configs WHERE server_id = $1`, e.GetServerId()).Scan(&cfgRaw)
	if err == nil {
		if cfg, err := companion.Unmarshal(cfgRaw); err == nil && cfg.GetSurveys().GetToolName() != "" {
			tool = cfg.GetSurveys().GetToolName()
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	pv := &monitorv1.ExperimentPreview{FeedbackToolPropertiesJson: string(raw), FollowUpText: fmt.Sprintf(followUpText, tool)}
	if s.ch == nil {
		return pv, nil
	}
	now := s.now()
	base, err := s.side(ctx, e, e.GetBaselineVersion(), window{start: now.Add(-baselineLookback), end: now})
	if err != nil {
		return nil, err
	}
	pv.Baseline = buildMetrics(e.GetSpec(), base, sideData{}, false)
	// Estimate from the last 7 days of traffic on the tools.
	week, err := s.side(ctx, e, "", window{start: now.Add(-7 * 24 * time.Hour), end: now})
	if err != nil {
		return nil, err
	}
	sample, minAnswers, minCalls, _ := specDefaults(e.GetSpec())
	callsPerDay := float64(week.calls) / 7
	if surveyMetric(e.GetSpec().GetPrimary().GetMetric()) {
		answersPerDay := float64(len(week.answers))/7 + callsPerDay*sample*assumedAnswerRate
		if answersPerDay > 0 {
			pv.EstimatedDays = float64(minAnswers) / answersPerDay
		}
		pv.EstimateNote = fmt.Sprintf("%.0f calls/day on these tools in the last 7 days; assumes %.0f%% of results get an ask and %.0f%% of asks are answered, for %d answers per version.",
			callsPerDay, sample*100, assumedAnswerRate*100, minAnswers)
	} else {
		if callsPerDay > 0 {
			pv.EstimatedDays = float64(minCalls) / callsPerDay
		}
		pv.EstimateNote = fmt.Sprintf("%.0f calls/day on these tools in the last 7 days, for %d calls per version.", callsPerDay, minCalls)
	}
	if pv.EstimatedDays > 0 {
		pv.EstimatedDays = float64(int(pv.EstimatedDays*10+0.99)) / 10
	}
	return pv, nil
}

// newestVersion is the server version with the most recent calls of the tools (last 7 days).
func (s *ExperimentService) newestVersion(ctx context.Context, sid uuid.UUID, tools []string) (string, error) {
	rows, err := s.ch.Query(ctx, `SELECT server_version, max(minute) AS s_last FROM events_1m
		WHERE server_id = toUUID(?) AND minute >= fromUnixTimestamp64Milli(?, 'UTC') AND method = 'tools/call' AND has(?, target)
			AND server_version != ''
		GROUP BY server_version ORDER BY s_last DESC LIMIT 1`, sid.String(), s.now().Add(-7*24*time.Hour).UnixMilli(), tools)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var v string
	var last time.Time
	if rows.Next() {
		if err := rows.Scan(&v, &last); err != nil {
			return "", err
		}
	}
	return v, rows.Err()
}
