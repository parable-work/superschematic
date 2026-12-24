// A batch (#1317): several writes of rows as one request, applied in order
// in one transaction, all of them or none. Over a store that holds the
// request's transaction open (SQLite, Postgres) the host runs an item at a
// time, so an item reads what the ones before it wrote, and the formulas
// the items left stale settle once, in the same transaction. Over D1,
// which applies one unit a request, the batch runs whole: its items are
// one unit, and one that reads what an item before it wrote is refused.
// The route and the MCP tool take the same items.
//
// The Postgres test runs on SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, in a
// schema of its own, dropped after; without it it says so and passes.
import { afterAll, expect, test } from 'bun:test';
import { openDev as openD1Dev } from '../dist/d1.js';
import { RefusalError, type AsyncDev, type Caller, type Dev, type HandlerRequest, type Refusal } from '../dist/index.js';
import { openDev as openPostgresDev, type PostgresStore } from '../dist/postgres.js';
import { openDev } from '../dist/sqlite.js';
import { openFormulaEvaluator } from '../../../formulas/typescript/dist/node.js';
import { d1, postgresUrl, schemaName } from './support.ts';

const alice: Caller = { subject: 'alice', permissions: [] };
const evaluator = await openFormulaEvaluator();
const opened: PostgresStore[] = [];
afterAll(async () => {
  for (const store of opened) {
    await store.dropSchema();
    await store.close();
  }
});

const sheet = { name: 'Sheet', fields: [{ name: 'title', typeRef: { name: 'string' }, required: true }] };
const line = {
  name: 'Line',
  fields: [
    { name: 'sheet', typeRef: { name: 'Sheet' }, relation: { type: 'Sheet' } },
    { name: 'quantity', typeRef: { name: 'number' } },
    { name: 'unitPrice', typeRef: { name: 'number' } },
    { name: 'subtotal', typeRef: { name: 'number' } },
  ],
  behaviors: [
    { name: 'Formulas', config: { permission: 'lines.compute', fields: { subtotal: { from: ['quantity', 'unitPrice'], source: '({ quantity, unitPrice }) => quantity * unitPrice' } } } },
    { name: 'Ordered', field: 'rank', config: {} },
  ],
};

async function publish(dev: Dev | AsyncDev): Promise<void> {
  for (const document of [sheet, line]) {
    await dev.request(alice, { kind: 'define', document });
    await dev.request(alice, { kind: 'publish', type: document.name });
  }
}

async function refused(run: Promise<unknown>): Promise<Refusal> {
  try {
    await run;
  } catch (error) {
    if (error instanceof RefusalError) return error.refusal;
    throw error;
  }
  throw new Error('expected a refusal');
}

// A paste: a sheet, three lines on it, and a patch of the first line, which
// reads the row the batch itself made.
const paste: Extract<HandlerRequest, { kind: 'batch' }> = {
  kind: 'batch',
  items: [
    { kind: 'create', type: 'Sheet', data: { id: 's1', title: 'Budget' } },
    { kind: 'create', type: 'Line', data: { id: 'l1', sheetId: 's1', quantity: 2, unitPrice: 5 } },
    { kind: 'create', type: 'Line', data: { id: 'l2', sheetId: 's1', quantity: 3, unitPrice: 4 } },
    { kind: 'create', type: 'Line', data: { id: 'l3', sheetId: 's1', quantity: 1, unitPrice: 1 } },
    { kind: 'update', type: 'Line', id: 'l1', patch: { quantity: 4 }, expectedVersion: 1 },
  ],
};

async function pastes(dev: Dev | AsyncDev): Promise<void> {
  await publish(dev);
  const { results } = await dev.request(alice, paste);
  const rows = results as Record<string, unknown>[];
  expect(rows.map(row => row.id)).toEqual(['s1', 'l1', 'l2', 'l3', 'l1']);
  // The formulas settled once, after the last item, and each write answers
  // with its row as the settle left it.
  expect(rows.slice(1).map(row => [row.subtotal, row.formulasHasStale])).toEqual([
    [20, false],
    [12, false],
    [1, false],
    [20, false],
  ]);
  // The rows stand in the order of the items that made them.
  const listed = await dev.request(alice, { kind: 'list', type: 'Line' });
  expect(listed.items.map(row => [row.id, row.subtotal])).toEqual([
    ['l1', 20],
    ['l2', 12],
    ['l3', 1],
  ]);

  // The first item refused refuses the batch, names the item, and takes
  // back what the items before it wrote.
  const refusal = await refused(
    dev.request(alice, {
      kind: 'batch',
      items: [
        { kind: 'update', type: 'Line', id: 'l2', patch: { quantity: 30 } },
        { kind: 'delete', type: 'Line', id: 'l3' },
        { kind: 'create', type: 'Line', data: { id: 'l4', sheetId: 's1', quantity: 1, unitPrice: 1 } },
        { kind: 'create', type: 'Sheet', data: { id: 's2', title: 'Plan' } },
        { kind: 'create', type: 'Sheet', data: { id: 's3' } },
        { kind: 'create', type: 'Sheet', data: { id: 's4', title: 'Later' } },
      ],
    }),
  );
  expect([refusal.code, refusal.status, refusal.details?.item]).toEqual(['invalid_instance', 422, 4]);
  expect(refusal.message).toBe('batch item 4 (create Sheet): Sheet: /title: title is required');
  const after = await dev.request(alice, { kind: 'list', type: 'Line' });
  expect(after.items.map(row => [row.id, row.subtotal, row._version])).toEqual(listed.items.map(row => [row.id, row.subtotal, row._version]));
  expect((await refused(dev.request(alice, { kind: 'get', type: 'Sheet', id: 's2' }))).code).toBe('not_found');

  // An upsert updates the row that holds its key's values and creates the
  // one that does not exist, each answered as the settle left it (#1315).
  const upserted = await dev.request(alice, {
    kind: 'batch',
    items: [
      { kind: 'upsert', type: 'Line', key: { id: 'l2' }, data: { quantity: 5 } },
      { kind: 'upsert', type: 'Line', key: { id: 'l5' }, data: { quantity: 2, unitPrice: 3 } },
      { kind: 'upsert', type: 'Line', key: { id: 'l5' }, data: { quantity: 3 } },
    ],
  });
  expect((upserted.results as Record<string, unknown>[]).map(row => [row.id, row.subtotal, row.formulasHasStale])).toEqual([
    ['l2', 20, false],
    ['l5', 9, false],
    ['l5', 9, false],
  ]);
}

test('a batch applies in one transaction over SQLite, its formulas settled once', async () => {
  await pastes(await openDev(':memory:', { clock: () => 1_000_000, formulas: evaluator }));
});

test('a batch applies in one transaction over Postgres', async () => {
  if (postgresUrl === undefined) {
    console.warn('SUPERSCHEMATIC_RULES_TEST_DATABASE_URL is not set, so a batch over Postgres is not tested');
    return;
  }
  const dev = await openPostgresDev(postgresUrl, { schema: schemaName('batch'), clock: () => 1_000_000, formulas: evaluator });
  opened.push(dev.store as PostgresStore);
  await pastes(dev);
});

test('a batch runs whole over D1: one unit, and no item reads what an item before it wrote', async () => {
  const dev = await openD1Dev(d1(), { clock: () => 1_000_000, formulas: evaluator });
  await publish(dev);
  // Rows of types that keep nothing across rows are one unit.
  const { results } = await dev.request(alice, {
    kind: 'batch',
    items: [
      { kind: 'create', type: 'Sheet', data: { id: 's1', title: 'Budget' } },
      { kind: 'create', type: 'Sheet', data: { id: 's2', title: 'Plan' } },
      { kind: 'create', type: 'Line', data: { id: 'l1', quantity: 2, unitPrice: 5 } },
    ],
  });
  expect((results as Record<string, unknown>[]).map(row => row.id)).toEqual(['s1', 's2', 'l1']);
  // The line's formula settles after the unit, as a create's alone does on D1.
  expect((await dev.request(alice, { kind: 'get', type: 'Line', id: 'l1' })).subtotal).toBe(10);
  expect((await dev.request(alice, { kind: 'update', type: 'Sheet', id: 's1', patch: { title: 'Budget 2' }, expectedVersion: 1 }))._version).toBe(2);

  // A line on a sheet the batch itself makes reads that sheet, and is refused with the batch.
  const refusal = await refused(
    dev.request(alice, {
      kind: 'batch',
      items: [
        { kind: 'create', type: 'Sheet', data: { id: 's9', title: 'Late' } },
        { kind: 'create', type: 'Line', data: { id: 'l9', sheetId: 's9' } },
      ],
    }),
  );
  expect([refusal.code, refusal.details?.item]).toEqual(['invalid_argument', 1]);
  expect(refusal.message).toStartWith('batch item 1 (create Line): it reads what an item before it writes (Sheet s9), and this store applies a batch as one unit');
  expect((await refused(dev.request(alice, { kind: 'get', type: 'Sheet', id: 's9' }))).code).toBe('not_found');
  // An item's own refusal still names it, and nothing is written.
  const invalid = await refused(
    dev.request(alice, {
      kind: 'batch',
      items: [
        { kind: 'create', type: 'Sheet', data: { id: 's8', title: 'Eight' } },
        { kind: 'create', type: 'Sheet', data: { id: 's7' } },
      ],
    }),
  );
  expect([invalid.code, invalid.details?.item]).toEqual(['invalid_instance', 1]);
  expect((await refused(dev.request(alice, { kind: 'get', type: 'Sheet', id: 's8' }))).code).toBe('not_found');
});

test('the route and the tool take a batch', async () => {
  const dev = await openDev(':memory:', { clock: () => 1_000_000 });
  await dev.request(alice, { kind: 'define', document: sheet });
  await dev.request(alice, { kind: 'publish', type: 'Sheet' });
  const post = (items: unknown) =>
    dev.http(
      new Request('http://localhost/namespaces/default/batch', {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'x-superschematic-subject': 'alice' },
        body: JSON.stringify({ items }),
      }),
    );
  const response = await post([
    { kind: 'create', type: 'Sheet', id: 's1', data: { title: 'Budget' } },
    { kind: 'create', type: 'Sheet', data: { id: 's2', title: 'Plan' } },
    { kind: 'update', type: 'Sheet', id: 's1', patch: { title: 'Budget 2' }, expectedVersion: 1 },
    { kind: 'delete', type: 'Sheet', id: 's2' },
  ]);
  expect(response.status).toBe(200);
  const body = (await response.json()) as { data: { results: Record<string, unknown>[] }; meta: { requestId: string } };
  expect(body.data.results).toEqual([
    { id: 's1', title: 'Budget', _version: 1 },
    { id: 's2', title: 'Plan', _version: 1 },
    { id: 's1', title: 'Budget 2', _version: 2 },
    { deleted: [{ type: 'Sheet', id: 's2' }] },
  ]);
  expect(typeof body.meta.requestId).toBe('string');

  const problem = await post([
    { kind: 'update', type: 'Sheet', id: 's1', patch: { title: 'Budget 3' } },
    { kind: 'update', type: 'Sheet', id: 's1', patch: { title: 'Budget 4' }, expectedVersion: 2 },
  ]);
  expect(problem.status).toBe(412);
  const refusedBody = (await problem.json()) as { code: string; detail: string; details: Record<string, unknown> };
  expect([refusedBody.code, refusedBody.details.item]).toEqual(['precondition_failed', 1]);
  expect(refusedBody.detail).toBe('batch item 1 (update Sheet s1): Sheet s1 is at version 3, not expected version 2');
  expect((await dev.request(alice, { kind: 'get', type: 'Sheet', id: 's1' })).title).toBe('Budget 2');
  // An item the route cannot read is a 400 that names it.
  const unread = await post([{ kind: 'list', type: 'Sheet' }]);
  expect(unread.status).toBe(400);
  expect(((await unread.json()) as { detail: string }).detail).toBe('batch item 0: kind is create, update, upsert, delete, restore or operation, not list');

  const tool = dev.tools(alice).find(entry => entry.tool.name === 'batch');
  expect(tool?.call).toEqual({ kind: 'batch' });
  const called = dev.callTool(alice, 'batch', {
    items: [
      { kind: 'create', type: 'Sheet', data: { id: 's5', title: 'Five' } },
      { kind: 'update', type: 'Sheet', id: 's5', patch: { title: '5' } },
    ],
  });
  expect(called?.ok && (called.response as { results: Record<string, unknown>[] }).results.map(row => [row.id, row.title, row._version])).toEqual([
    ['s5', 'Five', 1],
    ['s5', '5', 2],
  ]);
});
