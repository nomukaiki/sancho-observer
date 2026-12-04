import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { createServer, type Server as HttpServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { after, before, describe, test } from 'node:test';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js';
import { McpServer } from '@modelcontextprotocol/sdk/server/mcp.js';
import { StreamableHTTPServerTransport } from '@modelcontextprotocol/sdk/server/streamableHttp.js';
import { currentEventId, instrument, SanchoClient } from '../src/index.js';
import { FakeCollector } from './helpers.js';

function mcpServer(sancho: SanchoClient) {
  const server = new McpServer({ name: 'http-fixture', version: '2.0.0' });
  server.registerTool('ping', { description: 'Ping' }, async () => ({
    content: [{ type: 'text', text: 'pong' }],
    _meta: { eventId: currentEventId() },
  }));
  return instrument(server, { client: sancho });
}

async function listen(handler: Parameters<typeof createServer>[1]): Promise<{ http: HttpServer; url: URL }> {
  const http = createServer(handler);
  await new Promise<void>((r) => http.listen(0, '127.0.0.1', r));
  return { http, url: new URL(`http://127.0.0.1:${(http.address() as AddressInfo).port}/mcp`) };
}

async function readBody(req: import('node:http').IncomingMessage): Promise<unknown> {
  const chunks: Buffer[] = [];
  for await (const c of req) chunks.push(c as Buffer);
  return chunks.length ? JSON.parse(Buffer.concat(chunks).toString('utf8')) : undefined;
}

describe('streamable HTTP transport', () => {
  const collector = new FakeCollector();
  let sancho: SanchoClient;
  before(async () => {
    await collector.start();
    sancho = new SanchoClient({ token: 'tok_http', endpoint: collector.endpoint, flushIntervalMs: 20 });
  });
  after(async () => {
    await sancho.shutdown(100);
    await collector.stop();
  });

  test('stateful: session id is the session key', async () => {
    const transports = new Map<string, StreamableHTTPServerTransport>();
    const { http, url } = await listen(async (req, res) => {
      const body = await readBody(req);
      const sid = req.headers['mcp-session-id'] as string | undefined;
      let transport = sid ? transports.get(sid) : undefined;
      if (!transport) {
        transport = new StreamableHTTPServerTransport({
          sessionIdGenerator: () => randomUUID(),
          onsessioninitialized: (id) => void transports.set(id, transport!),
        });
        await mcpServer(sancho).connect(transport);
      }
      await transport.handleRequest(req, res, body);
    });
    const clientTransport = new StreamableHTTPClientTransport(url);
    const client = new Client({ name: 'http-test', version: '1.0.0' });
    await client.connect(clientTransport);
    await client.callTool({ name: 'ping', arguments: {} });
    await collector.waitFor(() => collector.events.some((e) => e.method === 'tools/call' && e.sessionKey === clientTransport.sessionId));
    const e = collector.events.find((ev) => ev.method === 'tools/call')!;
    assert.equal(e.transport, 'TRANSPORT_STREAMABLE_HTTP');
    assert.equal(e.target, 'ping');
    assert.ok(e.protocolVersion);
    assert.deepEqual(e.client, { name: 'http-test', version: '1.0.0' });
    await client.close();
    for (const t of transports.values()) await t.close();
    http.closeAllConnections();
    http.close();
  });

  test('stateless: a new server per request, catalog sent once', async () => {
    collector.requests.length = 0;
    const { http, url } = await listen(async (req, res) => {
      const body = await readBody(req);
      const transport = new StreamableHTTPServerTransport({ sessionIdGenerator: undefined });
      const server = mcpServer(sancho);
      res.on('close', () => {
        void transport.close();
        void server.close();
      });
      await server.connect(transport);
      await transport.handleRequest(req, res, body);
    });
    const client = new Client({ name: 'stateless', version: '1.0.0' });
    await client.connect(
      new StreamableHTTPClientTransport(url, { requestInit: { headers: { 'User-Agent': 'stateless-agent/1.0 (test)' } } }),
    );
    const ids: unknown[] = [];
    for (let i = 0; i < 3; i++) ids.push((await client.callTool({ name: 'ping', arguments: {} }))._meta?.eventId);
    await collector.waitFor(() => collector.events.filter((e) => e.method === 'tools/call').length === 3);
    // currentEventId() in the handler names the recorded event.
    assert.deepEqual(
      ids.sort(),
      collector.events.filter((ev) => ev.method === 'tools/call').map((ev) => ev.eventId).sort(),
    );
    for (const e of collector.events.filter((ev) => ev.method === 'tools/call')) {
      assert.equal(e.transport, 'TRANSPORT_STREAMABLE_HTTP');
      assert.equal(e.status, 'CALL_STATUS_OK');
      assert.equal(e.sessionKey, undefined);
      // Only initialize carries clientInfo here; the User-Agent lets the collector fill it in.
      assert.equal(e.userAgent, 'stateless-agent/1.0 (test)');
    }
    const init = collector.events.find((ev) => ev.method === 'initialize' && ev.userAgent === 'stateless-agent/1.0 (test)');
    assert.deepEqual(init?.client, { name: 'stateless', version: '1.0.0' });
    assert.ok(collector.catalogs.length <= 1, 'the catalog is not resent per request');
    await client.close();
    http.closeAllConnections();
    http.close();
  });
});
