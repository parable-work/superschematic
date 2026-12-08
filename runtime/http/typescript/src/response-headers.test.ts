import { describe, expect, test } from 'bun:test';
import { createHmac } from 'node:crypto';
import { Hono } from 'hono';
import {
  HttpProblem,
  OperationResult,
  memoryIdempotencyStore,
  parseMinClientVersions,
  type FileDownload,
  type OperationSpec,
  type Principal,
  type RequestContext,
} from './index';
import { checkRoute, mountManualOperation, mountOperation, type ResponseHeaders, type RouterRuntimeOptions, type WebhookVerifier } from './hono';

/*
The headers a request's context adds to its answer (#1051):
RequestContext.responseHeaders, which whatever runs for the request may
set, and RouterRuntimeOptions.responseHeaders, which names them for every
route before any other step, so each answer of the router carries them, a
refusal as a success. The answer's own headers win. A sandboxed file answer
takes the other directives of a Content-Security-Policy set this way, after
its sandbox (#1047).
*/

const base: OperationSpec = {
  name: 'getOrder',
  namespace: 'order',
  method: 'GET',
  path: '/api/orders/{id}',
  pathParams: [{ name: 'id', kind: 'string', required: true }],
  queryParams: [],
  bodyParams: [],
  auth: { public: false, required: true, permissions: ['orders.read'] },
  manual: false,
};
const open: OperationSpec = { ...base, name: 'health', namespace: 'probe', path: '/api/health', pathParams: [], auth: { public: true, required: false, permissions: [] } };
const create: OperationSpec = {
  ...base,
  name: 'createOrder',
  method: 'POST',
  path: '/api/orders',
  pathParams: [],
  input: { parse: value => value, required: true },
  bodyLimitBytes: 64,
};
const page: OperationSpec = {
  ...open,
  name: 'page',
  path: '/api/pages/{id}',
  pathParams: [{ name: 'id', kind: 'string', required: true }],
  download: { contentType: 'text/html; charset=utf-8', disposition: 'inline', sandbox: ['allow-scripts'] },
};

const principals: Record<string, Principal> = {
  reader: { subject: 'u1', permissions: ['orders.read'] },
  nobody: { subject: 'u2', permissions: [] },
};
const authenticate = async (ctx: RequestContext): Promise<Principal | null> => principals[ctx.headers.get('x-user') ?? ''] ?? null;

/** The newest client, as an API would name it on every answer. */
const LATEST = 'X-Latest-Client';
const latest: ResponseHeaders = () => ({ [LATEST]: 'cli/2.4.0' });

describe('RequestContext.responseHeaders', () => {
  test('an implementation adds a header to the envelope it answers, and the route keeps its own', async () => {
    const app = new Hono();
    mountOperation(app, open, async ctx => {
      ctx.responseHeaders.set(LATEST, 'cli/2.4.0');
      // The route's own headers are not the context's to replace.
      ctx.responseHeaders.set('X-Request-Id', 'forged');
      ctx.responseHeaders.set('Content-Type', 'text/html');
      ctx.responseHeaders.set('Cache-Control', 'public');
      return { status: 'ok' };
    });
    const response = await app.request('/api/health', { headers: { 'x-request-id': 'req-1' } });
    expect(response.status).toBe(200);
    expect(response.headers.get(LATEST)).toBe('cli/2.4.0');
    expect(response.headers.get('x-request-id')).toBe('req-1');
    expect(response.headers.get('content-type')).toBe('application/json');
    expect(response.headers.get('cache-control')).toBe('no-store');
    expect(await response.json()).toEqual({ data: { status: 'ok' }, meta: { requestId: 'req-1' } });
  });

  test('a route that sets none answers as it did', async () => {
    const app = new Hono();
    mountOperation(app, open, async () => ({ status: 'ok' }));
    const response = await app.request('/api/health');
    expect([...response.headers.keys()].sort()).toEqual(['cache-control', 'content-type', 'x-request-id']);
  });

  test("an OperationResult's headers win over the context's, and Set-Cookie is added beside the answer's", async () => {
    const app = new Hono();
    mountOperation(app, open, async ctx => {
      ctx.responseHeaders.set('Location', '/from/context');
      ctx.responseHeaders.append('Set-Cookie', 'seen=1; Path=/');
      ctx.responseHeaders.append('Set-Cookie', 'theme=dark; Path=/');
      return new OperationResult({ status: 'ok' }, 201, { location: '/api/orders/new', 'set-cookie': 'session=abc; Path=/' });
    });
    const response = await app.request('/api/health');
    expect(response.status).toBe(201);
    expect(response.headers.get('location')).toBe('/api/orders/new');
    expect(response.headers.getSetCookie()).toEqual(['session=abc; Path=/', 'seen=1; Path=/', 'theme=dark; Path=/']);
  });

  test("what an authenticator sets reaches the gate's refusal, a thrown problem and a mapped failure", async () => {
    const app = new Hono();
    const options: RouterRuntimeOptions = {
      authenticate: async ctx => {
        ctx.responseHeaders.set(LATEST, 'cli/2.4.0');
        return authenticate(ctx);
      },
      onError: (error, ctx) => {
        ctx.responseHeaders.set('X-Mapped', 'yes');
        return error instanceof RangeError ? new HttpProblem(502, 'upstream', { code: 'upstream_error' }) : undefined;
      },
    };
    mountOperation(
      app,
      base,
      async (_ctx, request) => {
        if (request.path.id === 'gone') throw new HttpProblem(404, 'No such order', { code: 'not_found' });
        if (request.path.id === 'upstream') throw new RangeError('upstream');
        return { id: request.path.id };
      },
      options
    );
    const get = (id: string, user?: string) => app.request(`/api/orders/${id}`, user ? { headers: { 'x-user': user } } : {});
    for (const [response, status] of [
      [await get('o1'), 401],
      [await get('o1', 'nobody'), 403],
      [await get('gone', 'reader'), 404],
      [await get('upstream', 'reader'), 502],
      [await get('o1', 'reader'), 200],
    ] as const) {
      expect([response.status, response.headers.get(LATEST)]).toEqual([status, 'cli/2.4.0']);
    }
    expect((await get('upstream', 'reader')).headers.get('x-mapped')).toBe('yes');
  });

  test("a manual route's response carries them, its own headers kept, and so does one whose headers cannot change", async () => {
    const app = new Hono();
    const manual: OperationSpec = { ...open, name: 'stream', path: '/api/stream', manual: true };
    mountManualOperation(app, manual, (c, ctx) => {
      ctx.responseHeaders.set(LATEST, 'cli/2.4.0');
      ctx.responseHeaders.set('Content-Type', 'application/json');
      return c.text('streamed');
    });
    mountManualOperation(app, { ...manual, name: 'away', path: '/api/away' }, (_c, ctx) => {
      ctx.responseHeaders.set(LATEST, 'cli/2.4.0');
      return Response.redirect('https://example.com/elsewhere', 302);
    });
    const streamed = await app.request('/api/stream');
    expect(streamed.headers.get(LATEST)).toBe('cli/2.4.0');
    // The body's media type is the answer's, though Bun names a text
    // response's only as it sends it.
    expect(streamed.headers.get('content-type')).not.toBe('application/json');
    expect(await streamed.text()).toBe('streamed');
    const away = await app.request('/api/away');
    expect([away.status, away.headers.get('location'), away.headers.get(LATEST)]).toEqual([302, 'https://example.com/elsewhere', 'cli/2.4.0']);
  });
});

describe('RouterRuntimeOptions.responseHeaders', () => {
  function build(responseHeaders: ResponseHeaders = latest, more: RouterRuntimeOptions = {}) {
    const app = new Hono();
    const options: RouterRuntimeOptions = { authenticate, responseHeaders, ...more };
    mountOperation(app, open, async () => ({ status: 'ok' }), options);
    mountOperation(
      app,
      base,
      async (_ctx, request) => {
        if (request.path.id === 'gone') throw new HttpProblem(404, 'No such order', { code: 'not_found' });
        if (request.path.id === 'raw') return new Response('raw', { headers: { [LATEST]: 'cli/9.9.9' } });
        return { id: request.path.id };
      },
      options
    );
    mountOperation(app, create, async (_ctx, request) => new OperationResult({ created: request.input }, 201), options);
    mountOperation(app, { ...open, name: 'limited', path: '/api/limited', rateLimitPerMinute: 1 }, async () => ({ ok: true }), options);
    mountManualOperation(app, { ...open, name: 'stream', path: '/api/stream', manual: true }, c => c.text('streamed'), options);
    mountManualOperation(app, { ...open, name: 'unwritten', path: '/api/unwritten', manual: true }, undefined, options);
    mountOperation(app, page, async (): Promise<FileDownload> => ({ body: '<p>hi</p>', etag: 'v3' }), options);
    return app;
  }

  test('every answer of the router carries the header: each success and each refusal', async () => {
    const app = build(latest, { minClientVersions: parseMinClientVersions('cli=2.0.0') });
    const reader = { 'x-user': 'reader' };
    const answers: [string, Promise<Response> | Response, number][] = [
      ['a public route', app.request('/api/health'), 200],
      ['an authenticated route', app.request('/api/orders/o1', { headers: reader }), 200],
      ['an OperationResult', app.request('/api/orders', { method: 'POST', headers: reader, body: '{"name":"tea"}' }), 201],
      ['a manual route', app.request('/api/stream'), 200],
      ['a file', app.request('/api/pages/p1'), 200],
      ['a file the caller holds', app.request('/api/pages/p1', { headers: { 'if-none-match': '"v3"' } }), 304],
      ['no caller', app.request('/api/orders/o1'), 401],
      ['a caller without the permission', app.request('/api/orders/o1', { headers: { 'x-user': 'nobody' } }), 403],
      ["the implementation's problem", app.request('/api/orders/gone', { headers: reader }), 404],
      ['a client under its minimum', app.request('/api/health', { headers: { 'x-client-version': 'cli/1.9.0' } }), 426],
      ['a body over the limit', app.request('/api/orders', { method: 'POST', headers: reader, body: JSON.stringify({ name: 'x'.repeat(80) }) }), 413],
      ['a body that is no JSON', app.request('/api/orders', { method: 'POST', headers: reader, body: '{' }), 400],
      ['a manual route with no handler', app.request('/api/unwritten'), 501],
    ];
    for (const [name, answer, status] of answers) {
      const response = await answer;
      expect([name, response.status, response.headers.get(LATEST)]).toEqual([name, status, 'cli/2.4.0']);
    }
    expect((await app.request('/api/limited')).status).toBe(200);
    const limited = await app.request('/api/limited');
    expect([limited.status, limited.headers.get(LATEST), limited.headers.get('retry-after')]).toEqual([429, 'cli/2.4.0', expect.stringMatching(/^[1-9]\d*$/u)]);
  });

  test("a Response the implementation answers keeps the header it carries, the option's left out", async () => {
    const response = await build().request('/api/orders/raw', { headers: { 'x-user': 'reader' } });
    expect(response.headers.get(LATEST)).toBe('cli/9.9.9');
    expect(await response.text()).toBe('raw');
  });

  test('it reads the request, may wait, and a later step changes what it named', async () => {
    const seen: string[] = [];
    const app = new Hono();
    const options: RouterRuntimeOptions = {
      responseHeaders: async ctx => {
        seen.push(`${ctx.method} ${ctx.path} ${ctx.operation.name} ${ctx.headers.get('x-client-version')}`);
        await Promise.resolve();
        return new Headers({ [LATEST]: 'cli/2.4.0', 'X-Served-By': 'orders' });
      },
    };
    mountOperation(
      app,
      open,
      async ctx => {
        expect(ctx.responseHeaders.get(LATEST)).toBe('cli/2.4.0');
        ctx.responseHeaders.set(LATEST, 'cli/2.5.0');
        ctx.responseHeaders.delete('X-Served-By');
        return { status: 'ok' };
      },
      options
    );
    const response = await app.request('/api/health', { headers: { 'x-client-version': 'cli/2.3.0' } });
    expect(seen).toEqual(['GET /api/health health cli/2.3.0']);
    expect(response.headers.get(LATEST)).toBe('cli/2.5.0');
    expect(response.headers.has('x-served-by')).toBe(false);
  });

  test('one that names none adds none, and one that throws is the failure of the route', async () => {
    const none = await build(() => undefined).request('/api/health');
    expect([none.status, none.headers.has(LATEST)]).toEqual([200, false]);
    const thrown = await build(() => {
      throw new Error('no release table');
    }).request('/api/health');
    expect(thrown.status).toBe(500);
    expect(await thrown.json()).toMatchObject({ status: 500, code: 'internal_error' });
    const mapped = await build(
      () => {
        throw new RangeError('no release table');
      },
      { onError: error => (error instanceof RangeError ? new HttpProblem(503, 'try again', { code: 'unavailable' }) : undefined) }
    ).request('/api/health');
    expect(mapped.status).toBe(503);
  });

  test('it runs before the webhook verifier, which still reads the body the implementation reads', async () => {
    const secret = 'whsec_test';
    const signatureOf = (body: string): string => createHmac('sha256', secret).update(body).digest('hex');
    const verify: WebhookVerifier = async (c, next) => {
      if (c.req.header('x-shop-signature') !== signatureOf(await c.req.text())) {
        throw new HttpProblem(401, 'The webhook signature does not match', { code: 'invalid_signature' });
      }
      await next();
    };
    const app = new Hono();
    const signed: OperationSpec = { ...create, name: 'receiveEvent', path: '/api/webhooks/shop', auth: open.auth, webhookProvider: 'shop' };
    mountOperation(app, signed, async (_ctx, request) => ({ received: request.input }), { responseHeaders: latest }, { webhookVerifier: verify });
    const body = JSON.stringify({ name: 'paid' });
    const post = (signature: string) => app.request('/api/webhooks/shop', { method: 'POST', headers: { 'x-shop-signature': signature }, body });
    const accepted = await post(signatureOf(body));
    expect([accepted.status, accepted.headers.get(LATEST)]).toEqual([200, 'cli/2.4.0']);
    expect((await accepted.json()).data).toEqual({ received: { name: 'paid' } });
    const refused = await post('bad');
    expect([refused.status, refused.headers.get(LATEST)]).toEqual([401, 'cli/2.4.0']);
  });

  test("an @idempotent route's replay carries the header of the request that asks, and stores none", async () => {
    const versions = ['cli/2.4.0', 'cli/2.5.0'];
    let runs = 0;
    const app = new Hono();
    const options: RouterRuntimeOptions = { authenticate, idempotencyStore: memoryIdempotencyStore(), responseHeaders: () => ({ [LATEST]: versions.shift() ?? 'none' }) };
    mountOperation(
      app,
      { ...create, idempotent: { ttlSeconds: 60 } },
      async (_ctx, request) => {
        runs += 1;
        return new OperationResult({ created: request.input }, 201);
      },
      options
    );
    const post = () =>
      app.request('/api/orders', { method: 'POST', headers: { 'x-user': 'reader', 'Idempotency-Key': 'order-7', 'content-type': 'application/json' }, body: '{"name":"tea"}' });
    const first = await post();
    const again = await post();
    expect(runs).toBe(1);
    expect([first.status, first.headers.get(LATEST)]).toEqual([201, 'cli/2.4.0']);
    expect([again.status, again.headers.get(LATEST)]).toEqual([201, 'cli/2.5.0']);
    expect(await again.json()).toEqual(await first.json());
  });

  test("a route's check still answers only its refusal (D98)", async () => {
    const app = build();
    expect(await checkRoute(app, new Request('http://localhost/api/orders/o1', { headers: { 'x-user': 'reader' } }))).toBeUndefined();
    const refused = await checkRoute(app, new Request('http://localhost/api/orders/o1'));
    expect([refused?.status, refused?.headers.get(LATEST)]).toEqual([401, 'cli/2.4.0']);
  });
});

describe("a sandboxed file answer and the context's Content-Security-Policy (#1047)", () => {
  const POLICY = 'content-security-policy';

  function serve(file: Partial<FileDownload>, context: string | undefined, spec: OperationSpec = page) {
    const app = new Hono();
    mountOperation(app, spec, async (): Promise<FileDownload> => ({ body: '<p>hi</p>', ...file }), context === undefined ? {} : { responseHeaders: () => ({ [POLICY]: context }) });
    return app.request('/api/pages/p1');
  }

  test("the context's directives follow the sandbox, and its sandbox is left out", async () => {
    const response = await serve({}, "default-src 'none'; Sandbox allow-same-origin allow-scripts; frame-ancestors 'self'");
    expect(response.headers.get(POLICY)).toBe("sandbox allow-scripts; default-src 'none'; frame-ancestors 'self'");
    expect(response.headers.get('cross-origin-resource-policy')).toBe('same-origin');
    expect(response.headers.get('x-content-type-options')).toBe('nosniff');
  });

  test("the context replaces none of the headers a file answer writes", async () => {
    const app = new Hono();
    mountOperation(app, page, async (ctx): Promise<FileDownload> => {
      ctx.responseHeaders.set('X-Content-Type-Options', 'sniff');
      ctx.responseHeaders.set('Cross-Origin-Resource-Policy', 'cross-origin');
      ctx.responseHeaders.set('Cache-Control', 'public, max-age=60');
      ctx.responseHeaders.set('Content-Disposition', 'attachment');
      ctx.responseHeaders.set('Content-Type', 'application/json');
      ctx.responseHeaders.set('Vary', 'Cookie');
      return { body: '<p>hi</p>' };
    });
    const response = await app.request('/api/pages/p1');
    expect(Object.fromEntries(['x-content-type-options', 'cross-origin-resource-policy', 'cache-control', 'content-disposition', 'content-type', 'vary'].map(name => [name, response.headers.get(name)]))).toEqual({
      'x-content-type-options': 'nosniff',
      'cross-origin-resource-policy': 'same-origin',
      'cache-control': 'no-store',
      'content-disposition': 'inline',
      'content-type': 'text/html; charset=utf-8',
      vary: 'Cookie',
    });
  });

  test("the file's own policy is the one merged when it names one", async () => {
    const response = await serve({ headers: { 'Content-Security-Policy': "img-src data:; sandbox allow-forms" } }, "default-src 'none'");
    expect(response.headers.get(POLICY)).toBe('sandbox allow-scripts; img-src data:');
  });

  test("a context policy that is a sandbox alone leaves the schema's", async () => {
    expect((await serve({}, 'sandbox allow-same-origin allow-scripts allow-top-navigation')).headers.get(POLICY)).toBe('sandbox allow-scripts');
    expect((await serve({}, undefined)).headers.get(POLICY)).toBe('sandbox allow-scripts');
  });

  test("an implementation that sets the context's policy itself is merged too, and a 304 carries it", async () => {
    const app = new Hono();
    mountOperation(app, page, async (ctx): Promise<FileDownload> => {
      ctx.responseHeaders.set(POLICY, "frame-ancestors 'none'; sandbox");
      return { body: '<p>hi</p>', etag: 'v3' };
    });
    const fresh = await app.request('/api/pages/p1');
    expect([fresh.status, fresh.headers.get(POLICY)]).toEqual([200, "sandbox allow-scripts; frame-ancestors 'none'"]);
    const held = await app.request('/api/pages/p1', { headers: { 'if-none-match': '"v3"' } });
    expect([held.status, held.headers.get(POLICY)]).toEqual([304, "sandbox allow-scripts; frame-ancestors 'none'"]);
  });

  test("a file route with no sandbox sends the context's policy as written, and the file's in its place", async () => {
    const plain: OperationSpec = { ...page, download: { contentType: 'text/html; charset=utf-8' } };
    expect((await serve({}, "default-src 'none'; sandbox allow-scripts", plain)).headers.get(POLICY)).toBe("default-src 'none'; sandbox allow-scripts");
    expect((await serve({ headers: { [POLICY]: "img-src 'self'" } }, "default-src 'none'", plain)).headers.get(POLICY)).toBe("img-src 'self'");
  });
});
