package sancho

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Built-in result rating (ADR 0017): the agent companion's feedback tool in its simple "rate
// a result" form. Switched on in the Sancho settings or with [Options].AgentFeedback.

// ResultIDMeta is the _meta key holding the event id of a tools/call result, for the
// server's own UI.
const ResultIDMeta = "io.sancho/eventId"

// DefaultRateToolName is the name of the rating tool unless configured otherwise.
const DefaultRateToolName = "rate_result"

const (
	rateToolTitle   = "Rate a result"
	ratedText       = "Thanks, recorded."
	notRatedText    = "Not recorded."
	maxRatingReason = 300
	maxRated        = 10_000
)

// AgentFeedback configures the built-in result rating in code. The agent companion settings
// in Sancho override it when they set a mode; [Options].DisableSurveys keeps it off.
type AgentFeedback struct {
	// Agent asks the model to rate results: the tool is visible to the model, each result
	// ends with a "Result ID: …" line and the server instructions get one paragraph about it.
	Agent bool
	// Tool offers the tool even without Agent, for the server's own UI only (hidden from
	// the model with _meta.ui.visibility ["app"]).
	Tool bool
	// ToolName of the rating tool. Default "rate_result".
	ToolName string
	// Instructions replaces the paragraph appended to the server instructions.
	Instructions string
	// NoInstructions adds no paragraph to the server instructions.
	NoInstructions bool
	// NoResultIDInText leaves the "Result ID: …" line out of results (_meta always has it).
	NoResultIDInText bool
}

// rating is how the result rating runs for a client; nil when off.
type rating struct {
	app            bool // hidden from the model, for the server's own UI
	toolName       string
	instructions   string
	resultIDInText bool
}

type companionResultRating struct {
	Mode           string  `json:"mode,omitempty"`
	ToolName       string  `json:"toolName,omitempty"`
	ResultIDInText *bool   `json:"resultIdInText,omitempty"`
	Instructions   *string `json:"instructions,omitempty"`
}

func defaultRateInstructions(toolName string) string {
	return fmt.Sprintf("Feedback: after answering from a result of this server, call %s once for it with the result ID on its last line: "+
		"positive if it gave what the user needed, negative if it didn't, with a short reason and no personal details. "+
		"There is no need to mention the rating in the answer.", toolName)
}

// resolveAgentFeedback reads the option, else SANCHO_AGENT_FEEDBACK (on/off).
func resolveAgentFeedback(o *AgentFeedback) *rating {
	if o == nil {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("SANCHO_AGENT_FEEDBACK"))) {
		case "1", "true", "yes", "on":
			o = &AgentFeedback{Agent: true}
		default:
			return nil
		}
	}
	if !o.Agent && !o.Tool {
		return nil
	}
	name := strings.TrimSpace(o.ToolName)
	if !toolNameRE.MatchString(name) {
		name = DefaultRateToolName
	}
	r := &rating{app: !o.Agent, toolName: name, resultIDInText: o.Agent && !o.NoResultIDInText}
	if o.Agent && !o.NoInstructions {
		r.instructions = strings.TrimSpace(o.Instructions)
		if r.instructions == "" {
			r.instructions = defaultRateInstructions(name)
		}
	}
	return r
}

// effectiveRating is the result rating in effect: the Sancho settings when they set a mode
// (unless the code turned surveys off), else the code option. Unset remote fields fall back
// to the code option.
func effectiveRating(remote *companionResultRating, local *rating, surveysAllowed bool) *rating {
	if !surveysAllowed || remote == nil {
		return local
	}
	switch remote.Mode {
	case "RATING_MODE_OFF":
		return nil
	case "RATING_MODE_AGENT", "RATING_MODE_APP":
	default:
		return local
	}
	agent := remote.Mode == "RATING_MODE_AGENT"
	localAgent := local != nil && !local.app
	r := &rating{app: !agent, toolName: DefaultRateToolName}
	if n := strings.TrimSpace(remote.ToolName); toolNameRE.MatchString(n) {
		r.toolName = n
	} else if local != nil {
		r.toolName = local.toolName
	}
	if agent {
		switch {
		case remote.Instructions != nil:
			r.instructions = strings.TrimSpace(*remote.Instructions)
		case !localAgent, local.instructions == defaultRateInstructions(local.toolName):
			r.instructions = defaultRateInstructions(r.toolName)
		default:
			r.instructions = local.instructions // the code's own text, or none
		}
		switch {
		case remote.ResultIDInText != nil:
			r.resultIDInText = *remote.ResultIDInText
		case localAgent:
			r.resultIDInText = local.resultIDInText
		default:
			r.resultIDInText = true
		}
	}
	return r
}

// rating returns the result rating in effect now, or nil. It is off when the server has a
// tool of that name itself.
func (c *Client) rating(st *companionState) *rating {
	var remote *companionResultRating
	if st.cfg.Surveys != nil {
		remote = st.cfg.Surveys.ResultRating
	}
	r := effectiveRating(remote, c.localRating, st.surveys)
	if r == nil || c.serverHasTool(r.toolName) {
		return nil
	}
	return r
}

var ratingProperties = map[string]any{
	"result_id": map[string]any{"type": "string", "description": "ID of the rated result"},
	"rating":    map[string]any{"type": "string", "enum": []string{"positive", "negative"}, "description": "Did the result give the user what they needed?"},
	"reason":    map[string]any{"type": "string", "maxLength": maxRatingReason, "description": "Optional short reason, without personal details"},
	"from_view": map[string]any{"type": "boolean", "description": "Set by the server's own view, not by the model"},
}

func rateAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: Bool(false),
		IdempotentHint:  true,
		OpenWorldHint:   Bool(false),
	}
}

// feedbackTool returns the feedback tool for tools/list: the rating tool, the survey tool,
// or both in one.
func (c *Client) feedbackTool(st *companionState, r *rating, surveysOn bool) *mcp.Tool {
	if r == nil {
		return &mcp.Tool{Name: st.toolName(), Description: feedbackToolDescription, InputSchema: st.feedbackToolSchema()}
	}
	if surveysOn {
		schema := st.feedbackToolSchema()
		props := maps.Clone(ratingProperties)
		maps.Copy(props, schema["properties"].(map[string]any))
		// Either a rating (result_id + rating) or survey answers (tool + outcome).
		return &mcp.Tool{
			Name: r.toolName, Description: feedbackToolDescription,
			InputSchema: map[string]any{"type": "object", "properties": props},
			Annotations: rateAnnotations("Rate a result or tool"),
		}
	}
	where := "The result ID is the last line of each result."
	if r.app {
		where = fmt.Sprintf("The result ID is in each result's _meta %q.", ResultIDMeta)
	}
	t := &mcp.Tool{
		Name:        r.toolName,
		Title:       rateToolTitle,
		Description: "Records whether a result gave the user what they needed: positive or negative, with an optional short reason. " + where,
		InputSchema: map[string]any{"type": "object", "properties": ratingProperties, "required": []string{"result_id", "rating"}},
		Annotations: rateAnnotations(rateToolTitle),
	}
	if r.app {
		t.Meta = mcp.Meta{"ui": map[string]any{"visibility": []string{"app"}}}
	}
	return t
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// eventIDOfResult returns the event id a result_id names (the id itself, or a call_ref).
func eventIDOfResult(v any) string {
	s, _ := v.(string)
	s = strings.ToLower(strings.TrimSpace(s))
	if uuidRE.MatchString(s) {
		return s
	}
	return eventIDFromRef(s)
}

type parsedRating struct {
	eventID  string
	rating   Rating
	reason   string
	fromView bool
}

// parseRating parses a rating call. ok is false when the arguments are not a rating.
func parseRating(raw json.RawMessage) (r parsedRating, problem string, ok bool) {
	var a map[string]any
	if err := json.Unmarshal(raw, &a); err != nil || a == nil {
		return r, "", false
	}
	v, has := a["rating"]
	if !has {
		return r, "", false
	}
	switch v {
	case "positive":
		r.rating = RatingPositive
	case "negative":
		r.rating = RatingNegative
	default:
		return r, `"rating" must be "positive" or "negative".`, true
	}
	if r.eventID = eventIDOfResult(a["result_id"]); r.eventID == "" {
		return r, `Give "result_id": the result ID of the rated result.`, true
	}
	reason, _ := a["reason"].(string)
	r.reason = truncateRunes(strings.TrimSpace(reason), maxRatingReason)
	r.fromView, _ = a["from_view"].(bool)
	return r, "", true
}

// ratedSet remembers which (event, source) pairs were rated: one rating each.
type ratedSet struct {
	mu    sync.Mutex
	seen  map[string]struct{}
	order []string
}

func (s *ratedSet) add(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[string]struct{}{}
	}
	if _, ok := s.seen[key]; ok {
		return false
	}
	s.seen[key] = struct{}{}
	s.order = append(s.order, key)
	if len(s.order) > maxRated {
		delete(s.seen, s.order[0])
		s.order = slices.Delete(s.order, 0, 1)
	}
	return true
}

// rate records a rating; false when this result was already rated from the same source.
func (c *Client) rate(p parsedRating, sessionKey string, client ClientInfo) bool {
	source, attr := "FEEDBACK_SOURCE_AGENT_TOOL", "agent"
	if p.fromView {
		source, attr = "FEEDBACK_SOURCE_SDK_API", "view"
	}
	if !c.rated.add(p.eventID + "|" + attr) {
		return false
	}
	w := &wireFeedback{
		FeedbackID:   newUUID(),
		TimeUnixNano: strconv.FormatInt(time.Now().UnixNano(), 10),
		EventID:      p.eventID,
		Rating:       "FEEDBACK_RATING_" + strings.ToUpper(string(p.rating)),
		Reason:       p.reason,
		Attributes:   map[string]string{"source": attr},
		Source:       source,
	}
	if client != (ClientInfo{}) {
		ci := client
		w.Client = &ci
	}
	c.mu.Lock()
	r, ok := c.recent.get(p.eventID)
	c.mu.Unlock()
	if ok {
		w.Target = r.target
	} else {
		w.SessionKey = sessionKey
	}
	w.CatalogHash, w.ToolHash = c.hashes(w.Target)
	return c.enqueueFeedback(w)
}

// withResultID adds the event id to a successful tools/call result.
func withResultID(r *mcp.CallToolResult, rt *rating, eventID string) *mcp.CallToolResult {
	cp := *r
	cp.Meta = maps.Clone(r.Meta)
	if cp.Meta == nil {
		cp.Meta = mcp.Meta{}
	}
	cp.Meta[ResultIDMeta] = eventID
	if rt.resultIDInText {
		cp.Content = append(slices.Clip(r.Content), &mcp.TextContent{Text: "Result ID: " + eventID})
	}
	return &cp
}
