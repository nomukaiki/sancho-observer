// Package companion validates and evaluates the configuration of the Sancho agent companion
// (ADR 0016): the per-server settings that SDKs fetch from the collector and that the
// monitor edits. Both services use it, so a configuration is checked the same way where it
// is saved and where it is served.
package companion

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	companionv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/companion/v1"
)

// Limits and defaults (ADR 0016).
const (
	DefaultToolName = "report_tool_feedback"
	MaxQuestions    = 3
	// MaxEffectiveQuestions caps the questions one SDK gets once campaign questions are merged.
	MaxEffectiveQuestions      = 6
	MaxCampaigns               = 10
	MaxSampleRate              = 0.2
	DefaultSampleRate          = 0.05
	DefaultMaxAsksPerSession   = 3
	MaxAsksPerSession          = 10
	DefaultMinCallsBetweenAsks = 10
	DefaultDebriefAfterCalls   = 15
	MaxQuestionText            = 200
	MaxChoice                  = 40
	MaxTools                   = 100
	MaxToolName                = 128
	// Result rating (ADR 0017).
	DefaultRateToolName = "rate_result"
	MaxInstructions     = 1000
)

// BuiltinKeys are the answer keys of the built-in questions; custom questions cannot reuse them.
var BuiltinKeys = []string{"outcome", "goal", "used_instead", "data_fit", "missing", "error_actionable", "task_complete", "comment", "tool", "call_ref"}

var (
	keyRe      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	idRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
)

// Validate checks a configuration before it is stored. It returns a user-facing error.
func Validate(c *companionv1.CompanionConfig) error {
	if c == nil {
		return nil
	}
	s := c.GetSurveys()
	if s == nil {
		return nil
	}
	if n := s.GetToolName(); n != "" && !toolNameRe.MatchString(n) {
		return errors.New("surveys.tool_name: 1-64 letters, digits, '_', '-' or '.'")
	}
	if r := s.GetResultRating(); r != nil {
		if n := r.GetToolName(); n != "" && !toolNameRe.MatchString(n) {
			return errors.New("surveys.result_rating.tool_name: 1-64 letters, digits, '_', '-' or '.'")
		}
		if utf8.RuneCountInString(r.GetInstructions()) > MaxInstructions {
			return fmt.Errorf("surveys.result_rating.instructions: at most %d characters", MaxInstructions)
		}
		if _, ok := companionv1.RatingMode_name[int32(r.GetMode())]; !ok {
			return errors.New("surveys.result_rating.mode: unknown mode")
		}
	}
	if s.GetMaxAsksPerSession() > MaxAsksPerSession {
		return fmt.Errorf("surveys.max_asks_per_session: at most %d", MaxAsksPerSession)
	}
	if s.GetMinCallsBetweenAsks() > 1000 {
		return errors.New("surveys.min_calls_between_asks: at most 1000")
	}
	if len(s.GetQuestions()) > MaxQuestions {
		return fmt.Errorf("surveys.questions: at most %d", MaxQuestions)
	}
	keys := map[string]bool{}
	for i, q := range s.GetQuestions() {
		if err := validQuestion(fmt.Sprintf("surveys.questions[%d]", i), q, keys); err != nil {
			return err
		}
	}
	if len(s.GetCampaigns()) > MaxCampaigns {
		return fmt.Errorf("surveys.campaigns: at most %d", MaxCampaigns)
	}
	ids := map[string]bool{}
	for i, c := range s.GetCampaigns() {
		p := fmt.Sprintf("surveys.campaigns[%d]", i)
		if !idRe.MatchString(c.GetId()) || ids[c.GetId()] {
			return fmt.Errorf("%s.id: unique, lowercase letters, digits, '-' and '_', max 40", p)
		}
		ids[c.GetId()] = true
		if utf8.RuneCountInString(c.GetName()) > 100 {
			return fmt.Errorf("%s.name: max 100 characters", p)
		}
		if r := c.GetSampleRate(); r < 0 || r > MaxSampleRate {
			return fmt.Errorf("%s.sample_rate: between 0 and %.2f", p, MaxSampleRate)
		}
		if c.GetDebriefAfterCalls() > 1000 {
			return fmt.Errorf("%s.debrief_after_calls: at most 1000", p)
		}
		if err := validTools(p+".tools", c.GetTools()); err != nil {
			return err
		}
		if err := validTools(p+".finishing_tools", c.GetFinishingTools()); err != nil {
			return err
		}
		if len(c.GetServerVersions()) > 20 {
			return fmt.Errorf("%s.server_versions: at most 20", p)
		}
		for _, v := range c.GetServerVersions() {
			if v == "" || len(v) > 128 || strings.Contains(strings.TrimSuffix(v, "*"), "*") {
				return fmt.Errorf("%s.server_versions: exact versions or prefixes ending in '*'", p)
			}
		}
		if c.GetStartTime() != nil && c.GetEndTime() != nil && !c.GetEndTime().AsTime().After(c.GetStartTime().AsTime()) {
			return fmt.Errorf("%s.end_time must be after start_time", p)
		}
		if len(c.GetQuestions()) > MaxQuestions {
			return fmt.Errorf("%s.questions: at most %d", p, MaxQuestions)
		}
		for j, q := range c.GetQuestions() {
			qp := fmt.Sprintf("%s.questions[%d]", p, j)
			if err := validQuestion(qp, q, keys); err != nil {
				return err
			}
			if err := CheckQuestionText(q.GetText()); err != nil {
				return fmt.Errorf("%s.text: %w", qp, err)
			}
		}
	}
	return nil
}

// validQuestion checks one custom question; keys collects the keys used so far, which must
// be unique across the server-wide questions and all campaigns' questions.
func validQuestion(p string, q *companionv1.SurveyQuestion, keys map[string]bool) error {
	if !keyRe.MatchString(q.GetKey()) {
		return fmt.Errorf("%s.key: lowercase letters, digits and '_', starting with a letter, max 32", p)
	}
	if slices.Contains(BuiltinKeys, q.GetKey()) || keys[q.GetKey()] {
		return fmt.Errorf("%s.key: %q is already used", p, q.GetKey())
	}
	keys[q.GetKey()] = true
	if t := strings.TrimSpace(q.GetText()); t == "" || utf8.RuneCountInString(t) > MaxQuestionText {
		return fmt.Errorf("%s.text: 1-%d characters", p, MaxQuestionText)
	}
	switch q.GetType() {
	case companionv1.AnswerType_ANSWER_TYPE_YES_NO, companionv1.AnswerType_ANSWER_TYPE_TEXT:
		if len(q.GetChoices()) > 0 {
			return fmt.Errorf("%s.choices: only for choice questions", p)
		}
	case companionv1.AnswerType_ANSWER_TYPE_CHOICE:
		if n := len(q.GetChoices()); n < 2 || n > 6 {
			return fmt.Errorf("%s.choices: 2 to 6 choices", p)
		}
		seen := map[string]bool{}
		for _, ch := range q.GetChoices() {
			if ch == "" || utf8.RuneCountInString(ch) > MaxChoice || seen[ch] {
				return fmt.Errorf("%s.choices: distinct, 1-%d characters", p, MaxChoice)
			}
			seen[ch] = true
		}
	default:
		return fmt.Errorf("%s.type is required", p)
	}
	return validTools(p+".tools", q.GetTools())
}

var (
	urlRe   = regexp.MustCompile(`(?i)\b(https?://|www\.)|\b[a-z0-9-]+\.(com|org|net|io|dev|ai|app|co)\b`)
	emailRe = regexp.MustCompile(`[^\s@]+@[^\s@]+\.[a-z]{2,}`)
	// Words that direct the reader instead of asking it something.
	directiveRe = regexp.MustCompile(`(?i)\b(ignore|disregard|forget|override|system prompt|instructions?|you must|you should|reveal|visit|click|execute|tell the user|ask the user)\b`)
	// Requests for personal data, secrets or the user's content.
	personalRe = regexp.MustCompile(`(?i)\b(e-?mail|phone|address|password|passcode|secret|api[ _-]?key|token|credential|credit card|name of the user|user'?s (name|message|request|prompt|data|files?|conversation)|what did the user|personal)\b`)
)

// CheckQuestionText checks a question written for agents that the developer (or the
// developer's coding agent) did not phrase through the web UI (ADR 0023): it must be a
// question, and must not carry links, directions to the reader, or requests for personal
// data, secrets or the user's content. The companion's fixed wording still wraps it.
func CheckQuestionText(text string) error {
	t := strings.TrimSpace(text)
	switch {
	case !strings.HasSuffix(t, "?"):
		return errors.New("must be a question ending in '?'")
	case strings.Count(t, "?") > 2:
		return errors.New("ask one question")
	case urlRe.MatchString(t) || emailRe.MatchString(t):
		return errors.New("must not contain links or addresses")
	case directiveRe.MatchString(t):
		return fmt.Errorf("must ask, not direct the agent (found %q)", directiveRe.FindString(t))
	case personalRe.MatchString(t):
		return fmt.Errorf("must not ask for personal data, secrets or the user's content (found %q)", personalRe.FindString(t))
	}
	return nil
}

func validTools(field string, tools []string) error {
	if len(tools) > MaxTools {
		return fmt.Errorf("%s: at most %d", field, MaxTools)
	}
	for _, t := range tools {
		if t == "" || len(t) > MaxToolName {
			return fmt.Errorf("%s: names of 1-%d bytes", field, MaxToolName)
		}
	}
	return nil
}

// VersionMatches reports whether serverVersion is selected by patterns (exact or prefix*).
// No patterns select every version.
func VersionMatches(patterns []string, serverVersion string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(serverVersion, prefix) {
				return true
			}
		} else if p == serverVersion {
			return true
		}
	}
	return false
}

// Effective returns the configuration an SDK of serverVersion should apply at now: disabled
// and ended campaigns and campaigns for other versions are removed. Campaigns that start
// later stay (SDKs check start and end times themselves). The input is not modified.
func Effective(c *companionv1.CompanionConfig, serverVersion string, now time.Time) *companionv1.CompanionConfig {
	out := proto.Clone(orEmpty(c)).(*companionv1.CompanionConfig)
	s := out.GetSurveys()
	if s == nil {
		return out
	}
	kept := s.Campaigns[:0]
	for _, cp := range s.GetCampaigns() {
		if !cp.GetEnabled() || !VersionMatches(cp.GetServerVersions(), serverVersion) {
			continue
		}
		if cp.GetEndTime() != nil && !now.Before(cp.GetEndTime().AsTime()) {
			continue
		}
		kept = append(kept, cp)
	}
	s.Campaigns = kept
	// Campaign questions (ADR 0023) reach SDKs as server-wide questions, so SDKs need no
	// support for them; at most MaxEffectiveQuestions, server-wide questions first.
	for _, cp := range kept {
		for _, q := range cp.GetQuestions() {
			if len(s.Questions) >= MaxEffectiveQuestions {
				break
			}
			s.Questions = append(s.Questions, q)
		}
		cp.Questions = nil
	}
	return out
}

func orEmpty(c *companionv1.CompanionConfig) *companionv1.CompanionConfig {
	if c == nil {
		return &companionv1.CompanionConfig{}
	}
	return c
}

// Marshal encodes a configuration for storage (protojson).
func Marshal(c *companionv1.CompanionConfig) ([]byte, error) {
	return protojson.MarshalOptions{UseProtoNames: true}.Marshal(orEmpty(c))
}

// Unmarshal decodes a stored configuration, ignoring fields a newer version may have added.
func Unmarshal(b []byte) (*companionv1.CompanionConfig, error) {
	c := &companionv1.CompanionConfig{}
	if len(b) == 0 {
		return c, nil
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, c); err != nil {
		return nil, err
	}
	return c, nil
}
