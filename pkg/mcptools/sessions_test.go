package mcptools

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

// Session RPCs of the fake: they answer only when sessions is set, like an engine with data;
// otherwise they are unimplemented, which the health report must tolerate.

func (f *fakeAnalytics) GetSessionOutcomes(_ context.Context, req *connect.Request[monitorv1.GetSessionOutcomesRequest]) (*connect.Response[monitorv1.GetSessionOutcomesResponse], error) {
	if f.sessions == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, nil)
	}
	f.mu.Lock()
	f.lastSessions = req.Msg
	f.mu.Unlock()
	return connect.NewResponse(f.sessions), nil
}

func (f *fakeAnalytics) ListSessions(_ context.Context, req *connect.Request[monitorv1.ListSessionsRequest]) (*connect.Response[monitorv1.ListSessionsResponse], error) {
	if f.sessions == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, nil)
	}
	f.mu.Lock()
	f.lastList = req.Msg
	f.mu.Unlock()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return connect.NewResponse(&monitorv1.ListSessionsResponse{Total: 12, Sessions: []*monitorv1.SessionSummary{{
		Ref: &monitorv1.SessionRef{Kind: monitorv1.SessionKeyKind_SESSION_KEY_KIND_SESSION_KEY, Key: "abc/1",
			Start: timestamppb.New(start), End: timestamppb.New(start.Add(time.Minute))},
		Outcome: monitorv1.SessionOutcome_SESSION_OUTCOME_ABANDONED, Calls: 4, Failures: 3,
		Signals:  []monitorv1.SessionSignal{monitorv1.SessionSignal_SESSION_SIGNAL_REPEATED_FAILURES, monitorv1.SessionSignal_SESSION_SIGNAL_ENDED_ON_FAILURE},
		LastTool: "search", LastStatus: mcpv1.CallStatus_CALL_STATUS_TIMEOUT, StruggleTool: "search", Client: &mcpv1.ClientInfo{Name: "cursor"},
	}}}), nil
}

func sessionScenario() *monitorv1.GetSessionOutcomesResponse {
	return &monitorv1.GetSessionOutcomesResponse{
		Totals: &monitorv1.SessionStats{Outcomes: &monitorv1.SessionOutcomeCounts{Sessions: 105, Clean: 60, Struggling: 20, Abandoned: 20, Ongoing: 5},
			Calls: 600, AvgCalls: 5.7, P50Calls: 4, P95Calls: 15, P50DurationMs: 30000, P95DurationMs: 300000},
		StepSeconds: 3600, IdleSeconds: 1800, UngroupedCalls: 7,
		ByTool: []*monitorv1.SessionToolRow{
			{Tool: "search", Sessions: 80, Ended: &monitorv1.SessionOutcomeCounts{Sessions: 30, Abandoned: 15}, Struggled: 12},
			{Tool: "fetch", Sessions: 50, Ended: &monitorv1.SessionOutcomeCounts{Sessions: 40, Abandoned: 5}, Struggled: 2},
		},
		ByClient: []*monitorv1.SessionOutcomeRow{{Key: "cursor", Stats: &monitorv1.SessionStats{Outcomes: &monitorv1.SessionOutcomeCounts{Sessions: 10, Abandoned: 5}}}},
	}
}

func TestSessionOutcomesTool(t *testing.T) {
	tools, fa, _, _ := setupWith(t, Options{PublicURL: "https://app.example.com"})
	fa.sessions = sessionScenario()
	r, m := runResult(t, tools, "get_session_outcomes", `{"server_id":"`+serverID+`","client":"cursor","idle_minutes":45,"outcome":"abandoned","tool":"search"}`)
	if fa.lastSessions.GetIdleSeconds() != 2700 || fa.lastSessions.GetFilters()[0].GetValues()[0] != "cursor" ||
		fa.lastList.GetTool() != "search" || fa.lastList.GetOutcomes()[0] != monitorv1.SessionOutcome_SESSION_OUTCOME_ABANDONED {
		t.Fatalf("requests: %v %v", fa.lastSessions, fa.lastList)
	}
	o := m["outcomes"].(map[string]any)
	if o["abandoned_share"] != 0.2 || o["clean_share"] != 0.6 {
		t.Errorf("shares %v", o)
	}
	ex := asSlice(m["examples"])[0].(map[string]any)
	if ex["url"] != "https://app.example.com/#/servers/"+serverID+"/sessions/session/abc%2F1/1796119200000/1796119260000" ||
		ex["last_status"] != "timeout" || strings.Join([]string{asSlice(ex["signals"])[0].(string), asSlice(ex["signals"])[1].(string)}, ",") != "repeated_failures,ended_on_failure" {
		t.Errorf("example %v", ex)
	}
	for _, s := range []string{"Weather / cursor: 105 sessions (5 ongoing). Of the ended ones 60% clean, 20% struggling, 20% abandoned.",
		"most often end after: search (15), fetch (5)", "7 calls could not be grouped"} {
		if !strings.Contains(r.Text, s) {
			t.Errorf("summary lacks %q:\n%s", s, r.Text)
		}
	}
	if _, err := run(t, tools, "get_session_outcomes", `{"outcome":"happy"}`); err == nil {
		t.Error("unknown outcome accepted")
	}
}

func TestHealthReportSessions(t *testing.T) {
	tools := scenario(t)
	// Without session data the report is unchanged (see TestHealthReport).
	_, m := runResult(t, tools, "get_health_report", `{}`)
	if m["sessions"] != nil {
		t.Fatalf("sessions without data: %v", m["sessions"])
	}

	tools, fa, _, _ := setupWith(t, Options{})
	fa.rows = scenarioRows
	fa.sessions = sessionScenario()
	r, m := runResult(t, tools, "get_health_report", `{}`)
	kinds := map[string]string{}
	for _, f := range m["findings"].([]any) {
		f := f.(map[string]any)
		kinds[f["kind"].(string)+":"+str2(f["tool"])] = f["severity"].(string)
	}
	if kinds["abandoned_sessions:search"] != "warning" || kinds["struggling_sessions:search"] != "warning" {
		t.Errorf("session findings: %v", kinds)
	}
	for _, s := range []string{"105 agent sessions: 60% clean, 20% struggling, 20% abandoned", "20% of 100 sessions were abandoned right after a failure, most often after search"} {
		if !strings.Contains(r.Text, s) {
			t.Errorf("report lacks %q:\n%s", s, r.Text)
		}
	}
	rep := &healthReport{Server: serverRef{ID: serverID}, Findings: sessionFindings(&sessionHeadline{outcomeShares: sharesOf(fa.sessions.GetTotals().GetOutcomes())})}
	if steps := nextSteps(rep); len(steps) != 1 || steps[0] != `get_session_outcomes {"server_id": "`+serverID+`"}` {
		t.Errorf("next steps: %v", steps)
	}

	// Below 20 ended sessions there are no findings.
	if f := sessionFindings(&sessionHeadline{outcomeShares: sharesOf(&monitorv1.SessionOutcomeCounts{Sessions: 10, Abandoned: 9})}); len(f) != 0 {
		t.Errorf("findings on few sessions: %v", f)
	}
}
