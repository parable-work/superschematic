/*
fixture-tracker-api served for two schemas of one database (#1094, #1097),
run by TestGeneratedRequestRouterServesTwoSchemasOnPostgres with API_DIR
set to the materialized package, CREATE_SQL to fixture-tracker-db's
Postgres create.sql and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the
database.

One process serves both schemas over one pg Pool of two connections, whose
search_path names neither schema, through the generated
buildRequestRouter. Its binder stands for a host behind a gateway: the
request's x-tenant names its schema, and x-user and x-permissions the
caller the gateway resolved and the permissions it holds. For each request
the binder resolves the repositories opened for the schema
(createOrm(pool, { schema, requireSchema: true })), the implementations
over them, and the caller with that permission set. Nothing here sets a
session's search_path, and the pool's connections are shared by both
schemas.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono, type Context } from 'hono';
import { HttpProblem, SchemaBindingError, type Principal, type RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler, type RequestBinding } from '@superschematic/http-runtime/hono';
import { createOrm } from '@schemas/fixture-tracker-db-types/orm';
import { parseIdentityUUID } from 'superscalar/scalars';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
if (!apiDir || !createSQL || !dsn) throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL are required');
const { buildRequestRouter, buildRouter } = await import(`${apiDir}/router.ts`);

type Orm = ReturnType<typeof createOrm>;

/** A UUID's wire form, which a row and a view hold. */
const uuid = (n: number) => parseIdentityUUID(`00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`)!;

const SAM = uuid(0xa1);
const KIM = uuid(0xa2);
const LEE = uuid(0xa3);
const ALL = 'teams.write,members.write,labels.write,issues.read,issues.write';

const suffix = `${process.pid}_${Date.now().toString(36)}`;

/** One schema of the database, and what a request of it runs with. */
interface Tenant {
  readonly name: string;
  readonly schema: string;
  readonly orm: Orm;
  readonly implementations: unknown;
  /** What the hand-written operation was called with. */
  readonly summarized: string[];
  team: string;
}

const tenants: Record<string, Tenant> = {};
let admin: pg.Client;
/** The one pool both schemas are served over. */
let pool: pg.Pool;
/** The search_path of a connection of the pool before anything ran on it. */
let searchPath: string;
let app: Hono;
/** The same API over schema a alone, its caller an authenticator's. */
let builtIn: Hono;

/** The caller the gateway resolved: who, and the permission set it holds, absent when the gateway sent none. */
function callerOf(c: Context): RequestBinding['caller'] {
  const subject = c.req.header('x-user');
  if (!subject) return null;
  const permissions = c.req.header('x-permissions');
  return { principal: { subject }, ...(permissions === undefined ? {} : { permissions: permissions.split(',').filter(p => p !== '') }) };
}

/** What a request runs with: its tenant's repositories and implementations, and its caller. */
function bind(c: Context): RequestBinding {
  const name = c.req.header('x-tenant') ?? '';
  // Tenants the host resolved badly, each missing one thing.
  if (name === 'no-orm') return { implementations: tenants.a!.implementations, caller: callerOf(c) };
  if (name === 'no-implementations') return { orm: tenants.a!.orm, caller: callerOf(c) };
  if (name === 'nothing') return undefined as never;
  const tenant = tenants[name];
  if (!tenant) throw new HttpProblem(404, 'No such tenant', { code: 'tenant_not_found' });
  return { implementations: tenant.implementations, orm: tenant.orm, caller: callerOf(c) };
}

/** The authenticator of the router that binds nothing: the same headers, as a principal. */
const authenticate = Object.assign(
  async (ctx: RequestContext): Promise<Principal | null> => {
    const subject = ctx.headers.get('x-user');
    if (!subject) return null;
    return { subject, permissions: (ctx.headers.get('x-permissions') ?? '').split(',').filter(p => p !== '') };
  },
  { readsAuthorization: true }
);

interface Caller {
  readonly tenant?: string;
  readonly user?: string;
  /** The permission set; undefined sends none. */
  readonly permissions?: string;
}

interface Answer {
  readonly status: number;
  readonly body: any;
}

async function call(to: Hono, method: string, path: string, as: Caller, body?: unknown, headers: Record<string, string> = {}): Promise<Answer> {
  const response = await to.request(path, {
    method,
    headers: {
      ...(as.tenant !== undefined ? { 'x-tenant': as.tenant } : {}),
      ...(as.user !== undefined ? { 'x-user': as.user } : {}),
      ...(as.permissions !== undefined ? { 'x-permissions': as.permissions } : {}),
      ...(body !== undefined ? { 'content-type': 'application/json' } : {}),
      ...headers,
    },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
  });
  return { status: response.status, body: await response.json() };
}

/** The data of a call that succeeds. */
async function ok(method: string, path: string, as: Caller, body?: unknown): Promise<any> {
  const answer = await call(app, method, path, as, body);
  if (answer.status !== 200) throw new Error(`${method} ${path} answered ${answer.status}: ${JSON.stringify(answer.body)}`);
  return answer.body.data;
}

/** An answer less what differs between two requests: its request id. */
function comparable(answer: Answer): unknown {
  const { requestId: _id, meta: _meta, ...rest } = answer.body ?? {};
  return { status: answer.status, ...rest };
}

/** Every item of a list, following each next from path. */
async function walk(path: string, as: Caller): Promise<any[]> {
  const items: any[] = [];
  let next: string | null = null;
  let pages = 0;
  do {
    const page: any = await ok('GET', next === null ? path : `${path}${path.includes('?') ? '&' : '?'}cursor=${next}`, as);
    items.push(...page.items);
    next = page.next;
  } while (next !== null && ++pages < 50);
  return items;
}

/** How many issues a schema's table holds, read past the repositories, by its qualified name. */
async function issuesIn(tenant: Tenant, title?: string): Promise<number> {
  const { rows } = await admin.query(`SELECT count(*)::int AS n FROM ${tenant.schema}.issue${title === undefined ? '' : ' WHERE title = $1'}`, title === undefined ? [] : [title]);
  return rows[0].n as number;
}

const sam = (tenant: string): Caller => ({ tenant, user: SAM, permissions: ALL });

beforeAll(async () => {
  admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  const ddl = readFileSync(createSQL, 'utf8');
  for (const name of ['a', 'b']) {
    const schema = `rb_${name}_${suffix}`;
    await admin.query(`CREATE SCHEMA ${schema}`);
    // The DDL names no schema: it is applied with the schema first on the
    // search_path, and public after it for the extensions' types.
    await admin.query(`SET search_path TO ${schema}, public`);
    await admin.query(ddl);
    await admin.query('RESET search_path');
  }
  // No search_path option: a connection's own names neither schema.
  pool = new pg.Pool({ connectionString: dsn, max: 2 });
  searchPath = (await pool.query('SHOW search_path')).rows[0].search_path;
  expect(searchPath).not.toContain('rb_');
  for (const name of ['a', 'b']) {
    const schema = `rb_${name}_${suffix}`;
    const orm = createOrm(pool, { schema, requireSchema: true });
    const summarized: string[] = [];
    // The one operation the implementation writes, over its own schema's repositories.
    const implementations = {
      teams: {
        summarizeTeam: async (args: { id: string }) => {
          summarized.push(args.id);
          const { total } = await orm.issue.findMany({ teamId: { eq: args.id as never }, status: { eq: 'open' as never } }, { limit: 1 });
          return { teamId: args.id, openIssues: total };
        },
      },
    };
    tenants[name] = { name, schema, orm, implementations, summarized, team: '' };
  }
  app = new Hono();
  app.route('/', buildRequestRouter(bind, {}));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
  builtIn = new Hono();
  builtIn.route('/', buildRouter(tenants.a!.implementations, { authenticate, orm: tenants.a!.orm }));
  builtIn.notFound(notFoundHandler());
  builtIn.onError(errorHandler());
  // Each schema has a team of the same key, which is unique in a schema.
  for (const tenant of Object.values(tenants)) {
    tenant.team = (await ok('POST', '/api/teams', sam(tenant.name), { key: 'core', name: `Core of ${tenant.name}` })).id;
  }
});

afterAll(async () => {
  await pool?.end();
  for (const tenant of Object.values(tenants)) await admin?.query(`DROP SCHEMA IF EXISTS ${tenant.schema} CASCADE`);
  await admin?.end();
});

describe('the generated request router', () => {
  test('two schemas of one database are served from one pool, interleaved, and each request reads and writes its own schema\'s rows', async () => {
    const a = tenants.a!;
    const b = tenants.b!;
    expect(a.team).not.toBe(b.team);
    // Sixty creates, a's and b's by turns, all in flight at once over two connections.
    const created = await Promise.all(
      Array.from({ length: 60 }, (_, i) => {
        const tenant = i % 2 === 0 ? a : b;
        return ok('POST', `/api/teams/${tenant.team}/issues`, sam(tenant.name), { title: `${tenant.name}-${i}` }).then(issue => ({ tenant, issue }));
      })
    );
    for (const { tenant, issue } of created) expect(issue.title.startsWith(`${tenant.name}-`)).toBe(true);
    expect(await issuesIn(a)).toBe(30);
    expect(await issuesIn(b)).toBe(30);
    // Each schema's list holds its own rows alone, read while the other is read.
    const [listedA, listedB] = await Promise.all([walk(`/api/teams/${a.team}/issues`, sam('a')), walk(`/api/teams/${b.team}/issues`, sam('b'))]);
    expect(listedA).toHaveLength(30);
    expect(listedB).toHaveLength(30);
    expect(listedA.every(issue => issue.title.startsWith('a-'))).toBe(true);
    expect(listedB.every(issue => issue.title.startsWith('b-'))).toBe(true);
    // A row of one schema is not there for a request of the other: its key, its team, and its public read.
    const ofB = created.find(({ tenant }) => tenant === b)!.issue;
    expect((await call(app, 'GET', `/api/issues/${ofB.id}`, sam('b'))).status).toBe(200);
    expect((await call(app, 'GET', `/api/issues/${ofB.id}`, sam('a'))).status).toBe(404);
    expect((await call(app, 'GET', `/api/public/issues/${ofB.id}`, { tenant: 'a' })).status).toBe(404);
    expect((await call(app, 'GET', `/api/public/issues/${ofB.id}`, { tenant: 'b' })).status).toBe(200);
    expect((await call(app, 'PATCH', `/api/issues/${ofB.id}`, sam('a'), { title: 'taken' })).status).toBe(404);
    expect((await call(app, 'POST', `/api/teams/${b.team}/issues`, sam('a'), { title: 'misplaced' })).status).toBe(404);
    expect(await issuesIn(b, 'taken')).toBe(0);
    expect(await issuesIn(a, 'misplaced')).toBe(0);
    expect(await issuesIn(b, 'misplaced')).toBe(0);
  });

  test('the pooled connections served both schemas, and return with the search_path they had', async () => {
    const a = tenants.a!;
    const b = tenants.b!;
    const seen = await Promise.all(
      Array.from({ length: 40 }, (_, i) => {
        const tenant = i % 2 === 0 ? a : b;
        return tenant.orm.query<{ pid: number; schemas: string[] }>('SELECT pg_backend_pid() AS pid, current_schemas(false)::text[] AS schemas').then(result => ({ tenant, ...result.rows[0]! }));
      })
    );
    // Inside a statement the search_path is its schema alone.
    for (const { tenant, schemas } of seen) expect(schemas).toEqual([tenant.schema]);
    const pidsA = new Set(seen.filter(s => s.tenant === a).map(s => s.pid));
    const pidsB = new Set(seen.filter(s => s.tenant === b).map(s => s.pid));
    const all = new Set([...pidsA, ...pidsB]);
    expect(all.size).toBeLessThanOrEqual(2);
    // A connection serves both schemas. Concurrent statements may each keep
    // to a connection of their own, so this is read one statement at a
    // time, which takes the connection the one before released.
    const servedBy: { tenant: Tenant; pid: number }[] = [];
    for (const tenant of [a, b, a, b]) {
      const { rows } = await tenant.orm.query<{ pid: number }>('SELECT pg_backend_pid() AS pid');
      servedBy.push({ tenant, pid: rows[0]!.pid });
      all.add(rows[0]!.pid);
    }
    const sharedA = new Set(servedBy.filter(s => s.tenant === a).map(s => s.pid));
    expect(servedBy.some(s => s.tenant === b && sharedA.has(s.pid))).toBe(true);
    expect(all.size).toBeLessThanOrEqual(2);
    // Every connection of the pool, held at once: its search_path is what it was.
    expect(pool.totalCount).toBeLessThanOrEqual(2);
    const held = await Promise.all(Array.from({ length: pool.totalCount }, () => pool.connect()));
    try {
      const pids = new Set<number>();
      for (const client of held) {
        expect((await client.query('SHOW search_path')).rows[0].search_path).toBe(searchPath);
        pids.add((await client.query('SELECT pg_backend_pid() AS pid')).rows[0].pid);
      }
      for (const pid of all) expect(pids.has(pid)).toBe(true);
    } finally {
      for (const client of held) client.release();
    }
  });

  test('each request acts as its own caller: interleaved writes are stamped with their own subject, and a row rule keeps each caller to its own rows', async () => {
    const users = [SAM, KIM, LEE];
    const requests = Array.from({ length: 36 }, (_, i) => ({ tenant: tenants[i % 2 === 0 ? 'a' : 'b']!, user: users[i % 3]!, i }));
    const created = await Promise.all(
      requests.map(async ({ tenant, user, i }) => {
        const issue = await ok('POST', `/api/teams/${tenant.team}/issues`, { tenant: tenant.name, user, permissions: 'issues.write' }, { title: `by-${i}` });
        // A note is its caller's alone (its row rule), whatever the caller's permissions.
        const note = await ok('POST', `/api/issues/${issue.id}/notes`, { tenant: tenant.name, user, permissions: '' }, { text: `note-${tenant.name}-${i}` });
        return { tenant, user, i, issue, note };
      })
    );
    for (const { user, issue, note } of created) {
      expect(issue.createdBy).toBe(user);
      expect(note.owner).toBe(user);
      expect(note.createdBy).toBe(user);
    }
    // Each caller lists its own notes of its own schema, read at once.
    const listed = await Promise.all(
      ['a', 'b'].flatMap(tenant => users.map(async user => ({ tenant, user, notes: await walk('/api/notes', { tenant, user, permissions: '' }) })))
    );
    for (const { tenant, user, notes } of listed) {
      const own = created.filter(c => c.tenant.name === tenant && c.user === user).map(c => c.note.text);
      expect(notes.map(note => note.text).sort()).toEqual(own.sort());
      expect(notes).toHaveLength(6);
    }
  });

  test("an externally supplied permission set passes the table operations' gates and row rules as an authenticator's principal does", async () => {
    const a = tenants.a!;
    const issue = await ok('POST', `/api/teams/${a.team}/issues`, sam('a'), { title: 'parity' });
    const note = await ok('POST', `/api/issues/${issue.id}/notes`, { tenant: 'a', user: KIM, permissions: '' }, { text: 'kim only' });
    // Each set a gateway may send, undefined for none at all.
    const sets = [undefined, '', 'issues.read', 'issues', 'issues.write', 'issues.read,issues.write', 'unknown.permission', 'issue', '*', 'notes.admin', 'notes', 'teams.write'];
    const reads: [string, string, unknown?][] = [
      ['GET', `/api/issues/${issue.id}`],
      ['GET', `/api/teams/${a.team}/issues?limit=3`],
      ['PATCH', `/api/issues/${issue.id}`, { body: 'the same' }],
      ['POST', '/api/teams', { key: 'core', name: 'Again' }],
      ['GET', '/api/notes'],
      ['GET', `/api/notes/${note.id}`],
      ['GET', `/api/teams/${a.team}/summary`],
      ['GET', `/api/public/issues/${issue.id}`],
    ];
    let refused = 0;
    let admitted = 0;
    for (const user of [SAM, KIM, undefined]) {
      for (const permissions of sets) {
        for (const [method, path, body] of reads) {
          const through = await call(app, method, path, { tenant: 'a', user, permissions }, body);
          const direct = await call(builtIn, method, path, { user, permissions }, body);
          const [got, want] = [comparable(through), comparable(direct)] as [any, any];
          // A write's answer holds when it ran: its status and its row's members that do not move agree.
          if (method === 'PATCH' && got.status === 200) {
            expect(got.data).toMatchObject({ id: issue.id, title: 'parity', body: 'the same' });
            expect(want.status).toBe(200);
          } else {
            expect({ method, path, user, permissions, ...got }).toEqual({ method, path, user, permissions, ...want });
          }
          if (through.status === 403) refused++;
          if (through.status === 200) admitted++;
        }
      }
    }
    // Both happened, so neither router answers everything alike.
    expect(refused).toBeGreaterThan(20);
    expect(admitted).toBeGreaterThan(20);
    // The row rule's override, by its permission and by one that covers it, and nobody else's note without it.
    expect((await call(app, 'GET', `/api/notes/${note.id}`, { tenant: 'a', user: SAM, permissions: 'notes.admin' })).status).toBe(200);
    expect((await call(app, 'GET', `/api/notes/${note.id}`, { tenant: 'a', user: SAM, permissions: 'notes' })).status).toBe(200);
    expect((await call(app, 'GET', `/api/notes/${note.id}`, { tenant: 'a', user: SAM, permissions: ALL })).status).toBe(404);
    expect((await call(app, 'GET', `/api/notes/${note.id}`, { tenant: 'a', user: KIM })).status).toBe(200);
  });

  test('a missing set, an empty set and an unknown permission are refused where a permission is required, and nothing is written', async () => {
    const a = tenants.a!;
    const before = await issuesIn(a);
    for (const permissions of [undefined, '', 'unknown.permission', 'issue', 'issues.read', '*', 'issues.write.more']) {
      const answer = await call(app, 'POST', `/api/teams/${a.team}/issues`, { tenant: 'a', user: KIM, permissions }, { title: 'refused' });
      expect({ permissions, status: answer.status, code: answer.body.code }).toEqual({ permissions, status: 403, code: 'forbidden' });
    }
    // No caller at all is 401, with whatever set.
    expect((await call(app, 'POST', `/api/teams/${a.team}/issues`, { tenant: 'a', permissions: ALL }, { title: 'refused' })).status).toBe(401);
    expect(await issuesIn(a)).toBe(before);
    expect(await issuesIn(a, 'refused')).toBe(0);
    // The permission itself, and one that covers it, write.
    for (const permissions of ['issues.write', 'issues']) {
      expect((await call(app, 'POST', `/api/teams/${a.team}/issues`, { tenant: 'a', user: KIM, permissions }, { title: 'admitted' })).status).toBe(200);
    }
    expect(await issuesIn(a, 'admitted')).toBe(2);
  });

  test("the implementations are the request's: the hand-written operation reads its own schema", async () => {
    const a = tenants.a!;
    const b = tenants.b!;
    const [openA, openB] = [await issuesIn(a), await issuesIn(b)];
    expect(openA).not.toBe(openB);
    a.summarized.length = 0;
    b.summarized.length = 0;
    const [ofA, ofB] = await Promise.all([
      ok('GET', `/api/teams/${a.team}/summary`, { tenant: 'a', user: LEE, permissions: '' }),
      ok('GET', `/api/teams/${b.team}/summary`, { tenant: 'b', user: LEE, permissions: '' }),
    ]);
    expect(ofA).toEqual({ teamId: a.team, openIssues: openA });
    expect(ofB).toEqual({ teamId: b.team, openIssues: openB });
    expect(a.summarized).toEqual([a.team]);
    expect(b.summarized).toEqual([b.team]);
  });

  test('a request whose tenant, repositories or implementations did not resolve is refused, and runs on no schema', async () => {
    const a = tenants.a!;
    const before = [await issuesIn(a), await issuesIn(tenants.b!)];
    const create = (tenant?: string) => call(app, 'POST', `/api/teams/${a.team}/issues`, { tenant, user: SAM, permissions: ALL }, { title: 'unbound' });
    // The binder's own refusal is the answer.
    expect(comparable(await create('c'))).toMatchObject({ status: 404, code: 'tenant_not_found' });
    expect(comparable(await create())).toMatchObject({ status: 404, code: 'tenant_not_found' });
    // No repositories: the table operation runs nothing, not on a's and not on the pool's own search_path.
    const noOrm = await create('no-orm');
    expect(comparable(noOrm)).toMatchObject({ status: 500, code: 'internal_error' });
    expect(JSON.stringify(noOrm.body)).not.toMatch(/binding|repositor|schema/u);
    // No implementations: every route of the request router refuses, a table operation too.
    expect(comparable(await create('no-implementations'))).toMatchObject({ status: 500, code: 'internal_error' });
    expect(comparable(await call(app, 'GET', `/api/teams/${a.team}/summary`, { tenant: 'no-implementations', user: SAM, permissions: ALL }))).toMatchObject({ status: 500, code: 'internal_error' });
    // No binding at all.
    expect(comparable(await create('nothing'))).toMatchObject({ status: 500, code: 'internal_error' });
    expect(comparable(await call(app, 'GET', `/api/public/issues/${uuid(1)}`, { tenant: 'nothing' }))).toMatchObject({ status: 500, code: 'internal_error' });
    expect([await issuesIn(a), await issuesIn(tenants.b!)]).toEqual(before);
    expect(await issuesIn(a, 'unbound')).toBe(0);
  });

  test("a schema that is no schema's name opens no repositories", async () => {
    for (const options of [{ schema: '' }, { schema: undefined }, { schema: 'Tenant-A' }, { schema: `${tenants.a!.schema}, public` }, { schema: 'pg_catalog' }, { requireSchema: true }]) {
      let thrown: unknown;
      try {
        createOrm(pool, options as never);
      } catch (error) {
        thrown = error;
      }
      expect(thrown).toBeInstanceOf(SchemaBindingError);
    }
    // A schema that is not there is no fallback to another: its statements fail.
    const none = createOrm(pool, { schema: `rb_none_${suffix}` });
    await expect(none.team.findMany(null, { limit: 1 })).rejects.toThrow();
    expect((await pool.query('SHOW search_path')).rows[0].search_path).toBe(searchPath);
  });

  test('a transaction the host opened is what the request writes in: rolled back, the row is gone, and committed, it is there', async () => {
    const a = tenants.a!;
    const ROLLBACK = new Error('rolled back');
    const host = new Hono<{ Variables: { tx: unknown } }>();
    // The host's own middleware: one transaction around the request, undone when it asks.
    host.use('*', async (c, next) => {
      try {
        await a.orm.transaction(async tx => {
          c.set('tx', tx);
          await next();
          if (c.req.header('x-undo')) throw ROLLBACK;
        });
      } catch (error) {
        if (error !== ROLLBACK) throw error;
      }
    });
    host.route('/', buildRequestRouter((c: Context) => ({ implementations: a.implementations, orm: a.orm, tx: c.get('tx'), caller: callerOf(c) }), {}));
    const undone = await call(host as unknown as Hono, 'POST', `/api/teams/${a.team}/issues`, sam('a'), { title: 'undone' }, { 'x-undo': '1' });
    expect(undone.status).toBe(200);
    expect(undone.body.data.title).toBe('undone');
    expect(await issuesIn(a, 'undone')).toBe(0);
    const kept = await call(host as unknown as Hono, 'POST', `/api/teams/${a.team}/issues`, sam('a'), { title: 'kept' });
    expect(kept.status).toBe(200);
    expect(await issuesIn(a, 'kept')).toBe(1);
    expect(await issuesIn(tenants.b!, 'kept')).toBe(0);
    // A refusal inside it leaves the transaction usable and writes nothing.
    const refused = await call(host as unknown as Hono, 'POST', `/api/teams/${uuid(0xdead)}/issues`, sam('a'), { title: 'nowhere' });
    expect(refused.status).toBe(404);
    expect(await issuesIn(a, 'nowhere')).toBe(0);
    expect((await pool.query('SHOW search_path')).rows[0].search_path).toBe(searchPath);
  });

  test('buildRouter with options.bind runs through the binding\'s repositories, never its own', async () => {
    const a = tenants.a!;
    const b = tenants.b!;
    // Built over a's repositories, and bound to b's for each request.
    const mixed = new Hono();
    mixed.route('/', buildRouter(a.implementations, { orm: a.orm, bind: (c: Context) => (c.req.header('x-tenant') === 'b' ? { orm: b.orm, caller: callerOf(c) } : { caller: callerOf(c) }) }));
    const made = await call(mixed, 'POST', `/api/teams/${b.team}/issues`, sam('b'), { title: 'bound-to-b' });
    expect(made.status).toBe(200);
    expect(await issuesIn(b, 'bound-to-b')).toBe(1);
    expect(await issuesIn(a, 'bound-to-b')).toBe(0);
    // A binding with no repositories is refused: a's are not used in their place.
    const unbound = await call(mixed, 'POST', `/api/teams/${a.team}/issues`, sam('a'), { title: 'on-its-own' });
    expect(unbound.status).toBe(500);
    expect(await issuesIn(a, 'on-its-own')).toBe(0);
  });
});
