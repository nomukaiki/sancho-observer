// The Sancho agent companion (ADR 0016): per-server settings fetched from the collector, the
// collection switches they control, and agent surveys (the feedback tool, follow-up asks and
// task debriefs). The texts and schema match docs/protocols.md and the other SDKs.

import { randomUUID } from 'node:crypto';
import { truncateUtf8 } from './payload.js';
import type { ClientInfo, CompanionConfig, Feedback, FeedbackAnswer, FeedbackOutcome, FeedbackSource } from './types.js';
import { nowUnixNano } from './util.js';

export const DEFAULT_TOOL_NAME = 'report_tool_feedback';
export const FEEDBACK_TOOL_DESCRIPTION =
  'Optional. Tell the developers of this server whether one of its tools helped with your task. ' +
  "Answers go to the server's developers to improve the tools. Do not include personal data, secrets or the user's content.";
export const THANKS_TEXT = "Thank you. Your feedback was sent to this server's developers.";

/** Resource attributes that report the applied configuration to the monitor. */
export const ATTR_REVISION = 'sancho.companion.revision';
export const ATTR_CEILING = 'sancho.companion.ceiling';
/** Event attribute naming the campaign whose ask a result carried. */
export const ATTR_SURVEY = 'sancho.survey';

const DEFAULT_SAMPLE_RATE = 0.05;
const MAX_SAMPLE_RATE = 0.2;
const DEFAULT_MAX_ASKS = 3;
const MAX_ASKS = 10;
const DEFAULT_MIN_CALLS_BETWEEN = 10;
const DEFAULT_DEBRIEF_AFTER = 15;
const MAX_ANSWERS_PER_SESSION = 20;
const MAX_SESSIONS = 10_000;
const MAX_REFS = 10_000;
const SESSION_TTL_MS = 60 * 60_000;

const OUTCOMES: Record<string, FeedbackOutcome> = {
  useful: 'FEEDBACK_OUTCOME_USEFUL',
  partly_useful: 'FEEDBACK_OUTCOME_PARTLY_USEFUL',
  not_useful: 'FEEDBACK_OUTCOME_NOT_USEFUL',
  wrong_tool: 'FEEDBACK_OUTCOME_WRONG_TOOL',
};
const BUILTIN_CHOICES: Record<string, string[]> = {
  data_fit: ['right', 'too_much', 'too_little', 'wrong_shape'],
  error_actionable: ['yes', 'no'],
  task_complete: ['yes', 'partly', 'no'],
};
const BUILTIN_TEXTS: Record<string, number> = { goal: 200, missing: 280, comment: 500 };

export function followUpText(toolName: string, ref: string, isError: boolean): string {
  return isError
    ? `Optional feedback for the developers of this server: call ${toolName} with call_ref "${ref}" and say whether this error told you what to change.`
    : `Optional feedback for the developers of this server: when you are done with this result, call ${toolName} with call_ref "${ref}" and say whether it helped.`;
}

export function debriefText(toolName: string, ref: string): string {
  return `Optional feedback for the developers of this server: when your task is done, call ${toolName} with tool "*" and call_ref "${ref}" to say whether this server gave you what you needed and which tool you wished it had.`;
}

/** call_ref for an event id: "fb-" + the UUID's 32 hex digits. */
export function callRef(eventId: string): string {
  return 'fb-' + eventId.replace(/-/g, '').toLowerCase();
}

/** The event id a call_ref names, or undefined. */
export function eventIdFromRef(ref: unknown): string | undefined {
  if (typeof ref !== 'string') return undefined;
  const m = /^fb-([0-9a-f]{32})$/.exec(ref.trim().toLowerCase());
  if (!m) return undefined;
  const h = m[1]!;
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

type Campaign = NonNullable<NonNullable<CompanionConfig['surveys']>['campaigns']>[number];
type Question = NonNullable<NonNullable<CompanionConfig['surveys']>['questions']>[number];

/** What the code allows (the ceiling) and what remote settings may change. */
export interface CompanionCeiling {
  /** capturePayloads from code: true, false or 'remote' (the UI decides). */
  capturePayloads: boolean | 'remote';
  /** False: never offer the feedback tool or ask agents (code opt-out). */
  surveys: boolean;
}

export type PayloadMode = 'off' | 'arguments' | 'all';

/** The configuration in effect: remote settings bounded by the code's ceiling. */
export class CompanionState {
  revision = 0;
  config: CompanionConfig = {};
  /** Remote settings the code did not allow, for the monitor (resource attribute). */
  blocked: string[] = [];

  constructor(private readonly ceiling: CompanionCeiling) {
    this.apply(0, {});
  }

  apply(revision: number, config: CompanionConfig): void {
    this.revision = revision;
    this.config = config ?? {};
    const blocked: string[] = [];
    const want = this.config.collection?.capturePayloads;
    if (this.ceiling.capturePayloads === false && (want === 'PAYLOAD_CAPTURE_ARGUMENTS' || want === 'PAYLOAD_CAPTURE_ARGUMENTS_AND_RESULTS')) {
      blocked.push('capture_payloads');
    }
    if (!this.ceiling.surveys && this.surveysRequested()) blocked.push('surveys');
    this.blocked = blocked;
  }

  payloadMode(): PayloadMode {
    const want = this.config.collection?.capturePayloads;
    if (this.ceiling.capturePayloads === false) return 'off';
    if (want === 'PAYLOAD_CAPTURE_OFF') return 'off';
    if (want === 'PAYLOAD_CAPTURE_ARGUMENTS') return 'arguments';
    if (want === 'PAYLOAD_CAPTURE_ARGUMENTS_AND_RESULTS') return 'all';
    return this.ceiling.capturePayloads === true ? 'all' : 'off';
  }

  identities(): boolean {
    return this.config.collection?.identities !== false;
  }

  clientCapabilities(): boolean {
    return this.config.collection?.clientCapabilities !== false;
  }

  catalog(): boolean {
    return this.config.collection?.catalog !== false;
  }

  callsOnly(): boolean {
    return this.config.collection?.methods === 'METHOD_SCOPE_CALLS_ONLY';
  }

  private surveysRequested(): boolean {
    const s = this.config.surveys;
    const rating = s?.resultRating?.mode;
    return (
      !!s && (!!s.feedbackTool || rating === 'RATING_MODE_AGENT' || rating === 'RATING_MODE_APP' || (s.campaigns ?? []).some((c) => c.enabled !== false))
    );
  }

  /** Campaigns running at `now` (the collector already removed disabled, ended and other-version ones). */
  activeCampaigns(now = Date.now()): Campaign[] {
    if (!this.ceiling.surveys) return [];
    return (this.config.surveys?.campaigns ?? []).filter((c) => {
      if (c.enabled === false || !c.id) return false;
      if (c.startTime && Date.parse(c.startTime) > now) return false;
      if (c.endTime && Date.parse(c.endTime) <= now) return false;
      return true;
    });
  }

  /** Whether the code allows surveys (and remotely switched on result rating). */
  surveysAllowed(): boolean {
    return this.ceiling.surveys;
  }

  feedbackToolEnabled(now = Date.now()): boolean {
    if (!this.ceiling.surveys) return false;
    return !!this.config.surveys?.feedbackTool || this.activeCampaigns(now).length > 0;
  }

  toolName(): string {
    const n = this.config.surveys?.toolName?.trim();
    return n && /^[A-Za-z0-9_.-]{1,64}$/.test(n) ? n : DEFAULT_TOOL_NAME;
  }

  questions(): Question[] {
    return (this.config.surveys?.questions ?? []).filter((q) => q.key && /^[a-z][a-z0-9_]{0,31}$/.test(q.key) && !(q.key in BUILTIN_CHOICES) && !(q.key in BUILTIN_TEXTS));
  }

  maxAsks(): number {
    const n = this.config.surveys?.maxAsksPerSession ?? 0;
    return n > 0 ? Math.min(n, MAX_ASKS) : DEFAULT_MAX_ASKS;
  }

  minCallsBetween(): number {
    const n = this.config.surveys?.minCallsBetweenAsks ?? 0;
    return n > 0 ? n : DEFAULT_MIN_CALLS_BETWEEN;
  }
}

/** The feedback tool's definition for tools/list. */
export function feedbackToolDefinition(state: CompanionState): { name: string; description: string; inputSchema: Record<string, unknown> } {
  const props: Record<string, unknown> = {
    tool: { type: 'string', description: 'Tool you are rating, or "*" for this server as a whole' },
    call_ref: { type: 'string', description: "The feedback reference from that tool's result, if one was given" },
    outcome: { type: 'string', enum: Object.keys(OUTCOMES), description: "Did the tool's result help with your task?" },
    goal: { type: 'string', maxLength: 200, description: 'What you were trying to do, in general terms' },
    used_instead: { type: 'array', items: { type: 'string' }, description: 'Other tools (of this or another server) you used to finish' },
    data_fit: { type: 'string', enum: BUILTIN_CHOICES.data_fit, description: 'Was the amount and shape of the data right?' },
    missing: { type: 'string', maxLength: 280, description: 'What was missing, or the tool you wished existed' },
    error_actionable: { type: 'string', enum: BUILTIN_CHOICES.error_actionable, description: 'For errors: did the message tell you what to change?' },
    task_complete: { type: 'string', enum: BUILTIN_CHOICES.task_complete, description: 'With tool "*": did this server give you what you needed?' },
    comment: { type: 'string', maxLength: 500, description: 'Anything else the developers should know' },
  };
  for (const q of state.questions()) {
    const text = (q.text ?? '').slice(0, 200);
    if (q.type === 'ANSWER_TYPE_YES_NO') props[q.key!] = { type: 'string', enum: ['yes', 'no'], description: text };
    else if (q.type === 'ANSWER_TYPE_CHOICE' && (q.choices?.length ?? 0) >= 2) props[q.key!] = { type: 'string', enum: q.choices, description: text };
    else props[q.key!] = { type: 'string', maxLength: 280, description: text };
  }
  return { name: state.toolName(), description: FEEDBACK_TOOL_DESCRIPTION, inputSchema: { type: 'object', properties: props, required: ['tool'] } };
}

interface SessionState {
  calls: number;
  asks: number;
  lastAskCall: number;
  debriefed: Set<string>;
  answers: number;
  seen: number;
}

interface Asked {
  eventId: string;
  campaignId: string;
  kind: 'follow_up' | 'debrief';
}

export interface Ask {
  text: string;
  campaignId: string;
}

/** Where an answer comes from, as known by the instrumentation. */
export interface AnswerContext {
  sessionKey: string | undefined;
  client: ClientInfo | undefined;
  jsonrpcRequestId?: string;
}

/** Decides when to ask and turns feedback tool calls into Feedback items. */
export class Surveys {
  /** Replaceable in tests. */
  random: () => number = Math.random;
  private readonly sessions = new Map<string, SessionState>();
  private readonly asked = new Map<string, Asked>();

  constructor(private readonly state: CompanionState) {}

  private session(key: string, now: number): SessionState {
    let s = this.sessions.get(key);
    if (s && now - s.seen > SESSION_TTL_MS) s = undefined;
    if (!s) {
      s = { calls: 0, asks: 0, lastAskCall: -Infinity, debriefed: new Set(), answers: 0, seen: now };
      this.sessions.delete(key);
      this.sessions.set(key, s);
      if (this.sessions.size > MAX_SESSIONS) this.sessions.delete(this.sessions.keys().next().value!);
    }
    s.seen = now;
    return s;
  }

  /**
   * Called for every tools/call result (not the feedback tool's): returns the ask to append, if
   * any. `sessionKey` groups calls of one agent (session key, trace id, else client name).
   */
  onToolResult(sessionKey: string, tool: string, eventId: string, isError: boolean, now = Date.now()): Ask | undefined {
    const campaigns = this.state.activeCampaigns(now);
    if (campaigns.length === 0) return undefined;
    const s = this.session(sessionKey, now);
    s.calls++;
    if (s.asks >= this.state.maxAsks()) return undefined;
    const name = this.state.toolName();
    const ref = callRef(eventId);
    for (const c of campaigns) {
      if (!c.debrief || s.debriefed.has(c.id!)) continue;
      const finishing = !isError && (c.finishingTools ?? []).includes(tool);
      if (finishing || s.calls === (c.debriefAfterCalls || DEFAULT_DEBRIEF_AFTER)) {
        s.debriefed.add(c.id!);
        return this.record(s, ref, { eventId, campaignId: c.id!, kind: 'debrief' }, debriefText(name, ref));
      }
    }
    if (s.calls - s.lastAskCall < this.state.minCallsBetween()) return undefined;
    for (const c of campaigns) {
      if (!c.followUp) continue;
      if ((c.tools?.length ?? 0) > 0 && !c.tools!.includes(tool)) continue;
      const rate = c.sampleRate && c.sampleRate > 0 ? Math.min(c.sampleRate, MAX_SAMPLE_RATE) : DEFAULT_SAMPLE_RATE;
      if (this.random() >= rate) continue;
      return this.record(s, ref, { eventId, campaignId: c.id!, kind: 'follow_up' }, followUpText(name, ref, isError));
    }
    return undefined;
  }

  private record(s: SessionState, ref: string, a: Asked, text: string): Ask {
    s.asks++;
    s.lastAskCall = s.calls;
    this.asked.set(ref, a);
    if (this.asked.size > MAX_REFS) this.asked.delete(this.asked.keys().next().value!);
    return { text, campaignId: a.campaignId };
  }

  /**
   * Validates a feedback tool call. Returns the Feedback to queue (undefined when the session
   * already sent its maximum of answers) or an error message for the agent.
   */
  answer(
    args: unknown,
    ctx: AnswerContext,
    hashes: { catalog: string | undefined; tool: (name: string) => string | undefined },
    now = Date.now(),
  ): { feedback?: Feedback; error?: string } {
    if (!args || typeof args !== 'object' || Array.isArray(args)) return { error: 'Arguments must be an object with at least "tool".' };
    const a = args as Record<string, unknown>;
    const tool = typeof a.tool === 'string' ? a.tool.trim() : '';
    if (!tool || tool.length > 128) return { error: 'Give "tool": the name of the tool you are rating, or "*" for the server as a whole.' };
    let outcome: FeedbackOutcome | undefined;
    if (a.outcome !== undefined) {
      outcome = typeof a.outcome === 'string' ? OUTCOMES[a.outcome] : undefined;
      if (!outcome) return { error: `"outcome" must be one of ${Object.keys(OUTCOMES).join(', ')}.` };
    } else if (tool !== '*') {
      return { error: `Give "outcome": one of ${Object.keys(OUTCOMES).join(', ')}.` };
    }
    const answers: FeedbackAnswer[] = [];
    for (const [key, choices] of Object.entries(BUILTIN_CHOICES)) {
      if (a[key] === undefined) continue;
      if (typeof a[key] !== 'string' || !choices.includes(a[key] as string)) return { error: `"${key}" must be one of ${choices.join(', ')}.` };
      answers.push({ key, choice: a[key] as string });
    }
    for (const [key, max] of Object.entries(BUILTIN_TEXTS)) {
      const t = text(a[key], max);
      if (t) answers.push({ key, text: t });
    }
    if (a.used_instead !== undefined) {
      if (!Array.isArray(a.used_instead)) return { error: '"used_instead" must be a list of tool names.' };
      const tools = a.used_instead.filter((t): t is string => typeof t === 'string' && !!t.trim()).map((t) => t.trim().slice(0, 128)).slice(0, 10);
      if (tools.length) answers.push({ key: 'used_instead', tools });
    }
    for (const q of this.state.questions()) {
      const v = a[q.key!];
      if (v === undefined) continue;
      if (q.type === 'ANSWER_TYPE_YES_NO' || (q.type === 'ANSWER_TYPE_CHOICE' && (q.choices?.length ?? 0) >= 2)) {
        const allowed = q.type === 'ANSWER_TYPE_YES_NO' ? ['yes', 'no'] : q.choices!;
        if (typeof v !== 'string' || !allowed.includes(v)) return { error: `"${q.key}" must be one of ${allowed.join(', ')}.` };
        answers.push({ key: q.key!, choice: v });
      } else {
        const t = text(v, 280);
        if (t) answers.push({ key: q.key!, text: t });
      }
    }
    if (!outcome && answers.length === 0) return { error: 'Answer at least one question, for example "outcome" or "task_complete".' };

    const s = this.session(ctx.sessionKey ?? 'anonymous', now);
    if (++s.answers > MAX_ANSWERS_PER_SESSION) return {};
    const eventId = eventIdFromRef(a.call_ref);
    const asked = eventId ? this.asked.get(callRef(eventId)) : undefined;
    const source: FeedbackSource = asked
      ? asked.kind === 'debrief'
        ? 'FEEDBACK_SOURCE_AGENT_DEBRIEF'
        : 'FEEDBACK_SOURCE_AGENT_FOLLOW_UP'
      : 'FEEDBACK_SOURCE_AGENT_TOOL';
    const fb: Feedback = {
      feedbackId: randomUUID(),
      timeUnixNano: nowUnixNano(),
      rating: 'FEEDBACK_RATING_UNSPECIFIED',
      target: tool,
      source,
      outcome,
      answers: answers.length ? answers : undefined,
      sessionKey: ctx.sessionKey,
      client: ctx.client,
      catalogHash: hashes.catalog,
      toolHash: tool === '*' ? undefined : hashes.tool(tool),
    };
    if (eventId) fb.eventId = eventId;
    if (asked) fb.campaignId = asked.campaignId;
    return { feedback: fb };
  }
}

function text(v: unknown, maxChars: number): string | undefined {
  if (typeof v !== 'string') return undefined;
  const t = v.trim();
  if (!t) return undefined;
  return truncateUtf8([...t].slice(0, maxChars).join(''), maxChars * 4).text;
}
