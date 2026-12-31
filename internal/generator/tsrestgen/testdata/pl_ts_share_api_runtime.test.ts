/*
Pages opened by a link, shared by address, public and telling whom they
mention, end to end (#1360, #1348), run by TestPlTsShareAPI with API_DIR set
to the materialized package of fixture-share-api and CREATE_SQL,
SQLITE_FILE and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL as
audience_levels_runtime.test.ts takes them. On Postgres the server connects
as a role of its own, which row-level security holds.

A request names its caller in its Authorization header, of a scheme of the
test's own: `Test <subject>:<permissions>` is a user holding those
permissions, `Test guest=<subject>` a guest, and `Test bad` a credential
that does not verify. Its host names its tenant.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import { createLogger, unauthorized, type Principal, type RequestContext } from '@superschematic/http-runtime';
import { createTestTenantContext, errorHandler, notFoundHandler, withTenant } from '@superschematic/http-runtime/hono';
import { createNotifier, indexSearch, searchTables, shareLinkAuthenticator } from '@superschematic/http-runtime/postgres';
import { createOrm } from '@schemas/fixture-share-db-types/orm';
import { noticeWorkQueue } from '@schemas/fixture-share-db-types/queues';
import { parseIdentityUUID } from 'superscalar/scalars';

const { API_DIR, CREATE_SQL: createSQL, SQLITE_FILE: sqliteFile, SUPERSCHEMATIC_RULES_TEST_DATABASE_URL: dsn } = process.env;
const dialect = process.env.ORM_DIALECT ?? 'postgres';
if (!API_DIR || !createSQL || (dialect === 'sqlite' ? !sqliteFile : !dsn)) throw new Error('API_DIR, CREATE_SQL and a database are required');
const { buildRouter, operationSpecs } = await import(`${API_DIR}/router.ts`);

const raw = (n: number) => `00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`;
/** A UUID's wire form, which a row and a view hold. */
const uuid = (n: number) => parseIdentityUUID(raw(n))! as string;

const ONE = raw(0x11);
const TWO = raw(0x12);
const OWNER = uuid(0xa1);
const READER = uuid(0xa2);
const COMMENTER = uuid(0xa3);
const EDITOR = uuid(0xa4);
const STRANGER = uuid(0xa5);
const GUEST = uuid(0xa6);
const GONE = uuid(0xa7);
const DISABLED = uuid(0xa8);
const ELSEWHERE = uuid(0xa9);
const NOWHERE = uuid(0xff);
const people: Record<string, string> = { OWNER, READER, COMMENTER, EDITOR, STRANGER, GUEST, GONE, DISABLED, ELSEWHERE };

const callers = async (ctx: RequestContext): Promise<Principal | null> => {
  const header = ctx.headers.get('authorization');
  if (!header?.startsWith('Test ')) return null;
  const [who, permissions = ''] = header.slice('Test '.length).split(':');
  if (who === 'bad') throw unauthorized('Invalid credential');
  const guest = who!.startsWith('guest=');
  const [, kind, subject] = /^(agent|party|extension)=(.+)$/u.exec(who!) ?? [];
  if (kind !== undefined) return { subject: subject!, kind: kind as Principal['kind'], ...(kind === 'agent' ? { actingFor: { kind: 'user', subject: OWNER } } : {}), permissions: permissions === '' ? [] : permissions.split(',') } as Principal;
  return { subject: guest ? who!.slice('guest='.length) : who!, kind: 'user', permissions: permissions === '' ? [] : permissions.split(','), ...(guest ? { guest: true } : {}) };
};

const schema = `share_ts_${process.hrtime.bigint()}`;
let admin: pg.Client | undefined;
let pool: pg.Pool | undefined;
let sqlite: { close(): void } | undefined;
let orm: any;
let app: Hono;
const lines: string[] = [];
const tokens: string[] = [];
/** Makes the hand-written operations fail, for the line the server logs of it. */
let failing = false;

interface Answer {
  readonly status: number;
  readonly code?: string;
  readonly data?: any;
  readonly body: any;
}
interface Asks {
  /** The credential; nobody without one. */
  readonly as?: string;
  readonly link?: string;
  readonly host?: string;
}

const headersOf = ({ as, link, host }: Asks): Record<string, string> => ({
  host: host ?? 'one.test',
  ...(as !== undefined ? { authorization: `Test ${as}` } : {}),
  ...(link !== undefined ? { 'share-link': link } : {}),
});

async function call(method: string, path: string, who: Asks, body?: unknown): Promise<Answer> {
  const response = await app.request(`http://${who.host ?? 'one.test'}/api/${path}`, {
    method,
    headers: { ...headersOf(who), ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
  });
  const text = await response.text();
  let answer: any;
  try {
    answer = JSON.parse(text);
  } catch {
    answer = text;
  }
  return { status: response.status, code: answer?.code, data: answer?.data, body: answer };
}

/** The data of a call that succeeds. */
async function ok(method: string, path: string, who: Asks, body?: unknown): Promise<any> {
  const answer = await call(method, path, who, body);
  if (answer.status !== 200) throw new Error(`${method} ${path} answered ${answer.status}: ${JSON.stringify(answer.body)}`);
  return answer.data;
}

/** What a call is answered with: its status, and its code when refused. */
async function said(method: string, path: string, who: Asks, body?: unknown): Promise<string> {
  const { status, code } = await call(method, path, who, body);
  return code === undefined ? String(status) : `${status} ${code}`;
}

const owner: Asks = { as: OWNER };
/** Where the pages are exported from. */
const EXPORT = operationSpecs.exportPages.path.replace(/^\/api\//u, '');
const inOne = <T>(run: () => T): T => withTenant(createTestTenantContext(ONE), run);
const newPage = (title: string, input: Record<string, unknown> = {}, who: Asks = owner): Promise<any> => ok('POST', 'pages', who, { title, ...input });

/** A new link to a page or a note, and its token. */
async function linkTo(path: string, level: string, who: Asks = owner, more: Record<string, unknown> = {}): Promise<{ link: any; token: string }> {
  const made = await ok('POST', `${path}/links`, who, { level, ...more });
  tokens.push(made.token);
  return made;
}

/** A document that mentions people, and links to a stranger beside, which mentions nobody. */
const mentioning = (...ids: string[]) => ({
  type: 'doc',
  content: [{ type: 'paragraph', content: [{ type: 'text', text: 'Hello ' }, ...ids.map(key => ({ type: 'mention', attrs: { table: 'Person', key } }))] }],
});

/** A statement of the test's own, in a transaction, which row-level security holds to the tenant. */
const sql = async (text: string): Promise<any[]> => (await inOne(() => orm.asSystem().transaction((tx: any) => tx.query(text)))).rows;
/** A page's key as the database writes it. */
const keyOf = async (page: any): Promise<string> => (await sql(`SELECT id FROM page WHERE title = '${page.title}'`))[0].id;

/** The columns of a page, as the database holds them. */
const held = (id: string): Promise<any> => inOne(() => orm.asSystem().page.findOne({ id: { eq: id } }));

beforeAll(async () => {
  const seed = [
    `INSERT INTO workspace (id, host) VALUES ('${ONE}', 'one.test'), ('${TWO}', 'two.test');`,
    ...Object.entries(people).map(([name], i) => `INSERT INTO person (id, email, name) VALUES ('${raw(0xa1 + i)}', '${name.toLowerCase()}@example.test', '${name}');`),
    ...Object.keys(people).map((name, i) =>
      `INSERT INTO member (id, tenant_id, user_id, guest, revoked_at) VALUES ('${raw(0x100 + i)}', '${name === 'ELSEWHERE' ? TWO : ONE}', '${raw(0xa1 + i)}', ${name === 'GUEST'}, ${name === 'GONE' ? "'2026-01-01T00:00:00.000000Z'" : 'NULL'});`
    ),
    `INSERT INTO user_credential (id, user_id, password_hash, disabled_at) VALUES ('${raw(0x200)}', '${raw(0xa8)}', 'x', '2026-01-01T00:00:00.000000Z');`,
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
    orm = (await import('@schemas/fixture-share-db-types/orm/sqlite')).createOrm(db);
  } else {
    admin = new pg.Client({ connectionString: dsn });
    await admin.connect();
    await admin.query(`CREATE SCHEMA ${schema}`);
    await admin.query(`SET search_path = ${schema}, public`);
    await admin.query(readFileSync(createSQL!, 'utf8'));
    await admin.query(seed);
    await admin.query(`CREATE ROLE ${schema} LOGIN PASSWORD 'share'`);
    await admin.query(`GRANT USAGE ON SCHEMA ${schema} TO ${schema}; GRANT ALL ON ALL TABLES IN SCHEMA ${schema} TO ${schema}; GRANT ALL ON ALL SEQUENCES IN SCHEMA ${schema} TO ${schema}`);
    const url = new URL(dsn!);
    url.username = schema;
    url.password = 'share';
    pool = new pg.Pool({ connectionString: url.toString(), options: `-c search_path=${schema},public`, max: 4 });
    orm = createOrm(pool);
  }
  const count = async () => {
    if (failing) throw new Error('the count failed');
    return { count: String((await orm.page.findMany({}, { limit: 1000 })).rows.length) };
  };
  app = new Hono();
  app.route(
    '/',
    buildRouter(
      { pages: { countPages: count, recentPages: count } },
      {
        authenticate: shareLinkAuthenticator({ orm, inner: callers }),
        orm,
        logger: createLogger({}, { level: 'debug', write: line => lines.push(line) }),
        tenancy: { lookupHost: (host: string) => ({ 'one.test': ONE, 'two.test': TWO })[host] ?? null },
      }
    )
  );
  app.notFound(notFoundHandler());
  app.onError(errorHandler(undefined, { logger: createLogger({}, { level: 'debug', write: line => lines.push(line) }) }));
});

afterAll(async () => {
  sqlite?.close();
  await pool?.end();
  await admin?.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  await admin?.query(`DROP ROLE IF EXISTS ${schema}`);
  await admin?.end();
});

/** What a link alone reaches: TestPlBuildOpenToLinks's list, and the public route. */
const OPEN = [
  'getNote', 'listNotes',
  'commentsGetMessage', 'commentsListEdits', 'commentsListMessages', 'commentsListPinned', 'commentsListReactions', 'commentsPost', 'commentsReact', 'commentsView',
  'treeAncestors', 'treeSubtree',
  'backlinks', 'references',
  'countPages', 'exportPages', 'getPage', 'listPages',
  'noteFeaturesAccess', 'noteLinksOpened', 'pageFeaturesAccess', 'pageLinksOpened',
  'sitePage',
];

describe(`the share operations on ${dialect}`, () => {
  test('a link alone reaches the operations open to links, and every other is 401 as for nobody', async () => {
    const page = await newPage('Open');
    const { token } = await linkTo(`pages/${page.id}`.replace('pages/', 'page/'), 'comment');
    const reached: string[] = [];
    for (const [name, spec] of Object.entries<any>(operationSpecs)) {
      const path = spec.path.replace(/^\/api\//u, '').replace(/\{\w+\}/gu, page.id);
      const body = spec.method === 'GET' || spec.method === 'DELETE' ? undefined : {};
      const alone = await said(spec.method, path, { link: token }, body);
      if (!alone.startsWith('401')) reached.push(name);
      const nobody = await said(spec.method, path, {}, body);
      if (name !== 'sitePage' && !nobody.startsWith('401')) throw new Error(`nobody reaches ${name}: ${nobody}`);
    }
    expect(reached.sort()).toEqual([...OPEN].sort());
  });

  test('a link alone reads and comments as far as its level goes, on its page alone', async () => {
    const page = await newPage('Shared');
    const other = await newPage('Other');
    const read = await linkTo(`page/${page.id}`, 'read');
    const comment = await linkTo(`page/${page.id}`, 'comment');
    for (const { token } of [read, comment]) {
      expect((await ok('GET', `pages/${page.id}`, { link: token })).title).toBe('Shared');
      expect(await said('GET', `pages/${other.id}`, { link: token })).toBe('404 not_found');
      expect((await ok('GET', 'pages', { link: token })).items.map((row: any) => row.id)).toEqual([page.id]);
      expect((await ok('GET', 'pages/count', { link: token })).count).toBe('1');
      const exported = JSON.stringify(await call('GET', EXPORT, { link: token }));
      expect(exported).toContain('Shared');
      expect(exported).not.toContain('Other');
      expect(await said('GET', 'boards', { link: token })).toBe('401 unauthorized');
    }
    const post = (link: string) => said('POST', `page/${page.id}/comments/post`, { link }, { body: 'Hello' });
    expect(await post(read.token)).toBe('403 forbidden');
    expect(await post(comment.token)).toBe('200');
    // Beside a caller the link adds to what they see, and they comment as themselves.
    expect((await ok('GET', `pages/${page.id}`, { as: STRANGER, link: read.token })).title).toBe('Shared');
    expect(await said('GET', `pages/${page.id}`, { as: STRANGER })).toBe('404 not_found');
    expect(await said('PATCH', `pages/${page.id}`, { as: STRANGER, link: comment.token }, { title: 'Mine' })).toBe('403 forbidden');
    await ok('POST', `page/${page.id}/comments/post`, { as: `guest=${GUEST}`, link: comment.token }, { body: 'As a guest' });
    const { items } = await ok('POST', `page/${page.id}/comments/list-messages`, owner, {});
    expect(items.map((message: any) => message.author)).toEqual([comment.link.id, GUEST]);
  });

  test('behind the route, the repositories refuse a link every write', async () => {
    const page = await newPage('Held');
    const { link } = await linkTo(`page/${page.id}`, 'comment');
    await inOne(async () => {
      // Whatever its lists say: the link is named as an editor here.
      await orm.asSystem().page.updateOne(page.id, { audienceEdit: { add: [link.id] } });
      const as = orm.as({ subject: link.id, kind: 'link', links: [link.id], permissions: ['pages.share'] });
      for (const [what, write] of Object.entries<() => Promise<unknown>>({
        create: () => as.page.createOne({ title: 'x' }),
        createMany: () => as.page.createMany([{ title: 'x' }]),
        update: () => as.page.updateOne(page.id, { title: 'x' }),
        updateMany: () => as.page.updateMany({ id: { eq: page.id } }, { title: 'x' }),
        delete: () => as.page.deleteOne(page.id),
        deleteMany: () => as.page.deleteMany({ id: { eq: page.id } }),
        restore: () => as.page.restore(page.id),
        move: () => as.page.tree.moveTo(page.id, { parent: null }),
        rank: () => as.page.rank.moveToEnd(page.id, {}),
        reference: () => as.references.add({ from: { table: 'Page', key: page.id }, to: { table: 'Page', key: page.id } }),
        note: () => as.note.createOne({ title: 'x' }),
        board: () => as.board.createOne({ title: 'x' }),
      })) {
        const outcome = await write().then(() => 'done', (error: Error) => error.name);
        expect(`${what}: ${outcome}`).toBe(`${what}: AccessRefusedError`);
      }
      expect((await as.board.findMany({})).rows).toEqual([]);
    });
    expect((await held(page.id)).title).toBe('Held');
  });

  test('a link that opens nothing answers alike, alone, signed in and on a public route', async () => {
    const page = await newPage('States', { audience: 'public' });
    const path = `page/${page.id}`;
    const revoked = await linkTo(path, 'read');
    await ok('POST', `${path}/links/${revoked.link.id}/revoke`, owner);
    const ended = await linkTo(path, 'read');
    await inOne(() => orm.asSystem().shareLink.updateOne(ended.link.id, { endsAt: new Date(Date.now() - 1000) }));
    const dropped = await linkTo(path, 'read');
    await inOne(() => orm.asSystem().shareLink.updateOne(dropped.link.id, { targetType: 'Board' }));
    const good = await linkTo(path, 'read');
    const unknown = `link_${'A'.repeat(43)}`;
    for (const [what, link, host] of [
      ['unknown', unknown],
      ['malformed', 'link_short'],
      ['empty', 'x'],
      ['revoked', revoked.token],
      ['ended', ended.token],
      ['of a table that takes none', dropped.token],
      ["another tenant's", good.token, 'two.test'],
    ] as [string, string, string?][]) {
      const answers = new Set<string>();
      for (const as of [undefined, host ? ELSEWHERE : STRANGER]) {
        for (const route of [`pages/${page.id}`, 'pages', `site/pages/${page.id}`]) {
          const { status, body } = await call('GET', route, { ...(as ? { as } : {}), link, ...(host ? { host } : {}) });
          answers.add(JSON.stringify({ status, code: body.code, detail: body.detail }));
        }
      }
      expect(`${what}: ${[...answers].join(' ')}`).toMatch(/: \{"status":403,"code":"link_ended"[^{]*\}$/u);
    }
    // The page is public without the link.
    expect((await ok('GET', `site/pages/${page.id}`, {})).title).toBe('States');
    expect((await ok('GET', `site/pages/${page.id}`, { link: good.token })).title).toBe('States');
    // A credential that does not verify is its own 401, and never the link's caller.
    expect(await said('GET', `pages/${page.id}`, { as: 'bad', link: good.token })).toBe('401 unauthorized');
    expect(await said('GET', `site/pages/${page.id}`, { as: 'bad', link: good.token })).toBe('401 unauthorized');
    const edit = await linkTo(path, 'edit');
    expect(await said('GET', `pages/${page.id}`, { link: edit.token })).toBe('401 sign_in_required');
    expect(await said('GET', `site/pages/${page.id}`, { link: edit.token })).toBe('401 sign_in_required');
    expect(await said('PATCH', `pages/${page.id}`, { as: STRANGER, link: edit.token }, { title: 'Mine' })).toBe('403 forbidden');
  });

  test('a stream resolves its link again, and ends when it is revoked', async () => {
    const page = await newPage('Streamed');
    const { link, token } = await linkTo(`page/${page.id}`, 'read');
    const response = await app.request(`http://one.test/api/pages/${page.id}`, { headers: { ...headersOf({ link: token }), accept: 'text/event-stream' } });
    expect(response.status).toBe(200);
    const reader = response.body!.getReader();
    const decoder = new TextDecoder();
    let text = '';
    const until = async (what: string): Promise<void> => {
      while (!text.includes(what)) {
        const { done, value } = await reader.read();
        if (done) throw new Error(`the stream ended before ${what}: ${text}`);
        text += decoder.decode(value);
      }
    };
    await until('Streamed');
    await ok('POST', `page/${page.id}/links/${link.id}/revoke`, owner);
    await until('link_ended');
    expect((await reader.read()).done).toBe(true);
  });

  test('a read, a list, an export, a stream and a tool call show each caller the same pages', async () => {
    const mark = `quokka${Date.now()}`;
    const parents: Record<string, any> = {};
    const made: Record<string, any> = {};
    for (const audience of ['public', 'everyone', 'named', 'private']) {
      parents[audience] = await newPage(`${mark} ${audience}`, { audience, audienceNamed: audience === 'named' ? [READER, GUEST] : null });
      made[audience] = parents[audience];
      made[`under ${audience}`] = await newPage(`${mark} under ${audience}`, { audience: 'inherit', parentId: parents[audience].id });
    }
    const { token } = await linkTo(`page/${made.named.id}`, 'read');
    const under = (...names: string[]) => names.flatMap(name => [name, `under ${name}`]).sort();
    for (const [what, who, want] of [
      ['a member', { as: STRANGER }, under('public', 'everyone')],
      ['a member it names', { as: READER }, under('public', 'everyone', 'named')],
      ['a guest', { as: `guest=${NOWHERE}` }, under('public')],
      ['a guest it names', { as: `guest=${GUEST}` }, under('public', 'named')],
      ['a guest with a link', { as: `guest=${NOWHERE}`, link: token }, under('public', 'named')],
      ['a link alone', { link: token }, under('public', 'named')],
      ['its owner', owner, under('public', 'everyone', 'named', 'private')],
    ] as [string, Asks, string[]][]) {
      const names = (text: string) => Object.keys(made).filter(name => text.includes(made[name].id)).sort();
      expect({ what, list: names(JSON.stringify(await ok('GET', 'pages', who))) }).toEqual({ what, list: want });
      expect({ what, export: names(JSON.stringify((await call('GET', EXPORT, who)).body)) }).toEqual({ what, export: want });
      for (const [name, page] of Object.entries(made)) {
        const status = want.includes(name) ? 200 : 404;
        expect({ what, name, status: (await call('GET', `pages/${page.id}`, who)).status }).toEqual({ what, name, status });
        const stream = await app.request(`http://one.test/api/pages/${page.id}`, { headers: { ...headersOf(who), accept: 'text/event-stream' } });
        const reader = stream.body!.getReader();
        const first = new TextDecoder().decode((await reader.read()).value);
        await reader.cancel();
        expect({ what, name, streamed: first.includes(page.title) }).toEqual({ what, name, streamed: status === 200 });
        const tool = await app.request('http://one.test/api/mcp', {
          method: 'POST',
          headers: { ...headersOf(who), 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
          body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'get_page', arguments: { id: page.id } } }),
        });
        expect({ what, name, tool: (await tool.text()).includes(page.title) }).toEqual({ what, name, tool: status === 200 });
      }
    }
  });

  test('an agent run for a guest is one, and one for a member reads as a member', async () => {
    // What an agent's host makes a run's caller of, at each of its requests.
    const { withStanding } = await import(new URL('./people.js', import.meta.resolve('@superschematic/http-runtime/postgres')).href);
    const RUN = uuid(0x401);
    const run = (subject: string, more: object = {}) => ({ subject: RUN, kind: 'agent', actingFor: { kind: 'user', subject }, permissions: [], ...more });
    const page = await newPage('For members', { audience: 'everyone' });
    const named = await newPage('For the guest', { audience: 'named', audienceNamed: [GUEST, GONE] });
    const { link } = await linkTo(`page/${named.id}`, 'read');
    await inOne(async () => {
      const seen = async (principal: Principal) => {
        const as = orm.as(principal);
        return [page, named].map(async each => (await as.page.findOne({ id: { eq: each.id } })) !== null);
      };
      for (const [who, guest, want] of [
        [GUEST, true, [false, true]],
        [STRANGER, undefined, [true, false]],
        // Who left the tenant, and who never was in it, are nobody it vouches for.
        [ELSEWHERE, true, [false, false]],
        [NOWHERE, true, [false, false]],
      ] as const) {
        const principal = await withStanding(orm, run(who));
        expect(principal.guest).toBe(guest);
        expect(await Promise.all(await seen(principal))).toEqual([...want]);
      }
      // A run carries no link of the request that started it, and an agent is no guest for itself.
      expect(await withStanding(orm, run(STRANGER, { links: [link.id] }))).not.toHaveProperty('links');
      expect(await withStanding(orm, { subject: RUN, kind: 'agent', permissions: [] })).not.toHaveProperty('guest');
      // The flag is the person's as they are now.
      await sql(`UPDATE member SET guest = TRUE WHERE user_id = '${raw(0xa5)}'`);
      expect((await withStanding(orm, run(STRANGER))).guest).toBe(true);
      await sql(`UPDATE member SET guest = FALSE WHERE user_id = '${raw(0xa5)}'`);
    });
  });

  test('who may share a row makes, lists and revokes its links', async () => {
    const page = await newPage('Roles', { audience: 'named', audienceNamed: [READER, GUEST], audienceComment: [COMMENTER], audienceEdit: [EDITOR] });
    const other = await newPage('Not it');
    const path = `page/${page.id}/links`;
    const { link } = await linkTo(`page/${page.id}`, 'read');
    const elsewhere = await linkTo(`page/${other.id}`, 'read');
    const asked: [string, Asks, string][] = [
      ['nobody', {}, '401 unauthorized'],
      ['a link alone', { link: (await linkTo(`page/${page.id}`, 'comment')).token }, '401 unauthorized'],
      ['a stranger', { as: `${STRANGER}:pages.share` }, '404 not_found'],
      ['a reader', { as: `${READER}:pages.share` }, '403 forbidden'],
      ['a guest who reads', { as: `guest=${GUEST}` }, '403 forbidden'],
      ['a commenter', { as: COMMENTER }, '403 forbidden'],
      ['an editor', { as: EDITOR }, '403 forbidden'],
      ['an editor with the permission', { as: `${EDITOR}:pages.share` }, '200'],
      ['the owner', owner, '200'],
    ];
    for (const [what, who, want] of asked) {
      expect(`${what} lists: ${await said('GET', path, who)}`).toBe(`${what} lists: ${want}`);
      expect(`${what} creates: ${await said('POST', path, who, { level: 'read' })}`).toBe(`${what} creates: ${want}`);
      expect(`${what} revokes: ${await said('POST', `${path}/${link.id}/revoke`, who)}`).toBe(`${what} revokes: ${want}`);
      expect(`${what} invites: ${await said('POST', `page/${page.id}/invitations`, who, { email: 'a@example.test', level: 'read' })}`).toBe(`${what} invites: ${want}`);
      expect(`${what} lists invitations: ${await said('GET', `page/${page.id}/invitations`, who)}`).toBe(`${what} lists invitations: ${want}`);
    }
    expect(await said('POST', `${path}/${elsewhere.link.id}/revoke`, owner)).toBe('404 not_found');
    expect(await said('GET', `page/${NOWHERE}/links`, owner)).toBe('404 not_found');
    expect(await said('POST', path, owner, { level: 'admin' })).toMatch(/^400/u);
    expect(await said('POST', path, owner, { level: 'read', endsAt: '2020-01-01T00:00:00Z' })).toMatch(/^400/u);
    expect(await said('POST', `note/${(await ok('POST', 'notes', owner, { title: 'n' })).id}/links`, owner, { level: 'comment' })).toMatch(/^400/u);
    const listed = await ok('GET', path, owner);
    // Newest first, the revoked one among them, and no hash or token.
    expect(listed.map((each: any) => each.id).at(-1)).toBe(link.id);
    expect(listed.at(-1).revokedAt).toBeDefined();
    expect(JSON.stringify(listed)).not.toMatch(/hash|link_/iu);
    expect(Object.keys(listed[0]).sort()).toEqual(['createdAt', 'createdBy', 'id', 'level', 'targetId', 'targetType']);
  });

  test('what a page in the trash was given is listed and taken back, and nothing new is given to it', async () => {
    const page = await newPage('Trashed', { audience: 'named', audienceNamed: [READER], audienceEdit: [EDITOR] });
    const [links, invitations] = [`page/${page.id}/links`, `page/${page.id}/invitations`];
    // The list is newest first, and SQLite's times are in milliseconds: two
    // links made in one would come in the order of their random ids.
    const kept = await linkTo(`page/${page.id}`, 'read');
    await Bun.sleep(2);
    const read = await linkTo(`page/${page.id}`, 'read');
    await Bun.sleep(2);
    const edit = await linkTo(`page/${page.id}`, 'edit');
    const invited = await ok('POST', invitations, owner, { email: 'trash@example.test', level: 'read' });
    await ok('DELETE', `pages/${page.id}`, owner);
    expect(await said('POST', links, owner, { level: 'read' })).toBe('404 not_found');
    expect(await said('POST', invitations, owner, { email: 'late@example.test', level: 'read' })).toBe('404 not_found');
    const revokes = [`${links}/${read.link.id}/revoke`, `${links}/${edit.link.id}/revoke`, `${invitations}/${invited.id}/revoke`];
    const asked: [string, Asks, string][] = [
      ['a stranger', { as: STRANGER }, '404 not_found'],
      ['a reader', { as: READER }, '403 forbidden'],
      ['an editor', { as: EDITOR }, '403 forbidden'],
      ['an editor with the permission', { as: `${EDITOR}:pages.share` }, '200'],
      ['the owner', owner, '200'],
    ];
    for (const [what, who, want] of asked) {
      for (const path of [links, invitations]) expect(`${what} lists ${path}: ${await said('GET', path, who)}`).toBe(`${what} lists ${path}: ${want}`);
      for (const path of revokes) expect(`${what}: ${path}: ${await said('POST', path, who)}`).toBe(`${what}: ${path}: ${want}`);
    }
    expect((await ok('GET', links, owner)).map((each: any) => [each.id, each.revokedAt !== undefined])).toEqual([
      [edit.link.id, true],
      [read.link.id, true],
      [kept.link.id, false]
    ]);
    await sql(`UPDATE page SET deleted_at = NULL WHERE title = 'Trashed'`);
    expect(await said('GET', `pages/${page.id}`, { link: read.token })).toBe('403 link_ended');
    expect(await said('POST', 'page/links/accept', { as: STRANGER }, { token: edit.token })).toBe('403 link_ended');
    expect(await said('GET', `pages/${page.id}`, { link: kept.token })).toBe('200');
    await ok('POST', `${links}/${kept.link.id}/revoke`, owner);
    expect(await said('GET', `pages/${page.id}`, { link: kept.token })).toBe('403 link_ended');
  });

  test("a link's id goes into its level's list, on each audience, and comes out when it is revoked", async () => {
    const parent = await newPage('Parent');
    for (const audience of ['private', 'named', 'everyone', 'public', 'inherit']) {
      const page = await newPage(audience, { audience, ...(audience === 'inherit' ? { parentId: parent.id } : {}) });
      const became = audience === 'private' ? 'named' : audience;
      const edit = await linkTo(`page/${page.id}`, 'edit');
      expect((await held(page.id)).audience).toBe(became);
      expect((await held(page.id)).audienceEdit ?? []).toEqual([]);
      const { link, token } = await linkTo(`page/${page.id}`, 'comment');
      let row = await held(page.id);
      expect([row.audience, row.audienceComment, row.updatedBy]).toEqual([became, [link.id], OWNER]);
      expect((await ok('GET', `pages/${page.id}`, { link: token })).title).toBe(audience);
      const revoke = `page/${page.id}/links/${link.id}/revoke`;
      const first = await ok('POST', revoke, owner);
      expect(await ok('POST', revoke, owner)).toEqual(first);
      row = await held(page.id);
      expect([row.audience, row.audienceComment ?? []]).toEqual([became, []]);
      expect(await said('GET', `pages/${page.id}`, { link: token })).toBe('403 link_ended');
      await ok('POST', `page/${page.id}/links/${edit.link.id}/revoke`, owner);
    }
    // A private page closes its links until its audience changes again.
    const page = await newPage('Closed again');
    const { token } = await linkTo(`page/${page.id}`, 'read');
    await ok('PATCH', `pages/${page.id}`, owner, { audience: 'private' });
    expect(await said('GET', `pages/${page.id}`, { link: token })).toBe('404 not_found');
  });

  test('a refused list write leaves no link', async () => {
    const page = await newPage('Refused');
    const fails = orm.as({ subject: OWNER, kind: 'user', permissions: [] });
    const before = await inOne(() => orm.asSystem().shareLink.findMany({}, { limit: 1000 }).then((found: any) => found.rows.length));
    // A list that is full refuses the update the link's create makes first.
    const { invitationOperation, shareLinkOperation } = await import('@superschematic/http-runtime');
    const operation = { type: 'Page', key: 'id', levels: ['read'], operation: 'create' as const };
    const guarded = new Proxy(fails, {
      get: (target, member) =>
        member === Symbol.for('superschematic.orm.called')
          ? () => ({ withBehaviorCaller: () => ({ transaction: (fn: any) => orm.as({ subject: OWNER, kind: 'user', permissions: [] }).transaction(async (tx: any) => { tx.page.updateOne = async () => { throw Object.assign(new Error('vetoed'), { name: 'VersionConflictError' }); }; return fn(tx); }) }) })
          : Reflect.get(target, member),
    });
    const ctx = { principal: { subject: OWNER, kind: 'user', permissions: [] } } as any;
    for (const level of ['read', 'edit']) {
      await expect(inOne(() => shareLinkOperation(guarded, { ...operation, levels: ['read', 'edit'] }, ctx, { path: { id: page.id }, input: { level } }))).rejects.toThrow('vetoed');
    }
    await expect(inOne(() => invitationOperation(guarded, { ...operation, operation: 'invite' }, ctx, { path: { id: page.id }, input: { level: 'read', email: 'vetoed@example.test' } }))).rejects.toThrow('vetoed');
    expect(await inOne(() => orm.asSystem().shareLink.findMany({}, { limit: 1000 }).then((found: any) => found.rows.length))).toBe(before);
    expect(await inOne(() => orm.asSystem().invitation.findOne({ email: { eq: 'vetoed@example.test' } }))).toBe(null);
    expect((await held(page.id)).audience).toBe('private');
  });

  test('a link of the level edit adds whoever accepts it, once, and a revoke leaves them', async () => {
    const page = await newPage('Accepted');
    const note = await ok('POST', 'notes', owner, { title: 'A note', audience: 'named' });
    const { link, token } = await linkTo(`page/${page.id}`, 'edit');
    const accept = (who: Asks, body: unknown = { token }) => call('POST', 'page/links/accept', who, body);
    expect((await accept({})).status).toBe(401);
    expect((await accept({ link: (await linkTo(`page/${page.id}`, 'read')).token })).status).toBe(401);
    for (const wrong of [`link_${'B'.repeat(43)}`, 'nonsense', (await linkTo(`note/${note.id}`, 'edit')).token]) {
      expect(await accept({ as: STRANGER }, { token: wrong })).toMatchObject({ status: 403, code: 'link_ended' });
    }
    // Only a person accepts one, whatever its level, and nobody else learns whether a token opens anything.
    const reading = (await linkTo(`page/${page.id}`, 'read')).token;
    const untouched = await held(page.id);
    for (const kind of ['agent', 'party', 'extension']) {
      for (const given of [token, reading, 'nonsense']) {
        expect(await accept({ as: `${kind}=${STRANGER}` }, { token: given })).toMatchObject({ status: 403, code: 'forbidden' });
      }
    }
    expect(await held(page.id)).toEqual(untouched);
    for (const who of [STRANGER, `guest=${GUEST}`]) {
      const answer = await accept({ as: who });
      expect(answer.data).toEqual({ targetType: 'Page', targetId: page.id, level: 'edit' });
      const { _version: version } = await held(page.id);
      expect((await accept({ as: who })).status).toBe(200);
      expect((await held(page.id))._version).toBe(version);
      await ok('PATCH', `pages/${page.id}`, { as: who }, { title: `By ${who}` });
    }
    const row = await held(page.id);
    expect([row.audience, row.audienceEdit]).toEqual(['named', [STRANGER, GUEST]]);
    // Their own share right is not part of it.
    expect(await said('GET', `page/${page.id}/links`, { as: STRANGER })).toBe('403 forbidden');
    await ok('POST', `page/${page.id}/links/${link.id}/revoke`, owner);
    expect(await accept({ as: READER })).toMatchObject({ status: 403, code: 'link_ended' });
    expect((await ok('GET', `pages/${page.id}`, { as: STRANGER })).id).toBe(page.id);
    // One of another level answers and changes nothing.
    const read = await linkTo(`page/${page.id}`, 'read');
    expect((await accept({ as: COMMENTER }, { token: read.token })).data.level).toBe('read');
    expect(await said('GET', `pages/${page.id}`, { as: COMMENTER })).toBe('404 not_found');
  });

  test('access says the last level each caller holds, and whether it may share the row', async () => {
    const page = await newPage('Access', { audience: 'named', audienceNamed: [READER, GUEST], audienceComment: [COMMENTER], audienceEdit: [EDITOR] });
    const path = `page/${page.id}/access`;
    const read = await linkTo(`page/${page.id}`, 'read');
    const comment = await linkTo(`page/${page.id}`, 'comment');
    const named = await linkTo(`page/${page.id}`, 'comment');
    // Whatever its lists say, a link alone writes no row.
    await inOne(() => orm.asSystem().page.updateOne(page.id, { audienceEdit: { add: [named.link.id] } }));
    const answers = async (what: string, who: Asks, want: string, at = path): Promise<void> => {
      const { status, code, data } = await call('GET', at, who);
      const got = status === 200 ? `${data.level}${data.shares ? ' and shares' : ''}` : `${status} ${code}`;
      expect(`${what}: ${got}`).toBe(`${what}: ${want}`);
    };
    await answers('nobody', {}, '401 unauthorized');
    await answers('a stranger', { as: `${STRANGER}:pages.share` }, '404 not_found');
    await answers('a stranger with a link', { as: STRANGER, link: comment.token }, 'comment');
    await answers('a link alone', { link: read.token }, 'read');
    await answers('a link alone that comments', { link: comment.token }, 'comment');
    await answers('a link alone a list names an editor', { link: named.token }, 'comment');
    await answers('a reader with the permission', { as: `${READER}:pages.share` }, 'read');
    await answers('a guest', { as: `guest=${GUEST}` }, 'read');
    await answers('a commenter', { as: COMMENTER }, 'comment');
    await answers('an editor', { as: EDITOR }, 'edit');
    await answers('an editor with the permission', { as: `${EDITOR}:pages.share` }, 'edit and shares');
    await answers('the owner', owner, 'edit and shares');
    // A page under another gives what its parent does, and what its own list adds.
    const under = await newPage('Access under', { audience: 'inherit', parentId: page.id, audienceEdit: [COMMENTER] });
    await answers('a reader of the parent', { as: READER }, 'read', `page/${under.id}/access`);
    await answers('an editor by the list', { as: COMMENTER }, 'edit', `page/${under.id}/access`);
    await answers('the owner of both', owner, 'edit and shares', `page/${under.id}/access`);
    // A table whose levels are fewer.
    const note = await ok('POST', 'notes', owner, { title: 'Access', audience: 'everyone' });
    await answers('a member', { as: STRANGER }, 'read', `note/${note.id}/access`);
    await answers('its owner', owner, 'edit and shares', `note/${note.id}/access`);
    await answers('a page as a note', owner, '404 not_found', `note/${page.id}/access`);
    await ok('DELETE', `pages/${under.id}`, owner);
    await answers('a deleted page', owner, '404 not_found', `page/${under.id}/access`);
  });

  test('opened says which row a link opens and how far, the same to everyone who sends it', async () => {
    const page = await newPage('Opened');
    const path = 'page/links/opened';
    const read = await linkTo(`page/${page.id}`, 'read');
    const comment = await linkTo(`page/${page.id}`, 'comment');
    const edit = await linkTo(`page/${page.id}`, 'edit');
    expect(await said('GET', path, {})).toBe('401 unauthorized');
    expect(await said('GET', path, { as: STRANGER })).toBe('404 not_found');
    const before = await held(page.id);
    for (const who of [{}, owner, { as: STRANGER }, { as: `guest=${GUEST}` }] as Asks[]) {
      for (const { link, token } of [read, comment]) {
        expect(await ok('GET', path, { ...who, link: token })).toEqual({ targetType: 'Page', targetId: page.id, level: link.level });
      }
      if (who.as) expect(await ok('GET', path, { ...who, link: edit.token })).toEqual({ targetType: 'Page', targetId: page.id, level: 'edit' });
    }
    expect(await said('GET', path, { link: edit.token })).toBe('401 sign_in_required');
    // It accepts nothing.
    expect(await held(page.id)).toEqual(before);
    const ended = async (what: string, ...links: { token: string }[]): Promise<void> => {
      for (const { token } of links) {
        for (const who of [{ as: STRANGER }, owner]) expect(`${what}: ${await said('GET', path, { ...who, link: token })}`).toBe(`${what}: 403 link_ended`);
      }
    };
    expect(await said('GET', 'note/links/opened', { link: read.token })).toBe('403 link_ended');
    expect(await said('GET', 'note/links/opened', { as: STRANGER, link: edit.token })).toBe('403 link_ended');
    await ended('unknown', { token: `link_${'C'.repeat(43)}` });
    // A link the page names no more opens it no more.
    await inOne(() => orm.asSystem().page.updateOne(page.id, { audienceNamed: { remove: [read.link.id] } }));
    await ended('named no more', read);
    expect((await ok('GET', path, { link: comment.token })).level).toBe('comment');
    await ok('PATCH', `pages/${page.id}`, owner, { audience: 'private' });
    await ended('of a private page', comment, edit);
    expect(await said('GET', path, { link: comment.token })).toBe('403 link_ended');
    await ok('PATCH', `pages/${page.id}`, owner, { audience: 'named' });
    expect((await ok('GET', path, { as: STRANGER, link: edit.token })).level).toBe('edit');
    await ok('POST', `page/${page.id}/links/${comment.link.id}/revoke`, owner);
    await ended('revoked', comment);
    await ok('DELETE', `pages/${page.id}`, owner);
    await ended('of a deleted page', edit);
  });

  test('a filter through the parent finds the pages at the top of what a caller reads', async () => {
    const mark = `top${Date.now()}`;
    const hidden = await newPage(`${mark} hidden`);
    const under = await newPage(`${mark} under`, { parentId: hidden.id, audience: 'named', audienceNamed: [READER, GUEST] });
    const below = await newPage(`${mark} below`, { parentId: under.id, audience: 'inherit' });
    const open = await newPage(`${mark} open`, { audience: 'public' });
    const leaf = await newPage(`${mark} leaf`, { parentId: open.id, audience: 'inherit' });
    const pages: Record<string, any> = { hidden, under, below, open, leaf };
    const { token } = await linkTo(`page/${under.id}`, 'read');
    const found = async (who: Asks, filter: string): Promise<string[]> => {
      const { items } = await ok('GET', `pages?limit=100&${filter}`, who);
      return Object.keys(pages).filter(name => items.some((row: any) => row.id === pages[name].id));
    };
    const top = 'filter[within][isNull]=true';
    for (const [what, who, want] of [
      ['the owner', owner, ['hidden', 'open']],
      ['a member it names', { as: READER }, ['under', 'open']],
      ['a guest it names', { as: `guest=${GUEST}` }, ['under', 'open']],
      ['a link alone', { link: token }, ['under', 'open']],
      ['a stranger', { as: STRANGER }, ['open']],
    ] as [string, Asks, string[]][]) {
      expect({ what, top: await found(who, top) }).toEqual({ what, top: want });
      const rest = (await found(who, '')).filter(name => !want.includes(name));
      expect({ what, rest: await found(who, 'filter[within][isNull]=false') }).toEqual({ what, rest });
    }
    // Under a page the caller does not read there is nothing to find, and the pages there keep its id.
    expect(await found({ as: READER }, `filter[within]=${hidden.id}`)).toEqual([]);
    expect(await found(owner, `filter[within]=${hidden.id}`)).toEqual(['under']);
    expect(await found({ as: READER }, `filter[within]=${under.id}`)).toEqual(['below']);
    expect((await ok('GET', `pages/${under.id}`, { as: READER })).parentId).toBe(hidden.id);
    expect(await found({ as: READER }, 'filter[parentId][isNull]=true')).toEqual(['open']);
    // A page whose parent alone is in the trash is under none.
    await sql(`UPDATE page SET deleted_at = '2026-01-01T00:00:00.000000Z' WHERE title = '${open.title}'`);
    expect(await found({ as: READER }, top)).toEqual(['under', 'leaf']);
  });

  test('a private page is closed: nothing from before opens it, and sharing it again lets nobody back in', async () => {
    // How the owner shares it again: with a link of each level, or by inviting.
    for (const how of ['read', 'comment', 'edit', 'invite']) {
      const page = await newPage(`Closed ${how}`, { audience: 'named', audienceNamed: [READER], audienceComment: [COMMENTER], audienceEdit: [EDITOR] });
      const path = `page/${page.id}`;
      const before = await linkTo(path, 'edit');
      const reading = await linkTo(path, 'read');
      for (const email of ['before@example.test', 'later@example.test']) await ok('POST', `${path}/invitations`, owner, { email, level: 'edit' });
      const accept = (as: string, token: string) => said('POST', 'page/links/accept', { as }, { token });
      const reads = (who: Asks) => said('GET', `pages/${page.id}`, who);
      const old = { READER, COMMENTER, EDITOR };
      for (const as of Object.values(old)) expect(await reads({ as })).toBe('200');
      const { _version: opened } = await held(page.id);
      await ok('PATCH', `pages/${page.id}`, owner, { audience: 'private' });
      const closed = await held(page.id);
      for (const as of [STRANGER, READER, `guest=${GUEST}`]) {
        expect(await accept(as, before.token)).toBe('403 link_ended');
        expect(await accept(as, reading.token)).toBe('403 link_ended');
      }
      // The owner needs no link of their own, and accepting one opens nothing.
      for (const { token } of [before, reading]) expect(await accept(OWNER, token)).toBe('200');
      expect(await held(page.id)).toEqual(closed);
      for (const as of [STRANGER, ...Object.values(old)]) expect(await reads({ as })).toBe('404 not_found');
      expect(await reads({ link: reading.token })).toBe('404 not_found');

      const made = how === 'invite' ? undefined : await linkTo(path, how);
      if (how === 'invite') await ok('POST', `${path}/invitations`, owner, { email: 'later@example.test', level: 'edit' });
      const row = await held(page.id);
      const lists = { read: row.audienceNamed, comment: row.audienceComment, edit: row.audienceEdit };
      expect([row.audience, row.updatedBy, lists]).toEqual(['named', OWNER, { read: [], comment: [], edit: [], ...(made && how !== 'edit' ? { [how]: [made.link.id] } : {}) }]);
      // One update of the row. SQLite's trigger counts one twice when it changes who reads the row.
      expect(row._version - closed._version).toBeGreaterThanOrEqual(1);
      expect(row._version - closed._version).toBeLessThanOrEqual(closed._version - opened);
      if (made && how !== 'edit') expect(await reads({ link: made.token })).toBe('200');
      for (const as of [STRANGER, ...Object.values(old)]) expect(await reads({ as })).toBe('404 not_found');
      // What was given before is revoked: the page opened again to one person opens to nobody else.
      expect(await reads({ link: reading.token })).toBe('403 link_ended');
      for (const { token } of [before, reading]) {
        for (const as of [STRANGER, OWNER]) expect(await accept(as, token)).toBe('403 link_ended');
      }
      expect(await held(page.id)).toEqual(row);
      const live = (rows: any[]) => rows.filter(each => !each.revokedAt);
      expect(live(await ok('GET', `${path}/links`, owner)).map(each => each.id)).toEqual(made ? [made.link.id] : []);
      const invitations = await ok('GET', `${path}/invitations`, owner);
      expect(invitations.map((each: any) => each.email).sort()).toEqual(['before@example.test', 'later@example.test']);
      expect(live(invitations).map(each => each.email)).toEqual(how === 'invite' ? ['later@example.test'] : []);
      // Sharing it once more, now that it is open, revokes nothing.
      const more = await linkTo(path, 'comment');
      await ok('POST', `${path}/invitations`, owner, { email: 'more@example.test', level: 'read' });
      expect(live(await ok('GET', `${path}/links`, owner))).toHaveLength(made ? 2 : 1);
      expect(live(await ok('GET', `${path}/invitations`, owner))).toHaveLength(how === 'invite' ? 2 : 1);
      expect(await reads({ link: more.token })).toBe('200');
    }
    // The owner says who reads it by an update of their own, which revokes nothing.
    const updated = await newPage('Opened by its owner', { audience: 'private' });
    const kept = await linkTo(`page/${updated.id}`, 'edit');
    await ok('PATCH', `pages/${updated.id}`, owner, { audience: 'private' });
    await ok('PATCH', `pages/${updated.id}`, owner, { audience: 'named' });
    expect(await said('POST', 'page/links/accept', { as: STRANGER }, { token: kept.token })).toBe('200');
    // A link revoked on a private page leaves its list, and the page private.
    const page = await newPage('Revoked while private', { audience: 'named', audienceNamed: [READER] });
    const { link } = await linkTo(`page/${page.id}`, 'read');
    await ok('PATCH', `pages/${page.id}`, owner, { audience: 'private' });
    await ok('POST', `page/${page.id}/links/${link.id}/revoke`, owner);
    const row = await held(page.id);
    expect([row.audience, row.audienceNamed]).toEqual(['private', [READER]]);
  });

  // SQLite has one writer at a time.
  if (dialect === 'postgres') {
    test('every operation that writes holds the page before a link or an invitation of it', async () => {
      const page = await newPage('Locked by its operations', { audience: 'named' });
      const path = `page/${page.id}`;
      const [link, invitation] = [await linkTo(path, 'edit'), await ok('POST', `${path}/invitations`, owner, { email: 'held@example.test', level: 'read' })];
      const key = await keyOf(page);
      const operations: Record<string, () => Promise<string>> = {
        accept: () => said('POST', 'page/links/accept', { as: STRANGER }, { token: link.token }),
        create: () => said('POST', `${path}/links`, owner, { level: 'edit' }),
        invite: () => said('POST', `${path}/invitations`, owner, { email: 'held@example.test', level: 'edit' }),
        'revoke an invitation': () => said('POST', `${path}/invitations/${invitation.id}/revoke`, owner),
        'revoke a link': () => said('POST', `${path}/links/${link.link.id}/revoke`, owner),
      };
      const holder = new pg.Client({ connectionString: dsn });
      await holder.connect();
      try {
        await holder.query(`SET search_path = ${schema}, public`);
        const { pid } = (await holder.query('SELECT pg_backend_pid() AS pid')).rows[0];
        for (const [name, run] of Object.entries(operations)) {
          await holder.query('BEGIN');
          await holder.query(`SELECT 1 FROM page WHERE id = '${key}' FOR UPDATE`);
          const answer = run();
          for (const end = Date.now() + 20_000; (await admin.query('SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))', [pid])).rows.length === 0; await Bun.sleep(10)) {
            if (Date.now() > end) throw new Error(`${name} waits for nobody`);
          }
          // It holds none of them while it waits, or this would be refused.
          for (const table of ['share_link', 'invitation']) await holder.query(`SELECT 1 FROM ${table} WHERE target_id = '${key}' FOR UPDATE NOWAIT`);
          await holder.query('COMMIT');
          expect([name, await answer]).toEqual([name, '200']);
        }
      } finally {
        await holder.end();
      }
    });
  }

  test('an invitation answers alike whoever has the address, updates the open one, and is revoked', async () => {
    const page = await newPage('Invited');
    const path = `page/${page.id}/invitations`;
    const shape = (row: any) => Object.keys(row).sort();
    const known = await ok('POST', path, owner, { email: ' Reader@Example.test ', level: 'read' });
    const unknown = await ok('POST', path, owner, { email: 'nobody@example.test', level: 'read' });
    expect(known.email).toBe('reader@example.test');
    expect(shape(known)).toEqual(shape(unknown));
    const again = await ok('POST', path, owner, { email: 'reader@example.test', level: 'edit', endsAt: '2099-01-01T00:00:00Z' });
    expect([again.id, again.level]).toEqual([known.id, 'edit']);
    expect((await ok('GET', path, owner)).map((row: any) => row.id).sort()).toEqual([known.id, unknown.id].sort());
    // It names nobody, and opens nothing until it is claimed.
    const row = await held(page.id);
    expect([row.audience, row.audienceNamed, row.audienceComment, row.audienceEdit]).toEqual(['named', [], [], []]);
    expect(await said('GET', `pages/${page.id}`, { as: READER })).toBe('404 not_found');
    const revoked = await ok('POST', `${path}/${known.id}/revoke`, owner);
    expect(revoked.revokedAt).toBeDefined();
    expect(await ok('POST', `${path}/${known.id}/revoke`, owner)).toEqual(revoked);
    expect((await ok('POST', path, owner, { email: 'reader@example.test', level: 'read' })).id).not.toBe(known.id);
    await inOne(() => orm.asSystem().invitation.updateOne(unknown.id, { acceptedAt: new Date(), acceptedBy: STRANGER }));
    expect(await said('POST', `${path}/${unknown.id}/revoke`, owner)).toBe('409 conflict');
    expect(await said('POST', path, owner, { email: '', level: 'read' })).toMatch(/^400/u);
    expect(await said('POST', path, owner, { email: 'no address', level: 'read' })).toMatch(/^400/u);
  });

  test('mentions lists whom the documents mention for an editor, and says who reads the page', async () => {
    const page = await newPage('Mentions', { audience: 'named', audienceNamed: [READER, GUEST, GONE, DISABLED, ELSEWHERE], audienceEdit: [EDITOR], body: mentioning(READER, GUEST, STRANGER, GONE, DISABLED, ELSEWHERE, OWNER) });
    const rows = await ok('GET', `page/${page.id}/mentions`, { as: EDITOR });
    const reads = Object.fromEntries(rows.map((row: any) => [Object.keys(people).find(name => people[name] === row.id), row.reads]));
    expect(reads).toEqual({ READER: true, GUEST: true, STRANGER: false, GONE: false, DISABLED: false, ELSEWHERE: false, OWNER: true });
    expect(await said('GET', `page/${page.id}/mentions`, { as: READER })).toBe('403 forbidden');
    expect(await said('GET', `page/${page.id}/mentions`, { as: STRANGER })).toBe('404 not_found');
    // Everyone is the members, whom a guest is not one of.
    const everyone = await newPage('For the members', { audience: 'everyone', body: mentioning(STRANGER, GUEST) });
    const says = (id: string) => ok('GET', `page/${id}/mentions`, owner).then((all: any[]) => Object.fromEntries(all.map(row => [row.id, row.reads])));
    expect(await says(everyone.id)).toEqual({ [STRANGER]: true, [GUEST]: false });
    await ok('PATCH', `pages/${everyone.id}`, owner, { body: mentioning(GUEST) });
    expect(await says(everyone.id)).toEqual({ [GUEST]: false });
  });

  test('the mentions worker tells those who may read the page, once', async () => {
    const page = await newPage('Told', { audience: 'named', audienceNamed: [READER, GUEST, GONE, DISABLED, OWNER], body: mentioning(READER, GUEST, STRANGER, GONE, DISABLED, OWNER) });
    await inOne(async () => {
      const sys = orm.asSystem();
      await sys.noticeRoute.createOne({ name: 'Mentions', eventKind: 'page.mentioned', recipients: [{ payload: 'subjects' }] });
      const notifier = createNotifier({ orm, dispatch: noticeWorkQueue });
      const drain = async () => {
        const queue = notifier.workerQueue((pool ?? sqlite) as any);
        for (;;) {
          const claimed = await queue.claim(10, 30);
          if (claimed.length === 0) return;
          for (const message of claimed) {
            await message.handle(new AbortController().signal);
            await queue.complete(message.id, message.token);
          }
        }
      };
      const rows = await sql(`SELECT id, row_key, people, writer FROM page_mentions_queue WHERE row_key = '${await keyOf(page)}'`);
      expect(rows).toHaveLength(1);
      const message = { rowTable: 'Page', rowKey: rows[0].row_key, people: typeof rows[0].people === 'string' ? JSON.parse(rows[0].people) : rows[0].people, writer: rows[0].writer };
      // Its writer is never among those it names.
      expect(message.people).toHaveLength(5);
      const notices = async () => (await sys.notice.findMany({ eventKind: { eq: 'page.mentioned' } }, { limit: 100 })).rows;
      for (let i = 0; i < 2; i++) {
        await notifier.mentioned(message, String(rows[0].id));
        await drain();
        const told = await notices();
        expect(told.map((row: any) => row.recipient).sort()).toEqual([READER, GUEST].sort());
        expect(told.every((row: any) => row.subjectTable === 'Page' && row.payload.subjects.length === 1)).toBe(true);
      }
      // One the page no longer mentions is told nothing, nor is anybody of a page in the trash.
      await sys.page.updateOne(page.id, { body: mentioning(COMMENTER), audienceNamed: { add: [COMMENTER] } });
      await notifier.mentioned({ ...message, people: [READER] }, uuid(0x301));
      await sys.page.deleteOne(page.id);
      await notifier.mentioned({ ...message, people: [COMMENTER] }, uuid(0x302));
      await drain();
      expect(await notices()).toHaveLength(2);
    });
  });

  test('search, references and the tree keep to what each caller reads', async () => {
    const word = `zebra${Date.now()}`;
    const made: Record<string, any> = {};
    for (const audience of ['public', 'everyone', 'named', 'private']) made[audience] = await newPage(`${word} ${audience}`, { audience, audienceNamed: audience === 'named' ? [READER, GUEST] : null });
    const top = await newPage(`${word} top`, { audience: 'public' });
    made.top = top;
    for (const audience of ['public', 'everyone', 'named', 'private']) {
      await ok('POST', `page/${top.id}/references`, owner, { to: { table: 'Page', key: made[audience].id } });
      await ok('POST', `page/${made[audience].id}/references`, owner, { to: { table: 'Page', key: top.id } });
    }
    const { link } = await linkTo(`page/${made.named.id}`, 'read');
    made.child = await newPage(`${word} child`, { parentId: top.id, audience: 'everyone' });
    made.open = await newPage(`${word} open`, { parentId: top.id, audience: 'inherit' });
    await inOne(async () => {
      for (const page of Object.values(made)) await indexSearch(orm, { sourceTable: 'Page', sourceKey: await keyOf(page) } as any);
    });
    const user = (subject: string, more: object = {}): Principal => ({ subject, kind: 'user', permissions: [], ...more });
    const byName: [string, Principal | null, string[]][] = [
      ['nobody', null, ['public']],
      ['a member', user(STRANGER), ['public', 'everyone']],
      ['a member it names', user(READER), ['public', 'everyone', 'named']],
      ['a guest', user(NOWHERE, { guest: true }), ['public']],
      ['a guest it names', user(GUEST, { guest: true }), ['public', 'named']],
      ['a link alone', { subject: link.id, kind: 'link', links: [link.id], permissions: [] }, ['public', 'named']],
      ['a guest with a link', user(NOWHERE, { guest: true, links: [link.id] }), ['public', 'named']],
      ['its owner', user(OWNER), ['public', 'everyone', 'named', 'private']],
    ];
    for (const [what, principal, want] of byName) {
      const member = want.includes('everyone');
      await inOne(async () => {
        const found = (await searchTables(orm, principal, { q: word, limit: 100 })).items.map((hit: any) => hit.title.slice(word.length + 1)).sort();
        expect(`${what} finds ${found}`).toBe(`${what} finds ${[...want, 'top', 'open', ...(member ? ['child'] : [])].sort()}`);
        const as = orm.as(principal);
        const names = (rows: any[]) => rows.map(row => Object.keys(made).find(name => made[name].id === row)).sort();
        const to = names((await as.references.of({ table: 'Page', key: top.id })).map((row: any) => row.to.key));
        expect(`${what} points at ${to}`).toBe(`${what} points at ${[...want].sort()}`);
        const back = await as.references.referencedBy({ table: 'Page', key: top.id });
        expect(`${what} is pointed at by ${names(back.items.map((row: any) => row.from?.key ?? row.key))}`).toBe(`${what} is pointed at by ${[...want].sort()}`);
        if (principal !== null) {
          const below = JSON.stringify(await as.page.tree.subtree(top.id, {}));
          expect(`${what}: ${below.includes(made.child.id)} ${below.includes(made.open.id)}`).toBe(`${what}: ${member} true`);
        }
      });
    }
  });

  test('over MCP a link alone calls the tools of the operations open to it, and no other', async () => {
    const page = await newPage('Tool');
    const { token } = await linkTo(`page/${page.id}`, 'read');
    const ask = async (who: Asks, method: string, params: object): Promise<any> => {
      const response = await app.request('http://one.test/api/mcp', {
        method: 'POST',
        headers: { ...headersOf(who), 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
        body: JSON.stringify({ jsonrpc: '2.0', id: 1, method, params }),
      });
      const text = await response.text();
      return JSON.parse(text.slice(text.indexOf('{')));
    };
    const mcp = (who: Asks, name: string, args: object) => ask(who, 'tools/call', { name, arguments: args });
    const listed = (await ask({ link: token }, 'tools/list', {})).result.tools.map((tool: any) => tool.name).sort();
    expect(listed).toEqual([
      'get_note', 'get_page', 'list_notes', 'list_pages', 'note_access', 'page_access',
      'page_backlinks', 'page_comments_get_message', 'page_comments_list_edits', 'page_comments_list_messages', 'page_comments_list_pinned', 'page_comments_list_reactions',
      'page_comments_post', 'page_comments_react', 'page_comments_view', 'page_references', 'page_tree_ancestors', 'page_tree_subtree', 'site_page',
    ]);
    expect((await mcp({ link: token }, 'get_page', { id: page.id })).result.structuredContent.title).toBe('Tool');
    for (const [name, args] of [
      ['update_page', { id: page.id, input: { title: 'x' } }],
      ['page_list_links', { id: page.id }],
      ['page_mentions', { id: page.id }],
      ['list_boards', {}],
    ] as const) {
      const answer = await mcp({ link: token }, name, args);
      expect(answer.error?.message).toBe(`fixture-share-api has no tool "${name}"`);
    }
    expect((await mcp(owner, 'page_mentions', { id: page.id })).result.isError).toBeFalsy();
  });

  test('no token is in a log, a table or an answer but the one that made it', async () => {
    expect(tokens.length).toBeGreaterThan(10);
    const page = await newPage('Fails');
    const { token } = await linkTo(`page/${page.id}`, 'read');
    await call('GET', `pages/${page.id}`, { link: token });
    failing = true;
    expect((await call('GET', 'pages/count', { link: token })).status).toBe(500);
    failing = false;
    const log = lines.join('\n');
    expect(log).toContain('countPages');
    const rows = JSON.stringify((await inOne(() => orm.asSystem().shareLink.findMany({}, { limit: 1000 }))).rows);
    for (const each of tokens) {
      expect(log.includes(each)).toBe(false);
      expect(rows.includes(each)).toBe(false);
    }
  });
});
