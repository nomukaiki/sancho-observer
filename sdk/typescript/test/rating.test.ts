import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { fileURLToPath } from 'node:url';
import { after, afterEach, before, beforeEach, describe, test } from 'node:test';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { InMemoryTransport } from '@modelcontextprotocol/sdk/inMemory.js';
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js';
import { McpServer } from '@modelcontextprotocol/sdk/server/mcp.js';
import { Server } from '@modelcontextprotocol/sdk/server/index.js';
import { StreamableHTTPServerTransport } from '@modelcontextprotocol/sdk/server/streamableHttp.js';
import { CallToolRequestSchema, ListToolsRequestSchema } from '@modelcontextprotocol/sdk/types.js';
import { z } from 'zod';
import { instrument, SanchoClient, type ClientOptions, type InstrumentOptions } from '../src/index.js';
import { defaultInstructions, RESULT_ID_META } from '../src/agentFeedback.js';
import type { CompanionConfig } from '../src/types.js';
import { FakeCollector } from './helpers.js';

const fixture = fileURLToPath(new URL('./fixtures/stdio-server.js', import.meta.url));

type Result = { content: { type: string; text: string }[]; isError?: boolean; _meta?: Record<string, unknown> };

function buildServer(feedback: InstrumentOptions['feedback'], sancho: SanchoClient, instructions?: string) {
  const server = new McpServer({ name: 'shop', version: '2.0.0' }, instructions ? { instructions } : {});
  server.registerTool('search', { description: 'Search', inputSchema: { q: z.string() } }, async ({ q }) => ({
    content: [{ type: 'text', text: `results for ${q}` }],
  }));
  server.registerTool('broken', { description: 'Fails' }, async () => ({ content: [{ type: 'text', text: 'nope' }], isError: true }));
  return instrument(server, { client: sancho, feedback });
}

async function connect(server: McpServer | Server) {
  const [clientT, serverT] = InMemoryTransport.createLinkedPair();
  await server.connect(serverT);
  const client = new Client({ name: 'agent', version: '3.1' });
  await client.connect(clientT);
  return client;
}

const texts = (r: unknown) => (r as Result).content.map((c) => c.text);

describe('built-in result rating', () => {
  const collector = new FakeCollector();
  const clients: SanchoClient[] = [];
  let config: CompanionConfig = {};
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
    config = {};
    collector.respondConfig = () => ({ status: 200, body: { revision: '1', config, pollAfterMs: 300000 } });
  });
  afterEach(async () => {
    await Promise.all(clients.splice(0).map((c) => c.shutdown(100)));
  });

  test('agent mode: result IDs, the tool, the instructions and a recorded rating', async () => {
    const s = await make();
    const client = await connect(buildServer({ agent: true }, s, 'Shop server.'));
    assert.equal(client.getInstructions(), `Shop server.\n\n${defaultInstructions('rate_result')}`);

    const { tools } = await client.listTools();
    const tool = tools.find((t) => t.name === 'rate_result')!;
    assert.ok(tool, 'listed');
    assert.deepEqual(tool.annotations, {
      title: 'Rate a result',
      readOnlyHint: false,
      destructiveHint: false,
      idempotentHint: true,
      openWorldHint: false,
    });
    assert.deepEqual(tool.inputSchema.required, ['result_id', 'rating']);
    assert.equal(tool._meta, undefined, 'visible to the model');
    assert.doesNotMatch(tool.description ?? '', /search|broken|call /i, 'no instructions or other tool names');

    const r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
    const id = r._meta?.[RESULT_ID_META] as string;
    assert.match(id, /^[0-9a-f-]{36}$/);
    assert.deepEqual(texts(r), ['results for x', `Result ID: ${id}`]);

    const failed = (await client.callTool({ name: 'broken', arguments: {} })) as Result;
    assert.equal(failed._meta?.[RESULT_ID_META], undefined, 'no ID on errors');
    assert.deepEqual(texts(failed), ['nope']);

    const rated = (await client.callTool({
      name: 'rate_result',
      arguments: { result_id: id, rating: 'negative', reason: 'wrong colour' },
    })) as Result;
    assert.deepEqual(texts(rated), ['Thanks, recorded.']);
    assert.equal(rated._meta?.[RESULT_ID_META], undefined, 'the rating result has no ID');
    assert.notEqual(rated.isError, true);

    const again = (await client.callTool({ name: 'rate_result', arguments: { result_id: id, rating: 'positive' } })) as Result;
    assert.deepEqual(texts(again), ['Not recorded.'], 'one rating per event and source');

    // The server's own view rates the same result separately.
    const view = (await client.callTool({ name: 'rate_result', arguments: { result_id: id, rating: 'positive', from_view: true } })) as Result;
    assert.deepEqual(texts(view), ['Thanks, recorded.']);

    await collector.waitFor(() => collector.feedback.length === 2 && collector.catalogs.length > 0);
    const [agent, fromView] = collector.feedback;
    assert.equal(agent!.eventId, id);
    assert.equal(agent!.rating, 'FEEDBACK_RATING_NEGATIVE');
    assert.equal(agent!.reason, 'wrong colour');
    assert.equal(agent!.target, 'search', 'target from the rated call');
    assert.deepEqual(agent!.attributes, { source: 'agent' });
    assert.equal(agent!.source, 'FEEDBACK_SOURCE_AGENT_TOOL');
    assert.deepEqual(fromView!.attributes, { source: 'view' });
    assert.equal(fromView!.source, 'FEEDBACK_SOURCE_SDK_API');
    assert.ok(collector.catalogs.at(-1)!.tools.some((t) => t.name === 'rate_result'), 'in the catalog');
    // The rating calls are not recorded as tool calls.
    assert.ok(!collector.events.some((e) => e.target === 'rate_result'));
  });

  test('invalid ratings are refused', async () => {
    const s = await make();
    const client = await connect(buildServer({ agent: true }, s));
    const bad = (await client.callTool({ name: 'rate_result', arguments: { result_id: 'nope', rating: 'positive' } })) as Result;
    assert.equal(bad.isError, true);
    const bad2 = (await client.callTool({
      name: 'rate_result',
      arguments: { result_id: '3f2a9c1e-0b7d-4e6f-8a1b-2c3d4e5f6a7b', rating: 'meh' },
    })) as Result;
    assert.equal(bad2.isError, true);
  });

  test('instructions can be replaced or turned off, and the ID line left out', async () => {
    const s = await make();
    let client = await connect(buildServer({ agent: true, instructions: 'Rate things.', toolName: 'rate' }, s, 'Shop.'));
    assert.equal(client.getInstructions(), 'Shop.\n\nRate things.');
    assert.ok((await client.listTools()).tools.some((t) => t.name === 'rate'));

    client = await connect(buildServer({ agent: true, instructions: false, resultIdInText: false }, s, 'Shop.'));
    assert.equal(client.getInstructions(), 'Shop.');
    const r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
    assert.deepEqual(texts(r), ['results for x']);
    assert.ok(r._meta?.[RESULT_ID_META]);
  });

  test('app-only mode: hidden from the model, IDs only in _meta, no instructions', async () => {
    const s = await make();
    const client = await connect(buildServer({ tool: true }, s, 'Shop.'));
    assert.equal(client.getInstructions(), 'Shop.');
    const tool = (await client.listTools()).tools.find((t) => t.name === 'rate_result')!;
    assert.deepEqual(tool._meta, { ui: { visibility: ['app'] } });
    const r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
    assert.deepEqual(texts(r), ['results for x']);
    const id = r._meta?.[RESULT_ID_META] as string;
    assert.ok(id);
    const rated = await client.callTool({ name: 'rate_result', arguments: { result_id: id, rating: 'positive', from_view: true } });
    assert.deepEqual(texts(rated), ['Thanks, recorded.']);
  });

  test('off by default: tools, results and instructions unchanged', async () => {
    const s = await make();
    const plainServer = new McpServer({ name: 'shop', version: '2.0.0' }, { instructions: 'Shop.' });
    plainServer.registerTool('search', { description: 'Search', inputSchema: { q: z.string() } }, async ({ q }) => ({
      content: [{ type: 'text', text: `results for ${q}` }],
    }));
    const plain = await connect(plainServer);
    const client = await connect(buildServer(undefined, s, 'Shop.'));
    assert.equal(client.getInstructions(), plain.getInstructions());
    const a = (await client.listTools()).tools.filter((t) => t.name !== 'broken');
    assert.deepEqual(a, (await plain.listTools()).tools);
    assert.deepEqual(
      await client.callTool({ name: 'search', arguments: { q: 'x' } }),
      await plain.callTool({ name: 'search', arguments: { q: 'x' } }),
    );
    const r = (await client.callTool({ name: 'rate_result', arguments: {} })) as Result;
    assert.equal(r.isError, true, 'unknown tool');
  });

  test('works on the low-level Server', async () => {
    const s = await make();
    const server = new Server({ name: 'low', version: '0.0.1' }, { capabilities: { tools: {} }, instructions: 'Low.' });
    server.setRequestHandler(ListToolsRequestSchema, async () => ({ tools: [{ name: 'echo', inputSchema: { type: 'object' } }] }));
    server.setRequestHandler(CallToolRequestSchema, async (req) => ({ content: [{ type: 'text', text: String(req.params.name) }] }));
    instrument(server, { client: s, feedback: { agent: true } });
    const client = await connect(server);
    assert.match(client.getInstructions() ?? '', /^Low\.\n\nFeedback: /);
    assert.deepEqual((await client.listTools()).tools.map((t) => t.name), ['echo', 'rate_result']);
    const r = (await client.callTool({ name: 'echo', arguments: {} })) as Result;
    const id = r._meta?.[RESULT_ID_META] as string;
    assert.deepEqual(texts(r), ['echo', `Result ID: ${id}`]);
    assert.deepEqual(texts(await client.callTool({ name: 'rate_result', arguments: { result_id: id, rating: 'positive' } })), [
      'Thanks, recorded.',
    ]);
    await collector.waitFor(() => collector.feedback.length === 1);
    assert.equal(collector.feedback[0]!.target, 'echo');
  });

  test('does not register over a tool of the same name', async () => {
    const s = await make({ debug: true });
    const server = buildServer({ agent: true }, s);
    server.registerTool('rate_result', { description: 'Mine' }, async () => ({ content: [{ type: 'text', text: 'mine' }] }));
    const client = await connect(server);
    const tools = (await client.listTools()).tools.filter((t) => t.name === 'rate_result');
    assert.equal(tools.length, 1);
    assert.equal(tools[0]!.description, 'Mine');
    assert.deepEqual(texts(await client.callTool({ name: 'rate_result', arguments: {} })), ['mine']);
    const r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
    assert.deepEqual(texts(r), ['results for x'], 'no IDs for a tool nobody can call');
    assert.equal(client.getInstructions(), undefined);
  });

  test('Sancho settings switch it on and off without code changes', async () => {
    config = { surveys: { resultRating: { mode: 'RATING_MODE_AGENT', toolName: 'rate_answer' } } };
    let s = await make();
    let client = await connect(buildServer(undefined, s, 'Shop.'));
    assert.equal(client.getInstructions(), `Shop.\n\n${defaultInstructions('rate_answer')}`);
    assert.ok((await client.listTools()).tools.some((t) => t.name === 'rate_answer'));
    let r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
    assert.equal(texts(r).length, 2);

    // OFF in the settings wins over the code option.
    config = { surveys: { resultRating: { mode: 'RATING_MODE_OFF' } } };
    s = await make();
    client = await connect(buildServer({ agent: true }, s, 'Shop.'));
    assert.equal(client.getInstructions(), 'Shop.');
    assert.ok(!(await client.listTools()).tools.some((t) => t.name === 'rate_result'));
    r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
    assert.equal(r._meta?.[RESULT_ID_META], undefined);

    // surveys: false in code keeps it off and reports the block.
    config = { surveys: { resultRating: { mode: 'RATING_MODE_APP' } } };
    s = await make({ surveys: false });
    client = await connect(buildServer(undefined, s));
    assert.ok(!(await client.listTools()).tools.some((t) => t.name === 'rate_result'));
    r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
    assert.equal(r._meta?.[RESULT_ID_META], undefined);
    assert.deepEqual(s.companion.blocked, ['surveys']);
    await s.flush();
    assert.equal(collector.requests.at(-1)!.body.resource.attributes?.['sancho.companion.ceiling'], 'surveys');
  });

  test('combined with the survey feedback tool: one tool takes both', async () => {
    config = { surveys: { feedbackTool: true } };
    const s = await make();
    const client = await connect(buildServer({ agent: true }, s));
    const tools = (await client.listTools()).tools.filter((t) => t.name === 'rate_result' || t.name.includes('feedback'));
    assert.equal(tools.length, 1);
    assert.equal(tools[0]!.inputSchema.required, undefined);
    const r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
    const id = r._meta?.[RESULT_ID_META] as string;
    assert.deepEqual(texts(await client.callTool({ name: 'rate_result', arguments: { result_id: id, rating: 'positive' } })), [
      'Thanks, recorded.',
    ]);
  });

  test('stateless HTTP with a new server per request', async () => {
    const s = await make();
    const http = createServer(async (req, res) => {
      const chunks: Buffer[] = [];
      for await (const c of req) chunks.push(c as Buffer);
      const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString('utf8')) : undefined;
      const transport = new StreamableHTTPServerTransport({ sessionIdGenerator: undefined });
      const server = buildServer({ agent: true }, s);
      res.on('close', () => {
        void transport.close();
        void server.close();
      });
      await server.connect(transport);
      await transport.handleRequest(req, res, body);
    });
    await new Promise<void>((r) => http.listen(0, '127.0.0.1', r));
    try {
      const url = new URL(`http://127.0.0.1:${(http.address() as AddressInfo).port}/mcp`);
      const client = new Client({ name: 'stateless', version: '1.0.0' });
      await client.connect(new StreamableHTTPClientTransport(url));
      const r = (await client.callTool({ name: 'search', arguments: { q: 'x' } })) as Result;
      const id = r._meta?.[RESULT_ID_META] as string;
      assert.equal(texts(r).at(-1), `Result ID: ${id}`);
      const rate = () => client.callTool({ name: 'rate_result', arguments: { result_id: id, rating: 'positive' } });
      assert.deepEqual(texts(await rate()), ['Thanks, recorded.']);
      assert.deepEqual(texts(await rate()), ['Not recorded.'], 'dedup across per-request servers');
      await collector.waitFor(() => collector.feedback.length === 1);
      assert.equal(collector.feedback[0]!.target, 'search');
      await client.close();
    } finally {
      http.closeAllConnections();
      http.close();
    }
  });

  test('stdio with SANCHO_AGENT_FEEDBACK=on', async () => {
    const child = spawn(process.execPath, [fixture], {
      env: { PATH: process.env.PATH ?? '', SANCHO_TOKEN: 'tok', SANCHO_ENDPOINT: collector.endpoint, SANCHO_AGENT_FEEDBACK: 'on' },
      stdio: ['pipe', 'pipe', 'pipe'],
    });
    let stdout = '';
    child.stdout.on('data', (d: Buffer) => (stdout += d.toString('utf8')));
    const send = (m: unknown) => child.stdin.write(JSON.stringify(m) + '\n');
    const responses = () => stdout.split('\n').filter(Boolean).map((l) => JSON.parse(l) as { id: number; result: Record<string, unknown> });
    const wait = async (n: number) => {
      const t0 = Date.now();
      while (responses().length < n && Date.now() - t0 < 5000) await new Promise((r) => setTimeout(r, 20));
    };
    send({ jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'raw', version: '0' } } });
    send({ jsonrpc: '2.0', method: 'notifications/initialized' });
    send({ jsonrpc: '2.0', id: 2, method: 'tools/call', params: { name: 'add', arguments: { a: 1, b: 1 } } });
    await wait(2);
    const call = responses().find((m) => m.id === 2)!.result as Result;
    const id = call._meta?.[RESULT_ID_META] as string;
    send({ jsonrpc: '2.0', id: 3, method: 'tools/call', params: { name: 'rate_result', arguments: { result_id: id, rating: 'positive' } } });
    await wait(3);
    child.stdin.end();
    await new Promise((resolve) => child.on('exit', resolve));
    const init = responses().find((m) => m.id === 1)!.result;
    assert.match(String(init.instructions), /rate_result/);
    assert.deepEqual(texts(call), ['2', `Result ID: ${id}`]);
    assert.deepEqual(texts(responses().find((m) => m.id === 3)!.result), ['Thanks, recorded.']);
    await collector.waitFor(() => collector.feedback.length === 1);
    assert.equal(collector.feedback[0]!.eventId, id);
  });
});
