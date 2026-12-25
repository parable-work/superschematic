import { afterEach, describe, expect, test } from 'bun:test';
import { createHash } from 'node:crypto';
import {
  BINDING_WAKE_COVER_MS,
  BINDING_WAKE_HORIZON_MS,
  HTTP_WAKE_HORIZON_MS,
  parseQueueWakes,
  QUEUE_WAKES_VARIABLE,
  queueWakeKey,
  queueWaker,
  queueWakesSettled,
  setProcessQueueWaker,
  wakeAfterEnqueue,
  WAKE_INTERVAL_MS,
  wakeRunId,
  type QueueWake,
  type QueueWakeHost,
} from './queue-wake';
import { ormOf } from './orm-postgres';
import type { Clauses, OrmDefinition, OrmPool, OrmQueryable, TableDefinition, TableStatements } from './orm';
import { rowFeatureMembers, type AttachmentsDefinition, type RowFeatureHost } from './rowfeatures';
import { execute, type RulesCore, type RulesHost, type RulesLayout, type RulesStore } from './rules';

describe('a binding wake (D151)', () => {
  /** A Workflow binding that records each run it is asked to create, and refuses an id it holds. */
  function workflow() {
    const runs: { id: string; dueAt: number }[] = [];
    return {
      runs,
      create: async (options: { id: string; params: { dueAt: number } }) => {
        if (runs.some(r => r.id === options.id)) throw new Error(`instance.already_exists: ${options.id}`);
        runs.push({ id: options.id, dueAt: options.params.dueAt });
        return {};
      },
    };
  }

  test("it starts a run of the worker's Workflow for a message due before the next firing, named for its due second, and none past it", async () => {
    const wake = workflow();
    const warnings: string[] = [];
    const state = { now: 1_000_000 };
    const host: QueueWakeHost = {
      fetch: async () => {
        throw new Error('no HTTP');
      },
      now: () => state.now,
      warn: message => void warnings.push(message),
      binding: name => (name === 'WAKE_TICKETS' ? wake : undefined),
    };
    const waker = queueWaker(parseQueueWakes(JSON.stringify({ TicketDeadline: [{ binding: 'WAKE_TICKETS' }], TicketEvent: [{ binding: 'WAKE_TICKETS' }], Other: [{ binding: 'MISSING' }] })), host);
    // An event, due at once.
    await waker.enqueued('TicketEvent');
    expect(wake.runs).toEqual([{ id: wakeRunId(1_000_000), dueAt: 1_000_000 }]);
    // A deadline a few seconds on is covered by that run's drain, within the interval.
    await waker.enqueued('TicketDeadline', 1_000_000 + BINDING_WAKE_COVER_MS);
    expect(wake.runs).toHaveLength(1);
    // One past the cover starts a run of its own, due when it is.
    await waker.enqueued('TicketDeadline', 1_030_000);
    expect(wake.runs[1]).toEqual({ id: 'due-1030', dueAt: 1_030_000 });
    // One past the next firing starts none: the firing finds it.
    await waker.enqueued('TicketDeadline', 1_000_000 + BINDING_WAKE_HORIZON_MS + 1);
    expect(wake.runs).toHaveLength(2);
    // After the interval the same second is asked for again, and the run that exists is no failure.
    state.now += WAKE_INTERVAL_MS;
    await waker.enqueued('TicketDeadline', 1_030_000);
    expect(wake.runs).toHaveLength(2);
    expect(warnings).toEqual([]);
    // A binding the deployable lacks is warned of and fails nothing.
    await waker.enqueued('Other');
    expect(warnings).toEqual(["the wake of a queue's worker failed: its next firing finds the message"]);
    await waker.settled();
  });

  test('an HTTP wake is sent for a message due within the drain horizon alone, and settled waits for the wakes in flight', async () => {
    const posted: string[] = [];
    let answer: (() => void) | undefined;
    const host: QueueWakeHost = {
      fetch: async url => {
        posted.push(url);
        await new Promise<void>(resolve => (answer = resolve));
        return { ok: true, status: 200, json: async () => ({}) };
      },
      now: () => 5_000_000,
      warn: () => {},
    };
    const waker = queueWaker(new Map([['OrderPlaced', [{ url: 'https://run.test/jobs/fulfil:run' }]]]), host);
    void waker.enqueued('OrderPlaced', 5_000_000 + HTTP_WAKE_HORIZON_MS + 1);
    expect(posted).toEqual([]);
    void waker.enqueued('OrderPlaced', 5_000_000 + 1_000);
    let settled = false;
    const done = waker.settled().then(() => (settled = true));
    await new Promise(resolve => setTimeout(resolve, 5));
    expect(posted).toEqual(['https://run.test/jobs/fulfil:run']);
    expect(settled).toBe(false);
    answer?.();
    await done;
    expect(settled).toBe(true);
  });

  test('parseQueueWakes reads a binding wake with optional horizonMs and refuses invalid values', () => {
    expect(parseQueueWakes('{"TicketDeadline":[{"binding":"WAKE_TICKETS"}]}').get('TicketDeadline')).toEqual([{ binding: 'WAKE_TICKETS' }]);
    expect(parseQueueWakes('{"TicketDeadline":[{"binding":"WAKE_TICKETS","horizonMs":900000}]}').get('TicketDeadline')).toEqual([
      { binding: 'WAKE_TICKETS', horizonMs: 900_000 },
    ]);
    expect(() => parseQueueWakes('{"TicketDeadline":[{"binding":""}]}')).toThrow('names a binding that is no name');
    expect(() => parseQueueWakes('{"TicketDeadline":[{"binding":"WAKE_TICKETS","horizonMs":0}]}')).toThrow('horizonMs that is not a positive integer');
    expect(() => parseQueueWakes('{"TicketDeadline":[{"binding":"WAKE_TICKETS","horizonMs":"900000"}]}')).toThrow('horizonMs that is not a positive integer');
    expect(() => parseQueueWakes('{"TicketDeadline":[{}]}')).toThrow('has no url and no binding');
  });

  test('a binding wake with a custom horizonMs wakes delayed messages up to that horizon while another keeps the default', async () => {
    const slow = workflow();
    const fast = workflow();
    const state = { now: 1_000_000 };
    const host: QueueWakeHost = {
      fetch: async () => {
        throw new Error('no HTTP');
      },
      now: () => state.now,
      warn: () => {},
      binding: name => (name === 'WAKE_SLOW' ? slow : name === 'WAKE_FAST' ? fast : undefined),
    };
    const waker = queueWaker(
      parseQueueWakes(
        JSON.stringify({
          Orders: [
            { binding: 'WAKE_SLOW', horizonMs: 900_000 },
            { binding: 'WAKE_FAST' },
          ],
        })
      ),
      host
    );
    // Due in 10 minutes: inside slow's 15m horizon, past fast's 1m default horizon.
    await waker.enqueued('Orders', state.now + 600_000);
    expect(slow.runs).toEqual([{ id: wakeRunId(state.now + 600_000), dueAt: state.now + 600_000 }]);
    expect(fast.runs).toEqual([]);
    // Due in 20 minutes: past both horizons.
    await waker.enqueued('Orders', state.now + 1_200_000);
    expect(slow.runs).toHaveLength(1);
    expect(fast.runs).toEqual([]);
  });

  test('queueWakesSettled resolves with no waker, and never rejects', async () => {
    setProcessQueueWaker(undefined);
    await queueWakesSettled();
    setProcessQueueWaker({ enqueued: async () => {}, settled: () => Promise.reject(new Error('broken')) });
    await queueWakesSettled();
    setProcessQueueWaker(undefined);
  });
});

/** A platform's wake and its token endpoint: it records each request, and a test moves its clock. */
function fakeHost(options: { wakeStatus?: number; tokenStatus?: number; expiresIn?: number } = {}) {
  const requests: { url: string; method: string; headers: Record<string, string>; body?: string }[] = [];
  const warnings: { message: string; fields: Readonly<Record<string, unknown>> }[] = [];
  const state = { now: 1_000_000, tokens: 0 };
  const host: QueueWakeHost = {
    fetch: async (url, init) => {
      requests.push({ url, method: init.method, headers: init.headers, ...(init.body === undefined ? {} : { body: init.body }) });
      if (url.endsWith('/token')) {
        state.tokens++;
        const status = options.tokenStatus ?? 200;
        return { ok: status === 200, status, json: async () => ({ access_token: `t-${state.tokens}`, expires_in: options.expiresIn ?? 3600 }) };
      }
      if (url.includes('unreachable')) throw new Error('connection refused');
      const status = options.wakeStatus ?? 200;
      return { ok: status >= 200 && status < 300, status, json: async () => ({}) };
    },
    now: () => state.now,
    warn: (message, fields) => warnings.push({ message, fields }),
  };
  const wakes = () => requests.filter(r => r.method === 'POST');
  return { host, requests, warnings, state, wakes };
}

const token = { url: 'http://metadata.test/token', headers: { 'Metadata-Flavor': 'Fake' } };
const wake = (job: string): QueueWake => ({ url: `https://run.test/jobs/${job}:run`, token });

describe('queueWaker', () => {
  test("an enqueue POSTs its queue's wake with the token its token endpoint gives, and at most once per queue in five seconds", async () => {
    const f = fakeHost();
    const waker = queueWaker(new Map([['OrderPlaced', [wake('fulfil')]], ['StockLow', [wake('reorder')]]]), f.host);
    await Promise.all(Array.from({ length: 20 }, () => waker.enqueued('OrderPlaced')));
    await waker.enqueued('Unwatched');
    expect(f.wakes().map(r => r.url)).toEqual(['https://run.test/jobs/fulfil:run']);
    expect(f.wakes()[0]).toMatchObject({ body: '{}', headers: { authorization: 'Bearer t-1', 'content-type': 'application/json' } });
    expect(f.requests[0]).toMatchObject({ url: token.url, method: 'GET', headers: { 'Metadata-Flavor': 'Fake' } });

    // Another queue's wake goes out beside it.
    await waker.enqueued('StockLow');
    expect(f.wakes().map(r => r.url)).toEqual(['https://run.test/jobs/fulfil:run', 'https://run.test/jobs/reorder:run']);

    // Just under the interval nothing is sent; at the interval the queue is woken again, with the token held.
    f.state.now += WAKE_INTERVAL_MS - 1;
    await waker.enqueued('OrderPlaced');
    expect(f.wakes()).toHaveLength(2);
    f.state.now += 1;
    await waker.enqueued('OrderPlaced');
    expect(f.wakes().map(r => r.url)).toEqual([
      'https://run.test/jobs/fulfil:run',
      'https://run.test/jobs/reorder:run',
      'https://run.test/jobs/fulfil:run',
    ]);
    expect(f.state.tokens).toBe(1);
    expect(WAKE_INTERVAL_MS).toBe(5_000);
    expect(f.warnings).toEqual([]);
  });

  test('a token is asked for again once it is a minute from its end', async () => {
    const f = fakeHost({ expiresIn: 600 });
    const waker = queueWaker(new Map([['OrderPlaced', [wake('fulfil')]]]), f.host);
    await waker.enqueued('OrderPlaced');
    f.state.now += 539_000;
    await waker.enqueued('OrderPlaced');
    expect(f.state.tokens).toBe(1);
    f.state.now += 2_000 + WAKE_INTERVAL_MS;
    await waker.enqueued('OrderPlaced');
    expect(f.state.tokens).toBe(2);
    expect(f.wakes()[2]?.headers.authorization).toBe('Bearer t-2');
  });

  test('a queue two workers drain wakes both, and a wake with no token sends none', async () => {
    const f = fakeHost();
    const waker = queueWaker(new Map([['OrderPlaced', [wake('fulfil'), { url: 'https://run.test/jobs/audit:run' }]]]), f.host);
    await waker.enqueued('OrderPlaced');
    await waker.enqueued('OrderPlaced');
    expect(f.wakes().map(r => r.url).sort()).toEqual(['https://run.test/jobs/audit:run', 'https://run.test/jobs/fulfil:run']);
    expect(f.wakes().find(r => r.url.includes('audit'))?.headers.authorization).toBeUndefined();
  });

  test('a wake that fails is a warning and nothing else: enqueued never rejects', async () => {
    const refused = fakeHost({ wakeStatus: 403 });
    await queueWaker(new Map([['OrderPlaced', [wake('fulfil')]]]), refused.host).enqueued('OrderPlaced');
    expect(refused.warnings).toEqual([
      { message: "the wake of a queue's worker failed: its tick finds the message", fields: { queue: 'OrderPlaced', error: 'the wake answered 403' } },
    ]);

    const noToken = fakeHost({ tokenStatus: 404 });
    await queueWaker(new Map([['OrderPlaced', [wake('fulfil')]]]), noToken.host).enqueued('OrderPlaced');
    expect(noToken.warnings[0]?.fields).toEqual({ queue: 'OrderPlaced', error: 'the token request answered 404' });
    expect(noToken.wakes()).toEqual([]);

    const down = fakeHost();
    await queueWaker(new Map([['OrderPlaced', [{ url: 'https://unreachable.test/jobs/x:run' }]]]), down.host).enqueued('OrderPlaced');
    expect(down.warnings[0]?.fields).toEqual({ queue: 'OrderPlaced', error: 'connection refused' });
  });
});

describe('parseQueueWakes', () => {
  test('reads a JSON object of lists of wakes by queue, and nothing from an unset or empty variable', () => {
    expect(parseQueueWakes(undefined).size).toBe(0);
    expect(parseQueueWakes('  ').size).toBe(0);
    const wakes = parseQueueWakes(
      '{"OrderPlaced":[{"url":"https://run.test/jobs/fulfil:run","token":{"url":"http://metadata.test/token","headers":{"Metadata-Flavor":"Google"}}}],"StockLow":[{"url":"https://run.test/jobs/reorder:run"}]}'
    );
    expect(wakes.get('OrderPlaced')).toEqual([
      { url: 'https://run.test/jobs/fulfil:run', token: { url: 'http://metadata.test/token', headers: { 'Metadata-Flavor': 'Google' } } },
    ]);
    expect(wakes.get('StockLow')).toEqual([{ url: 'https://run.test/jobs/reorder:run' }]);
  });

  test('refuses a value that is no such object', () => {
    expect(() => parseQueueWakes('nope')).toThrow(`${QUEUE_WAKES_VARIABLE} is no JSON`);
    expect(() => parseQueueWakes('[]')).toThrow('is no JSON object of lists of wakes by queue');
    expect(() => parseQueueWakes('{"OrderPlaced":{"url":"u"}}')).toThrow('queue OrderPlaced has no list of wakes');
    expect(() => parseQueueWakes('{"OrderPlaced":[{}]}')).toThrow('a wake of queue OrderPlaced has no url');
    expect(() => parseQueueWakes('{"OrderPlaced":[{"url":"u","token":{}}]}')).toThrow('a wake of queue OrderPlaced names a token with no url');
  });
});

describe('wakeAfterEnqueue', () => {
  afterEach(() => setProcessQueueWaker(undefined));

  test("tells the process's waker, and awaits nothing", () => {
    const seen: string[] = [];
    let settle: (() => void) | undefined;
    setProcessQueueWaker({
      enqueued: queue => {
        seen.push(queue);
        return new Promise<void>(resolve => {
          settle = resolve;
        });
      },
    });
    wakeAfterEnqueue('OrderPlaced');
    expect(seen).toEqual(['OrderPlaced']);
    settle?.();
  });

  test('with no QUEUE_WAKES in the environment it sends nothing, and with a broken one it warns once and sends nothing', () => {
    const saved = process.env[QUEUE_WAKES_VARIABLE];
    const warn = console.warn;
    const warned: string[] = [];
    console.warn = (line: string) => void warned.push(line);
    try {
      delete process.env[QUEUE_WAKES_VARIABLE];
      setProcessQueueWaker(undefined);
      wakeAfterEnqueue('OrderPlaced');
      expect(warned).toEqual([]);
      process.env[QUEUE_WAKES_VARIABLE] = '[]';
      setProcessQueueWaker(undefined);
      wakeAfterEnqueue('OrderPlaced');
      wakeAfterEnqueue('OrderPlaced');
      expect(warned).toHaveLength(1);
      expect(warned[0]).toContain('the wakes of the queues could not be read');
    } finally {
      console.warn = warn;
      if (saved === undefined) delete process.env[QUEUE_WAKES_VARIABLE];
      else process.env[QUEUE_WAKES_VARIABLE] = saved;
    }
  });
});

describe('database-qualified queue wake keys (#596)', () => {
  const wake = (job: string): QueueWake => ({ url: `https://run.test/jobs/${job}:run` });
  function captureHost() {
    const urls: string[] = [];
    let now = 1_000_000;
    const host: QueueWakeHost = {
      fetch: async url => {
        urls.push(url);
        return { ok: true, status: 200, text: async () => '{}' };
      },
      now: () => now,
      warn: () => undefined,
    };
    return { urls, host, advance: (ms: number) => void (now += ms) };
  }

  test('queueWakeKey qualifies with database when present and avoids double prefixing', () => {
    expect(queueWakeKey('shop-db', 'OrderPlaced')).toBe('shop-db/OrderPlaced');
    expect(queueWakeKey(undefined, 'OrderPlaced')).toBe('OrderPlaced');
    expect(queueWakeKey('', 'OrderPlaced')).toBe('OrderPlaced');
    expect(queueWakeKey('shop-db', 'billing-db/OrderPlaced')).toBe('billing-db/OrderPlaced');
  });

  test('exact <database>/<queue> lookup isolates same-named queues across databases', async () => {
    const f = captureHost();
    const waker = queueWaker(
      new Map([
        ['shop-db/OrderPlaced', [wake('shop-fulfil')]],
        ['billing-db/OrderPlaced', [wake('billing-fulfil')]],
      ]),
      f.host,
    );
    await waker.enqueued('shop-db/OrderPlaced');
    expect(f.urls).toEqual(['https://run.test/jobs/shop-fulfil:run']);
    await waker.enqueued('billing-db/OrderPlaced');
    expect(f.urls).toEqual(['https://run.test/jobs/shop-fulfil:run', 'https://run.test/jobs/billing-fulfil:run']);
  });

  test('qualified caller falls back to legacy bare key, and bare caller falls back to qualified keys', async () => {
    const legacy = captureHost();
    const legacyWaker = queueWaker(new Map([['OrderPlaced', [wake('legacy-fulfil')]]]), legacy.host);
    await legacyWaker.enqueued('shop-db/OrderPlaced');
    await legacyWaker.enqueued('shop-db/OrderPlaced');
    expect(legacy.urls).toEqual(['https://run.test/jobs/legacy-fulfil:run']);

    const bare = captureHost();
    const bareWaker = queueWaker(
      new Map([
        ['shop-db/OrderPlaced', [wake('shop-fulfil')]],
        ['billing-db/OrderPlaced', [wake('billing-fulfil')]],
        ['shop-db/Other', [wake('other')]],
      ]),
      bare.host,
    );
    await bareWaker.enqueued('OrderPlaced');
    expect(bare.urls.sort()).toEqual(['https://run.test/jobs/billing-fulfil:run', 'https://run.test/jobs/shop-fulfil:run']);
  });
});

describe('@searchable post-write wakes (#604)', () => {
  afterEach(() => setProcessQueueWaker(undefined));

  const clauses = new Proxy(
    {
      eq: '%s = $%d',
      set: '%s = $%d',
      setNull: '%s = NULL',
      setExcluded: '%s = EXCLUDED.%s',
      excluded: 'EXCLUDED.%s',
      placeholder: '$%d',
      default: 'DEFAULT',
      where: ' WHERE ',
      and: ' AND ',
      changed: '%s IS DISTINCT FROM %s',
      never: 'FALSE',
      null: 'NULL',
      in: '%s IN (%s)',
    } as Record<string, string>,
    { get: (target, prop: string) => target[prop] ?? '%s' },
  ) as unknown as Clauses;

  const statements = (table: string): TableStatements =>
    ({
      columns: 'id, title',
      qualifiedColumns: `${table}.id, ${table}.title`,
      getOne: `SELECT id, title FROM ${table} WHERE id = $1`,
      getMany: `SELECT id, title FROM ${table} WHERE id IN (%s)`,
      findOne: `SELECT %s FROM ${table}%s%s LIMIT 1`,
      findMany: `SELECT %s FROM ${table}%s%s%s`,
      count: `SELECT COUNT(*) FROM ${table}%s`,
      insert: `INSERT INTO ${table} (%s) VALUES (%s) RETURNING %s`,
      insertMany: `INSERT INTO ${table} (%s) VALUES %s RETURNING %s`,
      update: `UPDATE ${table} SET %s WHERE id = $%d`,
      returning: ' RETURNING id, title',
      updateMany: `UPDATE ${table} SET %s%s`,
      upsert: `INSERT INTO ${table} (%s) VALUES %s ON CONFLICT (%s) DO UPDATE SET %s WHERE %s RETURNING id, title, (xmax = 0) AS _inserted`,
      delete: `DELETE FROM ${table} WHERE id = $1`,
      deleteMany: `DELETE FROM ${table}%s`,
      softDelete: `UPDATE ${table} SET deleted_at = $1 WHERE id = $2`,
      softDeleteMany: `UPDATE ${table} SET deleted_at = $1%s`,
      live: ' AND deleted_at IS NULL',
      liveWhere: ' WHERE deleted_at IS NULL',
      liveCondition: 'deleted_at IS NULL',
    }) as unknown as TableStatements;

  test('TableRepository writes wake searchable.queue and @accessGrants searchQueue only when rows change', async () => {
    const woken: string[] = [];
    setProcessQueueWaker({
      enqueued: async queue => {
        woken.push(queue);
      },
    });
    const handler: { next: (sql: string) => { rows: Record<string, unknown>[]; rowCount: number } } = {
      next: () => ({ rows: [], rowCount: 0 }),
    };
    const queryable: OrmQueryable = {
      async query(config) {
        return handler.next(config.text);
      },
    };
    const pool: OrmPool = {
      ...queryable,
      async connect() {
        return { ...queryable, release: () => undefined };
      },
    };

    const docTable: TableDefinition = {
      name: 'Document',
      table: 'document',
      key: 'id',
      columns: [
        { name: 'id', column: 'id', field: 'id', qualified: 'document.id', key: true, required: true },
        { name: 'title', column: 'title', field: 'title', qualified: 'document.title', required: true, filter: ['eq'] },
      ],
      statements: statements('document'),
      uniqueKeys: {
        id: { conflict: 'id', keep: 'title = EXCLUDED.title', rows: 'SELECT id, title FROM document WHERE (id) IN (%s)', columns: ['id'] },
      },
      searchable: {
        index: 'search_index',
        document: 'si.document',
        queue: 'SearchIndexWork',
        table: 'document',
        key: 'id',
        keyType: 'text',
        title: 'title',
      },
    };
    const folderTable: TableDefinition = {
      name: 'Folder',
      table: 'folder',
      key: 'id',
      columns: [
        { name: 'id', column: 'id', field: 'id', qualified: 'folder.id', key: true, required: true },
        { name: 'title', column: 'title', field: 'title', qualified: 'folder.title', required: true },
      ],
      statements: statements('folder'),
      uniqueKeys: {},
      merge: {
        lock: 'SELECT (id = $1) AS merged FROM folder WHERE id IN ($1, $2)',
        steps: [{ source: 'Document', field: 'folder', repoint: { sql: 'UPDATE document SET folder_id = $2 WHERE folder_id = $1' } }],
      },
    };
    const grantsTable: TableDefinition = {
      name: 'AccessGrant',
      table: 'access_grant',
      key: 'id',
      access: 'grants',
      searchQueue: 'SearchIndexWork',
      columns: [
        { name: 'id', column: 'id', field: 'id', qualified: 'access_grant.id', key: true, required: true },
        { name: 'title', column: 'title', field: 'title', qualified: 'access_grant.title', required: true },
      ],
      statements: statements('access_grant'),
      uniqueKeys: {},
    };
    const ormDef: OrmDefinition = {
      database: 'docs-db',
      clauses,
      defaultLimit: 100,
      historyActorCTE: '',
      clearHistoryActor: '',
      tables: { document: docTable, folder: folderTable, accessGrant: grantsTable },
    };
    const orm = ormOf<Record<string, Record<string, (...args: unknown[]) => Promise<unknown>>>>(pool, ormDef);
    const docs = orm.document!;
    const folders = orm.folder!;
    const grants = orm.accessGrant!;

    // createOne wakes.
    handler.next = () => ({ rows: [{ id: 'd1', title: 'Alpha' }], rowCount: 1 });
    await docs.createOne!({ id: 'd1', title: 'Alpha' });
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork']);

    // createMany wakes when non-empty.
    await docs.createMany!([{ id: 'd2', title: 'Beta' }]);
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork']);

    // updateOne wakes.
    await docs.updateOne!('d1', { title: 'Alpha 2' });
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork']);

    // updateMany wakes only when rowCount > 0.
    handler.next = () => ({ rows: [], rowCount: 0 });
    await docs.updateMany!({ title: { eq: 'missing' } }, { title: 'X' });
    expect(woken.splice(0)).toEqual([]);
    handler.next = () => ({ rows: [], rowCount: 2 });
    await docs.updateMany!({ title: { eq: 'Alpha' } }, { title: 'X' });
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork']);

    // upsertOneResult wakes on inserted/updated, NOT on unchanged.
    handler.next = () => ({ rows: [{ id: 'd1', title: 'Alpha', _inserted: true }], rowCount: 1 });
    await docs.upsertOneResult!({ id: 'd1', title: 'Alpha' }, ['id'], { title: 'Alpha' });
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork']);
    handler.next = sql => (sql.startsWith('INSERT') ? { rows: [], rowCount: 0 } : { rows: [{ id: 'd1', title: 'Alpha' }], rowCount: 1 });
    await docs.upsertOneResult!({ id: 'd1', title: 'Alpha' }, ['id'], {});
    expect(woken.splice(0)).toEqual([]);

    // deleteOne and deleteMany (only when rowCount > 0).
    handler.next = () => ({ rows: [], rowCount: 1 });
    await docs.deleteOne!('d1');
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork']);
    handler.next = () => ({ rows: [], rowCount: 0 });
    await docs.deleteMany!({ title: { eq: 'none' } });
    expect(woken.splice(0)).toEqual([]);
    handler.next = () => ({ rows: [], rowCount: 3 });
    await docs.deleteMany!({ title: { eq: 'Alpha' } });
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork']);

    // mergeInto wakes searchable referencing tables whose rows were repointed.
    handler.next = sql => {
      if (sql.includes('AS merged')) return { rows: [{ merged: true }, { merged: false }], rowCount: 2 };
      if (sql.startsWith('UPDATE document')) return { rows: [], rowCount: 2 };
      if (sql.startsWith('DELETE FROM folder')) return { rows: [], rowCount: 1 };
      return { rows: [], rowCount: 0 };
    };
    await folders.mergeInto!({ from: 'f1', into: 'f2' });
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork']);

    // @accessGrants table with searchQueue wakes on createOne and updateOne.
    handler.next = () => ({ rows: [{ id: 'g1', title: 'grant' }], rowCount: 1 });
    await grants.createOne!({ id: 'g1', title: 'grant' });
    await grants.updateOne!('g1', { title: 'revoked' });
    expect(woken.splice(0)).toEqual(['docs-db/SearchIndexWork', 'docs-db/SearchIndexWork']);
  });

  test('rowfeatures Attachments wakes searchQueue on complete, detach, file (copy/move), and processed', async () => {
    const woken: string[] = [];
    setProcessQueueWaker({
      enqueued: async queue => {
        woken.push(queue);
      },
    });
    const body = Buffer.from('extracted text');
    const hash = createHash('sha256').update(body).digest('hex');
    const fileId = '00000000-0000-4000-8000-000000000010';
    const rowId = '00000000-0000-4000-8000-000000000020';
    const makeRow = (state: string) => ({
      id: fileId,
      row_key: rowId,
      name: 'note.txt',
      media_type: 'text/plain',
      size: body.length,
      content_hash: hash,
      object_key: 'obj-1',
      caption: null,
      state,
      uploaded_by: null,
      uploaded_at: new Date().toISOString(),
      expires_at: state === 'pending' ? new Date(Date.now() + 60_000).toISOString() : null,
      filed_from: null,
      extraction: 'pending',
      extracted_text: null,
      preview: 'none',
      preview_object: null,
    });
    const attachmentsDef: AttachmentsDefinition = {
      holders: {
        Document: {
          member: 'document',
          table: '"document_attachments"',
          row: '"document_id"',
          uuid: false,
          maxFileBytes: 1024,
          maxFiles: 10,
          maxRowBytes: 10240,
          searchQueue: 'DocSearchWork',
        },
        Note: {
          member: 'note',
          table: '"note_attachments"',
          row: '"note_id"',
          uuid: false,
          maxFileBytes: 1024,
          maxFiles: 10,
          maxRowBytes: 10240,
          searchQueue: 'NoteSearchWork',
        },
      },
    };
    const handler: { next: (sql: string) => { rows: Record<string, unknown>[]; rowCount: number } } = {
      next: () => ({ rows: [], rowCount: 0 }),
    };
    const host: RowFeatureHost = {
      dialect: 'postgres',
      database: 'docs-db',
      attachments: attachmentsDef,
      query: async sql => handler.next(sql),
      repository: () => ({
        getManyByIds: async ids => new Map(ids.map(id => [id, { id }])),
      }),
      requireWrite: async () => {},
      transaction: async fn => fn(host),
      actingUser: () => 'u1',
      sees: () => 'all',
      notFound: msg => new Error(msg),
    };
    const { attachments } = rowFeatureMembers(host);
    const att = attachments!;
    const bucket = {
      signedUrl: async () => '',
      get: async () => ({ body: new ReadableStream({ start(c) { c.enqueue(new Uint8Array(body)); c.close(); } }), size: body.length }),
      delete: async () => undefined,
    };

    // complete wakes holder's searchQueue.
    handler.next = sql => ({ rows: [makeRow(sql.startsWith('UPDATE') ? 'ready' : 'pending')], rowCount: 1 });
    await att.complete({ table: 'Document', id: fileId }, { bucket });
    expect(woken.splice(0)).toEqual(['docs-db/DocSearchWork']);

    // detach wakes only when rowCount > 0.
    handler.next = sql => (sql.startsWith('DELETE') ? { rows: [], rowCount: 0 } : { rows: [makeRow('ready')], rowCount: 1 });
    await att.detach({ table: 'Document', id: fileId });
    expect(woken.splice(0)).toEqual([]);
    handler.next = sql => (sql.startsWith('DELETE') ? { rows: [], rowCount: 1 } : { rows: [makeRow('ready')], rowCount: 1 });
    await att.detach({ table: 'Document', id: fileId });
    expect(woken.splice(0)).toEqual(['docs-db/DocSearchWork']);

    // file copy wakes destination only; move wakes destination and source.
    handler.next = sql => {
      if (sql.includes('count(*)')) return { rows: [{ files: 0, bytes: 0 }], rowCount: 1 };
      return { rows: [makeRow('ready')], rowCount: 1 };
    };
    await att.file({ table: 'Document', id: fileId, to: { table: 'Note', key: 'n1' }, move: false });
    expect(woken.splice(0)).toEqual(['docs-db/NoteSearchWork']);
    await att.file({ table: 'Document', id: fileId, to: { table: 'Note', key: 'n1' }, move: true });
    expect(woken.splice(0)).toEqual(['docs-db/NoteSearchWork', 'docs-db/DocSearchWork']);

    // processed wakes only searchable holders with rowCount > 0.
    handler.next = sql => ({ rows: [], rowCount: sql.includes('"document_attachments"') ? 1 : 0 });
    await att.processed({ objectKey: 'obj-1', extraction: { state: 'done', text: 'hello' } });
    expect(woken.splice(0)).toEqual(['docs-db/DocSearchWork']);
  });

  test('rules execute wakes Table.searchQueue and Comments SubTable.searchQueue qualified with layout.database', async () => {
    const woken: string[] = [];
    setProcessQueueWaker({
      enqueued: async queue => {
        woken.push(queue);
      },
    });
    const layout: RulesLayout = {
      database: 'docs-db',
      types: {
        Document: {
          type: 'Document',
          table: 'document',
          key: { field: 'id', column: 'id', type: 'string' },
          version: '_version',
          own: [{ field: 'title', column: 'title', type: 'string' }],
          uses: [
            {
              id: 'Comments',
              behavior: 'Comments',
              member: 'comments',
              fields: [],
              operations: [{ name: 'post', writes: true }],
              tables: [
                {
                  name: 'messages',
                  table: 'document_comments_messages',
                  row: 'document_id',
                  key: { name: 'message', field: 'message', column: 'message', type: 'string' },
                  fields: [{ name: 'body', field: 'body', column: 'body', type: 'string' }],
                  searchQueue: 'DocCommentSearchWork',
                },
              ],
            },
          ],
          searchQueue: 'DocSearchWork',
          spec: { type: 'Document', uses: [] },
        },
      },
    };
    const store: RulesStore = {
      dialect: 'postgres',
      read: async () => [],
      apply: async () => true,
      lock: async () => undefined,
    };
    const core = (changes: unknown): RulesCore => ({
      run: () => ({ done: { changed: changes } }) as never,
    });
    const run = async (changes: unknown) => {
      woken.length = 0;
      const host: RulesHost = { core: core(changes), layout, store };
      await execute(host, 'Document', {
        action: { kind: 'operation', key: 'd1', useId: 'Comments', operation: 'post', params: {} },
        caller: { subject: 'u1' },
      });
      return [...woken];
    };

    expect(
      await run({
        rows: [{ kind: 'update', type: 'Document', key: 'd1', version: 1, own: { title: 'Hi' } }],
        subRows: [{ row: { type: 'Document', key: 'd1' }, useId: 'Comments', table: 'messages', key: 'm1', change: { kind: 'insert', values: { body: 'hi' } } }],
        sharedRows: [],
        deadlines: [],
        events: [],
      }),
    ).toEqual(['docs-db/DocSearchWork', 'docs-db/DocCommentSearchWork']);

    // Sub-table write alone (e.g. posting a comment without touching the parent row) wakes Comments searchQueue.
    expect(
      await run({
        rows: [],
        subRows: [{ row: { type: 'Document', key: 'd1' }, useId: 'Comments', table: 'messages', key: 'm2', change: { kind: 'insert', values: { body: 'yo' } } }],
        sharedRows: [],
        deadlines: [],
        events: [],
      }),
    ).toEqual(['docs-db/DocCommentSearchWork']);
  });
});
