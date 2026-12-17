package research

import (
	"testing"
	"time"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/companion"
)

func TestStartersAreValidQuestions(t *testing.T) {
	keys := map[string]bool{}
	for _, s := range Starters() {
		q := s.GetQuestion()
		if err := companion.CheckQuestionText(q.GetText()); err != nil {
			t.Errorf("%s: %v", q.GetText(), err)
		}
		if keys[q.GetKey()] || s.GetCategory() == "" || s.GetRationale() == "" {
			t.Errorf("%s: duplicate key or missing category/rationale", q.GetKey())
		}
		keys[q.GetKey()] = true
	}
}

func TestSummarize(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	t1, t2 := t0.Add(48*time.Hour), t0.Add(96*time.Hour)
	recs := []Record{
		{Organization: "o1", Server: "s1", Status: "concluded", MeasuredVerdict: "improved", ObjectiveMet: "yes", SanchoHelped: "yes", CreatedByAgent: true, StartedAt: &t0, ConcludedAt: &t1, PrimaryMetric: "useful_share"},
		{Organization: "o1", Server: "s1", Status: "concluded", MeasuredVerdict: "no_change", ObjectiveMet: "yes", SanchoHelped: "partly", ClaimMismatch: true, CreatedByAgent: true, StartedAt: &t0, ConcludedAt: &t2, PrimaryMetric: "answer_share"},
		{Organization: "o2", Server: "s2", Status: "running", PrimaryMetric: "error_rate"},
	}
	s := Summarize(recs)
	if s.Experiments != 3 || s.Organizations != 2 || s.ImprovedShare != 0.5 || s.MismatchShare != 0.5 || s.MedianDaysToConclude != 3 ||
		s.SanchoHelped["yes"] != 1 || s.ByVerdict["no_change"] != 1 || s.AgentPlannedShare < 0.66 {
		t.Errorf("summary: %+v", s)
	}
}

func TestClaimMismatchIgnoresUnmeasured(t *testing.T) {
	if ClaimMismatch(monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_IMPROVED, monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED, monitorv1.Agreement_AGREEMENT_YES) {
		t.Error("unmeasured verdict mismatched")
	}
}
