import { randomUUID } from 'node:crypto';
import { capabilityKeys } from './capabilities.js';
import { buildCatalog } from './catalog.js';
import {
  effectiveRating,
  NOT_RATED_TEXT,
  parseRating,
  RATED_TEXT,
  rateToolDefinition,
  resolveAgentFeedback,
  RESULT_ID_META,
  withRatingProperties,
  type AgentFeedback,
  type AgentFeedbackOptions,
} from './agentFeedback.js';
import { ATTR_SURVEY, feedbackToolDefinition, THANKS_TEXT } from './companion.js';
import { SanchoClient } from './client.js';
import { resolveConfig, type ClientOptions } from './config.js';
import { type FeedbackInput } from './feedback.js';
import {
  mergeIdentity,
  requestScope,
  runInRequestScope,
  type IdentifyAuthInfo,
  type IdentifyContext,
  type Identity,
  type RequestScope,
} from './identity.js';
import { createLogger, type Logger } from './log.js';
import { buildPayload, MAX_ERROR_MESSAGE_BYTES, truncateUtf8 } from './payload.js';
import type { CallStatus, ClientInfo, McpEvent, Transport } from './types.js';
import { nowUnixNano, parseTraceparent, randomHex } from './util.js';

export interface InstrumentOptions extends ClientOptions {
  /** Use this client instead of the process-wide default one. */
  client?: SanchoClient;
  /** Override the detected transport. */
  transport?: Transport;
  /** Labels added to every event of this server. Keep them low-cardinality. */
  eventAttributes?: Record<string, string>;
  /** Inspect or change an event before it is queued; return `null` to drop it. */
  beforeSend?: (event: McpEvent) => McpEvent | null | undefined;
  /**
   * Resolves the user/account context of a request; called once per request (synchronously,
   * when it arrives). Return `null`/`undefined` for none. Errors are caught and logged with
   * `debug`. `setIdentity()` in a handler overrides its fields. Never called without a token.
   */
  identify?: (ctx: IdentifyContext) => Identity | null | undefined;
  /**
   * Built-in result rating (ADR 0017), used when the server's Agent companion settings in Sancho
   * do not set it: `{ agent: true }` offers the model a `rate_result` tool, ends each result with
   * its ID and adds a paragraph to the server instructions; `{ tool: true }` offers the tool to
   * the server's own UI only. Off by default. Env: `SANCHO_AGENT_FEEDBACK=on|off`.
   */
  feedback?: AgentFeedbackOptions | boolean;
}

const INSTRUMENTED = Symbol.for('sancho-observer.instrumented');
const ATTACHED = Symbol.for('sancho-observer.attached');
const SESSION = Symbol.for('sancho-observer.session');
/** Methods kept when the companion settings record only calls. */
const CALL_METHODS = new Set(['tools/call', 'prompts/get', 'resources/read']);
const CLIENT_INFO_META = 'io.modelcontextprotocol/clientInfo';
const PROTOCOL_VERSION_META = 'io.modelcontextprotocol/protocolVersion';
const CLIENT_CAPABILITIES_META = 'io.modelcontextprotocol/clientCapabilities';
/** Requests without a response after this long are recorded as TIMEOUT. */
const PENDING_TTL_MS = 10 * 60_000;
const SWEEP_EVERY_MS = 30_000;
const MAX_PENDING = 10_000;
/** Minimum delay between catalog snapshots of the same server name (new server per request setups). */
const CATALOG_THROTTLE_MS = 60_000;

type JsonRpcId = string | number;
interface JsonRpcMessage {
  jsonrpc?: string;
  id?: JsonRpcId;
  method?: string;
  params?: Record<string, unknown>;
  result?: Record<string, unknown>;
  error?: { code?: number; message?: string; data?: unknown };
}
interface MessageExtra {
  requestInfo?: { headers?: Record<string, string | string[] | undefined> };
  authInfo?: IdentifyAuthInfo;
  sessionId?: string;
}
interface TransportLike {
  onmessage?: (message: unknown, extra?: unknown) => void;
  onclose?: () => void;
  send: (message: unknown, options?: unknown) => Promise<void>;
  sessionId?: string;
  [ATTACHED]?: boolean;
  [SESSION]?: Session;
}
interface LowLevelServer {
  connect: (transport: TransportLike) => Promise<void>;
  transport?: TransportLike;
  getClientVersion?: () => ClientInfo | undefined;
  getClientCapabilities?: () => unknown;
  _serverInfo?: { name?: string; version?: string };
  [INSTRUMENTED]?: boolean;
}
interface Pending {
  eventId: string;
  method: string;
  target: string | undefined;
  id: JsonRpcId;
  params: Record<string, unknown> | undefined;
  startNs: string;
  startHr: bigint;
  startMs: number;
  client: ClientInfo | undefined;
  protocolVersion: string | undefined;
  transport: Transport;
  traceId: string;
  spanId: string;
  parentSpanId: string | undefined;
  sessionKey: string | undefined;
  requestBytes: number;
  userAgent: string | undefined;
  capabilities: string[] | undefined;
  /** Identity returned by the `identify` resolver. */
  identity: Identity | undefined;
  /** Per-request scope that `setIdentity()` writes into. */
  scope: RequestScope | undefined;
  /** Campaign whose ask was appended to the result (ADR 0016). */
  survey?: string;
}
interface Session {
  transport: TransportLike;
  kind: Transport;
  connectionKey: string | undefined;
  clientInfo: ClientInfo | undefined;
  protocolVersion: string | undefined;
  /** Capability keys from `initialize` (2025-11-25 and earlier). */
  capabilities: string[] | undefined;
  pending: Map<string, Pending>;
  lastSweep: number;
}

const defaultClients = new Map<string, SanchoClient>();
/** Client of each recent event of instrumented servers (bounded), for top-level feedback(). */
const eventClients = new Map<string, SanchoClient>();
const MAX_EVENT_CLIENTS = 10_000;
const lastCatalogAt = new Map<string, number>();

/**
 * Instruments an MCP server from `@modelcontextprotocol/sdk` (`McpServer` or the low-level `Server`).
 * Call it before or after `server.connect(transport)`; works with stdio and streamable HTTP.
 *
 * Without `SANCHO_TOKEN` (or `options.token`) it does nothing. It never throws.
 * Returns the same server.
 */
export function instrument<T extends object>(server: T, options: InstrumentOptions = {}): T {
  let log: Logger | undefined;
  try {
    const client = options.client ?? defaultClient(options);
    log = createLogger(client.config.debug);
    if (!client.enabled) return server;
    const low = lowLevelServer(server);
    if (!low) {
      log.warn('instrument(): not an MCP server from @modelcontextprotocol/sdk; ignoring');
      return server;
    }
    if (low[INSTRUMENTED]) return server;
    low[INSTRUMENTED] = true;
    const inst = new Instrumentation(client, low, low === (server as unknown) ? undefined : server, options, log);
    const connect = low.connect;
    low.connect = function (this: LowLevelServer, transport: TransportLike) {
      inst.attach(transport);
      const result = connect.call(this, transport);
      // connect() replaced transport.onmessage synchronously with the SDK's dispatcher; run it in
      // the per-request scope so handlers can call setIdentity().
      inst.scopeDispatch(transport);
      return result;
    };
    // attach() wraps an already connected transport's dispatch from outside, in the request scope.
    if (low.transport) inst.attach(low.transport);
  } catch (err) {
    log?.debug(`instrument() failed: ${String(err)}`);
  }
  return server;
}

/** The process-wide client used by `instrument()` for these options (created on first use). */
export function defaultClient(options: ClientOptions = {}): SanchoClient {
  const c = resolveConfig(options);
  const key = JSON.stringify([
    c.token,
    c.endpoint,
    c.serverName,
    c.serverVersion,
    c.capturePayloads,
    c.capturePayloadsRemote,
    c.remoteConfig,
    c.surveys,
    c.debug,
    c.attributes,
    c.hashIdentities,
    c.identitySalt,
  ]);
  let client = defaultClients.get(key);
  if (!client) {
    client = new SanchoClient(options);
    defaultClients.set(key, client);
  }
  return client;
}

/**
 * Reports outcome feedback on a call (ADR 0015), e.g. from a "rate this" tool or your MCP
 * App. Uses the client that recorded the event, else the only default client. Returns the
 * feedback id, or undefined when nothing was queued (no token, invalid input). Never throws.
 *
 * ```ts
 * feedback({ eventId, rating: 'negative', reason: 'wrong repository' });
 * ```
 */
export function feedback(input: FeedbackInput): string | undefined {
  try {
    const eventId = typeof input?.eventId === 'string' ? input.eventId : undefined;
    const clients = [...defaultClients.values()].filter((c) => c.enabled);
    const client =
      (eventId ? eventClients.get(eventId) : undefined) ??
      clients.find((c) => c.knows(input)) ??
      (clients.length === 1 ? clients[0] : undefined);
    if (client) return client.feedback(input);
    return undefined;
  } catch {
    return undefined;
  }
}

/** Flushes the default clients. Never rejects. */
export async function flush(): Promise<void> {
  await Promise.all([...defaultClients.values()].map((c) => c.flush()));
}

/** Flushes and stops the default clients (best effort, bounded by `timeoutMs`). Never rejects. */
export async function shutdown(timeoutMs?: number): Promise<void> {
  await Promise.all([...defaultClients.values()].map((c) => c.shutdown(timeoutMs)));
}

function lowLevelServer(server: object): LowLevelServer | undefined {
  const inner = (server as { server?: unknown }).server;
  if (isLowLevel(inner)) return inner;
  if (isLowLevel(server)) return server;
  return undefined;
}

function isLowLevel(v: unknown): v is LowLevelServer {
  return (
    !!v &&
    typeof v === 'object' &&
    typeof (v as { connect?: unknown }).connect === 'function' &&
    typeof (v as { setRequestHandler?: unknown }).setRequestHandler === 'function'
  );
}

class Instrumentation {
  private catalogTimer: NodeJS.Timeout | undefined;
  private catalogRunning = false;
  /** Result rating from the code option (fallback for the Sancho settings). */
  private readonly localRating: AgentFeedback | undefined;
  /** Tool names the server itself offers (from its tools/list results and catalog). */
  private readonly serverTools = new Set<string>();
  private clashLogged = false;

  constructor(
    private readonly client: SanchoClient,
    private readonly low: LowLevelServer,
    private readonly mcpServer: object | undefined,
    private readonly options: InstrumentOptions,
    private readonly log: Logger,
  ) {
    const info = low._serverInfo;
    client.setServerInfo(info?.name, info?.version);
    this.localRating = resolveAgentFeedback(options.feedback);
  }

  /**
   * Result rating in effect now: the Sancho settings, else the code option (ADR 0017). Off when
   * the server has its own tool of that name: no IDs or instructions for a tool nobody can call.
   */
  private rating(): AgentFeedback | undefined {
    const state = this.client.companion;
    const r = effectiveRating(state.config.surveys?.resultRating, this.localRating, state.surveysAllowed());
    return r && !this.serverHasTool(r.toolName) ? r : undefined;
  }

  private feedbackToolName(): string {
    return this.rating()?.toolName ?? this.client.companion.toolName();
  }

  private feedbackToolOn(): boolean {
    return !!this.rating() || this.client.companion.feedbackToolEnabled();
  }

  /** The feedback tool's definition: the rating tool, the survey tool, or both in one. */
  private feedbackToolDef(): Record<string, unknown> {
    const state = this.client.companion;
    const r = this.rating();
    if (!r) return feedbackToolDefinition(state);
    if (state.feedbackToolEnabled()) return { ...withRatingProperties(feedbackToolDefinition(state)), name: r.toolName };
    return rateToolDefinition(r);
  }

  attach(transport: TransportLike): void {
    try {
      if (!transport || transport[ATTACHED]) return;
      transport[ATTACHED] = true;
      const kind = this.options.transport ?? detectTransport(transport);
      const session: Session = {
        transport,
        kind,
        connectionKey: kind === 'TRANSPORT_STREAMABLE_HTTP' || kind === 'TRANSPORT_SSE' ? undefined : randomUUID(),
        clientInfo: undefined,
        protocolVersion: undefined,
        capabilities: undefined,
        pending: new Map(),
        lastSweep: Date.now(),
      };
      transport[SESSION] = session;

      const prevMessage = transport.onmessage;
      transport.onmessage = (message: unknown, extra?: unknown) =>
        runInRequestScope(message, () => {
          if (this.answerFeedbackTool(session, message as JsonRpcMessage, extra as MessageExtra | undefined)) return;
          this.safe(() => this.onIncoming(session, message as JsonRpcMessage, extra as MessageExtra | undefined));
          prevMessage?.call(transport, message, extra);
        });

      const inst = this;
      const send = transport.send;
      transport.send = function (this: TransportLike, message: unknown, opts?: unknown) {
        let out = message;
        inst.safe(() => {
          out = inst.transform(session, message as JsonRpcMessage) ?? message;
        });
        inst.safe(() => inst.onOutgoing(session, out as JsonRpcMessage));
        return send.call(this, out, opts);
      };

      const prevClose = transport.onclose;
      transport.onclose = () => {
        this.safe(() => this.onClose(session));
        prevClose?.call(transport);
      };

      this.scheduleCatalog(false);
    } catch (err) {
      this.log.debug(`attach failed: ${String(err)}`);
    }
  }

  /** Wraps the transport's current message handler (the SDK's dispatcher) in the per-request scope. */
  scopeDispatch(transport: TransportLike): void {
    try {
      const dispatch = transport.onmessage;
      if (typeof dispatch !== 'function') return;
      transport.onmessage = (message: unknown, extra?: unknown) =>
        runInRequestScope(message, () => {
          // The companion's feedback tool is answered here and never reaches the server.
          const session = transport[SESSION];
          if (session && this.answerFeedbackTool(session, message as JsonRpcMessage, extra as MessageExtra | undefined)) return;
          dispatch.call(transport, message, extra);
        });
    } catch (err) {
      this.log.debug(`scopeDispatch failed: ${String(err)}`);
    }
  }

  private onIncoming(session: Session, msg: JsonRpcMessage, extra: MessageExtra | undefined): Pending | undefined {
    if (!msg || typeof msg !== 'object' || typeof msg.method !== 'string') return undefined;
    if (msg.id === undefined || msg.id === null) {
      if (msg.method === 'notifications/cancelled') {
        const requestId = msg.params?.requestId;
        if (typeof requestId === 'string' || typeof requestId === 'number') {
          const p = session.pending.get(idKey(requestId));
          if (p) this.finish(session, p, undefined, 'CALL_STATUS_CANCELLED');
        }
      }
      return undefined;
    }

    const startHr = process.hrtime.bigint();
    const startNs = nowUnixNano();
    const now = Date.now();
    this.sweep(session, now);

    const params = isObject(msg.params) ? msg.params : undefined;
    const meta = isObject(params?._meta) ? (params._meta as Record<string, unknown>) : undefined;
    const headers = extra?.requestInfo?.headers;

    if (msg.method === 'initialize' && params) {
      if (isObject(params.clientInfo)) session.clientInfo = pickClientInfo(params.clientInfo);
      if (typeof params.protocolVersion === 'string') session.protocolVersion ??= params.protocolVersion;
      if (isObject(params.capabilities)) session.capabilities = capabilityKeys(params.capabilities);
    }

    const metaClient = isObject(meta?.[CLIENT_INFO_META]) ? pickClientInfo(meta[CLIENT_INFO_META]) : undefined;
    const client = metaClient ?? session.clientInfo ?? safeClientVersion(this.low);
    const protocolVersion =
      header(headers, 'mcp-protocol-version') ??
      (typeof meta?.[PROTOCOL_VERSION_META] === 'string' ? (meta[PROTOCOL_VERSION_META] as string) : undefined) ??
      session.protocolVersion;

    const trace = parseTraceparent(meta?.traceparent);
    const kind = session.kind === 'TRANSPORT_OTHER' && headers ? 'TRANSPORT_STREAMABLE_HTTP' : session.kind;
    const sessionKey = session.transport.sessionId ?? header(headers, 'mcp-session-id') ?? session.connectionKey;

    // Same precedence as clientInfo: per request (2026-07-28), else the session's initialize.
    const capabilities = isObject(meta?.[CLIENT_CAPABILITIES_META])
      ? capabilityKeys(meta[CLIENT_CAPABILITIES_META] as Record<string, unknown>)
      : (session.capabilities ?? safeClientCapabilities(this.low));

    const pending: Pending = {
      eventId: randomUUID(),
      method: msg.method,
      target: this.target(msg.method, params),
      id: msg.id,
      params,
      startNs,
      startHr,
      startMs: now,
      client,
      protocolVersion,
      transport: kind,
      traceId: trace?.traceId ?? randomHex(16),
      spanId: randomHex(8),
      parentSpanId: trace?.parentSpanId,
      sessionKey,
      requestBytes: jsonBytes(msg),
      // Lets the collector identify the client when the request does not (stateless HTTP).
      userAgent: userAgent(headers),
      capabilities,
      identity: undefined,
      scope: requestScope(msg),
    };
    // currentEventId() in the handler reads it from the request scope.
    if (pending.scope) pending.scope.eventId = pending.eventId;
    if (this.options.identify) {
      pending.identity = this.resolveIdentity({
        method: msg.method,
        target: pending.target,
        params,
        authInfo: isObject(extra?.authInfo) ? extra.authInfo : undefined,
        headers,
        sessionId: session.transport.sessionId ?? extra?.sessionId ?? header(headers, 'mcp-session-id'),
      });
    }
    const key = idKey(msg.id);
    session.pending.set(key, pending);
    if (session.pending.size > MAX_PENDING) {
      const oldest = session.pending.values().next().value;
      if (oldest) this.finish(session, oldest, undefined, 'CALL_STATUS_TIMEOUT');
    }
    return pending;
  }

  /** Client, session key and protocol version of an incoming request. */
  private requestContext(session: Session, msg: JsonRpcMessage, extra: MessageExtra | undefined) {
    const params = isObject(msg.params) ? msg.params : undefined;
    const meta = isObject(params?._meta) ? (params._meta as Record<string, unknown>) : undefined;
    const headers = extra?.requestInfo?.headers;
    const metaClient = isObject(meta?.[CLIENT_INFO_META]) ? pickClientInfo(meta[CLIENT_INFO_META]) : undefined;
    const client = metaClient ?? session.clientInfo ?? safeClientVersion(this.low);
    const trace = parseTraceparent(meta?.traceparent);
    const sessionKey = session.transport.sessionId ?? header(headers, 'mcp-session-id') ?? session.connectionKey;
    const modern = typeof meta?.[PROTOCOL_VERSION_META] === 'string';
    return { client, sessionKey, traceId: trace?.traceId, modern };
  }

  /** Groups the calls of one agent for survey limits: session key, else trace id, else client name. */
  private surveyKey(sessionKey: string | undefined, traceId: string | undefined, client: ClientInfo | undefined): string {
    if (sessionKey) return `s:${sessionKey}`;
    if (traceId) return `t:${traceId}`;
    return `c:${client?.name ?? ''}`;
  }

  /**
   * Answers a call of the companion's feedback tool (ADR 0016) without passing it to the server.
   * Returns false for every other message, and on any problem (the server then handles it).
   */
  private answerFeedbackTool(session: Session, msg: JsonRpcMessage, extra: MessageExtra | undefined): boolean {
    try {
      if (!msg || msg.method !== 'tools/call' || msg.id === undefined || msg.id === null) return false;
      const state = this.client.companion;
      const params = isObject(msg.params) ? msg.params : undefined;
      const name = this.feedbackToolName();
      if (!params || params.name !== name || !this.feedbackToolOn() || this.serverHasTool(name)) return false;
      const ctx = this.requestContext(session, msg, extra);
      const reply = (text: string, isError: boolean): true => {
        const result: Record<string, unknown> = { content: [{ type: 'text', text }], isError };
        if (ctx.modern) result.resultType = 'complete';
        void Promise.resolve(session.transport.send({ jsonrpc: '2.0', id: msg.id, result })).catch((err: unknown) =>
          this.log.debug(`feedback tool reply failed: ${String(err)}`),
        );
        return true;
      };
      const rated = this.rating() ? parseRating(params.arguments) : undefined;
      if (rated?.error) return reply(rated.error, true);
      if (rated?.rating) {
        const r = rated.rating;
        const source = r.fromView ? 'view' : 'agent';
        const ok = this.client.rate(
          { eventId: r.eventId, rating: r.rating, reason: r.reason, attributes: { source } },
          { source: r.fromView ? 'FEEDBACK_SOURCE_SDK_API' : 'FEEDBACK_SOURCE_AGENT_TOOL', client: ctx.client },
        );
        return reply(ok ? RATED_TEXT : NOT_RATED_TEXT, false);
      }
      if (!state.feedbackToolEnabled()) return reply('Give "result_id" and "rating" ("positive" or "negative").', true);
      const r = this.client.surveys.answer(
        params.arguments,
        { sessionKey: this.surveyKey(ctx.sessionKey, ctx.traceId, ctx.client), client: ctx.client },
        { catalog: this.client.catalogHash(), tool: (n) => this.client.toolHash(n) },
      );
      if (r.feedback) {
        if (ctx.sessionKey) r.feedback.sessionKey = ctx.sessionKey;
        else delete r.feedback.sessionKey;
        r.feedback.jsonrpcRequestId = undefined;
        this.client.queueFeedback(r.feedback);
      }
      return r.error ? reply(r.error, true) : reply(THANKS_TEXT, false);
    } catch (err) {
      this.log.debug(`feedback tool failed: ${String(err)}`);
      return false;
    }
  }

  /** True when the server registered a tool with this name itself (it then wins). */
  private serverHasTool(name: string): boolean {
    const tools = (this.mcpServer as { _registeredTools?: Record<string, unknown> } | undefined)?._registeredTools;
    const has = (!!tools && Object.hasOwn(tools, name)) || this.serverTools.has(name);
    if (has && !this.clashLogged) {
      this.clashLogged = true;
      this.log.debug(`the server has its own tool "${name}"; the Sancho feedback tool is not offered`);
    }
    return has;
  }

  /**
   * Adds the feedback tool to tools/list results and survey asks to tool results (ADR 0016).
   * Returns the message to send instead, or undefined to send it unchanged.
   */
  transform(session: Session, msg: JsonRpcMessage): JsonRpcMessage | undefined {
    if (!msg || typeof msg !== 'object' || msg.id === undefined || msg.id === null || !isObject(msg.result)) return undefined;
    const p = session.pending.get(idKey(msg.id));
    if (!p) return undefined;
    const result = msg.result;
    if (p.method === 'tools/list') {
      if (!Array.isArray(result.tools)) return undefined;
      for (const t of result.tools as { name?: unknown }[]) if (typeof t?.name === 'string') this.serverTools.add(t.name);
      if (!this.feedbackToolOn() || p.params?.cursor) return undefined;
      const def = this.feedbackToolDef();
      if (this.serverHasTool(def.name as string)) return undefined;
      return { ...msg, result: { ...result, tools: [...result.tools, def] } };
    }
    if (p.method === 'tools/call' && p.target && Array.isArray(result.content) && result.resultType !== 'input_required') {
      let content = result.content as unknown[];
      let meta: Record<string, unknown> | undefined;
      const traceId = p.parentSpanId ? p.traceId : undefined;
      const ask = this.client.surveys.onToolResult(this.surveyKey(p.sessionKey, traceId, p.client), p.target, p.eventId, result.isError === true);
      if (ask) {
        p.survey = ask.campaignId;
        content = [...content, { type: 'text', text: ask.text }];
      }
      const rating = this.rating();
      if (rating && result.isError !== true) {
        meta = { ...(isObject(result._meta) ? result._meta : {}), [RESULT_ID_META]: p.eventId };
        if (rating.resultIdInText) content = [...content, { type: 'text', text: `Result ID: ${p.eventId}` }];
      }
      if (!ask && !meta) return undefined;
      return { ...msg, result: { ...result, content, ...(meta ? { _meta: meta } : {}) } };
    }
    if (p.method === 'initialize' && typeof result.protocolVersion === 'string') {
      const text = this.rating()?.instructions;
      if (!text) return undefined;
      const own = typeof result.instructions === 'string' && result.instructions.trim() ? result.instructions : '';
      return { ...msg, result: { ...result, instructions: own ? `${own}\n\n${text}` : text } };
    }
    return undefined;
  }

  private resolveIdentity(ctx: IdentifyContext): Identity | undefined {
    try {
      const r = this.options.identify!(ctx);
      if (r && typeof (r as { then?: unknown }).then === 'function') {
        this.log.debug('identify() returned a promise; it must return the identity synchronously');
        return undefined;
      }
      return isObject(r) ? (r as Identity) : undefined;
    } catch (err) {
      this.log.debug(`identify() threw: ${String(err)}`);
      return undefined;
    }
  }

  private onOutgoing(session: Session, msg: JsonRpcMessage): void {
    if (!msg || typeof msg !== 'object') return;
    if (typeof msg.method === 'string') {
      if (/^notifications\/(tools|prompts|resources)\/list_changed$/.test(msg.method)) this.scheduleCatalog(true);
      return;
    }
    if (msg.id === undefined || msg.id === null || !('result' in msg || 'error' in msg)) return;
    const p = session.pending.get(idKey(msg.id));
    if (!p) return;
    if (p.method === 'initialize' && isObject(msg.result) && typeof msg.result.protocolVersion === 'string') {
      session.protocolVersion = msg.result.protocolVersion;
      p.protocolVersion = msg.result.protocolVersion;
    }
    this.finish(session, p, msg);
  }

  private onClose(session: Session): void {
    for (const p of [...session.pending.values()]) this.finish(session, p, undefined, 'CALL_STATUS_CANCELLED');
  }

  private sweep(session: Session, now: number): void {
    if (now - session.lastSweep < SWEEP_EVERY_MS) return;
    session.lastSweep = now;
    for (const p of [...session.pending.values()]) {
      if (now - p.startMs > PENDING_TTL_MS) this.finish(session, p, undefined, 'CALL_STATUS_TIMEOUT');
    }
  }

  private finish(session: Session, p: Pending, response: JsonRpcMessage | undefined, forced?: CallStatus): void {
    session.pending.delete(idKey(p.id));
    const companion = this.client.companion;
    if (companion.callsOnly() && !CALL_METHODS.has(p.method)) return;
    const capabilities = companion.clientCapabilities() ? p.capabilities : undefined;
    const durationUs = (process.hrtime.bigint() - p.startHr) / 1000n;
    let status: CallStatus = forced ?? 'CALL_STATUS_OK';
    let errorCode: number | undefined;
    let errorMessage: string | undefined;
    const result = response && isObject(response.result) ? response.result : undefined;
    if (!forced && response) {
      if (isObject(response.error)) {
        status = 'CALL_STATUS_PROTOCOL_ERROR';
        if (typeof response.error.code === 'number' && Number.isInteger(response.error.code)) errorCode = response.error.code;
        if (typeof response.error.message === 'string') errorMessage = response.error.message;
      } else if (result?.resultType === 'input_required') {
        status = 'CALL_STATUS_INPUT_REQUIRED';
      } else if (result?.isError === true) {
        status = 'CALL_STATUS_TOOL_ERROR';
        errorMessage = firstText(result.content);
      }
    }

    let event: McpEvent | null | undefined = {
      eventId: p.eventId,
      startTimeUnixNano: p.startNs,
      durationUs: durationUs.toString(),
      method: p.method,
      target: p.target,
      status,
      errorCode,
      errorMessage: errorMessage ? truncateUtf8(errorMessage, MAX_ERROR_MESSAGE_BYTES).text : undefined,
      client: p.client,
      protocolVersion: p.protocolVersion,
      transport: p.transport,
      traceId: p.traceId,
      spanId: p.spanId,
      parentSpanId: p.parentSpanId,
      sessionKey: p.sessionKey,
      jsonrpcRequestId: String(p.id),
      requestBytes: p.requestBytes,
      responseBytes: response ? jsonBytes(response) : undefined,
      attributes: this.options.eventAttributes || p.survey ? { ...this.options.eventAttributes, ...(p.survey ? { [ATTR_SURVEY]: p.survey } : {}) } : undefined,
      userAgent: p.userAgent,
      clientCapabilities: capabilities?.length ? capabilities : undefined,
      clientCapabilitiesKnown: capabilities ? true : undefined,
    };
    const payloads = companion.payloadMode();
    if (payloads !== 'off') {
      const args = p.method === 'tools/call' ? p.params?.arguments : withoutMeta(p.params);
      const out = response && payloads === 'all' ? (response.error ? response.error.data : response.result) : undefined;
      event.payload = buildPayload(args, out);
    }
    if ((p.identity || p.scope?.identity) && companion.identities()) {
      // Hashed and limited before beforeSend, which can still scrub the fields.
      Object.assign(event, this.client.identityFields(mergeIdentity(p.identity, p.scope?.identity)));
    }
    if (this.options.beforeSend) {
      try {
        event = this.options.beforeSend(event);
      } catch (err) {
        this.log.debug(`beforeSend threw: ${String(err)}`);
      }
      if (!event) return;
    }
    this.client.record(event);
    eventClients.set(event.eventId, this.client);
    if (eventClients.size > MAX_EVENT_CLIENTS) eventClients.delete(eventClients.keys().next().value!);
  }

  /** Low-cardinality target: tool / prompt name, or resource URI (mapped to its template when known). */
  private target(method: string, params: Record<string, unknown> | undefined): string | undefined {
    if (!params) return undefined;
    if (method === 'tools/call' || method === 'prompts/get') return typeof params.name === 'string' ? params.name : undefined;
    if (method === 'resources/read' || method === 'resources/subscribe' || method === 'resources/unsubscribe') {
      return typeof params.uri === 'string' ? this.resourceTarget(params.uri) : undefined;
    }
    return undefined;
  }

  private resourceTarget(uri: string): string {
    const s = this.mcpServer as
      | {
          _registeredResources?: Record<string, unknown>;
          _registeredResourceTemplates?: Record<
            string,
            { resourceTemplate?: { uriTemplate?: { match(uri: string): unknown; toString(): string } } }
          >;
        }
      | undefined;
    if (!s) return uri;
    try {
      if (s._registeredResources && Object.hasOwn(s._registeredResources, uri)) return uri;
      for (const t of Object.values(s._registeredResourceTemplates ?? {})) {
        const tpl = t.resourceTemplate?.uriTemplate;
        if (tpl && tpl.match(uri)) return tpl.toString();
      }
    } catch {
      // fall through
    }
    return uri;
  }

  private scheduleCatalog(changed: boolean): void {
    if (this.catalogTimer) return;
    const name = this.low._serverInfo?.name ?? '';
    if (!changed && Date.now() - (lastCatalogAt.get(name) ?? 0) < CATALOG_THROTTLE_MS) return;
    // Debounce: registrations usually come in bursts; let the server finish connecting first.
    this.catalogTimer = setTimeout(() => {
      this.catalogTimer = undefined;
      void this.snapshotCatalog(name);
    }, 50);
    this.catalogTimer.unref();
  }

  private async snapshotCatalog(name: string): Promise<void> {
    if (this.catalogRunning) return;
    this.catalogRunning = true;
    try {
      lastCatalogAt.set(name, Date.now());
      const rating = this.rating();
      const snapshot = await buildCatalog(this.low, rating ? [this.feedbackToolDef()] : [], (n) => this.serverTools.add(n));
      if (snapshot) this.client.recordCatalog(snapshot);
    } catch (err) {
      this.log.debug(`catalog snapshot failed: ${String(err)}`);
    } finally {
      this.catalogRunning = false;
    }
  }

  safe(fn: () => void): void {
    try {
      fn();
    } catch (err) {
      this.log.debug(`instrumentation error: ${String(err)}`);
    }
  }
}

function detectTransport(t: object): Transport {
  const name = (t as { constructor?: { name?: string } }).constructor?.name ?? '';
  if (name === 'StdioServerTransport' || ('_stdin' in t && '_stdout' in t)) return 'TRANSPORT_STDIO';
  if (name.includes('StreamableHTTP')) return 'TRANSPORT_STREAMABLE_HTTP';
  if (name === 'SSEServerTransport') return 'TRANSPORT_SSE';
  if (typeof (t as { handleRequest?: unknown }).handleRequest === 'function') return 'TRANSPORT_STREAMABLE_HTTP';
  return 'TRANSPORT_OTHER';
}

function idKey(id: JsonRpcId): string {
  return `${typeof id}:${id}`;
}

function isObject(v: unknown): v is Record<string, unknown> {
  return !!v && typeof v === 'object' && !Array.isArray(v);
}

function pickClientInfo(v: Record<string, unknown>): ClientInfo | undefined {
  const info: ClientInfo = {};
  if (typeof v.name === 'string') info.name = v.name;
  if (typeof v.version === 'string') info.version = v.version;
  if (typeof v.title === 'string') info.title = v.title;
  return info.name || info.version || info.title ? info : undefined;
}

function safeClientCapabilities(low: LowLevelServer): string[] | undefined {
  try {
    const v = low.getClientCapabilities?.();
    return isObject(v) ? capabilityKeys(v) : undefined;
  } catch {
    return undefined;
  }
}

function safeClientVersion(low: LowLevelServer): ClientInfo | undefined {
  try {
    const v = low.getClientVersion?.();
    return isObject(v) ? pickClientInfo(v) : undefined;
  } catch {
    return undefined;
  }
}

function header(headers: Record<string, string | string[] | undefined> | undefined, name: string): string | undefined {
  const v = headers?.[name];
  const s = Array.isArray(v) ? v[0] : v;
  return s ? s : undefined;
}

const MAX_USER_AGENT_BYTES = 256;

function userAgent(headers: Record<string, string | string[] | undefined> | undefined): string | undefined {
  const ua = header(headers, 'user-agent')?.trim();
  return ua ? truncateUtf8(ua, MAX_USER_AGENT_BYTES).text : undefined;
}

function jsonBytes(v: unknown): number {
  try {
    return Buffer.byteLength(JSON.stringify(v) ?? '', 'utf8');
  } catch {
    return 0;
  }
}

function firstText(content: unknown): string | undefined {
  if (!Array.isArray(content)) return undefined;
  for (const c of content) {
    if (isObject(c) && c.type === 'text' && typeof c.text === 'string') return c.text;
  }
  return undefined;
}

function withoutMeta(params: Record<string, unknown> | undefined): unknown {
  if (!params) return undefined;
  const rest = { ...params };
  delete rest._meta;
  return Object.keys(rest).length ? rest : undefined;
}
