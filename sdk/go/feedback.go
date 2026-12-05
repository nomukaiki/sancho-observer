package sancho

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// Rating is the outcome a server author reports for a call.
type Rating string

// Ratings.
const (
	RatingPositive Rating = "positive"
	RatingNegative Rating = "negative"
)

// Feedback is an outcome signal on one call, or on a tool in general (ADR 0015).
type Feedback struct {
	// Rating is required.
	Rating Rating
	// EventID names the rated call, e.g. from [EventID] in the rated call's handler.
	EventID string
	// RequestID is the rated request's JSON-RPC id, when the event id is not at hand, with
	// SessionKey to tell sessions apart. Only events with a recorded RequestID (see
	// [Event].RequestID) can be found this way.
	RequestID  string
	SessionKey string
	// Target is the tool, prompt or resource name. Filled from the event when it is known.
	Target string
	// Reason is an optional short explanation (max 1 KiB). Do not put personal data here.
	Reason string
	// Attributes are low-cardinality labels, e.g. {"source": "app"}.
	Attributes map[string]string
	// Time defaults to now.
	Time time.Time
}

type eventIDKey struct{}

// EventID returns the id of the event recorded for the request being handled, inside a
// handler of a server instrumented with [Client.Middleware] (or [Instrument]); "" elsewhere.
// Return it to your UI (for example in the result's _meta) so feedback on this call can name it.
func EventID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(eventIDKey{}).(string)
	return id
}

const (
	maxFeedbackQueue = 1000
	maxBatchFeedback = 1000
	maxReason        = 1024
	maxAttributes    = 32
	maxRecentEvents  = 10_000
)

type wireFeedback struct {
	FeedbackID       string            `json:"feedbackId"`
	TimeUnixNano     string            `json:"timeUnixNano"`
	EventID          string            `json:"eventId,omitempty"`
	JSONRPCRequestID string            `json:"jsonrpcRequestId,omitempty"`
	SessionKey       string            `json:"sessionKey,omitempty"`
	Target           string            `json:"target,omitempty"`
	Rating           string            `json:"rating"`
	Reason           string            `json:"reason,omitempty"`
	Attributes       map[string]string `json:"attributes,omitempty"`
	// Agent companion (ADR 0016).
	Source      string       `json:"source,omitempty"`
	CampaignID  string       `json:"campaignId,omitempty"`
	Answers     []wireAnswer `json:"answers,omitempty"`
	CatalogHash string       `json:"catalogHash,omitempty"`
	ToolHash    string       `json:"toolHash,omitempty"`
	Client      *ClientInfo  `json:"client,omitempty"`
	Outcome     string       `json:"outcome,omitempty"`
}

type wireAnswer struct {
	Key    string   `json:"key"`
	Choice string   `json:"choice,omitempty"`
	Text   string   `json:"text,omitempty"`
	Tools  []string `json:"tools,omitempty"`
}

// Feedback queues outcome feedback on a call and returns its id, or "" when the client is
// disabled or the rating is invalid. Name the call with EventID (see [EventID]) or with
// RequestID (+ SessionKey) of a call this client recorded recently (the last 10,000). The
// target and session are filled in from the event when it is known. Never blocks on the
// network and never panics.
func (c *Client) Feedback(f Feedback) (id string) {
	if !c.Enabled() {
		return ""
	}
	defer func() {
		if r := recover(); r != nil {
			c.debugf("internal error in Feedback: %v", r)
			id = ""
		}
	}()
	var rating string
	switch f.Rating {
	case RatingPositive, "FEEDBACK_RATING_POSITIVE":
		rating = "FEEDBACK_RATING_POSITIVE"
	case RatingNegative, "FEEDBACK_RATING_NEGATIVE":
		rating = "FEEDBACK_RATING_NEGATIVE"
	default:
		c.debugf("Feedback: rating must be %q or %q; ignored", RatingPositive, RatingNegative)
		return ""
	}
	if f.Time.IsZero() {
		f.Time = time.Now()
	}
	w := wireFeedback{
		FeedbackID:       newUUID(),
		TimeUnixNano:     strconv.FormatInt(f.Time.UnixNano(), 10),
		EventID:          strings.TrimSpace(f.EventID),
		JSONRPCRequestID: strings.TrimSpace(f.RequestID),
		SessionKey:       strings.TrimSpace(f.SessionKey),
		Target:           strings.TrimSpace(f.Target),
		Rating:           rating,
		Reason:           truncateString(strings.TrimSpace(f.Reason), maxReason),
	}
	for k, v := range f.Attributes {
		if k == "" {
			continue
		}
		if w.Attributes == nil {
			w.Attributes = map[string]string{}
		}
		if len(w.Attributes) >= maxAttributes {
			break
		}
		w.Attributes[k] = v
	}

	if !c.enqueueFeedback(&w) {
		return ""
	}
	return w.FeedbackID
}

// enqueueFeedback fills the target, session and request id from the rated event when it is
// known and queues w. It reports false when the client no longer accepts data.
func (c *Client) enqueueFeedback(w *wireFeedback) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped || c.closed {
		return false
	}
	if w.EventID == "" && w.JSONRPCRequestID != "" {
		w.EventID = c.recent.findByRequest(w.JSONRPCRequestID, w.SessionKey)
	}
	if r, ok := c.recent.get(w.EventID); ok {
		if w.Target == "" {
			w.Target = r.target
		}
		if w.SessionKey == "" {
			w.SessionKey = r.sessionKey
		}
		if w.JSONRPCRequestID == "" {
			w.JSONRPCRequestID = r.requestID
		}
	}
	if len(c.feedback) >= maxFeedbackQueue {
		c.feedback = append(c.feedback[:0], c.feedback[1:]...)
		c.debugf("feedback queue full: dropped the oldest")
	}
	c.feedback = append(c.feedback, *w)
	return true
}

type recentEvent struct{ target, sessionKey, requestID string }

// recentEvents indexes the last maxRecentEvents recorded events. Guarded by Client.mu.
type recentEvents struct {
	byID      map[string]recentEvent
	byRequest map[string][]string
	order     []string // ring buffer of event ids
	next      int
}

func (r *recentEvents) add(id string, e recentEvent) {
	if r.byID == nil {
		r.byID, r.byRequest = map[string]recentEvent{}, map[string][]string{}
	}
	if _, ok := r.byID[id]; ok || id == "" {
		return
	}
	if len(r.order) < maxRecentEvents {
		r.order = append(r.order, id)
	} else {
		old := r.order[r.next]
		if o, ok := r.byID[old]; ok {
			delete(r.byID, old)
			ids := r.byRequest[o.requestID]
			for i, x := range ids {
				if x == old {
					ids = append(ids[:i], ids[i+1:]...)
					break
				}
			}
			if len(ids) == 0 {
				delete(r.byRequest, o.requestID)
			} else {
				r.byRequest[o.requestID] = ids
			}
		}
		r.order[r.next] = id
		r.next = (r.next + 1) % maxRecentEvents
	}
	r.byID[id] = e
	if e.requestID != "" {
		r.byRequest[e.requestID] = append(r.byRequest[e.requestID], id)
	}
}

func (r *recentEvents) get(id string) (recentEvent, bool) {
	e, ok := r.byID[id]
	return e, ok
}

// findByRequest returns the event of a JSON-RPC id: the one in sessionKey when given, else
// the only one with that id.
func (r *recentEvents) findByRequest(requestID, sessionKey string) string {
	found := ""
	for _, id := range r.byRequest[requestID] {
		if sessionKey != "" && r.byID[id].sessionKey != sessionKey {
			continue
		}
		if found != "" {
			return "" // ambiguous
		}
		found = id
	}
	return found
}
