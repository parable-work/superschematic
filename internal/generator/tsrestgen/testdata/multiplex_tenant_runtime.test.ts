/*
The multiplexed socket's tenant (run by TestGeneratedMultiplexSocketTenant
with API_DIR set to the host-tenancy fixture app-api, whose listProjects is
@subscribable). The server mounts the generated router and its socket as a
stack's main.ts does: the socket is upgraded before the router's middleware,
and its route's resolveTenant is the router's multiplexTenantResolver. Each
workspace's host is a loopback address, so a socket's Host names its tenant:
127.0.0.1 is alpha, 127.0.0.2 is beta, and 127.0.0.3 is no tenant.
*/
import { Database } from 'bun:sqlite';
import { afterAll, describe, expect, test } from 'bun:test';
import { readFileSync, rmSync } from 'node:fs';
import { join } from 'node:path';
import {
  InProcessMemoryStore,
  createLogger,
  createSubscriptionHub,
  createTestTenantContext,
  inMemoryBucket,
  multiplexWebSockets,
  withTenant,
  type MultiplexSocketData,
} from '@superschematic/http-runtime';
import { bunSqlite, sqliteIdentityStore } from '@superschematic/http-runtime/identity';
import { openSqlite } from '@superschematic/http-runtime/sqlite';
import { identityDescriptor } from '@schemas/app-db-types/identity';
import { createOrm } from '@schemas/app-db-types/orm/sqlite';
import type { Deps } from './deps';
import { buildRouter, createMultiplexOperations, identityService, multiplexMaxSubsPerConnection, multiplexTenantResolver, multiplexWebSocketPath } from './router';

const TENANT_ALPHA_ID = '00000000-0000-4000-8000-0000000000a1';
const TENANT_BETA_ID = '00000000-0000-4000-8000-0000000000b2';

const dbFile = join(import.meta.dir, 'multiplex-tenant.sqlite');
rmSync(dbFile, { force: true });
const setup = new Database(dbFile, { create: true });
setup.exec(readFileSync(join(import.meta.dir, 'create.sqlite.sql'), 'utf8'));
setup.close();
const rawIdentityDb = new Database(dbFile);
const db = openSqlite(dbFile);
const orm = createOrm(db);
await orm.workspace.createOne({ id: TENANT_ALPHA_ID, domain: '127.0.0.1', name: 'Alpha' });
await orm.workspace.createOne({ id: TENANT_BETA_ID, domain: '127.0.0.2', name: 'Beta' });
await withTenant(createTestTenantContext(TENANT_ALPHA_ID), () =>
  orm.project.createOne({ id: '00000000-0000-4000-8000-0000000000c1', slug: 'alpha-project', title: 'Alpha Project' })
);
await withTenant(createTestTenantContext(TENANT_BETA_ID), () =>
  orm.project.createOne({ id: '00000000-0000-4000-8000-0000000000c2', slug: 'beta-project', title: 'Beta Project' })
);

const store = sqliteIdentityStore(bunSqlite(rawIdentityDb), identityDescriptor);
// The tenants the identity service's membership check ran in.
const memberChecks: string[] = [];
const isTenantMember = store.isTenantMember!.bind(store);
(store as { isTenantMember: typeof isTenantMember }).isTenantMember = async (tenantId, userId) => {
  memberChecks.push(tenantId);
  return isTenantMember(tenantId, userId);
};
const identity = identityService({ store });
// Alice is a member of alpha alone.
const registered = await identity.register({ login: 'alice@example.test', name: 'Alice', password: 'a very strong alice password', session: 'bearer' });
if (registered.pending) throw new Error('expected an active registration');
const aliceToken = registered.session.result.token!;
await orm.workspaceMember.createOne({ tenantId: TENANT_ALPHA_ID, userId: registered.user.id, createdAt: new Date() });

const deps: Deps = {
  db,
  orm,
  uploads: inMemoryBucket('uploads'),
  cache: new InProcessMemoryStore('cache'),
  logger: createLogger({ service: 'app-api', sink: () => {} }),
};
void deps;
const hub = createSubscriptionHub();
const router = buildRouter(
  {
    publicInfo: { getStatus: async () => ({ ok: true }) },
    diagnostics: { failWithRawDbError: async () => ({ ok: true }) },
  },
  { identity, orm, subscriptions: hub }
);
// The hosts of the subscriptions' runs, each a request to the router.
const runs: string[] = [];
const routerFetch = router.fetch.bind(router);
router.fetch = ((request: Request, ...rest: unknown[]) => {
  runs.push(new URL(`http://${request.headers.get('host')}`).hostname);
  return (routerFetch as (request: Request, ...rest: unknown[]) => Response | Promise<Response>)(request, ...rest);
}) as typeof router.fetch;
const resolveTenant = multiplexTenantResolver(router);
const multiplex = multiplexWebSockets([
  {
    path: multiplexWebSocketPath,
    hub,
    operations: createMultiplexOperations(router),
    maxSubsPerConnection: multiplexMaxSubsPerConnection,
    resolveTenant,
  },
]);
// As a generated main.ts serves it: the upgrade before the router.
const server = Bun.serve({
  port: 0,
  hostname: '0.0.0.0',
  fetch(request, srv) {
    const upgraded = multiplex.upgrade(request, srv);
    if (upgraded !== null) return upgraded;
    return router.fetch(request, srv);
  },
  websocket: multiplex.websocket,
});
afterAll(() => {
  server.stop(true);
  hub.close();
  db.close();
  rawIdentityDb.close();
});

type Frame = Record<string, unknown>;

/** A client socket on host whose frames the test reads in order. */
function open(host: string) {
  const ws = new WebSocket(`ws://${host}:${server.port}${multiplexWebSocketPath}`, {
    headers: { Authorization: `Bearer ${aliceToken}` },
  } as unknown as string[]);
  const frames: Frame[] = [];
  const waiters: Array<(frame: Frame | null) => void> = [];
  let closed = false;
  const push = (frame: Frame | null) => {
    const waiter = waiters.shift();
    if (waiter) waiter(frame);
    else if (frame) frames.push(frame);
  };
  ws.onmessage = event => push(JSON.parse(String(event.data)));
  ws.onclose = () => {
    closed = true;
    while (waiters.length > 0) waiters.shift()!(null);
  };
  const opened = new Promise<void>((resolve, reject) => {
    ws.onopen = () => resolve();
    ws.onerror = () => reject(new Error('socket error'));
  });
  const next = (ms = 5000): Promise<Frame | null> => {
    if (frames.length > 0) return Promise.resolve(frames.shift()!);
    if (closed) return Promise.resolve(null);
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('no frame')), ms);
      waiters.push(frame => {
        clearTimeout(timer);
        resolve(frame);
      });
    });
  };
  return { ws, opened, next };
}

const sub = JSON.stringify(['SUB', 's1', 'listProjects', {}]);

describe("the multiplexed socket runs in the tenant its upgrade resolved", () => {
  test('the router exports a resolver for its host tenancy', () => {
    expect(typeof resolveTenant).toBe('function');
  });

  test("a member's SUB is checked and read in the socket's tenant", async () => {
    memberChecks.length = 0;
    runs.length = 0;
    const alpha = open('127.0.0.1');
    await alpha.opened;
    alpha.ws.send(sub);
    const snapshot = await alpha.next();
    expect(snapshot).toMatchObject({ type: 'snapshot', subId: 's1' });
    const text = JSON.stringify(snapshot?.data);
    expect(text).toContain('Alpha Project');
    expect(text).not.toContain('Beta Project');
    expect(await alpha.next()).toMatchObject({ type: 'eose', subId: 's1' });
    // Checked in alpha when the SUB opened, then again by its run's route.
    expect(memberChecks).toEqual([TENANT_ALPHA_ID, TENANT_ALPHA_ID]);
    expect(runs).toEqual(['127.0.0.1']);
    alpha.ws.close();
  });

  test("a non-member's SUB is refused by the membership check when it opens", async () => {
    memberChecks.length = 0;
    runs.length = 0;
    const beta = open('127.0.0.2');
    await beta.opened;
    beta.ws.send(sub);
    expect(await beta.next()).toMatchObject({ type: 'closed', subId: 's1', code: 'forbidden', status: 403 });
    expect(await beta.next()).toBeNull();
    // Refused by the check in beta when the SUB opened: its read never ran.
    expect(memberChecks).toEqual([TENANT_BETA_ID]);
    expect(runs).toEqual([]);
  });

  test("an unknown host's upgrade is refused with the routes' 404, and no socket opens", async () => {
    let upgraded: MultiplexSocketData | undefined;
    const answer = await multiplex.upgrade(new Request(`http://127.0.0.3${multiplexWebSocketPath}`, { headers: { upgrade: 'websocket' } }), {
      upgrade(_request, options) {
        upgraded = options.data;
        return true;
      },
    });
    expect(answer).toBeInstanceOf(Response);
    expect((answer as Response).status).toBe(404);
    expect(((await (answer as Response).json()) as { code: string }).code).toBe('not_found');
    expect(upgraded).toBeUndefined();

    const unknown = open('127.0.0.3');
    await expect(unknown.opened).rejects.toThrow('socket error');
  });
});
