import { createHash } from 'node:crypto';
import type { CatalogPrompt, CatalogResource, CatalogSnapshot, CatalogTool } from './types.js';
import { nowUnixNano } from './util.js';

const MAX_PAGES = 20;

type Handler = (request: { method: string; params?: Record<string, unknown> }, extra: unknown) => unknown;

/**
 * Builds a catalog snapshot by calling the server's own list handlers, so the result is exactly
 * what clients see (including JSON Schemas generated from zod). Missing handlers yield empty lists.
 */
export async function buildCatalog(
  lowLevelServer: unknown,
  /** Tools the SDK adds to the server (the built-in rating tool, ADR 0017). */
  extraTools: Record<string, unknown>[] = [],
  /** Called with the name of each tool the server itself offers. */
  onServerTool?: (name: string) => void,
): Promise<CatalogSnapshot | undefined> {
  const handlers = (lowLevelServer as { _requestHandlers?: Map<string, Handler> })._requestHandlers;
  if (!(handlers instanceof Map)) return undefined;

  const own = await list(handlers, 'tools/list', 'tools');
  for (const t of own) if (typeof t.name === 'string') onServerTool?.(t.name);
  const extra = extraTools.filter((x) => !own.some((t) => t.name === x.name));
  const tools = [...own, ...extra].map(
    (t): CatalogTool => ({
      name: str(t.name),
      title: optStr(t.title ?? (t.annotations as { title?: unknown } | undefined)?.title),
      description: optStr(t.description),
      inputSchemaJson: t.inputSchema === undefined ? undefined : stableStringify(t.inputSchema),
      outputSchemaJson: t.outputSchema === undefined ? undefined : stableStringify(t.outputSchema),
    }),
  );
  const prompts = (await list(handlers, 'prompts/list', 'prompts')).map(
    (p): CatalogPrompt => ({ name: str(p.name), title: optStr(p.title), description: optStr(p.description) }),
  );
  const resources = [
    ...(await list(handlers, 'resources/list', 'resources')).map(
      (r): CatalogResource => ({
        uri: str(r.uri),
        name: optStr(r.name),
        description: optStr(r.description),
        mimeType: optStr(r.mimeType),
      }),
    ),
    ...(await list(handlers, 'resources/templates/list', 'resourceTemplates')).map(
      (r): CatalogResource => ({
        uri: str(r.uriTemplate),
        name: optStr(r.name),
        description: optStr(r.description),
        mimeType: optStr(r.mimeType),
        isTemplate: true,
      }),
    ),
  ];

  tools.sort((a, b) => cmp(a.name, b.name));
  prompts.sort((a, b) => cmp(a.name, b.name));
  resources.sort((a, b) => cmp(a.uri, b.uri) || cmp(String(a.isTemplate ?? false), String(b.isTemplate ?? false)));
  const hash = createHash('sha256').update(stableStringify({ tools, prompts, resources })).digest('hex');
  return { timeUnixNano: nowUnixNano(), hash, tools, prompts, resources };
}

async function list(handlers: Map<string, Handler>, method: string, key: string): Promise<Record<string, unknown>[]> {
  const handler = handlers.get(method);
  if (!handler) return [];
  const out: Record<string, unknown>[] = [];
  let cursor: string | undefined;
  for (let page = 0; page < MAX_PAGES; page++) {
    const result = (await handler({ method, params: cursor ? { cursor } : {} }, fakeExtra())) as Record<string, unknown>;
    const items = result?.[key];
    if (Array.isArray(items)) out.push(...(items as Record<string, unknown>[]));
    cursor = typeof result?.nextCursor === 'string' && result.nextCursor ? result.nextCursor : undefined;
    if (!cursor) break;
  }
  return out;
}

function fakeExtra(): unknown {
  return {
    signal: new AbortController().signal,
    requestId: 'sancho-catalog',
    sendNotification: async () => {},
    sendRequest: async () => {
      throw new Error('not available while building the Sancho catalog');
    },
  };
}

/** JSON with object keys sorted, so equal values hash equally. */
export function stableStringify(v: unknown): string {
  return JSON.stringify(sortKeys(v)) ?? 'null';
}

function sortKeys(v: unknown): unknown {
  if (Array.isArray(v)) return v.map(sortKeys);
  if (v && typeof v === 'object') {
    const out: Record<string, unknown> = {};
    for (const k of Object.keys(v).sort()) {
      const val = (v as Record<string, unknown>)[k];
      if (val !== undefined) out[k] = sortKeys(val);
    }
    return out;
  }
  return v;
}

function str(v: unknown): string {
  return typeof v === 'string' ? v : '';
}

function optStr(v: unknown): string | undefined {
  return typeof v === 'string' && v ? v : undefined;
}

function cmp(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}
