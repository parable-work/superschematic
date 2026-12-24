import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { RulesRefusal, execute, readRow, runCreate, runOperation, runUpdate, type CoreAnswered, type CoreCaller, type CoreChangeSet, type CoreCommand, type RulesHost, type RulesLayout, type RulesResult } from './rules';
import { computeFormulas, pendingFormulas, settleFormulas, settlingCaller, staleFormulaRows, hasFormulaSources, type FormulaRunner, type PendingFormula } from './rules-formulas';
import { bumpVersion, columnTypes, core, postgresDatabase, rulesCore, rulesDsn, sqliteDatabase, type TestDatabase } from './rules.testing';

// What a host with a formula evaluator does for Formulas (#1314), as the
// adapter does it: the module's own parts over values written by hand, and
// then a command through execute on the real core, over a real database of
// each dialect, bun:sqlite and Postgres. Line's subtotal, total and halved
// give their sources, total after subtotal and halved overridable, and its
// discount names its function. The evaluator here is the test's own, which
// calls a source as JavaScript: the sandbox is @superschematic/formulas' to
// test. The Postgres cases are skipped without
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL.

const SUBTOTAL = '({ quantity, unitPrice }) => quantity * unitPrice';
const TOTAL = '({ subtotal, taxRate }) => subtotal * (1 + (taxRate ?? 0))';
const HALVED = '({ quantity }) => { if (quantity > 100) throw new Error("too many"); return quantity / 2; }';

const config = {
  permission: 'lines.compute',
  fields: {
    total: { from: ['subtotal', 'taxRate'], source: TOTAL },
    subtotal: { from: ['quantity', 'unitPrice'], source: SUBTOTAL },
    halved: { from: ['quantity'], source: HALVED, overridable: true },
    discount: { from: ['subtotal'], function: 'lines.discount' },
  },
};

const number = (field: string, column = field) => ({ field, column, type: 'number' });

const layout: RulesLayout = {
  types: {
    Line: {
      type: 'Line',
      table: 'line',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      own: [{ field: 'label', column: 'label', type: 'string' }, number('quantity'), number('unitPrice', 'unit_price'), number('taxRate', 'tax_rate'), number('subtotal'), number('total'), number('halved'), number('discount')],
      uses: [
        {
          id: 'Formulas',
          behavior: 'Formulas',
          member: 'formulas',
          fields: [
            { name: 'settled', field: 'formulasSettled', column: 'formulas_settled', type: 'Generic.JSON' },
            { name: 'hasStale', field: 'formulasHasStale', column: 'formulas_has_stale', type: 'boolean' },
            { name: 'hasError', field: 'formulasHasError', column: 'formulas_has_error', type: 'boolean' },
          ],
          operations: [
            { name: 'pending', writes: false },
            { name: 'settle', writes: true },
            { name: 'recompute', writes: true },
          ],
        },
      ],
      spec: {
        name: 'Line',
        uses: [{ behavior: 'Formulas', config, anchor: 'type' }],
        fields: ['quantity', 'unitPrice', 'taxRate', 'subtotal', 'total', 'halved', 'discount'].map(name => ({ name, type: 'number' })),
      },
    },
    // A table whose formulas all name their functions: its implementation's
    // to settle, and nothing of the host's.
    Named: {
      type: 'Named',
      table: 'named',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      own: [number('a'), number('b')],
      uses: [{ id: 'Formulas', behavior: 'Formulas', fields: [], operations: [] }],
      spec: { name: 'Named', uses: [{ behavior: 'Formulas', config: { permission: 'named.compute', fields: { b: { from: ['a'], function: 'named.b' } } }, anchor: 'type' }] },
    },
  },
};

/** An evaluator that calls a source as JavaScript, and counts its calls. */
function evaluator(): FormulaRunner & { calls: number } {
  return {
    calls: 0,
    evaluate(source, inputs) {
      this.calls++;
      try {
        return { ok: true, value: (0, eval)(`(${source})`)(inputs) };
      } catch (error) {
        return { ok: false, error: { class: 'threw', message: error instanceof Error ? error.message : String(error) } };
      }
    },
  };
}

const item = (field: string, more: Partial<PendingFormula>): PendingFormula => ({ field, inputs: {}, awaits: [], failed: [], ...more });

describe('the values of a row\'s pending items', () => {
  test('a chain is computed in the order listed, each value read by the field that awaits it', () => {
    const computed = computeFormulas(evaluator(), [
      item('subtotal', { source: SUBTOTAL, inputs: { quantity: 2, unitPrice: 10 } }),
      // subtotal's input is the value it held before: the one computed here is read in its place.
      item('total', { source: TOTAL, inputs: { subtotal: 1, taxRate: 0.5 }, awaits: ['subtotal'] }),
    ]);
    expect(computed).toEqual({ values: { subtotal: 20, total: 30 }, errors: {} });
  });

  test('a named function is left to the implementation, and so is a field that awaits it', () => {
    const runs = evaluator();
    const computed = computeFormulas(runs, [
      item('discount', { function: 'lines.discount', inputs: { subtotal: 20 } }),
      item('net', { source: '({ discount }) => discount', inputs: {}, awaits: ['discount'] }),
    ]);
    expect(computed).toBeUndefined();
    expect(runs.calls).toBe(0);
  });

  test('a source that throws gives the field its error, and a source that gives nothing gives null', () => {
    const computed = computeFormulas(evaluator(), [
      item('halved', { source: HALVED, inputs: { quantity: 200 } }),
      item('none', { source: '() => undefined' }),
    ]);
    expect(computed).toEqual({ values: { none: null }, errors: { halved: { class: 'threw', message: 'too many' } } });
  });

  test('a field with a failed input is the core\'s to fail: a settle is owed with nothing given, and an awaited null is no input', () => {
    expect(computeFormulas(evaluator(), [item('total', { source: TOTAL, inputs: { taxRate: 0 }, failed: ['subtotal'] })])).toEqual({ values: {}, errors: {} });
    const seen: unknown[] = [];
    const recording: FormulaRunner = {
      evaluate(_source, inputs) {
        seen.push(inputs);
        return { ok: true, value: null };
      },
    };
    computeFormulas(recording, [item('subtotal', { source: 'x' }), item('total', { source: 'y', inputs: { subtotal: 4, taxRate: 0 }, awaits: ['subtotal'] })]);
    expect(seen).toEqual([{}, { taxRate: 0 }]);
  });

  test('an answer of pending is read, and anything else is none', () => {
    expect(pendingFormulas({ basis: 'b', items: [] })).toEqual({ basis: 'b', items: [] });
    expect(pendingFormulas({ items: [] })).toBeUndefined();
    expect(pendingFormulas(null)).toBeUndefined();
  });
});

describe('the rows a change set left stale', () => {
  const changes = (rows: CoreChangeSet['rows']): CoreChangeSet => ({ rows, subRows: [], events: [], deadlines: [], result: null }) as CoreChangeSet;
  const read = (key: string, hasStale: boolean): CoreAnswered => ({ request: { kind: 'row', type: 'Line', key }, answer: { row: { version: 1, own: {}, owned: { Formulas: { hasStale } } } } }) as CoreAnswered;

  test('a create and an update that set hasStale, the command\'s key for a write that names none', () => {
    const rows = staleFormulaRows(
      layout,
      { type: 'Line', key: 'l1' },
      changes([
        { kind: 'create', type: 'Line', key: null, own: {}, owned: { Formulas: { hasStale: true } } },
        { kind: 'update', type: 'Line', key: 'l2', expectedVersion: 1, own: {}, owned: { Formulas: { hasStale: true } } },
        { kind: 'update', type: 'Line', key: 'l3', expectedVersion: 1, own: {}, owned: { Formulas: { hasStale: false } } },
        { kind: 'delete', type: 'Line', key: 'l4', expectedVersion: 1 },
      ] as CoreChangeSet['rows']),
      []
    );
    expect(rows).toEqual([
      { type: 'Line', key: 'l1' },
      { type: 'Line', key: 'l2' },
    ]);
  });

  test('an update that sets no hasStale is judged by the row the core read: stale before is stale still', () => {
    const update = changes([
      { kind: 'update', type: 'Line', key: 'l1', expectedVersion: 1, own: { label: 'a' }, owned: {} },
      { kind: 'update', type: 'Line', key: 'l2', expectedVersion: 1, own: { label: 'b' }, owned: {} },
    ] as CoreChangeSet['rows']);
    expect(staleFormulaRows(layout, { type: 'Line', key: 'l1' }, update, [read('l1', true), read('l2', false)])).toEqual([{ type: 'Line', key: 'l1' }]);
    // A restored row is judged as an updated one is (#1360).
    const restored = changes([
      { kind: 'restore', type: 'Line', key: 'l1', expectedVersion: 1, own: {}, owned: {} },
      { kind: 'restore', type: 'Line', key: 'l2', expectedVersion: 1, own: { quantity: 2 }, owned: { Formulas: { hasStale: true } } },
      { kind: 'restore', type: 'Line', key: 'l3', expectedVersion: 1, own: {}, owned: {} },
    ] as CoreChangeSet['rows']);
    expect(staleFormulaRows(layout, { type: 'Line', key: 'l1' }, restored, [read('l1', true), read('l3', false)])).toEqual([
      { type: 'Line', key: 'l1' },
      { type: 'Line', key: 'l2' },
    ]);
  });

  test('a later write of the row that settles it takes it off, and a table with no source is never listed', () => {
    const rows = staleFormulaRows(
      layout,
      { type: 'Line', key: 'l1' },
      changes([
        { kind: 'update', type: 'Line', key: 'l1', expectedVersion: 1, own: {}, owned: { Formulas: { hasStale: true } } },
        { kind: 'update', type: 'Line', key: 'l1', expectedVersion: 2, own: {}, owned: { Formulas: { hasStale: false } } },
        { kind: 'create', type: 'Named', key: 'n1', own: {}, owned: { Formulas: { hasStale: true } } },
      ] as CoreChangeSet['rows']),
      []
    );
    expect(rows).toEqual([]);
    expect(hasFormulaSources(layout.types['Line']!)).toBe(true);
    expect(hasFormulaSources(layout.types['Named']!)).toBe(false);
  });

  test('the settling caller holds the permission the table\'s config names beside its own', () => {
    expect(settlingCaller({ subject: 'api/Formulas', permissions: ['x'] }, layout.types['Line']!)).toEqual({ subject: 'api/Formulas', permissions: ['x', 'lines.compute'] });
    expect(settlingCaller({ subject: 'formulas' }, layout.types['Named']!)).toEqual({ subject: 'formulas', permissions: ['named.compute'] });
  });
});

describe('a settle through a run of the host\'s', () => {
  class Refused extends Error {}
  const settling = () => ({ evaluator: evaluator(), caller: { subject: 'formulas' } });
  const answer = (result: unknown): RulesResult => ({ changes: {} as CoreChangeSet, result, key: 'l1', attempts: 1 });
  const pending = { basis: 'b1', items: [item('subtotal', { source: SUBTOTAL, inputs: { quantity: 2, unitPrice: 3 } })] };

  test('pending and settle run as the settling caller at the command\'s time, the settle with the basis and the values', async () => {
    const ran: CoreCommand[] = [];
    const settled = await settleFormulas(
      settling(),
      layout,
      [{ type: 'Line', key: 'l1' }],
      1234,
      async (_type, command) => {
        ran.push(command);
        return answer(command.action.kind === 'operation' && command.action.operation === 'pending' ? pending : null);
      },
      error => error instanceof Refused
    );
    expect(settled).toEqual([{ type: 'Line', key: 'l1' }]);
    expect(ran).toEqual([
      { caller: { subject: 'formulas', permissions: ['lines.compute'] }, now: 1234, action: { kind: 'operation', key: 'l1', useId: 'Formulas', operation: 'pending', params: {} } },
      { caller: { subject: 'formulas', permissions: ['lines.compute'] }, now: 1234, action: { kind: 'operation', key: 'l1', useId: 'Formulas', operation: 'settle', params: { basis: 'b1', values: { subtotal: 6 }, errors: {} } } },
    ]);
  });

  test('a refused pending or settle leaves the row and goes on to the next; any other failure is thrown', async () => {
    const refuseSettleOf = (key: string) => async (_type: string, command: CoreCommand) => {
      if (command.action.kind === 'operation' && command.action.operation === 'settle' && command.action.key === key) throw new Refused('moved');
      return answer(pending);
    };
    const rows = [
      { type: 'Line', key: 'l1' },
      { type: 'Line', key: 'l2' },
    ];
    expect(await settleFormulas(settling(), layout, rows, 1, refuseSettleOf('l1'), error => error instanceof Refused)).toEqual([{ type: 'Line', key: 'l2' }]);
    await expect(
      settleFormulas(
        settling(),
        layout,
        rows,
        1,
        async () => {
          throw new Error('connection lost');
        },
        error => error instanceof Refused
      )
    ).rejects.toThrow('connection lost');
  });

  test('a row with nothing a source computes runs no settle', async () => {
    const ran: string[] = [];
    const settled = await settleFormulas(
      settling(),
      layout,
      [{ type: 'Line', key: 'l1' }],
      1,
      async (_type, command) => {
        ran.push(command.action.kind === 'operation' ? command.action.operation : command.action.kind);
        return answer({ basis: 'b', items: [item('discount', { function: 'lines.discount' })] });
      },
      () => false
    );
    expect(settled).toEqual([]);
    expect(ran).toEqual(['pending']);
  });
});

const alice: CoreCaller = { subject: 'alice', permissions: [] };
const host: CoreCaller = { subject: 'orders-api/Formulas' };

const dialects: { name: string; skip: boolean; open: () => Promise<TestDatabase> }[] = [
  { name: 'bun:sqlite', skip: rulesCore === undefined, open: async () => sqliteDatabase() },
  { name: 'Postgres', skip: rulesCore === undefined || rulesDsn === '', open: postgresDatabase },
];

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(`a command that leaves a formula stale on ${dialect.name}`, () => {
    let db: TestDatabase;
    let clock = Date.UTC(2026, 2, 1);
    let runs: ReturnType<typeof evaluator>;

    beforeAll(async () => {
      db = await dialect.open();
      const t = columnTypes(db.dialect);
      await db.exec(
        `CREATE TABLE line (id ${t.key}, label ${t.text}, quantity ${t.number}, unit_price ${t.number}, tax_rate ${t.number}, subtotal ${t.number}, total ${t.number}, halved ${t.number}, discount ${t.number}, formulas_settled ${t.json}, formulas_has_stale ${t.boolean}, formulas_has_error ${t.boolean}, _version ${t.version})`
      );
      for (const ddl of bumpVersion('line', db.dialect)) await db.exec(ddl);
    });
    afterAll(async () => db?.close());

    /** Runs fn in a transaction with a host that settles with the evaluator, or with none. */
    const inTransaction = <T>(fn: (host: RulesHost) => Promise<T>, settles = true): Promise<T> => {
      const now = (clock += 1000);
      runs = evaluator();
      return db.transaction(store => fn({ core: core(), layout, store, now: () => now, ...(settles ? { formulas: { evaluator: runs, caller: host } } : {}) }));
    };
    const line = async (id: string) => {
      const row = await inTransaction(h => readRow(h, 'Line', id), false);
      return { own: row?.own, hasStale: row?.owned?.['Formulas']?.['hasStale'], hasError: row?.owned?.['Formulas']?.['hasError'], settled: row?.owned?.['Formulas']?.['settled'] as Record<string, { error?: unknown }> | undefined };
    };

    test('a create settles its sources in its transaction, as the host and not the writer, and leaves a named function stale', async () => {
      // The row read before the transaction ends holds the values: the settle is the write's unit of work.
      const inside = await inTransaction(async h => {
        const key = await runCreate(h, 'Line', { label: 'a', quantity: 2, unitPrice: 10, taxRate: 0.5 }, alice, { id: 'l1' });
        return (await readRow(h, 'Line', key))?.own;
      });
      expect(inside).toMatchObject({ quantity: 2, subtotal: 20, total: 30, halved: 1 });
      const row = await line('l1');
      expect(row.own).toMatchObject({ subtotal: 20, total: 30, halved: 1 });
      expect(row.own?.['discount']).toBeUndefined();
      // discount names its function: the row is stale for it alone.
      expect(row.hasStale).toBe(true);
      expect(row.hasError).toBe(false);
      const stale = pendingFormulas(await inTransaction(h => runOperation(h, 'Line', 'l1', 'Formulas', 'pending', {}, { ...host, permissions: ['lines.compute'] }), false));
      expect(stale?.items.map(each => each.field)).toEqual(['discount']);
    });

    test('an update that moves an input settles the fields that read it, and one that moves none calls no source', async () => {
      await inTransaction(h => runUpdate(h, 'Line', 'l1', { quantity: 3 }, alice));
      expect((await line('l1')).own).toMatchObject({ quantity: 3, subtotal: 30, total: 45, halved: 1.5 });
      await inTransaction(h => runUpdate(h, 'Line', 'l1', { label: 'b' }, alice));
      expect(runs.calls).toBe(0);
      expect((await line('l1')).own).toMatchObject({ label: 'b', subtotal: 30, total: 45 });
    });

    test('a host with no evaluator settles nothing, and the next write on one that has it settles the row', async () => {
      await inTransaction(h => runCreate(h, 'Line', { label: 'c', quantity: 4, unitPrice: 5 }, alice, { id: 'l2' }), false);
      const before = await line('l2');
      expect(before.own?.['subtotal']).toBeUndefined();
      expect(before.hasStale).toBe(true);
      // An update that moves no input leaves hasStale as it was: the row is
      // known stale by the read the core made of it.
      await inTransaction(h => runUpdate(h, 'Line', 'l2', { label: 'd' }, alice));
      expect((await line('l2')).own).toMatchObject({ label: 'd', subtotal: 20, total: 20, halved: 2 });
    });

    test('a source that throws settles its field with the error, and the write stands with the other fields computed', async () => {
      await inTransaction(h => runCreate(h, 'Line', { label: 'e', quantity: 200, unitPrice: 1, taxRate: 0 }, alice, { id: 'l3' }));
      const row = await line('l3');
      expect(row.own).toMatchObject({ label: 'e', quantity: 200, subtotal: 200, total: 200 });
      expect(row.own?.['halved']).toBeUndefined();
      expect(row.hasError).toBe(true);
      expect(row.settled?.['halved']?.error).toMatchObject({ class: 'threw', message: 'too many' });
      // The input moves back under the bound: the field settles with its value and the error goes.
      await inTransaction(h => runUpdate(h, 'Line', 'l3', { quantity: 50 }, alice));
      const after = await line('l3');
      expect(after.own).toMatchObject({ halved: 25, subtotal: 50 });
      expect(after.hasError).toBe(false);
    });

    test('a settle the core refuses leaves the row stale, and the write stands', async () => {
      // An evaluator whose values the core refuses outright: a settle that
      // names a field that is no formula of the type.
      const now = (clock += 1000);
      const wrong: FormulaRunner = { evaluate: () => ({ ok: true, value: 1 }) };
      await db.transaction(async store => {
        const refusing: RulesHost = { core: core(), layout, store, now: () => now };
        // The write, then the settle by hand as the adapter runs it, with a basis that is not the row's.
        const key = await runCreate(refusing, 'Line', { label: 'f', quantity: 1, unitPrice: 1 }, alice, { id: 'l4' });
        const settled = await settleFormulas(
          { evaluator: wrong, caller: host },
          layout,
          [{ type: 'Line', key }],
          now,
          async (type, command, options) => {
            const moved = command.action.kind === 'operation' && command.action.operation === 'settle' ? { ...command, action: { ...command.action, params: { ...(command.action.params as object), basis: 'stale' } } } : command;
            return execute(refusing, type, moved, options);
          },
          error => error instanceof RulesRefusal
        );
        expect(settled).toEqual([]);
      });
      const row = await line('l4');
      expect(row.own).toMatchObject({ label: 'f', quantity: 1 });
      expect(row.own?.['subtotal']).toBeUndefined();
      expect(row.hasStale).toBe(true);
    });

    test('an operation that leaves the row stale settles it: an overridden field given back by recompute is computed at once', async () => {
      // halved is overridable: a caller's write of it stands over its source.
      await inTransaction(h => runUpdate(h, 'Line', 'l1', { halved: 9 }, alice));
      expect((await line('l1')).own).toMatchObject({ halved: 9, subtotal: 30 });
      await inTransaction(h => runOperation(h, 'Line', 'l1', 'Formulas', 'recompute', { fields: ['halved'] }, { ...alice, permissions: ['lines.compute'] }));
      expect(runs.calls).toBe(1);
      expect((await line('l1')).own).toMatchObject({ subtotal: 30, total: 45, halved: 1.5 });
    });
  });
}
