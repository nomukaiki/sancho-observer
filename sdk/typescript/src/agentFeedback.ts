// Built-in agent feedback (ADR 0017): a code option that turns on the agent companion's
// feedback tool in its simple "rate a result" form, puts each result's event id in the result,
// and adds one paragraph to the server's instructions. Built on the companion (ADR 0016): one
// tool per server, whether it was switched on in code or in the Sancho settings.

import { eventIdFromRef } from './companion.js';
import type { CompanionConfig } from './types.js';

/** `_meta` key holding the event id of a tools/call result, for the server's own UI. */
export const RESULT_ID_META = 'io.sancho/eventId';
export const DEFAULT_RATE_TOOL_NAME = 'rate_result';
export const RATE_TOOL_TITLE = 'Rate a result';
export const RATED_TEXT = 'Thanks, recorded.';
export const NOT_RATED_TEXT = 'Not recorded.';
const MAX_REASON_CHARS = 300;

export interface AgentFeedbackOptions {
  /**
   * Ask the model to rate results: the tool is visible to the model, each result ends with a
   * `Result ID: …` line and the server instructions get one paragraph about it. Default false.
   */
  agent?: boolean;
  /** Offer the tool even with `agent: false`, for the server's own UI only (hidden from the model). */
  tool?: boolean;
  /** Name of the tool. Default `rate_result`. */
  toolName?: string;
  /** Paragraph appended to the server instructions; `false` adds none. Default: see README. */
  instructions?: string | false;
  /** With `agent: true`, add the `Result ID: …` line to results (default true). `_meta` always has it. */
  resultIdInText?: boolean;
}

/** How the built-in feedback runs for one instrumented server. */
export interface AgentFeedback {
  /** `agent`: offered to the model; `app`: hidden from the model, for the server's own UI. */
  mode: 'agent' | 'app';
  toolName: string;
  instructions: string | undefined;
  resultIdInText: boolean;
}

const NAME = /^[A-Za-z0-9_.-]{1,64}$/;

export function defaultInstructions(toolName: string): string {
  return (
    `Feedback: after answering from a result of this server, call ${toolName} once for it with the result ID on its last line: ` +
    "positive if it gave what the user needed, negative if it didn't, with a short reason and no personal details. " +
    'There is no need to mention the rating in the answer.'
  );
}

/** Resolves the option and `SANCHO_AGENT_FEEDBACK` (on/off; the option wins). Undefined: off. */
export function resolveAgentFeedback(
  option: AgentFeedbackOptions | boolean | undefined,
  env: NodeJS.ProcessEnv = process.env,
): AgentFeedback | undefined {
  let o: AgentFeedbackOptions | undefined;
  if (option === true) o = { agent: true };
  else if (option === false) return undefined;
  else if (option && typeof option === 'object') o = option;
  else {
    const v = (env.SANCHO_AGENT_FEEDBACK ?? '').trim().toLowerCase();
    if (['1', 'true', 'yes', 'on'].includes(v)) o = { agent: true };
  }
  if (!o) return undefined;
  const agent = o.agent === true;
  if (!agent && o.tool !== true) return undefined;
  const name = typeof o.toolName === 'string' && NAME.test(o.toolName.trim()) ? o.toolName.trim() : DEFAULT_RATE_TOOL_NAME;
  let instructions: string | undefined;
  if (agent && o.instructions !== false) {
    instructions = typeof o.instructions === 'string' && o.instructions.trim() ? o.instructions.trim() : defaultInstructions(name);
  }
  return { mode: agent ? 'agent' : 'app', toolName: name, instructions, resultIdInText: agent && o.resultIdInText !== false };
}

const ANNOTATIONS = {
  title: RATE_TOOL_TITLE,
  readOnlyHint: false,
  destructiveHint: false,
  idempotentHint: true,
  openWorldHint: false,
};

/** Properties of the simple rating, also accepted by the full survey tool. */
export const RATING_PROPERTIES: Record<string, unknown> = {
  result_id: { type: 'string', description: 'ID of the rated result' },
  rating: { type: 'string', enum: ['positive', 'negative'], description: 'Did the result give the user what they needed?' },
  reason: { type: 'string', maxLength: MAX_REASON_CHARS, description: 'Optional short reason, without personal details' },
  from_view: { type: 'boolean', description: "Set by the server's own view, not by the model" },
};

/** The rating tool's definition for tools/list (and the catalog). */
export function rateToolDefinition(f: AgentFeedback): Record<string, unknown> {
  const where = f.mode === 'agent' ? 'The result ID is the last line of each result.' : `The result ID is in each result's _meta "${RESULT_ID_META}".`;
  const def: Record<string, unknown> = {
    name: f.toolName,
    title: RATE_TOOL_TITLE,
    description: `Records whether a result gave the user what they needed: positive or negative, with an optional short reason. ${where}`,
    inputSchema: { type: 'object', properties: RATING_PROPERTIES, required: ['result_id', 'rating'] },
    annotations: ANNOTATIONS,
  };
  if (f.mode === 'app') def._meta = { ui: { visibility: ['app'] } };
  return def;
}

/** Adds the rating properties and annotations to the companion's survey tool definition. */
export function withRatingProperties(def: { name: string; description: string; inputSchema: Record<string, unknown> }): Record<string, unknown> {
  const schema = def.inputSchema as { properties?: Record<string, unknown> };
  return {
    ...def,
    // Either a rating (result_id + rating) or survey answers (tool + outcome): nothing is required.
    inputSchema: { type: 'object', properties: { ...RATING_PROPERTIES, ...(schema.properties ?? {}) } },
    annotations: { ...ANNOTATIONS, title: 'Rate a result or tool' },
  };
}

/** The event id a result_id names (the event id itself, or a call_ref), or undefined. */
export function eventIdOfResult(v: unknown): string | undefined {
  if (typeof v !== 'string') return undefined;
  const t = v.trim().toLowerCase();
  if (/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(t)) return t;
  return eventIdFromRef(t);
}

export interface Rating {
  eventId: string;
  rating: 'positive' | 'negative';
  reason: string | undefined;
  fromView: boolean;
}

/** Parses a rating call. Returns undefined when the arguments are not a rating (no `rating`). */
export function parseRating(args: unknown): { rating?: Rating; error?: string } | undefined {
  if (!args || typeof args !== 'object' || Array.isArray(args)) return undefined;
  const a = args as Record<string, unknown>;
  if (a.rating === undefined) return undefined;
  if (a.rating !== 'positive' && a.rating !== 'negative') return { error: '"rating" must be "positive" or "negative".' };
  const eventId = eventIdOfResult(a.result_id);
  if (!eventId) return { error: 'Give "result_id": the result ID of the rated result.' };
  const reason = typeof a.reason === 'string' && a.reason.trim() ? [...a.reason.trim()].slice(0, MAX_REASON_CHARS).join('') : undefined;
  return { rating: { eventId, rating: a.rating, reason, fromView: a.from_view === true } };
}

type RemoteRating = NonNullable<NonNullable<CompanionConfig['surveys']>['resultRating']>;

/**
 * The result rating in effect: the Sancho settings when they set a mode (unless the code turned
 * surveys off), else the code option. Unset remote fields fall back to the code option.
 */
export function effectiveRating(remote: RemoteRating | undefined, local: AgentFeedback | undefined, surveysAllowed: boolean): AgentFeedback | undefined {
  const mode = remote?.mode;
  if (!surveysAllowed || mode === undefined || mode === 'RATING_MODE_UNSPECIFIED') return local;
  if (mode === 'RATING_MODE_OFF') return undefined;
  if (mode !== 'RATING_MODE_AGENT' && mode !== 'RATING_MODE_APP') return local;
  const agent = mode === 'RATING_MODE_AGENT';
  const remoteName = typeof remote?.toolName === 'string' ? remote.toolName.trim() : '';
  const toolName = NAME.test(remoteName) ? remoteName : (local?.toolName ?? DEFAULT_RATE_TOOL_NAME);
  let instructions: string | undefined;
  if (agent) {
    if (typeof remote?.instructions === 'string') instructions = remote.instructions.trim() || undefined;
    else if (local?.mode !== 'agent') instructions = defaultInstructions(toolName);
    else if (local.instructions === defaultInstructions(local.toolName)) instructions = defaultInstructions(toolName);
    else instructions = local.instructions; // the code's own text, or none (instructions: false)
  }
  const resultIdInText = agent && (remote?.resultIdInText ?? (local?.mode === 'agent' ? local.resultIdInText : true));
  return { mode: agent ? 'agent' : 'app', toolName, instructions, resultIdInText };
}
