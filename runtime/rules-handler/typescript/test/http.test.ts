// The routes over the Fetch API (D58's paths, D117): each request through
// dev.http as rules-dev's tests/http.rs hands it to Dev::http, answered
// with the envelope or a problem, a list's bracket filters typed by their
// fields, an operation named by its name alone, the event queue as a page
// and as a stream of server-sent events, the tools MCP lists and calls,
// a prefix, a body over the limit and a request with no caller.
import { expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { Dev, loadHandlerSync, MemoryStore, SqliteStore, devCallers, RefusalError, type Caller, type DevOptions, type McpToolSet } from '../dist/index.js';
import { openSqlite } from '../dist/sqlite.js';
import { checkout, handler, sqlite } from './support.ts';

const BASE = 'http://dev.test/namespaces/default';
const JSON_TYPE = 'application/json';
const MERGE_PATCH = 'application/merge-patch+json';

const task = {
  name: 'Task',
  fields: [
    { name: 'title', typeRef: { name: 'string' }, required: true },
    { name: 'estimate', typeRef: { name: 'number' } },
    { name: 'urgent', typeRef: { name: 'boolean' } },
  ],
  behaviors: [
    {
      name: 'Workflow',
      field: 'status',
      config: { states: ['todo', 'doing', 'done'], transitions: [{ from: 'todo', to: 'doing' }, { from: 'doing', to: 'done' }] },
    },
  ],
};

function dev(options: DevOptions = {}): Dev {
  return new Dev(handler, sqlite(), { clock: () => 1_767_225_600_000, ...options });
}

function as(caller: Caller | undefined): Record<string, string> {
  if (caller === undefined) return {};
  return { 'x-superschematic-subject': caller.subject, 'x-superschematic-permissions': (caller.permissions ?? []).join(',') };
}

async function call(host: Dev, caller: Caller | undefined, method: string, path: string, body?: [string, unknown], headers: Record<string, string> = {}) {
  const init: RequestInit = { method, headers: { ...as(caller), ...headers, ...(body === undefined ? {} : { 'content-type': body[0] }) } };
  if (body !== undefined) init.body = JSON.stringify(body[1]);
  const response = await host.http(new Request(`${BASE}${path}`, init));
  const text = await response.text();
  return { status: response.status, headers: response.headers, json: text === '' ? null : (JSON.parse(text) as any) };
}

const alice: Caller = { subject: 'alice', permissions: ['Task'] };

async function published(host: Dev): Promise<void> {
  expect((await call(host, alice, 'POST', '/schemas', [JSON_TYPE, task])).status).toBe(200);
  expect((await call(host, alice, 'POST', '/schemas/Task/publish')).status).toBe(200);
}

const ids = (response: { json: any }, member: string): string[] =>
  ((response.json.data.items ?? response.json.data.events) as Record<string, string>[]).map(item => item[member]!);

test("a row is written, read, listed and deleted over the engine's paths", async () => {
  const host = dev();
  await published(host);
  const created = await call(host, alice, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id: 't1', data: { title: 'Desk', estimate: 3 } }], { 'x-request-id': 'req-1' });
  expect(created.status).toBe(201);
  expect(created.headers.get('etag')).toBe('"1"');
  expect(created.headers.get('location')).toBe('/namespaces/default/schemas/Task/instances/t1');
  expect(created.json.data.status).toBe('todo');
  expect(created.json.meta.requestId).toBe('req-1');
  expect(created.headers.get('x-request-id')).toBe('req-1');
  for (const [id, estimate, urgent] of [
    ['t2', 5, true],
    ['t3', 8, false],
  ] as const) {
    await call(host, alice, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id, data: { title: id, estimate, urgent } }]);
  }
  expect((await call(host, alice, 'GET', '/schemas/Task/instances/t1')).json.data.title).toBe('Desk');

  // A list's bracket filters are typed by their fields.
  const listed = await call(host, alice, 'GET', '/schemas/Task/instances?filter[estimate][gte]=4&filter[status]=todo&sort=-estimate');
  expect(ids(listed, 'id')).toEqual(['t3', 't2']);
  const urgent = await call(host, alice, 'GET', '/schemas/Task/instances?filter[urgent]=true&filter[title][in]=t1,%20t2');
  expect(ids(urgent, 'id')).toEqual(['t2']);
  const refused = await call(host, alice, 'GET', '/schemas/Task/instances?filter[estimate]=many');
  expect(refused.status).toBe(400);
  expect(refused.json.code).toBe('invalid_argument');

  // An update is a merge patch, and needs its media type.
  const wrong = await call(host, alice, 'PATCH', '/schemas/Task/instances/t1', [JSON_TYPE, { title: 'Lamp' }]);
  expect(wrong.status).toBe(415);
  expect(wrong.headers.get('accept-patch')).toBe(MERGE_PATCH);
  const updated = await call(host, alice, 'PATCH', '/schemas/Task/instances/t1', [MERGE_PATCH, { title: 'Lamp' }]);
  expect(updated.headers.get('etag')).toBe('"2"');

  // An operation is named by its name, or as <use>.<operation>.
  expect((await call(host, alice, 'POST', '/schemas/Task/instances/t1/operations/transition', [JSON_TYPE, { to: 'doing' }])).status).toBe(200);
  expect((await call(host, alice, 'POST', '/schemas/Task/instances/t1/operations/status.transition', [JSON_TYPE, { to: 'done' }])).status).toBe(200);
  expect((await call(host, alice, 'POST', '/schemas/Task/instances/t1/operations/fly')).status).toBe(404);

  expect((await call(host, alice, 'DELETE', '/schemas/Task/instances/t1')).status).toBe(200);
  const gone = await call(host, alice, 'GET', '/schemas/Task/instances/t1');
  expect(gone.status).toBe(404);
  expect(gone.json.title).toBe('Not Found');
  expect(gone.headers.get('content-type')).toBe('application/problem+json');

  // The types, a live version's record and its describe.
  expect((await call(host, alice, 'GET', '/schemas')).json.data).toEqual([{ namespace: 'default', name: 'Task', liveVersion: 1 }]);
  const schema = await call(host, alice, 'GET', '/schemas/Task');
  expect(schema.json.data.version).toBe(1);
  expect(schema.json.data.document.name).toBe('Task');
  expect((await call(host, alice, 'GET', '/schemas/Task/describe')).json.data.mode).toBe('development');
});

test("a table's rows are grouped and totalled, by the route and by the request", async () => {
  const host = dev();
  await published(host);
  for (const [id, estimate, urgent] of [
    ['t1', 3, false],
    ['t2', 5, true],
    ['t3', 8, true],
    ['t4', 0.5, undefined],
  ] as const) {
    await call(host, alice, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id, data: { title: id, estimate, ...(urgent === undefined ? {} : { urgent }) } }]);
  }
  await call(host, alice, 'POST', '/schemas/Task/instances/t3/operations/transition', [JSON_TYPE, { to: 'doing' }]);

  // The totals row: a grouping by no field.
  const totals = await call(host, alice, 'GET', '/schemas/Task/aggregate?measures=n:count,total:sum:estimate,most:max:estimate,mean:avg:estimate');
  expect(totals.status).toBe(200);
  expect(totals.json.data).toEqual({ groups: [{ key: {}, measures: { n: 4, total: 16.5, most: 8, mean: 4.125 } }], next: null });

  // A pivot, over the rows a list's filter keeps, paged by its cursor.
  const pivot = '/schemas/Task/aggregate?groupBy=status,urgent&measures=total:sum:estimate&filter[estimate][gte]=1&limit=2';
  const first = await call(host, alice, 'GET', pivot);
  expect(first.json.data.groups).toEqual([
    { key: { status: 'doing', urgent: true }, measures: { total: 8 } },
    { key: { status: 'todo', urgent: false }, measures: { total: 3 } },
  ]);
  const second = await call(host, alice, 'GET', `${pivot}&cursor=${encodeURIComponent(first.json.data.next)}`);
  expect(second.json.data).toEqual({ groups: [{ key: { status: 'todo', urgent: true }, measures: { total: 5 } }], next: null });

  // The same as a request, a behavior's instant keyed by its day.
  const answer = await host.request(alice, { kind: 'aggregate', type: 'Task', groupBy: [{ field: 'statusEnteredAt', bucket: 'day' }], timeZone: 'Asia/Tokyo' });
  expect(answer).toEqual({ groups: [{ key: { statusEnteredAt: '2026-01-01' }, measures: { count: 4 } }], next: null });

  const refused = await call(host, alice, 'GET', '/schemas/Task/aggregate?groupBy=title:month');
  expect(refused.status).toBe(400);
  expect(refused.json.detail).toBe('aggregate of Task: title is no date-time and no date, and a bucket takes one');
  expect((await call(host, alice, 'GET', '/schemas/Task/aggregate?measures=total:add:estimate')).status).toBe(400);

  // The tool MCP lists makes the same request.
  const tools = host.mcpTools(alice);
  expect((await tools.list()).map(tool => tool.name)).toContain('task_aggregate');
});

test('a row is looked up by a unique key, by the route, by the request and by the tool', async () => {
  const host = dev();
  const model = {
    name: 'Model',
    fields: [
      { name: 'id', typeRef: { name: 'string' }, key: true },
      { name: 'slug', typeRef: { name: 'string' }, required: true, unique: true },
      { name: 'source', typeRef: { name: 'string' } },
      { name: 'externalId', typeRef: { name: 'number' } },
      { name: 'title', typeRef: { name: 'string' } },
    ],
    indexes: [{ keys: ['source', 'externalId'], unique: true }],
  };
  const bob: Caller = { subject: 'bob', permissions: ['Model'] };
  expect((await call(host, bob, 'POST', '/schemas', [JSON_TYPE, model])).status).toBe(200);
  expect((await call(host, bob, 'POST', '/schemas/Model/publish')).status).toBe(200);
  for (const [id, slug, externalId] of [
    ['m1', 'openai/gpt-5', 42],
    ['m2', 'acme/small', 43],
  ] as const) {
    await call(host, bob, 'POST', '/schemas/Model/instances', [JSON_TYPE, { id, data: { slug, source: 'crm', externalId, title: id } }]);
  }
  const lookup = (key: unknown) => call(host, bob, 'GET', `/schemas/Model/lookup?key=${encodeURIComponent(JSON.stringify(key))}`);

  // The key is JSON in the query, so a value may hold a slash and a number stays one.
  const got = await call(host, bob, 'GET', '/schemas/Model/instances/m1');
  const bySlug = await lookup({ slug: 'openai/gpt-5' });
  expect(bySlug.status).toBe(200);
  expect(bySlug.json.data).toEqual(got.json.data);
  expect(bySlug.headers.get('etag')).toBe('"1"');
  expect((await lookup({ source: 'crm', externalId: 43 })).json.data.id).toBe('m2');
  expect((await lookup({ id: 'm2' })).json.data.id).toBe('m2');

  const none = await lookup({ slug: 'acme/large' });
  expect(none.status).toBe(404);
  expect(none.json.code).toBe('not_found');
  const refused = await lookup({ title: 'm1' });
  expect(refused.status).toBe(400);
  expect(refused.json.code).toBe('invalid_argument');
  expect(refused.json.detail).toBe('lookup of Model: a key names the fields of one unique key of Model (id; slug; source and externalId), not title');
  expect((await lookup({ slug: 7 })).json.detail).toBe('lookup of Model: slug must be a string');
  expect((await call(host, bob, 'GET', '/schemas/Model/lookup')).status).toBe(400);
  expect((await call(host, bob, 'GET', '/schemas/Model/lookup?key=acme')).status).toBe(400);

  // The same as a request, typed as a get's answer.
  const answer = await host.request(bob, { kind: 'lookup', type: 'Model', key: { slug: 'acme/small' } });
  expect(answer.id).toBe('m2');
  await expect(host.request(bob, { kind: 'lookup', type: 'Model', key: { slug: 'none' } })).rejects.toBeInstanceOf(RefusalError);

  // The tool MCP lists makes the same request.
  const tools = host.mcpTools(bob);
  expect((await tools.list()).map(tool => tool.name)).toContain('model_lookup');
});

test('a request with no caller is 401, the policy answers 403, another valid namespace routes, and an invalid namespace is 400', async () => {
  const host = dev({ policy: 'permission' });
  const unauthorized = await call(host, undefined, 'GET', '/schemas');
  expect(unauthorized.status).toBe(401);
  expect(unauthorized.json.code).toBe('unauthorized');
  const reader: Caller = { subject: 'reader', permissions: ['Task.read'] };
  const refused = await call(host, reader, 'POST', '/schemas', [JSON_TYPE, task]);
  expect(refused.status).toBe(403);
  expect(refused.json.detail).toBe('reader may not define Task in namespace default');
  const other = await host.http(new Request('http://dev.test/namespaces/east/schemas', { headers: as(reader) }));
  expect(other.status).toBe(200);
  expect(((await other.json()) as { data: unknown }).data).toEqual([]);
  const invalid = await host.http(new Request('http://dev.test/namespaces/bad%20ns/schemas', { headers: as(reader) }));
  expect(invalid.status).toBe(400);
  // A fallback caller stands in for a request that names none.
  const fallback = new Dev(handler, sqlite(), { authenticate: devCallers({ subject: 'developer' }) });
  expect((await call(fallback, undefined, 'GET', '/schemas')).status).toBe(200);
});

test('the routes mount under a prefix, and a body over the limit is 413', async () => {
  const host = dev({ prefix: '/dev/' });
  const mounted = await host.http(new Request('http://dev.test/dev/namespaces/default/schemas', { headers: as(alice) }));
  expect(mounted.status).toBe(200);
  const outside = await host.http(new Request('http://dev.test/namespaces/default/schemas', { headers: as(alice) }));
  expect(outside.status).toBe(404);
  const big = await host.http(
    new Request('http://dev.test/dev/namespaces/default/schemas', {
      method: 'POST',
      headers: { ...as(alice), 'content-type': JSON_TYPE },
      body: JSON.stringify({ name: 'Big', padding: 'x'.repeat(1024 * 1024) }),
    }),
  );
  expect(big.status).toBe(413);
  expect(((await big.json()) as { code: string }).code).toBe('payload_too_large');
});

function event(host: Dev, type: string, id: string, kind: string): void {
  host.store.begin();
  expect(host.store.apply({ writes: [{ write: 'event', type, id, useId: 'Schedules', kind, at: 1_767_225_600_000, payload: { name: 'nudge' } }] })).toBe(true);
  host.store.commit();
}

const readable: DevOptions = {
  policy: {
    rules: [
      { subject: 'alice', allow: true },
      { action: 'read', schema: 'Task', allow: true },
    ],
  },
};

test('the event queue reads as a page from a cursor, kept by type', async () => {
  const host = dev(readable);
  await published(host);
  event(host, 'Task', 't1', 'run');
  event(host, 'Secret', 's1', 'run');
  event(host, 'Task', 't2', 'skip');
  const page = await call(host, alice, 'GET', '/events');
  expect(page.json.data.events).toHaveLength(3);
  expect(page.json.data.next).toBe(3);
  const after = await call(host, alice, 'GET', '/events?after=1&kind=skip');
  expect(after.json.data.events).toHaveLength(1);
  expect(after.json.data.events[0]).toMatchObject({ instanceId: 't2', schema: 'Task', at: '2026-01-01T00:00:00.000Z', payload: { name: 'nudge' } });
  const head = await call(host, alice, 'GET', '/events?after=head');
  expect(head.json.data).toEqual({ events: [], next: 3, more: false });
  const bob: Caller = { subject: 'bob', permissions: [] };
  expect(ids(await call(host, bob, 'GET', '/events'), 'schema')).toEqual(['Task', 'Task']);
  expect((await call(host, bob, 'GET', '/events?schema=Secret')).status).toBe(403);
  expect((await call(host, bob, 'GET', '/events?after=soon')).status).toBe(400);
});

test('the event stream sends what the queue holds, then ready, then each event as it is written, and heartbeats', async () => {
  const host = dev({ ...readable, poll: 5, heartbeat: 30 });
  await published(host);
  event(host, 'Task', 't1', 'run');
  event(host, 'Secret', 's1', 'run');
  const abort = new AbortController();
  const bob: Caller = { subject: 'bob', permissions: [] };
  const response = await host.http(new Request(`${BASE}/events`, { headers: { ...as(bob), accept: 'text/event-stream' }, signal: abort.signal }));
  expect(response.status).toBe(200);
  expect(response.headers.get('content-type')).toBe('text/event-stream');
  const reader = response.body!.getReader();
  const decoder = new TextDecoder();
  let text = '';
  const until = async (seen: (text: string) => boolean) => {
    while (!seen(text)) {
      const { done, value } = await reader.read();
      if (done) throw new Error(`the stream ended after ${JSON.stringify(text)}`);
      text += decoder.decode(value);
    }
  };
  await until(text => text.includes('event: ready'));
  // Bob may not read Secret, so only the Task's event comes, then ready at
  // the cursor past both.
  expect(text).toStartWith('id: 1\ndata: {"cursor":1,"kind":"run","namespace":"default","schema":"Task","instanceId":"t1"');
  expect(text).toEndWith('id: 2\nevent: ready\ndata: {"cursor":2}\n\n');
  text = '';
  event(host, 'Task', 't3', 'skip');
  await until(text => text.includes('\n\n'));
  expect(text).toStartWith('id: 3\ndata: {"cursor":3,"kind":"skip"');
  text = '';
  await until(text => text.includes(': heartbeat\n\n'));
  abort.abort();
  await reader.cancel();
  // A reconnecting client resumes after its Last-Event-ID.
  const again = await host.http(new Request(`${BASE}/events`, { headers: { ...as(bob), accept: 'text/event-stream', 'last-event-id': '2' } }));
  const resumed = again.body!.getReader();
  const first = decoder.decode((await resumed.read()).value);
  expect(first).toStartWith('id: 3\n');
  await resumed.cancel();
});

test('the tools are made from the live types, called by their handles, and served to an MCP transport', async () => {
  const served: { tools?: McpToolSet; caller?: Caller; requestId?: string } = {};
  const host = dev({
    policy: 'permission',
    mcp: {
      async serve(_request, tools, context) {
        Object.assign(served, { tools, ...context });
        return new Response('{}', { headers: { 'content-type': JSON_TYPE } });
      },
      unknownTool: message => new RangeError(message),
    },
  });
  const me: Caller = { subject: 'alice', permissions: ['Task', 'Note', 'schemas'] };
  await published(host);
  const note = {
    name: 'Note',
    fields: [{ name: 'title', typeRef: { name: 'string' }, required: true }],
    behaviors: [{ name: 'Comments' }],
  };
  expect((await call(host, me, 'POST', '/schemas', [JSON_TYPE, note])).status).toBe(200);
  expect((await call(host, me, 'POST', '/schemas/Note/publish')).status).toBe(200);
  const tools = host.tools(me);
  const annotationsOf = (list: readonly { readonly name: string; readonly annotations?: Readonly<Record<string, unknown>> }[], name: string) => {
    const found = list.find(tool => tool.name === name);
    expect(found, `tool ${name} missing`).toBeDefined();
    return found!.annotations;
  };
  const readOnly = { readOnlyHint: true, destructiveHint: false, idempotentHint: false };
  const write = { readOnlyHint: false, destructiveHint: true, idempotentHint: false };
  const mcpTools = tools.map(entry => entry.tool);
  for (const name of ['list_schemas', 'describe_schema', 'task_get', 'task_list', 'note_list_messages']) {
    expect(annotationsOf(mcpTools, name)).toEqual(readOnly);
  }
  for (const name of ['define_schema', 'publish_schema', 'task_create', 'task_update', 'task_delete', 'task_transition', 'note_post', 'note_mark_read']) {
    expect(annotationsOf(mcpTools, name)).toEqual(write);
  }
  const created = host.callTool(me, 'task_create', { data: { id: 't1', title: 'Desk' } });
  expect(created).toMatchObject({ ok: true, response: { status: 'todo' } });
  expect(host.callTool(me, 'task_transition', { id: 't1', params: { to: 'doing' } })).toMatchObject({ ok: true, response: { to: 'doing' } });
  expect(host.callTool(me, 'task_fly', {})).toBeUndefined();
  const reader: Caller = { subject: 'reader', permissions: ['Task.read', 'Note.read'] };
  const offered = host.tools(reader).map(entry => entry.tool.name);
  expect(offered).toContain('task_get');
  expect(offered).toContain('note_list_messages');
  expect(offered).toContain('note_mark_read');
  expect(offered).not.toContain('task_create');
  expect(offered).not.toContain('note_post');

  // The MCP endpoint hands the transport the caller's tools.
  const mcp = await host.http(new Request(`${BASE}/mcp`, { method: 'POST', headers: { ...as(reader), 'content-type': JSON_TYPE, 'x-request-id': 'm1' }, body: '{}' }));
  expect(mcp.status).toBe(200);
  expect(served.caller?.subject).toBe('reader');
  expect(served.requestId).toBe('m1');
  const listed = await served.tools!.list();
  expect(annotationsOf(listed, 'task_get')).toEqual(readOnly);
  expect(annotationsOf(listed, 'note_list_messages')).toEqual(readOnly);
  expect(annotationsOf(listed, 'note_mark_read')).toEqual(write);
  expect(await served.tools!.call('task_get', { id: 't1' })).toMatchObject({ result: { id: 't1', status: 'doing' } });
  // No core tool asks (D93): each runs as called, its policy auto.
  expect(listed.every(tool => tool._meta?.invocationPolicy === 'auto')).toBe(true);
  expect(await served.tools!.confirms('task_get')).toBeUndefined();
  expect(await served.tools!.check('task_get', {})).toBeUndefined();
  expect(await served.tools!.call('task_get', { id: 't9' })).toMatchObject({ problem: { status: 404, code: 'not_found', requestId: 'm1' } });
  await expect(served.tools!.call('task_create', { data: { title: 'x' } })).rejects.toBeInstanceOf(RangeError);
  // Without a transport the endpoint is 404.
  expect((await call(dev(), alice, 'POST', '/mcp', [JSON_TYPE, {}])).status).toBe(404);
  // A refused tools list is a RefusalError.
  const nobody = dev({ policy: { rules: [] } });
  expect(() => nobody.tools({ subject: '' })).toThrow(RefusalError);
});

test('If-Match refuses stale PATCH, operation, and DELETE with 412 before writing', async () => {
  const host = dev();
  await published(host);
  const created = await call(host, alice, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id: 't1', data: { title: 'Desk' } }]);
  expect(created.status).toBe(201);
  expect(created.headers.get('etag')).toBe('"1"');

  const stalePatch = await call(host, alice, 'PATCH', '/schemas/Task/instances/t1', [MERGE_PATCH, { title: 'Stale' }], { 'if-match': '"9"' });
  expect(stalePatch.status).toBe(412);
  expect(stalePatch.json.code).toBe('precondition_failed');
  expect((await call(host, alice, 'GET', '/schemas/Task/instances/t1')).json.data.title).toBe('Desk');

  const okPatch = await call(host, alice, 'PATCH', '/schemas/Task/instances/t1', [MERGE_PATCH, { title: 'Lamp' }], { 'if-match': '"1"' });
  expect(okPatch.status).toBe(200);
  expect(okPatch.headers.get('etag')).toBe('"2"');

  const staleOp = await call(host, alice, 'POST', '/schemas/Task/instances/t1/operations/transition', [JSON_TYPE, { to: 'doing' }], { 'if-match': '"1"' });
  expect(staleOp.status).toBe(412);
  expect((await call(host, alice, 'GET', '/schemas/Task/instances/t1')).json.data.status).toBe('todo');

  const okOp = await call(host, alice, 'POST', '/schemas/Task/instances/t1/operations/transition', [JSON_TYPE, { to: 'doing' }], { 'if-match': '"2"' });
  expect(okOp.status).toBe(200);

  const staleDel = await call(host, alice, 'DELETE', '/schemas/Task/instances/t1', undefined, { 'if-match': '"2"' });
  expect(staleDel.status).toBe(412);
  expect((await call(host, alice, 'GET', '/schemas/Task/instances/t1')).status).toBe(200);

  const okDel = await call(host, alice, 'DELETE', '/schemas/Task/instances/t1', undefined, { 'if-match': '"3"' });
  expect(okDel.status).toBe(200);
});

test('Acting-For propagates to access policy and cross-type behavior reads enforce read access', async () => {
  const permHost = dev({ policy: 'permission' });
  await published(permHost);
  const plainAgent: Caller = { subject: 'agent', permissions: ['Task.read', 'Task.write'] };
  const actingAgent: Caller = { subject: 'agent', permissions: ['Task.read', 'Task.write', 'actFor'] };

  const denied = await call(permHost, plainAgent, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id: 't1', data: { title: 'Desk' } }], { 'acting-for': 'bob' });
  expect(denied.status).toBe(403);
  const allowed = await call(permHost, actingAgent, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id: 't1', data: { title: 'Desk' } }], { 'acting-for': 'bob' });
  expect(allowed.status).toBe(201);
  const selfAct = await call(permHost, actingAgent, 'GET', '/schemas/Task/instances/t1', undefined, { 'acting-for': 'agent' });
  expect(selfAct.status).toBe(400);

  // Cross-type read enforcement: Dependencies reads Blocker as caller.
  const policyHost = dev({
    policy: {
      rules: [
        { subject: 'alice', allow: true },
        { subject: 'system', allow: true },
        { subject: 'bob', schema: 'Item', allow: true },
      ],
    },
  });
  const blocker = {
    name: 'Blocker',
    fields: [{ name: 'title', typeRef: { name: 'string' }, required: true }],
    behaviors: [{ name: 'Workflow', field: 'status', config: { states: ['open', 'done'], transitions: [{ from: 'open', to: 'done' }] } }],
  };
  const item = {
    name: 'Item',
    fields: [{ name: 'title', typeRef: { name: 'string' }, required: true }],
    behaviors: [
      { name: 'Workflow', field: 'status', config: { states: ['open', 'closed'], transitions: [{ from: 'open', to: 'closed' }] } },
      { name: 'Dependencies', config: { schemas: ['Blocker'], gatedStates: ['closed'] } },
    ],
  };
  expect((await call(policyHost, alice, 'POST', '/schemas', [JSON_TYPE, blocker])).status).toBe(200);
  expect((await call(policyHost, alice, 'POST', '/schemas/Blocker/publish')).status).toBe(200);
  expect((await call(policyHost, alice, 'POST', '/schemas', [JSON_TYPE, item])).status).toBe(200);
  expect((await call(policyHost, alice, 'POST', '/schemas/Item/publish')).status).toBe(200);
  expect((await call(policyHost, alice, 'POST', '/schemas/Blocker/instances', [JSON_TYPE, { id: 'b1', data: { title: 'Gate' } }])).status).toBe(201);
  expect((await call(policyHost, alice, 'POST', '/schemas/Item/instances', [JSON_TYPE, { id: 'i1', data: { title: 'Work' } }])).status).toBe(201);
  expect((await call(policyHost, alice, 'POST', '/schemas/Item/instances/i1/operations/addBlocker', [JSON_TYPE, { schema: 'Blocker', id: 'b1' }])).status).toBe(200);

  const bob: Caller = { subject: 'bob', permissions: [] };
  const blockedRead = await call(policyHost, bob, 'POST', '/schemas/Item/instances/i1/operations/listBlockers', [JSON_TYPE, {}]);
  expect(blockedRead.status).toBe(403);
  expect(String(blockedRead.json.detail)).toContain('Blocker');
});

test('multi-namespace isolation holds across SqliteStore and MemoryStore with namespace-scoped policy', async () => {
  expect(handler.layout().namespace).toBe('default');
  expect(handler.layout('tenant-a').namespace).toBe('tenant-a');

  const note = {
    name: 'Note',
    fields: [{ name: 'body', typeRef: { name: 'string' }, required: true }],
  };
  const policy: DevOptions['policy'] = {
    rules: [
      { subject: 'superadmin', allow: true },
      { subject: 'admin-a', namespace: 'tenant-a', allow: true },
      { subject: 'admin-b', namespace: 'tenant-b', allow: true },
    ],
  };
  const superadmin: Caller = { subject: 'superadmin' };
  const adminA: Caller = { subject: 'admin-a' };
  const adminB: Caller = { subject: 'admin-b' };

  async function callIn(host: Dev, namespace: string, caller: Caller, method: string, path: string, body?: [string, unknown]) {
    const init: RequestInit = { method, headers: { ...as(caller), ...(body === undefined ? {} : { 'content-type': body[0] }) } };
    if (body !== undefined) init.body = JSON.stringify(body[1]);
    const response = await host.http(new Request(`http://dev.test/namespaces/${namespace}${path}`, init));
    const text = await response.text();
    return { status: response.status, headers: response.headers, json: text === '' ? null : (JSON.parse(text) as any) };
  }

  for (const store of [sqlite(), new MemoryStore()]) {
    const host = new Dev(handler, store, { clock: () => 1_767_225_600_000, policy });

    // Invalid namespaces are rejected cleanly with 400.
    for (const bad of ['a..b', 'bad%20ns', 'a%2Fb']) {
      const resp = await callIn(host, bad, superadmin, 'GET', '/schemas');
      expect(resp.status).toBe(400);
      expect(resp.json.code).toBe('bad_request');
    }

    // Policy enforces namespace scope and cites actual namespace in refusals.
    const denied = await callIn(host, 'tenant-b', adminA, 'POST', '/schemas', [JSON_TYPE, task]);
    expect(denied.status).toBe(403);
    expect(String(denied.json.detail)).toContain('tenant-b');

    // Publish Task in default and tenant-a; publish Task and Note in tenant-b.
    expect((await callIn(host, 'default', superadmin, 'POST', '/schemas', [JSON_TYPE, task])).status).toBe(200);
    expect((await callIn(host, 'default', superadmin, 'POST', '/schemas/Task/publish')).status).toBe(200);
    expect((await callIn(host, 'tenant-a', adminA, 'POST', '/schemas', [JSON_TYPE, task])).status).toBe(200);
    expect((await callIn(host, 'tenant-a', adminA, 'POST', '/schemas/Task/publish')).status).toBe(200);
    expect((await callIn(host, 'tenant-b', adminB, 'POST', '/schemas', [JSON_TYPE, task])).status).toBe(200);
    expect((await callIn(host, 'tenant-b', adminB, 'POST', '/schemas/Task/publish')).status).toBe(200);
    expect((await callIn(host, 'tenant-b', adminB, 'POST', '/schemas', [JSON_TYPE, note])).status).toBe(200);
    expect((await callIn(host, 'tenant-b', adminB, 'POST', '/schemas/Note/publish')).status).toBe(200);

    // Schema listing and GET /schemas/{type} cite the actual namespace.
    expect((await callIn(host, 'tenant-a', adminA, 'GET', '/schemas')).json.data).toEqual([
      { namespace: 'tenant-a', name: 'Task', liveVersion: 1 },
    ]);
    expect((await callIn(host, 'tenant-a', adminA, 'GET', '/schemas/Task')).json.data.namespace).toBe('tenant-a');
    expect((await callIn(host, 'tenant-b', adminB, 'GET', '/schemas')).json.data).toEqual([
      { namespace: 'tenant-b', name: 'Note', liveVersion: 1 },
      { namespace: 'tenant-b', name: 'Task', liveVersion: 1 },
    ]);

    // Write same row id "shared1" in default, tenant-a, and tenant-b without collision.
    const cDef = await callIn(host, 'default', superadmin, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id: 'shared1', data: { title: 'Default row' } }]);
    expect(cDef.status).toBe(201);
    expect(cDef.headers.get('location')).toBe('/namespaces/default/schemas/Task/instances/shared1');

    const cA = await callIn(host, 'tenant-a', adminA, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id: 'shared1', data: { title: 'Alpha row' } }]);
    expect(cA.status).toBe(201);
    expect(cA.headers.get('location')).toBe('/namespaces/tenant-a/schemas/Task/instances/shared1');

    const cB = await callIn(host, 'tenant-b', adminB, 'POST', '/schemas/Task/instances', [JSON_TYPE, { id: 'shared1', data: { title: 'Beta row' } }]);
    expect(cB.status).toBe(201);
    expect(cB.headers.get('location')).toBe('/namespaces/tenant-b/schemas/Task/instances/shared1');

    expect((await callIn(host, 'default', superadmin, 'GET', '/schemas/Task/instances/shared1')).json.data.title).toBe('Default row');
    expect((await callIn(host, 'tenant-a', adminA, 'GET', '/schemas/Task/instances/shared1')).json.data.title).toBe('Alpha row');
    expect((await callIn(host, 'tenant-b', adminB, 'GET', '/schemas/Task/instances/shared1')).json.data.title).toBe('Beta row');
    expect((await callIn(host, 'tenant-a', adminA, 'GET', '/schemas/Note/instances')).status).toBe(404);

    // Events are strictly isolated per namespace.
    store.setNamespace('tenant-a');
    store.begin();
    expect(store.apply({ writes: [{ write: 'event', type: 'Task', id: 'shared1', useId: 'Schedules', kind: 'run', at: 1_767_225_600_000, payload: { who: 'a' } }] })).toBe(true);
    store.commit();
    store.setNamespace('tenant-b');
    store.begin();
    expect(store.apply({ writes: [{ write: 'event', type: 'Task', id: 'shared1', useId: 'Schedules', kind: 'run', at: 1_767_225_600_001, payload: { who: 'b' } }] })).toBe(true);
    store.commit();

    const evA = await callIn(host, 'tenant-a', adminA, 'GET', '/events');
    expect(evA.status).toBe(200);
    expect(evA.json.data.events).toHaveLength(1);
    expect(evA.json.data.events[0]).toMatchObject({ namespace: 'tenant-a', payload: { who: 'a' } });

    const evB = await callIn(host, 'tenant-b', adminB, 'GET', '/events');
    expect(evB.status).toBe(200);
    expect(evB.json.data.events).toHaveLength(1);
    expect(evB.json.data.events[0]).toMatchObject({ namespace: 'tenant-b', payload: { who: 'b' } });

    // Tools are isolated per namespace.
    const namesA = host.tools(adminA, 'tenant-a').map(t => t.tool.name);
    const namesB = host.tools(adminB, 'tenant-b').map(t => t.tool.name);
    expect(namesA).toContain('task_create');
    expect(namesA).not.toContain('note_create');
    expect(namesB).toContain('note_create');
  }
});

test("a tool whose policy asks is the one the transport confirms, and a call that makes no request is refused unasked", async () => {
  // A handler of its own, which runs acme.Rating, whose rate asks (acme's always).
  const asking = loadHandlerSync();
  const transcript = JSON.parse(readFileSync(join(checkout, 'runtime/engine/testdata/rules/acme-rating.transcript.json'), 'utf8')) as { declarations: object[] };
  asking.declare(transcript.declarations);
  const host = new Dev(asking, new SqliteStore(openSqlite(':memory:'), asking.layout()), { clock: () => 1_767_225_600_000 });
  const me: Caller = { subject: 'alice', permissions: [] };
  const product = { name: 'Product', fields: [{ name: 'title', typeRef: { name: 'string' } }], behaviors: [{ name: 'acme.Rating', config: { maxStars: 5 } }] };
  expect(await host.request(me, { kind: 'define', document: product })).toMatchObject({ defined: true });
  await host.request(me, { kind: 'publish', type: 'Product' });
  const entries = host.tools(me);
  const rate = entries.find(entry => entry.tool.name === 'product_rate')!;
  expect(rate.confirm).toBe(true);
  expect(rate.tool._meta).toEqual({ invocationPolicy: 'always' });
  expect((rate.tool.inputSchema as { properties: Record<string, unknown> }).properties.confirmationToken).toMatchObject({ type: 'string' });
  expect(entries.filter(entry => entry.confirm === true).map(entry => entry.tool.name)).toEqual(['product_rate']);
  const tools = host.mcpTools(me, 'm2');
  expect(await tools.confirms('product_rate')).toEqual(rate.tool);
  expect(await tools.confirms('product_rating_summary')).toBeUndefined();
  expect(await tools.confirms('product_fly')).toBeUndefined();
  expect(await tools.check('product_rate', { id: 'p1', params: { stars: 4 } })).toBeUndefined();
  expect(await tools.check('product_rate', { params: { stars: 4 } })).toMatchObject({ problem: { status: 400, requestId: 'm2' } });
});

test("an extension's registered invocation policy is the one the tools are read by", async () => {
  // acme's policy: confirm, never by default, always confirmed.
  const acme = { extension: 'acme', key: 'confirm', values: ['never', 'always'], default: 'never', confirm: ['always'] };
  const transcript = JSON.parse(readFileSync(join(checkout, 'runtime/engine/testdata/rules/acme-rating.transcript.json'), 'utf8')) as { declarations: { operations: { invocationPolicy?: string }[] }[] };
  const toolsOf = async (rate: string | undefined) => {
    const handler = loadHandlerSync();
    const declared = structuredClone(transcript.declarations);
    if (rate !== undefined) declared[0]!.operations[0]!.invocationPolicy = rate;
    handler.declare(declared, acme);
    // A declare without a policy keeps the one given.
    handler.declare([]);
    const host = new Dev(handler, new SqliteStore(openSqlite(':memory:'), handler.layout()), { clock: () => 1_767_225_600_000 });
    const me: Caller = { subject: 'alice', permissions: [] };
    const product = { name: 'Product', fields: [{ name: 'title', typeRef: { name: 'string' } }], behaviors: [{ name: 'acme.Rating', config: { maxStars: 5 } }] };
    await host.request(me, { kind: 'define', document: product });
    await host.request(me, { kind: 'publish', type: 'Product' });
    return host.tools(me);
  };
  const entries = await toolsOf(undefined);
  for (const entry of entries) {
    if (entry.tool.name === 'product_rate') {
      expect(entry.confirm).toBe(true);
      expect(entry.tool._meta).toEqual({ confirm: 'always' });
    } else {
      expect(entry.confirm).toBeUndefined();
      expect(entry.tool._meta).toEqual({ confirm: 'never' });
    }
  }
  // never, acme's default, runs as called.
  const never = await toolsOf('never');
  expect(never.filter(entry => entry.confirm === true)).toEqual([]);
  expect(() => loadHandlerSync().declare([], { ...acme, default: 'sometimes' })).toThrow(/default/);
});
