/*
Batches (#819) and exports (#820) end to end, run by
TestGeneratedBatchOpEndToEnd with API_DIR set to the materialized package of
fixture-batch-op-api, CREATE_SQL to fixture-batch-op-db's Postgres
create.sql and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database, and
by TestGeneratedBatchOpEndToEndOnSQLite with ORM_DIALECT sqlite, CREATE_SQL
its SQLite create.sql and SQLITE_FILE a file of its own.

A request names its caller in its Authorization header,
`Test <subject>:<permissions>`.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import { HttpProblem, postgresIdempotencyStore, sqliteIdempotencyStore, type Principal, type RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { createOrm } from '@schemas/fixture-batch-op-db-types/orm';
import { parseIdentityUUID } from 'superscalar/scalars';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dialect = process.env.ORM_DIALECT ?? 'postgres';
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
const sqliteFile = process.env.SQLITE_FILE;
if (!apiDir || !createSQL || (dialect === 'sqlite' ? !sqliteFile : !dsn)) {
  throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, or ORM_DIALECT=sqlite and SQLITE_FILE, are required');
}
const { buildRouter, idempotencyTable } = await import(`${apiDir}/router.ts`);
const onPostgres = test.if(dialect === 'postgres');

const uuid = (n: number) => parseIdentityUUID(`00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`)!;
const OWNER = uuid(0xa1);
const GUEST = uuid(0xa2);
/** A key no row holds. */
const NOWHERE = uuid(0xff);
const owner = `${OWNER}:tasks.read,tasks.write`;
const guest = `${GUEST}:tasks.read,tasks.write`;

/** What each caller here holds now, in place of what its header says; null for one signed out. */
const changed = new Map<string, string[] | null>();

const callers = async (ctx: RequestContext): Promise<Principal | null> => {
  const header = ctx.headers.get('authorization');
  if (!header?.startsWith('Test ')) return null;
  const [subject, permissions = ''] = header.slice('Test '.length).split(':');
  const now = changed.get(subject!);
  if (now === null) return null;
  if (now) return { subject: subject!, kind: 'user', permissions: now };
  return { subject: subject!, kind: 'user', permissions: permissions === '' ? [] : permissions.split(',') };
};

const schema = `batch_op_ts_${process.hrtime.bigint()}`;
let admin: pg.Client | undefined;
let pool: pg.Pool | undefined;
let sqlite: { close(): void } | undefined;
/** Runs one statement on the test's own connection. */
let sql: (text: string) => Promise<any[]>;
let app: Hono;
/** The queues each commit reported. */
const woken: string[][] = [];
/** How many failures the router's onError was handed. */
let failed = 0;
/** An error's text and its causes'. */
const databaseText = (error: unknown): string => (error instanceof Error ? `${error.message} ${databaseText(error.cause)}` : '');
/** How often the server has taken a connection: once a transaction. */
let taken = 0;

const send = (method: string, path: string, as: string, body?: unknown, headers: Record<string, string> = {}): Response | Promise<Response> =>
  app.request(`/api/${path}`, {
    method,
    headers: { authorization: `Test ${as}`, ...(body !== undefined ? { 'content-type': 'application/json' } : {}), ...headers },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
  });

async function call(method: string, path: string, as: string, body?: unknown, headers?: Record<string, string>): Promise<{ status: number; body: any; headers: Headers }> {
  const response = await send(method, path, as, body, headers);
  return { status: response.status, body: await response.json(), headers: response.headers };
}

async function ok(method: string, path: string, as: string, body?: unknown, headers?: Record<string, string>): Promise<any> {
  const answer = await call(method, path, as, body, headers);
  if (answer.status !== 200) throw new Error(`${method} ${path} answered ${answer.status}: ${JSON.stringify(answer.body)}`);
  return answer.body.data;
}

const newBoard = async (): Promise<string> => (await ok('POST', 'boards', owner, { name: 'Board' })).id;
const newTask = (board: string, title: string, sharing: Record<string, unknown> = {}): Promise<any> => ok('POST', `boards/${board}/tasks`, owner, { title, ...sharing });
const titleOf = async (task: any): Promise<string> => (await ok('GET', `tasks/${task.id}`, owner)).title;
/** What a task everyone reads and only its owner edits is shared with. */
const readOnly = { audience: 'everyone', audienceEveryone: 'read' };
/** What a task everyone edits is shared with. */
const shared = { audience: 'everyone', audienceEveryone: 'edit' };

/** What a task its owner alone reads is shared with. */
const unshared = { audience: 'named', audienceNamed: [] };

/** The lines of an export. */
const linesOf = (text: string): any[] => text.trimEnd().split('\n').map(line => JSON.parse(line));

beforeAll(async () => {
  const onBehaviorWake = (report: any) => {
    woken.push((report.queues ?? report).map?.((queue: any) => queue.table ?? queue) ?? [String(report)]);
  };
  let orm: unknown;
  let idempotencyStore: unknown;
  if (dialect === 'sqlite') {
    const { Database } = await import('bun:sqlite');
    const raw = new Database(sqliteFile!, { create: true });
    raw.exec(readFileSync(createSQL, 'utf8'));
    sql = async text => (/^select/i.test(text) ? raw.query(text).all() : (raw.exec(text), []));
    const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
    const db = openSqlite(sqliteFile!);
    sqlite = db;
    const onSQLite = await import('@schemas/fixture-batch-op-db-types/orm/sqlite');
    orm = onSQLite.createOrm(db, { onBehaviorWake });
    idempotencyStore = sqliteIdempotencyStore(db, idempotencyTable);
  } else {
    admin = new pg.Client({ connectionString: dsn, options: `-c search_path=${schema},public` });
    await admin.connect();
    await admin.query(`CREATE SCHEMA ${schema}`);
    pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 8 });
    pool.on('acquire', () => taken++);
    await pool.query(readFileSync(createSQL, 'utf8'));
    sql = async text => (await admin!.query(text)).rows;
    orm = createOrm(pool, { onBehaviorWake });
    idempotencyStore = postgresIdempotencyStore(pool, idempotencyTable);
  }
  app = new Hono();
  // A failure of the database a project reads as its own refusal.
  const onError = (error: unknown) => {
    failed++;
    return databaseText(error).includes('label is sealed') ? new HttpProblem(422, 'The label is sealed', { code: 'sealed', details: { by: 'trigger' } }) : undefined;
  };
  app.route('/', buildRouter({}, { authenticate: callers, orm, idempotencyStore, onError, logger: { error() {}, warn() {}, info() {}, debug() {} } } as never));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
});

afterAll(async () => {
  sqlite?.close();
  await pool?.end();
  await admin?.query(`DROP SCHEMA ${schema} CASCADE`);
  await admin?.end();
});

describe('batches', () => {
  test('a batch writes each row, and answers each in the order asked', async () => {
    const board = await newBoard();
    const [a, b, c] = [await newTask(board, 'a'), await newTask(board, 'b'), await newTask(board, 'c')];
    const { results } = await ok('POST', 'tasks/batch-update-task', owner, { ids: [c.id, a.id, b.id], input: { note: 'all' } });
    expect(results.map((row: any) => [row.id, row.ok, row.value.title, row.value.note])).toEqual([
      [c.id, true, 'c', 'all'],
      [a.id, true, 'a', 'all'],
      [b.id, true, 'b', 'all'],
    ]);
    expect(results[0].problem).toBeUndefined();
  });

  test('a row the caller may not edit rolls an aborting batch back, and is named', async () => {
    const board = await newBoard();
    const [a, b, c] = [await newTask(board, 'a', shared), await newTask(board, 'b', readOnly), await newTask(board, 'c', shared)];
    const alone = await call('PATCH', `tasks/${b.id}`, guest, { title: 'x' });
    expect(alone.status).toBe(403);
    const answer = await call('POST', 'tasks/batch-update-task', guest, { ids: [a.id, b.id, c.id], input: { title: 'x' } });
    expect(answer.status).toBe(403);
    expect(answer.body).toEqual({ ...alone.body, requestId: answer.body.requestId, details: { ...alone.body.details, batch: { id: b.id, index: 1 } } });
    expect([await titleOf(a), await titleOf(b), await titleOf(c)]).toEqual(['a', 'b', 'c']);
  });

  test('a batch that continues writes the rows it may, and says why not the others', async () => {
    const board = await newBoard();
    const hidden = await newTask(board, 'hidden', unshared);
    const [a, b, c] = [await newTask(board, 'a', shared), await newTask(board, 'b', readOnly), await newTask(board, 'c', shared)];
    const alone = async (id: string) => {
      const { type: _type, requestId: _id, ...problem } = (await call('PATCH', `tasks/${id}`, guest, { title: 'x' })).body;
      return problem;
    };
    const { results } = await ok('POST', 'tasks/batch-update-task', guest, { ids: [a.id, b.id, hidden.id, c.id], input: { title: 'x' }, onError: 'continue' });
    expect(results.map((row: any) => [row.id, row.ok])).toEqual([
      [a.id, true],
      [b.id, false],
      [hidden.id, false],
      [c.id, true],
    ]);
    // The problem of each is what its own request answers, and a row the
    // caller may not see is no row.
    expect(results[1].problem).toEqual(await alone(b.id));
    expect(results[2].problem).toEqual(await alone(hidden.id));
    expect(results[2].problem).toEqual(await alone(NOWHERE));
    expect(results[1].value).toBeUndefined();
    expect([await titleOf(a), await titleOf(b), await titleOf(hidden), await titleOf(c)]).toEqual(['x', 'b', 'hidden', 'x']);
  });

  test("a batch keeps the operation's permission, its by, and the parents its path names", async () => {
    const [board, other] = [await newBoard(), await newBoard()];
    const [a, elsewhere] = [await newTask(board, 'a', shared), await newTask(other, 'elsewhere', shared)];
    expect((await call('POST', 'tasks/batch-update-task', `${OWNER}:tasks.read`, { ids: [a.id], input: { title: 'x' } })).status).toBe(403);
    expect((await call('POST', 'mine/tasks/batch-update-own-task', guest, { ids: [a.id], input: { title: 'x' } })).status).toBe(404);
    expect((await ok('POST', 'mine/tasks/batch-update-own-task', owner, { ids: [a.id], input: { title: 'mine' } })).results[0].value.title).toBe('mine');
    const answer = await call('POST', `boards/${board}/tasks/batch-delete-task`, owner, { ids: [a.id, elsewhere.id] });
    expect([answer.status, answer.body.details.batch]).toEqual([404, { id: elsewhere.id, index: 1 }]);
    const { results } = await ok('POST', `boards/${board}/tasks/batch-delete-task`, owner, { ids: [a.id, elsewhere.id], onError: 'continue' });
    expect(results.map((row: any) => row.ok)).toEqual([true, false]);
    expect((await call('GET', `tasks/${a.id}`, owner)).status).toBe(404);
    expect(await titleOf(elsewhere)).toBe('elsewhere');
  });

  test("a batch of a behavior's operation runs the behaviors' core for each row", async () => {
    const board = await newBoard();
    const [a, b, c] = [await newTask(board, 'a'), await newTask(board, 'b'), await newTask(board, 'c')];
    await ok('POST', `task/${b.id}/status/transition`, owner, { to: 'done' });
    const alone = await call('POST', `task/${b.id}/status/transition`, owner, { to: 'dropped' });
    const statuses = async () => Promise.all([a, b, c].map(async task => (await ok('GET', `tasks/${task.id}`, owner)).status));
    const refused = await call('POST', 'task/status/batch-transition', owner, { ids: [a.id, b.id, c.id], input: { to: 'dropped' } });
    expect([refused.status, refused.body.code, refused.body.detail]).toEqual([alone.status, alone.body.code, alone.body.detail]);
    expect(refused.body.details.batch).toEqual({ id: b.id, index: 1 });
    expect(await statuses()).toEqual(['open', 'done', 'open']);
    const { results } = await ok('POST', 'task/status/batch-transition', owner, { ids: [a.id, b.id, c.id], input: { to: 'dropped' }, onError: 'continue' });
    expect(results.map((row: any) => row.ok)).toEqual([true, false, true]);
    expect(results[1].problem.code).toBe(alone.body.code);
    expect(await statuses()).toEqual(['dropped', 'done', 'dropped']);
  });

  test('each row written leaves its own event, and a row rolled back leaves none', async () => {
    const remarks: any[] = [];
    for (const body of ['a', 'b', 'c']) remarks.push(await ok('POST', 'remarks', owner, { body }));
    const [a, b, c] = remarks.map(remark => remark.id);
    const events = async () => (await sql('SELECT * FROM remark_event_queue')).map(row => parseIdentityUUID(row.row_key as string)!).sort();
    await ok('POST', `remark/${b}/moderation/report`, guest, { reason: 'spam' });
    expect(await events()).toEqual([b]);
    // b is reported already: the batch is refused, and a's event with it.
    woken.length = 0;
    const refused = await call('POST', 'remark/moderation/batch-report', guest, { ids: [a, b, c], input: { reason: 'spam' } });
    expect([refused.status, refused.body.code]).toEqual([409, 'vetoed']);
    expect(await events()).toEqual([b]);
    expect(woken).toEqual([]);
    const { results } = await ok('POST', 'remark/moderation/batch-report', guest, { ids: [a, b, c], input: { reason: 'spam' }, onError: 'continue' });
    expect(results.map((row: any) => row.ok)).toEqual([true, false, true]);
    expect(await events()).toEqual([a, b, c].sort());
    // Reported once, after the batch committed.
    expect(woken.length).toBe(1);
  });

  test('a batch refuses an id twice, none, more than its limit, and If-Match', async () => {
    const board = await newBoard();
    const a = await newTask(board, 'a');
    const batch = (ids: string[], headers?: Record<string, string>) => call('POST', 'tasks/batch-update-task', owner, { ids, input: { title: 'x' } }, headers);
    const twice = await batch([a.id, NOWHERE, a.id, NOWHERE]);
    expect([twice.status, twice.body.errors]).toEqual([
      400,
      {
        'ids[2]': [{ validator: 'unique', message: 'names the row ids[0] names' }],
        'ids[3]': [{ validator: 'unique', message: 'names the row ids[1] names' }],
      },
    ]);
    expect((await batch([])).status).toBe(400);
    expect((await batch([1, 2, 3, 4, 5].map(uuid))).status).toBe(400);
    expect((await batch(['no uuid'])).status).toBe(400);
    expect((await batch([a.id], { 'if-match': '"3"' })).status).toBe(400);
    expect((await call('POST', 'tasks/batch-update-task', owner, { ids: [a.id], input: { title: '' } })).status).toBe(400);
    expect((await call('POST', 'tasks/batch-update-task', owner, { ids: [a.id], input: { title: 'x' }, onError: 'skip' })).status).toBe(400);
    expect(await titleOf(a)).toBe('a');
  });

  test("two ids are one row's as the key's type compares them", async () => {
    // Read as base62 digits, "a1" and "0a1" are one number, and so are "07"
    // and "007": a label's key is text, and each names a label of its own.
    const codes = ['a1', '0a1', '07', '007'];
    for (const code of codes) await ok('POST', 'labels', owner, { code, title: code });
    const labels = await ok('POST', 'labels/batch-update-label', owner, { ids: codes, input: { title: 'x' } });
    expect(labels.results.map((row: any) => [row.id, row.ok, row.value.code, row.value.title])).toEqual(codes.map(code => [code, true, code, 'x']));
    const twice = await call('POST', 'labels/batch-update-label', owner, { ids: ['a1', '07', 'a1'], input: { title: 'y' } });
    expect([twice.status, Object.keys(twice.body.errors)]).toEqual([400, ['ids[2]']]);
    // A UUID is one row however it is written.
    const id = '6ba7b810-9dad-41d1-80b4-00c04fd430c8';
    const spelled = [parseIdentityUUID(id)!, id, id.toUpperCase()];
    const board = await newBoard();
    const task = await newTask(board, 'spelled');
    await sql(`UPDATE task SET id = '${id}' WHERE title = 'spelled'`);
    expect(task.id).not.toBe(spelled[0]);
    const refused = await call('POST', 'tasks/batch-update-task', owner, { ids: spelled, input: { title: 'x' } });
    expect([refused.status, refused.body.errors]).toEqual([
      400,
      {
        'ids[1]': [{ validator: 'unique', message: 'names the row ids[0] names' }],
        'ids[2]': [{ validator: 'unique', message: 'names the row ids[0] names' }],
      },
    ]);
    // The answer names each row as every answer does, in base62.
    for (const spelling of spelled) {
      const { results } = await ok('POST', 'tasks/batch-update-task', owner, { ids: [spelling, NOWHERE], input: { note: spelling }, onError: 'continue' });
      expect(results.map((row: any) => [row.id, row.ok])).toEqual([[spelled[0], true], [NOWHERE, false]]);
      const stopped = await call('POST', 'mine/tasks/batch-update-own-task', guest, { ids: [spelling], input: { note: 'x' } });
      expect([stopped.status, stopped.body.details.batch]).toEqual([404, { id: spelled[0], index: 0 }]);
    }
    await ok('DELETE', `boards/${board}/tasks/${spelled[0]}`, owner);
  });

  test("a failure onError maps to a refusal is the row's", async () => {
    for (const code of ['open', 'sealed', 'other']) await ok('POST', 'labels', owner, { code, title: code });
    await sql(
      dialect === 'sqlite'
        ? "CREATE TRIGGER label_seal BEFORE UPDATE ON label WHEN OLD.code = 'sealed' BEGIN SELECT RAISE(ABORT, 'label is sealed'); END"
        : "CREATE FUNCTION label_seal() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.code = 'sealed' THEN RAISE EXCEPTION 'label is sealed'; END IF; RETURN NEW; END $$; CREATE TRIGGER label_seal BEFORE UPDATE ON label FOR EACH ROW EXECUTE FUNCTION label_seal()"
    );
    const body = { ids: ['open', 'sealed', 'other'], input: { title: 'x' } };
    const alone = await call('PATCH', 'labels/sealed', owner, { title: 'x' });
    expect([alone.status, alone.body.code]).toEqual([422, 'sealed']);
    const stopped = await call('POST', 'labels/batch-update-label', owner, body);
    expect(stopped.status).toBe(422);
    expect(stopped.body).toEqual({ ...alone.body, requestId: stopped.body.requestId, details: { by: 'trigger', batch: { id: 'sealed', index: 1 } } });
    failed = 0;
    const { results } = await ok('POST', 'labels/batch-update-label', owner, { ...body, onError: 'continue' });
    expect(failed).toBe(1);
    expect(results.map((row: any) => row.ok)).toEqual([true, false, true]);
    const { type: _type, requestId: _id, ...problem } = alone.body;
    expect(results[1].problem).toEqual(problem);
  });

  test('one Idempotency-Key covers a batch', async () => {
    const board = await newBoard();
    const [a, b] = [await newTask(board, 'a'), await newTask(board, 'b')];
    const key = { 'idempotency-key': 'batch-1' };
    const body = { ids: [a.id, b.id], input: { title: 'once' } };
    const first = await call('POST', 'tasks/batch-update-task', owner, body, key);
    expect(first.status).toBe(200);
    await ok('PATCH', `tasks/${a.id}`, owner, { title: 'since' });
    const again = await call('POST', 'tasks/batch-update-task', owner, body, key);
    expect(again.headers.get('idempotent-replay')).toBe('true');
    expect(again.body.data).toEqual(first.body.data);
    expect(await titleOf(a)).toBe('since');
    expect((await call('POST', 'tasks/batch-update-task', owner, { ...body, ids: [a.id] }, key)).status).toBe(422);
  });

  test('batches over the same rows in opposite orders end, and none is half done', async () => {
    const board = await newBoard();
    const ids: string[] = [];
    for (const title of ['a', 'b', 'c', 'd']) ids.push((await newTask(board, title)).id);
    for (let round = 0; round < 3; round++) {
      const answers = await Promise.all(
        [ids, [...ids].reverse()].map((order, n) => call('POST', 'tasks/batch-update-task', owner, { ids: order, input: { title: `${round}.${n}` } }))
      );
      // A row another batch wrote since this one read it is 409, as it is
      // to a request for that row alone.
      expect(answers.map(answer => answer.status).filter(status => status !== 200 && status !== 409)).toEqual([]);
      expect(answers.map(answer => answer.status)).toContain(200);
      expect(new Set(await Promise.all(ids.map(id => titleOf({ id })))).size).toBe(1);
    }
  });

  onPostgres('a batch the database ends to break a deadlock runs again, and is written', async () => {
    const board = await newBoard();
    const [a, b] = [await newTask(board, 'lock a'), await newTask(board, 'lock b')];
    const other = await pool!.connect();
    try {
      await other.query('BEGIN');
      await other.query("UPDATE task SET note = 'held' WHERE title = 'lock b'");
      const batch = call('POST', 'tasks/batch-update-task', owner, { ids: [a.id, b.id], input: { title: 'x' } });
      await new Promise(resolve => setTimeout(resolve, 300));
      // Waits for the batch's lock on a, while the batch waits for b's.
      await other.query("UPDATE task SET note = 'held' WHERE title = 'lock a'");
      await other.query('COMMIT');
      const answer = await batch;
      expect(answer.status).toBe(200);
      expect(answer.body.data.results.map((row: any) => [row.value.title, row.value.note])).toEqual([['x', 'held'], ['x', 'held']]);
    } finally {
      other.release();
    }
  });

  onPostgres('a batch the database ends each time is busy, and says so in the words every server does', async () => {
    await ok('POST', 'labels', owner, { code: 'contended', title: 'kept' });
    await sql(
      "CREATE SEQUENCE label_runs; CREATE FUNCTION label_contended() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM nextval('label_runs'); RAISE EXCEPTION 'ended' USING ERRCODE = '40P01'; END $$; CREATE TRIGGER label_contended BEFORE UPDATE ON label FOR EACH ROW WHEN (OLD.code = 'contended') EXECUTE FUNCTION label_contended()"
    );
    const answer = await call('POST', 'labels/batch-update-label', owner, { ids: ['contended'], input: { title: 'x' }, onError: 'continue' });
    expect([answer.status, answer.body.code, answer.body.detail]).toEqual([
      503,
      'busy',
      "updateLabel: other writes held the batch's rows each of the 5 times it ran, and nothing was written; it may be tried again",
    ]);
    // A sequence keeps its count through a rollback.
    expect((await sql('SELECT last_value::int AS runs FROM label_runs'))[0].runs).toBe(5);
    expect((await ok('GET', 'labels/contended', owner)).title).toBe('kept');
  });
});

describe('exports', () => {
  test('an export streams the rows its caller reads, filtered and in order, and says it is whole', async () => {
    const board = await newBoard();
    for (const [title, sharing] of [['g', shared], ['b', readOnly], ['e', unshared], ['a', shared], ['f', { audience: 'named', audienceNamed: [GUEST] }], ['c', shared], ['d', shared], ['z', shared]] as const) {
      await newTask(board, title, sharing);
    }
    const response = await send('GET', `boards/${board}/tasks/export-tasks?sort=-title&filter[title][ne]=z`, guest);
    expect([response.status, response.headers.get('content-type')]).toEqual([200, 'application/x-ndjson']);
    const lines = linesOf(await response.text());
    expect(lines.pop()).toEqual({ $end: { rows: 6 } });
    expect(lines.map(row => row.title)).toEqual(['g', 'f', 'd', 'c', 'b', 'a']);
    // A line is the list's row.
    expect(lines[0]).toEqual((await ok('GET', `boards/${board}/tasks?sort=-title&filter[title]=g`, guest)).items[0]);
    expect(linesOf(await (await send('GET', `boards/${await newBoard()}/tasks/export-tasks`, guest)).text())).toEqual([{ $end: { rows: 0 } }]);
  });

  test("an export refused before its first row answers the list's problem", async () => {
    const board = await newBoard();
    expect((await call('GET', `boards/${board}/tasks/export-tasks`, GUEST)).status).toBe(403);
    expect((await call('GET', `boards/${board}/tasks/export-tasks?sort=note`, owner)).status).toBe(400);
    expect((await call('GET', `boards/${board}/tasks/export-tasks?filter[note]=x`, owner)).status).toBe(400);
  });

  test('a row written behind the cursor is not sent, one written before it is, and none is sent twice', async () => {
    const board = await newBoard();
    for (const title of ['b', 'c', 'd', 'e', 'f', 'g', 'h']) await newTask(board, title);
    const response = await send('GET', `boards/${board}/tasks/export-tasks?sort=title`, owner);
    const reader = response.body!.getReader();
    const decoder = new TextDecoder();
    let text = decoder.decode((await reader.read()).value);
    expect(linesOf(text).map(row => row.title)).toEqual(['b', 'c', 'd']);
    await newTask(board, 'a');
    await newTask(board, 'z');
    for (let chunk = await reader.read(); !chunk.done; chunk = await reader.read()) text += decoder.decode(chunk.value);
    const lines = linesOf(text);
    expect(lines.pop()).toEqual({ $end: { rows: 8 } });
    expect(lines.map(row => row.title)).toEqual(['b', 'c', 'd', 'e', 'f', 'g', 'h', 'z']);
  });

  test('an export that fails under way ends with its problem, and never looks whole', async () => {
    const board = await newBoard();
    for (const title of ['a', 'b', 'c', 'd']) await newTask(board, title);
    const response = await send('GET', `boards/${board}/tasks/export-tasks?sort=title`, owner);
    const reader = response.body!.getReader();
    const decoder = new TextDecoder();
    let text = decoder.decode((await reader.read()).value);
    await sql('ALTER TABLE task RENAME TO task_away');
    try {
      for (let chunk = await reader.read(); !chunk.done; chunk = await reader.read()) text += decoder.decode(chunk.value);
    } finally {
      await sql('ALTER TABLE task_away RENAME TO task');
    }
    const lines = linesOf(text);
    expect(lines.length).toBe(4);
    expect(lines[3].$error).toMatchObject({ status: 500, code: 'internal_error' });
    expect(JSON.stringify(lines[3])).not.toContain('relation');
  });

  test('an export whose caller may no longer read ends with the refusal', async () => {
    const board = await newBoard();
    for (const title of ['a', 'b', 'c', 'd', 'e', 'f', 'g']) await newTask(board, title, shared);
    for (const [now, status] of [[['tasks.write'], 403], [null, 401]] as const) {
      const response = await send('GET', `boards/${board}/tasks/export-tasks?sort=title`, guest);
      const reader = response.body!.getReader();
      const decoder = new TextDecoder();
      let text = decoder.decode((await reader.read()).value);
      changed.set(GUEST, now as string[] | null);
      try {
        for (let chunk = await reader.read(); !chunk.done; chunk = await reader.read()) text += decoder.decode(chunk.value);
        const lines = linesOf(text);
        expect(lines.length).toBe(4);
        expect(lines[3].$error.status).toBe(status);
        // The line is what the list answers the caller now.
        const { requestId: _id, ...listed } = (await call('GET', `boards/${board}/tasks`, guest)).body;
        expect(lines[3].$error).toMatchObject(listed);
      } finally {
        changed.delete(GUEST);
      }
    }
  });

  onPostgres('an export reads as its client takes, and stops when the client goes', async () => {
    const board = await newBoard();
    for (let n = 0; n < 10; n++) await newTask(board, `t${n}`);
    const response = await send('GET', `boards/${board}/tasks/export-tasks`, owner);
    const reader = response.body!.getReader();
    await reader.read();
    const before = taken;
    await new Promise(resolve => setTimeout(resolve, 100));
    expect(taken).toBe(before);
    await reader.read();
    expect(taken).toBe(before + 1);
    await reader.cancel();
    await new Promise(resolve => setTimeout(resolve, 100));
    expect(taken).toBe(before + 1);
    expect(pool!.idleCount).toBe(pool!.totalCount);
  });
});

describe('the MCP endpoint', () => {
  const mcp = async (method: string, params: object = {}): Promise<any> => {
    const response = await send('POST', 'mcp', owner, { jsonrpc: '2.0', id: 1, method, params }, { accept: 'application/json, text/event-stream' });
    const text = await response.text();
    return JSON.parse(text.slice(text.indexOf('{')));
  };

  test('a batch is a tool where its operation is one, and an export is none', async () => {
    const names = (await mcp('tools/list')).result.tools.map((tool: { name: string }) => tool.name);
    expect(names).toEqual(expect.arrayContaining(['update_task', 'batch_update_task', 'batch_delete_task', 'batch_task_status_transition', 'list_tasks']));
    expect(names.filter((name: string) => name.includes('export'))).toEqual([]);
  });

  test('calling a batch writes its rows', async () => {
    const board = await newBoard();
    const [a, b] = [await newTask(board, 'a'), await newTask(board, 'b')];
    const called = (await mcp('tools/call', { name: 'batch_update_task', arguments: { ids: [a.id, NOWHERE, b.id], input: { title: 'by tool' }, onError: 'continue' } })).result;
    expect(called.isError).toBeFalsy();
    expect(called.structuredContent.results.map((row: any) => row.ok)).toEqual([true, false, true]);
    expect([await titleOf(a), await titleOf(b)]).toEqual(['by tool', 'by tool']);
  });
});
