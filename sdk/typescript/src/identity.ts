// User and account context (ADR 0012): pseudonymous ids and a few low-cardinality traits that the
// server author attaches to events. Nothing here is captured automatically; only what the author
// passes through `identify` or `setIdentity()` is sent.

import { AsyncLocalStorage } from 'node:async_hooks';
import { createHash, createHmac } from 'node:crypto';
import { truncateUtf8 } from './payload.js';
import type { McpEvent } from './types.js';

/** A trait value; numbers and booleans are sent as strings, anything else is dropped. */
export type TraitValue = string | number | boolean;

/** User and account context of one request. Every field is optional. */
export interface Identity {
  /** Pseudonymous end-user id. Hashed before sending unless `hashIdentities: false`. */
  userId?: string | number | null;
  /** Customer account / tenant / workspace id. Hashed before sending unless `hashIdentities: false`. */
  accountId?: string | number | null;
  /** Low-cardinality traits of the user or account, e.g. `{ plan: 'pro' }`. Never hashed: no PII here. */
  traits?: Record<string, TraitValue | null | undefined> | null;
}

/** The auth info the MCP SDK attaches to a request (`AuthInfo` of `@modelcontextprotocol/sdk`). */
export interface IdentifyAuthInfo {
  token?: string;
  clientId?: string;
  scopes?: string[];
  expiresAt?: number;
  resource?: URL;
  extra?: Record<string, unknown>;
  [key: string]: unknown;
}

/** What the `identify` resolver gets for each request. Treat it as read-only. */
export interface IdentifyContext {
  /** JSON-RPC method, e.g. `tools/call`. */
  method: string;
  /** Tool or prompt name, or resource URI (template). */
  target?: string;
  /** The request params as received. */
  params?: Record<string, unknown>;
  /** Auth info set by the transport (e.g. `req.auth` with streamable HTTP and bearer auth middleware). */
  authInfo?: IdentifyAuthInfo;
  /** HTTP request headers (HTTP transports only). */
  headers?: Record<string, string | string[] | undefined>;
  /** MCP session id, when the transport has one. */
  sessionId?: string;
}

/** The identity fields of an event, ready to send. */
export type IdentityFields = Pick<McpEvent, 'userId' | 'accountId' | 'traits'>;

export const MAX_ID_BYTES = 128;
export const MAX_TRAITS = 8;
export const MAX_TRAIT_KEY_BYTES = 64;
export const MAX_TRAIT_VALUE_BYTES = 128;
const HASH_HEX_CHARS = 32;

/**
 * Pseudonymizes an id the way the SDK does before sending: the id is trimmed, then
 * HMAC-SHA256 keyed with `salt` (or plain SHA-256 without a salt), lowercase hex, first 32 chars.
 * Same id and salt give the same hash in every Sancho SDK. Does not read `SANCHO_IDENTITY_SALT`.
 */
export function hashIdentity(id: string, salt?: string): string {
  const v = String(id).trim();
  const h = salt ? createHmac('sha256', Buffer.from(salt, 'utf8')) : createHash('sha256');
  return h.update(v, 'utf8').digest('hex').slice(0, HASH_HEX_CHARS);
}

export interface IdentityConfig {
  hashIdentities: boolean;
  identitySalt: string | undefined;
}

/** Applies the limits and hashing to an identity. Never throws. */
export function identityFields(identity: Identity | null | undefined, config: IdentityConfig): IdentityFields {
  const out: IdentityFields = {};
  if (!identity || typeof identity !== 'object') return out;
  const userId = normalizeId(identity.userId, config);
  const accountId = normalizeId(identity.accountId, config);
  const traits = normalizeTraits(identity.traits);
  if (userId) out.userId = userId;
  if (accountId) out.accountId = accountId;
  if (traits) out.traits = traits;
  return out;
}

function normalizeId(v: unknown, config: IdentityConfig): string | undefined {
  const s = typeof v === 'string' ? v : typeof v === 'number' && Number.isFinite(v) ? String(v) : undefined;
  const t = s?.trim();
  if (!t) return undefined;
  if (config.hashIdentities) return hashIdentity(t, config.identitySalt);
  return truncateUtf8(t, MAX_ID_BYTES).text || undefined;
}

function normalizeTraits(v: unknown): Record<string, string> | undefined {
  if (!v || typeof v !== 'object' || Array.isArray(v)) return undefined;
  const out: Record<string, string> = {};
  let n = 0;
  for (const [rawKey, rawValue] of Object.entries(v)) {
    if (n >= MAX_TRAITS) break;
    const value = traitString(rawValue);
    if (value === undefined || !rawKey.trim()) continue;
    const key = truncateUtf8(rawKey, MAX_TRAIT_KEY_BYTES).text;
    if (!key) continue;
    if (!Object.hasOwn(out, key)) n++;
    out[key] = truncateUtf8(value, MAX_TRAIT_VALUE_BYTES).text;
  }
  return n > 0 ? out : undefined;
}

function traitString(v: unknown): string | undefined {
  let s: string | undefined;
  if (typeof v === 'string') s = v;
  else if (typeof v === 'number' && Number.isFinite(v)) s = String(v);
  else if (typeof v === 'boolean') s = String(v);
  return s ? s : undefined;
}

/** Field by field: `over` wins where it has a value; traits are merged (`over` wins, its keys first). */
export function mergeIdentity(base: Identity | null | undefined, over: Identity | null | undefined): Identity | undefined {
  const b: Identity | undefined = isObject(base) ? base : undefined;
  const o: Identity | undefined = isObject(over) ? over : undefined;
  if (!b && !o) return undefined;
  const bt: Record<string, TraitValue | null | undefined> = isObject(b?.traits) ? b.traits! : {};
  const ot: Record<string, TraitValue | null | undefined> = isObject(o?.traits) ? o.traits! : {};
  const traits: Record<string, TraitValue | null | undefined> = { ...ot };
  for (const [k, v] of Object.entries(bt)) if (!Object.hasOwn(traits, k)) traits[k] = v;
  return {
    userId: o?.userId ?? b?.userId,
    accountId: o?.accountId ?? b?.accountId,
    traits,
  };
}

function isObject(v: unknown): v is Record<string, unknown> {
  return !!v && typeof v === 'object' && !Array.isArray(v);
}

// --- Per-request scope -------------------------------------------------------------------------

/** @internal State of the request whose message is being dispatched. */
export interface RequestScope {
  message: unknown;
  identity: Identity | undefined;
  /** Id of the event recorded for this request (ADR 0015), set when the request is observed. */
  eventId?: string;
}

const storage = new AsyncLocalStorage<RequestScope>();

/** @internal Runs `fn` in the scope of `message` (reusing the current scope when it is for the same message). */
export function runInRequestScope<T>(message: unknown, fn: () => T): T {
  const current = storage.getStore();
  if (current && current.message === message) return fn();
  return storage.run({ message, identity: undefined }, fn);
}

/** @internal The scope of the request being handled, if any. */
export function currentRequestScope(): RequestScope | undefined {
  return storage.getStore();
}

/** @internal The scope of `message`, when it is the one being dispatched. */
export function requestScope(message: unknown): RequestScope | undefined {
  const current = storage.getStore();
  return current && current.message === message ? current : undefined;
}

/**
 * Attaches user/account context to the MCP request currently being handled. Call it from a
 * tool, prompt or resource handler (also after `await`). Fields given here override the
 * `identify` resolver's field by field; traits are merged. Repeated calls merge too.
 *
 * Outside an instrumented request, or when the SDK is disabled, it does nothing. Never throws.
 */
export function setIdentity(identity: Identity): void {
  try {
    const scope = storage.getStore();
    if (!scope || !isObject(identity)) return;
    scope.identity = mergeIdentity(scope.identity, identity);
  } catch {
    // Never throw into the host server.
  }
}
