package monitor

import (
	"slices"
	"testing"
	"time"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// seq builds calls of one session key: "tool:status" pairs one minute apart.
func seq(key string, at time.Time, steps ...string) []sessionCall {
	var out []sessionCall
	for i, s := range steps {
		tool, status := s, "ok"
		for j := range s {
			if s[j] == ':' {
				tool, status = s[:j], s[j+1:]
			}
		}
		out = append(out, sessionCall{kind: groupSessionKey, key: key, at: at.Add(time.Duration(i) * time.Minute),
			dur: 100 * time.Millisecond, eventID: key + string(rune('a'+i)), target: tool, status: status, client: "claude-code"})
	}
	return out
}

func sessionsOf(idle time.Duration, horizon time.Time, calls ...[]sessionCall) []*session {
	var out []*session
	z := &sessionizer{idle: idle, emit: func(s *session) { classify(s, horizon, idle); out = append(out, s) }}
	for _, cs := range calls {
		for _, c := range cs {
			z.add(c)
		}
	}
	z.flush()
	return out
}

func TestClassify(t *testing.T) {
	late := t0.Add(24 * time.Hour)
	repeat := func(s string, n int) []string { return slices.Repeat([]string{s}, n) }
	cases := []struct {
		name    string
		steps   []string
		horizon time.Time
		want    sessionOutcome
		signals []sessionSignal
		tool    string
	}{
		{"all ok", []string{"search", "fetch"}, late, outcomeClean, nil, ""},
		{"recovered", []string{"search:tool_error", "search", "fetch"}, late, outcomeClean, []sessionSignal{signalRecovered}, ""},
		{"abandoned after error", []string{"search", "fetch:tool_error"}, late, outcomeAbandoned, []sessionSignal{signalEndedOnFailure}, ""},
		{"abandoned after timeout", []string{"search:timeout"}, late, outcomeAbandoned, []sessionSignal{signalEndedOnFailure}, ""},
		{"abandoned after cancel", []string{"fetch", "search:cancelled"}, late, outcomeAbandoned, []sessionSignal{signalEndedOnFailure}, ""},
		{"input required is not a failure", []string{"book:input_required"}, late, outcomeClean, nil, ""},
		{"repeated failures", []string{"search:tool_error", "fetch", "search:tool_error", "search:timeout", "fetch"}, late,
			outcomeStruggling, []sessionSignal{signalRepeatedFailures, signalRecovered}, "search"},
		{"loop", append(repeat("search", loopRun), "fetch"), late, outcomeStruggling, []sessionSignal{signalLoop}, "search"},
		{"short run is no loop", append(repeat("search", loopRun-1), "fetch"), late, outcomeClean, nil, ""},
		{"low diversity", slices.Concat(repeat("a", 5), repeat("b", 5), repeat("a", 5), repeat("b", 5)), late,
			outcomeStruggling, []sessionSignal{signalLowDiversity}, ""},
		{"struggled then gave up", []string{"x:tool_error", "x:tool_error", "x:tool_error"}, late,
			outcomeAbandoned, []sessionSignal{signalRepeatedFailures, signalEndedOnFailure}, "x"},
		{"ongoing", []string{"search:tool_error"}, t0.Add(10 * time.Minute), outcomeOngoing, []sessionSignal{signalEndedOnFailure}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ss := sessionsOf(defaultIdleWindow, c.horizon, seq("k", t0, c.steps...))
			if len(ss) != 1 {
				t.Fatalf("%d sessions", len(ss))
			}
			s := ss[0]
			if s.outcome != c.want || !slices.Equal(s.signals, c.signals) || s.struggleTool != c.tool {
				t.Errorf("outcome %d signals %v tool %q; want %d %v %q", s.outcome, s.signals, s.struggleTool, c.want, c.signals, c.tool)
			}
		})
	}
}

func TestSessionizerSplitsAtIdleGapAndKey(t *testing.T) {
	idle := 30 * time.Minute
	a := seq("a", t0, "search", "fetch:tool_error") // ends on failure …
	a2 := seq("a", t0.Add(2*time.Hour), "search")   // … and the same key returns after the window
	b := seq("b", t0.Add(5*time.Minute), "x", "y")  // another key
	dup := a[1]                                     // SDK retry of the same event
	ss := sessionsOf(idle, t0.Add(48*time.Hour), append(append(a, dup), a2...), b)
	if len(ss) != 3 {
		t.Fatalf("want 3 sessions, got %d", len(ss))
	}
	if ss[0].outcome != outcomeAbandoned || len(ss[0].calls) != 2 {
		t.Errorf("first: %d calls, outcome %d", len(ss[0].calls), ss[0].outcome)
	}
	if ss[1].outcome != outcomeClean || ss[1].key != "a" || ss[2].key != "b" {
		t.Errorf("second/third: %+v %+v", ss[1], ss[2])
	}

	// A gap within the window keeps one session; it is measured from the end of the long call.
	long := seq("c", t0, "export", "fetch")
	long[0].dur = 50 * time.Minute
	long[1].at = t0.Add(70 * time.Minute)
	if ss := sessionsOf(idle, t0.Add(48*time.Hour), long); len(ss) != 1 || ss[0].duration() != 70*time.Minute+100*time.Millisecond {
		t.Fatalf("long call split its session: %d", len(ss))
	}
}

func TestSummarizeSessions(t *testing.T) {
	horizon := t0.Add(48 * time.Hour)
	ss := sessionsOf(defaultIdleWindow, horizon,
		seq("a", t0, "search", "fetch:tool_error"),
		seq("b", t0.Add(time.Hour), "search", "fetch:timeout"),
		seq("c", t0.Add(time.Hour), "search", "x:tool_error", "x:tool_error", "x:tool_error", "search"),
		seq("d", t0.Add(3*time.Hour), "search"),
	)
	ss[3].calls[0].client = "cursor"
	w := window{start: t0, end: t0.Add(4 * time.Hour)}
	res := summarizeSessions(ss, w, 3600, 10)

	o := res.GetTotals().GetOutcomes()
	if o.GetSessions() != 4 || o.GetAbandoned() != 2 || o.GetStruggling() != 1 || o.GetClean() != 1 {
		t.Fatalf("totals: %v", o)
	}
	if res.GetTotals().GetCalls() != 10 || res.GetTotals().GetP50Calls() != 2 || res.GetTotals().GetP95Calls() != 5 {
		t.Errorf("calls: %v", res.GetTotals())
	}
	if len(res.GetSeries()) != 5 || res.GetSeries()[1].GetOutcomes().GetSessions() != 2 || res.GetSeries()[2].GetOutcomes().GetSessions() != 0 {
		t.Errorf("series: %v", res.GetSeries())
	}
	if top := res.GetByTool()[0]; top.GetTool() != "fetch" || top.GetEnded().GetAbandoned() != 2 || top.GetSessions() != 2 {
		t.Errorf("tool ending most abandoned sessions: %v", top)
	}
	var x *monitorv1.SessionToolRow
	for _, r := range res.GetByTool() {
		if r.GetTool() == "x" {
			x = r
		}
	}
	if x.GetStruggled() != 1 {
		t.Errorf("x struggled: %v", x)
	}
	if c := res.GetByClient(); len(c) != 2 || c[0].GetKey() != "claude-code" || c[0].GetStats().GetOutcomes().GetSessions() != 3 {
		t.Errorf("by client: %v", c)
	}

	var total uint64
	list := filterSessions(ss, []monitorv1.SessionOutcome{monitorv1.SessionOutcome_SESSION_OUTCOME_ABANDONED}, "", 1, &total)
	if total != 2 || len(list) != 1 || list[0].GetRef().GetKey() != "b" || list[0].GetLastTool() != "fetch" {
		t.Errorf("filtered: total %d %v", total, list)
	}
	if list := filterSessions(ss, nil, "x", 10, &total); total != 1 || list[0].GetStruggleTool() != "x" ||
		list[0].GetOutcome() != monitorv1.SessionOutcome_SESSION_OUTCOME_STRUGGLING {
		t.Errorf("by tool: %v", list)
	}
}

func TestSessionRequestValidation(t *testing.T) {
	if err := checkSessionFilters([]*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_CLIENT_NAME}}); err != nil {
		t.Fatal(err)
	}
	if err := checkSessionFilters([]*monitorv1.Filter{{Dimension: monitorv1.Dimension_DIMENSION_TARGET}}); err == nil {
		t.Fatal("tool filter must be rejected")
	}
	if d, err := resolveIdle(0); err != nil || d != defaultIdleWindow {
		t.Fatal(d, err)
	}
	if _, err := resolveIdle(10); err == nil {
		t.Fatal("idle below a minute must be rejected")
	}
}
