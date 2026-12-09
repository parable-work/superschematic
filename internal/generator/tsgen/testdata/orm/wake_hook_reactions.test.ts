// fixture-reactions-db's Project and Task through their generated
// repositories, its create.sql written with outputs.sql.behaviorWake
// (#1095): each write of a row is a message of the table's change queue,
// which Reactions' rules hear and the table's trigger writes. On Postgres
// the queue table's wake trigger lowers the queue's row of the database's
// wake table in the writer's transaction, and the repositories, opened
// with onBehaviorWake, report the queue once it has committed. On SQLite,
// which has no wake table and no schemas, the hook is called the same way
// once the transaction that holds the file has committed.
// TestBehaviorWakeHookOnPostgres generates the package, with WAKE_SCHEMA
// the coordination schema its create.sql names, and runs these cases.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import pg from 'pg';
import type { BehaviorWake } from '@superschematic/http-runtime/postgres';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { alice, database, dsn, type TestDatabase } from './harness';
import { createOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';

const coordination = process.env.WAKE_SCHEMA;
if (!coordination) throw new Error('WAKE_SCHEMA is required: the coordination schema create.sql names');

describe('a Reactions change and the behavior wake hook on Postgres', () => {
  let other: pg.Client;
  let pool: pg.Pool;
  let db: TestDatabase;

  /** The wake table's rows of the schema as another connection sees them: each queue, and whether it is due by the database's clock. */
  async function wakeRows(): Promise<Record<string, boolean>> {
    const { rows } = await other.query(`SELECT queue_name, next_due_at <= clock_timestamp() AS is_due FROM ${coordination}.behavior_wake WHERE schema_name = $1 ORDER BY queue_name`, [db.schema]);
    return Object.fromEntries(rows.map(row => [row.queue_name, row.is_due]));
  }

  /** How many ready messages a queue of the schema holds, as another connection sees it. */
  async function ready(queue: string): Promise<number> {
    return (await other.query(`SELECT count(*)::int AS n FROM ${db.schema}.${queue} WHERE state = 'ready'`)).rows[0].n;
  }

  beforeAll(async () => {
    other = new pg.Client({ connectionString: dsn });
    await other.connect();
    db = await database('ts_wake_reactions');
    pool = new pg.Pool({ connectionString: dsn, max: 1 });
  });

  afterAll(async () => {
    await pool?.end();
    await db?.drop();
    await other?.query(`DROP SCHEMA IF EXISTS ${coordination} CASCADE`);
    await other?.end();
  });

  test("a write Reactions hears is a message of its table's change queue: its wake row is lowered in the writer's transaction, and the hook reports the queue once it commits", async () => {
    const calls: BehaviorWake[][] = [];
    const seen: Record<string, boolean>[] = [];
    const orm = createOrm(pool, {
      user: alice,
      schema: db.schema,
      requireSchema: true,
      onBehaviorWake: async wakes => {
        calls.push([...wakes]);
        seen.push(await wakeRows());
      },
    });
    let project = '';
    await orm.transaction(async tx => {
      project = (await tx.project.createOne({ name: 'Launch' })).id as string;
      await tx.task.createOne({ title: 'Write the plan', projectId: project as never });
      // Written, and not committed: no message and no wake row for another connection.
      expect(await ready('task_change_queue')).toBe(0);
      expect(await wakeRows()).toEqual({});
      expect(calls).toHaveLength(0);
    });
    expect(calls).toHaveLength(1);
    expect(calls[0]).toEqual([
      { schema: db.schema, queue: 'project_change_queue', name: 'ProjectChange', kind: 'changes' },
      { schema: db.schema, queue: 'task_change_queue', name: 'TaskChange', kind: 'changes' },
    ]);
    // Inside the hook the rows were committed, each queue the hook named, due when it was written.
    expect(seen[0]).toEqual({ project_change_queue: true, task_change_queue: true });
    expect(await ready('project_change_queue')).toBe(1);
    expect(await ready('task_change_queue')).toBe(1);

    // A rollback leaves no message, moves no row and calls no hook.
    await expect(
      orm.transaction(async tx => {
        await tx.task.createOne({ title: 'Undone', projectId: project as never });
        throw new Error('undo');
      })
    ).rejects.toThrow('undo');
    expect(calls).toHaveLength(1);
    expect(await ready('task_change_queue')).toBe(1);

    // A single write commits in a transaction of its own, and reports its queue.
    await orm.task.createOne({ title: 'Ship it', projectId: project as never });
    expect(calls).toHaveLength(2);
    expect(calls[1]).toEqual([{ schema: db.schema, queue: 'task_change_queue', name: 'TaskChange', kind: 'changes' }]);
    expect(await ready('task_change_queue')).toBe(2);
  });
});

describe('the behavior wake hook on SQLite', () => {
  let dir: string;
  let db: SqliteDatabase;
  let other: SqliteDatabase;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'wake-hook-'));
    const file = join(dir, 'reactions.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
    other = openSqlite(file);
  });

  afterAll(() => {
    db?.close();
    other?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  /** How many projects another connection of the file sees. */
  async function projects(): Promise<number> {
    return Number((await other.prepare('SELECT count(*) AS n FROM project').all()).results[0]!.n);
  }

  test('the hook is called once the transaction has committed, with no schema, and not for one that rolls back', async () => {
    const calls: BehaviorWake[][] = [];
    const seen: number[] = [];
    const orm = createSqliteOrm(db, {
      user: alice,
      onBehaviorWake: async wakes => {
        calls.push([...wakes]);
        seen.push(await projects());
      },
    });
    await orm.transaction(async tx => {
      await tx.project.createOne({ name: 'Launch' });
      expect(calls).toHaveLength(0);
    });
    expect(calls).toEqual([[{ queue: 'project_change_queue', name: 'ProjectChange', kind: 'changes' }]]);
    // Inside the hook another connection of the file already saw the project.
    expect(seen).toEqual([1]);
    await expect(
      orm.transaction(async tx => {
        await tx.project.createOne({ name: 'Undone' });
        throw new Error('undo');
      })
    ).rejects.toThrow('undo');
    expect(calls).toHaveLength(1);
    expect(await projects()).toBe(1);
    // A hook that throws leaves the write committed.
    const throwing = createSqliteOrm(db, {
      user: alice,
      onBehaviorWake: () => {
        throw new Error('the bus is down');
      },
    });
    await throwing.project.createOne({ name: 'Committed' });
    expect(await projects()).toBe(2);
  });
});
