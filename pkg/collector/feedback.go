package collector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
)

// MaxFeedbackPerBatch bounds ExportFeedbackRequest.feedback.
const MaxFeedbackPerBatch = 1000

const insertFeedback = `INSERT INTO feedback (
	server_id, feedback_id, timestamp, event_id, jsonrpc_request_id, session_key, target, rating, reason,
	attributes, sdk_name, sdk_version, server_version, instance_id, retention_days,
	source, outcome, campaign_id, answer_keys, answer_choices, answer_texts, used_instead,
	catalog_hash, tool_hash, client_name, client_version)`

// Feedback ratings as stored.
const (
	RatingPositive = "positive"
	RatingNegative = "negative"
)

// FeedbackRow is one feedback item ready for insertion into ClickHouse (ADR 0015).
type FeedbackRow struct {
	FeedbackID       uuid.UUID
	Timestamp        time.Time
	EventID          uuid.UUID // uuid.Nil when not linked to an event
	JSONRPCRequestID string
	SessionKey       string
	Target           string
	Rating           string
	Reason           string
	Attributes       map[string]string

	// Agent survey fields (ADR 0016).
	Source        string
	Outcome       string
	CampaignID    string
	AnswerKeys    []string
	AnswerChoices []string
	AnswerTexts   []string
	UsedInstead   []string
	CatalogHash   string
	ToolHash      string
	ClientName    string
	ClientVersion string
}

// ToFeedbackRow validates and normalizes one feedback item. Oversize fields are truncated.
func ToFeedbackRow(f *collectorv1.Feedback, now time.Time) (FeedbackRow, error) {
	id, err := uuid.Parse(f.GetFeedbackId())
	if err != nil {
		return FeedbackRow{}, errors.New("feedback_id must be a UUID")
	}
	outcome := outcomeNames[f.GetOutcome()]
	var rating string
	switch f.GetRating() {
	case collectorv1.FeedbackRating_FEEDBACK_RATING_POSITIVE:
		rating = RatingPositive
	case collectorv1.FeedbackRating_FEEDBACK_RATING_NEGATIVE:
		rating = RatingNegative
	default:
		rating = outcomeRating[f.GetOutcome()]
		if outcome == "" && len(f.GetAnswers()) == 0 {
			return FeedbackRow{}, errors.New("rating, outcome or answers are required")
		}
	}
	ts := now.UTC()
	if f.GetTimeUnixNano() != 0 {
		ts = time.Unix(0, int64(f.GetTimeUnixNano())).UTC()
	}
	if ts.Before(now.Add(-maxPast)) || ts.After(now.Add(maxFuture)) {
		return FeedbackRow{}, errors.New("time out of accepted range")
	}
	r := FeedbackRow{
		FeedbackID:       id,
		Timestamp:        ts,
		JSONRPCRequestID: trunc(f.GetJsonrpcRequestId(), maxShortLen),
		SessionKey:       trunc(f.GetSessionKey(), maxShortLen),
		Target:           trunc(f.GetTarget(), maxTargetLen),
		Rating:           rating,
		Reason:           trunc(strings.TrimSpace(f.GetReason()), maxErrorLen),
		Attributes:       Attributes(f.GetAttributes()),
		Source:           sourceNames[f.GetSource()],
		Outcome:          outcome,
		CampaignID:       trunc(f.GetCampaignId(), 64),
		CatalogHash:      trunc(f.GetCatalogHash(), 128),
		ToolHash:         trunc(f.GetToolHash(), 128),
		ClientName:       trunc(f.GetClient().GetName(), maxShortLen),
		ClientVersion:    trunc(f.GetClient().GetVersion(), maxShortLen),
	}
	if r.Source != SourceSDKAPI {
		r.Reason = RedactText(r.Reason)
	}
	if err := r.addAnswers(f.GetAnswers()); err != nil {
		return FeedbackRow{}, err
	}
	if ev := f.GetEventId(); ev != "" {
		if r.EventID, err = uuid.Parse(ev); err != nil {
			return FeedbackRow{}, fmt.Errorf("event_id must be a UUID")
		}
	}
	return r, nil
}

// ExportFeedback stores outcome feedback reported by the MCP server author's code. The
// server is taken from the token; event_id is stored as given and only ever joined with
// the same server's events.
func (s *Service) ExportFeedback(ctx context.Context, req *connect.Request[collectorv1.ExportFeedbackRequest]) (*connect.Response[collectorv1.ExportFeedbackResponse], error) {
	ident, err := s.identify(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	sid, _ := uuid.Parse(ident.ServerID)
	msg := req.Msg
	if len(msg.GetFeedback()) > MaxFeedbackPerBatch {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many feedback items in batch (max 1000)"))
	}
	now := time.Now()
	res := &collectorv1.ExportFeedbackResponse{}
	rows := make([]FeedbackRow, 0, len(msg.GetFeedback()))
	for _, f := range msg.GetFeedback() {
		r, err := ToFeedbackRow(f, now)
		if err != nil {
			res.RejectedFeedback = append(res.RejectedFeedback, &collectorv1.RejectedEvent{EventId: f.GetFeedbackId(), Reason: err.Error()})
			continue
		}
		rows = append(rows, r)
	}
	if len(rows) > 0 {
		if err := s.writeFeedback(asyncInsert(ctx), sid, ident, msg.GetResource(), rows); err != nil {
			s.log.Error("insert feedback failed", "err", err, "server_id", ident.ServerID, "rows", len(rows))
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("storage unavailable, retry later"))
		}
	}
	res.AcceptedFeedback = uint32(len(rows))
	s.log.Debug("export feedback", "server_id", ident.ServerID, "accepted", len(rows), "rejected", len(res.RejectedFeedback))
	return connect.NewResponse(res), nil
}

func (s *Service) writeFeedback(ctx context.Context, serverID uuid.UUID, ident Identity, res *collectorv1.Resource, rows []FeedbackRow) error {
	batch, err := s.ch.PrepareBatch(ctx, insertFeedback)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := batch.Append(
			serverID, r.FeedbackID, r.Timestamp, r.EventID, r.JSONRPCRequestID, r.SessionKey, r.Target, r.Rating, r.Reason,
			r.Attributes, trunc(res.GetSdkName(), maxShortLen), trunc(res.GetSdkVersion(), maxShortLen),
			trunc(res.GetServerVersion(), maxShortLen), trunc(res.GetInstanceId(), maxShortLen), ident.EventRetentionDays,
			r.Source, r.Outcome, r.CampaignID, r.AnswerKeys, r.AnswerChoices, r.AnswerTexts, r.UsedInstead,
			r.CatalogHash, r.ToolHash, r.ClientName, r.ClientVersion,
		); err != nil {
			_ = batch.Abort()
			return err
		}
	}
	return batch.Send()
}
