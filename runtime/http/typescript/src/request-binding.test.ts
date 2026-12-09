import { describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import * as main from './index';
import { HttpProblem, behaviorCaller, hasAnyPermission, type OperationSpec, type PermissionMatcher, type Principal, type RequestContext } from './index';
import {
  RequestBindingError,
  bindingImplementations,
  currentCaller,
  errorHandler,
  externalPermissions,
  externalPrincipal,
  mountManualOperation,
  mountOperation,
  notFoundHandler,
  requestBindingOf,
  requestImplementations,
  requestOrm,
  subscriptionCallerCheck,
  type ExternalCaller,
  type RequestBinder,
  type RequestBinding,
  type RouterRuntimeOptions,
} from './hono';

// A router that binds each request (#1094, #1097): the binding is the
// request's alone, its caller passes the gate an authenticator's does, and
// whatever did not resolve refuses the request.

const spec = (name: string, auth: OperationSpec['auth'], method: OperationSpec['method'] = 'GET'): OperationSpec => ({
  name,
  namespace: 'order',
  method,
  path: `/api/${name}`,
  pathParams: [],
  queryParams: [],
  bodyParams: [],
  auth,
  manual: false,
});

const open = spec('open', { public: true, required: false, permissions: [] });
const signedIn = spec('signedIn', { public: false, required: true, permissions: [] });
const read = spec('read', { public: false, required: true, permissions: ['orders.read'] });
const write = spec('write', { public: false, required: true, permissions: ['orders.write'] });
const either = spec('either', { public: false, required: true, permissions: ['orders.write', 'reports.export'] });
const routes = [open, signedIn, read, write, either];

/** What a route answers: its status, and what its handler saw of the caller. */
interface Seen {
  status: number;
  code?: string;
  principal?: Principal | null;
  behavior?: unknown;
  caller?: string;
}

/** A router over routes, each handler answering what it saw of its caller. */
function router(options: RouterRuntimeOptions, ran?: string[]): Hono {
  const app = new Hono();
  for (const route of routes) {
    mountOperation(
      app,
      route,
      async ctx => {
        ran?.push(route.name);
        return { principal: ctx.principal, behavior: behaviorCaller(ctx), caller: currentCaller() ?? null };
      },
      options
    );
  }
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
  return app;
}

async function call(app: Hono, route: OperationSpec, headers: Record<string, string> = {}): Promise<Seen> {
  const response = await app.request(route.path, { method: route.method, headers });
  const body = (await response.json()) as { data?: Omit<Seen, 'status' | 'code'>; code?: string };
  return { status: response.status, ...(body.code ? { code: body.code } : {}), ...body.data };
}

describe('an externally supplied permission set', () => {
  // Each set a gateway may hand over, and what an authenticator's
  // principal that holds the same permissions would hold.
  const sets: [string, unknown, string[]][] = [
    ['a missing set', undefined, []],
    ['a null set', null, []],
    ['an empty set', [], []],
    ['the permission itself', ['orders.read'], ['orders.read']],
    ['a permission that covers it', ['orders'], ['orders']],
    ['another permission of the route', ['orders.write'], ['orders.write']],
    ['one of two a route names', ['reports.export'], ['reports.export']],
    ['an unknown permission', ['invoices.void'], ['invoices.void']],
    ['a prefix that is no parent', ['order'], ['order']],
    ['a permission nested under the required one', ['orders.read.archived'], ['orders.read.archived']],
    ['a star, which is a name and no wildcard', ['*'], ['*']],
    ['a root that covers nothing', [''], []],
    ['members that are no strings', [7, null, { name: 'orders' }, 'orders.read'], ['orders.read']],
    ['a permission named twice', ['orders.read', 'orders.read'], ['orders.read']],
    ['a string, which is no list', 'orders.read', []],
    ['a Set, which is no list', new Set(['orders.read']), []],
    ['an object, which is no list', { 'orders.read': true }, []],
  ];
  const matchers: [string, Pick<RouterRuntimeOptions, 'permissionMatcher' | 'behaviorPermissions'>][] = [
    ['the default matcher', {}],
    // A project's own matcher, with a root permission.
    [
      "a project's own matcher",
      {
        permissionMatcher: ((held, required) => held.includes('root') || hasAnyPermission(held, required)) as PermissionMatcher,
        behaviorPermissions: ['orders.read', 'orders.write', 'reports.export'],
      },
    ],
  ];

  for (const [matcherName, matcher] of matchers) {
    for (const [what, set, held] of sets) {
      test(`${what} is held to the gate an authenticator's principal is, under ${matcherName}`, async () => {
        const builtIn = router({ ...matcher, authenticate: async () => ({ subject: 'u1', permissions: held }) });
        const external = router({ ...matcher, bind: () => ({ caller: { principal: { subject: 'u1' }, permissions: set as never } }) });
        for (const route of routes) {
          const expected = await call(builtIn, route);
          const got = await call(external, route);
          expect({ route: route.name, ...got }).toEqual({ route: route.name, ...expected });
        }
      });
    }
  }

  test('a missing set, an empty set and an unknown permission are refused where a permission is required', async () => {
    for (const set of [undefined, null, [], ['invoices.void'], ['order'], ['*']]) {
      const ran: string[] = [];
      const app = router({ bind: () => ({ caller: { principal: { subject: 'u1' }, permissions: set as never } }) }, ran);
      for (const route of [read, write, either]) {
        expect(await call(app, route)).toEqual({ status: 403, code: 'forbidden' });
      }
      // Who it is still stands: a route that asks for a caller and no permission admits it.
      expect((await call(app, signedIn)).status).toBe(200);
      expect((await call(app, open)).status).toBe(200);
      expect(ran).toEqual(['signedIn', 'open']);
    }
  });

  test("the principal's own permissions are dropped, never added to the set", async () => {
    const smuggled = { principal: { subject: 'u1', permissions: ['orders'] }, permissions: [] } as unknown as ExternalCaller;
    expect(externalPrincipal(smuggled)).toEqual({ subject: 'u1', permissions: [] });
    const app = router({ bind: () => ({ caller: smuggled }) });
    expect(await call(app, read)).toEqual({ status: 403, code: 'forbidden' });
    expect(await call(app, write)).toEqual({ status: 403, code: 'forbidden' });
  });

  test('the principal the route and a behavior see is the caller with the set, and its other members', async () => {
    const caller: ExternalCaller = {
      principal: { subject: 'run-1', kind: 'agent', actingFor: { subject: 'u9' }, claims: { agent: 'triage' }, assurance: { userVerified: true } },
      permissions: ['orders.read', 'orders.read', 'reports'],
    };
    const principal: Principal = { subject: 'run-1', kind: 'agent', actingFor: { subject: 'u9' }, claims: { agent: 'triage' }, assurance: { userVerified: true }, permissions: ['orders.read', 'reports'] };
    expect(externalPrincipal(caller)).toEqual(principal);
    const external = await call(router({ bind: () => ({ caller }) }), read);
    const builtIn = await call(router({ authenticate: async () => principal }), read);
    expect(external).toEqual(builtIn);
    expect(external.principal).toEqual(principal);
    expect(external.caller).toBe('run-1');
    expect(external.behavior).toEqual({ subject: 'run-1', permissions: ['orders.read', 'reports'], kind: 'agent', actingFor: 'u9', agent: 'triage', assurance: { userVerified: true } });
  });

  test('externalPermissions names each string once and nothing else', () => {
    expect(externalPermissions(['a', 'b', 'a', '', 3, null, undefined, ['c']])).toEqual(['a', 'b']);
    for (const none of [undefined, null, 'a', 3, {}, new Set(['a']), new Map([['a', true]])]) expect(externalPermissions(none)).toEqual([]);
  });
});

describe("a binding's caller", () => {
  test('null is no caller: a route that requires one answers 401, and a public route runs', async () => {
    const ran: string[] = [];
    // The authenticator would let the request in: the binding's null stands.
    const app = router({ bind: () => ({ caller: null }), authenticate: async () => ({ subject: 'u1', permissions: ['orders'] }) }, ran);
    for (const route of [signedIn, read, write]) expect(await call(app, route)).toEqual({ status: 401, code: 'unauthorized' });
    expect((await call(app, open)).status).toBe(200);
    expect(ran).toEqual(['open']);
  });

  test('absent leaves the caller to the authenticator, and with no authenticator there is none', async () => {
    const withAuthenticator = router({ bind: () => ({}), authenticate: async () => ({ subject: 'u7', permissions: ['orders.read'] }) });
    expect((await call(withAuthenticator, read)).principal).toEqual({ subject: 'u7', permissions: ['orders.read'] });
    expect(await call(withAuthenticator, write)).toEqual({ status: 403, code: 'forbidden' });
    const without = router({ bind: () => ({}) });
    expect(await call(without, read)).toEqual({ status: 401, code: 'unauthorized' });
    expect(await call(without, signedIn)).toEqual({ status: 401, code: 'unauthorized' });
  });

  test('one that names no principal with a subject refuses the request, and nothing runs', async () => {
    const malformed: unknown[] = [
      {},
      { permissions: ['orders'] },
      { principal: null, permissions: ['orders'] },
      { principal: 'u1', permissions: ['orders'] },
      { principal: {}, permissions: ['orders'] },
      { principal: { subject: '' }, permissions: ['orders'] },
      { principal: { subject: 7 }, permissions: ['orders'] },
      'u1',
      ['u1'],
    ];
    for (const caller of malformed) {
      expect(() => externalPrincipal(caller as ExternalCaller)).toThrow(RequestBindingError);
      const ran: string[] = [];
      const app = router({ bind: () => ({ caller: caller as ExternalCaller }) }, ran);
      for (const route of [signedIn, read, write]) expect(await call(app, route)).toEqual({ status: 500, code: 'internal_error' });
      expect(ran).toEqual([]);
    }
  });

  test("is established without the route parsing Authorization, which is the gateway's to forward as it is", async () => {
    // A Bearer header hono/bearer-auth answers 400 to, as a token of its own form is not.
    const malformed = { authorization: 'Bearer {"sub":"u1"}' };
    const withCaller = router({ bind: () => ({ caller: { principal: { subject: 'u1' }, permissions: ['orders.read'] } }) });
    expect((await call(withCaller, read, malformed)).status).toBe(200);
    expect((await call(withCaller, write, malformed)).status).toBe(403);
    const noCaller = router({ bind: () => ({ caller: null }) });
    expect((await call(noCaller, read, malformed)).status).toBe(401);
    // With no caller in the binding the authenticator's path is what it was: the header is parsed.
    const authenticated = router({ bind: () => ({}), authenticate: async () => ({ subject: 'u1', permissions: ['orders.read'] }) });
    expect((await call(authenticated, read, malformed)).status).toBe(400);
    expect((await call(authenticated, read, { authorization: 'Bearer abc' })).status).toBe(200);
    expect((await call(router({ authenticate: async () => ({ subject: 'u1', permissions: ['orders.read'] }) }), read, malformed)).status).toBe(400);
  });

  test('is not read on a public route, which has no caller', async () => {
    const app = router({ bind: () => ({ caller: { principal: { subject: 'u1' }, permissions: ['orders'] } }) });
    const seen = await call(app, open);
    expect(seen.status).toBe(200);
    expect(seen.principal).toBeNull();
    expect(seen.caller).toBeNull();
  });
});

describe('a binder', () => {
  test('is called once for each request, a public one too, with its Hono context and its request context', async () => {
    const calls: { path: string; operation: string; header: string | undefined; variable: unknown }[] = [];
    const bind: RequestBinder = (c, ctx) => {
      calls.push({ path: ctx.path, operation: ctx.operation.name, header: c.req.header('x-tenant'), variable: (c as unknown as { get(key: string): unknown }).get('tenant') });
      return { caller: { principal: { subject: 'u1' }, permissions: ['orders.read'] } };
    };
    const app = new Hono();
    app.use('*', async (c, next) => {
      (c as unknown as { set(key: string, value: unknown): void }).set('tenant', c.req.header('x-tenant'));
      await next();
    });
    app.route('/', router({ bind }));
    expect((await call(app, read, { 'x-tenant': 'a' })).status).toBe(200);
    expect((await call(app, open, { 'x-tenant': 'b' })).status).toBe(200);
    expect((await call(app, write, { 'x-tenant': 'c' })).status).toBe(403);
    expect(calls).toEqual([
      { path: '/api/read', operation: 'read', header: 'a', variable: 'a' },
      { path: '/api/open', operation: 'open', header: 'b', variable: 'b' },
      { path: '/api/write', operation: 'write', header: 'c', variable: 'c' },
    ]);
  });

  test('that resolves to no object refuses the request, and nothing runs', async () => {
    for (const nothing of [undefined, null, 'tenant_a', 7, true, []]) {
      const ran: string[] = [];
      const app = router({ bind: () => nothing as never, authenticate: async () => ({ subject: 'u1', permissions: ['orders'] }) }, ran);
      for (const route of routes) expect(await call(app, route)).toEqual({ status: 500, code: 'internal_error' });
      expect(ran).toEqual([]);
    }
  });

  test('that throws is the failure of the request: its problem, or a 500 that says nothing of why', async () => {
    const ran: string[] = [];
    const unknownTenant = router(
      {
        bind: () => {
          throw new HttpProblem(404, 'No such tenant', { code: 'tenant_not_found' });
        },
      },
      ran
    );
    expect(await call(unknownTenant, open)).toEqual({ status: 404, code: 'tenant_not_found' });
    expect(await call(unknownTenant, read)).toEqual({ status: 404, code: 'tenant_not_found' });
    const failing = router({ bind: () => Promise.reject(new Error('gateway at 10.0.0.7 timed out')) }, ran);
    const response = await failing.request(read.path);
    expect(response.status).toBe(500);
    expect(await response.text()).not.toContain('10.0.0.7');
    expect(await call(failing, open)).toEqual({ status: 500, code: 'internal_error' });
    // onError maps it, as it maps any failure of the route.
    const mapped = router({ bind: () => Promise.reject(new RangeError('down')), onError: error => (error instanceof RangeError ? new HttpProblem(503, 'Try again', { code: 'gateway_down' }) : undefined) }, ran);
    expect(await call(mapped, read)).toEqual({ status: 503, code: 'gateway_down' });
    expect(ran).toEqual([]);
  });

  test('runs before a manual route too, whose handler reads the binding', async () => {
    const app = new Hono();
    const manual: OperationSpec = { ...read, name: 'manual', path: '/api/manual', manual: true };
    mountManualOperation(app, manual, (c, ctx) => c.json({ schema: requestBindingOf<unknown, { schema: string }>(ctx)?.orm?.schema, who: ctx.principal?.subject }), {
      bind: c => ({ orm: { schema: c.req.header('x-tenant') }, caller: { principal: { subject: 'u1' }, permissions: ['orders.read'] } }),
    });
    const response = await app.request('/api/manual', { headers: { 'x-tenant': 'tenant_a' } });
    expect(await response.json()).toEqual({ schema: 'tenant_a', who: 'u1' });
  });

  test("a multiplexed socket's caller check has no binding to read, and refuses", async () => {
    const check = subscriptionCallerCheck({ bind: () => ({ caller: { principal: { subject: 'u1' }, permissions: ['orders.read'] } }) });
    const ctx = { operation: read, headers: new Headers(), method: 'GET', path: read.path, principal: null, serviceCaller: null } as unknown as RequestContext;
    await expect(check(ctx)).rejects.toBeInstanceOf(RequestBindingError);
    expect(ctx.principal).toBeNull();
  });
});

describe("a request's implementations and repositories", () => {
  const ctxWith = (binding: RequestBinding | undefined): RequestContext => ({ binding }) as unknown as RequestContext;
  const own = { name: 'own' };
  const bound = { name: 'bound' };

  test('a router with no binder runs its own', () => {
    expect(requestImplementations(ctxWith(undefined), {}, own)).toBe(own);
    expect(requestOrm(ctxWith(undefined), { orm: own })).toBe(own);
    // A binding nobody resolved is not read.
    expect(requestOrm(ctxWith({ orm: bound }), { orm: own })).toBe(own);
  });

  test("a router with a binder runs the binding's implementations, else its own", () => {
    const options = { bind: () => ({}) };
    expect(requestImplementations(ctxWith({ implementations: bound }), options, own)).toBe(bound);
    expect(requestImplementations(ctxWith({}), options, own)).toBe(own);
    expect(() => requestImplementations(ctxWith({}), options, undefined)).toThrow(RequestBindingError);
    expect(() => requestImplementations(ctxWith(undefined), options, own)).toThrow(RequestBindingError);
  });

  test("a router with a binder runs through the binding's repositories alone: a transaction, else its ORM, and never the router's own", () => {
    const options = { bind: () => ({}), orm: own };
    const tx = { name: 'tx' };
    expect(requestOrm(ctxWith({ orm: bound }), options)).toBe(bound);
    expect(requestOrm(ctxWith({ orm: bound, tx }), options) as unknown).toBe(tx);
    expect(requestOrm(ctxWith({ tx }), options) as unknown).toBe(tx);
    for (const none of [{}, { orm: undefined }, { orm: null as never }, { implementations: bound }]) {
      let thrown: unknown;
      try {
        requestOrm(ctxWith(none), options);
      } catch (error) {
        thrown = error;
      }
      expect(thrown).toBeInstanceOf(RequestBindingError);
      expect((thrown as RequestBindingError).reason).toBe('orm');
    }
    let unresolved: unknown;
    try {
      requestOrm(ctxWith(undefined), options);
    } catch (error) {
      unresolved = error;
    }
    expect((unresolved as RequestBindingError).reason).toBe('unresolved');
  });

  test('a route that reads repositories the binding does not name answers 500 and runs nothing on the router\'s own', async () => {
    const app = new Hono();
    const used: string[] = [];
    const options: RouterRuntimeOptions & { orm: { use(): string } } = {
      orm: { use: () => (used.push('own'), 'own') },
      bind: c => (c.req.header('x-tenant') ? { orm: { use: () => (used.push('bound'), 'bound') } } : {}),
    };
    mountOperation(app, open, async ctx => ({ used: requestOrm(ctx, options).use() }), options);
    const withOrm = await app.request(open.path, { headers: { 'x-tenant': 'a' } });
    expect(await withOrm.json()).toMatchObject({ data: { used: 'bound' } });
    const without = await app.request(open.path);
    expect(without.status).toBe(500);
    expect(used).toEqual(['bound']);
  });

  test('bindingImplementations refuses a binding that names none', async () => {
    const strict = bindingImplementations((implementations: unknown) => ({ implementations, orm: bound }));
    expect(await strict(own)).toEqual({ implementations: own, orm: bound });
    await expect(strict(undefined)).rejects.toBeInstanceOf(RequestBindingError);
    await expect(strict(null)).rejects.toBeInstanceOf(RequestBindingError);
    const app = router({ bind: bindingImplementations(() => ({})) });
    expect(await call(app, open)).toEqual({ status: 500, code: 'internal_error' });
  });

  test("the package's index exports the error and the readers", () => {
    expect(main.RequestBindingError).toBe(RequestBindingError);
    expect(main.requestBindingOf).toBe(requestBindingOf);
    expect(main.requestOrm).toBe(requestOrm);
    expect(new RequestBindingError('orm', 'x')).toBeInstanceOf(Error);
  });
});

describe('interleaved requests', () => {
  test('each runs with its own binding, whatever the others resolve meanwhile', async () => {
    const tenants = ['a', 'b', 'c', 'd'];
    const permissionsOf = (tenant: string, n: number): string[] => (n % 3 === 0 ? [] : n % 3 === 1 ? ['orders.read'] : [`orders.read`, `tenant.${tenant}`]);
    const pause = (ms: number) => new Promise(resolve => setTimeout(resolve, ms));
    const options: RouterRuntimeOptions = {
      // The binder and the handler both wait, in orders that differ, so
      // the requests' steps interleave.
      bind: async c => {
        const tenant = c.req.header('x-tenant')!;
        const n = Number(c.req.header('x-n'));
        await pause((n * 7) % 11);
        return {
          implementations: { tenant, n },
          orm: { schema: `tenant_${tenant}` },
          caller: { principal: { subject: `user-${tenant}-${n}` }, permissions: permissionsOf(tenant, n) },
        };
      },
    };
    const app = new Hono();
    mountOperation(
      app,
      read,
      async ctx => {
        const before = { subject: ctx.principal?.subject, caller: currentCaller() };
        await pause((Number(ctx.headers.get('x-n')) * 5) % 13);
        const binding = requestBindingOf<{ tenant: string; n: number }, { schema: string }>(ctx)!;
        return {
          before,
          subject: ctx.principal?.subject,
          caller: currentCaller(),
          permissions: ctx.principal?.permissions,
          implementations: requestImplementations<{ tenant: string; n: number }>(ctx, options, undefined),
          schema: requestOrm<{ schema: string }>(ctx, options).schema,
          same: binding.implementations === requestImplementations(ctx, options, undefined),
        };
      },
      options
    );
    const requests = Array.from({ length: 120 }, (_, n) => ({ n, tenant: tenants[n % tenants.length]! }));
    const answers = await Promise.all(
      requests.map(async ({ n, tenant }) => {
        const response = await app.request(read.path, { headers: { 'x-tenant': tenant, 'x-n': String(n) } });
        return { n, tenant, status: response.status, body: (await response.json()) as { data?: Record<string, unknown> } };
      })
    );
    let allowed = 0;
    for (const { n, tenant, status, body } of answers) {
      const permissions = permissionsOf(tenant, n);
      if (permissions.length === 0) {
        expect(status).toBe(403);
        continue;
      }
      allowed++;
      expect(status).toBe(200);
      const subject = `user-${tenant}-${n}`;
      expect(body.data).toEqual({
        before: { subject, caller: subject },
        subject,
        caller: subject,
        permissions,
        implementations: { tenant, n },
        schema: `tenant_${tenant}`,
        same: true,
      });
    }
    expect(allowed).toBe(80);
  });
});
