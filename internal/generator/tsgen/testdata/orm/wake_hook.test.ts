// fixture-timers-db's Ticket through its generated repositories on
// Postgres, its create.sql written with outputs.sql.behaviorWake (#1095):
// a ticket's create arms its Timers deadlines, messages of
// ticket_deadline_queue, and its write is a message of
// ticket_change_queue, which the table's trigger writes. Each queue
// table's wake trigger lowers the queue's row of the database's wake table
// in the writer's own transaction, and the repositories, opened with
// onBehaviorWake, report the same queues once that transaction has
// committed. TestBehaviorWakeHookOnPostgres generates the package, with
// WAKE_SCHEMA the coordination schema its create.sql names, and runs
// these cases. Each case that reads the wake table has a schema of its
// own, so a row it finds is the one its own write left.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import pg from 'pg';
import { takeBehaviorWakes, type BehaviorWake } from '@superschematic/http-runtime/postgres';
import { alice, database, dsn, type TestDatabase } from './harness';
import { createOrm } from './orm';

const coordination = process.env.WAKE_SCHEMA;
if (!coordination) throw new Error('WAKE_SCHEMA is required: the coordination schema create.sql names');

const DEADLINES = 'ticket_deadline_queue';
const CHANGES = 'ticket_change_queue';

/** A connection of its own, which sees only what has committed. */
let other: pg.Client;
/** One connection for every schema, whose search_path names none of them. */
let pool: pg.Pool;
const schemas: TestDatabase[] = [];

/** A schema of its own with create.sql applied. */
async function fresh(): Promise<TestDatabase> {
  const db = await database('ts_wake_hook');
  schemas.push(db);
  return db;
}

/** A queue's row of the wake table as another connection sees it: its due time in epoch milliseconds, and whether it is due by the database's clock. */
async function wakeRow(schema: string, queue: string): Promise<{ due: number; isDue: boolean } | undefined> {
  const { rows } = await other.query(
    `SELECT round(extract(epoch FROM next_due_at) * 1000)::bigint AS due, next_due_at <= clock_timestamp() AS is_due FROM ${coordination}.behavior_wake WHERE schema_name = $1 AND queue_name = $2`,
    [schema, queue]
  );
  return rows[0] === undefined ? undefined : { due: Number(rows[0].due), isDue: rows[0].is_due };
}

/** How many rows of the wake table a schema has, as another connection sees it. */
async function wakeRows(schema: string): Promise<number> {
  return (await other.query(`SELECT count(*)::int AS n FROM ${coordination}.behavior_wake WHERE schema_name = $1`, [schema])).rows[0].n;
}

/** How many tickets a schema holds, as another connection sees it. */
async function tickets(schema: string): Promise<number> {
  return (await other.query(`SELECT count(*)::int AS n FROM ${schema}.ticket`)).rows[0].n;
}

/** The earliest due time of a schema's ready deadline messages, in epoch milliseconds, as another connection sees it. */
async function earliestDeadline(schema: string): Promise<number> {
  return Number((await other.query(`SELECT round(extract(epoch FROM min(due_at)) * 1000)::bigint AS due FROM ${schema}.${DEADLINES} WHERE state = 'ready'`)).rows[0].due);
}

/** A hook that records each call, and what another connection saw while it ran. */
function recorder(schema: string) {
  const calls: BehaviorWake[][] = [];
  const seen: { tickets: number; deadlines: Awaited<ReturnType<typeof wakeRow>>; released: boolean }[] = [];
  return {
    calls,
    seen,
    hook: async (wakes: readonly BehaviorWake[]) => {
      calls.push([...wakes]);
      // The pool has one connection: a statement on it runs only if the
      // transaction's connection is back.
      const released = (await pool.query('SELECT 1 AS one')).rows[0].one === 1;
      seen.push({ tickets: await tickets(schema), deadlines: await wakeRow(schema, DEADLINES), released });
    },
  };
}

beforeAll(async () => {
  other = new pg.Client({ connectionString: dsn });
  await other.connect();
  pool = new pg.Pool({ connectionString: dsn, max: 1 });
});

afterAll(async () => {
  await pool?.end();
  for (const db of schemas) await db.drop();
  await other?.query(`DROP SCHEMA IF EXISTS ${coordination} CASCADE`);
  await other?.end();
});

describe('the behavior wake hook on Postgres', () => {
  test('a write lowers the wake row in its own transaction, seen by another connection only once it commits, and the hook is called once, after COMMIT, with the schema and the due time the row holds', async () => {
    const db = await fresh();
    const record = recorder(db.schema);
    const orm = createOrm(pool, { user: alice, schema: db.schema, requireSchema: true, onBehaviorWake: record.hook });
    await orm.transaction(async tx => {
      await tx.ticket.createOne({ title: 'Leak' } as never);
      // Written, and not committed: another connection sees neither the ticket nor a wake row.
      expect(await tickets(db.schema)).toBe(0);
      expect(await wakeRows(db.schema)).toBe(0);
      expect(record.calls).toHaveLength(0);
    });
    // Once, after the commit: inside the hook the other connection already saw the ticket and the wake row.
    expect(record.calls).toHaveLength(1);
    expect(record.seen).toHaveLength(1);
    expect(record.seen[0]!.tickets).toBe(1);
    expect(record.seen[0]!.released).toBe(true);
    const row = await wakeRow(db.schema, DEADLINES);
    expect(row).toBeDefined();
    expect(record.seen[0]!.deadlines).toEqual({ due: row!.due, isDue: expect.any(Boolean) });
    // The hook's queue, schema and due time are the wake row's.
    const [changes, deadlines] = record.calls[0]!;
    expect(record.calls[0]).toHaveLength(2);
    expect(deadlines).toEqual({ schema: db.schema, queue: DEADLINES, name: 'TicketDeadline', kind: 'deadlines', dueAt: row!.due });
    expect(deadlines!.dueAt).toBe(await earliestDeadline(db.schema));
    // The ticket's write is a message of its change queue, due when it was written: its row is due already.
    expect(changes).toEqual({ schema: db.schema, queue: CHANGES, name: 'TicketChange', kind: 'changes' });
    expect(await wakeRow(db.schema, CHANGES)).toMatchObject({ isDue: true });
    expect(await wakeRows(db.schema)).toBe(2);
  });

  test('a rollback leaves no wake row and calls no hook, and a write that arms nothing calls none', async () => {
    const db = await fresh();
    const record = recorder(db.schema);
    const orm = createOrm(pool, { user: alice, schema: db.schema, onBehaviorWake: record.hook });
    await expect(
      orm.transaction(async tx => {
        await tx.ticket.createOne({ title: 'Undone' } as never);
        throw new Error('undo');
      })
    ).rejects.toThrow('undo');
    expect(await tickets(db.schema)).toBe(0);
    expect(await wakeRows(db.schema)).toBe(0);
    // A command the core refuses writes nothing either.
    await expect(orm.ticket.updateOne('TKbHsHDO6x9RCjbs5c2u4' as never, { title: 'Nobody' } as never)).rejects.toThrow();
    // Nor does a transaction with no behavior write, or a statement of its own.
    await orm.transaction(async tx => tx.query('SELECT 1'));
    await orm.query('SELECT 1');
    expect(await orm.ticket.findMany(null, { limit: 1 })).toMatchObject({ rows: [] });
    expect(record.calls).toHaveLength(0);
    expect(await wakeRows(db.schema)).toBe(0);
  });

  test('what a rolled back savepoint wrote is dropped with it, and what a released one wrote is reported with the transaction', async () => {
    const db = await fresh();
    const record = recorder(db.schema);
    const orm = createOrm(pool, { user: alice, schema: db.schema, onBehaviorWake: record.hook });
    await orm.transaction(async tx => {
      // Armed first, so due first, and undone.
      await expect(
        tx.transaction(async inner => {
          await inner.ticket.createOne({ title: 'Undone' } as never);
          throw new Error('undo');
        })
      ).rejects.toThrow('undo');
      await new Promise(resolve => setTimeout(resolve, 25));
      await tx.transaction(async inner => {
        await inner.ticket.createOne({ title: 'Kept' } as never);
      });
      expect(record.calls).toHaveLength(0);
    });
    expect(record.calls).toHaveLength(1);
    expect(await tickets(db.schema)).toBe(1);
    const deadlines = record.calls[0]!.find(wake => wake.queue === DEADLINES)!;
    // The kept ticket's deadline alone: the row's, and the one message's.
    expect(deadlines.dueAt).toBe((await wakeRow(db.schema, DEADLINES))!.due);
    expect(deadlines.dueAt).toBe(await earliestDeadline(db.schema));

    // A savepoint that wrote the only messages and is rolled back leaves nothing to report.
    const before = await wakeRow(db.schema, DEADLINES);
    await orm.transaction(async tx => {
      await expect(
        tx.transaction(async inner => {
          await inner.ticket.createOne({ title: 'Undone too' } as never);
          throw new Error('undo');
        })
      ).rejects.toThrow('undo');
    });
    expect(record.calls).toHaveLength(1);
    expect(await wakeRow(db.schema, DEADLINES)).toMatchObject({ due: before!.due });
  });

  test('a hook that throws, and one that rejects, leave the write committed', async () => {
    const db = await fresh();
    let calls = 0;
    const throwing = createOrm(pool, {
      user: alice,
      schema: db.schema,
      onBehaviorWake: () => {
        calls++;
        throw new Error('the bus is down');
      },
    });
    const rejecting = createOrm(pool, {
      user: alice,
      schema: db.schema,
      onBehaviorWake: async () => {
        calls++;
        throw new Error('the bus is down');
      },
    });
    const first = await throwing.ticket.createOne({ title: 'Committed' } as never);
    expect(first.id).toEqual(expect.any(String));
    await rejecting.transaction(async tx => {
      await tx.ticket.createOne({ title: 'Committed too' } as never);
    });
    expect(calls).toBe(2);
    expect(await tickets(db.schema)).toBe(2);
    // The table still holds what the hint did not deliver.
    expect(await wakeRow(db.schema, DEADLINES)).toBeDefined();
    expect((await wakeRow(db.schema, DEADLINES))!.due).toBe(await earliestDeadline(db.schema));
  });

  test('two schemas over one pool each report their own schema, and their own wake rows', async () => {
    const [a, b] = [await fresh(), await fresh()];
    const reported: { schema: string | undefined; queue: string; via: string }[] = [];
    const ormOf = (db: TestDatabase) =>
      createOrm(pool, { user: alice, schema: db.schema, onBehaviorWake: wakes => void reported.push(...wakes.map(wake => ({ schema: wake.schema, queue: wake.queue, via: db.schema }))) });
    const [ormA, ormB] = [ormOf(a), ormOf(b)];
    await Promise.all(Array.from({ length: 12 }, (_, i) => (i % 2 === 0 ? ormA : ormB).ticket.createOne({ title: `T${i}` } as never)));
    expect(reported).toHaveLength(24);
    for (const wake of reported) expect(wake.schema).toBe(wake.via);
    expect(reported.filter(wake => wake.schema === a.schema)).toHaveLength(12);
    for (const db of [a, b]) {
      expect(await tickets(db.schema)).toBe(6);
      expect(await wakeRows(db.schema)).toBe(2);
      expect((await wakeRow(db.schema, DEADLINES))!.due).toBe(await earliestDeadline(db.schema));
    }
  });

  test('a transaction the host holds reports at its own commit, not when an operation in it ends, and what the host takes it reports itself', async () => {
    const db = await fresh();
    const record = recorder(db.schema);
    const orm = createOrm(pool, { user: alice, schema: db.schema, onBehaviorWake: record.hook });
    // As a request bound to the host's transaction runs: each operation in a savepoint of it.
    await orm.transaction(async tx => {
      await tx.transaction(async operation => {
        await operation.ticket.createOne({ title: 'First' } as never);
      });
      expect(record.calls).toHaveLength(0);
      await tx.transaction(async operation => {
        await operation.ticket.createOne({ title: 'Second' } as never);
      });
      expect(record.calls).toHaveLength(0);
    });
    expect(record.calls).toHaveLength(1);
    expect(record.calls[0]!.map(wake => wake.queue)).toEqual([CHANGES, DEADLINES]);
    expect(record.calls[0]!.find(wake => wake.queue === DEADLINES)!.dueAt).toBe(await earliestDeadline(db.schema));

    // A host that sends the hint itself takes it before its commit: the hook is told nothing of it.
    let taken: BehaviorWake[] = [];
    await orm.transaction(async tx => {
      await tx.ticket.createOne({ title: 'Third' } as never);
      taken = takeBehaviorWakes(tx);
      expect(takeBehaviorWakes(tx)).toEqual([]);
    });
    expect(record.calls).toHaveLength(1);
    expect(taken.map(wake => [wake.schema, wake.queue, wake.kind])).toEqual([
      [db.schema, CHANGES, 'changes'],
      [db.schema, DEADLINES, 'deadlines'],
    ]);
    // Outside a transaction there is nothing to take.
    expect(takeBehaviorWakes(orm)).toEqual([]);
  });

  test('an ORM bound to no schema reports its queues with no schema, and one with no hook writes as it did', async () => {
    const db = await fresh();
    const calls: BehaviorWake[][] = [];
    // On the schema's own pool, whose search_path names it: the ORM is told no schema, and guesses none.
    const unbound = createOrm(db.pool, { user: alice, onBehaviorWake: wakes => void calls.push([...wakes]) });
    await unbound.ticket.createOne({ title: 'Unbound' } as never);
    expect(calls).toHaveLength(1);
    expect(calls[0]!.map(wake => ({ ...wake, dueAt: undefined }))).toEqual([
      { queue: CHANGES, name: 'TicketChange', kind: 'changes', dueAt: undefined },
      { queue: DEADLINES, name: 'TicketDeadline', kind: 'deadlines', dueAt: undefined },
    ]);
    expect(calls[0]!.every(wake => !('schema' in wake))).toBe(true);
    const plain = createOrm(db.pool, alice);
    await plain.ticket.createOne({ title: 'Plain' } as never);
    expect(calls).toHaveLength(1);
    expect(await tickets(db.schema)).toBe(2);
    // The table holds both writes' wakes, hook or none.
    expect((await wakeRow(db.schema, DEADLINES))!.due).toBe(await earliestDeadline(db.schema));
  });
});
