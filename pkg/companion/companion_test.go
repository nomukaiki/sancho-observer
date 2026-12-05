package companion

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
)

func TestValidate(t *testing.T) {
	ok := &companionv1.CompanionConfig{Surveys: &companionv1.Surveys{
		FeedbackTool: true,
		Questions: []*companionv1.SurveyQuestion{
			{Key: "found_price", Text: "Did the result include the price?", Type: companionv1.AnswerType_ANSWER_TYPE_YES_NO},
			{Key: "format", Text: "Preferred format?", Type: companionv1.AnswerType_ANSWER_TYPE_CHOICE, Choices: []string{"table", "list"}},
		},
		Campaigns:    []*companionv1.Campaign{{Id: "v1-4", Enabled: true, FollowUp: true, SampleRate: 0.1, ServerVersions: []string{"1.4*"}}},
		ResultRating: &companionv1.ResultRating{Mode: companionv1.RatingMode_RATING_MODE_AGENT, ToolName: "rate_result", Instructions: proto.String("")},
	}}
	if err := Validate(ok); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if err := Validate(nil); err != nil {
		t.Fatal(err)
	}
	bad := map[string]*companionv1.CompanionConfig{
		"builtin key": {Surveys: &companionv1.Surveys{Questions: []*companionv1.SurveyQuestion{{Key: "goal", Text: "x", Type: companionv1.AnswerType_ANSWER_TYPE_TEXT}}}},
		"no type":     {Surveys: &companionv1.Surveys{Questions: []*companionv1.SurveyQuestion{{Key: "a", Text: "x"}}}},
		"one choice":  {Surveys: &companionv1.Surveys{Questions: []*companionv1.SurveyQuestion{{Key: "a", Text: "x", Type: companionv1.AnswerType_ANSWER_TYPE_CHOICE, Choices: []string{"a"}}}}},
		"rate":        {Surveys: &companionv1.Surveys{Campaigns: []*companionv1.Campaign{{Id: "a", SampleRate: 0.5}}}},
		"dup id":      {Surveys: &companionv1.Surveys{Campaigns: []*companionv1.Campaign{{Id: "a"}, {Id: "a"}}}},
		"tool name":   {Surveys: &companionv1.Surveys{ToolName: "has space"}},
		"version":     {Surveys: &companionv1.Surveys{Campaigns: []*companionv1.Campaign{{Id: "a", ServerVersions: []string{"1.*.3"}}}}},
		"too many": {Surveys: &companionv1.Surveys{Questions: []*companionv1.SurveyQuestion{
			{Key: "a", Text: "x", Type: 1}, {Key: "b", Text: "x", Type: 1}, {Key: "c", Text: "x", Type: 1}, {Key: "d", Text: "x", Type: 1}}}},
		"rating name": {Surveys: &companionv1.Surveys{ResultRating: &companionv1.ResultRating{ToolName: "bad name"}}},
		"rating text": {Surveys: &companionv1.Surveys{ResultRating: &companionv1.ResultRating{Instructions: proto.String(strings.Repeat("x", 1001))}}},
		"rating mode": {Surveys: &companionv1.Surveys{ResultRating: &companionv1.ResultRating{Mode: 9}}},
		"long text":   {Surveys: &companionv1.Surveys{Questions: []*companionv1.SurveyQuestion{{Key: "a", Text: strings.Repeat("x", 201), Type: 1}}}},
	}
	for name, c := range bad {
		if Validate(c) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEffective(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	c := &companionv1.CompanionConfig{Surveys: &companionv1.Surveys{Campaigns: []*companionv1.Campaign{
		{Id: "all", Enabled: true},
		{Id: "off"},
		{Id: "v2", Enabled: true, ServerVersions: []string{"2.*"}},
		{Id: "exact", Enabled: true, ServerVersions: []string{"1.4.0"}},
		{Id: "ended", Enabled: true, EndTime: timestamppb.New(now.Add(-time.Minute))},
		{Id: "later", Enabled: true, StartTime: timestamppb.New(now.Add(time.Hour))},
	}}}
	got := Effective(c, "1.4.0", now)
	var ids []string
	for _, cp := range got.GetSurveys().GetCampaigns() {
		ids = append(ids, cp.GetId())
	}
	if strings.Join(ids, ",") != "all,exact,later" {
		t.Fatalf("campaigns = %v", ids)
	}
	if len(c.GetSurveys().GetCampaigns()) != 6 {
		t.Fatal("input modified")
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	on := true
	c := &companionv1.CompanionConfig{Collection: &companionv1.Collection{Identities: &on}, Surveys: &companionv1.Surveys{FeedbackTool: true}}
	b, err := Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Unmarshal(append(b[:len(b)-1], []byte(`,"future_field":1}`)...))
	if err != nil {
		t.Fatal(err)
	}
	if !back.GetCollection().GetIdentities() || !back.GetSurveys().GetFeedbackTool() {
		t.Fatalf("round trip lost fields: %s", b)
	}
}
