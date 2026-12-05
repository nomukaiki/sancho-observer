import { createServer, type IncomingMessage, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import type { ExportFeedbackRequest, ExportRequest } from '../src/types.js';

export interface Received {
  headers: IncomingMessage['headers'];
  url: string;
  body: ExportRequest & Partial<ExportFeedbackRequest>;
}

export type Responder = (req: Received, n: number) => { status: number; body?: unknown; headers?: Record<string, string> };

/** A fake collector that records Export requests and answers with `respond` (default: 200). */
export class FakeCollector {
  readonly requests: Received[] = [];
  /** GetCompanionConfig requests; not in `requests`. */
  readonly configRequests: Received[] = [];
  /** Answer to GetCompanionConfig (default: defaults, revision 0). */
  respondConfig: Responder = () => ({ status: 200, body: { revision: '0', config: {}, pollAfterMs: 300000 } });
  respond: Responder = (req) =>
    req.url.endsWith('/ExportFeedback')
      ? { status: 200, body: { acceptedFeedback: req.body.feedback?.length ?? 0 } }
      : { status: 200, body: { acceptedEvents: req.body.events.length } };
  private server: Server;
  private waiters: (() => void)[] = [];
  endpoint = '';

  constructor() {
    this.server = createServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on('data', (c: Buffer) => chunks.push(c));
      req.on('end', () => {
        const r: Received = { headers: req.headers, url: req.url ?? '', body: JSON.parse(Buffer.concat(chunks).toString('utf8')) };
        const isConfig = r.url.endsWith('/GetCompanionConfig');
        (isConfig ? this.configRequests : this.requests).push(r);
        const out = isConfig ? this.respondConfig(r, this.configRequests.length) : this.respond(r, this.requests.length);
        res.writeHead(out.status, { 'content-type': 'application/json', ...(out.headers ?? {}) });
        res.end(JSON.stringify(out.body ?? {}));
        for (const w of this.waiters.splice(0)) w();
      });
    });
  }

  async start(): Promise<this> {
    await new Promise<void>((resolve) => this.server.listen(0, '127.0.0.1', resolve));
    this.endpoint = `http://127.0.0.1:${(this.server.address() as AddressInfo).port}`;
    return this;
  }

  async stop(): Promise<void> {
    this.server.closeAllConnections();
    await new Promise<void>((resolve) => this.server.close(() => resolve()));
  }

  get events() {
    return this.requests.flatMap((r) => r.body.events ?? []);
  }

  get feedback() {
    return this.requests.flatMap((r) => r.body.feedback ?? []);
  }

  get catalogs() {
    return this.requests.flatMap((r) => r.body.catalogs ?? []);
  }

  /** Resolves once `predicate` holds, or rejects after `timeoutMs`. */
  async waitFor(predicate: () => boolean, timeoutMs = 5000): Promise<void> {
    const deadline = Date.now() + timeoutMs;
    while (!predicate()) {
      if (Date.now() > deadline) throw new Error('timed out waiting for the collector');
      await new Promise<void>((resolve) => {
        this.waiters.push(resolve);
        setTimeout(resolve, 25);
      });
    }
  }
}

export function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}
