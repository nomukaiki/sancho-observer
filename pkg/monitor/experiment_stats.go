package monitor

import (
	"math"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

// Statistics of improvement experiments (ADR 0023). Shares are compared with Newcombe's
// hybrid score interval for the difference of two proportions (method 10), built from Wilson
// intervals, which behaves at small samples and at 0 % / 100 %. p95 latency has no interval:
// it is called worse or better when it moved by more than latencyRelative and latencyAbsMs.

const (
	z95             = 1.959963984540054
	latencyRelative = 0.20
	latencyAbsMs    = 50.0
)

// wilson returns the 95 % Wilson score interval of x successes out of n.
func wilson(x, n uint64) (lo, hi float64) {
	if n == 0 {
		return 0, 1
	}
	p := float64(x) / float64(n)
	nf := float64(n)
	den := 1 + z95*z95/nf
	centre := (p + z95*z95/(2*nf)) / den
	half := z95 * math.Sqrt(p*(1-p)/nf+z95*z95/(4*nf*nf)) / den
	return math.Max(0, centre-half), math.Min(1, centre+half)
}

// newcombe returns candidate share minus baseline share with its 95 % interval.
func newcombe(xb, nb, xc, nc uint64) (diff, lo, hi float64) {
	pb, pc := float64(xb)/float64(nb), float64(xc)/float64(nc)
	lb, ub := wilson(xb, nb)
	lc, uc := wilson(xc, nc)
	diff = pc - pb
	lo = diff - math.Sqrt((pc-lc)*(pc-lc)+(ub-pb)*(ub-pb))
	hi = diff + math.Sqrt((uc-pc)*(uc-pc)+(pb-lb)*(pb-lb))
	return diff, lo, hi
}

// shareSample is x of n for one version.
type shareSample struct{ x, n uint64 }

// judgeShare fills r for a share metric. minN is the minimum sample on each side.
func judgeShare(r *monitorv1.MetricResult, b, c shareSample, minN uint64) {
	r.Unit = "share"
	r.BaselineN, r.CandidateN = b.n, c.n
	if b.n > 0 {
		r.Baseline = float64(b.x) / float64(b.n)
	}
	if c.n > 0 {
		r.Candidate = float64(c.x) / float64(c.n)
	}
	if b.n < minN || c.n < minN || b.n == 0 || c.n == 0 {
		r.Call = monitorv1.MetricCall_METRIC_CALL_NOT_ENOUGH_DATA
		return
	}
	r.Difference, r.DifferenceLow, r.DifferenceHigh = newcombe(b.x, b.n, c.x, c.n)
	switch {
	case r.DifferenceLow > 0:
		r.Call = better(r.HigherIsBetter)
	case r.DifferenceHigh < 0:
		r.Call = better(!r.HigherIsBetter)
	default:
		r.Call = monitorv1.MetricCall_METRIC_CALL_NO_DIFFERENCE
	}
}

// judgeLatency fills r for p95 latency in milliseconds, computed from nb and nc calls.
func judgeLatency(r *monitorv1.MetricResult, b, c float64, nb, nc, minN uint64) {
	r.Unit = "ms"
	r.Baseline, r.Candidate, r.BaselineN, r.CandidateN = b, c, nb, nc
	if nb < minN || nc < minN || nb == 0 || nc == 0 {
		r.Call = monitorv1.MetricCall_METRIC_CALL_NOT_ENOUGH_DATA
		return
	}
	r.Difference = c - b
	switch {
	case c > b*(1+latencyRelative) && c-b > latencyAbsMs:
		r.Call = monitorv1.MetricCall_METRIC_CALL_WORSE
	case c < b*(1-latencyRelative) && b-c > latencyAbsMs:
		r.Call = monitorv1.MetricCall_METRIC_CALL_BETTER
	default:
		r.Call = monitorv1.MetricCall_METRIC_CALL_NO_DIFFERENCE
	}
}

// better returns BETTER when an increase is good (up is true), else WORSE.
func better(up bool) monitorv1.MetricCall {
	if up {
		return monitorv1.MetricCall_METRIC_CALL_BETTER
	}
	return monitorv1.MetricCall_METRIC_CALL_WORSE
}

// verdict decides an experiment from its metric results: ready when the primary metric has
// enough data or the campaign ended; regressed when the primary or a guardrail got worse;
// improved when the primary got better; inconclusive when it ended without enough data.
func verdict(metrics []*monitorv1.MetricResult, ended bool) (ready bool, v monitorv1.ExperimentOutcome) {
	var primary *monitorv1.MetricResult
	guardWorse := false
	for _, m := range metrics {
		switch m.GetRole() {
		case "primary":
			primary = m
		case "guardrail":
			guardWorse = guardWorse || m.GetCall() == monitorv1.MetricCall_METRIC_CALL_WORSE
		}
	}
	if primary == nil {
		return false, monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED
	}
	enough := primary.GetCall() != monitorv1.MetricCall_METRIC_CALL_NOT_ENOUGH_DATA
	if !enough && !ended {
		return false, monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_UNSPECIFIED
	}
	switch {
	case guardWorse || primary.GetCall() == monitorv1.MetricCall_METRIC_CALL_WORSE:
		return true, monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_REGRESSED
	case !enough:
		return true, monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_INCONCLUSIVE
	case primary.GetCall() == monitorv1.MetricCall_METRIC_CALL_BETTER:
		return true, monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_IMPROVED
	default:
		return true, monitorv1.ExperimentOutcome_EXPERIMENT_OUTCOME_NO_CHANGE
	}
}
