import { AsyncLocalStorage } from 'node:async_hooks';
import { randomUUID } from 'node:crypto';
import { truncateUtf8 } from './payload.js';
import type { Feedback, FeedbackRating } from './types.js';
import { nowUnixNano } from './util.js';

/** What a server author reports about a call. */
export interface FeedbackInput {
  /** `'positive'` or `'negative'`. */
  rating: 'positive' | 'negative';
  /** Id of the rated call's event, e.g. from {@link currentEventId} in the rated call's handler. */
  eventId?: string;
  /** JSON-RPC id of the rated request (the handler's `extra.requestId`), when the event id is not at hand. */
  requestId?: string | number;
  /** Session key of the rated request (the transport's session id); narrows `requestId`. */
  sessionKey?: string;
  /** Tool / prompt / resource name. Filled from the event when it is known. */
  target?: string;
  /** Optional short explanation (max 1 KiB). Do not put personal data here. */
  reason?: string;
  /** Low-cardinality labels, e.g. `{ source: 'app' }`. */
  attributes?: Record<string, string>;
}

const MAX_REASON_BYTES = 1024;
const MAX_ATTRIBUTES = 32;
/** Recent events kept per client to resolve feedback by request id and to fill its target. */
export const MAX_RECENT_EVENTS = 10_000;

interface RecentEvent {
  target: string | undefined;
  sessionKey: string | undefined;
  requestId: string | undefined;
}

/** Bounded index of recently recorded events (insertion order; oldest evicted first). */
export class RecentEvents {
  private readonly byId = new Map<string, RecentEvent>();
  private readonly byRequest = new Map<string, Set<string>>();

  constructor(private readonly max = MAX_RECENT_EVENTS) {}

  add(eventId: string, e: RecentEvent): void {
    if (this.byId.has(eventId)) return;
    this.byId.set(eventId, e);
    if (e.requestId !== undefined) {
      let ids = this.byRequest.get(e.requestId);
      if (!ids) this.byRequest.set(e.requestId, (ids = new Set()));
      ids.add(eventId);
    }
    if (this.byId.size > this.max) {
      const [oldest, o] = this.byId.entries().next().value as [string, RecentEvent];
      this.byId.delete(oldest);
      if (o.requestId !== undefined) {
        const ids = this.byRequest.get(o.requestId);
        ids?.delete(oldest);
        if (ids && ids.size === 0) this.byRequest.delete(o.requestId);
      }
    }
  }

  get(eventId: string): RecentEvent | undefined {
    return this.byId.get(eventId);
  }

  /** The event of a request id: the one in `sessionKey` when given, else the only one with that id. */
  findByRequest(requestId: string, sessionKey: string | undefined): string | undefined {
    const ids = [...(this.byRequest.get(requestId) ?? [])];
    const matches = sessionKey === undefined ? ids : ids.filter((id) => this.byId.get(id)?.sessionKey === sessionKey);
    return matches.length === 1 ? matches[0] : undefined;
  }
}

/** Builds the wire form of one feedback item, or undefined when the input is invalid. */
export function buildFeedback(input: FeedbackInput, recent: RecentEvents): Feedback | undefined {
  const rating = ratingOf(input?.rating);
  if (!rating) return undefined;
  const requestId = input.requestId === undefined || input.requestId === null ? undefined : String(input.requestId);
  const sessionKey = nonEmpty(input.sessionKey);
  let eventId = nonEmpty(input.eventId);
  if (!eventId && requestId !== undefined) eventId = recent.findByRequest(requestId, sessionKey);
  const known = eventId ? recent.get(eventId) : undefined;
  const fb: Feedback = {
    feedbackId: randomUUID(),
    timeUnixNano: nowUnixNano(),
    rating,
    eventId,
    jsonrpcRequestId: requestId ?? known?.requestId,
    sessionKey: sessionKey ?? known?.sessionKey,
    target: nonEmpty(input.target) ?? known?.target,
  };
  const reason = typeof input.reason === 'string' ? input.reason.trim() : '';
  if (reason) fb.reason = truncateUtf8(reason, MAX_REASON_BYTES).text;
  if (input.attributes && typeof input.attributes === 'object') {
    const attrs: Record<string, string> = {};
    let n = 0;
    for (const [k, v] of Object.entries(input.attributes)) {
      if (!k || typeof v !== 'string') continue;
      if (++n > MAX_ATTRIBUTES) break;
      attrs[k] = v;
    }
    if (n > 0) fb.attributes = attrs;
  }
  return fb;
}

function ratingOf(r: unknown): FeedbackRating | undefined {
  if (r === 'positive' || r === 'FEEDBACK_RATING_POSITIVE') return 'FEEDBACK_RATING_POSITIVE';
  if (r === 'negative' || r === 'FEEDBACK_RATING_NEGATIVE') return 'FEEDBACK_RATING_NEGATIVE';
  return undefined;
}

function nonEmpty(v: unknown): string | undefined {
  return typeof v === 'string' && v.trim() ? v.trim() : undefined;
}

/**
 * Per incoming message, `instrument()` runs the transport's whole dispatch in a fresh box;
 * the observer puts the event id in it once it knows it.
 */
export const currentEvent = new AsyncLocalStorage<{ id?: string }>();

/**
 * The id of the event Sancho records for the request being handled, inside a request handler
 * of an instrumented server; undefined elsewhere. Return it to your UI (for example in the
 * result's `_meta`) so feedback on this call can name it.
 */
export function currentEventId(): string | undefined {
  try {
    return currentEvent.getStore()?.id;
  } catch {
    return undefined;
  }
}
