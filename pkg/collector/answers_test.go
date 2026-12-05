package collector

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
	mcpv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/mcp/v1"
)

func TestToFeedbackRowAgentSurvey(t *testing.T) {
	now := time.Now()
	f := &collectorv1.Feedback{
		FeedbackId: uuid.NewString(),
		Target:     "search",
		Source:     collectorv1.FeedbackSource_FEEDBACK_SOURCE_AGENT_FOLLOW_UP,
		Outcome:    collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_PARTLY_USEFUL,
		CampaignId: "v2-launch",
		ToolHash:   "abc",
		Client:     &mcpv1.ClientInfo{Name: "claude-code", Version: "2.1"},
		Answers: []*collectorv1.FeedbackAnswer{
			{Key: "data_fit", Choice: " Too_Much "},
			{Key: "used_instead", Tools: []string{"fetch", " ", "web_search"}},
			{Key: "missing", Text: "a filter by date; mail me at jo@example.com"},
			{Key: "data_fit", Choice: "right"}, // duplicate key: first wins
		},
	}
	r, err := ToFeedbackRow(f, now)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rating != "" || r.Outcome != "partly_useful" || r.Source != SourceAgentFollowUp || r.CampaignID != "v2-launch" || r.ClientName != "claude-code" {
		t.Fatalf("row: %+v", r)
	}
	if !slices.Equal(r.AnswerKeys, []string{"data_fit", "used_instead", "missing"}) || r.AnswerChoices[0] != "too_much" {
		t.Fatalf("answers: %q %q", r.AnswerKeys, r.AnswerChoices)
	}
	if !slices.Equal(r.UsedInstead, []string{"fetch", "web_search"}) {
		t.Fatalf("used_instead: %q", r.UsedInstead)
	}
	if strings.Contains(r.AnswerTexts[2], "@") {
		t.Fatalf("email not redacted: %q", r.AnswerTexts[2])
	}

	f.Outcome = collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_WRONG_TOOL
	if r, _ := ToFeedbackRow(f, now); r.Rating != RatingNegative {
		t.Fatalf("wrong_tool rating = %q", r.Rating)
	}
	bad := &collectorv1.Feedback{FeedbackId: uuid.NewString(), Answers: []*collectorv1.FeedbackAnswer{{Key: "Bad Key"}}}
	if _, err := ToFeedbackRow(bad, now); err == nil {
		t.Fatal("bad answer key accepted")
	}
}

func TestRedactText(t *testing.T) {
	cases := map[string]string{
		"call me on +44 20 7946 0958 please":            "call me on [number] please",
		"token sk-live-abcdefghijklmnop1234 leaked":     "token [secret] leaked",
		"key 9f8e7d6c5b4a39281706f5e4d3c2b1a0ffeeddcc":  "key [secret]",
		"search_customer_orders_by_email_address works": "search_customer_orders_by_email_address works",
		"skip_the_first_page_of_results":                "skip_the_first_page_of_results",
		"order 12345 for a.b@c.io":                      "order 12345 for [email]",
	}
	for in, want := range cases {
		if got := RedactText(in); got != want {
			t.Errorf("RedactText(%q) = %q, want %q", in, got, want)
		}
	}
}

type fakeConfigs struct {
	rev uint64
	cfg *companionv1.CompanionConfig
}

func (f fakeConfigs) CompanionConfig(context.Context, uuid.UUID) (uint64, *companionv1.CompanionConfig, error) {
	return f.rev, f.cfg, nil
}

type fixedVerifier struct{}

func (fixedVerifier) Verify(context.Context, string) (Identity, error) {
	return Identity{ServerID: uuid.NewString()}, nil
}

func TestGetCompanionConfig(t *testing.T) {
	cfg := &companionv1.CompanionConfig{Surveys: &companionv1.Surveys{FeedbackTool: true, Campaigns: []*companionv1.Campaign{
		{Id: "old", Enabled: true, ServerVersions: []string{"1.*"}},
		{Id: "new", Enabled: true, ServerVersions: []string{"2.*"}},
	}}}
	s := NewService(fixedVerifier{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).WithCompanionConfigs(fakeConfigs{rev: 7, cfg: cfg})
	req := connect.NewRequest(&collectorv1.GetCompanionConfigRequest{Resource: &collectorv1.Resource{ServerVersion: "2.0.1"}})
	res, err := s.GetCompanionConfig(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	m := res.Msg
	if m.Revision != 7 || m.NotModified || len(m.Config.GetSurveys().GetCampaigns()) != 1 || m.Config.GetSurveys().GetCampaigns()[0].GetId() != "new" || m.PollAfterMs == 0 {
		t.Fatalf("response: %v", m)
	}
	req.Msg.KnownRevision = 7
	if res, _ := s.GetCompanionConfig(context.Background(), req); !res.Msg.NotModified || res.Msg.Config != nil {
		t.Fatalf("not modified: %v", res.Msg)
	}

	// Without a store: defaults, revision 0.
	s = NewService(fixedVerifier{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	res, err = s.GetCompanionConfig(context.Background(), connect.NewRequest(&collectorv1.GetCompanionConfigRequest{}))
	if err != nil || res.Msg.Revision != 0 || res.Msg.Config == nil {
		t.Fatalf("defaults: %v %v", res, err)
	}
}
