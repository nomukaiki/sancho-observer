package monitor

import (
	"time"
)

// Session grouping and outcome classification (ADR 0014).
//
// This file holds the pure logic, without ClickHouse or protobuf, so it can be unit-tested
// and later shared with other session-based metrics (tool usability, ADR 0013):
//
//   - sessionizer turns a stream of calls, ordered by (group kind, group key, time), into
//     sessions, splitting a group wherever no call arrived for the idle window.
//   - classify derives the outcome and signals of one session.

// Session grouping kinds, in the order the query sorts them (see sessionGroupExpr).
const (
	groupSessionKey = 1 // events.session_key
	groupTrace      = 2 // events.trace_id, when there is no session_key
	groupInstance   = 3 // events.instance_id of a stdio server, when there is neither
)

// Defaults and thresholds of the classification. They are heuristics; ADR 0014 explains them.
const (
	defaultIdleWindow = 30 * time.Minute
	minIdleWindow     = time.Minute
	maxIdleWindow     = 24 * time.Hour

	repeatedFailures   = 3  // failures of one tool that make a session struggling
	loopRun            = 8  // calls of the same tool in a row that count as a loop
	lowDiversityCalls  = 20 // a session with at least this many calls …
	lowDiversityTools  = 2  // … for at most this many distinct tools is struggling
	maxSessionRowsScan = 200_000
)

// sessionCall is one call as read for sessionizing.
type sessionCall struct {
	kind    uint8
	key     string
	at      time.Time
	dur     time.Duration
	eventID string
	target  string
	status  string
	client  string
	version string // client version
}

// failedStatus reports whether a call ended without a usable result. Unlike the error rate
// (eventmodel.ErrorStatuses) it includes cancellations: an agent that cancels a call did not
// get what it asked for.
func failedStatus(s string) bool {
	switch s {
	case "tool_error", "protocol_error", "timeout", "cancelled":
		return true
	}
	return false
}

// session is a group of calls of one key without an idle gap.
type session struct {
	kind  uint8
	key   string
	calls []sessionCall // in time order

	// Set by classify.
	outcome      sessionOutcome
	signals      []sessionSignal
	failures     int
	distinct     int
	struggleTool string
}

func (s *session) start() time.Time  { return s.calls[0].at }
func (s *session) last() sessionCall { return s.calls[len(s.calls)-1] }

// end is when the last call finished.
func (s *session) end() time.Time { l := s.last(); return l.at.Add(l.dur) }

func (s *session) duration() time.Duration { return s.end().Sub(s.start()) }

type sessionOutcome uint8

const (
	outcomeClean sessionOutcome = iota + 1
	outcomeStruggling
	outcomeAbandoned
	outcomeOngoing
)

type sessionSignal uint8

const (
	signalRepeatedFailures sessionSignal = iota + 1
	signalLoop
	signalLowDiversity
	signalRecovered
	signalEndedOnFailure
)

// sessionizer groups an ordered stream of calls into sessions.
type sessionizer struct {
	idle time.Duration
	emit func(*session)
	cur  *session
}

// add appends a call. Calls must arrive ordered by (kind, key, at); duplicates of the
// previous event (SDK retries not yet merged by ReplacingMergeTree) are dropped.
func (z *sessionizer) add(c sessionCall) {
	if s := z.cur; s != nil && s.kind == c.kind && s.key == c.key {
		prev := s.last()
		if c.eventID != "" && c.eventID == prev.eventID {
			return
		}
		// The gap is measured from the end of the previous call, so a long-running call does
		// not split its own session.
		if c.at.Sub(prev.at.Add(prev.dur)) <= z.idle {
			s.calls = append(s.calls, c)
			return
		}
	}
	z.flush()
	z.cur = &session{kind: c.kind, key: c.key, calls: []sessionCall{c}}
}

// flush emits the open session.
func (z *sessionizer) flush() {
	if z.cur != nil {
		z.emit(z.cur)
		z.cur = nil
	}
}

// drop discards the open session (used when the input was cut off mid-group).
func (z *sessionizer) drop() { z.cur = nil }

// classify sets the outcome and signals of s. horizon is the end of the analysed range:
// a session whose last call ended less than idle before it may still continue.
func classify(s *session, horizon time.Time, idle time.Duration) {
	failures := map[string]int{}
	tools := map[string]bool{}
	run, runTool, loopTool, maxRun := 0, "", "", 0
	sawFailure, recovered := false, false
	s.failures = 0
	for i, c := range s.calls {
		tools[c.target] = true
		if failedStatus(c.status) {
			s.failures++
			failures[c.target]++
			sawFailure = true
		} else if sawFailure && c.status == "ok" {
			recovered = true
		}
		if i > 0 && c.target == runTool {
			run++
		} else {
			run, runTool = 1, c.target
		}
		if run > maxRun {
			maxRun, loopTool = run, runTool
		}
	}
	s.distinct = len(tools)
	s.signals = s.signals[:0]
	s.struggleTool = ""

	worstTool, worst := "", 0
	for t, n := range failures {
		if n > worst || (n == worst && t < worstTool) {
			worstTool, worst = t, n
		}
	}
	struggling := false
	if worst >= repeatedFailures {
		s.signals = append(s.signals, signalRepeatedFailures)
		s.struggleTool = worstTool
		struggling = true
	}
	if maxRun >= loopRun {
		s.signals = append(s.signals, signalLoop)
		if s.struggleTool == "" {
			s.struggleTool = loopTool
		}
		struggling = true
	}
	if len(s.calls) >= lowDiversityCalls && s.distinct <= lowDiversityTools {
		s.signals = append(s.signals, signalLowDiversity)
		struggling = true
	}
	if recovered {
		s.signals = append(s.signals, signalRecovered)
	}
	endedOnFailure := failedStatus(s.last().status)
	if endedOnFailure {
		s.signals = append(s.signals, signalEndedOnFailure)
	}

	switch {
	case horizon.Sub(s.end()) < idle:
		s.outcome = outcomeOngoing
	case endedOnFailure:
		s.outcome = outcomeAbandoned
	case struggling:
		s.outcome = outcomeStruggling
	default:
		s.outcome = outcomeClean
	}
}
