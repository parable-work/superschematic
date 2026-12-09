/*
fixture-event-sinks-api's event sinks end to end (#1096), run by
TestGeneratedEventSinksEndToEnd with API_DIR set to the materialized
package, CREATE_SQL to fixture-schedules-db's Postgres create.sql and
SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database. The behavior worker
ProblemWakeUps runs in process over the generated repositories of
fixture-schedules-db (createOrm), in a schema of the test's own, its queues
as the API's package generates them (problemWakeUpsQueues: Problem's
deadlines, changes and events) under the runtime's runWorker, with a host
dispatcher of the test's own and no Workers: the API's package declares
none.

A Problem implements Schedules. A wake-up is set through the repository by a
caller holding problems.schedule, and its deadline's message is made due
with SQL; the worker fires it through the behaviors' core, which writes the
run event to the table's event queue in the fire's transaction. The schema
binds that event to two sinks, which the worker runs in one transaction
that first spends its claim of the event: the operation
ProblemActions.schedulesReportRun, as the worker
(fixture-event-sinks-api/ProblemWakeUps, holding problems.schedule), with
the run's name, number and attempt from the payload and the outcome told;
then the host sink wake, with a ProblemWoke built from the event. The test's
handler of wake records each delivery and fails while the test says so.

What the operation wrote is read back with listSchedules: lastOutcome is
told once the transaction committed, and absent when it rolled back.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { postgresQueue, uuidToDb } from '@superschematic/http-runtime/postgres';
import { eventSinkDispatcher, eventSinkQueue, type EventSinkDelivery } from '@superschematic/http-runtime/event-sinks';
import { runWorker, type WorkerQueue } from '@superschematic/http-runtime/worker';
import { createOrm } from '@schemas/fixture-schedules-db-types/orm';
import { problemEventQueue } from '@schemas/fixture-schedules-db-types/queues';
import { parseIdentityUUID } from 'superscalar/scalars';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
if (!apiDir || !createSQL || !dsn) throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL are required');
const { problemWakeUpsQueues, problemWakeUpsEventSinks } = await import(`${apiDir}/index.ts`);

/** The caller who sets the wake-ups: a person holding problems.schedule. */
const agent = { subject: parseIdentityUUID(crypto.randomUUID())!, permissions: ['problems.schedule'] };

const logger = {
  debug() {},
  info() {},
  warn() {},
  error() {},
  child() {
    return logger;
  },
};

/** What the host sink wake is handed, as the schema's ProblemWoke types it. */
interface Woke {
  readonly problem: string;
  readonly schedule: string;
  readonly run: number;
  readonly kind: string;
  readonly firedAt: number;
  readonly nextAt?: number;
  readonly event: string;
  readonly source: string;
}

/** Every delivery the host's handler of wake got, in the order it got them. */
const delivered: EventSinkDelivery<'wake', Woke>[] = [];
/** How many of the next deliveries the handler fails. */
let failing = 0;

/** The host's dispatcher, as the test writes it: wake records the delivery, and fails it while the test says so. */
const sinks = eventSinkDispatcher<{ wake: Woke }>({
  async wake(delivery) {
    delivered.push(delivery);
    if (failing > 0) {
      failing--;
      throw new Error('the host was down');
    }
  },
});

const schema = `event_sinks_ts_${process.hrtime.bigint()}`;
let admin: pg.Client;
let pool: pg.Pool;
let orm: ReturnType<typeof createOrm>;

beforeAll(async () => {
  admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  await admin.query(`CREATE SCHEMA ${schema}`);
  pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 6 });
  await pool.query(readFileSync(createSQL, 'utf8'));
  orm = createOrm(pool);
});

afterAll(async () => {
  await pool?.end();
  await admin?.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  await admin?.end();
});

let problems = 0;
/** A problem of its own, created through the repository: open. Its key. */
async function newProblem(): Promise<string> {
  const row = (await orm.problem.createOne({ title: `Problem ${++problems}` } as never)) as unknown as Record<string, any>;
  return row.id as string;
}

/** Sets a wake-up of a problem a minute on, as the agent: what it answers. */
async function setWakeUp(id: string, name: string): Promise<Record<string, any>> {
  return (await (orm.problem as any).schedules.setSchedule(id, { name, after: 60_000 }, { caller: agent })) as Record<string, any>;
}

/** A schedule of a problem as listSchedules reads it, as the agent. */
async function listed(id: string, name: string): Promise<Record<string, any> | undefined> {
  const page = (await (orm.problem as any).schedules.listSchedules(id, { name }, { caller: agent })) as { items: Record<string, any>[] };
  return page.items[0];
}

/** A problem's event messages, every state, in the order written. */
async function events(id: string): Promise<{ id: string; state: string; attempts: number; lastError: string | null; kind: string }[]> {
  const { rows } = await pool.query(`SELECT id::text AS id, state, attempts, last_error, kind FROM problem_event_queue WHERE row_key = $1 ORDER BY created_at, id`, [uuidToDb(id)]);
  return rows.map(row => ({ id: String(row.id), state: String(row.state), attempts: Number(row.attempts), lastError: row.last_error === null ? null : String(row.last_error), kind: String(row.kind) }));
}

/** Makes a problem's live deadline message of a schedule due now with SQL: the escape hatch an operator has. */
async function makeDue(id: string, name: string): Promise<void> {
  const { rowCount } = await pool.query(`UPDATE problem_deadline_queue SET due_at = now() WHERE row_key = $1 AND name = $2 AND state IN ('ready', 'claimed')`, [uuidToDb(id), name]);
  expect(rowCount).toBe(1);
}

/** Makes a problem's failed event message due now with SQL. */
async function retryNow(eventId: string): Promise<void> {
  const { rowCount } = await pool.query(`UPDATE problem_event_queue SET due_at = now() WHERE id = $1`, [eventId]);
  expect(rowCount).toBe(1);
}

/** The deliveries the handler got of a problem. */
const deliveredOf = (id: string) => delivered.filter(delivery => delivery.payload.problem === id);

const sleep = (ms: number) => new Promise(resolve => setTimeout(resolve, ms));

/** The worker's queues as the API's package generates them, with the host's dispatcher. */
const generated = (dispatcher: unknown = sinks) => problemWakeUpsQueues(pool, orm, dispatcher, logger as never) as WorkerQueue[];

/** Runs queues until done holds, asking every 100 ms for at most fifteen seconds, then stops them. */
async function workUntil(queues: WorkerQueue[], done: () => Promise<boolean>): Promise<void> {
  const stop = new AbortController();
  const running = Promise.all(queues.map(queue => runWorker(queue, { signal: stop.signal, concurrency: 2, idleMs: 100, graceMs: 2000 })));
  try {
    const deadline = Date.now() + 15_000;
    while (!(await done()) && Date.now() < deadline) await sleep(100);
  } finally {
    stop.abort();
    await running;
  }
  expect(await done()).toBe(true);
}

/** Whether a problem's one event failed once and waits to be tried again. */
const failedOnce = (id: string) => async () => (await events(id)).some(event => event.attempts === 1 && event.state === 'ready');

describe("a problem's wake-up events on fixture-event-sinks-api, dispatched by the sinks its schema declares", () => {
  test("a run event is dispatched by its sinks: the operation reports the run told as the worker, then the host sink wake is handed its declared payload, and both commit with the event's completion", async () => {
    const id = await newProblem();
    const set = await setWakeUp(id, 'nudge');
    await makeDue(id, 'nudge');
    await workUntil(generated(), async () => (await listed(id, 'nudge'))?.lastOutcome === 'told' && (await events(id)).length === 0);
    // The operation ran through the behaviors' core as the worker: the run
    // holds the outcome the sink's constant names.
    expect(await listed(id, 'nudge')).toMatchObject({ name: 'nudge', state: 'finished', runs: 1, attempt: 1, lastOutcome: 'told' });
    // The host got the event once, with the payload the schema declares:
    // the key in its wire form, the payload's fields under the names the
    // map gives them, the constant, and no nextAt, which an after has none of.
    const got = deliveredOf(id);
    expect(got).toHaveLength(1);
    expect(got[0]).toMatchObject({ sink: 'wake', worker: 'ProblemWakeUps', table: 'Problem', use: 'Schedules', kind: 'run', key: id, at: set.nextAt, attempt: 1 });
    expect(got[0]!.payload).toEqual({ problem: id, schedule: 'nudge', run: 1, kind: 'after', firedAt: set.nextAt, event: got[0]!.eventId, source: 'schedules' });
    expect(got[0]!.eventId).toMatch(/\S/u);
    // The completion committed with them: the event's message is gone.
    expect(await events(id)).toEqual([]);
  });

  test("a host sink that fails rolls the operation's write back with the event's completion, and the event is delivered again with the same event id", async () => {
    const id = await newProblem();
    await setWakeUp(id, 'flaky');
    failing = 1;
    await makeDue(id, 'flaky');
    await workUntil(generated(), failedOnce(id));
    expect(failing).toBe(0);
    // The host was called, after the operation: its failure rolled the
    // operation's write back, so the run holds no outcome, and the event's
    // message is still there, failed once with the host's words.
    const first = deliveredOf(id);
    expect(first).toHaveLength(1);
    const fired = await listed(id, 'flaky');
    expect(fired).toMatchObject({ state: 'finished', runs: 1, attempt: 1 });
    expect(fired!.lastOutcome).toBeUndefined();
    const [failed, ...more] = await events(id);
    expect(more).toEqual([]);
    expect(failed).toMatchObject({ state: 'ready', attempts: 1, kind: 'run' });
    expect(failed!.lastError).toContain('the host was down');
    expect(first[0]!.eventId).toBe(failed!.id);
    // Tried again, the same event: the same id, by which a host tells the
    // repeat, and this time both commit.
    await retryNow(failed!.id);
    await workUntil(generated(), async () => (await listed(id, 'flaky'))?.lastOutcome === 'told' && (await events(id)).length === 0);
    const both = deliveredOf(id);
    expect(both.map(delivery => delivery.eventId)).toEqual([failed!.id, failed!.id]);
    expect(both.map(delivery => delivery.attempt)).toEqual([1, 2]);
    expect(both[1]!.payload).toEqual(both[0]!.payload);
  });

  test('a host that registers no handler for the sink fails the event by name, and nothing of it is kept', async () => {
    const id = await newProblem();
    await setWakeUp(id, 'deaf');
    await makeDue(id, 'deaf');
    const before = delivered.length;
    await workUntil(generated(eventSinkDispatcher({})), failedOnce(id));
    expect(delivered).toHaveLength(before);
    const [failed] = await events(id);
    expect(failed!.lastError).toContain('no handler is registered for the host sink "wake"');
    expect(failed!.lastError).toContain('behavior worker ProblemWakeUps: event run of Schedules on Problem');
    // The operation ran before the host sink was looked for, and was rolled back.
    expect((await listed(id, 'deaf'))!.lastOutcome).toBeUndefined();
  });

  test("an operation the behaviors' core refuses the worker fails the event before any host sink hears of it", async () => {
    const id = await newProblem();
    await setWakeUp(id, 'barred');
    await makeDue(id, 'barred');
    // The deadline's fire, by the generated queues, as the worker it is.
    await workUntil(generated().slice(0, 2), async () => (await events(id)).length === 1);
    // The same sinks, run as a caller that holds no permission: the core
    // checks reportRun's problems.schedule against the sinks' caller, and
    // refuses.
    const powerless = { ...problemWakeUpsEventSinks, caller: { subject: 'fixture-event-sinks-api/ProblemWakeUps', permissions: [] } };
    const before = delivered.length;
    await workUntil([eventSinkQueue(postgresQueue(pool, problemEventQueue) as never, orm, powerless, { dispatcher: sinks })], failedOnce(id));
    expect(delivered).toHaveLength(before);
    const [failed] = await events(id);
    expect(failed).toMatchObject({ state: 'ready', attempts: 1 });
    expect(failed!.lastError).toMatch(/problems\.schedule|forbidden|permission/iu);
    expect((await listed(id, 'barred'))!.lastOutcome).toBeUndefined();
  });

  test('a worker built from the descriptors and the repositories alone dispatches the event', async () => {
    const id = await newProblem();
    const set = await setWakeUp(id, 'plain');
    await makeDue(id, 'plain');
    await workUntil(generated().slice(0, 2), async () => (await events(id)).length === 1);
    const [queued] = await events(id);
    await workUntil(
      [eventSinkQueue(postgresQueue(pool, problemEventQueue) as never, orm, problemWakeUpsEventSinks, { dispatcher: sinks, logger: logger as never })],
      async () => (await listed(id, 'plain'))?.lastOutcome === 'told' && (await events(id)).length === 0
    );
    const got = deliveredOf(id);
    expect(got).toHaveLength(1);
    expect(got[0]).toMatchObject({ sink: 'wake', eventId: queued!.id, key: id, at: set.nextAt });
    expect(got[0]!.payload).toEqual({ problem: id, schedule: 'plain', run: 1, kind: 'after', firedAt: set.nextAt, event: queued!.id, source: 'schedules' });
  });
});
