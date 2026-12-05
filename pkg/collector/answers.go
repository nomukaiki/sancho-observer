package collector

import (
	"errors"
	"regexp"
	"strings"

	collectorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/collector/v1"
)

// Feedback sources as stored (ADR 0016).
const (
	SourceSDKAPI        = "sdk_api"
	SourceAgentTool     = "agent_tool"
	SourceAgentFollowUp = "agent_follow_up"
	SourceAgentDebrief  = "agent_debrief"
)

var sourceNames = map[collectorv1.FeedbackSource]string{
	collectorv1.FeedbackSource_FEEDBACK_SOURCE_UNSPECIFIED:     SourceSDKAPI,
	collectorv1.FeedbackSource_FEEDBACK_SOURCE_SDK_API:         SourceSDKAPI,
	collectorv1.FeedbackSource_FEEDBACK_SOURCE_AGENT_TOOL:      SourceAgentTool,
	collectorv1.FeedbackSource_FEEDBACK_SOURCE_AGENT_FOLLOW_UP: SourceAgentFollowUp,
	collectorv1.FeedbackSource_FEEDBACK_SOURCE_AGENT_DEBRIEF:   SourceAgentDebrief,
}

var outcomeNames = map[collectorv1.FeedbackOutcome]string{
	collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_USEFUL:        "useful",
	collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_PARTLY_USEFUL: "partly_useful",
	collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_NOT_USEFUL:    "not_useful",
	collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_WRONG_TOOL:    "wrong_tool",
}

var outcomeRating = map[collectorv1.FeedbackOutcome]string{
	collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_USEFUL:     RatingPositive,
	collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_NOT_USEFUL: RatingNegative,
	collectorv1.FeedbackOutcome_FEEDBACK_OUTCOME_WRONG_TOOL: RatingNegative,
}

const (
	maxAnswers      = 20
	maxAnswerKey    = 32
	maxAnswerChoice = 64
	maxAnswerText   = 500
	maxUsedInstead  = 10
)

var answerKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// addAnswers validates survey answers and stores them as parallel arrays. Free text is
// redacted: agents may copy user content into it despite the tool's instructions.
func (r *FeedbackRow) addAnswers(in []*collectorv1.FeedbackAnswer) error {
	if len(in) > maxAnswers {
		return errors.New("too many answers (max 20)")
	}
	seen := map[string]bool{}
	for _, a := range in {
		k := a.GetKey()
		if len(k) > maxAnswerKey || !answerKeyRe.MatchString(k) {
			return errors.New("answer key must be lowercase letters, digits and '_', max 32")
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		for _, t := range a.GetTools() {
			t = trunc(strings.TrimSpace(t), maxTargetLen)
			if t != "" && len(r.UsedInstead) < maxUsedInstead {
				r.UsedInstead = append(r.UsedInstead, t)
			}
		}
		r.AnswerKeys = append(r.AnswerKeys, k)
		r.AnswerChoices = append(r.AnswerChoices, trunc(strings.ToLower(strings.TrimSpace(a.GetChoice())), maxAnswerChoice))
		r.AnswerTexts = append(r.AnswerTexts, RedactText(trunc(strings.TrimSpace(a.GetText()), maxAnswerText)))
	}
	return nil
}

var (
	emailRe  = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	secretRe = regexp.MustCompile(`\b(?:(?:sk|pk|rk)[-_](?:live|test|ant|proj)?[-_]?|gh[pousr]_|xox[abpr]-|sancho_|AKIA|eyJ)[A-Za-z0-9_\-.]{12,}`)
	longRe   = regexp.MustCompile(`\b[A-Za-z0-9_\-]{32,}\b`)
	digitsRe = regexp.MustCompile(`\+?\d[\d \-]{10,}\d`)
)

// RedactText masks e-mail addresses, token-like strings and long digit sequences (phone and
// card numbers) in free text written by agents.
func RedactText(s string) string {
	if s == "" {
		return s
	}
	s = emailRe.ReplaceAllString(s, "[email]")
	s = secretRe.ReplaceAllString(s, "[secret]")
	// Long runs of letters and digits look like keys; long snake_case names do not.
	s = longRe.ReplaceAllStringFunc(s, func(m string) string {
		if strings.ContainsAny(m, "0123456789") && strings.IndexFunc(m, func(r rune) bool { return r >= 'A' && r <= 'z' }) >= 0 {
			return "[secret]"
		}
		return m
	})
	return digitsRe.ReplaceAllString(s, "[number]")
}
