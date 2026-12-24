// A host with a formula evaluator (#1314): a Formulas field that gives its
// source, one JavaScript or TypeScript function of an object of its inputs,
// is defined only on such a host, which refuses a source its evaluator
// does; a write that leaves a row with a stale formula settles the row's
// sources in its own transaction, so a create and an update answer with
// the values; a function that fails settles its field with the error; and
// a publish computes the type's rows again.
//
// The evaluator is @superschematic/formulas', read from the package beside
// this one, which is built first (make ts, the CI's TypeScript job).
import { expect, test } from 'bun:test';
import { openDev as openD1Dev } from '../dist/d1.js';
import { compute, RefusalError, type Caller, type Dev, type DevOptions, type Refusal } from '../dist/index.js';
import { openDev } from '../dist/sqlite.js';
import { openFormulaEvaluator } from '../../../formulas/typescript/dist/node.js';
import { stripTypeScriptTypes } from '../../../http/typescript/src/vfs/ts-compiler.ts';
import { d1 } from './support.ts';

// A caller without the permission the config names: the host settles as
// its runner, so who writes a row needs none.
const alice: Caller = { subject: 'alice', permissions: [] };
const evaluator = await openFormulaEvaluator();

const line = (fields: Record<string, unknown>) => ({
  name: 'Line',
  fields: [
    { name: 'quantity', typeRef: { name: 'number' } },
    { name: 'unitPrice', typeRef: { name: 'number' } },
    { name: 'taxRate', typeRef: { name: 'number' } },
    { name: 'subtotal', typeRef: { name: 'number' } },
    { name: 'total', typeRef: { name: 'number' } },
    { name: 'label', typeRef: { name: 'string' } },
  ],
  behaviors: [{ name: 'Formulas', config: { permission: 'lines.compute', fields } }],
});

const SUBTOTAL = '({ quantity, unitPrice }) => quantity * unitPrice';
const TOTAL = '({ subtotal, taxRate }) => subtotal * (1 + (taxRate ?? 0))';
// The config writes total first: the core keeps the fields in dependency
// order, so the host computes subtotal before it.
const chain = { total: { from: ['subtotal', 'taxRate'], source: TOTAL }, subtotal: { from: ['quantity', 'unitPrice'], source: SUBTOTAL } };

async function host(fields: Record<string, unknown> = chain, options: DevOptions = {}): Promise<Dev> {
  const dev = await openDev(':memory:', { clock: () => 1_000_000, formulas: evaluator, ...options });
  await dev.request(alice, { kind: 'define', document: line(fields) });
  await dev.request(alice, { kind: 'publish', type: 'Line' });
  return dev;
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

test('a host with no evaluator refuses a field that gives its source', async () => {
  const dev = await openDev(':memory:', { clock: () => 1_000_000 });
  const refusal = await refused(dev.request(alice, { kind: 'define', document: line(chain) }));
  const message = 'type Line: behavior Formulas config: fields: total gives its source, and this host has no evaluator to run one';
  expect(refusal).toEqual({
    code: 'invalid_schema',
    status: 422,
    class: 'SchemaDocumentError',
    message,
    details: { issues: [{ use: 'Formulas', index: 0, behavior: 'Formulas', kind: 'rule', path: '/config', message }] },
  });
  // A field that names its function is any host's.
  await dev.request(alice, { kind: 'define', document: line({ subtotal: { from: ['quantity', 'unitPrice'], function: 'lines.subtotal' } }) });
});

test('a define refuses a source the evaluator does', async () => {
  const dev = await openDev(':memory:', { clock: () => 1_000_000, formulas: evaluator });
  for (const [source, why] of [
    ['({ quantity }) => quantity *', "SyntaxError: unexpected token in expression: ')' (this host runs JavaScript: a source with TypeScript's types does not compile)"],
    ['42', "the source is a number, and a formula's source is one function of its inputs"],
    ['(() => { for (;;) {} })()', 'the function ran past its budget of 200000000 steps'],
  ] as const) {
    const refusal = await refused(dev.request(alice, { kind: 'define', document: line({ subtotal: { from: ['quantity'], source } }) }));
    expect([refusal.code, refusal.message]).toEqual(['invalid_schema', `type Line: behavior Formulas config: fields: subtotal's source is refused: ${why}`]);
  }
  // The document may wrap its types.
  const wrapped = { name: 'orders', types: { Line: line({ subtotal: { from: ['quantity'], source: '=> 1' } }) } };
  expect((await refused(dev.request(alice, { kind: 'define', document: wrapped }))).code).toBe('invalid_schema');
});

test('a create and an update answer with the row their formulas were settled to', async () => {
  const dev = await host();
  const created = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 2, unitPrice: 5, taxRate: 0.5 } });
  expect([created.subtotal, created.total, created.formulasHasStale, created.formulasStale]).toEqual([10, 15, false, []]);
  const id = String(created.id);
  const updated = await dev.request(alice, { kind: 'update', type: 'Line', id, patch: { quantity: 4 } });
  expect([updated.subtotal, updated.total, updated.formulasHasStale]).toEqual([20, 30, false]);
  // An update of a field no formula reads leaves them as they are.
  const labelled = await dev.request(alice, { kind: 'update', type: 'Line', id, patch: { label: 'desk' } });
  expect([labelled.subtotal, labelled.total, labelled._version]).toEqual([20, 30, Number(updated._version) + 1]);
  // A write that settled answers with the row as a get reads it, its computed fields among them.
  expect(await dev.request(alice, { kind: 'get', type: 'Line', id })).toEqual({ ...labelled, formulasStale: [], formulasErrors: {}, formulasOverridden: {} });
  expect(await dev.request(alice, { kind: 'get', type: 'Line', id })).toEqual({ ...updated, label: 'desk', _version: Number(labelled._version) });
  // A list filters and sorts on the formula's column.
  await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 1, unitPrice: 1 } });
  const listed = await dev.request(alice, { kind: 'list', type: 'Line', filter: { total: { gt: 5 } }, sort: [{ field: 'total', desc: true }] });
  expect(listed.items.map(row => row.total)).toEqual([30]);
});

test('who writes a row needs no permission of the formulas, and may not settle them', async () => {
  const dev = await host();
  const created = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 2, unitPrice: 5 } });
  expect(created.subtotal).toBe(10);
  const refusal = await refused(dev.request(alice, { kind: 'operation', type: 'Line', id: String(created.id), use: 'Formulas', operation: 'pending', params: {} }));
  expect(refusal.code).toBe('forbidden');
  // A caller's own write of a formula field is still refused.
  expect((await refused(dev.request(alice, { kind: 'update', type: 'Line', id: String(created.id), patch: { subtotal: 1 } }))).code).toBe('invalid_instance');
});

test('a value typed over an overridable formula holds, and recompute gives the field back in the same write', async () => {
  const dev = await host({ ...chain, subtotal: { ...chain.subtotal, overridable: true } });
  const created = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 2, unitPrice: 5, taxRate: 0.5 } });
  const id = String(created.id);
  expect([created.subtotal, created.total, created.formulasOverridden]).toEqual([10, 15, {}]);
  // The write holds, and total, which reads it, is settled from the value written.
  const typed = await dev.request(alice, { kind: 'update', type: 'Line', id, patch: { subtotal: 100 } });
  expect([typed.subtotal, typed.total, typed.formulasStale]).toEqual([100, 150, []]);
  expect(typed.formulasOverridden).toEqual({ subtotal: { by: 'alice', at: 1_000_000 } });
  // Its inputs move and it does not.
  const moved = await dev.request(alice, { kind: 'update', type: 'Line', id, patch: { quantity: 9 } });
  expect([moved.subtotal, moved.total]).toEqual([100, 150]);
  // total is not marked: it is its function's.
  expect((await refused(dev.request(alice, { kind: 'update', type: 'Line', id, patch: { total: 1 } }))).code).toBe('invalid_instance');
  // recompute needs no permission of the formulas, and the host settles the field it left stale.
  const back = await dev.request(alice, { kind: 'operation', type: 'Line', id, use: 'Formulas', operation: 'recompute', params: {} });
  expect(back).toEqual({ recomputed: ['subtotal'] });
  const row = await dev.request(alice, { kind: 'get', type: 'Line', id });
  expect([row.subtotal, row.total, row.formulasOverridden, row.formulasStale]).toEqual([45, 67.5, {}, []]);
  // A create may give the field its value.
  const given = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 1, unitPrice: 1, subtotal: 8 } });
  expect([given.subtotal, given.total]).toEqual([8, 8]);
});

test('the routes answer with the settled row', async () => {
  const dev = await host();
  const response = await dev.http(
    new Request('http://localhost/namespaces/default/schemas/Line/instances', {
      method: 'POST',
      headers: { 'content-type': 'application/json', 'x-superschematic-subject': 'alice' },
      body: JSON.stringify({ data: { quantity: 3, unitPrice: 2 } }),
    }),
  );
  expect(response.status).toBe(201);
  const body = (await response.json()) as { data: Record<string, unknown> };
  expect([body.data.subtotal, body.data.total, body.data.formulasHasStale]).toEqual([6, 6, false]);
  expect(response.headers.get('location')).toBe(`/namespaces/default/schemas/Line/instances/${String(body.data.id)}`);
});

test('a function that fails settles its field with the error, and what reads it with the field', async () => {
  const dev = await host({
    subtotal: { from: ['quantity', 'unitPrice'], source: '({ quantity }) => { if (quantity < 0) throw new RangeError("no negative quantity"); return quantity; }' },
    total: { from: ['subtotal'], source: '({ subtotal }) => subtotal * 2' },
  });
  const created = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: -1, unitPrice: 5 } });
  expect(['subtotal' in created, 'total' in created, created.formulasHasStale, created.formulasHasError]).toEqual([false, false, false, true]);
  expect(created.formulasErrors).toEqual({
    subtotal: { class: 'threw', message: 'RangeError: no negative quantity' },
    total: expect.objectContaining({ class: 'input', input: 'subtotal' }),
  });
  // The row is whole again once the input is.
  const fixed = await dev.request(alice, { kind: 'update', type: 'Line', id: String(created.id), patch: { quantity: 3 } });
  expect([fixed.subtotal, fixed.total, fixed.formulasHasError, fixed.formulasErrors]).toEqual([3, 6, false, {}]);
});

test('a function that runs past its budget, or gives what the field refuses, is the field\'s error', async () => {
  const dev = await host({
    subtotal: { from: ['quantity'], source: '({ quantity }) => { while (quantity > 100) {} return quantity; }' },
    total: { from: ['unitPrice'], source: '({ unitPrice }) => unitPrice > 100 ? "a lot" : unitPrice' },
  });
  const created = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 101, unitPrice: 101 } });
  expect(created.formulasErrors).toEqual({
    subtotal: { class: 'timeout', message: 'the function ran past its budget of 200000000 steps' },
    total: expect.objectContaining({ class: 'invalid' }),
  });
  const fine = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 1, unitPrice: 1 } });
  expect([fine.subtotal, fine.total, fine.formulasErrors]).toEqual([1, 1, {}]);
});

test('a field that names its function is left to the host\'s own code, and so is what awaits it', async () => {
  const dev = await host({
    subtotal: { from: ['quantity', 'unitPrice'], function: 'lines.subtotal' },
    total: { from: ['subtotal'], source: '({ subtotal }) => subtotal * 2' },
    label: { from: ['quantity'], source: '({ quantity }) => "x" + quantity' },
  });
  const created = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 2, unitPrice: 5 } });
  expect([created.label, 'subtotal' in created, 'total' in created, created.formulasStale]).toEqual(['x2', false, false, ['subtotal', 'total']]);
});

test('a publish computes the type\'s rows again with the source it changed', async () => {
  const dev = await host();
  const ids: string[] = [];
  for (let quantity = 1; quantity <= 3; quantity++) {
    ids.push(String((await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity, unitPrice: 10 } })).id));
  }
  await dev.request(alice, { kind: 'define', document: line({ ...chain, subtotal: { from: ['quantity', 'unitPrice'], source: '({ quantity, unitPrice }) => quantity * unitPrice * 2' } }) });
  // A draft changes nothing a row holds.
  expect((await dev.request(alice, { kind: 'get', type: 'Line', id: ids[0]! })).subtotal).toBe(10);
  await dev.request(alice, { kind: 'publish', type: 'Line' });
  const rows = await Promise.all(ids.map(id => dev.request(alice, { kind: 'get', type: 'Line', id })));
  expect(rows.map(row => [row.subtotal, row.total, row.formulasHasStale])).toEqual([
    [20, 20, false],
    [40, 40, false],
    [60, 60, false],
  ]);
});

test('a host that recalculates when asked leaves the rows stale until it is', async () => {
  const dev = await host(chain, { recalculate: 'whenAsked' });
  const id = String((await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 2, unitPrice: 10 } })).id);
  await dev.request(alice, { kind: 'define', document: line({ ...chain, total: { from: ['subtotal', 'taxRate'], source: '({ subtotal }) => subtotal + 1' } }) });
  await dev.request(alice, { kind: 'publish', type: 'Line' });
  const stale = await dev.request(alice, { kind: 'get', type: 'Line', id });
  expect([stale.total, stale.formulasStale]).toEqual([20, ['total']]);
  expect(dev.recalculate('Line')).toEqual({ rows: 1, settled: 1, failed: 0 });
  expect((await dev.request(alice, { kind: 'get', type: 'Line', id })).total).toBe(21);
  expect(dev.recalculate('Line')).toEqual({ rows: 0, settled: 0, failed: 0 });
});

test('recalculate is refused with no evaluator, and for a type with no formulas', async () => {
  const plain = await openDev(':memory:', { clock: () => 1_000_000 });
  expect(() => plain.recalculate('Line')).toThrow('recalculate: this host has no formula evaluator (the formulas option)');
  const dev = await openDev(':memory:', { clock: () => 1_000_000, formulas: evaluator });
  await dev.request(alice, { kind: 'define', document: { name: 'Note', fields: [{ name: 'title', typeRef: { name: 'string' } }] } });
  await dev.request(alice, { kind: 'publish', type: 'Note' });
  expect(() => dev.recalculate('Note')).toThrow('recalculate: Note composes no Formulas');
  expect(() => dev.recalculate('Missing')).toThrow(RefusalError);
});

test('with stripTypes a source is TypeScript', async () => {
  const typed = await openFormulaEvaluator({ stripTypes: stripTypeScriptTypes });
  try {
    const dev = await host({ subtotal: { from: ['quantity', 'unitPrice'], source: '({ quantity, unitPrice }: { quantity: number; unitPrice: number }): number => quantity * unitPrice' } }, { formulas: typed });
    expect((await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 6, unitPrice: 7 } })).subtotal).toBe(42);
  } finally {
    typed.close();
  }
});

test('a host over an asynchronous store settles the same way', async () => {
  const dev = await openD1Dev(d1(), { clock: () => 1_000_000, formulas: evaluator });
  await dev.request(alice, { kind: 'define', document: line(chain) });
  await dev.request(alice, { kind: 'publish', type: 'Line' });
  const created = await dev.request(alice, { kind: 'create', type: 'Line', data: { quantity: 2, unitPrice: 5, taxRate: 0.5 } });
  expect([created.subtotal, created.total, created.formulasHasStale]).toEqual([10, 15, false]);
  await dev.request(alice, { kind: 'define', document: line({ ...chain, total: { from: ['subtotal', 'taxRate'], source: '({ subtotal }) => subtotal - 1' } }) });
  await dev.request(alice, { kind: 'publish', type: 'Line' });
  expect((await dev.request(alice, { kind: 'get', type: 'Line', id: String(created.id) })).total).toBe(9);
  expect(await dev.recalculate('Line')).toEqual({ rows: 0, settled: 0, failed: 0 });
});

test('compute feeds each value forward and leaves a failed field\'s readers to settle', () => {
  const items = [
    { field: 'subtotal', source: SUBTOTAL, inputs: { quantity: 2, unitPrice: 5 }, awaits: [], failed: [] },
    { field: 'total', source: TOTAL, inputs: { subtotal: 1, taxRate: 1 }, awaits: ['subtotal'], failed: [] },
    { field: 'broken', source: '() => { throw new Error("no"); }', inputs: {}, awaits: [], failed: [] },
    { field: 'after', source: '({ broken }) => broken', inputs: {}, awaits: ['broken'], failed: [] },
    { field: 'downstream', source: '() => 1', inputs: {}, awaits: [], failed: ['earlier'] },
  ];
  expect(compute(evaluator, items)).toEqual({ values: { subtotal: 10, total: 20 }, errors: { broken: { class: 'threw', message: 'Error: no' } } });
  expect(compute(evaluator, [{ field: 'named', function: 'f', inputs: {}, awaits: [], failed: [] }])).toBeUndefined();
  // A field whose input gave no value is the core's to fail: the row is settled for it, with nothing given.
  expect(compute(evaluator, [{ field: 'downstream', source: '() => 1', inputs: {}, awaits: [], failed: ['earlier'] }])).toEqual({ values: {}, errors: {} });
});

// Beyond the row (#1315): an order's total reads the sum of its lines, a
// set of them handed as rows, and its customer's tier.
const orders = [
  { name: 'Customer', fields: [{ name: 'tier', typeRef: { name: 'string' } }] },
  {
    name: 'Order',
    fields: [
      { name: 'customer', typeRef: { name: 'Customer' }, relation: { type: 'Customer' } },
      { name: 'shipping', typeRef: { name: 'number' } },
      { name: 'total', typeRef: { name: 'number' } },
      { name: 'goods', typeRef: { name: 'number' } },
    ],
    behaviors: [{
      name: 'Formulas',
      config: {
        permission: 'orders.compute',
        sets: {
          amounts: { schema: 'Line', link: 'order', fold: 'sum', field: 'amount' },
          wares: { schema: 'Line', link: 'order', where: { kind: 'goods' }, fields: ['amount'] },
        },
        fields: {
          total: { from: ['amounts', 'shipping', 'customer.tier'], source: '(row) => (row.amounts ?? 0) + (row["customer.tier"] === "gold" ? 0 : row.shipping ?? 0)' },
          goods: { from: ['wares'], source: '({ wares }) => wares.reduce((sum, line) => sum + line.amount, 0)' },
        },
      },
    }],
  },
  {
    name: 'Line',
    fields: [
      { name: 'order', typeRef: { name: 'Order' }, relation: { type: 'Order' } },
      { name: 'kind', typeRef: { name: 'string' } },
      { name: 'amount', typeRef: { name: 'number' } },
    ],
  },
];

test('a write of a line settles its order, and a write of its customer shows at the next read', async () => {
  const dev = await openDev(':memory:', { clock: () => 1_000_000, formulas: evaluator });
  for (const document of orders) {
    await dev.request(alice, { kind: 'define', document });
    await dev.request(alice, { kind: 'publish', type: document.name });
  }
  const customer = await dev.request(alice, { kind: 'create', type: 'Customer', data: { tier: 'basic' } });
  const created = await dev.request(alice, { kind: 'create', type: 'Order', data: { customerId: customer.id, shipping: 5 } });
  const id = String(created.id);
  expect([created.total, created.goods, created.formulasHasStale]).toEqual([5, 0, false]);
  // The order hears each line's write when the host runs its queue, after
  // the request, and is settled in the transaction that made it stale.
  const line = await dev.request(alice, { kind: 'create', type: 'Line', data: { orderId: id, kind: 'goods', amount: 10 } });
  await dev.request(alice, { kind: 'create', type: 'Line', data: { orderId: id, kind: 'fee', amount: 3 } });
  const read = async () => {
    const order = await dev.request(alice, { kind: 'get', type: 'Order', id });
    return [order.total, order.goods, order.formulasHasStale, order.formulasStale];
  };
  expect(await read()).toEqual([18, 10, false, []]);
  await dev.request(alice, { kind: 'update', type: 'Line', id: String(line.id), patch: { amount: 20 } });
  expect(await read()).toEqual([28, 20, false, []]);
  // No order hears its customer: the read shows total stale, and a
  // recalculation of the table settles it.
  await dev.request(alice, { kind: 'update', type: 'Customer', id: String(customer.id), patch: { tier: 'gold' } });
  expect(await read()).toEqual([28, 20, false, ['total']]);
  expect(await dev.recalculate('Order')).toEqual({ rows: 1, settled: 1, failed: 0 });
  expect(await read()).toEqual([23, 20, false, []]);
});
