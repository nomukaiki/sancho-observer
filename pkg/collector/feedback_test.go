package collector

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
)

func TestToFeedbackRow(t *testing.T) {
	now := time.Now()
	ev := uuid.NewString()
	f := &collectorv1.Feedback{
		FeedbackId:   uuid.NewString(),
		TimeUnixNano: uint64(now.Add(-time.Minute).UnixNano()),
		EventId:      ev,
		Target:       "search",
		Rating:       collectorv1.FeedbackRating_FEEDBACK_RATING_NEGATIVE,
		Reason:       "  " + strings.Repeat("é", 1000) + "  ",
		Attributes:   map[string]string{"source": "ui"},
	}
	r, err := ToFeedbackRow(f, now)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rating != RatingNegative || r.EventID.String() != ev || r.Target != "search" || r.Attributes["source"] != "ui" {
		t.Fatalf("unexpected row: %+v", r)
	}
	if len(r.Reason) > maxErrorLen || !strings.HasPrefix(r.Reason, "é") {
		t.Fatalf("reason not trimmed/truncated: %d bytes", len(r.Reason))
	}

	// Unlinked feedback with no time gets "now".
	r, err = ToFeedbackRow(&collectorv1.Feedback{FeedbackId: uuid.NewString(), Rating: collectorv1.FeedbackRating_FEEDBACK_RATING_POSITIVE}, now)
	if err != nil || r.EventID != uuid.Nil || r.Rating != RatingPositive || !r.Timestamp.Equal(now.UTC()) {
		t.Fatalf("unlinked: %+v %v", r, err)
	}

	bad := map[string]*collectorv1.Feedback{
		"no id":       {Rating: collectorv1.FeedbackRating_FEEDBACK_RATING_POSITIVE},
		"no rating":   {FeedbackId: uuid.NewString()}, // and no outcome or answers
		"bad event":   {FeedbackId: uuid.NewString(), Rating: collectorv1.FeedbackRating_FEEDBACK_RATING_POSITIVE, EventId: "nope"},
		"too old":     {FeedbackId: uuid.NewString(), Rating: collectorv1.FeedbackRating_FEEDBACK_RATING_POSITIVE, TimeUnixNano: uint64(now.Add(-8 * 24 * time.Hour).UnixNano())},
		"from future": {FeedbackId: uuid.NewString(), Rating: collectorv1.FeedbackRating_FEEDBACK_RATING_POSITIVE, TimeUnixNano: uint64(now.Add(2 * time.Hour).UnixNano())},
	}
	for name, f := range bad {
		if _, err := ToFeedbackRow(f, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestToRowCapabilities(t *testing.T) {
	now := time.Now()
	e := validEvent(now)
	e.ClientCapabilities = []string{"sampling", "elicitation", "sampling"}
	r, err := ToRow(e, now)
	if err != nil {
		t.Fatal(err)
	}
	if !r.ClientCapabilitiesKnown || !slices.Equal(r.ClientCapabilities, []string{"elicitation", "elicitation.form", "sampling"}) {
		t.Fatalf("capabilities: %q %v", r.ClientCapabilities, r.ClientCapabilitiesKnown)
	}
	r, _ = ToRow(validEvent(now), now)
	if r.ClientCapabilitiesKnown || len(r.ClientCapabilities) != 0 {
		t.Fatalf("unknown capabilities: %q %v", r.ClientCapabilities, r.ClientCapabilitiesKnown)
	}
}
