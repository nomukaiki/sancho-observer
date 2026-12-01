import assert from 'node:assert/strict';
import { after, before, beforeEach, describe, test } from 'node:test';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { InMemoryTransport } from '@modelcontextprotocol/sdk/inMemory.js';
import { McpServer, ResourceTemplate } from '@modelcontextprotocol/sdk/server/mcp.js';
import { Server } from '@modelcontextprotocol/sdk/server/index.js';
import { CallToolRequestSchema, ListToolsRequestSchema } from '@modelcontextprotocol/sdk/types.js';
import { z } from 'zod';
import { instrument, SanchoClient } from '../src/index.js';
import type { McpEvent } from '../src/types.js';
import { FakeCollector } from './helpers.js';

function buildServer(): McpServer {
  const server = new McpServer({ name: 'issue-tracker', version: '1.4.0' });
  server.registerTool(
    'search_issues',
    { description: 'Search issues', inputSchema: { query: z.string(), apiKey: z.string().optional() } },
    async ({ query }) => ({ content: [{ type: 'text', text: `found ${query}` }] }),
  );
  server.registerTool('fail', { description: 'Always fails' }, async () => ({
    content: [{ type: 'text', text: 'boom' }],
    isError: true,
  }));
  server.registerTool('throws', { description: 'Throws' }, async () => {
    throw new Error('kaput');
  });
  server.registerPrompt('summarize', { description: 'Summarize' }, async () => ({
    messages: [{ role: 'user', content: { type: 'text', text: 'hi' } }],
  }));
  server.registerResource(
    'issue',
    new ResourceTemplate('issues://{id}', { list: undefined }),
    { description: 'One issue' },
    async (uri) => ({ contents: [{ uri: uri.href, text: 'issue' }] }),
  );
  return server;
}

async function connect(server: { connect(t: InMemoryTransport): Promise<void> }) {
  const [clientT, serverT] = InMemoryTransport.createLinkedPair();
  await server.connect(serverT);
  const client = new Client({ name: 'test-agent', version: '2.3.1', title: 'Test Agent' });
  await client.connect(clientT);
  return client;
}

describe('instrument() end to end', () => {
  const collector = new FakeCollector();
  let sancho: SanchoClient;
  const byMethod = (m: string, target?: string): McpEvent | undefined =>
    collector.events.find((e) => e.method === m && (target === undefined || e.target === target));

  before(() => collector.start());
  after(async () => {
    await sancho?.shutdown(100);
    await collector.stop();
  });
  beforeEach(() => {
    collector.requests.length = 0;
  });

  test('records one event per request with status, target, client and sizes', async () => {
    sancho = new SanchoClient({ token: 'tok', endpoint: collector.endpoint, flushIntervalMs: 20 });
    const server = instrument(buildServer(), { client: sancho, eventAttributes: { region: 'eu' } });
    const client = await connect(server);

    const ok = await client.callTool({ name: 'search_issues', arguments: { query: 'bug' } });
    assert.deepEqual(ok.content, [{ type: 'text', text: 'found bug' }]);
    await client.callTool({ name: 'fail', arguments: {} });
    await client.callTool({ name: 'throws', arguments: {} });
    await client.getPrompt({ name: 'summarize' });
    await client.readResource({ uri: 'issues://42' });
    await assert.rejects(client.request({ method: 'nope/nope', params: {} }, z.object({})));
    await client.listTools();

    await collector.waitFor(() => collector.events.length >= 8 && collector.catalogs.length >= 1);
    await client.close();

    const init = byMethod('initialize')!;
    assert.equal(init.status, 'CALL_STATUS_OK');
    assert.ok(init.protocolVersion);

    const call = byMethod('tools/call', 'search_issues')!;
    assert.equal(call.status, 'CALL_STATUS_OK');
    assert.deepEqual(call.client, { name: 'test-agent', version: '2.3.1', title: 'Test Agent' });
    assert.equal(call.protocolVersion, init.protocolVersion);
    assert.equal(call.transport, 'TRANSPORT_OTHER');
    assert.match(call.traceId!, /^[0-9a-f]{32}$/);
    assert.match(call.spanId!, /^[0-9a-f]{16}$/);
    assert.equal(call.parentSpanId, undefined);
    assert.ok(call.sessionKey);
    assert.equal(call.sessionKey, init.sessionKey);
    assert.ok(call.requestBytes! > 0 && call.responseBytes! > 0);
    assert.ok(Number(call.durationUs) >= 0);
    assert.ok(BigInt(call.startTimeUnixNano) > 1_700_000_000_000_000_000n);
    assert.deepEqual(call.attributes, { region: 'eu' });
    assert.equal(call.payload, undefined, 'payloads are off by default');
    assert.match(call.jsonrpcRequestId!, /^\d+$/);

    const fail = byMethod('tools/call', 'fail')!;
    assert.equal(fail.status, 'CALL_STATUS_TOOL_ERROR');
    assert.equal(fail.errorMessage, 'boom');
    assert.equal(byMethod('tools/call', 'throws')!.status, 'CALL_STATUS_TOOL_ERROR');

    assert.equal(byMethod('prompts/get')!.target, 'summarize');
    assert.equal(byMethod('resources/read')!.target, 'issues://{id}', 'resource URIs map to their template');

    const unknown = byMethod('nope/nope')!;
    assert.equal(unknown.status, 'CALL_STATUS_PROTOCOL_ERROR');
    assert.equal(unknown.errorCode, -32601);

    const catalog = collector.catalogs[0]!;
    assert.match(catalog.hash, /^[0-9a-f]{64}$/);
    assert.deepEqual(catalog.tools.map((t) => t.name), ['fail', 'search_issues', 'throws']);
    assert.ok(JSON.parse(catalog.tools[1]!.inputSchemaJson!).properties.query);
    assert.deepEqual(catalog.prompts.map((p) => p.name), ['summarize']);
    assert.deepEqual(catalog.resources, [{ uri: 'issues://{id}', name: 'issue', description: 'One issue', isTemplate: true }]);

    const req = collector.requests[0]!;
    assert.equal(req.body.resource.serverName, 'issue-tracker');
    assert.equal(req.body.resource.serverVersion, '1.4.0');
  });

  test('uses _meta clientInfo and traceparent (2026-07-28 style)', async () => {
    const s = new SanchoClient({ token: 'tok', endpoint: collector.endpoint, flushIntervalMs: 20 });
    const client = await connect(instrument(buildServer(), { client: s }));
    await client.callTool({
      name: 'search_issues',
      arguments: { query: 'x' },
      _meta: {
        'io.modelcontextprotocol/clientInfo': { name: 'claude-code', version: '9.0.0' },
        traceparent: '00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01',
      },
    });
    await collector.waitFor(() => !!byMethod('tools/call'));
    const e = byMethod('tools/call')!;
    assert.deepEqual(e.client, { name: 'claude-code', version: '9.0.0' });
    assert.equal(e.traceId, '4bf92f3577b34da6a3ce929d0e0e4736');
    assert.equal(e.parentSpanId, '00f067aa0ba902b7');
    assert.notEqual(e.spanId, '00f067aa0ba902b7');
    await client.close();
    await s.shutdown(100);
  });

  test('captures redacted payloads only when enabled', async () => {
    const s = new SanchoClient({ token: 'tok', endpoint: collector.endpoint, flushIntervalMs: 20, capturePayloads: true });
    const client = await connect(instrument(buildServer(), { client: s }));
    await client.callTool({ name: 'search_issues', arguments: { query: 'bug', apiKey: 'sk-secret' } });
    await collector.waitFor(() => !!byMethod('tools/call'));
    const e = byMethod('tools/call')!;
    assert.deepEqual(JSON.parse(e.payload!.argumentsJson!), { query: 'bug', apiKey: '[REDACTED]' });
    assert.deepEqual(JSON.parse(e.payload!.resultJson!).content, [{ type: 'text', text: 'found bug' }]);
    await client.close();
    await s.shutdown(100);
  });

  test('sends a new catalog when tools change after connect', async () => {
    const s = new SanchoClient({ token: 'tok', endpoint: collector.endpoint, flushIntervalMs: 20 });
    const server = instrument(new McpServer({ name: 'changing', version: '1.0.0' }), { client: s });
    server.registerTool('a', { description: 'a' }, async () => ({ content: [] }));
    const client = await connect(server);
    await collector.waitFor(() => collector.catalogs.some((c) => c.tools.length === 1));
    server.registerTool('b', { description: 'b' }, async () => ({ content: [] }));
    await collector.waitFor(() => collector.catalogs.some((c) => c.tools.length === 2));
    await client.close();
    await s.shutdown(100);
  });

  test('instruments the low-level Server, also after connect', async () => {
    const s = new SanchoClient({ token: 'tok', endpoint: collector.endpoint, flushIntervalMs: 20 });
    const server = new Server({ name: 'low', version: '0.0.1' }, { capabilities: { tools: {} } });
    server.setRequestHandler(ListToolsRequestSchema, async () => ({ tools: [{ name: 'echo', inputSchema: { type: 'object' } }] }));
    server.setRequestHandler(CallToolRequestSchema, async (req) => ({ content: [{ type: 'text', text: String(req.params.name) }] }));
    const client = await connect(server);
    instrument(server, { client: s });
    instrument(server, { client: s }); // idempotent
    await client.callTool({ name: 'echo', arguments: {} });
    await collector.waitFor(() => collector.events.length === 1 && collector.catalogs.length === 1);
    assert.equal(byMethod('tools/call')!.target, 'echo');
    assert.equal(collector.catalogs[0]!.tools[0]!.name, 'echo');
    await client.close();
    await s.shutdown(100);
  });

  test('is a no-op without a token and never breaks the server', async () => {
    const saved = process.env.SANCHO_TOKEN;
    delete process.env.SANCHO_TOKEN;
    try {
      const server = buildServer();
      const connectBefore = server.server.connect;
      instrument(server);
      assert.equal(server.server.connect, connectBefore, 'nothing patched');
      instrument({} as object);
      instrument(null as unknown as object);
      const client = await connect(server);
      const r = await client.callTool({ name: 'search_issues', arguments: { query: 'q' } });
      assert.deepEqual(r.content, [{ type: 'text', text: 'found q' }]);
      await client.close();
      assert.equal(collector.requests.length, 0);
    } finally {
      if (saved !== undefined) process.env.SANCHO_TOKEN = saved;
    }
  });

  test('a throwing beforeSend does not break requests', async () => {
    const s = new SanchoClient({ token: 'tok', endpoint: collector.endpoint, flushIntervalMs: 20 });
    const client = await connect(
      instrument(buildServer(), {
        client: s,
        beforeSend: () => {
          throw new Error('bad hook');
        },
      }),
    );
    const r = await client.callTool({ name: 'search_issues', arguments: { query: 'q' } });
    assert.deepEqual(r.content, [{ type: 'text', text: 'found q' }]);
    await client.close();
    await s.shutdown(100);
  });
});
