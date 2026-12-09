import { describe, expect, test } from 'bun:test';

import {
  EventSinkError,
  UnknownEventSinkError,
  dispatchEventSinks,
  eventSinkDispatcher,
  eventSinkQueue,
  eventSinksOf,
  runEventSinks,
  type EventSinkDelivery,
  type EventSinkDescriptors,
  type SinkEvent,
} from './event-sinks.js';
import { currentTenant } from './tenancy.js';

/** A wake-up's key, as its event's message holds it and as a sink is given it. */
const KEY_DB = '00000000-0000-4000-8000-00000000002a';
const KEY_WIRE = '1VgEh72lXvTXkw';

/** The sinks of a worker of Problem: the run event reports its run, then wakes the host; the moved event wakes it alone. */
const descriptors = {
  worker: 'ProblemWakeUps',
  table: 'Problem',
  repository: 'problem',
  keyUuid: true,
  caller: { subject: 'api/ProblemWakeUps', permissions: ['problems.schedule'] },
  events: [
    {
      use: 'Schedules',
      kind: 'run',
      sinks: [
        {
          target: 'operation',
          name: 'ProblemActions.schedulesReportRun',
          repository: 'problem',
          member: 'schedules',
          operation: 'reportRun',
          key: { from: 'key' },
          params: { name: { from: 'payload', field: 'name' }, run: { from: 'payload', field: 'run' }, note: { from: 'payload', field: 'note', optional: true }, outcome: { constant: 'told' } },
        },
        {
          target: 'host',
          sink: 'wake',
          payloadType: 'ProblemWoke',
          payload: { problem: { from: 'key' }, schedule: { from: 'payload', field: 'name' }, nextAt: { from: 'payload', field: 'nextAt', optional: true }, at: { from: 'at' }, event: { from: 'id' }, source: { constant: 'schedules' } },
        },
      ],
    },
    { use: 'Schedules', kind: 'swept', sinks: [{ target: 'operation', name: 'ProblemActions.poolSweep', repository: 'problem', member: 'pool', operation: 'sweep', params: { limit: { constant: 10 } } }] },
  ],
} as const satisfies EventSinkDescriptors;

/** A run event of the wake-up, as a worker claimed it. */
const event = (payload: Record<string, unknown> = { name: 'nudge', run: 1 }): SinkEvent & { token: string } => ({
  id: 'event-1',
  token: 'token-1',
  attempt: 2,
  message: { rowKey: KEY_DB, useId: 'Schedules', kind: 'run', at: '1700000000000', payload },
});

/** What a fake transaction's repositories were asked to do, in order. */
type Call = { readonly op: string; readonly args: readonly unknown[] };

/** A transaction whose problem repository records its operations' calls. */
function fakeTx(calls: Call[], fail?: string) {
  const operation = (op: string) =>
    async function (this: unknown, ...args: unknown[]) {
      calls.push({ op, args });
      if (fail === op) throw new Error(`${op} refused`);
      return {};
    };
  return {
    problem: {
      schedules: { reportRun: operation('schedules.reportRun') },
      pool: { sweep: operation('pool.sweep') },
    },
  };
}

describe('dispatchEventSinks', () => {
  test("runs an event's operations and then its host sinks, each value from the event, the payload or a constant", async () => {
    const calls: Call[] = [];
    const delivered: EventSinkDelivery[] = [];
    const order: string[] = [];
    const tx = fakeTx(calls);
    const dispatcher = eventSinkDispatcher<{ wake: Record<string, unknown> }>({
      wake(delivery) {
        order.push(`host after ${calls.length} operation`);
        delivered.push(delivery);
      },
    });
    const signal = new AbortController().signal;
    await dispatchEventSinks(descriptors, tx, event(), { dispatcher, signal });
    // The operation: the key in its wire form, the parameters by name, an
    // optional field the event left out left out, and the caller the
    // descriptors name.
    expect(calls).toEqual([{ op: 'schedules.reportRun', args: [KEY_WIRE, { name: 'nudge', run: 1, outcome: 'told' }, { caller: descriptors.caller }] }]);
    expect(order).toEqual(['host after 1 operation']);
    expect(delivered).toEqual([
      {
        sink: 'wake',
        eventId: 'event-1',
        worker: 'ProblemWakeUps',
        table: 'Problem',
        use: 'Schedules',
        kind: 'run',
        key: KEY_WIRE,
        at: 1_700_000_000_000,
        attempt: 2,
        payload: { problem: KEY_WIRE, schedule: 'nudge', at: 1_700_000_000_000, event: 'event-1', source: 'schedules' },
        signal,
      },
    ]);
  });

  test('an optional field the event holds is set, and one that is null is left out', async () => {
    const calls: Call[] = [];
    const delivered: EventSinkDelivery[] = [];
    const dispatcher = eventSinkDispatcher<{ wake: Record<string, unknown> }>({ wake: delivery => void delivered.push(delivery) });
    await dispatchEventSinks(descriptors, fakeTx(calls), event({ name: 'nudge', run: 1, note: 'late', nextAt: null }), { dispatcher });
    expect(calls[0]!.args[1]).toEqual({ name: 'nudge', run: 1, note: 'late', outcome: 'told' });
    expect(delivered[0]!.payload).not.toHaveProperty('nextAt');
    await dispatchEventSinks(descriptors, fakeTx(calls), event({ name: 'nudge', run: 2, nextAt: 5 }), { dispatcher });
    expect((delivered[1]!.payload as Record<string, unknown>).nextAt).toBe(5);
  });

  test('an operation of the table as a whole takes its parameters and the caller alone', async () => {
    const calls: Call[] = [];
    await dispatchEventSinks(descriptors, fakeTx(calls), { id: 'event-2', message: { rowKey: KEY_DB, useId: 'Schedules', kind: 'swept', at: 1 } });
    expect(calls).toEqual([{ op: 'pool.sweep', args: [{ limit: 10 }, { caller: descriptors.caller }] }]);
  });

  test('an operation that throws stops the event before any host sink hears of it', async () => {
    const calls: Call[] = [];
    const delivered: EventSinkDelivery[] = [];
    const dispatcher = eventSinkDispatcher<{ wake: Record<string, unknown> }>({ wake: delivery => void delivered.push(delivery) });
    await expect(dispatchEventSinks(descriptors, fakeTx(calls, 'schedules.reportRun'), event(), { dispatcher })).rejects.toThrow('schedules.reportRun refused');
    expect(delivered).toEqual([]);
  });

  test('a host sink with no dispatcher, or no handler, fails the event by name, after its operations ran', async () => {
    const calls: Call[] = [];
    const none = dispatchEventSinks(descriptors, fakeTx(calls), event());
    await expect(none).rejects.toBeInstanceOf(UnknownEventSinkError);
    await expect(none).rejects.toThrow('behavior worker ProblemWakeUps: event run of Schedules on Problem: no handler is registered for the host sink "wake" (#1096)');
    expect(calls).toHaveLength(1);
    const deaf = dispatchEventSinks(descriptors, fakeTx(calls), event(), { dispatcher: eventSinkDispatcher({}) });
    await expect(deaf).rejects.toBeInstanceOf(UnknownEventSinkError);
    await expect(deaf).rejects.toMatchObject({ sink: 'wake' });
    // A handler that is no function is none: a name of the prototype's is not a sink's.
    await expect(dispatchEventSinks(descriptors, fakeTx(calls), event(), { dispatcher: eventSinkDispatcher({ toString: 1 } as never) })).rejects.toBeInstanceOf(UnknownEventSinkError);
  });

  test('an event no sink is bound to, a payload without a required field, and repositories without the operation each fail it', async () => {
    const calls: Call[] = [];
    await expect(dispatchEventSinks(descriptors, fakeTx(calls), { id: 'e', message: { rowKey: KEY_DB, useId: 'Schedules', kind: 'paused', at: 1 } })).rejects.toThrow(
      'behavior worker ProblemWakeUps: event paused of Schedules on Problem: no sink is bound to it (#1096)'
    );
    await expect(dispatchEventSinks(descriptors, fakeTx(calls), event({ run: 1 }))).rejects.toThrow('its payload has no name, which name takes (#1096)');
    await expect(dispatchEventSinks(descriptors, { problem: {} }, event())).rejects.toThrow(
      'the repositories hold no problem.schedules.reportRun, which ProblemActions.schedulesReportRun runs; rebuild the database\'s types (#1096)'
    );
    await expect(dispatchEventSinks(descriptors, fakeTx(calls), { ...event(), message: { ...event().message, rowKey: 'not a uuid' } })).rejects.toBeInstanceOf(EventSinkError);
    expect(calls).toEqual([]);
  });

  test('eventSinksOf finds the sinks of a use and kind', () => {
    expect(eventSinksOf(descriptors, 'Schedules', 'run')?.sinks).toHaveLength(2);
    expect(eventSinksOf(descriptors, 'Schedules', 'paused')).toBeUndefined();
    expect(eventSinksOf(descriptors, 'status', 'run')).toBeUndefined();
  });
});

/** What a fake ORM was asked: the caller and tenant it was bound to, the claim its runEvent spent, and whether its transaction committed. */
interface OrmLog {
  caller?: unknown;
  tenant?: string;
  ambientTenant?: string;
  claim?: unknown;
  committed: boolean;
  rolledBack: boolean;
}

/** Repositories whose transaction runs fn and records whether it resolved, and whose problem.runEvent spends a claim unless it is lost. */
function fakeOrm(log: OrmLog, calls: Call[], options: { lost?: boolean; fail?: string; tenants?: boolean } = {}) {
  const orm: Record<string, unknown> = {
    withBehaviorCaller(caller: unknown) {
      log.caller = caller;
      return orm;
    },
    async transaction<T>(fn: (tx: object) => Promise<T>): Promise<T> {
      const tx = {
        ...fakeTx(calls, options.fail),
        problem: {
          ...fakeTx(calls, options.fail).problem,
          async runEvent(_message: unknown, runOptions: { claim: unknown }, handle: () => Promise<void>) {
            log.claim = runOptions.claim;
            log.ambientTenant = currentTenant()?.tenantId;
            if (options.lost) return { ran: false, why: 'claim lost' };
            await handle();
            return { ran: true };
          },
        },
      };
      try {
        const out = await fn(tx);
        log.committed = true;
        return out;
      } catch (error) {
        log.rolledBack = true;
        throw error;
      }
    },
  };
  if (options.tenants !== false) {
    orm.inTenant = (tenant: { tenantId: string }) => {
      log.tenant = tenant.tenantId;
      return orm;
    };
  }
  return orm;
}

describe('runEventSinks', () => {
  const dispatcher = eventSinkDispatcher<{ wake: Record<string, unknown> }>({ wake() {} });

  test("spends the claim and runs the sinks in one transaction, as the descriptors' caller", async () => {
    const log: OrmLog = { committed: false, rolledBack: false };
    const calls: Call[] = [];
    expect(await runEventSinks(fakeOrm(log, calls), descriptors, event(), { dispatcher })).toEqual({ ran: true });
    expect(log).toMatchObject({ caller: descriptors.caller, claim: { id: 'event-1', token: 'token-1' }, committed: true, rolledBack: false });
    expect(log.tenant).toBeUndefined();
    expect(calls.map(call => call.op)).toEqual(['schedules.reportRun']);
  });

  test('a sink that throws rejects, and the transaction is not committed', async () => {
    const log: OrmLog = { committed: false, rolledBack: false };
    const failing = eventSinkDispatcher<{ wake: Record<string, unknown> }>({
      wake() {
        throw new Error('the host was down');
      },
    });
    await expect(runEventSinks(fakeOrm(log, []), descriptors, event(), { dispatcher: failing })).rejects.toThrow('the host was down');
    expect(log).toMatchObject({ committed: false, rolledBack: true });
  });

  test('a lost claim runs no sink', async () => {
    const log: OrmLog = { committed: false, rolledBack: false };
    const calls: Call[] = [];
    expect(await runEventSinks(fakeOrm(log, calls, { lost: true }), descriptors, event(), { dispatcher })).toEqual({ ran: false, why: 'claim lost' });
    expect(calls).toEqual([]);
  });

  test("an event that carries a tenant runs in it: the repositories are bound to it, and it is the ambient tenant", async () => {
    const log: OrmLog = { committed: false, rolledBack: false };
    await runEventSinks(fakeOrm(log, []), descriptors, { ...event(), tenantId: 'tenant-7' }, { dispatcher });
    expect(log).toMatchObject({ tenant: 'tenant-7', ambientTenant: 'tenant-7', committed: true });
    expect(currentTenant()).toBeUndefined();
  });

  test('an event that carries a tenant is refused by repositories that bind none', async () => {
    const log: OrmLog = { committed: false, rolledBack: false };
    await expect(runEventSinks(fakeOrm(log, [], { tenants: false }), descriptors, { ...event(), tenantId: 'tenant-7' }, { dispatcher })).rejects.toThrow(
      'behavior worker ProblemWakeUps: the event carries a tenant, and the repositories bind none'
    );
    expect(log.committed).toBe(false);
  });
});

describe('eventSinkQueue', () => {
  test("claims the queue's events and handles each by its sinks; complete does nothing, and the rest is the queue's", async () => {
    const log: OrmLog = { committed: false, rolledBack: false };
    const calls: Call[] = [];
    const asked: string[] = [];
    const source = {
      name: 'ProblemEvent',
      leaseSeconds: 30,
      claim: async (n: number, leaseSeconds?: number) => {
        asked.push(`claim ${n} ${leaseSeconds}`);
        return [{ id: 'event-1', token: 'token-1', attempt: 1, tenantId: 'tenant-7', message: event().message }];
      },
      complete: async () => void asked.push('complete'),
      fail: async (id: string, token: string, cause: string) => {
        asked.push(`fail ${id} ${token} ${cause}`);
        return false;
      },
      extend: async (id: string, token: string, leaseSeconds?: number) => void asked.push(`extend ${id} ${token} ${leaseSeconds}`),
      release: async (id: string, token: string) => void asked.push(`release ${id} ${token}`),
      prune: async (limit: number) => {
        asked.push(`prune ${limit}`);
        return 3;
      },
      nextDue: async () => 12,
    };
    const delivered: EventSinkDelivery[] = [];
    const queue = eventSinkQueue(source, fakeOrm(log, calls), descriptors, { dispatcher: eventSinkDispatcher<{ wake: Record<string, unknown> }>({ wake: delivery => void delivered.push(delivery) }) });
    expect(queue).toMatchObject({ name: 'ProblemEvent', leaseSeconds: 30 });
    expect(queue.slot).toBeUndefined();
    const [message] = await queue.claim(1, 30);
    expect(message).toMatchObject({ id: 'event-1', token: 'token-1', attempt: 1, tenantId: 'tenant-7' });
    await message!.handle(new AbortController().signal);
    expect(log).toMatchObject({ tenant: 'tenant-7', claim: { id: 'event-1', token: 'token-1' }, committed: true });
    expect(delivered.map(delivery => [delivery.eventId, delivery.attempt, delivery.tenantId])).toEqual([['event-1', 1, 'tenant-7']]);
    await queue.complete('event-1', 'token-1');
    await queue.extend('event-1', 'token-1', 30);
    await queue.release('event-1', 'token-1');
    expect(await queue.fail('event-1', 'token-1', 'down')).toBe(false);
    expect(await queue.prune!(100)).toBe(3);
    expect(await queue.nextDue!()).toBe(12);
    expect(asked).toEqual(['claim 1 30', 'extend event-1 token-1 30', 'release event-1 token-1', 'fail event-1 token-1 down', 'prune 100']);
  });
});
