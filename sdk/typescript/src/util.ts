import { randomBytes } from 'node:crypto';

const ORIGIN_NS = BigInt(Math.round(performance.timeOrigin * 1000)) * 1000n;

/** Current time as Unix epoch nanoseconds (microsecond precision), decimal string. */
export function nowUnixNano(): string {
  return (ORIGIN_NS + BigInt(Math.round(performance.now() * 1000)) * 1000n).toString();
}

export function randomHex(bytes: number): string {
  let id = randomBytes(bytes).toString('hex');
  // All-zero ids are invalid in W3C trace context.
  while (/^0+$/.test(id)) id = randomBytes(bytes).toString('hex');
  return id;
}

const TRACEPARENT = /^[0-9a-f]{2}-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}/;

/** Parses a W3C traceparent header value. */
export function parseTraceparent(v: unknown): { traceId: string; parentSpanId: string } | undefined {
  if (typeof v !== 'string') return undefined;
  const m = TRACEPARENT.exec(v.trim().toLowerCase());
  if (!m || /^0+$/.test(m[1]!) || /^0+$/.test(m[2]!)) return undefined;
  return { traceId: m[1]!, parentSpanId: m[2]! };
}
