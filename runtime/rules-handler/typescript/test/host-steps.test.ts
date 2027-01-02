import { expect, test } from 'bun:test';
import {
  AsyncDev, Dev, MemoryStore, RefusalError, refusalOf, serve, serveAsync,
  type AsyncStore, type Outcome, type Store,
} from '../dist/index.js';
import { handler } from './support.ts';

const caller = { subject: 'alice', permissions: ['*'] };
const context = { caller, now: 1000, request: 'r1', id: '00000000-0000-4000-8000-000000000001' };

test('the same store supports immediate Dev results and promised AsyncDev results', async () => {
  const store: Store = new MemoryStore();
  const asyncStore: AsyncStore = store;
  const dev = await Dev.open(() => store, { handler });
  const remote = await AsyncDev.open(async () => asyncStore, { handler });
  const immediate: Outcome = dev.run(caller, { kind: 'types' });
  const promised: Promise<Outcome> = remote.run(caller, { kind: 'types' });
  expect(immediate).toEqual({ ok: true, response: [] });
  expect(promised).toBeInstanceOf(Promise);
  expect(await promised).toEqual(immediate);
  expect(dev.runDue()).toEqual([]);
  expect(await remote.runDue()).toEqual([]);
  expect(() => dev.recalculate('Note')).toThrow(RefusalError);
  await expect(remote.recalculate('Note')).rejects.toBeInstanceOf(RefusalError);

  const local = dev.mcpTools(caller);
  const tools = remote.mcpTools(caller);
  const list = local.list();
  expect(Array.isArray(list)).toBe(true);
  expect(await tools.list()).toEqual(await list);
  expect(local.confirms('unknown')).toBeUndefined();
  expect(local.check('unknown', {})).toBeUndefined();
  expect(await tools.check('unknown', {})).toBeUndefined();
});

test('a thrown or rejected store refusal rolls back before the host returns the same outcome', async () => {
  const failure = refusalOf('conflict', 'write refused');
  const request = { kind: 'define', document: { name: 'Note', fields: [{ name: 'title', typeRef: { name: 'string' } }] } } as const;
  const trace: string[] = [];
  const store: Store = {
    queued: () => [],
    due: () => [],
    events: () => [],
    begin() { trace.push('begin'); },
    read: () => ({ live: [] }),
    apply() { trace.push('apply'); throw new RefusalError(failure); },
    commit() { trace.push('commit'); },
    rollback() { trace.push('rollback'); },
  };
  const expected: Outcome = { ok: false, refusal: failure };
  expect(serve(handler, store, request, context)).toEqual(expected);
  expect(trace).toEqual(['begin', 'apply', 'rollback']);
  trace.length = 0;
  const promised: AsyncStore = {
    ...store,
    apply: async unit => store.apply(unit),
    rollback: async () => { await Promise.resolve(); store.rollback(); },
  };
  expect(await serveAsync(handler, promised, request, context)).toEqual(expected);
  expect(trace).toEqual(['begin', 'apply', 'rollback']);
});

test('AsyncDev restores the namespace and keeps its queue usable after rejected operations', async () => {
  const trace: string[] = [];
  let active = 'default';
  const failedRead = new Error('read failed');
  const failedDrain = new Error('drain failed');
  const store: AsyncStore = {
    namespace: async () => active,
    async setNamespace(name) {
      await Promise.resolve();
      active = name;
      trace.push('select ' + name);
    },
    begin() { trace.push('begin ' + active); },
    async read() { throw failedRead; },
    async rollback() {
      await Promise.resolve();
      trace.push('rollback ' + active);
    },
    commit() { trace.push('commit ' + active); },
    apply: () => true,
    async queued() { throw failedDrain; },
    due: () => [],
    events() { trace.push('events ' + active); return []; },
  };
  const dev = new AsyncDev(handler, store);
  const results = await Promise.allSettled([
    dev.run(caller, { kind: 'types' }, 'r1', undefined, 'first'),
    dev.runDue('other'),
    dev.eventsHead('last'),
  ]);
  expect(results).toEqual([
    { status: 'rejected', reason: failedRead },
    { status: 'rejected', reason: failedDrain },
    { status: 'fulfilled', value: 0 },
  ]);
  expect(trace).toEqual([
    'select first', 'begin first', 'rollback first',
    'select other', 'select first',
    'select last', 'events last',
  ]);
});
