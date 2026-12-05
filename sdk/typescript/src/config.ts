/** Options shared by {@link SanchoClient} and `instrument()`. Explicit values override env vars. */
export interface ClientOptions {
  /** Ingest token of the MCP server. Env: `SANCHO_TOKEN`. Without a token the SDK does nothing. */
  token?: string;
  /** Collector base URL, e.g. `https://collector.example.com`. Env: `SANCHO_ENDPOINT`. Required. */
  endpoint?: string;
  /** Overrides the server name reported by the MCP server. Env: `SANCHO_SERVER_NAME`. */
  serverName?: string;
  /** Overrides the server version reported by the MCP server. Env: `SANCHO_SERVER_VERSION`. */
  serverVersion?: string;
  /**
   * Record redacted, truncated arguments and results. Off by default. `'remote'` lets the agent
   * companion settings in Sancho decide (ADR 0016). Env: `SANCHO_CAPTURE_PAYLOADS` (`true`/`remote`).
   */
  capturePayloads?: boolean | 'remote';
  /**
   * Fetch the agent companion settings of this server from the collector (ADR 0016). Default
   * true. Env: `SANCHO_REMOTE_CONFIG=off` disables it.
   */
  remoteConfig?: boolean;
  /**
   * Allow agent surveys (the feedback tool, follow-up asks, task debriefs) when they are switched
   * on in Sancho. Default true; false keeps them off whatever the settings say. Env: `SANCHO_SURVEYS=off`.
   */
  surveys?: boolean;
  /** Log what the SDK does to stderr. Env: `SANCHO_DEBUG`. */
  debug?: boolean;
  /** Low-cardinality labels sent with every batch (e.g. `{ env: 'prod' }`). */
  attributes?: Record<string, string>;
  /** Flush interval in milliseconds. Default 2000. */
  flushIntervalMs?: number;
  /** Events that trigger an immediate flush. Default 100. */
  maxBatchSize?: number;
  /** Maximum events held in memory; the oldest are dropped beyond it. Default 10000. */
  maxQueueSize?: number;
  /** Timeout of one export request in milliseconds. Default 10000. */
  requestTimeoutMs?: number;
  /** Replaces the global `fetch` (tests, proxies). */
  fetch?: typeof fetch;
  /**
   * Hash `userId` and `accountId` before sending (HMAC-SHA256 with `identitySalt`, else SHA-256).
   * Default true. Set to false to send the raw ids (no env var on purpose).
   */
  hashIdentities?: boolean;
  /** Secret, stable key for hashing user/account ids. Env: `SANCHO_IDENTITY_SALT`. Recommended. */
  identitySalt?: string;
}

export interface ResolvedConfig {
  token: string | undefined;
  endpoint: string | undefined;
  serverName: string | undefined;
  serverVersion: string | undefined;
  capturePayloads: boolean;
  /** capturePayloads: 'remote' — the companion settings decide. */
  capturePayloadsRemote: boolean;
  remoteConfig: boolean;
  surveys: boolean;
  debug: boolean;
  attributes: Record<string, string>;
  flushIntervalMs: number;
  maxBatchSize: number;
  maxQueueSize: number;
  requestTimeoutMs: number;
  fetch: typeof fetch | undefined;
  hashIdentities: boolean;
  identitySalt: string | undefined;
}

export function resolveConfig(options: ClientOptions = {}, env: NodeJS.ProcessEnv = process.env): ResolvedConfig {
  return {
    token: nonEmpty(options.token) ?? nonEmpty(env.SANCHO_TOKEN),
    endpoint: trimTrailingSlashes(nonEmpty(options.endpoint) ?? nonEmpty(env.SANCHO_ENDPOINT)),
    serverName: nonEmpty(options.serverName) ?? nonEmpty(env.SANCHO_SERVER_NAME),
    serverVersion: nonEmpty(options.serverVersion) ?? nonEmpty(env.SANCHO_SERVER_VERSION),
    capturePayloads: options.capturePayloads === undefined ? truthy(env.SANCHO_CAPTURE_PAYLOADS) : options.capturePayloads === true,
    capturePayloadsRemote:
      options.capturePayloads === 'remote' || (options.capturePayloads === undefined && (env.SANCHO_CAPTURE_PAYLOADS ?? '').trim().toLowerCase() === 'remote'),
    remoteConfig: options.remoteConfig ?? !falsy(env.SANCHO_REMOTE_CONFIG),
    surveys: options.surveys ?? !falsy(env.SANCHO_SURVEYS),
    debug: options.debug ?? truthy(env.SANCHO_DEBUG),
    attributes: { ...(options.attributes ?? {}) },
    flushIntervalMs: positive(options.flushIntervalMs, 2000),
    maxBatchSize: Math.min(positive(options.maxBatchSize, 100), MAX_EVENTS_PER_REQUEST),
    maxQueueSize: positive(options.maxQueueSize, 10_000),
    requestTimeoutMs: positive(options.requestTimeoutMs, 10_000),
    fetch: options.fetch,
    hashIdentities: options.hashIdentities ?? true,
    // Not trimmed: the salt is an HMAC key and must match the other SDKs byte for byte.
    identitySalt: options.identitySalt || env.SANCHO_IDENTITY_SALT || undefined,
  };
}

/** Collector limit: events per export request. */
export const MAX_EVENTS_PER_REQUEST = 1000;
/** Collector limit: catalogs per export request. */
export const MAX_CATALOGS_PER_REQUEST = 5;

function nonEmpty(v: string | undefined): string | undefined {
  const t = v?.trim();
  return t ? t : undefined;
}

function trimTrailingSlashes(v: string | undefined): string | undefined {
  if (v === undefined) return undefined;
  let end = v.length;
  while (end > 0 && v[end - 1] === '/') end--;
  return v.slice(0, end);
}

function truthy(v: string | undefined): boolean {
  return ['1', 'true', 'yes', 'on'].includes((v ?? '').trim().toLowerCase());
}

function falsy(v: string | undefined): boolean {
  return ['0', 'false', 'no', 'off'].includes((v ?? '').trim().toLowerCase());
}

function positive(v: number | undefined, fallback: number): number {
  return typeof v === 'number' && Number.isFinite(v) && v > 0 ? v : fallback;
}
