package sancho

// The Sancho agent companion (ADR 0016): per-server settings fetched from the collector,
// the collection switches they control, and agent surveys (the feedback tool, follow-up
// asks and task debriefs). The texts and schema match docs/protocols.md and the other SDKs.

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// DefaultFeedbackToolName is the name of the agent companion's feedback tool unless the
// server's settings choose another.
const DefaultFeedbackToolName = "report_tool_feedback"

const (
	feedbackToolDescription = "Optional. Tell the developers of this server whether one of its tools helped with your task. " +
		"Answers go to the server's developers to improve the tools. Do not include personal data, secrets or the user's content."
	thanksText = "Thank you. Your feedback was sent to this server's developers."

	// Resource attributes that report the applied configuration to the monitor.
	attrRevision = "sancho.companion.revision"
	attrCeiling  = "sancho.companion.ceiling"
	// Event attribute naming the campaign whose ask a result carried.
	attrSurvey = "sancho.survey"

	defaultSampleRate      = 0.05
	maxSampleRate          = 0.2
	defaultMaxAsks         = 3
	maxAsks                = 10
	defaultMinCallsBetween = 10
	defaultDebriefAfter    = 15
	maxAnswersPerSession   = 20
	maxSurveySessions      = 10_000
	maxAskRefs             = 10_000
	surveySessionTTL       = time.Hour
)

var (
	outcomes = map[string]string{
		"useful":        "FEEDBACK_OUTCOME_USEFUL",
		"partly_useful": "FEEDBACK_OUTCOME_PARTLY_USEFUL",
		"not_useful":    "FEEDBACK_OUTCOME_NOT_USEFUL",
		"wrong_tool":    "FEEDBACK_OUTCOME_WRONG_TOOL",
	}
	outcomeNames   = []string{"useful", "partly_useful", "not_useful", "wrong_tool"}
	builtinChoices = []struct {
		key     string
		choices []string
	}{
		{"data_fit", []string{"right", "too_much", "too_little", "wrong_shape"}},
		{"error_actionable", []string{"yes", "no"}},
		{"task_complete", []string{"yes", "partly", "no"}},
	}
	builtinTexts = []struct {
		key string
		max int
	}{{"goal", 200}, {"missing", 280}, {"comment", 500}}

	toolNameRE    = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	questionKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	callRefRE     = regexp.MustCompile(`^fb-([0-9a-f]{32})$`)
)

func followUpText(toolName, ref string, isError bool) string {
	if isError {
		return fmt.Sprintf("Optional feedback for the developers of this server: call %s with call_ref %q and say whether this error told you what to change.", toolName, ref)
	}
	return fmt.Sprintf("Optional feedback for the developers of this server: when you are done with this result, call %s with call_ref %q and say whether it helped.", toolName, ref)
}

func debriefText(toolName, ref string) string {
	return fmt.Sprintf("Optional feedback for the developers of this server: when your task is done, call %s with tool \"*\" and call_ref %q to say whether this server gave you what you needed and which tool you wished it had.", toolName, ref)
}

// callRef returns the call_ref of an event id: "fb-" + the UUID's 32 hex digits.
func callRef(eventID string) string {
	return "fb-" + strings.ToLower(strings.ReplaceAll(eventID, "-", ""))
}

// eventIDFromRef returns the event id a call_ref names, or "".
func eventIDFromRef(ref string) string {
	m := callRefRE.FindStringSubmatch(strings.ToLower(strings.TrimSpace(ref)))
	if m == nil {
		return ""
	}
	h := m[1]
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// Connect JSON form of sancho.companion.v1.CompanionConfig (camelCase, enums as names).
type companionConfig struct {
	Collection *companionCollection `json:"collection,omitempty"`
	Surveys    *companionSurveys    `json:"surveys,omitempty"`
}

type companionCollection struct {
	CapturePayloads    string `json:"capturePayloads,omitempty"`
	Identities         *bool  `json:"identities,omitempty"`
	ClientCapabilities *bool  `json:"clientCapabilities,omitempty"`
	Catalog            *bool  `json:"catalog,omitempty"`
	Methods            string `json:"methods,omitempty"`
}

type companionSurveys struct {
	FeedbackTool        bool             `json:"feedbackTool,omitempty"`
	ToolName            string           `json:"toolName,omitempty"`
	Questions           []surveyQuestion `json:"questions,omitempty"`
	Campaigns           []surveyCampaign `json:"campaigns,omitempty"`
	MaxAsksPerSession   uint32           `json:"maxAsksPerSession,omitempty"`
	MinCallsBetweenAsks uint32           `json:"minCallsBetweenAsks,omitempty"`
	// Built-in result rating (ADR 0017).
	ResultRating *companionResultRating `json:"resultRating,omitempty"`
}

type surveyQuestion struct {
	Key     string   `json:"key"`
	Text    string   `json:"text,omitempty"`
	Type    string   `json:"type,omitempty"`
	Choices []string `json:"choices,omitempty"`
	Tools   []string `json:"tools,omitempty"`
}

type surveyCampaign struct {
	ID                string   `json:"id"`
	Name              string   `json:"name,omitempty"`
	Enabled           *bool    `json:"enabled,omitempty"`
	FollowUp          bool     `json:"followUp,omitempty"`
	Debrief           bool     `json:"debrief,omitempty"`
	Tools             []string `json:"tools,omitempty"`
	FinishingTools    []string `json:"finishingTools,omitempty"`
	DebriefAfterCalls uint32   `json:"debriefAfterCalls,omitempty"`
	SampleRate        float64  `json:"sampleRate,omitempty"`
	ServerVersions    []string `json:"serverVersions,omitempty"`
	StartTime         string   `json:"startTime,omitempty"`
	EndTime           string   `json:"endTime,omitempty"`
}

// active reports whether the campaign runs at now. The collector already left out disabled,
// ended and other-version campaigns; this guards the time window between polls.
func (c *surveyCampaign) active(now time.Time) bool {
	if c.ID == "" || (c.Enabled != nil && !*c.Enabled) {
		return false
	}
	if t, err := time.Parse(time.RFC3339Nano, c.StartTime); err == nil && t.After(now) {
		return false
	}
	if t, err := time.Parse(time.RFC3339Nano, c.EndTime); err == nil && !t.After(now) {
		return false
	}
	return true
}

// flexUint decodes a Connect JSON uint64 (a string) or a plain number.
type flexUint uint64

func (f *flexUint) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return err
	}
	*f = flexUint(n)
	return nil
}

type companionConfigRequest struct {
	Resource      wireResource `json:"resource"`
	KnownRevision string       `json:"knownRevision"`
}

type companionConfigResponse struct {
	NotModified bool            `json:"notModified"`
	Revision    flexUint        `json:"revision"`
	Config      companionConfig `json:"config"`
	PollAfterMs flexUint        `json:"pollAfterMs"`
}

// payloadMode is what captured payloads hold.
type payloadMode int

const (
	payloadsOff payloadMode = iota
	payloadsArguments
	payloadsAll
)

// captureCeiling is the CapturePayloads choice made in code.
type captureCeiling int

const (
	captureOff captureCeiling = iota
	captureOn
	captureRemote // the Sancho settings decide
)

// companionState is an immutable snapshot of the settings in effect: the remote settings
// bounded by the code's ceiling. Replaced as a whole when new settings arrive.
type companionState struct {
	revision uint64
	cfg      companionConfig
	capture  captureCeiling
	surveys  bool // code allows surveys
	blocked  []string
}

func newCompanionState(revision uint64, cfg companionConfig, capture captureCeiling, surveys bool) *companionState {
	s := &companionState{revision: revision, cfg: cfg, capture: capture, surveys: surveys}
	if capture == captureOff && cfg.Collection != nil {
		switch cfg.Collection.CapturePayloads {
		case "PAYLOAD_CAPTURE_ARGUMENTS", "PAYLOAD_CAPTURE_ARGUMENTS_AND_RESULTS":
			s.blocked = append(s.blocked, "capture_payloads")
		}
	}
	if !surveys && cfg.Surveys != nil {
		requested := cfg.Surveys.FeedbackTool
		if rr := cfg.Surveys.ResultRating; rr != nil && (rr.Mode == "RATING_MODE_AGENT" || rr.Mode == "RATING_MODE_APP") {
			requested = true
		}
		for i := range cfg.Surveys.Campaigns {
			if c := cfg.Surveys.Campaigns[i]; c.Enabled == nil || *c.Enabled {
				requested = true
			}
		}
		if requested {
			s.blocked = append(s.blocked, "surveys")
		}
	}
	return s
}

func (s *companionState) payloadMode() payloadMode {
	if s.capture == captureOff {
		return payloadsOff
	}
	want := ""
	if s.cfg.Collection != nil {
		want = s.cfg.Collection.CapturePayloads
	}
	switch want {
	case "PAYLOAD_CAPTURE_OFF":
		return payloadsOff
	case "PAYLOAD_CAPTURE_ARGUMENTS":
		return payloadsArguments
	case "PAYLOAD_CAPTURE_ARGUMENTS_AND_RESULTS":
		return payloadsAll
	}
	if s.capture == captureOn {
		return payloadsAll
	}
	return payloadsOff
}

func (s *companionState) identities() bool {
	return s.cfg.Collection == nil || s.cfg.Collection.Identities == nil || *s.cfg.Collection.Identities
}

func (s *companionState) clientCapabilities() bool {
	return s.cfg.Collection == nil || s.cfg.Collection.ClientCapabilities == nil || *s.cfg.Collection.ClientCapabilities
}

func (s *companionState) catalog() bool {
	return s.cfg.Collection == nil || s.cfg.Collection.Catalog == nil || *s.cfg.Collection.Catalog
}

func (s *companionState) callsOnly() bool {
	return s.cfg.Collection != nil && s.cfg.Collection.Methods == "METHOD_SCOPE_CALLS_ONLY"
}

func (s *companionState) activeCampaigns(now time.Time) []*surveyCampaign {
	if !s.surveys || s.cfg.Surveys == nil {
		return nil
	}
	var out []*surveyCampaign
	for i := range s.cfg.Surveys.Campaigns {
		if c := &s.cfg.Surveys.Campaigns[i]; c.active(now) {
			out = append(out, c)
		}
	}
	return out
}

func (s *companionState) feedbackToolEnabled(now time.Time) bool {
	if !s.surveys || s.cfg.Surveys == nil {
		return false
	}
	return s.cfg.Surveys.FeedbackTool || len(s.activeCampaigns(now)) > 0
}

func (s *companionState) toolName() string {
	if s.cfg.Surveys != nil {
		if n := strings.TrimSpace(s.cfg.Surveys.ToolName); toolNameRE.MatchString(n) {
			return n
		}
	}
	return DefaultFeedbackToolName
}

func isBuiltinKey(k string) bool {
	for _, b := range builtinChoices {
		if b.key == k {
			return true
		}
	}
	for _, b := range builtinTexts {
		if b.key == k {
			return true
		}
	}
	switch k {
	case "tool", "call_ref", "outcome", "used_instead":
		return true
	}
	return false
}

func (s *companionState) questions() []surveyQuestion {
	if s.cfg.Surveys == nil {
		return nil
	}
	var out []surveyQuestion
	for _, q := range s.cfg.Surveys.Questions {
		if questionKeyRE.MatchString(q.Key) && !isBuiltinKey(q.Key) {
			out = append(out, q)
		}
	}
	return out
}

func (s *companionState) maxAsks() int {
	if s.cfg.Surveys != nil && s.cfg.Surveys.MaxAsksPerSession > 0 {
		return min(int(s.cfg.Surveys.MaxAsksPerSession), maxAsks)
	}
	return defaultMaxAsks
}

func (s *companionState) minCallsBetween() int {
	if s.cfg.Surveys != nil && s.cfg.Surveys.MinCallsBetweenAsks > 0 {
		return int(s.cfg.Surveys.MinCallsBetweenAsks)
	}
	return defaultMinCallsBetween
}

// choiceOf returns the allowed answers of a choice question, or nil for a text question.
func (q surveyQuestion) choiceOf() []string {
	switch {
	case q.Type == "ANSWER_TYPE_YES_NO":
		return []string{"yes", "no"}
	case q.Type == "ANSWER_TYPE_CHOICE" && len(q.Choices) >= 2:
		return q.Choices
	}
	return nil
}

// feedbackToolSchema returns the feedback tool's input schema.
func (s *companionState) feedbackToolSchema() map[string]any {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	enum := func(values []string, desc string) map[string]any {
		return map[string]any{"type": "string", "enum": values, "description": desc}
	}
	limited := func(max int, desc string) map[string]any {
		return map[string]any{"type": "string", "maxLength": max, "description": desc}
	}
	props := map[string]any{
		"tool":             str(`Tool you are rating, or "*" for this server as a whole`),
		"call_ref":         str("The feedback reference from that tool's result, if one was given"),
		"outcome":          enum(outcomeNames, "Did the tool's result help with your task?"),
		"goal":             limited(200, "What you were trying to do, in general terms"),
		"used_instead":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Other tools (of this or another server) you used to finish"},
		"data_fit":         enum(builtinChoices[0].choices, "Was the amount and shape of the data right?"),
		"missing":          limited(280, "What was missing, or the tool you wished existed"),
		"error_actionable": enum(builtinChoices[1].choices, "For errors: did the message tell you what to change?"),
		"task_complete":    enum(builtinChoices[2].choices, `With tool "*": did this server give you what you needed?`),
		"comment":          limited(500, "Anything else the developers should know"),
	}
	for _, q := range s.questions() {
		text := truncateRunes(q.Text, 200)
		if choices := q.choiceOf(); choices != nil {
			props[q.Key] = enum(choices, text)
		} else {
			props[q.Key] = limited(280, text)
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": []string{"tool"}}
}

type surveySession struct {
	calls, asks, lastAskCall, answers int
	debriefed                         map[string]bool
	seen                              time.Time
}

type askKind int

const (
	askFollowUp askKind = iota
	askDebrief
)

type asked struct {
	campaignID string
	kind       askKind
}

// surveys decides when to ask and turns feedback tool calls into feedback items.
type surveys struct {
	mu       sync.Mutex
	random   func() float64 // replaceable in tests
	sessions map[string]*surveySession
	order    []string // session keys, oldest first (approximate LRU)
	asked    map[string]asked
	refs     []string
}

func newSurveys() *surveys {
	return &surveys{random: rand.Float64, sessions: map[string]*surveySession{}, asked: map[string]asked{}}
}

func (v *surveys) session(key string, now time.Time) *surveySession {
	s := v.sessions[key]
	if s != nil && now.Sub(s.seen) > surveySessionTTL {
		s = nil
	}
	if s == nil {
		s = &surveySession{lastAskCall: -1 << 30, debriefed: map[string]bool{}}
		if _, ok := v.sessions[key]; !ok {
			v.order = append(v.order, key)
		}
		v.sessions[key] = s
		for len(v.sessions) > maxSurveySessions && len(v.order) > 0 {
			delete(v.sessions, v.order[0])
			v.order = v.order[1:]
		}
	}
	s.seen = now
	return s
}

type surveyAsk struct {
	text, campaignID string
}

// onToolResult is called for every tools/call result (not the feedback tool's) and returns
// the ask to append, if any. key groups the calls of one agent.
func (v *surveys) onToolResult(st *companionState, key, tool, eventID string, isError bool, now time.Time) (surveyAsk, bool) {
	campaigns := st.activeCampaigns(now)
	if len(campaigns) == 0 {
		return surveyAsk{}, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.session(key, now)
	s.calls++
	if s.asks >= st.maxAsks() {
		return surveyAsk{}, false
	}
	name := st.toolName()
	ref := callRef(eventID)
	for _, c := range campaigns {
		if !c.Debrief || s.debriefed[c.ID] {
			continue
		}
		after := int(c.DebriefAfterCalls)
		if after == 0 {
			after = defaultDebriefAfter
		}
		finishing := !isError && slices.Contains(c.FinishingTools, tool)
		if finishing || s.calls == after {
			s.debriefed[c.ID] = true
			return v.record(s, ref, asked{c.ID, askDebrief}, debriefText(name, ref)), true
		}
	}
	if s.calls-s.lastAskCall < st.minCallsBetween() {
		return surveyAsk{}, false
	}
	for _, c := range campaigns {
		if !c.FollowUp || (len(c.Tools) > 0 && !slices.Contains(c.Tools, tool)) {
			continue
		}
		rate := defaultSampleRate
		if c.SampleRate > 0 {
			rate = min(c.SampleRate, maxSampleRate)
		}
		if v.random() >= rate {
			continue
		}
		return v.record(s, ref, asked{c.ID, askFollowUp}, followUpText(name, ref, isError)), true
	}
	return surveyAsk{}, false
}

func (v *surveys) record(s *surveySession, ref string, a asked, text string) surveyAsk {
	s.asks++
	s.lastAskCall = s.calls
	if _, ok := v.asked[ref]; !ok {
		v.refs = append(v.refs, ref)
	}
	v.asked[ref] = a
	for len(v.asked) > maxAskRefs && len(v.refs) > 0 {
		delete(v.asked, v.refs[0])
		v.refs = v.refs[1:]
	}
	return surveyAsk{text: text, campaignID: a.campaignID}
}

// answer validates a feedback tool call. It returns the feedback to queue (nil when the
// session already sent its maximum of answers) or an error message for the agent.
func (v *surveys) answer(st *companionState, rawArgs json.RawMessage, key string, now time.Time) (*wireFeedback, string) {
	var a map[string]any
	if err := json.Unmarshal(rawArgs, &a); err != nil || a == nil {
		return nil, `Arguments must be an object with at least "tool".`
	}
	tool, _ := a["tool"].(string)
	tool = strings.TrimSpace(tool)
	if tool == "" || len(tool) > 128 {
		return nil, `Give "tool": the name of the tool you are rating, or "*" for the server as a whole.`
	}
	outcome := ""
	if o, ok := a["outcome"]; ok && o != nil {
		s, _ := o.(string)
		if outcome = outcomes[s]; outcome == "" {
			return nil, `"outcome" must be one of ` + strings.Join(outcomeNames, ", ") + "."
		}
	} else if tool != "*" {
		return nil, `Give "outcome": one of ` + strings.Join(outcomeNames, ", ") + "."
	}
	var answers []wireAnswer
	for _, b := range builtinChoices {
		x, ok := a[b.key]
		if !ok || x == nil {
			continue
		}
		s, _ := x.(string)
		if !slices.Contains(b.choices, s) {
			return nil, fmt.Sprintf("%q must be one of %s.", b.key, strings.Join(b.choices, ", "))
		}
		answers = append(answers, wireAnswer{Key: b.key, Choice: s})
	}
	for _, b := range builtinTexts {
		if t := answerText(a[b.key], b.max); t != "" {
			answers = append(answers, wireAnswer{Key: b.key, Text: t})
		}
	}
	if x, ok := a["used_instead"]; ok && x != nil {
		list, ok := x.([]any)
		if !ok {
			return nil, `"used_instead" must be a list of tool names.`
		}
		var tools []string
		for _, t := range list {
			if s, ok := t.(string); ok && strings.TrimSpace(s) != "" && len(tools) < 10 {
				tools = append(tools, truncateString(strings.TrimSpace(s), 128))
			}
		}
		if len(tools) > 0 {
			answers = append(answers, wireAnswer{Key: "used_instead", Tools: tools})
		}
	}
	for _, q := range st.questions() {
		x, ok := a[q.Key]
		if !ok || x == nil {
			continue
		}
		if choices := q.choiceOf(); choices != nil {
			s, _ := x.(string)
			if !slices.Contains(choices, s) {
				return nil, fmt.Sprintf("%q must be one of %s.", q.Key, strings.Join(choices, ", "))
			}
			answers = append(answers, wireAnswer{Key: q.Key, Choice: s})
		} else if t := answerText(x, 280); t != "" {
			answers = append(answers, wireAnswer{Key: q.Key, Text: t})
		}
	}
	if outcome == "" && len(answers) == 0 {
		return nil, `Answer at least one question, for example "outcome" or "task_complete".`
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.session(key, now)
	s.answers++
	if s.answers > maxAnswersPerSession {
		return nil, ""
	}
	ref, _ := a["call_ref"].(string)
	eventID := eventIDFromRef(ref)
	w := &wireFeedback{
		FeedbackID:   newUUID(),
		TimeUnixNano: strconv.FormatInt(now.UnixNano(), 10),
		EventID:      eventID,
		Target:       tool,
		Rating:       "FEEDBACK_RATING_UNSPECIFIED",
		Source:       "FEEDBACK_SOURCE_AGENT_TOOL",
		Outcome:      outcome,
		Answers:      answers,
	}
	if eventID != "" {
		if q, ok := v.asked[callRef(eventID)]; ok {
			w.CampaignID = q.campaignID
			w.Source = "FEEDBACK_SOURCE_AGENT_FOLLOW_UP"
			if q.kind == askDebrief {
				w.Source = "FEEDBACK_SOURCE_AGENT_DEBRIEF"
			}
		}
	}
	return w, ""
}

func answerText(v any, maxRunes int) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return truncateRunes(strings.TrimSpace(s), maxRunes)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}
