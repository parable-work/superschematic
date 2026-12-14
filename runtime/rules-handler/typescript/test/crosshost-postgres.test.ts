// A Postgres schema one host wrote, the other reads (D117, #590):
// superschematic-dev, the Rust host (runtime/engine/rust/rules-dev, its
// server and postgres features, PgStore), serves a schema this host then
// opens with ./postgres, and this host writes a schema superschematic-dev
// then serves, as test/crosshost.test.ts does with SQLite files. Each reads
// the other's rows, versions, sub-table rows, deadlines and shared tables'
// rows, answers as the writer answered, and writes on. Both schemas hold
// the same tables, column for column.
//
// It runs on SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, each host's schema its
// own, dropped after, with the binary test/support.ts's devBinary builds;
// without either the tests say so and pass.
import { afterAll, beforeAll, expect, test } from 'bun:test';
import type { AsyncDev, Caller } from '../dist/index.js';
import { connectPostgres, openDev, PostgresStore, type PostgresConnection } from '../dist/postgres.js';
import { devBinary, over, postgresUrl, schemaName, serving } from './support.ts';

let bin: string | undefined;
let admin: PostgresConnection | undefined;
const fromRust = schemaName('from_rust');
const fromTypescript = schemaName('from_ts');
beforeAll(async () => {
  if (postgresUrl === undefined) {
    console.warn('SUPERSCHEMATIC_RULES_TEST_DATABASE_URL is not set, so no Postgres schema is read across hosts');
    return;
  }
  bin = devBinary();
  admin = await connectPostgres(postgresUrl);
}, 1_200_000);
afterAll(async () => {
  if (admin === undefined) return;
  await admin.query(`DROP SCHEMA IF EXISTS "${fromRust}" CASCADE; DROP SCHEMA IF EXISTS "${fromTypescript}" CASCADE`);
  await admin.end?.();
});

const ready = () => bin !== undefined && admin !== undefined;
const rustOver = (schema: string) => serving(bin!, ['--postgres', postgresUrl!, '--schema', schema]);

const HOUR = 3_600_000;
const task = {
  name: 'Task',
  behaviors: [
    { name: 'Workflow', field: 'status', config: { states: ['todo', 'doing', 'done'], transitions: [{ from: 'todo', to: 'doing' }, { from: 'doing', to: 'done' }] } },
    { name: 'Timers', config: { deadlines: { nudge: { start: { create: true }, afterMs: 24 * HOUR, then: { transition: 'doing' } } } } },
  ],
  fields: [
    { name: 'id', typeRef: { name: 'string' }, key: true },
    { name: 'title', typeRef: { name: 'string' }, required: true },
    { name: 'points', typeRef: { name: 'Generic.Int64' } },
  ],
};
const invoice = {
  name: 'Invoice',
  behaviors: [{ name: 'Numbering', field: 'number', config: { format: 'INV-{seq:2}' } }],
  fields: [
    { name: 'id', typeRef: { name: 'string' }, key: true },
    { name: 'title', typeRef: { name: 'string' } },
  ],
};
const alice: Caller = { subject: 'alice', permissions: ['orders'] };

/** A schema's tables and indexes, column for column, as the catalog keeps them. */
async function tables(schema: string): Promise<unknown> {
  const columns = await admin!.query(
    `SELECT table_name, column_name, data_type, is_nullable, column_default IS NOT NULL AS defaulted, ordinal_position
       FROM information_schema.columns WHERE table_schema = $1 ORDER BY table_name, ordinal_position`,
    [schema],
  );
  const indexes = await admin!.query('SELECT tablename, indexname, indexdef FROM pg_indexes WHERE schemaname = $1 ORDER BY indexname', [schema]);
  return {
    columns: columns.rows,
    indexes: indexes.rows.map(row => ({ ...row, indexdef: String(row.indexdef).replaceAll(`${schema}.`, 'S.') })),
  };
}

async function close(dev: AsyncDev): Promise<void> {
  await (dev.store as PostgresStore).close();
}

test('a schema superschematic-dev wrote is read and written on by this host', async () => {
  if (!ready()) return;
  const rust = await rustOver(fromRust);
  let written: { tasks: unknown; invoices: unknown; t1: unknown };
  try {
    await over(rust.url, 'POST', '/schemas', task);
    await over(rust.url, 'POST', '/schemas/Task/publish');
    await over(rust.url, 'POST', '/schemas', invoice);
    await over(rust.url, 'POST', '/schemas/Invoice/publish');
    await over(rust.url, 'POST', '/schemas/Task/instances', '{"data": {"id": "t1", "title": "Write", "points": 9007199254740993}}');
    await over(rust.url, 'POST', '/schemas/Task/instances', { data: { id: 't2', title: 'Ship', points: 2 } });
    await over(rust.url, 'POST', '/schemas/Task/instances/t1/operations/transition', { to: 'doing' });
    await over(rust.url, 'POST', '/schemas/Invoice/instances', { data: { id: 'i1', title: 'a' } });
    written = {
      tasks: await over(rust.url, 'GET', '/schemas/Task/instances'),
      invoices: await over(rust.url, 'GET', '/schemas/Invoice/instances'),
      t1: await over(rust.url, 'GET', '/schemas/Task/instances/t1'),
    };
  } finally {
    await rust.stop();
  }
  const dev = await openDev(postgresUrl!, { schema: fromRust, drain: 'whenAsked' });
  try {
    expect(await dev.request(alice, { kind: 'list', type: 'Task' })).toEqual(written.tasks as never);
    expect(await dev.request(alice, { kind: 'list', type: 'Invoice' })).toEqual(written.invoices as never);
    expect(await dev.request(alice, { kind: 'get', type: 'Task', id: 't1' })).toEqual(written.t1 as never);
    expect((await dev.request(alice, { kind: 'describe', type: 'Task' })).version).toBe(1);
    // A value wider than a double reaches the handler as the schema holds it.
    const store = dev.store as PostgresStore;
    expect(((await store.read({ kind: 'row', type: 'Task', id: 't1' })) as { text: string }).text).toContain('"points":9007199254740993');
    // Its sub-table rows, deadlines and shared table's count are this host's to move on.
    expect((await store.armed('Task', 't2')).map(armed => armed.name)).toEqual(['nudge']);
    const moved = await dev.request(alice, { kind: 'operation', type: 'Task', id: 't2', use: 'status', operation: 'transition', params: { to: 'doing' } });
    expect(moved).toEqual({ from: 'todo', to: 'doing' });
    const second = await dev.request(alice, { kind: 'create', type: 'Invoice', data: { id: 'i2', title: 'b' } });
    expect(second.number).toBe('INV-02');
  } finally {
    await close(dev);
  }
});

test('a schema this host wrote is read and written on by superschematic-dev, with the same tables', async () => {
  if (!ready()) return;
  const dev = await openDev(postgresUrl!, { schema: fromTypescript });
  let written: { tasks: unknown; invoices: unknown };
  try {
    await dev.request(alice, { kind: 'define', document: task });
    await dev.request(alice, { kind: 'publish', type: 'Task' });
    await dev.request(alice, { kind: 'define', document: invoice });
    await dev.request(alice, { kind: 'publish', type: 'Invoice' });
    await dev.request(alice, { kind: 'create', type: 'Task', data: { id: 't1', title: 'Write', points: 3 } });
    await dev.request(alice, { kind: 'create', type: 'Task', data: { id: 't2', title: 'Ship', points: 2 } });
    await dev.request(alice, { kind: 'operation', type: 'Task', id: 't1', use: '', operation: 'transition', params: { to: 'doing' } });
    await dev.request(alice, { kind: 'create', type: 'Invoice', data: { id: 'i1', title: 'a' } });
    written = {
      tasks: await dev.request(alice, { kind: 'list', type: 'Task' }),
      invoices: await dev.request(alice, { kind: 'list', type: 'Invoice' }),
    };
  } finally {
    await close(dev);
  }
  const rust = await rustOver(fromTypescript);
  try {
    expect(await over(rust.url, 'GET', '/schemas/Task/instances')).toEqual(written.tasks);
    expect(await over(rust.url, 'GET', '/schemas/Invoice/instances')).toEqual(written.invoices);
    expect((await over(rust.url, 'GET', '/schemas/Task/describe')).version).toBe(1);
    expect(await over(rust.url, 'POST', '/schemas/Task/instances/t1/operations/transition', { to: 'done' })).toEqual({ from: 'doing', to: 'done' });
    expect((await over(rust.url, 'POST', '/schemas/Invoice/instances', { data: { id: 'i2', title: 'b' } })).number).toBe('INV-02');
    expect((await over(rust.url, 'GET', '/schemas/Task/instances/t2')).timersDeadlines.nudge.fired).toBe(false);
  } finally {
    await rust.stop();
  }
  const rustTables = (await tables(fromRust)) as { columns: unknown[]; indexes: unknown[] };
  // dev_meta's 2 columns, the 7 fixed tables' and Timers's sub-table's.
  expect(rustTables.columns.length).toBeGreaterThan(40);
  expect(await tables(fromTypescript)).toEqual(rustTables);
});
