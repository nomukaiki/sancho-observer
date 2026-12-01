import type { Payload } from './types.js';

/** Maximum size of each captured payload field, bytes. */
export const MAX_PAYLOAD_BYTES = 64 * 1024;
/** Maximum size of an error message, bytes. */
export const MAX_ERROR_MESSAGE_BYTES = 1024;

const SECRET_SUFFIXES = ['password', 'passwd', 'passphrase', 'secret', 'token', 'apikey', 'accesskey', 'privatekey', 'credential', 'credentials', 'cookie', 'authorization', 'sessionid', 'cardnumber'];
const SECRET_KEYS = new Set(['auth', 'pass', 'pwd', 'cvv', 'cvc', 'ssn', 'pin']);

/** True when a key name looks like it holds a secret (e.g. `password`, `apiKey`, `x-auth-token`). */
export function isSecretKey(key: string): boolean {
  const k = key.toLowerCase().replace(/[-_.\s]/g, '');
  return SECRET_KEYS.has(k) || SECRET_SUFFIXES.some((s) => k.endsWith(s));
}
const REDACTED = '[REDACTED]';
const MAX_DEPTH = 32;

/** Replaces values whose key looks secret. Returns a new value; the input is not modified. */
export function redact(value: unknown, depth = 0): unknown {
  if (depth > MAX_DEPTH) return '[TRUNCATED]';
  if (Array.isArray(value)) return value.map((v) => redact(v, depth + 1));
  if (value && typeof value === 'object') {
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(value)) {
      out[k] = isSecretKey(k) && v !== null && v !== undefined ? REDACTED : redact(v, depth + 1);
    }
    return out;
  }
  return value;
}

/** Truncates a string to at most `maxBytes` UTF-8 bytes without splitting a character. */
export function truncateUtf8(s: string, maxBytes: number): { text: string; truncated: boolean } {
  if (Buffer.byteLength(s, 'utf8') <= maxBytes) return { text: s, truncated: false };
  const buf = Buffer.from(s, 'utf8').subarray(0, maxBytes);
  // Drop a trailing partial multi-byte sequence (decoded as U+FFFD).
  let text = buf.toString('utf8');
  if (text.endsWith('�')) text = text.slice(0, -1);
  return { text, truncated: true };
}

export function buildPayload(args: unknown, result: unknown): Payload | undefined {
  const a = encode(args);
  const r = encode(result);
  if (a === undefined && r === undefined) return undefined;
  const payload: Payload = {};
  let truncated = false;
  if (a !== undefined) {
    const t = truncateUtf8(a, MAX_PAYLOAD_BYTES);
    payload.argumentsJson = t.text;
    truncated ||= t.truncated;
  }
  if (r !== undefined) {
    const t = truncateUtf8(r, MAX_PAYLOAD_BYTES);
    payload.resultJson = t.text;
    truncated ||= t.truncated;
  }
  if (truncated) payload.truncated = true;
  return payload;
}

function encode(v: unknown): string | undefined {
  if (v === undefined) return undefined;
  try {
    return JSON.stringify(redact(v));
  } catch {
    return undefined;
  }
}
