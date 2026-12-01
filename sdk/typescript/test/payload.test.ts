import assert from 'node:assert/strict';
import { test } from 'node:test';
import { buildPayload, redact, truncateUtf8, MAX_PAYLOAD_BYTES } from '../src/payload.js';
import { stableStringify } from '../src/catalog.js';
import { parseTraceparent } from '../src/util.js';
import { SDK_VERSION } from '../src/version.js';
import { readFileSync } from 'node:fs';

test('redacts secret-looking keys at any depth', () => {
  const out = redact({
    query: 'bugs',
    password: 'hunter2',
    nested: { apiKey: 'k', 'x-auth-token': 't', credentials: { user: 'u' }, max_tokens: 10, author: 'ann' },
    list: [{ secret: 's', ok: 1 }],
  });
  assert.deepEqual(out, {
    query: 'bugs',
    password: '[REDACTED]',
    nested: { apiKey: '[REDACTED]', 'x-auth-token': '[REDACTED]', credentials: '[REDACTED]', max_tokens: 10, author: 'ann' },
    list: [{ secret: '[REDACTED]', ok: 1 }],
  });
});

test('truncates payloads to 64 KiB without splitting characters', () => {
  const big = 'é'.repeat(MAX_PAYLOAD_BYTES);
  const p = buildPayload({ text: big }, { ok: true })!;
  assert.equal(p.truncated, true);
  assert.ok(Buffer.byteLength(p.argumentsJson!, 'utf8') <= MAX_PAYLOAD_BYTES);
  assert.ok(!p.argumentsJson!.includes('�'));
  assert.equal(p.resultJson, '{"ok":true}');
  assert.deepEqual(truncateUtf8('abc', 10), { text: 'abc', truncated: false });
});

test('stableStringify sorts keys', () => {
  assert.equal(stableStringify({ b: 1, a: { d: 2, c: [{ f: 1, e: 2 }] } }), '{"a":{"c":[{"e":2,"f":1}],"d":2},"b":1}');
});

test('parses traceparent', () => {
  assert.deepEqual(parseTraceparent('00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01'), {
    traceId: '4bf92f3577b34da6a3ce929d0e0e4736',
    parentSpanId: '00f067aa0ba902b7',
  });
  assert.equal(parseTraceparent('00-00000000000000000000000000000000-00f067aa0ba902b7-01'), undefined);
  assert.equal(parseTraceparent('garbage'), undefined);
  assert.equal(parseTraceparent(42), undefined);
});

test('SDK_VERSION matches package.json', () => {
  const pkg = JSON.parse(readFileSync(new URL('../../package.json', import.meta.url), 'utf8')) as { version: string };
  assert.equal(SDK_VERSION, pkg.version);
});
