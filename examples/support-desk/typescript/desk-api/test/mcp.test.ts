// What an agent sees of the desk: the tools of POST /api/mcp, and when one
// asks. A tool more is context every agent pays for on every turn, so the
// list is written out here, and a new operation has to be put on it or
// hidden (@mcp({ hidden: true, reason })).
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { startDesk, type Desk } from './desk.ts';

const READS = ['customer_load', 'get_ticket', 'list_agents', 'list_comments', 'list_customers', 'list_tickets'];
const RUNS = ['add_comment'];
const ASKS = ['create_customer', 'delete_ticket', 'open_ticket', 'solve_ticket', 'ticket_status_transition', 'update_customer', 'update_ticket'];

interface Tool {
  name: string;
  annotations: { readOnlyHint: boolean; destructiveHint: boolean };
  _meta: { invocationPolicy: 'auto' | 'ask' };
}

interface Answer {
  isError?: boolean;
  structuredContent?: { code?: string; details?: { confirmationToken?: string; summary?: string } };
}

let desk: Desk;
let admin: string;
let agent: string;

beforeAll(async () => {
  desk = await startDesk();
  // An agent signs in with OAuth, or with a key a person made for it, and
  // may do what that person may.
  const ada = await desk.join('Ada');
  admin = (await ada.account.createApiKey({ name: 'an agent of Ada’s' })).token;
  const ben = await desk.join('Ben');
  agent = (await ben.account.createApiKey({ name: 'an agent of Ben’s' })).token;
}, 60_000);

afterAll(() => desk?.stop());

async function mcp<T>(key: string, method: string, params: object = {}): Promise<T> {
  const response = await fetch(`${desk.url}/api/mcp`, {
    method: 'POST',
    headers: { authorization: `Bearer ${key}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
    body: JSON.stringify({ jsonrpc: '2.0', id: 1, method, params })
  });
  const text = await response.text();
  const body = JSON.parse(/^data: (.*)$/m.exec(text)?.[1] ?? text) as { result?: T; error?: unknown };
  if (!body.result) throw new Error(`${method} answered ${response.status}: ${text}`);
  return body.result;
}

const callTool = (key: string, name: string, args: object) => mcp<Answer>(key, 'tools/call', { name, arguments: args });

test('has fourteen tools: a read runs, a comment is only added, every other write asks', async () => {
  const { tools } = await mcp<{ tools: Tool[] }>(admin, 'tools/list');
  const named = (wanted: (tool: Tool) => boolean) => tools.filter(wanted).map(tool => tool.name).sort();
  expect(named(tool => tool.annotations.readOnlyHint)).toEqual(READS);
  expect(named(tool => !tool.annotations.readOnlyHint && tool._meta.invocationPolicy === 'auto')).toEqual(RUNS);
  expect(named(tool => tool._meta.invocationPolicy === 'ask')).toEqual(ASKS);
  expect(tools).toHaveLength(14);
  expect(named(tool => tool.annotations.destructiveHint).filter(name => !ASKS.includes(name))).toEqual([]);
});

test('shows a caller only the tools they may use', async () => {
  const { tools } = await mcp<{ tools: Tool[] }>(agent, 'tools/list');
  const names = tools.map(tool => tool.name);
  expect(names).toContain('solve_ticket');
  expect(names).not.toContain('delete_ticket');
  expect(names).not.toContain('customer_load');
});

test('a write waits for the person, then runs as confirmed', async () => {
  const args = { name: 'Asked For', email: 'asked@example.test' };
  const asked = await callTool(agent, 'create_customer', args);
  expect(asked.isError).toBe(true);
  expect(asked.structuredContent?.code).toBe('confirmation_required');
  const find = () => callTool(agent, 'list_customers', { q: 'Asked For' });
  expect(JSON.stringify(await find())).not.toContain('asked@example.test');

  const confirmationToken = asked.structuredContent?.details?.confirmationToken;
  expect((await callTool(agent, 'create_customer', { ...args, confirmationToken })).isError).toBeFalsy();
  expect(JSON.stringify(await find())).toContain('asked@example.test');
});
