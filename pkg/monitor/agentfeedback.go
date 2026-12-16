package monitor

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

// Agent survey answers (ADR 0016) are few compared to events (sampled, capped per session),
// so they are read once and aggregated in Go: grouping free text and per-version comparisons
// would be awkward in SQL.
const (
	maxAgentAnswersRead = 20000
	maxCounted          = 10
	maxComments         = 5
)

var agentSources = []string{"agent_tool", "agent_follow_up", "agent_debrief"}

type agentAnswer struct {
	id       string
	ts       time.Time
	tool     string
	outcome  string
	keys     []string
	choices  []string
	texts    []string
	used     []string
	version  string
	campaign string
	toolHash string
	client   string
}

func (a agentAnswer) answer(key string) (choice, text string, ok bool) {
	for i, k := range a.keys {
		if k == key {
			return a.choices[i], a.texts[i], true
		}
	}
	return "", "", false
}

type answerFilter struct {
	serverID string
	w        window
	version  string
	campaign string
	tools    []string
}

func readAgentAnswers(ctx context.Context, s *SignalsService, f answerFilter) ([]agentAnswer, error) {
	q := &where{}
	q.add("server_id = toUUID(?)", f.serverID)
	q.add("timestamp >= fromUnixTimestamp64Milli(?, 'UTC')", f.w.start.UnixMilli())
	q.add("timestamp <= fromUnixTimestamp64Milli(?, 'UTC')", f.w.end.UnixMilli())
	q.add("has(?, source)", agentSources)
	if f.version != "" {
		q.add("server_version = ?", f.version)
	}
	if f.campaign != "" {
		q.add("campaign_id = ?", f.campaign)
	}
	if len(f.tools) > 0 {
		q.add("has(?, target)", f.tools)
	}
	rows, err := s.ch.Query(ctx, fmt.Sprintf(`SELECT toString(feedback_id) AS s_id, timestamp, target, outcome, answer_keys, answer_choices,
			answer_texts, used_instead, server_version, campaign_id, tool_hash, client_name
		FROM feedback WHERE %s
		ORDER BY timestamp DESC, s_id LIMIT 1 BY s_id LIMIT %d`, q, maxAgentAnswersRead), q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []agentAnswer
	for rows.Next() {
		var a agentAnswer
		if err := rows.Scan(&a.id, &a.ts, &a.tool, &a.outcome, &a.keys, &a.choices, &a.texts, &a.used, &a.version, &a.campaign, &a.toolHash, &a.client); err != nil {
			return nil, err
		}
		if len(a.choices) != len(a.keys) || len(a.texts) != len(a.keys) {
			continue
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// counter counts values, keeping the first-seen spelling of free text grouped by normalizeText.
type counter struct {
	n       map[string]uint64
	display map[string]string
}

func newCounter() *counter { return &counter{n: map[string]uint64{}, display: map[string]string{}} }

func (c *counter) add(text string, normalize bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	k := text
	if normalize {
		k = normalizeText(text)
		if k == "" {
			return
		}
	}
	if _, ok := c.display[k]; !ok {
		c.display[k] = text
	}
	c.n[k]++
}

func (c *counter) top(limit int) []*monitorv1.CountedText {
	keys := make([]string, 0, len(c.n))
	for k := range c.n {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if c.n[keys[i]] != c.n[keys[j]] {
			return c.n[keys[i]] > c.n[keys[j]]
		}
		return keys[i] < keys[j]
	})
	if len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]*monitorv1.CountedText, len(keys))
	for i, k := range keys {
		out[i] = &monitorv1.CountedText{Text: c.display[k], Count: c.n[k]}
	}
	return out
}

func (c *counter) choices(order []string) []*monitorv1.ChoiceCount {
	var out []*monitorv1.ChoiceCount
	seen := map[string]bool{}
	for _, o := range order {
		if n := c.n[o]; n > 0 {
			out = append(out, &monitorv1.ChoiceCount{Choice: o, Count: n})
		}
		seen[o] = true
	}
	var rest []string
	for k := range c.n {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		out = append(out, &monitorv1.ChoiceCount{Choice: k, Count: c.n[k]})
	}
	return out
}

// normalizeText groups free text case-, punctuation- and whitespace-insensitively.
func normalizeText(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		default:
			space = true
		}
	}
	return b.String()
}

var (
	dataFitOrder         = []string{"right", "too_much", "too_little", "wrong_shape"}
	yesNoOrder           = []string{"yes", "no"}
	taskCompleteOrder    = []string{"yes", "partly", "no"}
	builtinAnswerKeys    = map[string]bool{"data_fit": true, "used_instead": true, "missing": true, "goal": true, "error_actionable": true, "task_complete": true, "comment": true}
	agentOutcomeIsUseful = map[string]bool{"useful": true}
	agentOutcomeIsBad    = map[string]bool{"not_useful": true, "wrong_tool": true}
)

type toolAgg struct {
	row                       *monitorv1.AgentFeedbackRow
	dataFit, errAct, taskDone *counter
	used, missing, goals      *counter
	custom                    map[string]*customAgg
	hashes                    map[string]bool
	outcomes                  uint64
}

type customAgg struct{ choices, texts *counter }

func newToolAgg(tool string) *toolAgg {
	return &toolAgg{
		row:     &monitorv1.AgentFeedbackRow{Tool: tool},
		dataFit: newCounter(), errAct: newCounter(), taskDone: newCounter(),
		used: newCounter(), missing: newCounter(), goals: newCounter(),
		custom: map[string]*customAgg{}, hashes: map[string]bool{},
	}
}

// add folds one answer in; answers arrive newest first, so comments are the most recent.
func (t *toolAgg) add(a agentAnswer) {
	r := t.row
	r.Answers++
	switch a.outcome {
	case "useful":
		r.Useful++
	case "partly_useful":
		r.PartlyUseful++
	case "not_useful":
		r.NotUseful++
	case "wrong_tool":
		r.WrongTool++
	}
	if a.outcome != "" {
		t.outcomes++
	}
	if a.toolHash != "" {
		t.hashes[a.toolHash] = true
	}
	for _, u := range a.used {
		t.used.add(u, false)
	}
	for i, k := range a.keys {
		choice, text := a.choices[i], a.texts[i]
		switch k {
		case "data_fit":
			t.dataFit.add(choice, false)
		case "error_actionable":
			t.errAct.add(choice, false)
		case "task_complete":
			t.taskDone.add(choice, false)
		case "missing":
			t.missing.add(text, true)
		case "goal":
			t.goals.add(text, true)
		case "comment":
			if text != "" && len(r.Comments) < maxComments {
				r.Comments = append(r.Comments, text)
			}
		case "used_instead":
		default:
			c := t.custom[k]
			if c == nil {
				c = &customAgg{choices: newCounter(), texts: newCounter()}
				t.custom[k] = c
			}
			c.choices.add(choice, false)
			c.texts.add(text, true)
		}
	}
}

func (t *toolAgg) finish() *monitorv1.AgentFeedbackRow {
	r := t.row
	if t.outcomes > 0 {
		r.UnhelpfulShare = float64(r.NotUseful+r.WrongTool) / float64(t.outcomes)
	}
	r.DataFit = t.dataFit.choices(dataFitOrder)
	r.ErrorActionable = t.errAct.choices(yesNoOrder)
	r.TaskComplete = t.taskDone.choices(taskCompleteOrder)
	r.UsedInstead = t.used.top(maxCounted)
	r.Missing = t.missing.top(maxCounted)
	r.Goals = t.goals.top(maxCounted)
	keys := make([]string, 0, len(t.custom))
	for k := range t.custom {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		c := t.custom[k]
		r.Custom = append(r.Custom, &monitorv1.CustomAnswerSummary{Key: k, Choices: c.choices.choices(nil), Texts: c.texts.top(maxCounted)})
	}
	r.Definitions = uint32(len(t.hashes))
	return r
}

type versionAgg struct {
	row                   *monitorv1.VersionFeedbackRow
	outcomes, useful, bad uint64
	fitAnswers, tooMuch   uint64
	first, last           time.Time
	hashes                map[string]bool
}

func (v *versionAgg) add(a agentAnswer) {
	v.row.Answers++
	if a.outcome != "" {
		v.outcomes++
		if agentOutcomeIsUseful[a.outcome] {
			v.useful++
		}
		if agentOutcomeIsBad[a.outcome] {
			v.bad++
		}
	}
	if c, _, ok := a.answer("data_fit"); ok && c != "" {
		v.fitAnswers++
		if c == "too_much" {
			v.tooMuch++
		}
	}
	if v.first.IsZero() || a.ts.Before(v.first) {
		v.first = a.ts
	}
	if a.ts.After(v.last) {
		v.last = a.ts
	}
	if a.toolHash != "" {
		v.hashes[a.toolHash] = true
	}
}

func (v *versionAgg) finish() *monitorv1.VersionFeedbackRow {
	r := v.row
	if v.outcomes > 0 {
		r.UsefulShare = float64(v.useful) / float64(v.outcomes)
		r.UnhelpfulShare = float64(v.bad) / float64(v.outcomes)
	}
	if v.fitAnswers > 0 {
		r.TooMuchShare = float64(v.tooMuch) / float64(v.fitAnswers)
	}
	r.FirstAnswer = timestamppb.New(v.first)
	r.LastAnswer = timestamppb.New(v.last)
	r.Definitions = uint32(len(v.hashes))
	return r
}

// aggregateAgentFeedback builds the per-tool, per-version and total rows.
func aggregateAgentFeedback(answers []agentAnswer) *monitorv1.GetAgentFeedbackResponse {
	total := newToolAgg("")
	tools := map[string]*toolAgg{}
	var toolOrder []string
	versions := map[[2]string]*versionAgg{}
	var versionKeys [][2]string
	for _, a := range answers {
		total.add(a)
		t := tools[a.tool]
		if t == nil {
			t = newToolAgg(a.tool)
			tools[a.tool] = t
			toolOrder = append(toolOrder, a.tool)
		}
		t.add(a)
		for _, k := range [][2]string{{a.version, ""}, {a.version, a.tool}} {
			v := versions[k]
			if v == nil {
				v = &versionAgg{row: &monitorv1.VersionFeedbackRow{ServerVersion: k[0], Tool: k[1]}, hashes: map[string]bool{}}
				versions[k] = v
				versionKeys = append(versionKeys, k)
			}
			v.add(a)
		}
	}
	res := &monitorv1.GetAgentFeedbackResponse{Total: total.finish()}
	res.Total.Definitions = 0 // hashes of different tools are not comparable
	for _, name := range toolOrder {
		res.Tools = append(res.Tools, tools[name].finish())
	}
	sort.SliceStable(res.Tools, func(i, j int) bool { return res.Tools[i].Answers > res.Tools[j].Answers })
	for _, k := range versionKeys {
		row := versions[k].finish()
		if k[1] == "" {
			row.Definitions = 0
		}
		res.Versions = append(res.Versions, row)
	}
	// Newest version first (by its latest answer), the version total before its tools.
	last := map[string]time.Time{}
	for _, r := range res.Versions {
		if r.Tool == "" {
			last[r.ServerVersion] = r.LastAnswer.AsTime()
		}
	}
	sort.SliceStable(res.Versions, func(i, j int) bool {
		a, b := res.Versions[i], res.Versions[j]
		if a.ServerVersion != b.ServerVersion {
			if !last[a.ServerVersion].Equal(last[b.ServerVersion]) {
				return last[a.ServerVersion].After(last[b.ServerVersion])
			}
			return a.ServerVersion > b.ServerVersion
		}
		if (a.Tool == "") != (b.Tool == "") {
			return a.Tool == ""
		}
		return a.Answers > b.Answers
	})
	return res
}

func (s *SignalsService) GetAgentFeedback(ctx context.Context, req *connect.Request[monitorv1.GetAgentFeedbackRequest]) (*connect.Response[monitorv1.GetAgentFeedbackResponse], error) {
	m := req.Msg
	w, err := resolveRange(m.GetRange(), s.now())
	if err != nil {
		return nil, err
	}
	if _, err := newWhere(m.GetServerId(), "timestamp", w, nil); err != nil {
		return nil, err
	}
	answers, err := readAgentAnswers(ctx, s, answerFilter{serverID: m.GetServerId(), w: w, version: m.GetServerVersion(), campaign: m.GetCampaignId(), tools: m.GetTools()})
	if err != nil {
		return nil, err
	}
	res := aggregateAgentFeedback(answers)
	if res.Campaigns, err = s.campaignStats(ctx, m.GetServerId(), w, m.GetServerVersion(), answers); err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// campaignStats compares the asks recorded on events (attribute sancho.survey) with the
// answers that name each campaign.
func (s *SignalsService) campaignStats(ctx context.Context, serverID string, w window, version string, answers []agentAnswer) ([]*monitorv1.CampaignStats, error) {
	q, err := newWhere(serverID, "timestamp", w, nil)
	if err != nil {
		return nil, err
	}
	q.add("attributes['sancho.survey'] != ''")
	if version != "" {
		q.add("server_version = ?", version)
	}
	rows, err := s.ch.Query(ctx, `SELECT attributes['sancho.survey'] AS s_campaign, count() AS s_asks FROM events WHERE `+q.String()+`
		GROUP BY s_campaign ORDER BY s_asks DESC LIMIT 50`, q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[string]*monitorv1.CampaignStats{}
	var out []*monitorv1.CampaignStats
	for rows.Next() {
		c := &monitorv1.CampaignStats{}
		if err := rows.Scan(&c.CampaignId, &c.Asks); err != nil {
			return nil, err
		}
		byID[c.CampaignId] = c
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, a := range answers {
		if a.campaign == "" {
			continue
		}
		c := byID[a.campaign]
		if c == nil {
			c = &monitorv1.CampaignStats{CampaignId: a.campaign}
			byID[a.campaign] = c
			out = append(out, c)
		}
		c.Answers++
	}
	for _, c := range out {
		if c.Asks > 0 {
			c.ResponseRate = min(float64(c.Answers)/float64(c.Asks), 1)
		}
	}
	return out, nil
}
