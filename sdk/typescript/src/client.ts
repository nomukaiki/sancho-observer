import { createHash, randomUUID } from 'node:crypto';
import {
  MAX_CATALOGS_PER_REQUEST,
  MAX_EVENTS_PER_REQUEST,
  resolveConfig,
  type ClientOptions,
  type ResolvedConfig,
} from './config.js';
import { ATTR_CEILING, ATTR_REVISION, CompanionState, Surveys } from './companion.js';
import { buildFeedback, RecentEvents, type FeedbackInput } from './feedback.js';
import { identityFields, type Identity, type IdentityFields } from './identity.js';
import { createLogger, type Logger } from './log.js';
import type {
  CatalogSnapshot,
  ExportFeedbackRequest,
  ExportFeedbackResponse,
  ExportRequest,
  ExportResponse,
  Feedback,
  GetCompanionConfigResponse,
  McpEvent,
  Resource,
} from './types.js';
import { SDK_LANGUAGE, SDK_NAME, SDK_VERSION } from './version.js';

const EXPORT_PATH = '/sancho.collector.v1.CollectorService/Export';
const EXPORT_FEEDBACK_PATH = '/sancho.collector.v1.CollectorService/ExportFeedback';
const COMPANION_PATH = '/sancho.collector.v1.CollectorService/GetCompanionConfig';
const COMPANION_POLL_MIN_MS = 60_000;
const COMPANION_POLL_MAX_MS = 60 * 60_000;
const COMPANION_RETRY_MS = 5 * 60_000;
/** Collector limit and queue bound for feedback. */
const MAX_FEEDBACK = 1000;
const MAX_RATED = 10_000;
const MAX_ATTEMPTS = 10;
const BASE_BACKOFF_MS = 1000;
const MAX_BACKOFF_MS = 30_000;
const EXIT_TIMEOUT_MS = 5000;

interface Batch {
  events: McpEvent[];
  catalogs: CatalogSnapshot[];
  /** Feedback goes in its own request (ExportFeedback); a batch holds either feedback or events/catalogs. */
  feedback: Feedback[];
  attempt: number;
}

type Outcome =
  | { kind: 'ok'; backoffMs: number }
  | { kind: 'retry'; backoffMs: number; reason: string }
  | { kind: 'drop'; reason: string }
  | { kind: 'unauthenticated'; reason: string };

/**
 * Batches events and catalog snapshots and exports them to the collector.
 *
 * Never throws, never writes to stdout and never keeps the process alive on its own.
 * Without a token (or endpoint) every method is a no-op.
 */
export class SanchoClient {
  /** False when the client was created without a token or endpoint, or after the collector rejected the token. */
  get enabled(): boolean {
    return this.active && !this.stopped;
  }

  readonly config: ResolvedConfig;
  /** Agent companion settings in effect (ADR 0016). */
  readonly companion: CompanionState;
  /** @internal Agent surveys. */
  readonly surveys: Surveys;
  private readonly log: Logger;
  private readonly active: boolean;
  private readonly resource: Resource;
  private readonly serverNameFromConfig: boolean;
  private readonly serverVersionFromConfig: boolean;
  private queue: McpEvent[] = [];
  private catalogs: CatalogSnapshot[] = [];
  private feedbackQueue: Feedback[] = [];
  private readonly recent = new RecentEvents();
  private lastCatalogHash: string | undefined;
  private toolHashes = new Map<string, string>();
  /** Event id + source of recent built-in ratings (bounded), to drop repeats. */
  private readonly rated = new Set<string>();
  private companionTimer: NodeJS.Timeout | undefined;
  private companionReady: Promise<void> | undefined;
  private retry: Batch | undefined;
  private inflight: Promise<void> | undefined;
  private timer: NodeJS.Timeout | undefined;
  private timerAt = 0;
  private notBefore = 0;
  private stopped = false;
  private exitFlushed = false;
  private dropped = 0;

  constructor(options: ClientOptions = {}) {
    this.config = resolveConfig(options);
    this.log = createLogger(this.config.debug);
    this.companion = new CompanionState({
      capturePayloads: this.config.capturePayloadsRemote ? 'remote' : this.config.capturePayloads,
      surveys: this.config.surveys,
    });
    this.surveys = new Surveys(this.companion);
    this.serverNameFromConfig = this.config.serverName !== undefined;
    this.serverVersionFromConfig = this.config.serverVersion !== undefined;
    this.resource = {
      sdkName: SDK_NAME,
      sdkVersion: SDK_VERSION,
      sdkLanguage: SDK_LANGUAGE,
      serverName: this.config.serverName,
      serverVersion: this.config.serverVersion,
      instanceId: randomUUID(),
      attributes: { ...this.config.attributes },
    };
    if (!this.config.token) {
      this.active = false;
      this.log.debug('SANCHO_TOKEN is not set; telemetry is disabled');
      return;
    }
    if (!this.config.endpoint) {
      this.active = false;
      this.log.warn('SANCHO_TOKEN is set but SANCHO_ENDPOINT is not; telemetry is disabled');
      return;
    }
    this.active = true;
    exitHook.add(this);
    this.log.debug(`exporting to ${this.config.endpoint} (instance ${this.resource.instanceId})`);
    if (this.config.remoteConfig) {
      this.resource.attributes = { ...this.config.attributes, [ATTR_REVISION]: '0' };
      this.companionReady = this.refreshCompanion();
    }
  }

  /** Resolves once the first companion settings fetch finished (or failed). For tests and start-up hooks. */
  async companionLoaded(): Promise<void> {
    await this.companionReady;
  }

  /** Fetches the agent companion settings now and schedules the next poll. Never rejects. */
  async refreshCompanion(): Promise<void> {
    if (!this.enabled) return;
    let next = COMPANION_RETRY_MS;
    try {
      const doFetch = this.config.fetch ?? globalThis.fetch;
      const res = await doFetch(this.config.endpoint + COMPANION_PATH, {
        method: 'POST',
        headers: {
          'content-type': 'application/json',
          authorization: `Bearer ${this.config.token}`,
          'user-agent': `${SDK_NAME}/${SDK_VERSION}`,
        },
        body: JSON.stringify({ resource: this.resource, knownRevision: String(this.companion.revision) }),
        signal: AbortSignal.timeout(this.config.requestTimeoutMs),
      });
      let json: unknown;
      try {
        json = await res.json();
      } catch {
        json = undefined;
      }
      const code = typeof (json as { code?: unknown })?.code === 'string' ? (json as { code: string }).code : '';
      if (res.status === 404 || code === 'unimplemented') {
        this.log.debug('the collector has no agent companion settings; using local options only');
        return;
      }
      if (!res.ok) {
        this.log.debug(`companion settings fetch failed: HTTP ${res.status}${code ? ` ${code}` : ''}`);
      } else {
        const r = (json ?? {}) as GetCompanionConfigResponse;
        if (!r.notModified) {
          const revision = Number(r.revision ?? 0) || 0;
          this.companion.apply(revision, r.config ?? {});
          this.resource.attributes = { ...this.config.attributes, [ATTR_REVISION]: String(revision) };
          if (this.companion.blocked.length) this.resource.attributes[ATTR_CEILING] = this.companion.blocked.join(',');
          this.log.debug(`applied companion settings revision ${revision}`);
        }
        const poll = toNumber(r.pollAfterMs);
        next = poll ? Math.min(Math.max(poll, COMPANION_POLL_MIN_MS), COMPANION_POLL_MAX_MS) : COMPANION_RETRY_MS;
      }
    } catch (err) {
      this.log.debug(`companion settings fetch failed: ${errorMessage(err)}`);
    }
    if (!this.enabled) return;
    if (this.companionTimer) clearTimeout(this.companionTimer);
    this.companionTimer = setTimeout(() => {
      this.companionTimer = undefined;
      void this.refreshCompanion();
    }, next);
    this.companionTimer.unref();
  }

  /** @internal Hash of the newest catalog, and of each tool's definition in it. */
  catalogHash(): string | undefined {
    return this.lastCatalogHash;
  }

  /** @internal */
  toolHash(name: string): string | undefined {
    return this.toolHashes.get(name);
  }

  /**
   * @internal Queues a rating from the built-in feedback tool (ADR 0017). Returns false when it
   * was not recorded: one rating per event and source, repeats are dropped.
   */
  rate(input: FeedbackInput, extra: Partial<Feedback>): boolean {
    if (!this.enabled) return false;
    try {
      const key = `${input.eventId}|${input.attributes?.source ?? ''}`;
      if (this.rated.has(key)) return false;
      const fb = buildFeedback(input, this.recent);
      if (!fb) return false;
      this.rated.add(key);
      if (this.rated.size > MAX_RATED) this.rated.delete(this.rated.values().next().value!);
      if (fb.target === undefined) delete fb.target;
      if (this.lastCatalogHash) fb.catalogHash = this.lastCatalogHash;
      const th = fb.target ? this.toolHashes.get(fb.target) : undefined;
      if (th) fb.toolHash = th;
      this.queueFeedback({ ...fb, ...extra });
      return true;
    } catch (err) {
      this.log.debug(`rate failed: ${String(err)}`);
      return false;
    }
  }

  /** @internal Queues feedback built by the agent companion. */
  queueFeedback(fb: Feedback): void {
    if (!this.enabled) return;
    try {
      this.feedbackQueue.push(fb);
      if (this.feedbackQueue.length > MAX_FEEDBACK) this.feedbackQueue.shift();
      this.schedule(Date.now() + this.config.flushIntervalMs);
    } catch (err) {
      this.log.debug(`queueFeedback failed: ${String(err)}`);
    }
  }

  /** Fills the server name/version from the MCP server's own info unless set explicitly. */
  setServerInfo(name: string | undefined, version: string | undefined): void {
    if (!this.serverNameFromConfig && name && !this.resource.serverName) this.resource.serverName = name;
    if (!this.serverVersionFromConfig && version && !this.resource.serverVersion) this.resource.serverVersion = version;
  }

  /**
   * The `userId` / `accountId` / `traits` fields for an event recorded by hand: limits applied and
   * ids hashed per `hashIdentities` / `identitySalt`. Spread the result into the event. Never throws.
   */
  identityFields(identity: Identity | null | undefined): IdentityFields {
    try {
      return identityFields(identity, this.config);
    } catch (err) {
      this.log.debug(`identityFields failed: ${String(err)}`);
      return {};
    }
  }

  /** Queues one event. Oldest events are dropped when the queue is full. */
  record(event: McpEvent): void {
    if (!this.enabled) return;
    try {
      this.queue.push(event);
      this.recent.add(event.eventId, { target: event.target, sessionKey: event.sessionKey, requestId: event.jsonrpcRequestId });
      const overflow = this.queue.length - this.config.maxQueueSize;
      if (overflow > 0) {
        this.queue.splice(0, overflow);
        this.dropped += overflow;
        this.log.debug(`queue full; dropped ${overflow} oldest event(s) (${this.dropped} in total)`);
      }
      if (this.queue.length >= this.config.maxBatchSize) this.kick();
      else this.schedule(Date.now() + this.config.flushIntervalMs);
    } catch (err) {
      this.log.debug(`record failed: ${String(err)}`);
    }
  }

  /** Queues a catalog snapshot unless it has the same hash as the last one. */
  recordCatalog(snapshot: CatalogSnapshot): void {
    if (!this.enabled) return;
    try {
      if (snapshot.hash === this.lastCatalogHash) return;
      this.lastCatalogHash = snapshot.hash;
      this.toolHashes = new Map(snapshot.tools.map((t) => [t.name, toolHash(t)]));
      if (!this.companion.catalog()) return;
      this.catalogs.push(snapshot);
      if (this.catalogs.length > MAX_CATALOGS_PER_REQUEST) this.catalogs.shift();
      this.kick();
    } catch (err) {
      this.log.debug(`recordCatalog failed: ${String(err)}`);
    }
  }

  /**
   * Queues outcome feedback on a call (ADR 0015) and returns its id, or undefined when the
   * client is disabled or the input is invalid. Name the call with `eventId` (see
   * `currentEventId()`) or with `requestId` (+ `sessionKey`) of a call this process recorded
   * recently. Never throws.
   */
  feedback(input: FeedbackInput): string | undefined {
    if (!this.enabled) return undefined;
    try {
      const fb = buildFeedback(input, this.recent);
      if (!fb) {
        this.log.debug('feedback(): rating must be "positive" or "negative"; ignored');
        return undefined;
      }
      this.feedbackQueue.push(fb);
      if (this.feedbackQueue.length > MAX_FEEDBACK) {
        this.feedbackQueue.shift();
        this.log.debug('feedback queue full; dropped the oldest');
      }
      this.schedule(Date.now() + this.config.flushIntervalMs);
      return fb.feedbackId;
    } catch (err) {
      this.log.debug(`feedback failed: ${String(err)}`);
      return undefined;
    }
  }

  /** @internal True when this client recently recorded the call that `input` names. */
  knows(input: FeedbackInput): boolean {
    if (typeof input?.eventId === 'string') return this.recent.get(input.eventId) !== undefined;
    if (input?.requestId === undefined || input.requestId === null) return false;
    return this.recent.findByRequest(String(input.requestId), input.sessionKey) !== undefined;
  }

  /** Sends everything queued now. Resolves when done or when the collector is unreachable; never rejects. */
  async flush(): Promise<void> {
    if (!this.enabled) return;
    try {
      await this.pump(true);
    } catch (err) {
      this.log.debug(`flush failed: ${String(err)}`);
    }
  }

  /** Best-effort final flush (bounded by `timeoutMs`), then stops the client. Never rejects. */
  async shutdown(timeoutMs = EXIT_TIMEOUT_MS): Promise<void> {
    if (!this.active || this.stopped) return;
    exitHook.delete(this);
    this.clearTimer();
    if (this.companionTimer) clearTimeout(this.companionTimer);
    this.companionTimer = undefined;
    let t: NodeJS.Timeout | undefined;
    await Promise.race([
      this.flush(),
      new Promise<void>((resolve) => {
        t = setTimeout(resolve, timeoutMs);
        t.unref();
      }),
    ]);
    if (t) clearTimeout(t);
    this.stopped = true;
    this.queue = [];
    this.catalogs = [];
    this.feedbackQueue = [];
    this.retry = undefined;
  }

  /** @internal */
  flushOnExit(): void {
    // beforeExit fires again after async work completes; flush only once to avoid a loop.
    if (this.exitFlushed || !this.enabled) return;
    if (this.queue.length === 0 && this.catalogs.length === 0 && this.feedbackQueue.length === 0 && !this.retry) return;
    this.exitFlushed = true;
    this.clearTimer();
    void this.pump(true, EXIT_TIMEOUT_MS);
  }

  private kick(): void {
    this.schedule(0);
  }

  private schedule(at: number): void {
    if (this.stopped) return;
    at = Math.max(at, this.notBefore);
    if (this.timer && this.timerAt <= at) return;
    this.clearTimer();
    this.timerAt = at;
    this.timer = setTimeout(() => {
      this.timer = undefined;
      void this.pump(false);
    }, Math.max(0, at - Date.now()));
    this.timer.unref();
  }

  private clearTimer(): void {
    if (this.timer) clearTimeout(this.timer);
    this.timer = undefined;
  }

  private pump(force: boolean, timeoutMs?: number): Promise<void> {
    if (this.inflight) {
      // A send is running; after it, run again so a forced flush sees the newest events.
      return this.inflight.then(() => (force ? this.pump(force, timeoutMs) : undefined));
    }
    this.inflight = this.drain(force, timeoutMs).finally(() => {
      this.inflight = undefined;
    });
    return this.inflight;
  }

  private async drain(force: boolean, timeoutMs?: number): Promise<void> {
    while (this.enabled) {
      if (!force && Date.now() < this.notBefore) {
        this.schedule(this.notBefore);
        return;
      }
      const batch = this.retry ?? this.take();
      if (!batch) return;
      this.retry = undefined;
      const outcome = await this.send(batch, timeoutMs ?? this.config.requestTimeoutMs);
      switch (outcome.kind) {
        case 'ok':
          if (outcome.backoffMs > 0) this.notBefore = Date.now() + outcome.backoffMs;
          break;
        case 'drop':
          this.log.debug(`dropping batch of ${describe(batch)}: ${outcome.reason}`);
          break;
        case 'unauthenticated':
          this.stopped = true;
          this.queue = [];
          this.catalogs = [];
          this.feedbackQueue = [];
          this.clearTimer();
          exitHook.delete(this);
          this.log.warn(`the collector rejected SANCHO_TOKEN (${outcome.reason}); telemetry is stopped`);
          return;
        case 'retry': {
          const attempt = batch.attempt + 1;
          if (attempt >= MAX_ATTEMPTS) {
            this.log.debug(`giving up on batch of ${describe(batch)} after ${attempt} attempts: ${outcome.reason}`);
            break;
          }
          this.retry = { ...batch, attempt };
          const backoff = Math.max(outcome.backoffMs, backoffDelay(attempt));
          this.notBefore = Date.now() + backoff;
          this.log.debug(`export failed (${outcome.reason}); retrying in ${backoff} ms`);
          this.schedule(this.notBefore);
          return;
        }
      }
      // Keep going only while there is a full batch, or when flushing on request.
      if (!force && this.queue.length < this.config.maxBatchSize && this.catalogs.length === 0 && this.feedbackQueue.length === 0) {
        if (this.queue.length > 0) this.schedule(Date.now() + this.config.flushIntervalMs);
        return;
      }
    }
  }

  private take(): Batch | undefined {
    if (this.queue.length > 0 || this.catalogs.length > 0) {
      const events = this.queue.splice(0, MAX_EVENTS_PER_REQUEST);
      const catalogs = this.catalogs.splice(0, MAX_CATALOGS_PER_REQUEST);
      return { events, catalogs, feedback: [], attempt: 0 };
    }
    if (this.feedbackQueue.length > 0) {
      return { events: [], catalogs: [], feedback: this.feedbackQueue.splice(0, MAX_FEEDBACK), attempt: 0 };
    }
    return undefined;
  }

  private async send(batch: Batch, timeoutMs: number): Promise<Outcome> {
    const isFeedback = batch.feedback.length > 0;
    const body: ExportRequest | ExportFeedbackRequest = isFeedback
      ? { resource: this.resource, feedback: batch.feedback }
      : { resource: this.resource, events: batch.events, catalogs: batch.catalogs };
    const doFetch = this.config.fetch ?? globalThis.fetch;
    let res: Response;
    try {
      res = await doFetch(this.config.endpoint + (isFeedback ? EXPORT_FEEDBACK_PATH : EXPORT_PATH), {
        method: 'POST',
        headers: {
          'content-type': 'application/json',
          authorization: `Bearer ${this.config.token}`,
          'user-agent': `${SDK_NAME}/${SDK_VERSION}`,
        },
        body: JSON.stringify(body),
        signal: AbortSignal.timeout(timeoutMs),
      });
    } catch (err) {
      return { kind: 'retry', backoffMs: 0, reason: `network error: ${errorMessage(err)}` };
    }
    let json: unknown;
    try {
      json = await res.json();
    } catch {
      json = undefined;
    }
    if (res.ok && isFeedback) {
      const r = (json ?? {}) as ExportFeedbackResponse;
      this.log.debug(`exported ${r.acceptedFeedback ?? 0} feedback item(s)`);
      for (const rej of r.rejectedFeedback ?? []) this.log.debug(`feedback ${rej.eventId} rejected: ${rej.reason}`);
      return { kind: 'ok', backoffMs: toNumber(r.backoffMs) };
    }
    if (res.ok) {
      const r = (json ?? {}) as ExportResponse;
      this.log.debug(`exported ${r.acceptedEvents ?? 0} event(s), ${batch.catalogs.length} catalog(s)`);
      for (const rej of r.rejectedEvents ?? []) this.log.debug(`event ${rej.eventId} rejected: ${rej.reason}`);
      return { kind: 'ok', backoffMs: toNumber(r.backoffMs) };
    }
    const code = typeof (json as { code?: unknown })?.code === 'string' ? (json as { code: string }).code : '';
    const message = typeof (json as { message?: unknown })?.message === 'string' ? (json as { message: string }).message : '';
    const reason = `HTTP ${res.status}${code ? ` ${code}` : ''}${message ? `: ${message}` : ''}`;
    const retryAfter = retryAfterMs(res.headers.get('retry-after'));
    if (code === 'unauthenticated' || (!code && res.status === 401)) return { kind: 'unauthenticated', reason };
    // A collector without ExportFeedback (older than ADR 0015).
    if (code === 'unimplemented' || res.status === 404) return { kind: 'drop', reason };
    if (code === 'unavailable' || code === 'resource_exhausted' || [429, 502, 503, 504].includes(res.status)) {
      return { kind: 'retry', backoffMs: retryAfter, reason };
    }
    if (code === 'invalid_argument' || res.status < 500) return { kind: 'drop', reason };
    return { kind: 'retry', backoffMs: retryAfter, reason };
  }
}

/** One process-wide beforeExit listener for all clients: flush what is left once the event loop is empty. */
const exitHook = {
  clients: new Set<SanchoClient>(),
  listening: false,
  add(c: SanchoClient) {
    this.clients.add(c);
    if (!this.listening) {
      this.listening = true;
      process.on('beforeExit', () => {
        for (const client of this.clients) client.flushOnExit();
      });
    }
  },
  delete(c: SanchoClient) {
    this.clients.delete(c);
  },
};

function toolHash(t: { name: string; title?: string; description?: string; inputSchemaJson?: string; outputSchemaJson?: string }): string {
  return createHash('sha256')
    .update(JSON.stringify([t.name, t.title ?? '', t.description ?? '', t.inputSchemaJson ?? '', t.outputSchemaJson ?? '']))
    .digest('hex')
    .slice(0, 32);
}

function describe(batch: Batch): string {
  return batch.feedback.length > 0 ? `${batch.feedback.length} feedback item(s)` : `${batch.events.length} event(s)`;
}

function backoffDelay(attempt: number): number {
  const base = Math.min(MAX_BACKOFF_MS, BASE_BACKOFF_MS * 2 ** (attempt - 1));
  return Math.round(base * (0.8 + Math.random() * 0.4));
}

function retryAfterMs(header: string | null): number {
  if (!header) return 0;
  const secs = Number(header);
  if (Number.isFinite(secs)) return Math.max(0, secs * 1000);
  const at = Date.parse(header);
  return Number.isFinite(at) ? Math.max(0, at - Date.now()) : 0;
}

function toNumber(v: unknown): number {
  const n = typeof v === 'string' ? Number(v) : typeof v === 'number' ? v : 0;
  return Number.isFinite(n) && n > 0 ? n : 0;
}

function errorMessage(err: unknown): string {
  if (err instanceof Error) return err.cause instanceof Error ? `${err.message} (${err.cause.message})` : err.message;
  return String(err);
}
