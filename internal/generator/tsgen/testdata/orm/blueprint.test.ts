// fixture-blueprint-db's tables end to end (D149): a Batch whose create
// stamps Job children with Constants, Dependencies, copyFields, and a
// conditional `when` step. Runs the generated SQLite ORM (orm-sqlite.ts) on
// bun:sqlite (always) and the generated Postgres ORM (orm.ts) when
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is set.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { createOrm as createPostgresOrm, type FixtureBlueprintDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, database, dsn } from './harness';

interface Tables {
  readonly dialect: string;
  readonly orm: FixtureBlueprintDbOrm;
  close(): Promise<void>;
}

async function sqliteTables(): Promise<Tables> {
  const dir = mkdtempSync(join(tmpdir(), 'blueprint-db-'));
  const file = join(dir, 'blueprint.db');
  const ddl = new Database(file, { create: true });
  ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
  ddl.close();
  const db: SqliteDatabase = openSqlite(file);
  const orm = createSqliteOrm(db, alice) as unknown as FixtureBlueprintDbOrm;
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
  const db = await database('ts_orm_blueprint');
  const orm = createPostgresOrm(db.pool, alice);
  return {
    dialect: 'Postgres',
    orm,
    close: () => db.drop(),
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

    test(`creating a batch without audit stamps three jobs with transitive dependencies and copied topic, on ${dialect.name}`, async () => {
      const batch = await t.orm.batch.createOne({ title: 'Nightly', topic: 'billing' } as never);
      const { rows: jobs } = await t.orm.job.findMany({ batchId: { eq: batch.id } } as never);
      const byStep = new Map(jobs.map(job => [job.step!, job]));
      expect([...byStep.keys()].sort()).toEqual(['fetch', 'index', 'report']);
      for (const job of jobs) {
        expect(job.topic).toBe('billing');
      }
      const fetchJob = byStep.get('fetch')!;
      const indexJob = byStep.get('index')!;
      const reportJob = byStep.get('report')!;

      // Constants forbids changing copied topic.
      await expect(t.orm.job.updateOne(fetchJob.id, { topic: 'other' } as never)).rejects.toThrow();

      // Dependencies blocks index while fetch is queued, and report points at index.
      await expect(t.orm.job.status.transition(indexJob.id, { to: 'running' })).rejects.toThrow();
      const reportBlockers = await t.orm.job.dependencies.listBlockers(reportJob.id, {});
      expect(reportBlockers.items.map(item => item.id)).toEqual([indexJob.id]);

      // Advance fetch -> index -> report in order.
      for (const step of [fetchJob, indexJob, reportJob]) {
        await t.orm.job.status.transition(step.id, { to: 'running' });
        await t.orm.job.status.transition(step.id, { to: 'done' });
      }
      expect(await t.orm.batch.status.transition(batch.id, { to: 'done' })).toEqual({ from: 'running', to: 'done' });
    });

    test(`creating a batch with the audit flag stamps all four jobs, on ${dialect.name}`, async () => {
      const batch = await t.orm.batch.createOne({ title: 'Audited', topic: 'security', flags: ['audit'] } as never);
      const { rows: jobs } = await t.orm.job.findMany({ batchId: { eq: batch.id } } as never);
      const byStep = new Map(jobs.map(job => [job.step!, job]));
      expect([...byStep.keys()].sort()).toEqual(['audit', 'fetch', 'index', 'report']);
      const reportBlockers = await t.orm.job.dependencies.listBlockers(byStep.get('report')!.id, {});
      expect(reportBlockers.items.map(item => item.id)).toEqual([byStep.get('audit')!.id]);
    });
  });
}
