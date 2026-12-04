import assert from 'node:assert/strict';
import { after, afterEach, before, beforeEach, describe, test } from 'node:test';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { InMemoryTransport } from '@modelcontextprotocol/sdk/inMemory.js';
import { McpServer } from '@modelcontextprotocol/sdk/server/mcp.js';
import { z } from 'zod';
import { capabilityKeys, currentEventId, defaultClient, feedback, instrument, SanchoClient, setIdentity, shutdown } from '../src/index.js';
import { FakeCollector, sleep } from './helpers.js';

const UI = 'io.modelcontextprotocol/ui';

/** A server whose `search` results carry their event id, and a `rate` tool that reports feedback on one. */
function buildServer(sancho: SanchoClient) {
  const server = new McpServer({ name: 'rated', version: '1.0.0' });
  server.registerTool('search', { description: 'Search' }, async () => ({
    content: [{ type: 'text', text: 'ok' }],
    // Give the UI the event id so it can rate this call later.
    _meta: { 'dev.sancho/eventId': currentEventId() },
  }));
  server.registerTool(
    'rate',
    { description: 'Rate a search result', inputSchema: { eventId: z.string(), rating: z.enum(['positive', 'negative']) } },
    async ({ eventId, rating }) => {
      const id = sancho.feedback({ eventId, rating });
      return { content: [{ type: 'text', text: id ? 'thanks' : 'not recorded' }] };
    },
  );
  return instrument(server, { client: sancho });
}

async function connect(server: McpServer, capabilities: Record<string, unknown> = {}) {
  const [clientT, serverT] = InMemoryTransport.createLinkedPair();
  await server.connect(serverT);
  const client = new Client({ name: 'agent', version: '1.0.0' }, { capabilities });
  await client.connect(clientT);
  return client;
}

test('capabilityKeys: top-level keys plus one level of sub-keys, sorted, no values', () => {
  assert.deepEqual(
    capabilityKeys({
      sampling: {},
      elicitation: { form: {}, url: {} },
      roots: { listChanged: true },
      extensions: { [UI]: { mimeTypes: ['text/html;profile=mcp-app'] } },
      experimental: null,
      tasks: false,
    }),
    ['elicitation', 'elicitation.form', 'elicitation.url', 'extensions', `extensions.${UI}`, 'roots', 'roots.listChanged', 'sampling'],
  );
  assert.deepEqual(capabilityKeys({}), []);
  assert.equal(capabilityKeys(Object.fromEntries(Array.from({ length: 100 }, (_, i) => [`k${i}`, {}]))).length, 64);
});

describe('client capabilities and feedback', () => {
  const collector = new FakeCollector();
  const clients: SanchoClient[] = [];
  const make = () => {
    const c = new SanchoClient({ token: 'tok', endpoint: collector.endpoint, flushIntervalMs: 20 });
    clients.push(c);
    return c;
  };
  before(() => collector.start());
  after(() => collector.stop());
  beforeEach(() => {
    collector.requests.length = 0;
    collector.respond = (req) =>
      req.url.endsWith('/ExportFeedback')
        ? { status: 200, body: { acceptedFeedback: req.body.feedback?.length ?? 0 } }
        : { status: 200, body: { acceptedEvents: req.body.events.length } };
  });
  afterEach(async () => {
    await Promise.all(clients.splice(0).map((c) => c.shutdown(100)));
  });

  test('records the capabilities from initialize (2025-11-25)', async () => {
    const s = make();
    const client = await connect(buildServer(s), {
      elicitation: {},
      sampling: {},
      extensions: { [UI]: {} },
    });
    await client.callTool({ name: 'search', arguments: {} });
    await collector.waitFor(() => collector.events.some((e) => e.method === 'tools/call'));
    const e = collector.events.find((ev) => ev.method === 'tools/call')!;
    assert.deepEqual(e.clientCapabilities, ['elicitation', 'extensions', `extensions.${UI}`, 'sampling']);
    assert.equal(e.clientCapabilitiesKnown, true);
    await client.close();
  });

  test('per-request _meta capabilities win (2026-07-28)', async () => {
    const s = make();
    const client = await connect(buildServer(s), { sampling: {} });
    await client.callTool({
      name: 'search',
      arguments: {},
      _meta: { 'io.modelcontextprotocol/clientCapabilities': { elicitation: { url: {} } } },
    });
    await collector.waitFor(() => collector.events.some((e) => e.method === 'tools/call'));
    const e = collector.events.find((ev) => ev.method === 'tools/call')!;
    assert.deepEqual(e.clientCapabilities, ['elicitation', 'elicitation.url']);
    await client.close();
  });

  test('a client that declares nothing is known with no keys', async () => {
    const s = make();
    const client = await connect(buildServer(s));
    await client.callTool({ name: 'search', arguments: {} });
    await collector.waitFor(() => collector.events.some((e) => e.method === 'tools/call'));
    const e = collector.events.find((ev) => ev.method === 'tools/call')!;
    assert.equal(e.clientCapabilities, undefined);
    assert.equal(e.clientCapabilitiesKnown, true);
    await client.close();
  });

  test('currentEventId() inside a handler is the recorded event id; feedback by event id fills the target', async () => {
    const s = make();
    const client = await connect(buildServer(s));
    const res = await client.callTool({ name: 'search', arguments: {} });
    const eventId = (res._meta as Record<string, string>)['dev.sancho/eventId'];
    assert.match(eventId ?? '', /^[0-9a-f-]{36}$/);
    assert.equal(currentEventId(), undefined, 'not visible outside the handler');
    await collector.waitFor(() => collector.events.some((e) => e.method === 'tools/call'));
    const e = collector.events.find((ev) => ev.method === 'tools/call')!;
    assert.equal(e.eventId, eventId);

    const id = s.feedback({ eventId: eventId!, rating: 'negative', reason: '  wrong repo  ', attributes: { source: 'app' } });
    assert.match(id ?? '', /^[0-9a-f-]{36}$/);
    await collector.waitFor(() => collector.feedback.length === 1);
    const req = collector.requests.find((r) => r.url.endsWith('/ExportFeedback'))!;
    assert.equal(req.headers.authorization, 'Bearer tok');
    assert.equal(req.body.resource.sdkName, 'sancho-typescript');
    const fb = collector.feedback[0]!;
    assert.equal(fb.feedbackId, id);
    assert.equal(fb.eventId, eventId);
    assert.equal(fb.target, 'search');
    assert.equal(fb.jsonrpcRequestId, e.jsonrpcRequestId);
    assert.equal(fb.sessionKey, e.sessionKey);
    assert.equal(fb.rating, 'FEEDBACK_RATING_NEGATIVE');
    assert.equal(fb.reason, 'wrong repo');
    assert.deepEqual(fb.attributes, { source: 'app' });
    assert.equal(typeof fb.timeUnixNano, 'string');
    // The rate tool, as an MCP App would call it.
    const rated = await client.callTool({ name: 'rate', arguments: { eventId: eventId!, rating: 'positive' } });
    assert.deepEqual(rated.content, [{ type: 'text', text: 'thanks' }]);
    await collector.waitFor(() => collector.feedback.length === 2);
    assert.equal(collector.feedback[1]!.eventId, eventId);
    assert.equal(collector.feedback[1]!.rating, 'FEEDBACK_RATING_POSITIVE');
    await client.close();
  });

  test('setIdentity() and currentEventId() work together in one handler', async () => {
    const s = make();
    const server = new McpServer({ name: 'both', version: '1.0.0' });
    server.registerTool('whoami', { description: 'x' }, async () => {
      setIdentity({ userId: 'u-1', traits: { plan: 'pro' } });
      await new Promise((r) => setTimeout(r, 5));
      return { content: [{ type: 'text', text: 'ok' }], _meta: { eventId: currentEventId() } };
    });
    const client = await connect(instrument(server, { client: s }));
    const res = await client.callTool({ name: 'whoami', arguments: {} });
    await collector.waitFor(() => collector.events.some((e) => e.method === 'tools/call'));
    const e = collector.events.find((ev) => ev.method === 'tools/call')!;
    assert.equal(e.eventId, (res._meta as Record<string, string>).eventId);
    assert.match(e.userId ?? '', /^[0-9a-f]{32}$/, 'set by setIdentity(), hashed by default');
    assert.deepEqual(e.traits, { plan: 'pro' });
    await client.close();
  });

  test('feedback by request id: unique match links, ambiguity does not', async () => {
    const s = make();
    const c1 = await connect(buildServer(s));
    await c1.callTool({ name: 'search', arguments: {} });
    await collector.waitFor(() => collector.events.some((e) => e.method === 'tools/call'));
    const e = collector.events.find((ev) => ev.method === 'tools/call')!;

    s.feedback({ requestId: Number(e.jsonrpcRequestId), rating: 'positive' });
    await collector.waitFor(() => collector.feedback.length === 1);
    assert.equal(collector.feedback[0]!.eventId, e.eventId);
    assert.equal(collector.feedback[0]!.target, 'search');

    // A second session reuses the same JSON-RPC ids.
    const c2 = await connect(buildServer(s));
    await c2.callTool({ name: 'search', arguments: {} });
    await collector.waitFor(() => collector.events.filter((ev) => ev.method === 'tools/call').length === 2);
    s.feedback({ requestId: e.jsonrpcRequestId!, rating: 'positive' });
    await collector.waitFor(() => collector.feedback.length === 2);
    assert.equal(collector.feedback[1]!.eventId, undefined, 'ambiguous request id stays unlinked');
    assert.equal(collector.feedback[1]!.jsonrpcRequestId, e.jsonrpcRequestId);
    s.feedback({ requestId: e.jsonrpcRequestId!, sessionKey: e.sessionKey, rating: 'positive' });
    await collector.waitFor(() => collector.feedback.length === 3);
    assert.equal(collector.feedback[2]!.eventId, e.eventId, 'session key disambiguates');
    await c1.close();
    await c2.close();
  });

  test('invalid input and disabled clients return undefined and never throw', async () => {
    const s = make();
    assert.equal(s.feedback({ rating: 'meh' as 'positive' }), undefined);
    assert.equal(s.feedback(undefined as never), undefined);
    const off = new SanchoClient({ token: '', endpoint: collector.endpoint });
    assert.equal(off.feedback({ rating: 'positive', target: 'x' }), undefined);
    assert.equal(feedback({ rating: 'positive', eventId: 'unknown' }), undefined, 'no default client');
    await sleep(50);
    assert.equal(collector.requests.length, 0);
  });

  test('a collector without ExportFeedback drops feedback and keeps sending events', async () => {
    collector.respond = (req) =>
      req.url.endsWith('/ExportFeedback')
        ? { status: 501, body: { code: 'unimplemented', message: 'not implemented' } }
        : { status: 200, body: { acceptedEvents: req.body.events.length } };
    const s = make();
    s.feedback({ rating: 'positive', target: 'search' });
    await collector.waitFor(() => collector.requests.some((r) => r.url.endsWith('/ExportFeedback')));
    await sleep(100);
    assert.equal(collector.requests.filter((r) => r.url.endsWith('/ExportFeedback')).length, 1, 'not retried');
    assert.ok(s.enabled);
    s.record({ eventId: '00000000-0000-4000-8000-000000000001', startTimeUnixNano: '1', durationUs: '1', method: 'ping', status: 'CALL_STATUS_OK' });
    await collector.waitFor(() => collector.events.length === 1);
  });

  test('top-level feedback() uses the client that recorded the event', async () => {
    const s = defaultClient({ token: 'tok-default', endpoint: collector.endpoint, flushIntervalMs: 20 });
    const client = await connect(buildServer(s));
    const res = await client.callTool({ name: 'search', arguments: {} });
    const eventId = (res._meta as Record<string, string>)['dev.sancho/eventId']!;
    assert.ok(feedback({ eventId, rating: 'positive' }));
    await collector.waitFor(() => collector.feedback.length === 1);
    assert.equal(collector.feedback[0]!.target, 'search');
    await client.close();
    await shutdown(100);
  });
});
