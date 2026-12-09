/*
fixture-approvals-api's behavior operations served for two schemas of one
database (#1094, #1097), run by
TestGeneratedRequestRouterBehaviorsOnPostgres with API_DIR set to the
materialized package, CREATE_SQL to fixture-approvals-db's Postgres
create.sql and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database.

The generated buildRequestRouter serves both schemas over one pg Pool of
two connections. Its binder stands for a host behind a gateway: x-tenant
names the request's schema, and x-user and x-permissions the caller the
gateway resolved and the permissions it holds. A behavior operation runs
through the request's repositories as that caller, so the behaviors' core
checks a behavior's own permissions (an Approvals gate's tasks.review)
against the binding's set, and the route of the one operation the
implementation writes (reassignTask, tasks.admin) checks its own. A second
router, over schema a alone with an authenticator that reads the same
headers, answers each request as the built-in path does.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono, type Context } from 'hono';
import { HttpProblem, type Principal, type RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler, type RequestBinding } from '@superschematic/http-runtime/hono';
import { uuidToDb } from '@superschematic/http-runtime/postgres';
import { createOrm } from '@schemas/fixture-approvals-db-types/orm';
import { parseIdentityUUID } from 'superscalar/scalars';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
if (!apiDir || !createSQL || !dsn) throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL are required');
const { buildRequestRouter, buildRouter } = await import(`${apiDir}/router.ts`);

type Orm = ReturnType<typeof createOrm>;

/** A fresh subject: a UUID in its base62 wire form. */
const subject = (): string => parseIdentityUUID(crypto.randomUUID())!;

const ALICE = subject();
const CAROL = subject();
const DAVE = subject();

const suffix = `${process.pid}_${Date.now().toString(36)}`;

interface Tenant {
  readonly name: string;
  readonly schema: string;
  readonly orm: Orm;
  readonly implementations: unknown;
  /** Who owns the schema's tasks: a subject of its own. */
  readonly owner: string;
  /** The tasks reassignTask was called for. */
  readonly reassigned: string[];
}

const tenants: Record<string, Tenant> = {};
let admin: pg.Client;
let pool: pg.Pool;
let searchPath: string;
let app: Hono;
let builtIn: Hono;

function callerOf(c: Context): RequestBinding['caller'] {
  const who = c.req.header('x-user');
  if (!who) return null;
  const permissions = c.req.header('x-permissions');
  return { principal: { subject: who }, ...(permissions === undefined ? {} : { permissions: permissions.split(',').filter(p => p !== '') }) };
}

function bind(c: Context): RequestBinding {
  const tenant = tenants[c.req.header('x-tenant') ?? ''];
  if (!tenant) throw new HttpProblem(404, 'No such tenant', { code: 'tenant_not_found' });
  return { implementations: tenant.implementations, orm: tenant.orm, caller: callerOf(c) };
}

const authenticate = Object.assign(
  async (ctx: RequestContext): Promise<Principal | null> => {
    const who = ctx.headers.get('x-user');
    if (!who) return null;
    return { subject: who, permissions: (ctx.headers.get('x-permissions') ?? '').split(',').filter(p => p !== '') };
  },
  { readsAuthorization: true }
);

interface Caller {
  readonly tenant?: string;
  readonly user?: string;
  readonly permissions?: string;
}

async function call(to: Hono, method: string, path: string, as: Caller, body?: unknown): Promise<{ status: number; body: any }> {
  const response = await to.request(path, {
    method,
    headers: {
      ...(as.tenant !== undefined ? { 'x-tenant': as.tenant } : {}),
      ...(as.user !== undefined ? { 'x-user': as.user } : {}),
      ...(as.permissions !== undefined ? { 'x-permissions': as.permissions } : {}),
      'content-type': 'application/json',
    },
    body: JSON.stringify(body ?? {}),
  });
  return { status: response.status, body: await response.json() };
}

/** What a call came to, less what differs between two tasks: its status, its code and the veto it names. */
function outcome(answer: { status: number; body: any }): unknown {
  return { status: answer.status, code: answer.body.code ?? null, veto: answer.body.details?.vetoCode ?? null };
}

/** A task of tenant alice created, which its owner moved to working and gave a proof. Its key. */
async function working(tenant: Tenant): Promise<string> {
  const task = await tenant.orm.withUser(ALICE).task.createOne({ title: `Launch ${tenant.name}`, owner: tenant.owner, reviewer: CAROL, plan: 'First plan', urgent: false, attempts: 0 } as never);
  const id = task.id as string;
  const moved = await call(app, 'POST', `/api/task/${id}/status/transition`, { tenant: tenant.name, user: tenant.owner, permissions: '' }, { to: 'working' });
  if (moved.status !== 200) throw new Error(`the owner's transition answered ${moved.status}: ${JSON.stringify(moved.body)}`);
  await tenant.orm.withBehaviorCaller({ subject: tenant.owner, permissions: [] }).task.updateOne(id as never, { proof: 'Screenshots' } as never);
  return id;
}

/** The status a schema's table holds for a task, read past the repositories by its qualified name; undefined for a task it does not hold. */
async function statusIn(tenant: Tenant, id: string): Promise<string | undefined> {
  const { rows } = await admin.query(`SELECT status FROM ${tenant.schema}.task WHERE id = $1`, [uuidToDb(id)]);
  return rows[0]?.status;
}

beforeAll(async () => {
  admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  const ddl = readFileSync(createSQL, 'utf8');
  pool = new pg.Pool({ connectionString: dsn, max: 2 });
  searchPath = (await pool.query('SHOW search_path')).rows[0].search_path;
  for (const name of ['a', 'b']) {
    const schema = `rbb_${name}_${suffix}`;
    await admin.query(`CREATE SCHEMA ${schema}`);
    await admin.query(`SET search_path TO ${schema}, public`);
    await admin.query(ddl);
    await admin.query('RESET search_path');
    const orm = createOrm(pool, { schema, requireSchema: true });
    const reassigned: string[] = [];
    const implementations = {
      taskAdmin: {
        reassignTask: async (args: { id: string; input: { reviewer?: string; owner?: string } }) => {
          reassigned.push(args.id);
          return orm.withBehaviorCaller({ subject: DAVE, permissions: ['tasks.admin'] }).task.updateOne(args.id as never, args.input as never);
        },
      },
    };
    tenants[name] = { name, schema, orm, implementations, owner: subject(), reassigned };
  }
  app = new Hono();
  app.route('/', buildRequestRouter(bind, {}));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
  builtIn = new Hono();
  builtIn.route('/', buildRouter(tenants.a!.implementations, { authenticate, orm: tenants.a!.orm }));
  builtIn.notFound(notFoundHandler());
  builtIn.onError(errorHandler());
});

afterAll(async () => {
  await pool?.end();
  for (const tenant of Object.values(tenants)) await admin?.query(`DROP SCHEMA IF EXISTS ${tenant.schema} CASCADE`);
  await admin?.end();
});

describe('the behavior operations of a request router', () => {
  test("an externally supplied permission set is the behavior caller's: a gate's permission admits a sign-off, and without it the core refuses, as for an authenticator's principal", async () => {
    const a = tenants.a!;
    // Each set a gateway may send, undefined for none at all.
    const sets = [undefined, '', 'tasks.admin', 'unknown.permission', 'task', '*', 'tasks.review.more', 'tasks.review', 'tasks'];
    const outcomes: Record<string, unknown> = {};
    for (const permissions of sets) {
      // A task for each path, so each sign-off is the first of its task.
      const [bound, direct] = [await working(a), await working(a)];
      const through = await call(app, 'POST', `/api/task/${bound}/approvals/sign-off`, { tenant: 'a', user: CAROL, permissions }, { state: 'proving' });
      const builtin = await call(builtIn, 'POST', `/api/task/${direct}/approvals/sign-off`, { user: CAROL, permissions }, { state: 'proving' });
      expect({ permissions, ...(outcome(through) as object) }).toEqual({ permissions, ...(outcome(builtin) as object) });
      outcomes[String(permissions)] = through.status;
      // The gate holds the move that follows to the same answer on both.
      const move = (to: Hono, id: string, as: Caller) => call(to, 'POST', `/api/task/${id}/status/transition`, as, { to: 'proving' });
      const movedThrough = await move(app, bound, { tenant: 'a', user: a.owner, permissions: '' });
      const movedBuiltin = await move(builtIn, direct, { user: a.owner, permissions: '' });
      expect({ permissions, ...(outcome(movedThrough) as object) }).toEqual({ permissions, ...(outcome(movedBuiltin) as object) });
      expect(movedThrough.status === 200).toBe(through.status === 200);
    }
    // The permission, and one that covers it, sign; nothing else does.
    expect(outcomes['tasks.review']).toBe(200);
    expect(outcomes['tasks']).toBe(200);
    for (const permissions of ['undefined', '', 'tasks.admin', 'unknown.permission', 'task', '*', 'tasks.review.more']) {
      expect({ permissions, refused: (outcomes[permissions] as number) >= 400 }).toEqual({ permissions, refused: true });
    }
    // No caller at all is the route's 401.
    const id = await working(a);
    expect((await call(app, 'POST', `/api/task/${id}/approvals/sign-off`, { tenant: 'a', permissions: 'tasks.review' }, { state: 'proving' })).status).toBe(401);
  });

  test("an operation the implementation writes passes the permission gate with the binding's set, and runs the binding's implementations", async () => {
    const a = tenants.a!;
    const b = tenants.b!;
    const [ofA, ofB] = [await working(a), await working(b)];
    const reviewer = subject();
    for (const permissions of [undefined, '', 'tasks.review', 'unknown.permission', 'task']) {
      const through = await call(app, 'PATCH', `/api/tasks/${ofA}/assignment`, { tenant: 'a', user: DAVE, permissions }, { reviewer });
      const builtin = await call(builtIn, 'PATCH', `/api/tasks/${ofA}/assignment`, { user: DAVE, permissions }, { reviewer });
      expect(outcome(through)).toEqual({ status: 403, code: 'forbidden', veto: null });
      expect(outcome(through)).toEqual(outcome(builtin));
    }
    expect(a.reassigned).toEqual([]);
    for (const [tenant, id] of [[a, ofA], [b, ofB]] as const) {
      const answer = await call(app, 'PATCH', `/api/tasks/${id}/assignment`, { tenant: tenant.name, user: DAVE, permissions: 'tasks.admin' }, { reviewer });
      expect(answer.status).toBe(200);
      expect(answer.body.data.reviewer).toBe(reviewer);
    }
    // Each schema's implementations ran, for its own task.
    expect(a.reassigned).toEqual([ofA]);
    expect(b.reassigned).toEqual([ofB]);
    // A task of the other schema is not there.
    expect((await call(app, 'PATCH', `/api/tasks/${ofB}/assignment`, { tenant: 'a', user: DAVE, permissions: 'tasks.admin' }, { reviewer })).status).toBeGreaterThanOrEqual(400);
    expect(a.reassigned).toEqual([ofA, ofB]);
    expect(((await b.orm.task.getOne(ofB as never)) as { reviewer: string }).reviewer).toBe(reviewer);
  });

  test('interleaved requests of two schemas each move their own schema\'s task, as their own caller', async () => {
    const a = tenants.a!;
    const b = tenants.b!;
    const created = await Promise.all(
      Array.from({ length: 24 }, async (_, i) => {
        const tenant = i % 2 === 0 ? a : b;
        const task = await tenant.orm.withUser(ALICE).task.createOne({ title: `T${i}`, owner: tenant.owner, reviewer: CAROL, plan: 'Plan', urgent: false, attempts: 0 } as never);
        return { tenant, id: task.id as string };
      })
    );
    // Only a task's owner moves it to working: each schema's owner is a subject of its own, so a caller of
    // another request, or a task of another schema, would be refused.
    const moved = await Promise.all(
      created.map(({ tenant, id }) => call(app, 'POST', `/api/task/${id}/status/transition`, { tenant: tenant.name, user: tenant.owner, permissions: '' }, { to: 'working' }).then(answer => ({ tenant, id, answer })))
    );
    for (const { tenant, id, answer } of moved) {
      expect(answer.status).toBe(200);
      expect(answer.body.data).toEqual({ from: 'planned', to: 'working' });
      expect(await statusIn(tenant, id)).toBe('working');
    }
    // The other schema's owner moves no task of this one, and a task of the other schema is not there.
    const planned = (await a.orm.withUser(ALICE).task.createOne({ title: 'Planned', owner: a.owner, reviewer: CAROL, plan: 'Plan', urgent: false, attempts: 0 } as never)).id as string;
    const wrongOwner = await call(app, 'POST', `/api/task/${planned}/status/transition`, { tenant: 'a', user: b.owner, permissions: '' }, { to: 'working' });
    expect(wrongOwner.status).toBeGreaterThanOrEqual(400);
    expect(await statusIn(a, planned)).toBe('planned');
    const ofB = created.find(c => c.tenant === b)!.id;
    const wrongSchema = await call(app, 'POST', `/api/task/${ofB}/status/transition`, { tenant: 'a', user: b.owner, permissions: '' }, { to: 'cancelled' });
    expect(wrongSchema.status).toBe(404);
    expect(await statusIn(b, ofB)).toBe('working');
    expect(await statusIn(a, ofB)).toBeUndefined();
    expect(await statusIn(b, planned)).toBeUndefined();
    expect((await pool.query('SHOW search_path')).rows[0].search_path).toBe(searchPath);
  });
});
