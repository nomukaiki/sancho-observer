// Package research implements research sharing and the survey library of improvement
// experiments (ADR 0023 section 9).
//
// Organizations share their experiments with the deployment's operator, anonymized, for
// research on how agents improve MCP servers, unless an owner opts out; the default is the
// distribution's choice (monitor.Options.ResearchSharingDefault; off in the stock engine).
// Questions of shared experiments whose measured verdict is "improved" are offered to the
// survey library and published once an operator approves them. Built-in starter questions
// are always in the library.
//
// The operator functions (Dataset, Entries, Review) read across organizations: distributions
// call them from their own back office, never from a tenant-facing API.
package research

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/companion"
)

// Store reads and writes research settings and the survey library in Postgres.
type Store struct {
	pg *pgxpool.Pool
	// DefaultSharing applies to organizations that have not chosen.
	DefaultSharing bool
}

func NewStore(pg *pgxpool.Pool, defaultSharing bool) *Store {
	return &Store{pg: pg, DefaultSharing: defaultSharing}
}

// Querier is a pool or a transaction.
type Querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// Settings is an organization's research sharing choice.
type Settings struct {
	Sharing   bool
	IsDefault bool
	UpdatedBy string
	UpdatedAt time.Time
}

// Sharing returns an organization's choice, or the default.
func (s *Store) Sharing(ctx context.Context, q Querier, orgID uuid.UUID) (Settings, error) {
	var st Settings
	err := q.QueryRow(ctx, `SELECT sharing, updated_by, updated_at FROM org_research_settings WHERE org_id = $1`, orgID).
		Scan(&st.Sharing, &st.UpdatedBy, &st.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{Sharing: s.DefaultSharing, IsDefault: true}, nil
	}
	return st, err
}

// SetSharing stores an organization's choice.
func (s *Store) SetSharing(ctx context.Context, orgID uuid.UUID, sharing bool, by string) error {
	_, err := s.pg.Exec(ctx, `INSERT INTO org_research_settings (org_id, sharing, updated_by, updated_at) VALUES ($1, $2, $3, now())
		ON CONFLICT (org_id) DO UPDATE SET sharing = EXCLUDED.sharing, updated_by = EXCLUDED.updated_by, updated_at = now()`, orgID, sharing, by)
	return err
}

// ClaimMismatch reports whether a conclusion (the claimed outcome and whether the objective
// was met) contradicts the measured verdict. Unmeasured or inconclusive verdicts never do.
func ClaimMismatch(claimed, measured monitorv1.ExperimentOutcome, objective monitorv1.Agreement) bool {
	if measured == monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED ||
		measured == monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_INCONCLUSIVE {
		return false
	}
	improved := measured == monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_IMPROVED
	if claimed != monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED &&
		claimed != monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_INCONCLUSIVE && claimed != measured {
		return true
	}
	switch objective {
	case monitorv1.Agreement_AGREEMENT_YES:
		return !improved
	case monitorv1.Agreement_AGREEMENT_NO:
		return improved
	}
	return false
}

var unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// OfferQuestions adds the questions of a concluded experiment whose measured verdict was
// "improved" to the library as pending entries, if its organization shares. It is idempotent.
func (s *Store) OfferQuestions(ctx context.Context, experimentID uuid.UUID) error {
	var orgID uuid.UUID
	var specRaw, snapRaw []byte
	var measured string
	err := s.pg.QueryRow(ctx, `SELECT m.org_id, e.spec, coalesce(e.result_snapshot, '{}'::jsonb), e.measured_verdict
		FROM experiments e JOIN mcp_servers m ON m.id = e.server_id WHERE e.id = $1 AND e.status = 'concluded'`, experimentID).
		Scan(&orgID, &specRaw, &snapRaw, &measured)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && measured != "improved") {
		return nil
	}
	if err != nil {
		return err
	}
	st, err := s.Sharing(ctx, s.pg, orgID)
	if err != nil || !st.Sharing {
		return err
	}
	spec, snap := &monitorv1.ExperimentSpec{}, &monitorv1.ExperimentResult{}
	if err := unmarshal.Unmarshal(specRaw, spec); err != nil {
		return err
	}
	if err := unmarshal.Unmarshal(snapRaw, snap); err != nil {
		return err
	}
	evidence := map[string]any{}
	for _, m := range snap.GetMetrics() {
		if m.GetRole() == "primary" {
			evidence = map[string]any{"metric": metricKind(m.GetMetric().GetMetric()), "difference": m.GetDifference(),
				"n": m.GetBaselineN() + m.GetCandidateN(), "uses_question": m.GetMetric().GetQuestionKey()}
		}
	}
	ev, _ := json.Marshal(evidence)
	for _, q := range spec.GetQuestions() {
		if _, err := s.pg.Exec(ctx, `INSERT INTO survey_library (id, source_experiment_id, question_key, question_text, answer_type, choices, evidence)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (source_experiment_id, question_key) DO NOTHING`,
			uuid.New(), experimentID, q.GetKey(), q.GetText(), typeName(q.GetType()), nonNil(q.GetChoices()), ev); err != nil {
			return err
		}
	}
	return nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func metricKind(m monitorv1.ExperimentMetric) string {
	return strings.ToLower(strings.TrimPrefix(m.String(), "EXPERIMENT_METRIC_"))
}

var typeNames = map[companionv1.AnswerType]string{
	companionv1.AnswerType_ANSWER_TYPE_YES_NO: "yes_no",
	companionv1.AnswerType_ANSWER_TYPE_CHOICE: "choice",
	companionv1.AnswerType_ANSWER_TYPE_TEXT:   "text",
}

func typeName(t companionv1.AnswerType) string { return typeNames[t] }

func typeFromName(s string) companionv1.AnswerType {
	for k, v := range typeNames {
		if v == s {
			return k
		}
	}
	return companionv1.AnswerType_ANSWER_TYPE_UNSPECIFIED
}

// Entry is a library row, for operators.
type Entry struct {
	ID                 uuid.UUID
	SourceExperimentID *uuid.UUID
	Key, Text, Type    string
	Choices            []string
	Category           string
	Evidence           map[string]any
	Status             string
	ReviewedBy         string
	ReviewedAt         *time.Time
	CreatedAt          time.Time
}

// Entries lists library rows by status ("" = all), newest first. Operators only.
func (s *Store) Entries(ctx context.Context, status string, limit int) ([]Entry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pg.Query(ctx, `SELECT id, source_experiment_id, question_key, question_text, answer_type, choices, category, evidence,
			status, reviewed_by, reviewed_at, created_at
		FROM survey_library WHERE ($1 = '' OR status = $1) ORDER BY created_at DESC, id LIMIT $2`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var ev []byte
		if err := rows.Scan(&e.ID, &e.SourceExperimentID, &e.Key, &e.Text, &e.Type, &e.Choices, &e.Category, &ev, &e.Status,
			&e.ReviewedBy, &e.ReviewedAt, &e.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(ev, &e.Evidence)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ErrNotFound is returned by Review for an unknown entry.
var ErrNotFound = errors.New("library entry not found")

// Review approves or rejects a library entry. An approved text may be reworded (for example to
// remove anything specific to the source server); it must still pass the question checks.
// Operators only.
func (s *Store) Review(ctx context.Context, id uuid.UUID, approve bool, text, category, reviewer string) error {
	status := "rejected"
	if approve {
		status = "approved"
	}
	text, category = strings.TrimSpace(text), strings.TrimSpace(category)
	if approve && text != "" {
		if utf8.RuneCountInString(text) > companion.MaxQuestionText {
			return fmt.Errorf("text: at most %d characters", companion.MaxQuestionText)
		}
		if err := companion.CheckQuestionText(text); err != nil {
			return fmt.Errorf("text: %w", err)
		}
	}
	if utf8.RuneCountInString(category) > 40 {
		return errors.New("category: at most 40 characters")
	}
	tag, err := s.pg.Exec(ctx, `UPDATE survey_library SET status = $2, question_text = CASE WHEN $3 = '' THEN question_text ELSE $3 END,
		category = CASE WHEN $4 = '' THEN category ELSE $4 END, reviewed_by = $5, reviewed_at = now() WHERE id = $1`,
		id, status, text, category, reviewer)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Library returns the starter questions and the approved questions (grouped by text, most
// improving experiments first) that match query.
func (s *Store) Library(ctx context.Context, query string, limit int) ([]*monitorv1.LibraryQuestion, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	rows, err := s.pg.Query(ctx, `SELECT min(id::text), min(question_key), question_text, answer_type, choices, max(category),
			count(DISTINCT source_experiment_id), max(coalesce((evidence->>'difference')::float8, 0))
		FROM survey_library WHERE status = 'approved'
		GROUP BY question_text, answer_type, choices ORDER BY count(DISTINCT source_experiment_id) DESC, question_text LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*monitorv1.LibraryQuestion
	for rows.Next() {
		var id, key, text, typ, category string
		var choices []string
		var n int64
		var best float64
		if err := rows.Scan(&id, &key, &text, &typ, &choices, &category, &n, &best); err != nil {
			return nil, err
		}
		out = append(out, &monitorv1.LibraryQuestion{
			Id: id, Question: &companionv1.SurveyQuestion{Key: key, Text: text, Type: typeFromName(typ), Choices: choices},
			Category: category, Source: "experiment", ImprovedExperiments: uint32(n), BestDifference: best,
			Rationale: fmt.Sprintf("Asked in %d experiment(s) that improved an MCP server.", n),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out = append(out, Starters()...)
	if q := strings.ToLower(strings.TrimSpace(query)); q != "" {
		out = slices.DeleteFunc(out, func(l *monitorv1.LibraryQuestion) bool {
			return !strings.Contains(strings.ToLower(l.GetQuestion().GetText()+" "+l.GetCategory()+" "+l.GetRationale()), q)
		})
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Starters are built-in questions for agents that do not know where to start. Each targets a
// common way MCP tools fail agents; every one passes companion.CheckQuestionText.
func Starters() []*monitorv1.LibraryQuestion {
	yes := companionv1.AnswerType_ANSWER_TYPE_YES_NO
	q := func(id, key, text, category, why string, typ companionv1.AnswerType, choices ...string) *monitorv1.LibraryQuestion {
		return &monitorv1.LibraryQuestion{Id: "starter-" + id, Source: "starter", Category: category, Rationale: why,
			Question: &companionv1.SurveyQuestion{Key: key, Text: text, Type: typ, Choices: choices}}
	}
	return []*monitorv1.LibraryQuestion{
		q("next-step", "enough_for_next_step", "Did the result contain everything you needed for your next step?", "results",
			"Finds results that force extra calls; measure with answer_share and retry_rate.", yes),
		q("reformat", "had_to_reformat", "Did you have to filter or reformat the result before using it?", "results",
			"Finds results in the wrong shape or with too many fields.", yes),
		q("missing-field", "missing_field", "Which field would you add to the result?", "results",
			"Collects concrete additions; read the answers before planning a change.", companionv1.AnswerType_ANSWER_TYPE_TEXT),
		q("when-to-use", "clear_when_to_use", "Was it clear from the description when to use this tool rather than another?", "tool choice",
			"Tests description changes aimed at wrong_tool answers.", yes),
		q("prerequisite", "needed_prior_call", "Did you call another tool first only to get an input for this one?", "tool choice",
			"Finds inputs agents cannot fill in directly; pairs with get_tool_transitions.", yes),
		q("arguments", "unclear_argument", "Were any argument names or formats unclear?", "arguments",
			"Tests schema and argument description changes aimed at invalid_params_rate.", yes),
		q("hardest-argument", "hardest_argument", "Which argument was hardest to fill in correctly?", "arguments",
			"Points at the argument to describe better.", companionv1.AnswerType_ANSWER_TYPE_TEXT),
		q("error-value", "error_named_value", "Did the error message say which value to change?", "errors",
			"Tests error message changes; measure with retry_rate.", yes),
		q("calls-after", "calls_after_result", "How many more calls did you need after this result to finish?", "task",
			"Measures how close a result gets agents to done.", companionv1.AnswerType_ANSWER_TYPE_CHOICE, "none", "one", "two or three", "more"),
		q("fast-enough", "fast_enough", "Was the response fast enough for your task?", "latency",
			"Checks whether latency matters to agents before optimizing it.", yes),
		q("double-check", "double_checked", "Did you double-check this result with another source?", "trust",
			"Finds results agents do not trust.", yes),
	}
}

// Record is one shared experiment in the research dataset: no names, tool names, versions,
// hypotheses or question texts; ids are keyed hashes that only link records to each other.
type Record struct {
	Experiment, Organization, Server string
	CreatedAt                        time.Time
	StartedAt, ConcludedAt           *time.Time
	Status, Outcome, MeasuredVerdict string
	ClaimMismatch                    bool
	CreatedByAgent                   bool
	// The reverse ask.
	ObjectiveMet, SanchoHelped, SanchoComment string
	Tools, Questions                          int
	QuestionTypes                             []string
	PrimaryMetric                             string
	Guardrails                                []string
	SampleRate                                float64
	MaxDays                                   int
	// From the result snapshot taken when concluded.
	Ready                                      bool
	Verdict                                    string
	PrimaryBaseline, PrimaryCandidate          float64
	PrimaryBaselineN, PrimaryCandidateN        uint64
	PrimaryDifference, PrimaryLow, PrimaryHigh float64
	GuardrailsWorse                            []string
	CampaignAnswers                            uint64
	Warnings                                   int
}

// Dataset returns the experiments of sharing organizations created since `since`, oldest
// first, anonymized with key (keep it secret and stable to link records across exports).
// Operators only.
func (s *Store) Dataset(ctx context.Context, key []byte, since time.Time) ([]Record, error) {
	if len(key) < 16 {
		return nil, errors.New("research dataset: the hashing key must have at least 16 bytes")
	}
	rows, err := s.pg.Query(ctx, `SELECT e.id, m.org_id, e.server_id, e.spec, coalesce(e.result_snapshot, '{}'::jsonb), coalesce(e.self_assessment, '{}'::jsonb),
			e.status, e.outcome, e.measured_verdict, e.created_by_agent, e.created_at, e.started_at, e.concluded_at
		FROM experiments e JOIN mcp_servers m ON m.id = e.server_id
		LEFT JOIN org_research_settings r ON r.org_id = m.org_id
		WHERE coalesce(r.sharing, $1) AND e.created_at >= $2
		ORDER BY e.created_at, e.id`, s.DefaultSharing, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hash := func(kind string, id uuid.UUID) string {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(kind + ":" + id.String()))
		return hex.EncodeToString(m.Sum(nil))[:24]
	}
	var out []Record
	for rows.Next() {
		var id, org, srv uuid.UUID
		var specRaw, snapRaw, selfRaw []byte
		var r Record
		if err := rows.Scan(&id, &org, &srv, &specRaw, &snapRaw, &selfRaw, &r.Status, &r.Outcome, &r.MeasuredVerdict, &r.CreatedByAgent,
			&r.CreatedAt, &r.StartedAt, &r.ConcludedAt); err != nil {
			return nil, err
		}
		spec, snap, self := &monitorv1.ExperimentSpec{}, &monitorv1.ExperimentResult{}, &monitorv1.SelfAssessment{}
		if err := unmarshal.Unmarshal(specRaw, spec); err != nil {
			return nil, err
		}
		if err := unmarshal.Unmarshal(snapRaw, snap); err != nil {
			return nil, err
		}
		if err := unmarshal.Unmarshal(selfRaw, self); err != nil {
			return nil, err
		}
		r.Experiment, r.Organization, r.Server = hash("experiment", id), hash("org", org), hash("server", srv)
		r.Tools, r.Questions = len(spec.GetTools()), len(spec.GetQuestions())
		for _, q := range spec.GetQuestions() {
			r.QuestionTypes = append(r.QuestionTypes, typeName(q.GetType()))
		}
		r.PrimaryMetric = metricKind(spec.GetPrimary().GetMetric())
		for _, g := range spec.GetGuardrails() {
			r.Guardrails = append(r.Guardrails, metricKind(g.GetMetric()))
		}
		r.SampleRate, r.MaxDays = spec.GetSampleRate(), int(spec.GetMaxDays())
		if self.GetObjectiveMet() != monitorv1.Agreement_AGREEMENT_UNSPECIFIED {
			r.ObjectiveMet = strings.ToLower(strings.TrimPrefix(self.GetObjectiveMet().String(), "AGREEMENT_"))
			r.SanchoHelped = strings.ToLower(strings.TrimPrefix(self.GetSanchoHelped().String(), "AGREEMENT_"))
			r.SanchoComment = self.GetComment()
		}
		claimed := monitorv1.ExperimentOutcome(monitorv1.ExperimentOutcome_value["EXPERIMENT_OUTCOME_"+strings.ToUpper(r.Outcome)])
		measured := monitorv1.ExperimentOutcome(monitorv1.ExperimentOutcome_value["EXPERIMENT_OUTCOME_"+strings.ToUpper(r.MeasuredVerdict)])
		r.ClaimMismatch = r.ObjectiveMet != "" && ClaimMismatch(claimed, measured, self.GetObjectiveMet())
		r.Ready, r.CampaignAnswers, r.Warnings = snap.GetReady(), snap.GetCampaignAnswers(), len(snap.GetWarnings())
		if v := snap.GetVerdict(); v != monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED {
			r.Verdict = strings.ToLower(strings.TrimPrefix(v.String(), "EXPERIMENT_OUTCOME_"))
		}
		for _, m := range snap.GetMetrics() {
			switch {
			case m.GetRole() == "primary":
				r.PrimaryBaseline, r.PrimaryCandidate = m.GetBaseline(), m.GetCandidate()
				r.PrimaryBaselineN, r.PrimaryCandidateN = m.GetBaselineN(), m.GetCandidateN()
				r.PrimaryDifference, r.PrimaryLow, r.PrimaryHigh = m.GetDifference(), m.GetDifferenceLow(), m.GetDifferenceHigh()
			case m.GetRole() == "guardrail" && m.GetCall() == monitorv1.MetricCall_METRIC_CALL_WORSE:
				r.GuardrailsWorse = append(r.GuardrailsWorse, metricKind(m.GetMetric().GetMetric()))
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Summary aggregates a dataset into Sancho's own success metrics.
type Summary struct {
	Experiments, Organizations, Servers int
	ByStatus                            map[string]int
	// Concluded experiments by measured verdict.
	ByVerdict map[string]int
	// Share of concluded experiments measured as improved.
	ImprovedShare float64
	// Share of self-assessed conclusions that contradict the data.
	MismatchShare float64
	// Reverse ask: did Sancho help (yes/partly/no counts).
	SanchoHelped map[string]int
	// Share of experiments planned by agents.
	AgentPlannedShare float64
	// Median days from start to conclusion.
	MedianDaysToConclude float64
	// Primary metrics chosen, by kind.
	PrimaryMetrics map[string]int
}

// Summarize computes Summary from records.
func Summarize(records []Record) Summary {
	s := Summary{ByStatus: map[string]int{}, ByVerdict: map[string]int{}, SanchoHelped: map[string]int{}, PrimaryMetrics: map[string]int{}}
	orgs, servers := map[string]bool{}, map[string]bool{}
	var concluded, improved, assessed, mismatched, agents int
	var days []float64
	for _, r := range records {
		s.Experiments++
		orgs[r.Organization], servers[r.Server] = true, true
		s.ByStatus[r.Status]++
		s.PrimaryMetrics[r.PrimaryMetric]++
		if r.CreatedByAgent {
			agents++
		}
		if r.Status != "concluded" {
			continue
		}
		concluded++
		v := r.MeasuredVerdict
		if v == "" {
			v = "unmeasured"
		}
		s.ByVerdict[v]++
		if r.MeasuredVerdict == "improved" {
			improved++
		}
		if r.ObjectiveMet != "" {
			assessed++
			s.SanchoHelped[r.SanchoHelped]++
			if r.ClaimMismatch {
				mismatched++
			}
		}
		if r.StartedAt != nil && r.ConcludedAt != nil {
			days = append(days, r.ConcludedAt.Sub(*r.StartedAt).Hours()/24)
		}
	}
	s.Organizations, s.Servers = len(orgs), len(servers)
	if concluded > 0 {
		s.ImprovedShare = float64(improved) / float64(concluded)
	}
	if assessed > 0 {
		s.MismatchShare = float64(mismatched) / float64(assessed)
	}
	if s.Experiments > 0 {
		s.AgentPlannedShare = float64(agents) / float64(s.Experiments)
	}
	if len(days) > 0 {
		sort.Float64s(days)
		s.MedianDaysToConclude = days[len(days)/2]
		if len(days)%2 == 0 {
			s.MedianDaysToConclude = (days[len(days)/2-1] + days[len(days)/2]) / 2
		}
	}
	return s
}
