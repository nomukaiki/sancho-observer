import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { after, before, beforeEach, describe, test } from 'node:test';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js';
import { FakeCollector } from './helpers.js';

const fixture = fileURLToPath(new URL('./fixtures/stdio-server.js', import.meta.url));

describe('stdio transport', () => {
  const collector = new FakeCollector();
  before(() => collector.start());
  after(() => collector.stop());
  beforeEach(() => {
    collector.requests.length = 0;
    collector.respond = (req) => ({ status: 200, body: { acceptedEvents: req.body.events.length } });
  });

  const env = (extra: Record<string, string> = {}) => ({
    PATH: process.env.PATH ?? '',
    SANCHO_TOKEN: 'tok_stdio',
    SANCHO_ENDPOINT: collector.endpoint,
    SANCHO_DEBUG: '1',
    ...extra,
  });

  test('records requests from a real MCP client over stdio', async () => {
    const transport = new StdioClientTransport({ command: process.execPath, args: [fixture], env: env(), stderr: 'pipe' });
    const client = new Client({ name: 'stdio-test', version: '1.0.0' });
    await client.connect(transport);
    const r = await client.callTool({ name: 'add', arguments: { a: 2, b: 3 } });
    assert.deepEqual(r.content, [{ type: 'text', text: '5' }]);
    await collector.waitFor(() => collector.events.some((e) => e.method === 'tools/call'));
    await client.close();
    const e = collector.events.find((ev) => ev.method === 'tools/call')!;
    assert.equal(e.transport, 'TRANSPORT_STDIO');
    assert.equal(e.target, 'add');
    assert.deepEqual(e.client, { name: 'stdio-test', version: '1.0.0' });
    assert.ok(e.sessionKey);
    assert.equal(collector.requests[0]!.body.resource.serverName, 'stdio-fixture');
    assert.equal(collector.catalogs[0]!.tools[0]!.name, 'add');
  });

  async function runRaw(extraEnv: Record<string, string> = {}) {
    const child = spawn(process.execPath, [fixture], { env: env(extraEnv), stdio: ['pipe', 'pipe', 'pipe'] });
    let stdout = '';
    let stderr = '';
    child.stdout.on('data', (d: Buffer) => (stdout += d.toString('utf8')));
    child.stderr.on('data', (d: Buffer) => (stderr += d.toString('utf8')));
    const lines = [
      { jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'raw', version: '0' } } },
      { jsonrpc: '2.0', method: 'notifications/initialized' },
      { jsonrpc: '2.0', id: 2, method: 'tools/call', params: { name: 'add', arguments: { a: 1, b: 1 } } },
    ];
    for (const l of lines) child.stdin.write(JSON.stringify(l) + '\n');
    // Wait for both responses, then close stdin: the server process must exit on its own.
    const t0 = Date.now();
    while (stdout.split('\n').filter(Boolean).length < 2 && Date.now() - t0 < 5000) await new Promise((r) => setTimeout(r, 20));
    child.stdin.end();
    const code = await new Promise<number | null>((resolve) => child.on('exit', resolve));
    return { code, stdout, stderr, elapsed: Date.now() - t0 };
  }

  test('writes only JSON-RPC to stdout, exits when stdin closes and flushes on exit', async () => {
    const { code, stdout, stderr, elapsed } = await runRaw();
    assert.equal(code, 0);
    const lines = stdout.split('\n').filter(Boolean);
    assert.equal(lines.length, 2);
    for (const l of lines) assert.equal(JSON.parse(l).jsonrpc, '2.0');
    assert.match(stderr, /\[sancho\] /, 'debug logs go to stderr');
    assert.ok(elapsed < 4000, `exited after ${elapsed} ms`);
    // The 2 s flush interval had not elapsed: these were sent by the exit flush.
    assert.deepEqual(collector.events.map((e) => e.method).sort(), ['initialize', 'tools/call']);
  });

  test('on unauthenticated it logs once to stderr and stdout stays clean', async () => {
    collector.respond = () => ({ status: 401, body: { code: 'unauthenticated', message: 'unknown token' } });
    const { code, stdout, stderr } = await runRaw();
    assert.equal(code, 0);
    for (const l of stdout.split('\n').filter(Boolean)) assert.equal(JSON.parse(l).jsonrpc, '2.0');
    assert.equal(stderr.split('rejected SANCHO_TOKEN').length - 1, 1);
  });

  test('without SANCHO_TOKEN nothing is sent and nothing is logged', async () => {
    const { code, stdout, stderr } = await runRaw({ SANCHO_TOKEN: '', SANCHO_DEBUG: '' });
    assert.equal(code, 0);
    assert.equal(stdout.split('\n').filter(Boolean).length, 2);
    assert.equal(stderr, '');
    assert.equal(collector.requests.length, 0);
  });
});
