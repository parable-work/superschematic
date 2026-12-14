// Development mode on Workers (D117, #590): the handler's wasm32 module,
// which @superschematic/rules-handler ships and a Worker imports as a
// WebAssembly.Module, loaded in a Worker and driven by the package's entry,
// which imports nothing, over MemoryStore and over workerd's own D1
// (./d1), as a Worker deployed with a D1 binding runs it. Its test handler:
//   - replays rules-dev's store session (runtime/engine/testdata/rules-dev/
//     session.json) over each store, every answer the Rust host's, its
//     refusals among them: a create of an id the table holds is refused as
//     a conflict from inside D1's batch;
//   - runs a Ticket's deadline when the clock passes it, after the request
//     that follows, and serves a row through dev.http, its ETag the row's
//     version;
//   - on D1, runs again a request whose read another writer moved before
//     its batch: the batch's fence fails it whole, and the second run reads
//     the other writer's row and writes on it.
import handlerWasm from './superschematic_rules_handler_wasm.wasm';
import session from '../../../../../../engine/testdata/rules-dev/session.json';
import { AsyncDev, loadHandler, MemoryStore, serveAsync, type AsyncStore, type Caller, type HandlerModule, type HandlerRequest } from '../../../../../../rules-handler/typescript/dist/index.js';
import { D1Store, openDev, type D1Database } from '../../../../../../rules-handler/typescript/dist/d1.js';

const HOUR = 3_600_000;
const caller: Caller = { subject: 'alice', permissions: ['orders'] };
const ticket = {
  name: 'Ticket',
  behaviors: [
    { name: 'Workflow', field: 'status', config: { states: ['open', 'closed'], transitions: [{ from: 'open', to: 'closed' }] } },
    { name: 'Timers', config: { deadlines: { respond: { start: { create: true }, afterMs: HOUR, then: { transition: 'closed' } } } } },
  ],
  fields: [{ name: 'title', typeRef: { name: 'string' } }],
};

function check(cond: unknown, msg: string): asserts cond {
  if (!cond) throw new Error(msg);
}

/** Whether two JSON values are one value, members in any order. */
function same(a: unknown, b: unknown): boolean {
  if (Array.isArray(a)) return Array.isArray(b) && a.length === b.length && a.every((item, i) => same(item, b[i]));
  if (a !== null && typeof a === 'object') {
    if (b === null || typeof b !== 'object' || Array.isArray(b)) return false;
    const entries = Object.entries(a as Record<string, unknown>);
    return entries.length === Object.keys(b).length && entries.every(([name, value]) => name in b && same(value, (b as Record<string, unknown>)[name]));
  }
  return a === b;
}

interface Session {
  caller: Caller;
  now: number;
  steps: { request: HandlerRequest; context: { request: string; id: string }; answer: unknown }[];
}

async function replay(handler: HandlerModule, store: AsyncStore, name: string): Promise<void> {
  const { caller: as, now, steps } = session as unknown as Session;
  for (const [n, step] of steps.entries()) {
    const outcome = await serveAsync(handler, store, step.request, { caller: as, now, ...step.context });
    const answer = outcome.ok ? { ok: outcome.response } : { refused: outcome.refusal };
    check(same(answer, step.answer), `${name}: session step ${n}: ${JSON.stringify(answer)}, want ${JSON.stringify(step.answer)}`);
  }
}

// Each in a namespace of its own, apart from the session's rows.
async function deadlines(dev: AsyncDev, clock: { now: number }, name: string): Promise<void> {
  const ns = 'tickets';
  await dev.request(caller, { kind: 'define', document: ticket }, ns);
  await dev.request(caller, { kind: 'publish', type: 'Ticket' }, ns);
  const id = String((await dev.request(caller, { kind: 'create', type: 'Ticket', data: { title: 't' } }, ns)).id);
  clock.now += HOUR;
  check((await dev.request(caller, { kind: 'get', type: 'Ticket', id }, ns)).status === 'open', `${name}: the deadline ran before its request answered`);
  check((await dev.request(caller, { kind: 'get', type: 'Ticket', id }, ns)).status === 'closed', `${name}: the deadline did not run`);
  const got = await dev.http(new Request(`http://dev.test/namespaces/${ns}/schemas/Ticket/instances/${id}`, { headers: { 'x-superschematic-subject': 'alice' } }));
  check(got.status === 200, `${name}: GET status ${got.status}`);
  check(got.headers.get('etag') === '"2"', `${name}: ETag ${got.headers.get('etag')}`);
  check(((await got.json()) as { data: { status: string } }).data.status === 'closed', `${name}: the routed row`);
}

async function race(handler: HandlerModule, db: D1Database): Promise<void> {
  const dev = await openDev(db, { handler, clock: () => 1_000_000, drain: 'whenAsked' });
  const store = dev.store as D1Store;
  const ns = 'race';
  await dev.request(caller, { kind: 'define', document: ticket }, ns);
  await dev.request(caller, { kind: 'publish', type: 'Ticket' }, ns);
  const id = String((await dev.request(caller, { kind: 'create', type: 'Ticket', data: { title: 'a' } }, ns)).id);
  let moved = false;
  let applied = 0;
  const racing: AsyncStore = {
    due: now => store.due(now),
    queued: () => store.queued(),
    events: after => store.events(after),
    begin: () => store.begin(),
    commit: () => store.commit(),
    rollback: () => store.rollback(),
    read: async request => {
      const answer = await store.read(request);
      if (!moved && request.kind === 'row') {
        moved = true;
        await db.prepare("UPDATE dev_instances SET data = json_set(data, '$.title', 'b'), version = version + 1 WHERE id = ?1").bind(id).all();
      }
      return answer;
    },
    apply: async unit => {
      applied++;
      return store.apply(unit);
    },
  };
  const outcome = await serveAsync(handler, racing, { kind: 'operation', type: 'Ticket', id, use: '', operation: 'transition', params: { to: 'closed' } }, { caller, now: 1_000_000, request: 'r1', id: '00000000-0000-4000-8000-000000000001', namespace: ns });
  check(outcome.ok && same(outcome.response, { from: 'open', to: 'closed' }), `the raced transition: ${JSON.stringify(outcome)}`);
  check(applied === 2, `the raced transition applied ${applied} times, want 2`);
  const row = await dev.request(caller, { kind: 'get', type: 'Ticket', id }, ns);
  check(row.title === 'b' && row.status === 'closed', `the raced row: ${JSON.stringify(row)}`);
}

export default {
  async test(_controller: unknown, env: { DB: D1Database }): Promise<void> {
    const handler = await loadHandler(handlerWasm as unknown as WebAssembly.Module);

    await replay(handler, new MemoryStore(), 'MemoryStore');
    const memory = { now: 1_000_000 };
    await deadlines(new AsyncDev(handler, new MemoryStore(), { clock: () => memory.now }), memory, 'MemoryStore');

    await replay(handler, await D1Store.open(env.DB, handler.layout()), 'D1');
    const d1 = { now: 1_000_000 };
    await deadlines(await openDev(env.DB, { handler, clock: () => d1.now }), d1, 'D1');
    await race(handler, env.DB);
  },
};
