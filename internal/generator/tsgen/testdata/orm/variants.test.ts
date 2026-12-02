// fixture-variant-field-db's Step repository end to end (D149): verifies
// createOne, getOne (full and field-selected), findMany, and updateOne round-trip
// every variant arm (verify, review, note) and that a note with a result is
// refused by validateStep and by the column's CHECK constraint (ck_step_result).
// Runs the generated SQLite ORM (orm-sqlite.ts) on bun:sqlite (always) and the
// generated Postgres ORM (orm.ts) when SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL
// is set.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { createOrm as createPostgresOrm, type FixtureVariantFieldDbOrm, type StepRow } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { StepKind, Verdict, type Step } from './types';
import { validateStep } from './validators';
import { database, dsn } from './harness';

interface Tables {
  readonly dialect: string;
  readonly orm: FixtureVariantFieldDbOrm;
  close(): Promise<void>;
}

async function sqliteTables(): Promise<Tables> {
  const dir = mkdtempSync(join(tmpdir(), 'variant-field-db-'));
  const file = join(dir, 'variant.db');
  const ddl = new Database(file, { create: true });
  ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
  ddl.close();
  const db: SqliteDatabase = openSqlite(file);
  const orm = createSqliteOrm(db) as unknown as FixtureVariantFieldDbOrm;
  return {
    dialect: 'bun:sqlite',
    orm,
    async close() {
      db.close();
      rmSync(dir, { recursive: true, force: true });
    },
  };
}

async function postgresTables(): Promise<Tables> {
  const db = await database('ts_orm_variant_field');
  const orm = createPostgresOrm(db.pool);
  return {
    dialect: 'Postgres',
    orm,
    close: () => db.drop(),
  };
}

function asStep(row: StepRow): Step {
  return {
    id: row.id,
    title: row.title,
    kind: row.kind,
    ...(row.result != null ? { result: row.result } : {}),
  };
}

const dialects: { readonly name: string; readonly skip: boolean; readonly open: () => Promise<Tables> }[] = [
  { name: 'bun:sqlite', skip: false, open: sqliteTables },
  { name: 'Postgres', skip: dsn === '', open: postgresTables },
];

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(dialect.name, () => {
    let t: Tables;

    beforeAll(async () => {
      t = await dialect.open();
    });

    afterAll(async () => {
      await t?.close();
    });

    test(`steps round-trip verify, review, and note variant arms, on ${dialect.name}`, async () => {
      const verify = await t.orm.step.createOne({
        title: 'lint',
        kind: StepKind.Verify,
        result: { passed: true, checks: [{ name: 'fmt', ok: true }] },
      });
      const review = await t.orm.step.createOne({
        title: 'read',
        kind: StepKind.Review,
        result: { verdict: Verdict.Approved, notes: 'fine' },
      });
      const note = await t.orm.step.createOne({
        title: 'aside',
        kind: StepKind.Note,
      });

      const check = (row: StepRow) => {
        expect(validateStep(asStep(row))).toBe(true);
        if (row.kind === StepKind.Verify) {
          expect(row.result).toEqual({ passed: true, checks: [{ name: 'fmt', ok: true }] });
        } else if (row.kind === StepKind.Review) {
          expect(row.result).toEqual({ verdict: Verdict.Approved, notes: 'fine' });
        } else {
          expect(row.result).toBeNull();
        }
      };

      for (const created of [verify, review, note]) {
        const fetched = await t.orm.step.getOne(created.id);
        expect(fetched).toEqual(created);
        check(fetched);

        const projected = await t.orm.step.getOne(created.id, { fields: { id: true, kind: true, result: true } });
        expect(projected.kind).toBe(created.kind);
        expect(projected.result).toEqual(created.result);
      }

      const listed = await t.orm.step.findMany(undefined, { orderBy: [{ field: 'title', direction: 'asc' }] });
      expect(listed.rows.map(row => row.title)).toEqual(['aside', 'lint', 'read']);
      for (const row of listed.rows) {
        check(row);
      }

      // Transition a verify step into a note with NULL result.
      const cleared = await t.orm.step.updateOne(verify.id, { kind: StepKind.Note, result: null });
      expect(cleared.kind).toBe(StepKind.Note);
      expect(cleared.result).toBeNull();
      expect(validateStep(asStep(cleared))).toBe(true);
    });

    test(`a note with a result is refused by validation and by ck_step_result, on ${dialect.name}`, async () => {
      const checked = validateStep({ title: 'stray', kind: StepKind.Note, result: { passed: true } } as Step);
      expect(checked).not.toBe(true);
      expect(JSON.stringify(checked)).toContain('"variant"');

      await expect(
        t.orm.step.createOne({
          title: 'stray',
          kind: StepKind.Note,
          result: { passed: true },
        }),
      ).rejects.toThrow();
    });
  });
}
