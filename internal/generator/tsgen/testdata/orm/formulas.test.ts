// fixture-formulas-db's Line end to end (#1314): subtotal, total and halved
// give their source, total reading subtotal and written in TypeScript, and
// discount names its function. TestFormulasServerRepositoriesSettleSources
// generates the package with both dialects' repositories, type-checks it,
// applies the generated DDL and runs these cases on each: on bun:sqlite the
// SQLite create.sql D27 plans and ./orm-sqlite's repositories, on Postgres
// the generated create.sql and ./orm's. The repositories are opened with
// the formula evaluator, as a generated server's wiring opens them, so the
// generator's layout, its DDL and the HTTP runtime's settling are held to
// one another: a write that leaves a row stale answers with the values its
// sources compute, in its own transaction; a source that throws records
// the field's error and the write stands; and a field that names its
// function is left to the implementation.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { stripTypeScriptTypes, type FormulaRunner } from '@superschematic/http-runtime/formulas';
import { openSqlite } from '@superschematic/http-runtime/sqlite';
import { createOrm, type FixtureFormulasDbOrm, type LineRow } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { openFormulaEvaluator } from './formulas.evaluator';
import { alice, database, dsn } from './harness';

/** What a case runs through: the generated repositories of a dialect over a database of the test's own. */
interface Tables {
  /** The repositories opened with the evaluator. */
  readonly orm: FixtureFormulasDbOrm;
  /** The repositories opened with none, as an implementation that settles by hand would. */
  readonly plain: FixtureFormulasDbOrm;
  close(): Promise<void>;
}

/** The evaluator, counting the sources it runs. */
const runs = { calls: 0 };
let evaluator: FormulaRunner & { close?(): void };
let counted: FormulaRunner;

beforeAll(async () => {
  evaluator = await openFormulaEvaluator({ stripTypes: stripTypeScriptTypes });
  counted = {
    evaluate(source, inputs) {
      runs.calls++;
      return evaluator.evaluate(source, inputs);
    },
  };
});

afterAll(() => {
  evaluator?.close?.();
});

/** The tables on bun:sqlite: the generated SQLite DDL in a file of the test's own. */
async function sqliteTables(): Promise<Tables> {
  const dir = mkdtempSync(join(tmpdir(), 'formulas-db-'));
  const file = join(dir, 'formulas.db');
  const ddl = new Database(file, { create: true });
  ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
  ddl.close();
  const db = openSqlite(file);
  return {
    orm: createSqliteOrm(db, { user: alice, formulas: counted }),
    plain: createSqliteOrm(db, alice),
    async close() {
      db.close();
      rmSync(dir, { recursive: true, force: true });
    },
  };
}

/** The tables on Postgres: the generated create.sql in a schema of the test's own. */
async function postgresTables(): Promise<Tables> {
  const db = await database('ts_orm_formulas');
  return {
    orm: createOrm(db.pool, { user: alice, formulas: counted, formulasCaller: { subject: 'lines/Formulas' } }),
    plain: createOrm(db.pool, alice),
    close: () => db.drop(),
  };
}

const dialects: { readonly name: string; readonly skip: boolean; readonly open: () => Promise<Tables> }[] = [
  { name: 'bun:sqlite', skip: false, open: sqliteTables },
  { name: 'Postgres', skip: dsn === '', open: postgresTables },
];

/** The repositories as a caller who holds the permission Line's Formulas config names, which alice, who writes the lines, does not. */
const host = (t: Tables): FixtureFormulasDbOrm => t.orm.withBehaviorCaller({ subject: alice, permissions: ['lines.compute'] });

/** A line's formula fields, and what its Formulas use holds of them. */
function computed(row: LineRow) {
  return { subtotal: row.subtotal, total: row.total, halved: row.halved, discount: row.discount, hasStale: row.formulasHasStale, hasError: row.formulasHasError };
}

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(dialect.name, () => {
    let t: Tables;

    beforeAll(async () => {
      t = await dialect.open();
    });

    afterAll(async () => {
      await t?.close();
    });

    test(`a create answers with the values its sources compute, total from the subtotal computed before it, and leaves the named function's field stale, on ${dialect.name}`, async () => {
      const row = await t.orm.line.createOne({ label: 'tea', quantity: 2, unitPrice: 10, taxRate: 0.5 });
      // discount's function is named: the row stays stale for it alone.
      expect(computed(row)).toEqual({ subtotal: 20, total: 30, halved: 1, discount: null, hasStale: true, hasError: false });
      expect(computed((await t.orm.line.getOne(row.id))!)).toEqual(computed(row));
      const pending = (await host(t).line.formulas.pending(row.id, {})) as { items: { field: string; function?: string }[] };
      expect(pending.items.map(item => [item.field, item.function])).toEqual([['discount', 'lines.discount']]);
    });

    test(`an update answers with the values computed again, and one that moves no input calls no source, on ${dialect.name}`, async () => {
      const row = await t.orm.line.createOne({ label: 'tea', quantity: 2, unitPrice: 10 });
      expect(computed(row)).toMatchObject({ subtotal: 20, total: 20, halved: 1 });
      const updated = await t.orm.line.updateOne(row.id, { quantity: 3, taxRate: 0.5 });
      expect(computed(updated)).toMatchObject({ subtotal: 30, total: 45, halved: 1.5 });
      const before = runs.calls;
      const renamed = await t.orm.line.updateOne(row.id, { label: 'green tea' });
      expect(runs.calls).toBe(before);
      expect(computed(renamed)).toMatchObject({ subtotal: 30, total: 45, halved: 1.5 });
    });

    test(`a source that throws records the field's error and the write stands, the other fields computed, on ${dialect.name}`, async () => {
      const row = await t.orm.line.createOne({ label: 'bulk', quantity: 200, unitPrice: 1 });
      expect(computed(row)).toEqual({ subtotal: 200, total: 200, halved: null, discount: null, hasStale: true, hasError: true });
      const settled = row.formulasSettled as Record<string, { error?: { message?: string } }>;
      expect(settled['halved']?.error?.message).toContain('too many');
      // The input moves back under the bound: the field takes its value, and the error goes.
      const fewer = await t.orm.line.updateOne(row.id, { quantity: 50 });
      expect(computed(fewer)).toMatchObject({ subtotal: 50, total: 50, halved: 25, hasError: false });
    });

    test(`repositories opened with no evaluator leave the row stale, and the next write through ones with it settles the row, on ${dialect.name}`, async () => {
      const row = await t.plain.line.createOne({ label: 'by hand', quantity: 4, unitPrice: 5 });
      expect(computed(row)).toEqual({ subtotal: null, total: null, halved: null, discount: null, hasStale: true, hasError: false });
      const written = await t.orm.line.updateOne(row.id, { label: 'by the server' });
      expect(computed(written)).toMatchObject({ subtotal: 20, total: 20, halved: 2 });
    });

    test(`a write and its settle are one transaction's: a rollback leaves neither, on ${dialect.name}`, async () => {
      const row = await t.orm.line.createOne({ label: 'kept', quantity: 2, unitPrice: 10 });
      let inside: ReturnType<typeof computed> | undefined;
      await expect(
        t.orm.transaction(async tx => {
          inside = computed(await tx.line.updateOne(row.id, { quantity: 6 }));
          throw new Error('undo');
        })
      ).rejects.toThrow('undo');
      expect(inside).toMatchObject({ subtotal: 60, total: 60, halved: 3 });
      expect(computed((await t.orm.line.getOne(row.id))!)).toMatchObject({ subtotal: 20, total: 20, halved: 1 });
    });

    test(`recompute gives an overridden field back, and the operation's own unit computes it, on ${dialect.name}`, async () => {
      const row = await t.orm.line.createOne({ label: 'override', quantity: 8, unitPrice: 1 });
      // halved is overridable: the caller's value stands over its source.
      expect((await t.orm.line.updateOne(row.id, { halved: 9 })).halved).toBe(9);
      await host(t).line.formulas.recompute(row.id, { fields: ['halved'] });
      expect((await t.orm.line.getOne(row.id))!.halved).toBe(4);
    });
  });
}
