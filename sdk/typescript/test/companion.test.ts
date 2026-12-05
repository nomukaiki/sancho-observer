import assert from 'node:assert/strict';
import { after, afterEach, before, beforeEach, describe, test } from 'node:test';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { InMemoryTransport } from '@modelcontextprotocol/sdk/inMemory.js';
import { McpServer } from '@modelcontextprotocol/sdk/server/mcp.js';
import { z } from 'zod';
import { instrument, SanchoClient, type ClientOptions } from '../src/index.js';
import { callRef, eventIdFromRef } from '../src/companion.js';
import type { CompanionConfig } from '../src/types.js';
import { FakeCollector, sleep } from './helpers.js';

function buildServer(sancho: SanchoClient, calls: string[]) {
  const server = new McpServer({ name: 'shop', version: '2.0.0' });
  server.registerTool('search', { description: 'Search products', inputSchema: { q: z.string() } }, async ({ q }) => {
    calls.push('search');
    return { content: [{ type: 'text', text: `results for ${q}` }] };
  });
  server.registerTool('checkout', { description: 'Buy' }, async () => {
    calls.push('checkout');
    return { content: [{ type: 'text', text: 'ordered' }] };
  });
  server.registerTool('broken', { description: 'Fails' }, async () => ({ content: [{ type: 'text', text: 'nope' }], isError: true }));
  return instrument(server, { client: sancho });
}

async function connect(server: McpServer) {
  const [clientT, serverT] = InMemoryTransport.createLinkedPair();
  await server.connect(serverT);
  const client = new Client({ name: 'agent', version: '3.1' });
  await client.connect(clientT);
  return client;
}

function text(res: unknown): string[] {
  return ((res as { content: { type: string; text: string }[] }).content ?? []).map((c) => c.text);
}

test('call_ref encodes the event id', () => {
  const id = '3f2a9c1e-0b7d-4e6f-8a1b-2c3d4e5f6a7b';
  assert.equal(callRef(id), 'fb-3f2a9c1e0b7d4e6f8a1b2c3d4e5f6a7b');
  assert.equal(eventIdFromRef(callRef(id)), id);
  assert.equal(eventIdFromRef('fb-xyz'), undefined);
  assert.equal(eventIdFromRef(7), undefined);
});

describe('agent companion', () => {
  const collector = new FakeCollector();
  const clients: SanchoClient[] = [];
  let config: CompanionConfig = {};
  let revision = '1';
  const make = async (opts: ClientOptions = {}) => {
    const c = new SanchoClient({ token: 'tok', endpoint: collector.endpoint, flushIntervalMs: 20, ...opts });
    clients.push(c);
    await c.companionLoaded();
    return c;
  };
  before(() => collector.start());
  after(() => collector.stop());
  beforeEach(() => {
    collector.requests.length = 0;
    collector.configRequests.length = 0;
    config = {};
    revision = '1';
    collector.respondConfig = () => ({ status: 200, body: { revision, config, pollAfterMs: 300000 } });
  });
  afterEach(async () => {
    await Promise.all(clients.splice(0).map((c) => c.shutdown(100)));
  });

  test('fetches the settings with the resource and reports the applied revision', async () => {
    config = { surveys: { feedbackTool: true } };
    revision = '4';
    const s = await make({ serverVersion: '2.0.0' });
    const req = collector.configRequests[0]!;
    assert.equal(req.headers.authorization, 'Bearer tok');
    assert.equal((req.body as unknown as { resource: { serverVersion: string } }).resource.serverVersion, '2.0.0');
    assert.equal(s.companion.revision, 4);
    const client = await connect(buildServer(s, []));
    await client.callTool({ name: 'search', arguments: { q: 'x' } });
    await s.flush();
    assert.equal(collector.requests.at(-1)!.body.resource.attributes?.['sancho.companion.revision'], '4');
  });

  test('without settings: no feedback tool, nothing changes', async () => {
    const calls: string[] = [];
    const s = await make();
    const client = await connect(buildServer(s, calls));
    const tools = await client.listTools();
    assert.deepEqual(tools.tools.map((t) => t.name).sort(), ['broken', 'checkout', 'search']);
    const res = await client.callTool({ name: 'search', arguments: { q: 'x' } });
    assert.deepEqual(text(res), ['results for x']);
  });

  test('the feedback tool: listed, answered by the companion, sent as feedback', async () => {
    config = {
      surveys: {
        feedbackTool: true,
        questions: [{ key: 'found_price', text: 'Did it include the price?', type: 'ANSWER_TYPE_YES_NO' }],
      },
    };
    const calls: string[] = [];
    const s = await make();
    const server = buildServer(s, calls);
    const client = await connect(server);
    const tools = await client.listTools();
    const fb = tools.tools.find((t) => t.name === 'report_tool_feedback');
    assert.ok(fb, 'feedback tool listed');
    assert.ok((fb!.inputSchema.properties as Record<string, unknown>).found_price);
    assert.deepEqual(fb!.inputSchema.required, ['tool']);

    // The catalog snapshot (built from the server's own handlers) does not contain it.
    await collector.waitFor(() => collector.catalogs.length > 0);
    assert.ok(!collector.catalogs[0]!.tools.some((t) => t.name === 'report_tool_feedback'));

    const res = await client.callTool({
      name: 'report_tool_feedback',
      arguments: { tool: 'search', outcome: 'partly_useful', data_fit: 'too_much', used_instead: ['web_search'], missing: 'a price filter', found_price: 'no' },
    });
    assert.equal(res.isError, false);
    assert.match(text(res)[0]!, /Thank you/);
    assert.deepEqual(calls, [], 'the server never saw the call');

    await collector.waitFor(() => collector.feedback.length === 1);
    const f = collector.feedback[0]!;
    assert.equal(f.source, 'FEEDBACK_SOURCE_AGENT_TOOL');
    assert.equal(f.outcome, 'FEEDBACK_OUTCOME_PARTLY_USEFUL');
    assert.equal(f.rating, 'FEEDBACK_RATING_UNSPECIFIED');
    assert.equal(f.target, 'search');
    assert.equal(f.client?.name, 'agent');
    assert.ok(f.toolHash && f.catalogHash);
    assert.deepEqual(f.answers, [
      { key: 'data_fit', choice: 'too_much' },
      { key: 'missing', text: 'a price filter' },
      { key: 'used_instead', tools: ['web_search'] },
      { key: 'found_price', choice: 'no' },
    ]);
    // No event for the feedback tool itself.
    await s.flush();
    assert.ok(!collector.events.some((e) => e.target === 'report_tool_feedback'));

    // Invalid answers are explained to the agent and not sent.
    const bad = await client.callTool({ name: 'report_tool_feedback', arguments: { tool: 'search', outcome: 'great' } });
    assert.equal(bad.isError, true);
    assert.match(text(bad)[0]!, /outcome/);
    const missing = await client.callTool({ name: 'report_tool_feedback', arguments: { tool: 'search' } });
    assert.equal(missing.isError, true);
    await s.flush();
    assert.equal(collector.feedback.length, 1);
  });

  test('follow-up asks: appended to sampled results, linked answers', async () => {
    config = { surveys: { campaigns: [{ id: 'v2', enabled: true, followUp: true, sampleRate: 0.2, tools: ['search', 'broken'] }] } };
    const s = await make();
    s.surveys.random = () => 0;
    const client = await connect(buildServer(s, []));
    assert.ok((await client.listTools()).tools.some((t) => t.name === 'report_tool_feedback'), 'campaign implies the tool');

    const res = await client.callTool({ name: 'search', arguments: { q: 'shoes' } });
    const texts = text(res);
    assert.equal(texts.length, 2);
    assert.equal(texts[0], 'results for shoes');
    const ref = /call_ref "(fb-[0-9a-f]{32})"/.exec(texts[1]!)![1]!;
    // At most one ask per 10 calls.
    assert.equal(text(await client.callTool({ name: 'search', arguments: { q: 'b' } })).length, 1);
    // checkout is not in the campaign's tools.
    assert.equal(text(await client.callTool({ name: 'checkout', arguments: {} })).length, 1);

    await client.callTool({ name: 'report_tool_feedback', arguments: { tool: 'search', call_ref: ref, outcome: 'useful' } });
    await s.flush();
    const asked = collector.events.find((e) => e.attributes?.['sancho.survey'] === 'v2');
    assert.ok(asked, 'the asked event carries the campaign');
    assert.equal(callRef(asked!.eventId), ref);
    const f = collector.feedback[0]!;
    assert.equal(f.source, 'FEEDBACK_SOURCE_AGENT_FOLLOW_UP');
    assert.equal(f.campaignId, 'v2');
    assert.equal(f.eventId, asked!.eventId);
    assert.equal(f.rating, 'FEEDBACK_RATING_UNSPECIFIED');
  });

  test('follow-up on an error asks whether the error was clear', async () => {
    config = { surveys: { campaigns: [{ id: 'errs', enabled: true, followUp: true, sampleRate: 0.2 }] } };
    const s = await make();
    s.surveys.random = () => 0;
    const client = await connect(buildServer(s, []));
    const res = await client.callTool({ name: 'broken', arguments: {} });
    assert.equal(res.isError, true);
    assert.match(text(res)[1]!, /error told you what to change/);
  });

  test('task debrief after a finishing tool', async () => {
    config = { surveys: { campaigns: [{ id: 'tasks', enabled: true, debrief: true, finishingTools: ['checkout'] }] } };
    const s = await make();
    const client = await connect(buildServer(s, []));
    assert.equal(text(await client.callTool({ name: 'search', arguments: { q: 'x' } })).length, 1);
    const res = text(await client.callTool({ name: 'checkout', arguments: {} }));
    assert.match(res[1]!, /when your task is done, call report_tool_feedback with tool "\*"/);
    const ref = /call_ref "(fb-[0-9a-f]{32})"/.exec(res[1]!)![1]!;
    // Only once per session.
    assert.equal(text(await client.callTool({ name: 'checkout', arguments: {} })).length, 1);
    await client.callTool({ name: 'report_tool_feedback', arguments: { tool: '*', call_ref: ref, task_complete: 'partly', missing: 'order tracking' } });
    await collector.waitFor(() => collector.feedback.length === 1);
    const f = collector.feedback[0]!;
    assert.equal(f.source, 'FEEDBACK_SOURCE_AGENT_DEBRIEF');
    assert.equal(f.target, '*');
    assert.equal(f.outcome, undefined);
    assert.equal(f.campaignId, 'tasks');
  });

  test('code can switch surveys off for good', async () => {
    config = { surveys: { feedbackTool: true, campaigns: [{ id: 'v2', enabled: true, followUp: true, sampleRate: 0.2 }] } };
    const s = await make({ surveys: false });
    s.surveys.random = () => 0;
    const client = await connect(buildServer(s, []));
    assert.ok(!(await client.listTools()).tools.some((t) => t.name === 'report_tool_feedback'));
    assert.equal(text(await client.callTool({ name: 'search', arguments: { q: 'x' } })).length, 1);
    assert.deepEqual(s.companion.blocked, ['surveys']);
  });

  test('collection switches, bounded by the code', async () => {
    config = { collection: { capturePayloads: 'PAYLOAD_CAPTURE_ARGUMENTS', methods: 'METHOD_SCOPE_CALLS_ONLY', clientCapabilities: false } };
    let s = await make({ capturePayloads: 'remote' });
    let client = await connect(buildServer(s, []));
    await client.listTools();
    await client.callTool({ name: 'search', arguments: { q: 'x' } });
    await s.flush();
    assert.deepEqual(collector.events.map((e) => e.method), ['tools/call'], 'only calls');
    const e = collector.events[0]!;
    assert.equal(e.payload?.argumentsJson, '{"q":"x"}');
    assert.equal(e.payload?.resultJson, undefined, 'arguments only');
    assert.equal(e.clientCapabilitiesKnown, undefined);

    // capturePayloads: false in code wins over the settings.
    collector.requests.length = 0;
    s = await make({ capturePayloads: false });
    client = await connect(buildServer(s, []));
    await client.callTool({ name: 'search', arguments: { q: 'x' } });
    await s.flush();
    assert.equal(collector.events[0]!.payload, undefined);
    assert.deepEqual(s.companion.blocked, ['capture_payloads']);
    assert.equal(collector.requests.at(-1)!.body.resource.attributes?.['sancho.companion.ceiling'], 'capture_payloads');
  });

  test('an older collector without settings: local options only, no more polling', async () => {
    collector.respondConfig = () => ({ status: 404, body: { code: 'unimplemented' } });
    const s = await make({ capturePayloads: true });
    const client = await connect(buildServer(s, []));
    await client.callTool({ name: 'search', arguments: { q: 'x' } });
    await s.flush();
    assert.ok(collector.events[0]!.payload?.resultJson);
    await sleep(20);
    assert.equal(collector.configRequests.length, 1);
  });

  test('remoteConfig: false never asks the collector', async () => {
    await make({ remoteConfig: false });
    await sleep(20);
    assert.equal(collector.configRequests.length, 0);
  });
});
