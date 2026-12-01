// An instrumented MCP server on stdio, configured through SANCHO_* env vars.
import { McpServer } from '@modelcontextprotocol/sdk/server/mcp.js';
import { StdioServerTransport } from '@modelcontextprotocol/sdk/server/stdio.js';
import { z } from 'zod';
import { instrument } from '../../src/index.js';

const server = instrument(new McpServer({ name: 'stdio-fixture', version: '0.0.1' }));
server.registerTool('add', { description: 'Adds', inputSchema: { a: z.number(), b: z.number() } }, async ({ a, b }) => ({
  content: [{ type: 'text', text: String(a + b) }],
}));
await server.connect(new StdioServerTransport());
