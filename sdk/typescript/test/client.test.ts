import assert from 'node:assert/strict';
import { after, afterEach, before, beforeEach, describe, test } from 'node:test';
import { SanchoClient } from '../src/client.js';
import type { McpEvent } from '../src/types.js';
import { SDK_VERSION } from '../src/version.js';
import { FakeCollector, sleep } from './helpers.js';

let n = 0;
function event(overrides: Partial<McpEvent> = {}): McpEvent {
  n++;
  return {
    eventId: `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`,
    startTimeUnixNano: '1795944255105404000',
    durationUs: '1530',
    method: 'tools/call',
    target: 'search',
    status: 'CALL_STATUS_OK',
    ...overrides,
  };
}

describe('SanchoClient', () => {
  const collector = new FakeCollector();
  const clients: SanchoClient[] = [];
  const make = (opts: ConstructorParameters<typeof SanchoClient>[0] = {}) => {
    const c = new SanchoClient({ token: 'tok_test', endpoint: collector.endpoint, flushIntervalMs: 50, ...opts });
    clients.push(c);
    return c;
  };

  before(() => collector.start());
  afterEach(async () => {
    await Promise.all(clients.splice(0).map((c) => c.shutdown(100)));
  });
  after(() => collector.stop());
  beforeEach(() => {
    collector.requests.length = 0;
    collector.respond = (req) => ({ status: 200, body: { acceptedEvents: req.body.events.length } });
  });

  test('posts the Connect JSON body with the bearer token', async () => {
    const c = make({ serverName: 'issues', serverVersion: '1.4.0', attributes: { env: 'test' } });
    c.record(event());
    await collector.waitFor(() => collector.requests.length === 1);
    const r = collector.requests[0]!;
    assert.equal(r.url, '/sancho.collector.v1.CollectorService/Export');
    assert.equal(r.headers.authorization, 'Bearer tok_test');
    assert.equal(r.headers['content-type'], 'application/json');
    assert.equal(r.body.resource.sdkName, 'sancho-typescript');
    assert.equal(r.body.resource.sdkVersion, SDK_VERSION);
    assert.equal(r.body.resource.sdkLanguage, 'typescript');
    assert.equal(r.body.resource.serverName, 'issues');
    assert.equal(r.body.resource.serverVersion, '1.4.0');
    assert.deepEqual(r.body.resource.attributes, { env: 'test', 'sancho.companion.revision': '0' });
    assert.match(r.body.resource.instanceId, /^[0-9a-f-]{36}$/);
    assert.equal(r.body.events.length, 1);
    assert.equal(r.body.events[0]!.status, 'CALL_STATUS_OK');
    assert.equal(typeof r.body.events[0]!.startTimeUnixNano, 'string');
  });

  test('server info from the MCP server does not override explicit options', () => {
    const c = make({ serverName: 'explicit' });
    c.setServerInfo('from-server', '9.9.9');
    const resource = (c as any).resource;
    assert.equal(resource.serverName, 'explicit');
    assert.equal(resource.serverVersion, '9.9.9');
  });

  test('flushes immediately at maxBatchSize and sends at most 1000 events per request', async () => {
    const c = make({ flushIntervalMs: 60_000, maxBatchSize: 100 });
    for (let i = 0; i < 99; i++) c.record(event());
    await sleep(100);
    assert.equal(collector.requests.length, 0, 'below the batch size nothing is sent before the interval');
    c.record(event());
    await collector.waitFor(() => collector.events.length === 100);

    collector.requests.length = 0;
    for (let i = 0; i < 2500; i++) c.record(event());
    await c.flush();
    await collector.waitFor(() => collector.events.length === 2500);
    assert.ok(collector.requests.every((r) => r.body.events.length <= 1000));
  });

  test('flushes on the interval', async () => {
    const c = make({ flushIntervalMs: 100 });
    c.record(event());
    await sleep(30);
    assert.equal(collector.requests.length, 0);
    await collector.waitFor(() => collector.requests.length === 1, 2000);
  });

  test('retries unavailable with the same eventIds, honouring backoff', async () => {
    collector.respond = (req, i) =>
      i === 1 ? { status: 503, body: { code: 'unavailable', message: 'try later' } } : { status: 200, body: { acceptedEvents: req.body.events.length } };
    const c = make();
    const e1 = event();
    const e2 = event();
    c.record(e1);
    c.record(e2);
    await collector.waitFor(() => collector.requests.length === 2, 5000);
    const ids = collector.requests.map((r) => r.body.events.map((e) => e.eventId));
    assert.deepEqual(ids[0], [e1.eventId, e2.eventId]);
    assert.deepEqual(ids[1], ids[0]);
  });

  test('retries resource_exhausted and network errors', async () => {
    collector.respond = (req, i) =>
      i === 1 ? { status: 429, body: { code: 'resource_exhausted' }, headers: { 'retry-after': '0' } } : { status: 200, body: { acceptedEvents: req.body.events.length } };
    const c = make();
    const e = event();
    c.record(e);
    await collector.waitFor(() => collector.requests.length === 2, 5000);
    assert.equal(collector.requests[1]!.body.events[0]!.eventId, e.eventId);

    let calls = 0;
    const flaky: typeof fetch = async (input, init) => {
      calls++;
      if (calls === 1) throw new TypeError('fetch failed');
      return fetch(input, init);
    };
    collector.requests.length = 0;
    const c2 = make({ fetch: flaky });
    const e2 = event();
    c2.record(e2);
    await collector.waitFor(() => collector.requests.length === 1, 5000);
    assert.equal(calls, 2);
    assert.equal(collector.requests[0]!.body.events[0]!.eventId, e2.eventId);
  });

  test('waits backoffMs from a successful response before the next export', async () => {
    collector.respond = (req) => ({ status: 200, body: { acceptedEvents: req.body.events.length, backoffMs: 400 } });
    const c = make({ flushIntervalMs: 10 });
    c.record(event());
    await collector.waitFor(() => collector.requests.length === 1);
    const t0 = Date.now();
    c.record(event());
    await collector.waitFor(() => collector.requests.length === 2, 3000);
    assert.ok(Date.now() - t0 >= 300, `second export came after ${Date.now() - t0} ms`);
  });

  test('drops the batch on invalid_argument', async () => {
    collector.respond = (_req, i) => (i === 1 ? { status: 400, body: { code: 'invalid_argument' } } : { status: 200, body: {} });
    const c = make();
    c.record(event());
    await collector.waitFor(() => collector.requests.length === 1);
    await sleep(1500);
    assert.equal(collector.requests.length, 1, 'no retry');
    c.record(event());
    await collector.waitFor(() => collector.requests.length === 2);
    assert.equal(collector.requests[1]!.body.events.length, 1);
    assert.equal(c.enabled, true);
  });

  test('stops sending after unauthenticated and logs once to stderr', async () => {
    collector.respond = () => ({ status: 401, body: { code: 'unauthenticated', message: 'unknown token' } });
    const writes: string[] = [];
    const orig = process.stderr.write.bind(process.stderr);
    process.stderr.write = ((chunk: string | Uint8Array, ...rest: unknown[]) => {
      writes.push(String(chunk));
      return (orig as (...a: unknown[]) => boolean)(chunk, ...rest);
    }) as typeof process.stderr.write;
    try {
      const c = make();
      c.record(event());
      await collector.waitFor(() => collector.requests.length === 1);
      await sleep(50);
      assert.equal(c.enabled, false);
      c.record(event());
      c.record(event());
      await c.flush();
      await sleep(200);
      assert.equal(collector.requests.length, 1);
      assert.equal(writes.filter((w) => w.includes('rejected SANCHO_TOKEN')).length, 1);
    } finally {
      process.stderr.write = orig;
    }
  });

  test('drops the oldest events when the queue is full', async () => {
    const c = make({ flushIntervalMs: 60_000, maxBatchSize: 1000, maxQueueSize: 5 });
    const events = Array.from({ length: 8 }, () => event());
    for (const e of events) c.record(e);
    await c.flush();
    assert.deepEqual(
      collector.events.map((e) => e.eventId),
      events.slice(3).map((e) => e.eventId),
    );
  });

  test('sends a catalog once per hash', async () => {
    const c = make();
    const snap = { timeUnixNano: '1', hash: 'abc', tools: [{ name: 't' }], prompts: [], resources: [] };
    c.recordCatalog(snap);
    c.recordCatalog({ ...snap });
    await collector.waitFor(() => collector.requests.length === 1);
    await sleep(100);
    assert.equal(collector.catalogs.length, 1);
    c.recordCatalog({ ...snap, hash: 'def' });
    await collector.waitFor(() => collector.catalogs.length === 2);
  });

  test('without a token it is a no-op: no network', async () => {
    const saved = process.env.SANCHO_TOKEN;
    delete process.env.SANCHO_TOKEN;
    try {
      let called = false;
      const c = new SanchoClient({ endpoint: collector.endpoint, fetch: async () => ((called = true), new Response('{}')) });
      assert.equal(c.enabled, false);
      c.record(event());
      c.recordCatalog({ timeUnixNano: '1', hash: 'x', tools: [], prompts: [], resources: [] });
      await c.flush();
      await c.shutdown();
      assert.equal(called, false);
      assert.equal((c as any).active, false);
    } finally {
      if (saved !== undefined) process.env.SANCHO_TOKEN = saved;
    }
  });

  test('reads SANCHO_* env vars; explicit options win', () => {
    const saved = { ...process.env };
    process.env.SANCHO_TOKEN = 'env_tok';
    process.env.SANCHO_ENDPOINT = 'https://collector.example.com/';
    process.env.SANCHO_CAPTURE_PAYLOADS = 'true';
    process.env.SANCHO_SERVER_NAME = 'env-name';
    try {
      const c = new SanchoClient({ serverName: 'opt-name' });
      clients.push(c);
      assert.equal(c.enabled, true);
      assert.equal(c.config.token, 'env_tok');
      assert.equal(c.config.endpoint, 'https://collector.example.com');
      assert.equal(c.config.capturePayloads, true);
      assert.equal(c.config.serverName, 'opt-name');
      assert.equal(new SanchoClient({ token: 'x', endpoint: 'http://e', capturePayloads: false }).config.capturePayloads, false);
    } finally {
      process.env = saved;
    }
  });
});
