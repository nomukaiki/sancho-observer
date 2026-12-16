package monitor

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

// sideData is what one version of the server did on an experiment's tools.
type sideData struct {
	calls, errs, invalid, failedSess, retries uint64
	p95ms                                     float64
	clients                                   map[string]uint64
	answers                                   []agentAnswer
}

// side reads the calls and survey answers of version ("" = all versions) on the
// experiment's tools in w.
func (s *ExperimentService) side(ctx context.Context, e *monitorv1.Experiment, version string, w window) (sideData, error) {
	d := sideData{clients: map[string]uint64{}}
	tools := e.GetSpec().GetTools()
	q := &where{}
	q.add("server_id = toUUID(?)", e.GetServerId())
	q.add("timestamp >= fromUnixTimestamp64Milli(?, 'UTC')", w.start.UnixMilli())
	q.add("timestamp <= fromUnixTimestamp64Milli(?, 'UTC')", w.end.UnixMilli())
	if version != "" {
		q.add("server_version = ?", version)
	}
	follow := defaultFollowUp.Microseconds()
	err := parallelErr(
		func() error {
			row := s.ch.QueryRow(ctx, `SELECT count() AS s_calls, countIf(failed) AS s_errs,
					countIf(status = 'protocol_error' AND error_code = -32602) AS s_invalid,
					countIf(failed AND grp != '') AS s_failed_sess,
					countIf(failed AND grp != '' AND next_target = target AND next_gap_us <= ?) AS s_retries
				FROM (`+toolCallsWithNextInSession(q)+`) WHERE has(?, target)`,
				append(append([]any{follow}, q.args...), tools)...)
			return row.Scan(&d.calls, &d.errs, &d.invalid, &d.failedSess, &d.retries)
		},
		func() error {
			rows, err := s.ch.Query(ctx, `SELECT client_name, count() AS s_n, toFloat64(quantileTDigest(0.95)(duration_us)) AS s_p95
				FROM events FINAL WHERE `+q.String()+` AND method = 'tools/call' AND has(?, target)
				GROUP BY client_name WITH TOTALS ORDER BY s_n DESC LIMIT 50`, append(append([]any{}, q.args...), tools)...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var c string
				var n uint64
				var p95 float64
				if err := rows.Scan(&c, &n, &p95); err != nil {
					return err
				}
				d.clients[c] += n
			}
			if err := rows.Err(); err != nil {
				return err
			}
			var c string
			var n uint64
			var p95 float64
			if err := rows.Totals(&c, &n, &p95); err != nil {
				return err
			}
			d.p95ms = finite(p95) / 1000
			return nil
		},
		func() (err error) {
			d.answers, err = readAgentAnswers(ctx, &SignalsService{ch: s.ch}, answerFilter{serverID: e.GetServerId(), w: w, version: version, tools: tools})
			return err
		},
	)
	return d, err
}

// share computes a survey metric's sample from answers.
func (d sideData) share(m *monitorv1.MetricRef) shareSample {
	var out shareSample
	for _, a := range d.answers {
		switch m.GetMetric() {
		case monitorv1.ExperimentMetric_EXPERIMENT_METRIC_USEFUL_SHARE, monitorv1.ExperimentMetric_EXPERIMENT_METRIC_WRONG_TOOL_SHARE:
			if a.outcome == "" {
				continue
			}
			out.n++
			want := "useful"
			if m.GetMetric() == monitorv1.ExperimentMetric_EXPERIMENT_METRIC_WRONG_TOOL_SHARE {
				want = "wrong_tool"
			}
			if a.outcome == want {
				out.x++
			}
		default:
			key, want := "", ""
			switch m.GetMetric() {
			case monitorv1.ExperimentMetric_EXPERIMENT_METRIC_DATA_FIT_RIGHT_SHARE:
				key, want = "data_fit", "right"
			case monitorv1.ExperimentMetric_EXPERIMENT_METRIC_TASK_COMPLETE_SHARE:
				key, want = "task_complete", "yes"
			case monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ANSWER_SHARE:
				key, want = m.GetQuestionKey(), m.GetChoice()
			}
			if c, _, ok := a.answer(key); ok && c != "" {
				out.n++
				if c == want {
					out.x++
				}
			}
		}
	}
	return out
}

// rate computes a call metric's sample.
func (d sideData) rate(m monitorv1.ExperimentMetric) shareSample {
	switch m {
	case monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ERROR_RATE:
		return shareSample{d.errs, d.calls}
	case monitorv1.ExperimentMetric_EXPERIMENT_METRIC_INVALID_PARAMS_RATE:
		return shareSample{d.invalid, d.calls}
	case monitorv1.ExperimentMetric_EXPERIMENT_METRIC_RETRY_RATE:
		return shareSample{d.retries, d.failedSess}
	}
	return shareSample{}
}

func higherIsBetter(m monitorv1.ExperimentMetric) bool {
	switch m {
	case monitorv1.ExperimentMetric_EXPERIMENT_METRIC_USEFUL_SHARE, monitorv1.ExperimentMetric_EXPERIMENT_METRIC_DATA_FIT_RIGHT_SHARE,
		monitorv1.ExperimentMetric_EXPERIMENT_METRIC_TASK_COMPLETE_SHARE, monitorv1.ExperimentMetric_EXPERIMENT_METRIC_ANSWER_SHARE:
		return true
	}
	return false
}

// buildMetrics compares b and c for every metric of the spec. Without a candidate only the
// baseline values are filled (preview).
func buildMetrics(sp *monitorv1.ExperimentSpec, b, c sideData, withCandidate bool) []*monitorv1.MetricResult {
	_, minAnswers, minCalls, _ := specDefaults(sp)
	type ref struct {
		m    *monitorv1.MetricRef
		role string
	}
	refs := []ref{{sp.GetPrimary(), "primary"}}
	for _, m := range sp.GetSecondary() {
		refs = append(refs, ref{m, "secondary"})
	}
	for _, m := range sp.GetGuardrails() {
		refs = append(refs, ref{m, "guardrail"})
	}
	out := make([]*monitorv1.MetricResult, 0, len(refs))
	for _, r := range refs {
		res := &monitorv1.MetricResult{Metric: r.m, Role: r.role, HigherIsBetter: higherIsBetter(r.m.GetMetric())}
		switch mt := r.m.GetMetric(); {
		case mt == monitorv1.ExperimentMetric_EXPERIMENT_METRIC_P95_LATENCY:
			judgeLatency(res, b.p95ms, c.p95ms, b.calls, c.calls, minCalls)
		case surveyMetric(mt):
			judgeShare(res, b.share(r.m), c.share(r.m), minAnswers)
		default:
			judgeShare(res, b.rate(mt), c.rate(mt), minCalls)
		}
		if !withCandidate {
			res.Candidate, res.CandidateN, res.Difference, res.DifferenceLow, res.DifferenceHigh = 0, 0, 0, 0, 0
			res.Call = monitorv1.MetricCall_METRIC_CALL_UNSPECIFIED
		}
		out = append(out, res)
	}
	return out
}

// detectCandidate returns the first server version (other than the baseline) seen after
// since, or "".
func (s *ExperimentService) detectCandidate(ctx context.Context, sid, baseline string, since time.Time) (string, error) {
	rows, err := s.ch.Query(ctx, `SELECT server_version, min(minute) AS s_first FROM events_1m
		WHERE server_id = toUUID(?) AND server_version != '' AND server_version != ?
		GROUP BY server_version HAVING s_first >= fromUnixTimestamp64Milli(?, 'UTC')
		ORDER BY s_first, server_version LIMIT 1`, sid, baseline, since.Truncate(time.Minute).UnixMilli())
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var v string
	var first time.Time
	if rows.Next() {
		if err := rows.Scan(&v, &first); err != nil {
			return "", err
		}
	}
	return v, rows.Err()
}

// result compares the baseline and candidate versions of a started experiment.
func (s *ExperimentService) result(ctx context.Context, e *monitorv1.Experiment) (*monitorv1.ExperimentResult, error) {
	now := s.now()
	end := now
	if e.GetConcludeTime() != nil {
		end = e.GetConcludeTime().AsTime()
	}
	created := e.GetCreateTime().AsTime()
	res := &monitorv1.ExperimentResult{CandidateVersion: e.GetCandidateVersion()}
	if res.CandidateVersion == "" {
		v, err := s.detectCandidate(ctx, e.GetServerId(), e.GetBaselineVersion(), created)
		if err != nil {
			return nil, err
		}
		res.CandidateVersion = v
		if v != "" && e.GetStatus() == monitorv1.ExperimentStatus_EXPERIMENT_STATUS_RUNNING {
			sid, _ := uuid.Parse(e.GetServerId())
			if _, err := s.pg.Exec(ctx, `UPDATE experiments SET candidate_version = $3 WHERE id = $1 AND server_id = $2 AND candidate_version = ''`,
				e.GetId(), sid, v); err != nil {
				return nil, err
			}
			e.CandidateVersion = v
		}
	}
	var b, c sideData
	err := parallelErr(
		func() (err error) {
			b, err = s.side(ctx, e, e.GetBaselineVersion(), window{start: created.Add(-baselineLookback), end: end})
			return err
		},
		func() (err error) {
			if res.CandidateVersion == "" {
				c = sideData{clients: map[string]uint64{}}
				return nil
			}
			c, err = s.side(ctx, e, res.CandidateVersion, window{start: created, end: end})
			return err
		},
		func() error {
			return s.ch.QueryRow(ctx, `SELECT count() FROM (SELECT feedback_id FROM feedback WHERE server_id = toUUID(?) AND campaign_id = ?
				AND timestamp >= fromUnixTimestamp64Milli(?, 'UTC') GROUP BY feedback_id)`,
				e.GetServerId(), e.GetCampaignId(), created.UnixMilli()).Scan(&res.CampaignAnswers)
		},
	)
	if err != nil {
		return nil, err
	}
	res.Metrics = buildMetrics(e.GetSpec(), b, c, true)
	ended := e.GetConcludeTime() != nil || (e.GetEndTime() != nil && !now.Before(e.GetEndTime().AsTime()))
	res.Ready, res.Verdict = verdict(res.Metrics, ended)
	res.Warnings = experimentWarnings(e, res, b, c)
	if !res.Ready && e.GetStatus() == monitorv1.ExperimentStatus_EXPERIMENT_STATUS_RUNNING {
		res.CheckAgainTime = timestamppb.New(checkAgain(e, res, now))
	}
	return res, nil
}

func experimentWarnings(e *monitorv1.Experiment, res *monitorv1.ExperimentResult, b, c sideData) []string {
	var w []string
	if res.GetCandidateVersion() == "" {
		w = append(w, fmt.Sprintf("No new server version seen since the experiment was planned; release the change with a version other than %q (SANCHO_SERVER_VERSION), or pass candidate_version.", e.GetBaselineVersion()))
	}
	if surveyMetric(e.GetSpec().GetPrimary().GetMetric()) {
		w = append(w, "The primary metric comes from agents' answers, which are sampled and may be polite rather than honest; read it with the call metrics.")
	}
	if n := len(c.answers); n >= 10 {
		byClient := map[string]int{}
		for _, a := range c.answers {
			byClient[a.client]++
		}
		for cl, k := range byClient {
			if float64(k) > 0.6*float64(n) {
				w = append(w, fmt.Sprintf("%d%% of the candidate's answers came from one client (%s).", k*100/n, orUnknown(cl)))
			}
		}
	}
	if bc, bs := topClient(b); bc != "" && b.calls >= 50 && c.calls >= 50 {
		cs := float64(c.clients[bc]) / float64(c.calls)
		if d := bs - cs; d > 0.25 || d < -0.25 {
			w = append(w, fmt.Sprintf("The client mix changed: %s made %.0f%% of the baseline's calls and %.0f%% of the candidate's, so differences may come from different agents rather than the change.", orUnknown(bc), bs*100, cs*100))
		}
	}
	return w
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown client"
	}
	return s
}

func topClient(d sideData) (string, float64) {
	if d.calls == 0 {
		return "", 0
	}
	names := make([]string, 0, len(d.clients))
	for k := range d.clients {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		if d.clients[names[i]] != d.clients[names[j]] {
			return d.clients[names[i]] > d.clients[names[j]]
		}
		return names[i] < names[j]
	})
	if len(names) == 0 {
		return "", 0
	}
	return names[0], float64(d.clients[names[0]]) / float64(d.calls)
}

// checkAgain estimates when the primary metric will have enough data, from the candidate's
// pace so far; between one hour and seven days, and not after the campaign ends.
func checkAgain(e *monitorv1.Experiment, res *monitorv1.ExperimentResult, now time.Time) time.Time {
	next := now.Add(24 * time.Hour)
	_, minAnswers, minCalls, _ := specDefaults(e.GetSpec())
	var p *monitorv1.MetricResult
	for _, m := range res.GetMetrics() {
		if m.GetRole() == "primary" {
			p = m
		}
	}
	need := minCalls
	if surveyMetric(e.GetSpec().GetPrimary().GetMetric()) {
		need = minAnswers
	}
	if p != nil && p.GetCandidateN() > 0 && p.GetCandidateN() < need && e.GetStartTime() != nil {
		elapsed := now.Sub(e.GetStartTime().AsTime())
		next = now.Add(time.Duration(float64(elapsed) * float64(need-p.GetCandidateN()) / float64(p.GetCandidateN())))
	}
	if lo := now.Add(time.Hour); next.Before(lo) {
		next = lo
	}
	if hi := now.Add(7 * 24 * time.Hour); next.After(hi) {
		next = hi
	}
	if e.GetEndTime() != nil && next.After(e.GetEndTime().AsTime()) {
		next = e.GetEndTime().AsTime()
	}
	return next.UTC().Truncate(time.Minute)
}
