import { describe, expect, test } from 'bun:test';
import { BehaviorWakeCollector, reportBehaviorWakes, type BehaviorWake, type QueuedBehaviorMessage } from './behavior-wake';
import { ormOf } from './orm-postgres';
import { takeBehaviorWakes, type Clauses, type OrmDefinition, type OrmPool, type OrmQueryable } from './orm';
import { queuedMessages, type CoreChangeSet, type RulesLayout } from './rules';

// What a transaction left a behavior worker (#1095): the collector's
// frames follow the transaction's savepoints, the report never fails a
// committed write, and what a command's unit is read to have queued. The
// generated packages' Postgres test (tsgen's TestBehaviorWakeHookOnPostgres)
// holds the hook to the database's wake table.

const deadline = (dueAt: number, queue = 'ticket_deadline_queue'): QueuedBehaviorMessage => ({ queue, name: 'TicketDeadline', kind: 'deadlines', dueAt });
const change: QueuedBehaviorMessage = { queue: 'ticket_change_queue', name: 'TicketChange', kind: 'changes' };
const event: QueuedBehaviorMessage = { queue: 'ticket_event_queue', name: 'TicketEvent', kind: 'events' };

describe('the collector of a transaction', () => {
  test('keeps each queue once, its earliest due time, in the order of the queues, with the schema it was made for', () => {
    const wakes = new BehaviorWakeCollector('tenant_a');
    wakes.add([deadline(3000), change, deadline(1000), event, deadline(2000), change]);
    expect(wakes.take()).toEqual([
      { schema: 'tenant_a', queue: 'ticket_change_queue', name: 'TicketChange', kind: 'changes' },
      { schema: 'tenant_a', queue: 'ticket_deadline_queue', name: 'TicketDeadline', kind: 'deadlines', dueAt: 1000 },
      { schema: 'tenant_a', queue: 'ticket_event_queue', name: 'TicketEvent', kind: 'events' },
    ]);
    // Taken once: nothing is left behind.
    expect(wakes.take()).toEqual([]);
    // With no schema it names none.
    const unbound = new BehaviorWakeCollector();
    unbound.add([deadline(5)]);
    expect(unbound.take()).toEqual([{ queue: 'ticket_deadline_queue', name: 'TicketDeadline', kind: 'deadlines', dueAt: 5 }]);
  });

  test('a message due when it is written is as early as any', () => {
    const wakes = new BehaviorWakeCollector();
    wakes.add([{ ...deadline(1000), queue: 'q' }, { queue: 'q', name: 'Q', kind: 'changes' }, { ...deadline(1), queue: 'q' }]);
    expect(wakes.take()).toEqual([{ queue: 'q', name: 'Q', kind: 'changes' }]);
  });

  test('a released savepoint hands what it wrote to the transaction, and a rolled back one takes it with it', () => {
    const wakes = new BehaviorWakeCollector('s');
    wakes.add([deadline(5000)]);
    // Rolled back: its earlier deadline and its change are gone.
    wakes.begin();
    wakes.add([deadline(1000), change]);
    wakes.discard();
    // Released: its deadline is the transaction's.
    wakes.begin();
    wakes.add([deadline(3000)]);
    // A savepoint inside it, rolled back, and one released.
    wakes.begin();
    wakes.add([deadline(500), event]);
    wakes.discard();
    wakes.begin();
    wakes.add([deadline(2000)]);
    wakes.release();
    wakes.release();
    expect(wakes.take()).toEqual([{ schema: 's', queue: 'ticket_deadline_queue', name: 'TicketDeadline', kind: 'deadlines', dueAt: 2000 }]);
  });

  test('a release or a rollback with no savepoint open leaves the transaction as it is, and a take reads every open savepoint', () => {
    const wakes = new BehaviorWakeCollector();
    wakes.add([change]);
    wakes.release();
    wakes.discard();
    wakes.begin();
    wakes.add([deadline(7)]);
    expect(wakes.take().map(wake => wake.queue)).toEqual(['ticket_change_queue', 'ticket_deadline_queue']);
    // What was taken is not handed on when the savepoint is released.
    wakes.release();
    expect(wakes.take()).toEqual([]);
  });
});

describe('the report of a committed transaction', () => {
  const wakes: BehaviorWake[] = [{ schema: 'tenant_a', queue: 'ticket_deadline_queue', name: 'TicketDeadline', kind: 'deadlines', dueAt: 1 }];

  test('calls the hook once with the wakes, awaits it, and calls nothing for none', async () => {
    const calls: (readonly BehaviorWake[])[] = [];
    let settled = false;
    await reportBehaviorWakes(async given => {
      calls.push(given);
      await new Promise(resolve => setTimeout(resolve, 5));
      settled = true;
    }, wakes);
    expect(calls).toEqual([wakes]);
    expect(settled).toBe(true);
    await reportBehaviorWakes(given => void calls.push(given), []);
    expect(calls).toHaveLength(1);
  });

  test('a hook that throws, or rejects, is warned of and never fails its caller, and neither does a warn that throws', async () => {
    const warned: { message: string; fields: Readonly<Record<string, unknown>> }[] = [];
    const warn = (message: string, fields: Readonly<Record<string, unknown>>) => void warned.push({ message, fields });
    await reportBehaviorWakes(
      () => {
        throw new Error('the bus is down');
      },
      wakes,
      warn
    );
    await reportBehaviorWakes(() => Promise.reject(new Error('no route')), wakes, warn);
    await reportBehaviorWakes(() => Promise.reject('a string'), wakes, warn);
    expect(warned.map(w => w.fields)).toEqual([
      { error: 'the bus is down', queues: ['ticket_deadline_queue'], schema: 'tenant_a' },
      { error: 'no route', queues: ['ticket_deadline_queue'], schema: 'tenant_a' },
      { error: 'a string', queues: ['ticket_deadline_queue'], schema: 'tenant_a' },
    ]);
    expect(warned[0]!.message).toContain('the write has committed');
    await reportBehaviorWakes(
      () => {
        throw new Error('the bus is down');
      },
      wakes,
      () => {
        throw new Error('the log is down too');
      }
    );
  });
});

describe("what a command's unit queued", () => {
  const queue = (table: string, name: string) => ({ queue: name, table }) as never;
  const layout = {
    database: 'db',
    types: {
      Ticket: { deadlines: queue('ticket_deadline_queue', 'TicketDeadline'), changes: queue('ticket_change_queue', 'TicketChange'), events: queue('ticket_event_queue', 'TicketEvent') },
      Note: {},
    },
  } as unknown as RulesLayout;
  const row = (type: string) => ({ type, key: 'k' });

  test('each deadline armed at its time, each event and each row written, on the queue its table keeps, and nothing for a clear, a row found gone, or a table that keeps no queue', () => {
    const changes = {
      rows: [
        { kind: 'update', type: 'Ticket', key: 'k' },
        { kind: 'gone', type: 'Ticket', key: 'g' },
        { kind: 'delete', type: 'Ticket', key: 'd' },
        { kind: 'insert', type: 'Note', key: 'n' },
      ],
      subRows: [],
      events: [{ row: row('Ticket'), useId: 'Timers', kind: 'fired', payload: null }, { row: row('Note'), useId: 'x', kind: 'y', payload: null }],
      deadlines: [
        { kind: 'arm', row: row('Ticket'), useId: 'Timers', name: 'respond', at: 1500 },
        { kind: 'clear', row: row('Ticket'), useId: 'Timers', name: 'idle' },
        { kind: 'arm', row: row('Ticket'), useId: 'Timers', name: 'stale', at: 900 },
        { kind: 'arm', row: row('Note'), useId: 'Timers', name: 'none', at: 1 },
      ],
    } as unknown as CoreChangeSet;
    expect(queuedMessages(layout, changes)).toEqual([
      { queue: 'ticket_deadline_queue', name: 'TicketDeadline', kind: 'deadlines', dueAt: 1500 },
      { queue: 'ticket_deadline_queue', name: 'TicketDeadline', kind: 'deadlines', dueAt: 900 },
      { queue: 'ticket_event_queue', name: 'TicketEvent', kind: 'events' },
      { queue: 'ticket_change_queue', name: 'TicketChange', kind: 'changes' },
      { queue: 'ticket_change_queue', name: 'TicketChange', kind: 'changes' },
    ]);
    expect(queuedMessages(layout, { rows: [], subRows: [], events: [], deadlines: [] } as unknown as CoreChangeSet)).toEqual([]);
  });
});

describe('a transaction with a hook and no behavior write', () => {
  const clauses = new Proxy({}, { get: () => '%s' }) as Clauses;
  const definition: OrmDefinition = { clauses, defaultLimit: 100, historyActorCTE: '', clearHistoryActor: '', tables: {} };

  /** A pool that records each statement. */
  function recording() {
    const statements: string[] = [];
    const queryable: OrmQueryable = {
      async query(config) {
        statements.push(config.text);
        return { rows: [], rowCount: 0 };
      },
    };
    const pool: OrmPool = { ...queryable, connect: async () => ({ ...queryable, release: () => undefined }) };
    return { pool, statements };
  }

  test('runs the statements it ran without one, calls no hook, and has nothing to take', async () => {
    let calls = 0;
    for (const schema of [undefined, 'tenant_a']) {
      const plain = recording();
      const hooked = recording();
      const options = schema === undefined ? {} : { schema };
      const run = async (pool: OrmPool, extra: object) => {
        const orm = ormOf<Record<string, never>>(pool, definition, { ...options, ...extra });
        await orm.exec('one');
        await orm.transaction(async tx => {
          await tx.exec('two');
          await tx.transaction(async inner => inner.exec('three'));
          await expect(tx.transaction(async () => Promise.reject(new Error('undo')))).rejects.toThrow('undo');
          expect(takeBehaviorWakes(tx)).toEqual([]);
        });
        await expect(orm.transaction(async () => Promise.reject(new Error('no')))).rejects.toThrow('no');
        expect(takeBehaviorWakes(orm)).toEqual([]);
      };
      await run(plain.pool, {});
      await run(hooked.pool, { onBehaviorWake: () => void calls++ });
      expect(hooked.statements).toEqual(plain.statements);
      expect(hooked.statements.filter(text => text === 'COMMIT')).toHaveLength(schema === undefined ? 1 : 2);
    }
    expect(calls).toBe(0);
    for (const nothing of [null, undefined, 'tx', 7, {}]) expect(takeBehaviorWakes(nothing as never)).toEqual([]);
  });
});
