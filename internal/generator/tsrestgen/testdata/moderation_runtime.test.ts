/*
The routes @moderationOperations generates (#931) end to end, run by
TestGeneratedModerationEndToEnd with API_DIR set to the materialized package
of fixture-moderation-api, CREATE_SQL to fixture-moderation-db's Postgres
create.sql and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database, and by
TestGeneratedModerationEndToEndOnSQLite with ORM_DIALECT sqlite, CREATE_SQL
its SQLite create.sql and SQLITE_FILE a file of its own. The Go and Rust
servers run the same cases (internal/generator/testdata/moderation_go.go and
moderation_rust.rs).

A request names its caller in its Authorization header,
`Test <subject>:<permissions>`.
*/
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import { createModeration, moderationAuthenticator, type ModerationTargetConfig, type Principal, type RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { createOrm } from '@schemas/fixture-moderation-db-types/orm';
import { parseIdentityUUID } from 'superscalar/scalars';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dialect = process.env.ORM_DIALECT ?? 'postgres';
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
const sqliteFile = process.env.SQLITE_FILE;
if (!apiDir || !createSQL || (dialect === 'sqlite' ? !sqliteFile : !dsn)) {
  throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, or ORM_DIALECT=sqlite and SQLITE_FILE, are required');
}
const { buildRouter } = await import(`${apiDir}/router.ts`);

const hyphenated = (n: number) => `00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`;
const uuid = (n: number) => parseIdentityUUID(hyphenated(n))!;
const reader = uuid(0xb1);
const other = uuid(0xb2);
const moderator = `${uuid(0xc1)}:moderation.act,moderation.escalate`;
/** A key no row holds. */
const nowhere = uuid(0xff);

const callers = async (ctx: RequestContext): Promise<Principal | null> => {
  const header = ctx.headers.get('authorization');
  if (!header?.startsWith('Test ')) return null;
  const [subject, permissions = ''] = header.slice('Test '.length).split(':');
  return { subject: subject!, kind: 'user', permissions: permissions === '' ? [] : permissions.split(',') };
};

const targets: Record<string, ModerationTargetConfig> = {
  Post: {
    table: 'Post',
    sqlTable: 'post',
    keyColumn: 'id',
    reasons: ['spam', 'harassment'],
    moderatorPermission: 'moderation.act',
    escalatePermission: 'moderation.escalate',
    ownerPermission: 'moderation.owner',
    tombstoneField: 'body',
    authorField: 'createdBy',
    authorColumn: 'created_by',
  },
  Topic: {
    table: 'Topic',
    sqlTable: 'topic',
    keyColumn: 'slug',
    reasons: ['spam'],
    moderatorPermission: 'moderation.act',
    escalatePermission: 'moderation.escalate',
    tombstoneField: 'about',
    authorField: 'createdBy',
    authorColumn: 'created_by',
  },
};

const schema = `moderation_ts_${process.hrtime.bigint()}`;
let admin: pg.Client | undefined;
let pool: pg.Pool | undefined;
let sqlite: { close(): void } | undefined;
/** Runs one statement on the test's own connection. */
let sql: (text: string) => Promise<any[]>;
let app: Hono;

beforeAll(async () => {
  let orm: any;
  if (dialect === 'sqlite') {
    const { Database } = await import('bun:sqlite');
    const raw = new Database(sqliteFile!, { create: true });
    raw.exec(readFileSync(createSQL, 'utf8'));
    sql = async text => (/^select/i.test(text) ? raw.query(text).all() : (raw.exec(text), []));
    const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
    const db = openSqlite(sqliteFile!);
    sqlite = db;
    orm = (await import('@schemas/fixture-moderation-db-types/orm/sqlite')).createOrm(db);
  } else {
    admin = new pg.Client({ connectionString: dsn, options: `-c search_path=${schema},public` });
    await admin.connect();
    await admin.query(`CREATE SCHEMA ${schema}`);
    pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 8 });
    await pool.query(readFileSync(createSQL, 'utf8'));
    sql = async text => (await admin!.query(text)).rows;
    orm = createOrm(pool);
  }
  app = new Hono();
  // A queue's table is no repository of the ORM, so the escalations' is named.
  const moderation = createModeration({ orm, targets, tables: { escalations: 'platform_escalation_queue' } });
  app.route('/', buildRouter({}, { authenticate: moderationAuthenticator({ inner: callers, orm }), orm, moderation }));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
});

afterAll(async () => {
  sqlite?.close();
  await pool?.end();
  await admin?.query(`DROP SCHEMA ${schema} CASCADE`);
  await admin?.end();
});

async function call(method: string, path: string, as: string, body?: unknown): Promise<{ status: number; body: any }> {
  const response = await app.request(`/api/${path}`, {
    method,
    headers: { authorization: `Test ${as}`, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
  });
  return { status: response.status, body: await response.json() };
}

/** The data of a call that succeeds. */
async function ok(method: string, path: string, as: string, body?: unknown): Promise<any> {
  const answer = await call(method, path, as, body);
  if (answer.status !== 200) throw new Error(`${method} ${path} answered ${answer.status}: ${JSON.stringify(answer.body)}`);
  return answer.body.data;
}

const post = async (author: string): Promise<string> => (await ok('POST', 'posts', author, { body: 'hello' })).id;
const report = (id: string, as: string, body: object = { reason: 'spam' }) => ok('POST', `post/${id}/report`, as, body);
const act = (body: object) => ok('POST', 'moderation/act', moderator, { targetType: 'Post', sanitizedReason: 'rules', ...body });
const queued = async (id: string): Promise<any> => (await ok('GET', 'moderation/queue?limit=100', moderator)).items.find((item: any) => item.targetId === id);
const time = expect.stringMatching(/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d/);

test('a post is reported by the id its route carries', async () => {
  const id = await post(uuid(0xa1));
  const receipt = await report(id, reader, { reason: 'spam', note: 'look' });
  expect(receipt).toEqual({ reportId: expect.any(String), status: 'open' });
  expect(parseIdentityUUID(receipt.reportId)).toBe(receipt.reportId);
  const again = await call('POST', `post/${id}/report`, reader, { reason: 'spam' });
  expect([again.status, again.body.code]).toEqual([409, 'duplicate_report']);
  expect((await call('POST', `post/${nowhere}/report`, reader, { reason: 'spam' })).status).toBe(404);
});

test('the queue lists a reported post as it is declared', async () => {
  const author = uuid(0xa2);
  const id = await post(author);
  const first = await report(id, reader, { reason: 'spam', note: 'look' });
  const second = await report(id, other, { reason: 'harassment' });
  const page = await ok('GET', 'moderation/queue?targetType=Post&limit=100', moderator);
  expect(Object.keys(page).sort()).toEqual(['items', 'next']);
  const item = page.items.find((held: any) => held.targetId === id);
  expect({ ...item, reasons: [...item.reasons].sort(), reports: [...item.reports].sort((a: any, b: any) => b.reason.localeCompare(a.reason)) }).toEqual({
    targetType: 'Post',
    targetId: id,
    targetAuthorId: expect.any(String),
    reportCount: 2,
    latestReportedAt: time,
    reasons: ['harassment', 'spam'],
    reports: [
      { id: first.reportId, reporterId: reader, reason: 'spam', note: 'look', createdAt: time },
      { id: second.reportId, reporterId: other, reason: 'harassment', createdAt: time },
    ],
    authorHistory: { priorRestrictionsCount: 0 },
  });
  expect(parseIdentityUUID(item.targetAuthorId)).toBe(author);
  expect((await ok('GET', 'moderation/queue?targetType=Topic', moderator)).items).toEqual([]);
  expect((await call('GET', 'moderation/queue', reader)).status).toBe(403);
});

test("a ban by the post's id holds its author", async () => {
  const author = uuid(0xa3);
  const id = await post(author);
  const { reportId } = await report(id, reader);
  const decision = await act({ targetId: id, action: 'ban' });
  expect(decision).toEqual({
    decisionId: expect.any(String),
    action: 'ban',
    targetType: 'Post',
    targetId: id,
    resolvedReportIds: [reportId],
    restrictionId: expect.any(String),
  });
  const refused = await call('GET', `posts/${id}`, author);
  expect([refused.status, refused.body.code]).toEqual([403, 'account_banned']);
  expect(await queued(id)).toBeUndefined();
  const reports = await sql(`SELECT status FROM moderation_report WHERE target_id = '${id}'`);
  expect(reports).toEqual([{ status: 'resolved' }]);
  const [held] = await sql(`SELECT principal_id AS author FROM moderation_restriction WHERE kind = 'ban'`);
  expect(parseIdentityUUID(held.author)).toBe(author);
});

test("a removal by the post's id masks it to its readers", async () => {
  const id = await post(uuid(0xa4));
  await report(id, reader);
  await act({ targetId: id, action: 'remove' });
  const seen = await ok('GET', `posts/${id}`, reader);
  expect(seen.body ?? null).toBeNull();
  expect(seen.moderationRemovedAt).toEqual(time);
  expect((await ok('GET', `posts/${id}`, moderator)).body).toBe('hello');
});

test('a decision resolves the reports it names, by the ids the queue carries', async () => {
  const id = await post(uuid(0xa5));
  await report(id, reader);
  await report(id, other, { reason: 'harassment' });
  const named = (await queued(id)).reports.find((held: any) => held.reporterId === other).id;
  expect((await act({ targetId: id, action: 'dismiss', reportIds: [named] })).resolvedReportIds).toEqual([named]);
  expect((await queued(id)).reports.map((held: any) => held.reporterId)).toEqual([reader]);
});

test("a decision resolves a report that holds the post's id hyphenated", async () => {
  const id = await post(uuid(0xa6));
  const { reportId } = await report(id, reader);
  await sql(`UPDATE moderation_report SET target_id = (SELECT CAST(id AS TEXT) FROM post WHERE created_by = '${hyphenated(0xa6)}') WHERE target_id = '${id}'`);
  expect((await act({ targetId: id, action: 'dismiss' })).resolvedReportIds).toEqual([reportId]);
});

test('a timeout says when it ends, and an escalation names its message', async () => {
  const author = uuid(0xa7);
  const id = await post(author);
  await report(id, reader);
  const escalated = await act({ targetId: id, action: 'escalate', internalNote: 'urgent' });
  expect(escalated.escalationId).toEqual(expect.any(String));
  const [message] = await sql('SELECT CAST(id AS TEXT) AS id, state, target_id, escalated_by, reason, internal_note, CAST(target_snapshot AS TEXT) AS snapshot FROM platform_escalation_queue');
  expect(parseIdentityUUID(message.id)).toBe(escalated.escalationId);
  expect(JSON.parse(message.snapshot).body).toBe('hello');
  expect([message.state, message.target_id, message.escalated_by, message.reason, message.internal_note]).toEqual(['ready', id, uuid(0xc1), 'rules', 'urgent']);
  const timeout = await act({ targetId: id, action: 'timeout', durationSeconds: 3600 });
  expect(timeout.expiresAt).toEqual(time);
  const refused = await call('POST', 'posts', author, { body: 'again' });
  expect([refused.status, refused.body.code]).toEqual([403, 'account_timed_out']);
  await report(id, other);
  const history = (await queued(id)).authorHistory;
  expect(history).toEqual({ priorRestrictionsCount: 1, activeRestrictionKind: 'timeout', activeRestrictionExpiresAt: time });
});

test('a topic keyed by a text is reported, listed and removed by it', async () => {
  // Both are shaped as one base62 UUID.
  for (const slug of ['7', '007']) await ok('POST', 'topics', uuid(0xa8), { slug, about: slug });
  await ok('POST', 'topic/007/report', reader, { reason: 'spam' });
  expect((await call('POST', 'topic/07/report', reader, { reason: 'spam' })).status).toBe(404);
  expect((await queued('007')).targetType).toBe('Topic');
  expect((await act({ targetType: 'Topic', targetId: '7', action: 'dismiss' })).resolvedReportIds).toEqual([]);
  expect((await act({ targetType: 'Topic', targetId: '007', action: 'remove' })).resolvedReportIds).toHaveLength(1);
  expect((await ok('GET', 'topics/7', reader)).about).toBe('7');
  expect((await ok('GET', 'topics/007', reader)).about ?? null).toBeNull();
});

test('the queue is read a page at a time', async () => {
  const ids = [await post(uuid(0xa9)), await post(uuid(0xa9)), await post(uuid(0xa9))];
  for (const id of ids) await report(id, reader);
  const items = (await ok('GET', 'moderation/queue?limit=100', moderator)).items;
  const all = items.map((item: any) => item.targetId);
  const times = items.map((item: any) => Date.parse(item.latestReportedAt));
  expect(times).toEqual([...times].sort((a, b) => b - a));
  const paged: string[] = [];
  let next: string | null = null;
  do {
    const page: any = await ok('GET', `moderation/queue?limit=1${next === null ? '' : `&cursor=${next}`}`, moderator);
    expect(page.items).toHaveLength(1);
    paged.push(page.items[0].targetId);
    next = page.next;
  } while (next !== null);
  expect(paged).toEqual(all);
  expect(all.slice(0, 3).sort()).toEqual([...ids].sort());
  expect((await call('GET', 'moderation/queue?cursor=nope', moderator)).status).toBe(400);
});
