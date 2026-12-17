# ADR 0023 — Improvement experiments: a closed loop for agents that build MCP servers

- Status: **Accepted** (sections 1–9 implemented)
- Date: 2026-12-16
- Builds on: ADR 0013 (tool usability), 0014 (session outcomes), 0016 (agent companion and
  surveys), 0017 (result rating)

## Context

Can a coding agent that develops an MCP server use the Sancho MCP server to improve that server
from what Sancho measures, and ask agents the questions it cares about most?

Most pieces existed. The improvement brief (`get_improvement_brief`, the `improve_mcp_server`
prompt) ranks problems from survey answers, usability flags and struggling sessions;
`update_companion_config` lets an agent start survey campaigns and add custom questions; every
answer carries `server_version`, `catalog_hash` and `tool_hash`; `compare_periods` and the
per-version views compare releases. An agent could run the loop by hand, but:

1. **Its questions were not its own.** Custom questions were three server-wide slots, separate
   from campaigns. A campaign had no questions and no purpose, and editing meant replacing the
   whole configuration by revision.
2. **No record of what was changed and why.** Sancho saw a new version string, not the intent.
3. **No verdict.** Comparisons were raw numbers: nothing said whether a difference was bigger
   than noise, whether there was enough data, or whether the change broke something else.
4. **No memory between iterations.** The next run of the agent did not see what was tried.
5. **No readiness signal.** After a release the agent had to guess when to look again.
6. **Trust.** Agent-written questions are text that other agents (the server's users) read,
   and any `servers:write` token could start surveys, with no owner switch.
7. **No measure of Sancho itself.** Nothing recorded whether the loop works: whether agents
   reach their objectives, whether they judge their own changes correctly, and whether Sancho's
   data helped.

## Decision

Add **experiments**: a hypothesis about one change, the questions and metrics that test it, a
verdict, and the agent's own assessment. Experiments run on ADR 0016 campaigns, so SDKs need no
change.

### 1. The experiment
Postgres `experiments` (migration 0009): the `ExperimentSpec` (title, hypothesis ≤ 500, 1–20
tools, a primary metric, up to 5 secondary metrics and 5 guardrails, up to 3 questions, campaign
settings, `min_answers` (30), `min_calls` (200), `max_days` (14, max 60)), `campaign_id`
(`exp-` + 12 hex digits), `baseline_version`, `candidate_version`, `change_summary`, `status`
(`draft` → `running` → `concluded` or `abandoned`), `outcome`, `measured_verdict`,
`conclusion_note`, `self_assessment`, `result_snapshot`, who created and started it (and
whether an agent created it through an OAuth client), and times.

Metrics come from a fixed list so each has one definition:
`useful_share`, `wrong_tool_share`, `data_fit_right_share`, `task_complete_share` and
`answer_share:<question_key>=<choice>` from survey answers on the experiment's tools;
`error_rate`, `invalid_params_rate`, `retry_rate` (ADR 0013) and `p95_latency` from calls.
Guardrails default to error rate, invalid params rate and p95 latency.

Limits: 3 running and 20 draft experiments per server.

### 2. How the companion runs it
Starting a draft appends a campaign (id `campaign_id`, name `Experiment: <title>`, follow-ups
on the experiment's tools at 10 % by default, ending after `max_days`) with the experiment's
questions to the server's companion configuration, in one transaction with a new revision, after
`companion.Validate` and `CompanionPolicy`. The campaign asks **every version**, so an experiment
started before the release collects baseline answers to the same questions. Concluding removes
the campaign.

`Campaign` gained `questions` (max 3; keys unique across server-wide and campaign questions).
`companion.Effective` merges the questions of the campaigns that apply to an SDK's version into
`surveys.questions` (server-wide first, at most 6) and clears them on the campaign, so SDKs that
predate this ADR ask them unchanged. The web UI shows experiment campaigns read-only with a link
to the Experiments tab.

Questions written outside the settings page (campaign questions) pass
`companion.CheckQuestionText`: a question ending in "?", no links or addresses, no directions to
the reader ("ignore", "instructions", "you must", …) and no requests for personal data, secrets
or the user's content. The companion's fixed wording still wraps them.

### 3. Verdict
`GetExperiment` returns a result for started experiments. The candidate is `candidate_version`
or, if unset, the first server version (other than the baseline) first seen after the
experiment was planned (`events_1m`); it is stored once found. Both sides read the experiment's
tools: the baseline from 14 days before the plan, the candidate from the plan, until now (or the
conclusion).

Per metric: values, sample sizes, and a call. Shares use Newcombe's hybrid score interval for the
difference of two proportions (95 %), which behaves at small samples and at 0 % / 100 %;
`better` or `worse` when the interval excludes 0. p95 latency is `worse` (`better`) when it rose
(fell) by more than 20 % and 50 ms. Below `min_answers` / `min_calls` on either side a metric is
`not_enough_data`.

The result is `ready` when the primary metric has enough data, or the campaign ended. Verdict:
`regressed` if the primary metric or any guardrail is worse; else `improved` if the primary is
better; `inconclusive` if it ended without enough data; else `no_change`. Warnings: no candidate
seen yet, a survey-only primary metric (agents answer politely), more than 60 % of the
candidate's answers from one client, a client mix that shifted by more than 25 points. When not
ready, `check_again_time` extrapolates the candidate's pace (between 1 hour and 7 days, not after
the campaign ends).

### 4. Sancho MCP tools, prompt and brief
`plan_experiment` (draft, preview of the added feedback tool properties and the follow-up ask,
baseline numbers, days-to-result estimate from the last 7 days of traffic), `start_experiment`,
`get_experiment_result`, `list_experiments`, `conclude_experiment`, `get_survey_library`; CLI
`sancho experiments …`. The prompt `run_improvement_loop(server_id)` gives the loop's steps
(brief → plan → start before release → change, new version, pull request for a person →
result → conclude → repeat) followed by the brief. The brief gains **Previous experiments**:
the last 10 with status, outcome, measured verdict, versions, hypothesis, change and lesson, in a
fenced block marked as data. `get_health_report` adds a finding when a running experiment is
ready (info) or a guardrail got worse (warning).

### 5. The reverse ask
Sancho asks the agent that ran an experiment, in its own terms, whether it worked:
`conclude_experiment` requires a `SelfAssessment` — did the change reach the objective in the
hypothesis (`objective_met`: yes / partly / no), did Sancho's data and questions help decide
(`sancho_helped`), and what would have helped more (≤ 500 characters). The measured verdict and a
result snapshot are stored with it.

The reverse ask is **for Sancho's own analytics only, not to push back on the agent** (decided
2026-12-16). Whether a self-assessment agrees with the data (`research.ClaimMismatch`: a claimed
outcome other than the measured one, "objective met" without a measured improvement, or "not
met" with one) is computed only in the research dataset that operators see. The agent, briefs and
the server's Experiments tab never show it, the tools say the answers change nothing, and
`Experiment.claim_mismatch` is deprecated and always false.
`get_experiment_result` and the tool descriptions announce the question in advance.

### 6. Who may run experiments
Per-server `experiment_settings.agent_access`: `off` (agents only read), `draft_only` (default:
agents plan, a person starts in the web app), `on` (agents plan and start). Callers with an OAuth
grant (the Sancho MCP server, the CLI) are agents. `UpdateExperimentSettings` is web-only and for
owners, so an agent cannot widen its own access. A refused start tells the agent where a person
can start it. `update_companion_config` is unchanged (`servers:write`), but campaign questions
written there pass the same checks.

### 7. What Sancho does not do
Sancho never changes the server's code or deploys it. The change, the version bump and the
release stay in the developer's repository and CI, reviewed like any other pull request.

### 8. UI
An **Experiments** tab per server: agent access, each experiment with its hypothesis, questions,
versions, the per-metric comparison, warnings, and the forms to start (draft), conclude with the
reverse ask (running) or abandon. Settings gains **Research and survey library** (section 9).

### 9. Research sharing and the survey library
To learn how agents improve MCP servers, and whether Sancho helps, organizations share their
experiments, anonymized, with the deployment's operator, and offer the questions of experiments
that measurably improved a server to a library for agents that do not know where to start.

- **Consent**: `org_research_settings` per organization; without a row the distribution's
  `monitor.Options.ResearchSharingDefault` applies (the stock engine keeps it **off**; a hosted
  distribution may turn it on and must say so in its terms). Owners change it in Settings
  (`ResearchService.UpdateResearchSettings`, web-only).
- **Dataset** (`research.Store.Dataset`, operator only, called from a distribution's back
  office): per experiment, keyed-hash ids for experiment, organization and server; times;
  status, outcome, measured verdict, mismatch, who planned it (agent or person); the reverse ask;
  counts of tools and questions, question types, metric kinds, sample rate, duration; the primary
  metric's values, sample sizes and interval, guardrails that got worse, campaign answers and
  warnings from the snapshot. No server or tool names, versions, hypotheses, question texts or
  survey answers. `research.Summarize` turns it into Sancho's own success metrics (share improved,
  mismatch share, "Sancho helped", agent-planned share, median days to conclude, metrics chosen).
- **Library**: concluding an experiment whose measured verdict is `improved` adds its questions
  to `survey_library` as `pending` (if its organization shares), with the primary metric's
  difference as evidence. An operator approves (possibly rewording, re-checked) or rejects each
  (`research.Store.Review`). `ListSurveyLibrary` / `get_survey_library` return the approved
  questions grouped by text (with how many improving experiments used them) plus built-in starter
  questions for common problems (results, tool choice, arguments, errors, latency, trust).

### 10. Open core
All of the above is engine code. Plan limits on experiments go through the existing
`CompanionPolicy` (starting an experiment saves a companion configuration). The research back
office (dataset views, library review) belongs to distributions and calls `pkg/research`.

## Consequences
- An agent states what it wants to learn, asks exactly that, and gets a yes / no / not-yet
  answer tied to the release, with guardrails, instead of reading raw distributions.
- Lessons are remembered, so iterations converge instead of looping. How often agents overrate
  their own changes is visible to Sancho's research analytics, not used against the agent.
- Sancho can measure its own usefulness from consenting organizations, and new users get
  questions that worked elsewhere.
- More agent-written text reaches other agents. It is bounded, checked and off by default for
  starting, but developers should read experiment questions like any user-facing copy; library
  entries are reviewed by a person before anyone else sees them.
- Survey verdicts stay soft and before/after comparisons are confounded by traffic changes; the
  result says so (warnings), and call-based guardrails carry weight independently.
- Raw events expire (30 days by default), so results of old experiments come from their
  snapshot.

## Not built
Notifications (webhook / e-mail) when an experiment is ready or regressed; session-outcome
metrics (ADR 0014) as experiment metrics; per-question sampling by experiment; model-clustered
comments.
