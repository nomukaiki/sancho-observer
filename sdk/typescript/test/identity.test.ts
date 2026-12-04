import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { createServer, type IncomingMessage, type Server as HttpServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { after, before, beforeEach, describe, test } from 'node:test';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js';
import { InMemoryTransport } from '@modelcontextprotocol/sdk/inMemory.js';
import { McpServer } from '@modelcontextprotocol/sdk/server/mcp.js';
import { StreamableHTTPServerTransport } from '@modelcontextprotocol/sdk/server/streamableHttp.js';
import { z } from 'zod';
import { hashIdentity, instrument, SanchoClient, setIdentity, type IdentifyContext, type InstrumentOptions } from '../src/index.js';
import { resolveConfig } from '../src/config.js';
import type { McpEvent } from '../src/types.js';
import type { AuthInfo } from '@modelcontextprotocol/sdk/server/auth/types.js';
import { FakeCollector, sleep } from './helpers.js';

describe('hashIdentity', () => {
  test('matches the cross-SDK test vectors', () => {
    assert.equal(hashIdentity('user-123'), 'fcdec6df4d44dbc637c7c5b58efface5');
    assert.equal(hashIdentity('user-123', 'pepper'), 'b2960a128fd2b0ea78f70f2f435c5279');
    assert.equal(hashIdentity('acct-9', 'pepper'), '6106b707a4a05b17b8baff47bc6af9b3');
  });

  test('trims the id before hashing', () => {
    assert.equal(hashIdentity('  user-123\n'), 'fcdec6df4d44dbc637c7c5b58efface5');
    assert.equal(hashIdentity(' user-123 ', 'pepper'), 'b2960a128fd2b0ea78f70f2f435c5279');
  });
});

describe('identity config and limits', () => {
  test('hashing is on by default; salt comes from the option or SANCHO_IDENTITY_SALT', () => {
    assert.equal(resolveConfig({}, {}).hashIdentities, true);
    assert.equal(resolveConfig({}, {}).identitySalt, undefined);
    assert.equal(resolveConfig({}, { SANCHO_IDENTITY_SALT: 'pepper' }).identitySalt, 'pepper');
    assert.equal(resolveConfig({ identitySalt: 'salt' }, { SANCHO_IDENTITY_SALT: 'pepper' }).identitySalt, 'salt');
    assert.equal(resolveConfig({ hashIdentities: false }, {}).hashIdentities, false);
  });

  test('SanchoClient hashes with the salt from the environment', () => {
    const prev = process.env.SANCHO_IDENTITY_SALT;
    process.env.SANCHO_IDENTITY_SALT = 'pepper';
    try {
      const c = new SanchoClient({});
      assert.deepEqual(c.identityFields({ userId: 'user-123', accountId: 'acct-9' }), {
        userId: 'b2960a128fd2b0ea78f70f2f435c5279',
        accountId: '6106b707a4a05b17b8baff47bc6af9b3',
      });
    } finally {
      if (prev === undefined) delete process.env.SANCHO_IDENTITY_SALT;
      else process.env.SANCHO_IDENTITY_SALT = prev;
    }
  });

  test('without a salt: SHA-256', () => {
    const prev = process.env.SANCHO_IDENTITY_SALT;
    delete process.env.SANCHO_IDENTITY_SALT;
    try {
      assert.deepEqual(new SanchoClient({}).identityFields({ userId: 'user-123' }), { userId: 'fcdec6df4d44dbc637c7c5b58efface5' });
      assert.deepEqual(new SanchoClient({ identitySalt: '' }).identityFields({ userId: 'user-123' }), {
        userId: 'fcdec6df4d44dbc637c7c5b58efface5',
      });
    } finally {
      if (prev !== undefined) process.env.SANCHO_IDENTITY_SALT = prev;
    }
  });

  test('opt-out sends raw ids, trimmed and truncated to 128 bytes on a UTF-8 boundary', () => {
    const c = new SanchoClient({ hashIdentities: false });
    assert.deepEqual(c.identityFields({ userId: '  user-123 ', accountId: 42 }), { userId: 'user-123', accountId: '42' });
    const long = 'a'.repeat(127) + 'é' + 'b'; // 'é' is 2 bytes and straddles byte 128
    assert.equal(c.identityFields({ userId: long }).userId, 'a'.repeat(127));
    assert.equal(Buffer.byteLength(c.identityFields({ userId: 'x'.repeat(500) }).userId!), 128);
  });

  test('empty values are omitted', () => {
    const c = new SanchoClient({ hashIdentities: false });
    assert.deepEqual(c.identityFields({ userId: '   ', accountId: '', traits: {} }), {});
    assert.deepEqual(c.identityFields(null), {});
    assert.deepEqual(c.identityFields({ userId: null, traits: { '': 'x', ' ': 'y', a: '' } }), {});
  });

  test('traits: max 8, key 64 bytes, value 128 bytes, numbers/booleans stringified, others dropped', () => {
    const c = new SanchoClient({});
    const traits: Record<string, unknown> = {
      obj: { nested: true },
      nul: null,
      arr: ['x'],
      plan: 'pro',
      seats: 12,
      trial: false,
      ['k'.repeat(100)]: 'v'.repeat(300),
    };
    for (let i = 0; i < 10; i++) traits[`t${i}`] = `v${i}`;
    const out = c.identityFields({ traits: traits as Record<string, string> }).traits!;
    assert.equal(Object.keys(out).length, 8);
    assert.equal(out.plan, 'pro');
    assert.equal(out.seats, '12');
    assert.equal(out.trial, 'false');
    assert.equal(out['k'.repeat(64)], 'v'.repeat(128));
    assert.equal(out.obj, undefined);
    assert.equal(out.nul, undefined);
    assert.deepEqual(Object.keys(out).slice(4), ['t0', 't1', 't2', 't3']);
  });

  test('traits are never hashed', () => {
    assert.deepEqual(new SanchoClient({}).identityFields({ traits: { plan: 'pro' } }), { traits: { plan: 'pro' } });
  });

  test('setIdentity outside a request is a no-op and never throws', () => {
    setIdentity({ userId: 'nobody' });
    setIdentity(null as never);
    setIdentity(42 as never);
  });
});

function buildServer(onCall?: (name: string) => void): McpServer {
  const server = new McpServer({ name: 'identity-fixture', version: '1.0.0' });
  server.registerTool('whoami', { description: 'Sets the identity after an await', inputSchema: { user: z.string(), delay: z.number().optional() } }, async ({ user, delay }) => {
    onCall?.('whoami');
    await sleep(delay ?? 1);
    setIdentity({ userId: user, traits: { plan: 'pro' } });
    await Promise.resolve();
    setIdentity({ traits: { seats: 3 } });
    return { content: [{ type: 'text', text: user }] };
  });
  server.registerTool('plain', { description: 'Sets nothing' }, async () => ({ content: [{ type: 'text', text: 'ok' }] }));
  server.registerTool('sync', { description: 'Sets the identity synchronously' }, () => {
    setIdentity({ accountId: 'acct-sync' });
    return { content: [{ type: 'text', text: 'ok' }] };
  });
  return server;
}

async function connectInMemory(server: McpServer, instrumentAfterConnect?: () => void) {
  const [clientT, serverT] = InMemoryTransport.createLinkedPair();
  await server.connect(serverT);
  instrumentAfterConnect?.();
  const client = new Client({ name: 'identity-test', version: '1.0.0' });
  await client.connect(clientT);
  return { client, clientT };
}

describe('identity on instrumented servers (in-memory transport)', () => {
  const collector = new FakeCollector();
  let sancho: SanchoClient;
  const calls = (target: string): McpEvent[] => collector.events.filter((e) => e.method === 'tools/call' && e.target === target);

  before(async () => {
    await collector.start();
    sancho = new SanchoClient({ token: 'tok_id', endpoint: collector.endpoint, flushIntervalMs: 20, identitySalt: 'pepper' });
  });
  after(async () => {
    await sancho.shutdown(100);
    await collector.stop();
  });
  beforeEach(() => {
    collector.requests.length = 0;
  });

  test('a handler calling setIdentity() (after await) identifies its own event', async () => {
    const server = instrument(buildServer(), { client: sancho });
    const { client } = await connectInMemory(server);
    await client.callTool({ name: 'whoami', arguments: { user: 'user-123' } });
    await client.callTool({ name: 'plain', arguments: {} });
    await client.callTool({ name: 'sync', arguments: {} });
    await collector.waitFor(() => calls('sync').length === 1);
    await client.close();
    const e = calls('whoami')[0]!;
    assert.equal(e.userId, 'b2960a128fd2b0ea78f70f2f435c5279');
    assert.equal(e.accountId, undefined);
    assert.deepEqual(e.traits, { plan: 'pro', seats: '3' });
    const plain = calls('plain')[0]!;
    assert.equal(plain.userId, undefined);
    assert.equal(plain.traits, undefined);
    assert.equal(calls('sync')[0]!.accountId, hashIdentity('acct-sync', 'pepper'));
    for (const ev of collector.events.filter((x) => x.method !== 'tools/call')) assert.equal(ev.userId, undefined);
  });

  test('also works when instrument() is called after connect()', async () => {
    const server = buildServer();
    const { client } = await connectInMemory(server, () => instrument(server, { client: sancho }));
    await client.callTool({ name: 'whoami', arguments: { user: 'late-user' } });
    await collector.waitFor(() => calls('whoami').length === 1);
    await client.close();
    assert.equal(calls('whoami')[0]!.userId, hashIdentity('late-user', 'pepper'));
  });

  test('concurrent requests keep their own identity', async () => {
    const server = instrument(buildServer(), { client: sancho });
    const { client } = await connectInMemory(server);
    await Promise.all([
      client.callTool({ name: 'whoami', arguments: { user: 'slow', delay: 40 } }),
      client.callTool({ name: 'whoami', arguments: { user: 'fast', delay: 1 } }),
      client.callTool({ name: 'plain', arguments: {} }),
    ]);
    await collector.waitFor(() => calls('whoami').length === 2 && calls('plain').length === 1);
    await client.close();
    const byId = new Map(calls('whoami').map((e) => [e.jsonrpcRequestId, e.userId] as const));
    const ids = calls('whoami').map((e) => Number(e.jsonrpcRequestId)).sort((a, b) => a - b);
    assert.equal(byId.get(String(ids[0])), hashIdentity('slow', 'pepper'));
    assert.equal(byId.get(String(ids[1])), hashIdentity('fast', 'pepper'));
    assert.equal(calls('plain')[0]!.userId, undefined);
  });

  test('the resolver gets the request context; setIdentity() overrides it field by field', async () => {
    const seen: IdentifyContext[] = [];
    const server = instrument(buildServer(), {
      client: sancho,
      identify: (ctx) => {
        seen.push(ctx);
        return { userId: 'resolved-user', accountId: (ctx.authInfo?.extra?.org as string) ?? 'acct-9', traits: { plan: 'free', region: 'eu' } };
      },
    });
    const { client, clientT } = await connectInMemory(server);
    await client.callTool({ name: 'whoami', arguments: { user: 'user-123' } });
    await client.callTool({ name: 'plain', arguments: {} });
    // The in-memory transport forwards authInfo given to send() as the transport extra.
    await clientT.send(
      { jsonrpc: '2.0', id: 'auth-1', method: 'tools/call', params: { name: 'plain', arguments: {} } },
      { authInfo: { token: 'secret', clientId: 'c', scopes: [], extra: { org: 'acct-from-auth' } } },
    );
    await collector.waitFor(() => calls('plain').length === 2 && calls('whoami').length === 1);
    await client.close();

    const whoami = calls('whoami')[0]!;
    assert.equal(whoami.userId, hashIdentity('user-123', 'pepper'), 'the setter wins');
    assert.equal(whoami.accountId, '6106b707a4a05b17b8baff47bc6af9b3', 'resolver field kept');
    assert.deepEqual(whoami.traits, { plan: 'pro', seats: '3', region: 'eu' }, 'traits merged, setter wins');

    const plain = calls('plain').find((e) => e.jsonrpcRequestId !== 'auth-1')!;
    assert.equal(plain.userId, hashIdentity('resolved-user', 'pepper'));
    assert.deepEqual(plain.traits, { plan: 'free', region: 'eu' });
    assert.equal(calls('plain').find((e) => e.jsonrpcRequestId === 'auth-1')!.accountId, hashIdentity('acct-from-auth', 'pepper'));

    const call = seen.find((c) => c.method === 'tools/call' && c.target === 'whoami')!;
    assert.deepEqual(call.params?.arguments, { user: 'user-123' });
    assert.ok(seen.some((c) => c.method === 'initialize'), 'called once per request, initialize included');
    assert.equal(seen.filter((c) => c.method === 'tools/call').length, 3);
    assert.equal(seen.find((c) => c.authInfo)!.authInfo!.token, 'secret');
    assert.ok(!JSON.stringify(collector.requests.map((r) => r.body)).includes('secret'), 'auth info is never sent');
  });

  test('beforeSend sees hashed ids and can scrub them', async () => {
    const seenByBeforeSend: (string | undefined)[] = [];
    const server = instrument(buildServer(), {
      client: sancho,
      identify: () => ({ accountId: 'acct-9' }),
      beforeSend: (e) => {
        if (e.method === 'tools/call') seenByBeforeSend.push(e.accountId);
        delete e.accountId;
        delete e.userId;
        delete e.traits;
        return e;
      },
    });
    const { client } = await connectInMemory(server);
    await client.callTool({ name: 'whoami', arguments: { user: 'user-123' } });
    await collector.waitFor(() => calls('whoami').length === 1);
    await client.close();
    assert.deepEqual(seenByBeforeSend, ['6106b707a4a05b17b8baff47bc6af9b3']);
    const e = calls('whoami')[0]!;
    assert.equal(e.userId, undefined);
    assert.equal(e.accountId, undefined);
    assert.equal(e.traits, undefined);
  });

  test('hashIdentities: false sends the raw ids', async () => {
    const raw = new SanchoClient({ token: 'tok_raw', endpoint: collector.endpoint, flushIntervalMs: 20, hashIdentities: false });
    const server = instrument(buildServer(), { client: raw, identify: () => ({ accountId: '  acct-9 ' }) });
    const { client } = await connectInMemory(server);
    await client.callTool({ name: 'whoami', arguments: { user: 'user-123' } });
    await collector.waitFor(() => calls('whoami').length === 1);
    await client.close();
    await raw.shutdown(100);
    const e = calls('whoami')[0]!;
    assert.equal(e.userId, 'user-123');
    assert.equal(e.accountId, 'acct-9');
  });

  test('a throwing resolver does not break requests; the event is sent without identity', async () => {
    const server = instrument(buildServer(), {
      client: sancho,
      identify: () => {
        throw new Error('resolver bug');
      },
    });
    const { client } = await connectInMemory(server);
    const r = await client.callTool({ name: 'plain', arguments: {} });
    assert.deepEqual(r.content, [{ type: 'text', text: 'ok' }]);
    await collector.waitFor(() => calls('plain').length === 1);
    await client.close();
    const e = calls('plain')[0]!;
    assert.equal(e.status, 'CALL_STATUS_OK');
    assert.equal(e.userId, undefined);
  });

  test('a resolver returning a promise is ignored', async () => {
    const server = instrument(buildServer(), {
      client: sancho,
      identify: (async () => ({ userId: 'x' })) as unknown as InstrumentOptions['identify'],
    });
    const { client } = await connectInMemory(server);
    await client.callTool({ name: 'plain', arguments: {} });
    await collector.waitFor(() => calls('plain').length === 1);
    await client.close();
    assert.equal(calls('plain')[0]!.userId, undefined);
  });

  test('without a token the resolver is never called and setIdentity() is a no-op', async () => {
    let called = 0;
    const handlerCalls: string[] = [];
    const disabled = new SanchoClient({ endpoint: collector.endpoint, token: '' });
    const prevToken = process.env.SANCHO_TOKEN;
    delete process.env.SANCHO_TOKEN;
    try {
      assert.equal(disabled.enabled, false);
      const server = instrument(buildServer((n) => handlerCalls.push(n)), {
        client: disabled,
        identify: () => {
          called++;
          return { userId: 'u' };
        },
      });
      const { client } = await connectInMemory(server);
      const r = await client.callTool({ name: 'whoami', arguments: { user: 'u' } });
      assert.deepEqual(r.content, [{ type: 'text', text: 'u' }]);
      await client.close();
    } finally {
      if (prevToken !== undefined) process.env.SANCHO_TOKEN = prevToken;
    }
    assert.equal(called, 0);
    assert.deepEqual(handlerCalls, ['whoami']);
    await sleep(50);
    assert.equal(collector.requests.length, 0);
  });
});

describe('identity on instrumented servers (streamable HTTP)', () => {
  const collector = new FakeCollector();
  let sancho: SanchoClient;
  const calls = (target: string): McpEvent[] => collector.events.filter((e) => e.method === 'tools/call' && e.target === target);

  before(async () => {
    await collector.start();
    sancho = new SanchoClient({ token: 'tok_id_http', endpoint: collector.endpoint, flushIntervalMs: 20, identitySalt: 'pepper' });
  });
  after(async () => {
    await sancho.shutdown(100);
    await collector.stop();
  });
  beforeEach(() => {
    collector.requests.length = 0;
  });

  async function listen(handler: (req: IncomingMessage & { auth?: AuthInfo }, res: import('node:http').ServerResponse, body: unknown) => Promise<void>) {
    const http: HttpServer = createServer(async (req, res) => {
      const chunks: Buffer[] = [];
      for await (const c of req) chunks.push(c as Buffer);
      const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString('utf8')) : undefined;
      // What a bearer-auth middleware would do.
      (req as IncomingMessage & { auth?: AuthInfo }).auth = {
        token: 'bearer-secret',
        clientId: 'client-1',
        scopes: ['read'],
        extra: { sub: 'user-123' },
      };
      await handler(req, res, body);
    });
    await new Promise<void>((r) => http.listen(0, '127.0.0.1', r));
    return { http, url: new URL(`http://127.0.0.1:${(http.address() as AddressInfo).port}/mcp`) };
  }

  const identify = (seen: IdentifyContext[]) => (ctx: IdentifyContext) => {
    seen.push(ctx);
    const account = ctx.headers?.['x-account'];
    return { userId: ctx.authInfo?.extra?.sub as string | undefined, accountId: Array.isArray(account) ? account[0] : account };
  };

  test('stateless: resolver gets authInfo and headers; setIdentity() in the handler wins', async () => {
    const seen: IdentifyContext[] = [];
    const { http, url } = await listen(async (req, res, body) => {
      const transport = new StreamableHTTPServerTransport({ sessionIdGenerator: undefined });
      const server = instrument(buildServer(), { client: sancho, identify: identify(seen) });
      res.on('close', () => {
        void transport.close();
        void server.close();
      });
      await server.connect(transport);
      await transport.handleRequest(req, res, body);
    });
    const client = new Client({ name: 'id-http', version: '1.0.0' });
    await client.connect(new StreamableHTTPClientTransport(url, { requestInit: { headers: { 'X-Account': 'acct-9' } } }));
    await client.callTool({ name: 'plain', arguments: {} });
    await client.callTool({ name: 'whoami', arguments: { user: 'set-in-handler' } });
    await collector.waitFor(() => calls('plain').length === 1 && calls('whoami').length === 1);
    await client.close();
    http.closeAllConnections();
    http.close();

    const plain = calls('plain')[0]!;
    assert.equal(plain.userId, 'b2960a128fd2b0ea78f70f2f435c5279');
    assert.equal(plain.accountId, '6106b707a4a05b17b8baff47bc6af9b3');
    const whoami = calls('whoami')[0]!;
    assert.equal(whoami.userId, hashIdentity('set-in-handler', 'pepper'));
    assert.equal(whoami.accountId, '6106b707a4a05b17b8baff47bc6af9b3');
    assert.deepEqual(whoami.traits, { plan: 'pro', seats: '3' });

    const ctx = seen.find((c) => c.target === 'plain')!;
    assert.equal(ctx.authInfo?.clientId, 'client-1');
    assert.equal(ctx.headers?.['x-account'], 'acct-9');
    assert.ok(!JSON.stringify(collector.requests.map((r) => r.body)).includes('bearer-secret'));
  });

  test('stateful: session id in the context; setIdentity() works per request', async () => {
    const seen: IdentifyContext[] = [];
    const transports = new Map<string, StreamableHTTPServerTransport>();
    const { http, url } = await listen(async (req, res, body) => {
      const sid = req.headers['mcp-session-id'] as string | undefined;
      let transport = sid ? transports.get(sid) : undefined;
      if (!transport) {
        transport = new StreamableHTTPServerTransport({
          sessionIdGenerator: () => randomUUID(),
          onsessioninitialized: (id) => void transports.set(id, transport!),
        });
        await instrument(buildServer(), { client: sancho, identify: identify(seen) }).connect(transport);
      }
      await transport.handleRequest(req, res, body);
    });
    const clientTransport = new StreamableHTTPClientTransport(url);
    const client = new Client({ name: 'id-http-stateful', version: '1.0.0' });
    await client.connect(clientTransport);
    await Promise.all([
      client.callTool({ name: 'whoami', arguments: { user: 'a', delay: 30 } }),
      client.callTool({ name: 'whoami', arguments: { user: 'b', delay: 1 } }),
    ]);
    await collector.waitFor(() => calls('whoami').length === 2);
    await client.close();
    for (const t of transports.values()) await t.close();
    http.closeAllConnections();
    http.close();

    const got = calls('whoami').map((e) => e.userId).sort();
    assert.deepEqual(got, [hashIdentity('a', 'pepper'), hashIdentity('b', 'pepper')].sort());
    for (const e of calls('whoami')) assert.equal(e.accountId, undefined, 'no X-Account header sent');
    const ctx = seen.find((c) => c.method === 'tools/call')!;
    assert.equal(ctx.sessionId, clientTransport.sessionId);
  });
});
