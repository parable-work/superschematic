import { Database } from 'bun:sqlite';
import { describe, expect, test } from 'bun:test';
import { DatabaseSync } from 'node:sqlite';
import { HttpProblem, problemBody } from './problem';
import {
  MAX_ATTEMPTS,
  RulesRefusal,
  busyRefusal,
  execute,
  lazyCore,
  postgresRulesStore,
  readRow,
  runCreate,
  runDeadline,
  runDelete,
  runOperation,
  runTableOperation,
  runUpdate,
  withRulesCore,
  type CoreAnswers,
  type CoreCommand,
  type CoreStep,
  type CoreTypeSpec,
  type RulesCore,
  type RulesHost,
  type RulesLayout,
  type RulesStatement,
  type RulesStore,
} from './rules';
import { setProcessQueueWaker } from './queue-wake';
import { rulesCore } from './rules.testing';
import { databaseError } from './database-error';
import { uuidToDb } from './uuid';

// The adapter's host loop over an in-memory transaction (a store that
// records what it is asked and answers from a row it holds), with the
// core of this checkout and with cores a test writes, so no database is
// needed: rules-store.test.ts runs the same loop against bun:sqlite and
// Postgres, and rules-transcript.test.ts replays the recorded scenarios.

const flow = {
  states: ['draft', 'paid', 'shipped'],
  initial: 'draft',
  transitions: [
    { from: 'draft', to: 'paid' },
    { from: 'paid', to: 'shipped', permission: 'orders.ship' },
  ],
};

const spec: CoreTypeSpec = { name: 'Order', uses: [{ behavior: 'Workflow', config: flow, anchor: { field: 'status' } }] };

/** Order, as the generator writes its layout: status a Workflow, a UUID key. */
const layout: RulesLayout = {
  types: {
    Order: {
      type: 'Order',
      table: 'order',
      key: { field: 'id', column: 'id', type: 'Identity.UUID' },
      version: '_version',
      own: [{ field: 'title', column: 'title', type: 'string' }],
      uses: [
        {
          id: 'status',
          behavior: 'Workflow',
          anchor: 'status',
          fields: [
            { name: 'status', field: 'status', column: 'status', type: 'string', value: true },
            { name: 'enteredAt', field: 'statusEnteredAt', column: 'status_entered_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
          ],
          operations: [{ name: 'transition', writes: true }],
        },
      ],
      spec,
    },
  },
};

/** A UUID key in its two forms: base62 on the wire and in the core, hyphenated in the column. */
const key = '6fe1XoZ0UJpMNNdUOSMC2X';
const keyColumn = 'db360f43-5530-c407-56da-9cd8e0c971dd';

/** A key no row of a memory store holds. */
const absent = '1fe1XoZ0UJpMNNdUOSMC2X';

interface Recorded {
  readonly queries: { text: string; values: readonly unknown[] }[];
  readonly applied: (readonly RulesStatement[])[];
  readonly locks: string[];
}

/**
 * A transaction in memory: a query of a row answers the row it holds (or
 * none), an existence probe answers whether it holds one, and apply
 * answers what applies says for each attempt, true unless it says
 * otherwise.
 */
function memoryStore(dialect: 'postgres' | 'sqlite', row: Record<string, unknown> | undefined, applies: boolean[] = []): { store: RulesStore; recorded: Recorded } {
  const recorded: Recorded = { queries: [], applied: [], locks: [] };
  const store: RulesStore = {
    dialect,
    async query(text, values) {
      recorded.queries.push({ text, values });
      if (text.includes('LIMIT 1') || text.startsWith('SELECT 1 AS one')) return row ? [{ one: 1 }] : [];
      return row ? [row] : [];
    },
    async apply(statements) {
      recorded.applied.push(statements);
      return applies[recorded.applied.length - 1] ?? true;
    },
    async lock(lockKey) {
      recorded.locks.push(lockKey);
    },
  };
  return { store, recorded };
}

/** Order's row as Postgres reads it: the selected columns under their aliases, a TIMESTAMPTZ a Date, a BIGINT a string. */
const draftRow = { c0: 'Desk', c1: 'draft', c2: new Date(1000), v: '1' };

const alice = { subject: 'alice', permissions: [] };

const transition = (to: string): CoreCommand => ({
  caller: alice,
  now: 2000,
  request: 'r2',
  action: { kind: 'operation', key, useId: 'status', operation: 'transition', params: { to } },
});

describe.skipIf(rulesCore === undefined)('the host loop on the core', () => {
  const host = (store: RulesStore): RulesHost => ({ core: rulesCore!, layout, store, now: () => 5000, request: () => 'req' });

  test('a create inserts the key, the own fields and the owned columns Workflow initializes, fenced to one row', async () => {
    const { store, recorded } = memoryStore('postgres', undefined);
    const created = await runCreate(host(store), 'Order', { title: 'Desk' }, alice, { id: key });
    expect(created).toBe(key);
    expect(recorded.queries).toEqual([{ text: 'SELECT 1 AS one FROM "order" WHERE "id" = $1', values: [keyColumn] }]);
    expect(recorded.applied).toEqual([
      [
        {
          text: 'INSERT INTO "order" ("id", "title", "status", "status_entered_at") VALUES ($1, $2, $3, $4)',
          values: [keyColumn, 'Desk', 'draft', new Date(5000)],
          expect: 1,
        },
      ],
    ]);
  });

  test('a create with no id gets a UUID key in its wire form, and its own columns as the caller encoded them', async () => {
    const { store, recorded } = memoryStore('sqlite', undefined);
    const created = await runCreate(host(store), 'Order', { title: 'Desk' }, alice, { ownColumns: { title: 'Desk', created_by: 'u1' } });
    expect(created).toMatch(/^[0-9A-Za-z]{1,22}$/);
    const insert = recorded.applied[0]![0]!;
    expect(insert.text).toBe('INSERT INTO "order" ("id", "title", "created_by", "status", "status_entered_at") VALUES (?1, ?2, ?3, ?4, ?5)');
    expect(insert.values.slice(1)).toEqual(['Desk', 'u1', 'draft', new Date(5000).toISOString()]);
  });

  test('an operation reads its row by its key, converting each column to the core, and writes it held to its version', async () => {
    const { store, recorded } = memoryStore('postgres', draftRow);
    const h = host(store);
    expect(await readRow(h, 'Order', key)).toEqual({ own: { title: 'Desk' }, owned: { status: { status: 'draft', enteredAt: 1000 } }, version: 1 });
    recorded.queries.length = 0;
    const result = await execute(h, 'Order', transition('paid'), { ownColumns: { updated_at: new Date(7) } });
    expect(result).toEqual({
      changes: {
        rows: [{ kind: 'update', type: 'Order', key, expectedVersion: 1, own: {}, owned: { status: { status: 'paid', enteredAt: 2000 } } }],
        subRows: [],
        events: [],
        deadlines: [],
        result: { from: 'draft', to: 'paid' },
      },
      result: { from: 'draft', to: 'paid' },
      key,
      attempts: 1,
    });
    expect(recorded.queries).toEqual([
      { text: 'SELECT "title" AS c0, "status" AS c1, "status_entered_at" AS c2, "_version" AS v FROM "order" WHERE "id" = $1', values: [keyColumn] },
    ]);
    expect(recorded.applied).toEqual([
      [
        {
          text: 'UPDATE "order" SET "updated_at" = $1, "status" = $2, "status_entered_at" = $3, "_version" = "_version" + 1 WHERE "id" = $4 AND "_version" = $5',
          values: [new Date(7), 'paid', new Date(2000), keyColumn, 1],
          expect: 1,
        },
      ],
    ]);
  });

  test('a row that moved runs the command again from fresh state, and one that keeps moving is refused as busy', async () => {
    const once = memoryStore('postgres', draftRow, [false]);
    const result = await execute(host(once.store), 'Order', transition('paid'));
    expect(result.attempts).toBe(2);
    // Each attempt read the row afresh.
    expect(once.recorded.queries).toHaveLength(2);

    const always = memoryStore('postgres', draftRow, Array(MAX_ATTEMPTS).fill(false));
    let thrown: unknown;
    try {
      await execute(host(always.store), 'Order', transition('paid'));
    } catch (error) {
      thrown = error;
    }
    expect(thrown).toBeInstanceOf(RulesRefusal);
    const refusal = (thrown as RulesRefusal).refusal;
    expect(refusal).toEqual(busyRefusal('Order', { ...transition('paid') }, MAX_ATTEMPTS));
    expect(refusal.message).toBe(
      `transition of Order ${key}: the row kept moving while the command ran; it ran 8 times and nothing was written, so it may be tried again`
    );
    expect(always.recorded.applied).toHaveLength(MAX_ATTEMPTS);
  });

  test("a refusal is the core's whole, thrown as the runtime's problem, and writes nothing", async () => {
    const { store, recorded } = memoryStore('postgres', draftRow);
    let thrown: unknown;
    try {
      await runOperation(host(store), 'Order', key, 'status', 'transition', { to: 'shipped' }, alice);
    } catch (error) {
      thrown = error;
    }
    expect(thrown).toBeInstanceOf(RulesRefusal);
    expect(thrown).toBeInstanceOf(HttpProblem);
    const problem = thrown as RulesRefusal;
    expect(problem.status).toBe(409);
    expect(problem.code).toBe('vetoed');
    expect(problem.class).toBe('BehaviorVetoError');
    expect(problem.message).toBe(`behavior Workflow vetoes transition of Order ${key}: no transition leads from draft to shipped; from draft it can move to paid`);
    expect(problem.details).toEqual(problem.refusal.details);
    expect((problem.details as { vetoCode: string }).vetoCode).toBe('transition_not_allowed');
    // Served, the problem keeps the engine's class beside its code.
    const body = problemBody(problem, 'req-1');
    expect(body).toMatchObject({ status: 409, code: 'vetoed', class: 'BehaviorVetoError', details: problem.details });
    expect(recorded.applied).toEqual([]);
  });

  test('an update that names an owned field is refused: the anchor in the core words, another owned field in the same shape', async () => {
    const { store } = memoryStore('postgres', draftRow);
    const refusedWith = async (patch: Record<string, unknown>) => {
      try {
        await runUpdate(host(store), 'Order', key, patch, alice);
      } catch (error) {
        return (error as RulesRefusal).refusal;
      }
      throw new Error('not refused');
    };
    expect(await refusedWith({ status: 'paid' })).toEqual({
      code: 'invalid_instance',
      status: 422,
      class: 'InstanceValidationError',
      message: "Order: status: status is behavior Workflow's field: only its operations change it",
      details: { issues: [{ path: 'status', rule: 'owned', message: "status is behavior Workflow's field: only its operations change it" }] },
    });
    expect(await refusedWith({ statusEnteredAt: null })).toEqual({
      code: 'invalid_instance',
      status: 422,
      class: 'InstanceValidationError',
      message: "Order: statusEnteredAt: statusEnteredAt is behavior Workflow's field: only its operations change it",
      details: { issues: [{ path: 'statusEnteredAt', rule: 'owned', message: "statusEnteredAt is behavior Workflow's field: only its operations change it" }] },
    });
  });

  test('a create of a key the table holds is refused as conflict before anything is applied', async () => {
    const { store, recorded } = memoryStore('postgres', draftRow);
    await expect(runCreate(host(store), 'Order', { title: 'Desk' }, alice, { id: key })).rejects.toMatchObject({
      refusal: { code: 'conflict', status: 409, class: 'EngineError', message: `Order ${key} already exists` },
    });
    expect(recorded.applied).toEqual([]);
  });

  test("a key that is no UUID, for a UUID-keyed table, is the caller's invalid_argument, worded as the Go and Rust adapters word it, and nothing is read or written (#587)", async () => {
    const { store, recorded } = memoryStore('postgres', draftRow);
    const refused = { code: 'invalid_argument', status: 400, class: 'EngineError', message: `Order's key "o-1" is no UUID, hyphenated or base62` };
    await expect(readRow(host(store), 'Order', 'o-1')).rejects.toMatchObject(refused);
    await expect(runOperation(host(store), 'Order', 'o-1', 'status', 'transition', { to: 'paid' }, alice)).rejects.toMatchObject(refused);
    await expect(runDelete(host(store), 'Order', 'o-1', alice)).rejects.toMatchObject(refused);
    expect(recorded.queries).toEqual([]);
    expect(recorded.applied).toEqual([]);
  });

  test('a type the layout lacks is refused as internal', async () => {
    const { store } = memoryStore('postgres', draftRow);
    await expect(execute(host(store), 'Invoice', transition('paid'))).rejects.toMatchObject({
      refusal: { code: 'internal', status: 500, class: 'Error', message: 'rules: the behaviors\' layout has no type Invoice; it holds Order' },
    });
  });

  test("a malformed layout is refused as the Go and Rust adapters refuse it (#587)", async () => {
    const order = layout.types.Order!;
    const cases: [RulesLayout, string][] = [
      [{ types: { Invoice: order } }, "rules: the behaviors' layout holds type Order under Invoice"],
      [{ types: { Order: { ...order, table: '' } } }, "rules: the behaviors' layout's type Order names no table or key column"],
      [{ types: { Order: { ...order, key: { ...order.key, column: '' } } } }, "rules: the behaviors' layout's type Order names no table or key column"],
      [{ types: { Order: { ...order, version: '' } } }, "rules: the behaviors' layout's type Order composes behaviors and names no version column"],
    ];
    for (const [malformed, message] of cases) {
      const { store } = memoryStore('postgres', draftRow);
      await expect(execute({ core: rulesCore!, layout: malformed, store, now: () => 5000, request: () => 'req' }, 'Order', transition('paid'))).rejects.toMatchObject({
        refusal: { code: 'internal', status: 500, message },
      });
    }
  });

  test('a SQLite row reads its ISO text as epoch milliseconds, a NULL column as absent, and its version as a number', async () => {
    const { store } = memoryStore('sqlite', { c0: 'Desk', c1: 'paid', c2: null, v: 3 });
    expect(await readRow(host(store), 'Order', key)).toEqual({ own: { title: 'Desk' }, owned: { status: { status: 'paid' } }, version: 3 });
    const iso = memoryStore('sqlite', { c0: null, c1: null, c2: new Date(1234).toISOString(), v: 1 });
    expect(await readRow(host(iso.store), 'Order', key)).toEqual({ own: {}, owned: { status: { enteredAt: 1234 } }, version: 1 });
  });

  test("a layout's declarations are handed to the core before its check, once, and a declarative behavior then runs on the table (D103 step 5)", async () => {
    const tally = {
      name: 'test.Tally',
      fields: [{ name: 'count', type: 'Generic.Int64' }],
      operations: [{ name: 'add', paramsSchema: { type: 'object', additionalProperties: false }, resultSchema: { type: 'object' }, writes: true }],
      rules: {
        operations: { add: { effects: [{ adjust: { count: 1 } }], result: { count: { field: 'count' } } } },
        derived: {},
      },
    };
    const counter: RulesLayout = {
      types: {
        Counter: {
          type: 'Counter',
          table: 'counter',
          key: { field: 'id', column: 'id', type: 'Identity.UUID' },
          version: '_version',
          own: [],
          uses: [
            {
              id: 'test.Tally',
              behavior: 'test.Tally',
              member: 'testTally',
              fields: [{ name: 'count', field: 'testTallyCount', column: 'test_tally_count', type: 'Generic.Int64' }],
              operations: [{ name: 'add', writes: true }],
            },
          ],
          spec: { name: 'Counter', uses: [{ behavior: 'test.Tally', anchor: 'type' }] },
        },
      },
      declarations: [tally],
    };
    const handed: (readonly object[])[] = [];
    const declaring: RulesCore = {
      run: (s, c, a) => rulesCore!.run(s, c, a),
      check: specs => rulesCore!.check!(specs),
      declare: declarations => (handed.push(declarations), rulesCore!.declare!(declarations)),
    };
    const { store, recorded } = memoryStore('postgres', { c0: '2', v: '1' });
    const h: RulesHost = { core: declaring, layout: counter, store, request: () => 'req' };
    const add: CoreCommand = { caller: alice, now: 2000, request: 'r2', action: { kind: 'operation', key, useId: 'test.Tally', operation: 'add', params: {} } };
    for (let i = 0; i < 2; i++) {
      expect(await runOperation(h, 'Counter', key, 'test.Tally', 'add', {}, alice)).toEqual({ count: 3 });
    }
    expect(handed).toEqual([[tally]]);
    expect(recorded.applied.at(-1)?.[0]?.text).toContain('"test_tally_count" = $');
    expect((await execute(h, 'Counter', add)).result).toEqual({ count: 3 });
  });

  test("a layout's spec the core refuses refuses every command on its type, checked once", async () => {
    const broken: RulesLayout = { types: { Order: { ...layout.types.Order!, spec: { name: 'Order', uses: [{ behavior: 'Workflow', config: { states: [] }, anchor: { field: 'status' } }] } } } };
    let checks = 0;
    const counting: RulesCore = { run: (s, c, a) => rulesCore!.run(s, c, a), check: specs => (checks++, rulesCore!.check!(specs)) };
    const { store } = memoryStore('postgres', draftRow);
    const h: RulesHost = { core: counting, layout: broken, store };
    for (let i = 0; i < 2; i++) {
      await expect(execute(h, 'Order', transition('paid'))).rejects.toMatchObject({ refusal: { code: 'invalid_schema', status: 422 } });
    }
    expect(checks).toBe(1);
  });
});

/** A core that answers each run with the next step of steps, recording the answers it was given. */
function scripted(steps: CoreStep[]): { core: RulesCore; answers: CoreAnswers[] } {
  const answers: CoreAnswers[] = [];
  let at = 0;
  return {
    answers,
    core: {
      run(_spec, _command, given) {
        answers.push(JSON.parse(JSON.stringify(given ?? {})));
        return steps[Math.min(at++, steps.length - 1)]!;
      },
    },
  };
}

describe('the host loop on any core', () => {
  const changed = (extra: Record<string, unknown>): CoreStep =>
    ({ done: { changed: { rows: [], subRows: [], events: [], deadlines: [], result: null, ...extra } } }) as CoreStep;

  test("each row a unit writes wakes its table's change queue once, which its trigger writes, and a row a change found gone none (D145)", async () => {
    const hearing: RulesLayout = {
      types: { Order: { ...layout.types.Order!, changes: { queue: 'OrderChange', table: 'order_change_queue', rowKey: 'row_key', write: 'write', at: 'at', before: 'before', after: 'after' } } },
    };
    const woken: { queue: string; dueAt: number | undefined }[] = [];
    setProcessQueueWaker({ enqueued: async (queue, dueAt) => void woken.push({ queue, dueAt }), settled: async () => {} });
    try {
      const update = { kind: 'update', type: 'Order', key, expectedVersion: 1, own: { title: 'Chair' }, owned: {} };
      const { core } = scripted([changed({ rows: [update, { ...update, own: { title: 'Stool' } }] })]);
      await execute({ core, layout: hearing, store: memoryStore('postgres', draftRow).store }, 'Order', transition('paid'));
      expect(woken).toEqual([{ queue: 'OrderChange', dueAt: undefined }]);
      woken.length = 0;
      // A row the change found gone is no write; a unit that does not
      // apply wakes nothing.
      await execute({ core: scripted([changed({ rows: [{ kind: 'gone', type: 'Order', key }] })]).core, layout: hearing, store: memoryStore('postgres', draftRow).store }, 'Order', transition('paid'));
      expect(woken).toEqual([]);
      const moving = memoryStore('postgres', draftRow, Array(MAX_ATTEMPTS).fill(false)).store;
      await expect(execute({ core, layout: hearing, store: moving }, 'Order', transition('paid'))).rejects.toMatchObject({ refusal: { code: 'busy' } });
      expect(woken).toEqual([]);
      // A host whose wakes is false wakes nothing; one on a SQLite store
      // that sets none, the generated repositories' on SQLite and D1, wakes.
      await execute({ core: scripted([changed({ rows: [update] })]).core, layout: hearing, store: memoryStore('sqlite', draftRow).store, wakes: false }, 'Order', transition('paid'));
      expect(woken).toEqual([]);
      await execute({ core: scripted([changed({ rows: [update] })]).core, layout: hearing, store: memoryStore('sqlite', draftRow).store }, 'Order', transition('paid'));
      expect(woken).toEqual([{ queue: 'OrderChange', dueAt: undefined }]);
    } finally {
      setProcessQueueWaker(undefined);
    }
  });

  test("an update of another row's own or owned fields sets its table's updatedAt to the database's clock, and the command's own row takes its caller's nowColumns alone (#818)", async () => {
    const stamping: RulesLayout = { types: { Order: { ...layout.types.Order!, updatedAt: 'updated_at' } } };
    const own = { kind: 'update', type: 'Order', expectedVersion: 1, owned: {} };
    const { core } = scripted([
      changed({
        rows: [
          { ...own, key, own: { title: 'Chair' } },
          { ...own, key: absent, own: { title: 'Shelf' } },
          { kind: 'update', type: 'Order', key: absent, expectedVersion: 2, own: {}, owned: { status: { status: 'paid', enteredAt: 2000 } } },
        ],
      }),
    ]);
    for (const [dialect, now] of [
      ['postgres', 'statement_timestamp()'],
      ['sqlite', "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"],
    ] as const) {
      const { store, recorded } = memoryStore(dialect, draftRow);
      await execute({ core, layout: stamping, store }, 'Order', transition('paid'));
      expect(recorded.applied[0]!.map(statement => statement.text.replace(/\$(\d+)|\?(\d+)/g, '?'))).toEqual([
        'UPDATE "order" SET "title" = ?, "_version" = "_version" + 1 WHERE "id" = ? AND "_version" = ?',
        `UPDATE "order" SET "title" = ?, "updated_at" = ${now}, "_version" = "_version" + 1 WHERE "id" = ? AND "_version" = ?`,
        `UPDATE "order" SET "status" = ?, "status_entered_at" = ?, "updated_at" = ${now}, "_version" = "_version" + 1 WHERE "id" = ? AND "_version" = ?`,
      ]);
    }
  });

  test("a constraint's refusal keeps a Collaborative merge in its draft, whatever the database's code for it (#697, #1348)", async () => {
    const drafted: RulesLayout = {
      types: { Order: { ...layout.types.Order!, uses: [{ id: 'draft', behavior: 'Collaborative', fields: [], operations: [{ name: 'applyUpdate', writes: true }] }] } },
    };
    const refusedBy = async (error: unknown): Promise<unknown> => {
      const deferred: unknown[] = [];
      const core: RulesCore = {
        run(_spec, command) {
          const { params } = (command as CoreCommand).action as { params: Record<string, unknown> };
          if (params._deferCommitReason !== undefined) deferred.push(params._deferCommitReason);
          return changed({ result: 'ok' });
        },
      };
      const { store } = memoryStore('postgres', draftRow);
      let applies = 0;
      const refusing: RulesStore = {
        ...store,
        apply: async () => {
          if (applies++ === 0) throw error;
          return true;
        },
      };
      await execute({ core, layout: drafted, store: refusing }, 'Order', {
        ...transition('paid'),
        action: { kind: 'operation', key, useId: 'draft', operation: 'applyUpdate', params: { update: '' } },
      });
      return deferred;
    };
    const coded = (message: string, code: string): Error => Object.assign(new Error(message), { code });
    const errors: Error[] = ['23000', '23001', '23502', '23503', '23505', '23514', '23P01'].map(code => coded(`refused as ${code}`, code));
    // The file's own errors, through each driver, and D1's, which is a text.
    const script = "CREATE TABLE t (a INTEGER UNIQUE CHECK (a <> 2)); CREATE TRIGGER mine BEFORE INSERT ON t WHEN NEW.a = 3 BEGIN SELECT RAISE(ABORT, 'not three'); END; INSERT INTO t VALUES (1);";
    for (const raw of [new Database(':memory:'), new DatabaseSync(':memory:')]) {
      raw.exec(script);
      for (const value of [1, 2, 3]) {
        try {
          raw.prepare('INSERT INTO t VALUES (?)').run(value);
        } catch (error) {
          errors.push(error as Error);
        }
      }
      raw.close();
    }
    errors.push(new Error('D1_ERROR: UNIQUE constraint failed: t.a: SQLITE_CONSTRAINT'), new Error('D1_ERROR: not three: SQLITE_CONSTRAINT'));
    expect(errors.length).toBe(15);
    for (const error of errors) expect(await refusedBy(error)).toEqual([{ code: 'db_constraint', message: error.message }]);
    for (const error of [coded('no such column', '42703'), coded('locked', 'SQLITE_BUSY'), Object.assign(new Error('locked'), { code: 'ERR_SQLITE_ERROR', errcode: 5 })]) {
      await expect(refusedBy(error)).rejects.toBe(error);
    }
    // Another transaction's lock is busy, and keeps the database's error for
    // a batch to run again for (#1360).
    for (const code of ['40001', '40P01', '55P03', '57014']) {
      const error = coded('held', code);
      const refusal = await refusedBy(error).then(
        () => undefined,
        thrown => thrown as RulesRefusal
      );
      expect(refusal).toBeInstanceOf(RulesRefusal);
      expect([refusal!.code, refusal!.status, databaseError(refusal)?.code]).toEqual(['busy', 503, code]);
    }
  });

  test('a lock is taken once and each read records the locks held when it was made', async () => {
    const { core, answers } = scripted([{ read: [{ kind: 'row', type: 'Order', key }] }, { lock: ['Stock/s1'] }, { read: [{ kind: 'row', type: 'Order', key }] }, changed({ result: 'ok' })]);
    const { store, recorded } = memoryStore('postgres', draftRow);
    const result = await execute({ core, layout, store }, 'Order', transition('paid'));
    expect(result.result).toBe('ok');
    expect(recorded.locks).toEqual(['Stock/s1']);
    expect(answers.map(a => ({ held: a.reads?.map(r => r.held), locks: a.locks }))).toEqual([
      { held: [], locks: [] },
      { held: [0], locks: [] },
      { held: [0], locks: ['Stock/s1'] },
      // The read asked again replaces the one made before the lock.
      { held: [1], locks: ['Stock/s1'] },
    ]);
  });

  test("a store whose locks are fenced gets first in the unit a check of each read made under a lock, a soft-deletable table's live rows alone", async () => {
    const steps: CoreStep[] = [
      { read: [{ kind: 'spec', type: 'Order' }] },
      { lock: ['Stock/s1'] },
      { read: [{ kind: 'row', type: 'Order', key }, { kind: 'row', type: 'Order', key: absent }, { kind: 'hasRows', type: 'Order' }, { kind: 'spec', type: 'Order' }] },
      changed({ rows: [{ kind: 'update', type: 'Order', key, expectedVersion: 1, own: { title: 'Chair' }, owned: {} }] }),
    ];
    const live: RulesLayout = { types: { Order: { ...layout.types.Order!, live: { column: 'deleted_at' } } } };
    const { store, recorded } = memoryStore('sqlite', draftRow);
    const { core } = scripted(steps);
    // The memory store answers every row read with draftRow; absent is
    // read by a key no row of the store's holds.
    const fenced: RulesStore = {
      ...store,
      locks: 'fenced',
      async query(text, values) {
        return values[0] === uuidToDb(absent) ? [] : store.query(text, values);
      },
    };
    await execute({ core, layout: live, store: fenced }, 'Order', transition('paid'));
    expect(recorded.locks).toEqual(['Stock/s1']);
    const [unit] = recorded.applied;
    expect(unit!.slice(0, 3)).toEqual([
      { text: 'EXISTS (SELECT 1 FROM "order" WHERE "id" = ?1 AND "_version" = ?2 AND "deleted_at" IS NULL)', values: [keyColumn, 1], check: true },
      { text: 'NOT EXISTS (SELECT 1 FROM "order" WHERE "id" = ?1 AND "deleted_at" IS NULL)', values: [uuidToDb(absent)], check: true },
      { text: 'EXISTS (SELECT 1 FROM "order" WHERE "deleted_at" IS NULL)', values: [], check: true },
    ]);
    expect(unit![3]).toMatchObject({ text: expect.stringMatching(/^UPDATE "order" SET .* WHERE "id" = \?\d+ AND "_version" = \?\d+ AND "deleted_at" IS NULL$/), expect: 1 });
    expect(unit).toHaveLength(4);

    // A store that holds its locks gets no check.
    const held = memoryStore('postgres', draftRow);
    await execute({ core: scripted(steps).core, layout: live, store: held.store }, 'Order', transition('paid'));
    expect(held.recorded.applied[0]!.every(statement => !statement.check)).toBe(true);
  });

  test('a read of whether a type has rows and of its spec answer from the store and the layout', async () => {
    const { core, answers } = scripted([{ read: [{ kind: 'hasRows', type: 'Order' }, { kind: 'spec', type: 'Order' }, { kind: 'spec', type: 'Ghost' }] }, changed({})]);
    const { store } = memoryStore('postgres', draftRow);
    await execute({ core, layout, store }, 'Order', transition('paid'));
    expect(answers[1]!.reads!.map(r => r.answer)).toEqual([{ hasRows: true }, { spec }, { spec: null }]);
  });

  test("a composing read answers the layout's types that compose the behavior, in name order (D77's primitive 3)", async () => {
    const basket: CoreTypeSpec = { ...spec, name: 'Basket' };
    const note: CoreTypeSpec = { name: 'Note' };
    const three: RulesLayout = {
      types: {
        Order: layout.types.Order!,
        Note: { ...layout.types.Order!, type: 'Note', table: 'note', uses: [], spec: note },
        Basket: { ...layout.types.Order!, type: 'Basket', table: 'basket', spec: basket },
      },
    };
    const { core, answers } = scripted([{ read: [{ kind: 'composing', behavior: 'Workflow' }, { kind: 'composing', behavior: 'Comments' }] }, changed({})]);
    const { store } = memoryStore('postgres', draftRow);
    await execute({ core, layout: three, store }, 'Order', transition('paid'));
    expect(answers[1]!.reads!.map(r => r.answer)).toEqual([{ specs: [basket, spec] }, { specs: [] }]);
  });

  test('a read, a step or a write of a kind the adapter does not take refuses the command as internal', async () => {
    const { store } = memoryStore('postgres', draftRow);
    const refusalOf = async (steps: CoreStep[]) => {
      try {
        await execute({ core: scripted(steps).core, layout, store }, 'Order', transition('paid'));
      } catch (error) {
        return (error as RulesRefusal).refusal;
      }
      throw new Error('not refused');
    };
    expect((await refusalOf([{ read: [{ kind: 'sum', type: 'Order' } as never] }])).message).toContain('answers no read of this kind');
    expect((await refusalOf([{ wait: 1 } as never])).message).toContain("the core's step is of a kind");
    expect((await refusalOf([changed({ rows: [{ kind: 'touch', type: 'Order', key }] })])).message).toContain('takes no row write of this kind');
    // An event of a row whose table keeps no event queue (D104).
    const events = await refusalOf([changed({ events: [{ row: { type: 'Order', key }, kind: 'paid', useId: 'status', payload: {} }] })]);
    expect(events).toEqual({
      code: 'internal',
      status: 500,
      class: 'Error',
      message: `rules: transition of Order emits paid of status on Order ${key}, and Order's table order keeps no event queue in the behaviors' layout: a behavior whose declaration lists its events gives its table one (D104)`,
    });
    const ref = { type: 'Order', key };
    expect((await refusalOf([changed({ subRows: [{ row: ref, useId: 'status', table: 'notes', key: 'n', change: { kind: 'delete' } }] })])).message).toBe(
      "rules: Order's use status (Workflow) keeps no table notes in the behaviors' layout"
    );
    expect((await refusalOf([changed({ deadlines: [{ kind: 'clear', row: ref, useId: 'status', name: 'late' }] })])).message).toBe(
      "rules: Order keeps no deadline queue in the behaviors' layout, and a change set arms or runs a deadline of it"
    );
    expect((await refusalOf([{ read: [{ kind: 'hasRows', type: 'Order' }] }])).message).toContain('still asked for reads or locks after 256 rounds');
  });

  /** Order with a sub-table of notes on its status use, and a deadline queue. */
  const keeping: RulesLayout = {
    types: {
      Order: {
        ...layout.types.Order!,
        uses: [
          {
            ...layout.types.Order!.uses[0]!,
            tables: [
              {
                name: 'notes',
                table: 'order_status_notes',
                row: 'order_id',
                key: { name: 'name', field: 'name', column: 'name', type: 'string' },
                fields: [
                  { name: 'at', field: 'at', column: 'at', type: 'Temporal.DateTime', convert: 'epochMillis' },
                  { name: 'seen', field: 'seen', column: 'seen', type: 'boolean' },
                ],
              },
            ],
          },
        ],
        deadlines: { queue: 'OrderDeadline', table: 'order_deadline_queue', rowKey: 'row_key', use: 'use_id', name: 'name', at: 'at', payload: 'payload' },
      },
    },
  };

  test("a unit writes the row, then its sub-table rows, then its deadlines, and a delete then the row's messages and sub-table rows", async () => {
    const ref = { type: 'Order', key };
    const steps: CoreStep[] = [
      changed({
        rows: [{ kind: 'update', type: 'Order', key, expectedVersion: 1, own: {}, owned: {} }],
        subRows: [
          { row: ref, useId: 'status', table: 'notes', key: 'a', change: { kind: 'insert', values: { seen: false, at: 5000 } } },
          { row: ref, useId: 'status', table: 'notes', key: 'b', change: { kind: 'update', values: { seen: true } } },
          { row: ref, useId: 'status', table: 'notes', key: 'c', change: { kind: 'update', values: {} } },
          { row: ref, useId: 'status', table: 'notes', key: 'd', change: { kind: 'delete' } },
        ],
        deadlines: [
          { kind: 'arm', row: ref, useId: 'status', name: 'late', at: 9000, payload: null },
          { kind: 'clear', row: ref, useId: 'status', name: 'early' },
        ],
      }),
    ];
    for (const dialect of ['sqlite', 'postgres'] as const) {
      const { store, recorded } = memoryStore(dialect, draftRow);
      await execute({ core: scripted(steps).core, layout: keeping, store }, 'Order', transition('paid'));
      const unit = recorded.applied[0]!.map(({ text, values, expect }) => ({ text, values, expect }));
      expect(unit[0]!.text).toStartWith('UPDATE "order" SET');
      const sqlite = dialect === 'sqlite';
      const at5000 = sqlite ? new Date(5000).toISOString() : new Date(5000);
      expect(unit.slice(1)).toEqual(
        sqlite
          ? [
              { text: 'INSERT INTO "order_status_notes" ("order_id", "name", "at", "seen") VALUES (?1, ?2, ?3, ?4) ON CONFLICT ("order_id", "name") DO NOTHING', values: [keyColumn, 'a', at5000, 0], expect: 1 },
              { text: 'UPDATE "order_status_notes" SET "seen" = ?3 WHERE "order_id" = ?1 AND "name" = ?2', values: [keyColumn, 'b', 1], expect: 1 },
              { text: 'DELETE FROM "order_status_notes" WHERE "order_id" = ?1 AND "name" = ?2', values: [keyColumn, 'd'], expect: 1 },
              { text: `DELETE FROM "order_deadline_queue" WHERE "row_key" = ?1 AND "use_id" = ?2 AND "name" = ?3`, values: [keyColumn, 'status', 'late'], expect: undefined },
              {
                text: `INSERT INTO "order_deadline_queue" ("row_key", "use_id", "name", "at", "payload", "due_at") VALUES (?1, ?2, ?3, ?4, ?5, strftime('%Y-%m-%dT%H:%M:%fZ', ?4 / 1000.0, 'unixepoch'))`,
                values: [keyColumn, 'status', 'late', 9000, null],
                expect: undefined,
              },
              { text: `DELETE FROM "order_deadline_queue" WHERE "row_key" = ?1 AND "use_id" = ?2 AND "name" = ?3`, values: [keyColumn, 'status', 'early'], expect: undefined },
            ]
          : [
              { text: 'INSERT INTO "order_status_notes" ("order_id", "name", "at", "seen") VALUES ($1, $2, $3, $4) ON CONFLICT ("order_id", "name") DO NOTHING', values: [keyColumn, 'a', at5000, false], expect: 1 },
              { text: 'UPDATE "order_status_notes" SET "seen" = $3 WHERE "order_id" = $1 AND "name" = $2', values: [keyColumn, 'b', true], expect: 1 },
              { text: 'DELETE FROM "order_status_notes" WHERE "order_id" = $1 AND "name" = $2', values: [keyColumn, 'd'], expect: 1 },
              { text: `DELETE FROM "order_deadline_queue" WHERE "row_key" = $1 AND "use_id" = $2 AND "name" = $3`, values: [keyColumn, 'status', 'late'], expect: undefined },
              {
                text: 'INSERT INTO "order_deadline_queue" ("row_key", "use_id", "name", "at", "payload", "due_at") VALUES ($1, $2, $3, $4, $5::jsonb, to_timestamp($4::bigint / 1000.0))',
                values: [keyColumn, 'status', 'late', 9000, null],
                expect: undefined,
              },
              { text: `DELETE FROM "order_deadline_queue" WHERE "row_key" = $1 AND "use_id" = $2 AND "name" = $3`, values: [keyColumn, 'status', 'early'], expect: undefined },
            ]
      );
    }

    // A delete leaves out the deleted row's sub-table rows and deadlines,
    // and deletes its messages and, hard, its sub-table rows after it.
    const { store, recorded } = memoryStore('postgres', draftRow);
    const deleting = scripted([
      changed({
        rows: [{ kind: 'delete', type: 'Order', key, expectedVersion: 1 }],
        subRows: [{ row: ref, useId: 'status', table: 'notes', key: 'a', change: { kind: 'delete' } }],
        deadlines: [{ kind: 'clear', row: ref, useId: 'status', name: 'late' }],
      }),
    ]);
    await execute({ core: deleting.core, layout: keeping, store }, 'Order', transition('paid'));
    expect(recorded.applied[0]!.map(statement => statement.text)).toEqual([
      'DELETE FROM "order" WHERE "id" = $1 AND "_version" = $2',
      'DELETE FROM "order_deadline_queue" WHERE "row_key" = $1',
      'DELETE FROM "order_status_notes" WHERE "order_id" = $1',
    ]);
  });

  test("a deadline's not_found spends its claim as gone only when its row or its use is gone", async () => {
    const claim = { id: '0b9c6f0e-5d55-4f2a-9a43-6a1f3c0c1001', token: '6c1d4a77-0a5e-4d43-8c6a-2a5c7e3d2002' };
    const notFound = (message: string): CoreStep => ({ done: { refused: { code: 'not_found', status: 404, class: 'EngineError', message } } }) as CoreStep;
    const due = (useId: string) => ({ key, useId, name: 'late', at: 4000, payload: null });
    const spend = 'DELETE FROM "order_deadline_queue" WHERE "id" = $1::uuid AND "claim_token" = $2::uuid AND "state" = \'claimed\'';

    // The row is gone: the claim is spent alone.
    const gone = memoryStore('postgres', undefined);
    const run = await runDeadline({ core: scripted([notFound(`Order ${key} not found`)]).core, layout: keeping, store: gone.store, now: () => 5000 }, 'Order', due('status'), alice, { claim });
    expect(run).toMatchObject({ ran: false, why: 'gone', refusal: { code: 'not_found' } });
    expect(gone.recorded.applied.map(unit => unit.map(statement => statement.text))).toEqual([[spend]]);

    // The use is gone, the row there: the same.
    const lapsed = memoryStore('postgres', draftRow);
    expect(await runDeadline({ core: scripted([notFound('no use Lapsed')]).core, layout: keeping, store: lapsed.store, now: () => 5000 }, 'Order', due('Lapsed'), alice, { claim })).toMatchObject({ ran: false, why: 'gone' });

    // Both there: a not_found of something a rule reached is the run's
    // refusal, and nothing is spent, so the worker fails the message.
    const there = memoryStore('postgres', draftRow);
    await expect(runDeadline({ core: scripted([notFound('Shelf 7 not found')]).core, layout: keeping, store: there.store, now: () => 5000 }, 'Order', due('status'), alice, { claim })).rejects.toMatchObject({
      refusal: { code: 'not_found', message: 'Shelf 7 not found' },
    });
    expect(there.recorded.applied).toEqual([]);
  });

  test('a sub-table row value the layout has no field for, the key among them, refuses the command as internal', async () => {
    const ref = { type: 'Order', key };
    for (const name of ['name', 'colour']) {
      const { store } = memoryStore('postgres', draftRow);
      const { core } = scripted([changed({ rows: [], subRows: [{ row: ref, useId: 'status', table: 'notes', key: 'a', change: { kind: 'insert', values: { [name]: 'x' } } }] })]);
      await expect(execute({ core, layout: keeping, store }, 'Order', transition('paid'))).rejects.toMatchObject({ refusal: { code: 'internal', message: `rules: sub-table order_status_notes has no field ${name}` } });
    }
  });

  test('a read of sub-table rows under a lock is held to its row version on a store whose locks are fenced, refused when the run read no row of it under the lock, and is answered on one that holds them', async () => {
    const subRows = { kind: 'subRows' as const, type: 'Order', key, useId: 'status', table: 'notes' };
    const steps: CoreStep[] = [{ lock: ['Order/x'] }, { read: [subRows] }, changed({})];
    const fenced = memoryStore('sqlite', { k: 'a', c0: '1970-01-01T00:00:07.000Z', c1: 1 });
    await expect(execute({ core: scripted(steps).core, layout: keeping, store: { ...fenced.store, locks: 'fenced' } }, 'Order', transition('paid'))).rejects.toMatchObject({
      refusal: { code: 'internal', message: `rules: a read under a lock of sub-table rows of Order ${key} is held to its row's version, and the run read no row of it under the lock (D103)` },
    });
    const held = memoryStore('postgres', { k: 'a', c0: new Date(7000), c1: true });
    const { core, answers } = scripted(steps);
    await execute({ core, layout: keeping, store: held.store }, 'Order', transition('paid'));
    expect(answers[2]!.reads![0]!.answer).toEqual({ subRows: [{ key: 'a', values: { at: 7000, seen: true } }] });
    expect(held.recorded.queries.at(-1)).toEqual({ text: 'SELECT "name" AS k, "at" AS c0, "seen" AS c1 FROM "order_status_notes" WHERE "order_id" = $1 ORDER BY "name" COLLATE "C"', values: [keyColumn] });
  });

  test('a command gets the host request id once, for every attempt', async () => {
    const seen: (string | undefined)[] = [];
    const core: RulesCore = {
      run(_spec, command) {
        seen.push(command.request);
        return { done: { changed: { rows: [{ kind: 'delete', type: 'Order', key, expectedVersion: 1 }], subRows: [], events: [], deadlines: [], result: null } } };
      },
    };
    let requests = 0;
    const { store } = memoryStore('postgres', draftRow, [false, true]);
    const { request: _, ...unnamed } = transition('paid');
    await execute({ core, layout, store, request: () => `r${++requests}` }, 'Order', unnamed);
    expect(seen).toEqual(['r1', 'r1']);
  });
});

describe('the Postgres store', () => {
  /** A connection that records each statement, answering each with rowCounts in turn (1 unless said). */
  function connection(rowCounts: (number | Error)[] = []) {
    const statements: string[] = [];
    let at = 0;
    return {
      statements,
      queryable: {
        async query(config: { text: string; values: unknown[] }) {
          statements.push(config.text);
          if (/^(SAVEPOINT|RELEASE|ROLLBACK)/.test(config.text) || config.text.startsWith('SELECT')) return { rows: [], rowCount: 0 };
          const count = rowCounts[at++] ?? 1;
          if (count instanceof Error) throw count;
          return { rows: [], rowCount: count };
        },
      },
    };
  }
  const update = (n: number): RulesStatement => ({ text: `UPDATE t SET v = ${n}`, values: [], expect: 1 });

  test('applies a unit in a savepoint it releases', async () => {
    const { queryable, statements } = connection();
    expect(await postgresRulesStore(queryable).apply([update(1), update(2)])).toBe(true);
    expect(statements).toEqual(['SAVEPOINT rules_apply', 'UPDATE t SET v = 1', 'UPDATE t SET v = 2', 'RELEASE SAVEPOINT rules_apply']);
  });

  test('rolls the unit back and answers false when a statement changes other than the rows it expects', async () => {
    const { queryable, statements } = connection([1, 0]);
    expect(await postgresRulesStore(queryable).apply([update(1), update(2), update(3)])).toBe(false);
    expect(statements).toEqual(['SAVEPOINT rules_apply', 'UPDATE t SET v = 1', 'UPDATE t SET v = 2', 'ROLLBACK TO SAVEPOINT rules_apply', 'RELEASE SAVEPOINT rules_apply']);
  });

  test('rolls the unit back and throws a failure of the database', async () => {
    const { queryable, statements } = connection([new Error('deadlock detected')]);
    await expect(postgresRulesStore(queryable).apply([update(1)])).rejects.toThrow('deadlock detected');
    expect(statements).toEqual(['SAVEPOINT rules_apply', 'UPDATE t SET v = 1', 'ROLLBACK TO SAVEPOINT rules_apply', 'RELEASE SAVEPOINT rules_apply']);
  });

  test('checks a condition as a select of it, and rolls the unit back when it is false', async () => {
    const statements: string[] = [];
    const queryable = {
      async query(config: { text: string; values: unknown[] }) {
        statements.push(config.text);
        if (config.text.startsWith('SELECT (')) return { rows: [{ held: config.values[0] === 'kept' }], rowCount: 1 };
        return { rows: [], rowCount: 1 };
      },
    };
    const check = (key: string): RulesStatement => ({ text: 'EXISTS (SELECT 1 FROM t WHERE id = $1)', values: [key], check: true });
    expect(await postgresRulesStore(queryable).apply([check('kept'), update(1)])).toBe(true);
    expect(await postgresRulesStore(queryable).apply([check('moved'), update(2)])).toBe(false);
    expect(statements).toEqual([
      'SAVEPOINT rules_apply',
      'SELECT (EXISTS (SELECT 1 FROM t WHERE id = $1)) AS held',
      'UPDATE t SET v = 1',
      'RELEASE SAVEPOINT rules_apply',
      'SAVEPOINT rules_apply',
      'SELECT (EXISTS (SELECT 1 FROM t WHERE id = $1)) AS held',
      'ROLLBACK TO SAVEPOINT rules_apply',
      'RELEASE SAVEPOINT rules_apply',
    ]);
  });

  test("takes a lock as the transaction's advisory lock on the key's hash, and applies an empty unit without a savepoint", async () => {
    const { queryable, statements } = connection();
    const store = postgresRulesStore(queryable);
    await store.lock('Stock/sku-1');
    expect(await store.apply([])).toBe(true);
    expect(statements).toEqual(['SELECT pg_advisory_xact_lock(hashtextextended($1, 0))']);
  });
});

describe('the repositories', () => {
  test('lazyCore makes its core on first use, once', () => {
    let made = 0;
    const inner: RulesCore = { run: () => ({ read: [] }) };
    const lazy = lazyCore(() => (made++, inner));
    expect(made).toBe(0);
    lazy.run(spec, transition('paid'));
    lazy.run(spec, transition('paid'));
    expect(made).toBe(1);
    expect(lazy.check?.([spec])).toEqual([null]);
  });

  test('withRulesCore keeps the options createOrm takes and the core they name', () => {
    const named: RulesCore = { run: () => ({ read: [] }) };
    expect(withRulesCore('u1', () => named).user).toBe('u1');
    expect(withRulesCore(null, () => named).user).toBeNull();
    expect(withRulesCore({ user: 'u2', rules: named }, () => ({ run: () => ({ lock: [] }) })).rules).toBe(named);
    expect(withRulesCore(undefined, () => named).rules).not.toBe(named);
  });
});

describe.skipIf(rulesCore === undefined)('behavior table fences (D119)', () => {
  const fencedLayout: RulesLayout = {
    types: {
      Order: {
        ...layout.types.Order!,
        live: { column: 'deleted_at' },
        own: [
          { field: 'title', column: 'title', type: 'string' },
          { field: 'note', column: 'note', type: 'string' },
          { field: 'revision', column: 'revision', type: 'Generic.Int64' },
          { field: 'rowFence', column: 'row_fence', type: 'Generic.Int64' },
        ],
        fences: [
          { column: 'revision', covers: ['title', 'status', 'deleted_at'] },
          { column: 'row_fence' },
        ],
      },
    },
  };
  const fencedRow = { c0: 'Desk', c1: null, c2: '0', c3: '0', c4: 'draft', c5: new Date(1000), v: '1' };
  const fencedHost = (store: RulesStore): RulesHost => ({ core: rulesCore!, layout: fencedLayout, store, now: () => 5000, request: () => 'req' });

  test('an update advances covered fences and row-wide fences, skips uncovered ones, and skips explicit ownColumns fence writes', async () => {
    // Covered own column: bumps revision and row_fence.
    const covered = memoryStore('postgres', fencedRow);
    await runUpdate(fencedHost(covered.store), 'Order', key, { title: 'Oak Desk' }, alice);
    const coveredSQL = covered.recorded.applied[0]![0]!.text;
    expect(coveredSQL).toContain('"revision" = "revision" + 1');
    expect(coveredSQL).toContain('"row_fence" = "row_fence" + 1');

    // Uncovered own column: skips revision, bumps row_fence.
    const uncovered = memoryStore('postgres', fencedRow);
    await runUpdate(fencedHost(uncovered.store), 'Order', key, { note: 'fragile' }, alice);
    const uncoveredSQL = uncovered.recorded.applied[0]![0]!.text;
    expect(uncoveredSQL).not.toContain('"revision" = "revision" + 1');
    expect(uncoveredSQL).toContain('"row_fence" = "row_fence" + 1');

    // Behavior operation touching covered owned column (status): bumps revision and row_fence.
    const op = memoryStore('postgres', fencedRow);
    await runOperation(fencedHost(op.store), 'Order', key, 'status', 'transition', { to: 'paid' }, alice);
    const opSQL = op.recorded.applied[0]![0]!.text;
    expect(opSQL).toContain('"revision" = "revision" + 1');
    expect(opSQL).toContain('"row_fence" = "row_fence" + 1');

    // Explicit ownColumns write of revision (e.g. CAS): writes revision once, does not double-bump it.
    const driven = memoryStore('postgres', fencedRow);
    await runUpdate(fencedHost(driven.store), 'Order', key, { title: 'Pine Desk' }, alice, { ownColumns: { title: 'Pine Desk', revision: 2 } });
    const drivenSQL = driven.recorded.applied[0]![0]!.text;
    expect(drivenSQL).toContain('"revision" = $2');
    expect(drivenSQL).not.toContain('"revision" = "revision" + 1');
    expect(drivenSQL).toContain('"row_fence" = "row_fence" + 1');
  });

  test('a soft delete advances fences covering deleted_at and row-wide fences', async () => {
    const soft = memoryStore('sqlite', fencedRow);
    await runDelete(fencedHost(soft.store), 'Order', key, alice, { softDelete: { deleted_at: '2026-01-01T00:00:00.000Z' } });
    const softSQL = soft.recorded.applied[0]![0]!.text;
    expect(softSQL).toContain('"deleted_at" = ?1');
    expect(softSQL).toContain('"revision" = "revision" + 1');
    expect(softSQL).toContain('"row_fence" = "row_fence" + 1');
  });
});

describe('optional parameter explicit null vs absent parity (D104)', () => {
  test('runOperation and runTableOperation preserve explicit null while omitting undefined', async () => {
    const seen: unknown[] = [];
    const capturingCore: RulesCore = {
      run(_spec, command) {
        const wire = JSON.parse(JSON.stringify(command)) as { action: { params: unknown } };
        seen.push(wire.action.params);
        return { done: { changed: { rows: [], subRows: [], sharedRows: [], deadlines: [], events: [], signals: [], result: { ok: true } } } };
      },
    };
    const poolLayout: RulesLayout = {
      types: {
        Account: {
          type: 'Account',
          table: 'account',
          key: { field: 'id', column: 'id', type: 'Identity.UUID' },
          version: '_version',
          own: [
            { field: 'vendor', column: 'vendor', type: 'string' },
            { field: 'rank', column: 'rank', type: 'Generic.Int64' },
          ],
          uses: [{ id: 'Pool', behavior: 'Pool', fields: [], operations: [{ name: 'pick', writes: false, table: true }] }],
          spec: { name: 'Account', uses: [{ behavior: 'Pool', config: { order: 'rank' } }] },
        },
        Desk: {
          type: 'Desk',
          table: 'desk',
          key: { field: 'id', column: 'id', type: 'Identity.UUID' },
          version: '_version',
          own: [],
          uses: [{ id: 'Calendar', behavior: 'Calendar', fields: [], operations: [{ name: 'setOpeningHours', writes: true }] }],
          spec: { name: 'Desk', uses: [{ behavior: 'Calendar', config: {} }] },
        },
      },
    };
    const { store } = memoryStore('postgres', undefined);
    const host: RulesHost = { core: capturingCore, layout: poolLayout, store, now: () => 5000, request: () => 'req' };

    // Table operation (Pool.pick): explicit null stays null; undefined is omitted.
    await runTableOperation(host, 'Account', 'Pool', 'pick', { match: { rank: null, vendor: undefined, kind: 'account' } }, alice);
    expect(seen[0]).toEqual({ match: { rank: null, kind: 'account' } });
    expect('rank' in (seen[0] as { match: Record<string, unknown> }).match).toBe(true);
    expect('vendor' in (seen[0] as { match: Record<string, unknown> }).match).toBe(false);

    // Row operation (Calendar.setOpeningHours): explicit null stays null; undefined is omitted.
    await runOperation(host, 'Desk', key, 'Calendar', 'setOpeningHours', { hours: undefined, timeZone: null }, alice);
    expect(seen[1]).toEqual({ timeZone: null });
    expect('timeZone' in (seen[1] as Record<string, unknown>)).toBe(true);
    expect('hours' in (seen[1] as Record<string, unknown>)).toBe(false);
  });
});
