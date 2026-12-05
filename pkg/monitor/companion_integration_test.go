package monitor

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/collector"
)

// TestCompanionAndAgentFeedback (ADR 0016): a companion configuration saved in the monitor is
// served by the collector (filtered by server version); survey answers go through the
// collector; the monitor aggregates them per tool and version and builds the brief. Another
// organization cannot read or change the configuration.
func TestCompanionAndAgentFeedback(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice, bob := e.newUser("alice@example.com"), e.newUser("bob@example.com")
	created, err := alice.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: "alice-mcp"}))
	if err != nil {
		t.Fatal(err)
	}
	srv := created.Msg.GetServer().GetId()

	// Defaults before anything is saved.
	got, err := alice.comp.GetCompanionConfig(ctx, connect.NewRequest(&monitorv1.GetCompanionConfigRequest{ServerId: srv}))
	if err != nil || got.Msg.GetRevision() != 0 {
		t.Fatalf("defaults: %v %v", got, err)
	}
	cfg := &companionv1.CompanionConfig{Surveys: &companionv1.Surveys{FeedbackTool: true, Campaigns: []*companionv1.Campaign{
		{Id: "v2", Enabled: true, FollowUp: true, SampleRate: 0.1, ServerVersions: []string{"2.*"}},
	}}}
	up, err := alice.comp.UpdateCompanionConfig(ctx, connect.NewRequest(&monitorv1.UpdateCompanionConfigRequest{ServerId: srv, Config: cfg}))
	if err != nil || up.Msg.GetRevision() != 1 {
		t.Fatalf("update: %v %v", up, err)
	}
	// A stale revision is refused; an invalid configuration too.
	if _, err := alice.comp.UpdateCompanionConfig(ctx, connect.NewRequest(&monitorv1.UpdateCompanionConfigRequest{ServerId: srv, Config: cfg})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale update: %v", err)
	}
	bad := &companionv1.CompanionConfig{Surveys: &companionv1.Surveys{Campaigns: []*companionv1.Campaign{{Id: "x", SampleRate: 0.9}}}}
	if _, err := alice.comp.UpdateCompanionConfig(ctx, connect.NewRequest(&monitorv1.UpdateCompanionConfigRequest{ServerId: srv, Config: bad, Revision: 1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid update: %v", err)
	}
	// Another organization sees nothing and cannot write.
	if _, err := bob.comp.GetCompanionConfig(ctx, connect.NewRequest(&monitorv1.GetCompanionConfigRequest{ServerId: srv})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("bob get: %v", err)
	}
	if _, err := bob.comp.UpdateCompanionConfig(ctx, connect.NewRequest(&monitorv1.UpdateCompanionConfigRequest{ServerId: srv, Config: cfg, Revision: 1})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("bob update: %v", err)
	}
	got, err = alice.comp.GetCompanionConfig(ctx, connect.NewRequest(&monitorv1.GetCompanionConfigRequest{ServerId: srv}))
	if err != nil || got.Msg.GetRevision() != 1 || got.Msg.GetUpdatedBy() != "alice@example.com" || !got.Msg.GetConfig().GetSurveys().GetFeedbackTool() {
		t.Fatalf("get: %v %v", got, err)
	}

	// The collector serves it from Postgres, filtered by version.
	col := collector.NewService(fixedVerifier{ServerID: srv, EventRetentionDays: 30, RollupRetentionDays: 400}, e.ch,
		slog.New(slog.NewTextHandler(io.Discard, nil))).WithCompanionConfigs(collector.NewPostgresCompanionConfigs(e.pg, 0))
	served, err := col.GetCompanionConfig(ctx, connect.NewRequest(&collectorv1.GetCompanionConfigRequest{Resource: &collectorv1.Resource{ServerVersion: "1.9.0"}}))
	if err != nil || served.Msg.GetRevision() != 1 || len(served.Msg.GetConfig().GetSurveys().GetCampaigns()) != 0 || !served.Msg.GetConfig().GetSurveys().GetFeedbackTool() {
		t.Fatalf("served 1.9: %v %v", served, err)
	}
	served, _ = col.GetCompanionConfig(ctx, connect.NewRequest(&collectorv1.GetCompanionConfigRequest{Resource: &collectorv1.Resource{ServerVersion: "2.0.0"}}))
	if len(served.Msg.GetConfig().GetSurveys().GetCampaigns()) != 1 {
		t.Fatalf("served 2.0: %v", served.Msg)
	}

	// Events with asks, and survey answers for two versions.
	now := time.Now()
	ask := func(version string) *collectorv1.ExportRequest {
		return &collectorv1.ExportRequest{
			Resource: &collectorv1.Resource{ServerName: "alice-mcp", ServerVersion: version, InstanceId: "i-" + version,
				Attributes: map[string]string{AttrCompanionRevision: "1"}},
			Events: []*collectorv1.McpEvent{{
				EventId: uuid.NewString(), StartTimeUnixNano: uint64(now.Add(-time.Minute).UnixNano()), Method: "tools/call", Target: "search",
				Status: mcpv1.CallStatus_CALL_STATUS_OK, Transport: mcpv1.Transport_TRANSPORT_STDIO, Attributes: map[string]string{"sancho.survey": "v2"},
			}},
		}
	}
	for _, v := range []string{"1.9.0", "2.0.0"} {
		if _, err := col.Export(ctx, connect.NewRequest(ask(v))); err != nil {
			t.Fatal(err)
		}
	}
	answer := func(outcome collectorv1.FeedbackOutcome, source collectorv1.FeedbackSource, campaign string, answers ...*collectorv1.FeedbackAnswer) *collectorv1.Feedback {
		return &collectorv1.Feedback{FeedbackId: uuid.NewString(), TimeUnixNano: uint64(now.UnixNano()), Target: "search",
			Outcome: outcome, Source: source, CampaignId: campaign, ToolHash: "h1", Answers: answers, Client: &mcpv1.ClientInfo{Name: "claude-code"}}
	}
	follow, tool := collectorv1.FeedbackSource_FEEDBACK_SOURCE_AGENT_FOLLOW_UP, collectorv1.FeedbackSource_FEEDBACK_SOURCE_AGENT_TOOL
	send := func(version string, items ...*collectorv1.Feedback) {
		t.Helper()
		res, err := col.ExportFeedback(ctx, connect.NewRequest(&collectorv1.ExportFeedbackRequest{Resource: &collectorv1.Resource{ServerVersion: version}, Feedback: items}))
		if err != nil || int(res.Msg.GetAcceptedFeedback()) != len(items) {
			t.Fatalf("export feedback: %v %v", res, err)
		}
	}
	send("1.9.0", answer(collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_USEFUL, tool, ""))
	send("2.0.0",
		answer(collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_NOT_USEFUL, follow, "v2",
			&collectorv1.FeedbackAnswer{Key: "data_fit", Choice: "too_much"},
			&collectorv1.FeedbackAnswer{Key: "missing", Text: "A date filter"},
			&collectorv1.FeedbackAnswer{Key: "used_instead", Tools: []string{"fetch"}}),
		answer(collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_PARTLY_USEFUL, tool, "",
			&collectorv1.FeedbackAnswer{Key: "missing", Text: "a date  filter."}),
	)
	// Feedback from server code (ADR 0015) is not an agent answer.
	send("2.0.0", &collectorv1.Feedback{FeedbackId: uuid.NewString(), TimeUnixNano: uint64(now.UnixNano()), Target: "search", Rating: collectorv1.FeedbackRating_FEEDBACK_RATING_POSITIVE})

	rng := &monitorv1.TimeRange{Start: timestamppb.New(now.Add(-time.Hour)), End: timestamppb.New(now.Add(time.Minute))}
	fb, err := alice.signals.GetAgentFeedback(ctx, connect.NewRequest(&monitorv1.GetAgentFeedbackRequest{ServerId: srv, Range: rng}))
	if err != nil {
		t.Fatal(err)
	}
	m := fb.Msg
	if m.GetTotal().GetAnswers() != 3 || len(m.GetTools()) != 1 || m.GetTools()[0].GetNotUseful() != 1 {
		t.Fatalf("agent feedback: %v", m)
	}
	s := m.GetTools()[0]
	if len(s.GetMissing()) != 1 || s.GetMissing()[0].GetCount() != 2 || len(s.GetUsedInstead()) != 1 || s.GetUsedInstead()[0].GetText() != "fetch" {
		t.Fatalf("search row: %v", s)
	}
	if len(m.GetCampaigns()) != 1 || m.GetCampaigns()[0].GetAsks() != 2 || m.GetCampaigns()[0].GetAnswers() != 1 {
		t.Fatalf("campaigns: %v", m.GetCampaigns())
	}
	versions := map[string]uint64{}
	for _, v := range m.GetVersions() {
		if v.GetTool() == "" {
			versions[v.GetServerVersion()] = v.GetAnswers()
		}
	}
	if versions["1.9.0"] != 1 || versions["2.0.0"] != 2 {
		t.Fatalf("versions: %v", versions)
	}
	only, err := alice.signals.GetAgentFeedback(ctx, connect.NewRequest(&monitorv1.GetAgentFeedbackRequest{ServerId: srv, Range: rng, ServerVersion: "1.9.0"}))
	if err != nil || only.Msg.GetTotal().GetAnswers() != 1 {
		t.Fatalf("version filter: %v %v", only, err)
	}
	list, err := alice.signals.ListFeedback(ctx, connect.NewRequest(&monitorv1.ListFeedbackRequest{ServerId: srv, Range: rng, Source: "agent_follow_up"}))
	if err != nil || len(list.Msg.GetFeedback()) != 1 || list.Msg.GetFeedback()[0].GetOutcome() != "not_useful" || list.Msg.GetFeedback()[0].GetClientName() != "claude-code" {
		t.Fatalf("list: %v %v", list, err)
	}

	// Split by source (ADR 0017): only the server code's rating.
	sum, err := alice.signals.GetFeedbackSummary(ctx, connect.NewRequest(&monitorv1.GetFeedbackSummaryRequest{ServerId: srv, Range: rng, Source: "sdk_api"}))
	if err != nil || sum.Msg.GetTotal().GetFeedback() != 1 || sum.Msg.GetTotal().GetPositive() != 1 {
		t.Fatalf("summary by source: %v %v", sum, err)
	}
	if _, err := alice.signals.GetFeedbackSummary(ctx, connect.NewRequest(&monitorv1.GetFeedbackSummaryRequest{ServerId: srv, Range: rng, Source: "bogus"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad source: %v", err)
	}

	brief, err := alice.signals.GetImprovementBrief(ctx, connect.NewRequest(&monitorv1.GetImprovementBriefRequest{ServerId: srv, Range: rng}))
	if err != nil {
		t.Fatal(err)
	}
	if brief.Msg.GetServerVersion() != "2.0.0" || brief.Msg.GetAnswers() != 2 || !strings.Contains(brief.Msg.GetMarkdown(), "## Compared with version 1.9.0") {
		t.Fatalf("brief: %v\n%s", brief.Msg, brief.Msg.GetMarkdown())
	}
	if _, err := bob.signals.GetAgentFeedback(ctx, connect.NewRequest(&monitorv1.GetAgentFeedbackRequest{ServerId: srv, Range: rng})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("bob feedback: %v", err)
	}
	if _, err := bob.signals.GetImprovementBrief(ctx, connect.NewRequest(&monitorv1.GetImprovementBriefRequest{ServerId: srv, Range: rng})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("bob brief: %v", err)
	}

	// SDK instances report the applied revision.
	got, err = alice.comp.GetCompanionConfig(ctx, connect.NewRequest(&monitorv1.GetCompanionConfigRequest{ServerId: srv}))
	if err != nil || len(got.Msg.GetInstances()) != 1 || got.Msg.GetInstances()[0].GetRevision() != 1 || !got.Msg.GetInstances()[0].GetSupported() || got.Msg.GetInstances()[0].GetInstances() != 2 {
		t.Fatalf("instances: %v %v", got.Msg.GetInstances(), err)
	}
}
