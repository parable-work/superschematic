/*
Run by TestPlTsWrittenPages on the generated router and repositories of
fixture-pl-ts-written-api: pages whose draft their editors write together,
that a link opens (#1360) and that mention people (#1348), with no tenants,
where a guest is a mark on the user.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import { type Principal, type RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { shareLinkAuthenticator } from '@superschematic/http-runtime/postgres';
import { createOrm } from '@schemas/fixture-pl-ts-written-db-types/orm';
import { parseIdentityUUID } from 'superscalar/scalars';

const { API_DIR, CREATE_SQL: createSQL, SQLITE_FILE: sqliteFile, SUPERSCHEMATIC_RULES_TEST_DATABASE_URL: dsn } = process.env;
const dialect = process.env.ORM_DIALECT ?? 'postgres';
if (!API_DIR || !createSQL || (dialect === 'sqlite' ? !sqliteFile : !dsn)) throw new Error('API_DIR, CREATE_SQL and a database are required');
const { buildRouter, operationSpecs } = await import(`${API_DIR}/router.ts`);

const raw = (n: number) => `00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`;
const uuid = (n: number) => parseIdentityUUID(raw(n))! as string;
const [OWNER, READER, STRANGER, DISABLED, LATE, GUEST, UNKNOWN] = [0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xff].map(uuid) as [string, string, string, string, string, string, string];

const schema = `written_ts_${process.hrtime.bigint()}`;
let admin: pg.Client | undefined;
let pool: pg.Pool | undefined;
let sqlite: { close(): void } | undefined;
let orm: any;
let app: Hono;

interface Asks {
  readonly as?: string;
  readonly link?: string;
}

async function call(method: string, path: string, { as, link }: Asks, body?: unknown): Promise<{ status: number; body: any }> {
  const response = await app.request(`http://one.test${path}`, {
    method,
    headers: { ...(as !== undefined ? { authorization: `Test ${as}` } : {}), ...(link !== undefined ? { 'share-link': link } : {}), ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
  });
  const text = await response.text();
  try {
    return { status: response.status, body: JSON.parse(text) };
  } catch {
    return { status: response.status, body: text };
  }
}

/** Calls the operation name on the page id. */
const op = (name: string, id: string, who: Asks, body?: unknown) => {
  const spec = operationSpecs[name];
  if (spec === undefined) throw new Error(`no operation ${name}: ${Object.keys(operationSpecs)}`);
  return call(spec.method, spec.path.replace(/\{\w+\}/u, id), who, spec.method === 'GET' ? undefined : (body ?? {}));
};
const done = async (name: string, id: string, who: Asks, body?: unknown): Promise<any> => {
  const answer = await op(name, id, who, body);
  if (answer.status !== 200) throw new Error(`${name} answered ${answer.status}: ${JSON.stringify(answer.body)}`);
  return answer.body.data;
};

const owner: Asks = { as: OWNER };
const newPage = async (title: string, input: object = {}): Promise<string> => {
  const answer = await call('POST', '/api/pages', owner, { title, audience: null, audienceNamed: null, ...input });
  if (answer.status !== 200) throw new Error(JSON.stringify(answer.body));
  return answer.body.data.id;
};
const paragraph = (...ids: string[]) => ({
  type: 'paragraph',
  content: [{ type: 'text', text: 'ask ' }, ...ids.map(key => ({ type: 'mention', attrs: { table: 'Person', key } }))],
});
const edit = (...ids: string[]) => ({ field: 'body', edits: [{ insert: paragraph(...ids), at: 'end' }] });
const shared = { audience: 'named', audienceNamed: [READER, DISABLED] };
const sorted = (ids?: string[]) => ids && [...ids].sort();

/** A link's token that opens page at level, made as the operation makes it. */
async function linkTo(page: string, level: 'read' | 'comment'): Promise<string> {
  const { createHash, randomBytes } = await import('node:crypto');
  const token = `link_${randomBytes(32).toString('base64url')}`;
  const link = await orm.asSystem().shareLink.createOne({ targetType: 'Page', targetId: page, level, tokenHash: createHash('sha256').update(token).digest('hex'), createdBy: OWNER });
  await orm.asSystem().page.updateOne(page, { audience: 'named', [level === 'read' ? 'audienceNamed' : 'audienceComment']: { add: [link.id] } });
  return token;
}

beforeAll(async () => {
  const seed = [
    ...[0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6].map(n => `INSERT INTO person (id, email, name, guest) VALUES ('${raw(n)}', 'p${n}@example.test', 'P${n}', ${n === 0xa6});`),
    `INSERT INTO user_credential (id, user_id, password_hash, disabled_at) VALUES ('${raw(0x200)}', '${raw(0xa4)}', 'x', '2026-01-01T00:00:00.000000Z');`,
  ].join('\n');
  if (dialect === 'sqlite') {
    const { Database } = await import('bun:sqlite');
    const file = new Database(sqliteFile!, { create: true });
    file.exec(readFileSync(createSQL!, 'utf8'));
    file.exec(seed);
    file.close();
    const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
    const opened = openSqlite(sqliteFile!);
    // A D1 binding: the same statements, and no BEGIN for a transaction.
    const d1 = { prepare: (sql: string) => opened.prepare(sql), batch: (statements: any) => opened.batch(statements), exec: (sql: string) => opened.exec(sql), close: () => opened.close() };
    const db: any = process.env.SQLITE_BINDING === 'd1' ? d1 : opened;
    sqlite = db;
    orm = (await import('@schemas/fixture-pl-ts-written-db-types/orm/sqlite')).createOrm(db);
  } else {
    admin = new pg.Client({ connectionString: dsn });
    await admin.connect();
    await admin.query(`CREATE SCHEMA ${schema}`);
    await admin.query(`SET search_path = ${schema}, public`);
    await admin.query(readFileSync(createSQL!, 'utf8'));
    await admin.query(seed);
    pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 4 });
    orm = createOrm(pool);
  }
  const callers = async (ctx: RequestContext): Promise<Principal | null> => {
    const header = ctx.headers.get('authorization');
    if (!header?.startsWith('Test ')) return null;
    const subject = header.slice('Test '.length);
    return { subject, kind: 'user', permissions: [], ...(subject === GUEST ? { guest: true } : {}) };
  };
  app = new Hono();
  app.route('/', buildRouter({}, { authenticate: shareLinkAuthenticator({ orm, inner: callers }), orm }));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
});

afterAll(async () => {
  sqlite?.close();
  await pool?.end();
  await admin?.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  await admin?.end();
});

describe(`pages written together on ${dialect}`, () => {
  test('an edit answers whom it mentions that may not read the page', async () => {
    const page = await newPage('First', shared);
    const said = async (...ids: string[]) => {
      const out = await done('collaborativeEditDocument', page, owner, edit(...ids));
      expect(out.committed).toBe(true);
      return out;
    };
    expect(await said()).not.toHaveProperty('mentionsUnread');
    // An id of nobody is no mention.
    expect(sorted((await said(READER, STRANGER, DISABLED, UNKNOWN, OWNER)).mentionsUnread)).toEqual(sorted([STRANGER, DISABLED])!);
    expect(await said(STRANGER)).not.toHaveProperty('mentionsUnread');
    expect((await said(STRANGER, LATE)).mentionsUnread).toEqual([LATE]);
    const second = await newPage('Second', shared);
    expect((await done('collaborativeEditDocument', second, owner, edit(READER))).mentionsUnread).toEqual([]);
  });

  test('an update answers the same, once', async () => {
    const first = await newPage('Source', shared);
    await done('collaborativeEditDocument', first, owner, edit(READER, STRANGER, LATE));
    const { snapshot } = await done('collaborativeReadDraft', first, owner, {});
    const page = await newPage('Target', shared);
    expect(sorted((await done('collaborativeApplyUpdate', page, owner, { update: snapshot })).mentionsUnread)).toEqual(sorted([STRANGER, LATE])!);
    expect(await done('collaborativeApplyUpdate', page, owner, { update: snapshot })).not.toHaveProperty('mentionsUnread');
  });

  test('a public page is read by everybody it mentions but a user who is disabled', async () => {
    const page = await newPage('Open', { audience: 'public' });
    expect((await done('collaborativeEditDocument', page, owner, edit(READER, STRANGER, GUEST, DISABLED))).mentionsUnread).toEqual([DISABLED]);
    // Everyone is the signed-in people who are no guests.
    const members = await newPage('Members', { audience: 'everyone' });
    expect((await done('collaborativeEditDocument', members, owner, edit(STRANGER, GUEST))).mentionsUnread).toEqual([GUEST]);
  });

  test('a link alone reads the draft of its page, and writes none of it', async () => {
    const page = await newPage('Linked');
    const other = await newPage('Not linked');
    await done('collaborativeEditDocument', page, owner, edit());
    for (const level of ['read', 'comment'] as const) {
      const link = await linkTo(page, level);
      const reached: string[] = [];
      for (const [name, spec] of Object.entries<any>(operationSpecs)) {
        const { status } = await call(spec.method, spec.path.replace(/\{\w+\}/u, page), { link }, spec.method === 'GET' ? undefined : {});
        if (status !== 401) reached.push(name);
      }
      expect(reached.sort()).toEqual(['collaborativeDraft', 'collaborativeListHistory', 'collaborativeReadDocument', 'collaborativeReadDraft', 'getPage', 'opened']);
      expect(JSON.stringify(await done('collaborativeReadDocument', page, { link }, { field: 'body' }))).toContain('ask');
      expect((await op('collaborativeReadDocument', other, { link }, { field: 'body' })).status).toBe(404);
      expect((await op('collaborativeReadDraft', other, { link }, {})).status).toBe(404);
      const id = createdLink(await orm.asSystem().shareLink.findMany({ targetId: { eq: page } }));
      const as = orm.as({ subject: id, kind: 'link', links: [id], permissions: [] });
      const refused = await as.page.collaborative.editDocument(page, edit()).then(() => 'done', (error: Error) => error.name);
      expect(refused).toBe('AccessRefusedError');
    }
  });

  test('a guest of no tenant reads what names them, and never everyone\'s', async () => {
    const guest: Asks = { as: GUEST };
    const status = async (input: object, who: Asks) => (await op('getPage', await newPage('G', input), who)).status;
    expect(await status({ audience: 'everyone' }, guest)).toBe(404);
    expect(await status({ audience: 'everyone' }, { as: STRANGER })).toBe(200);
    expect(await status({ audience: 'everyone', audienceNamed: [GUEST] }, guest)).toBe(200);
    expect(await status({ audience: 'public' }, guest)).toBe(200);
    expect(await status({ audience: 'public' }, { as: STRANGER })).toBe(200);
    expect(await status({ audience: 'named', audienceNamed: [GUEST] }, guest)).toBe(200);
    expect(await status({ audience: 'private' }, guest)).toBe(404);
  });

  test('a tool call of an edit answers it too', async () => {
    const page = await newPage('Tool', shared);
    const ask = (method: string, params: object) =>
      app.request('http://one.test/api/mcp', {
        method: 'POST',
        headers: { authorization: `Test ${OWNER}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
        body: JSON.stringify({ jsonrpc: '2.0', id: 1, method, params }),
      }).then(async response => {
        const text = await response.text();
        return JSON.parse(text.slice(text.indexOf('{')));
      });
    const { result } = await ask('tools/list', {});
    const tool = result.tools.find((each: any) => each.name.endsWith('edit_document'));
    const answer = await ask('tools/call', { name: tool.name, arguments: { id: page, ...edit(STRANGER) } });
    expect(answer.result.isError).toBeFalsy();
    expect(answer.result.structuredContent.mentionsUnread).toEqual([STRANGER]);
    // What a client may validate the answer by names the member, or lets it by.
    const output = tool.outputSchema;
    if (output?.additionalProperties === false) expect(Object.keys(output.properties)).toContain('mentionsUnread');
  });
});

/** The newest link among rows. */
function createdLink({ rows }: { rows: { id: string; createdAt: Date }[] }): string {
  return [...rows].sort((a, b) => new Date(b.createdAt).getTime() - new Date(a.createdAt).getTime())[0]!.id;
}
