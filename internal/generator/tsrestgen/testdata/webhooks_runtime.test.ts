/*
Runtime check of the generated router for fixture-webhooks-api (run by
TestGeneratedWebhooksRouter with API_DIR set to the materialized package).
Each provider's verifier checks an HMAC-SHA256 of the body in a header, as
Stripe's and GitHub's do, and records that it ran. The assertions cover what
the Go router does with @hmacVerified: buildRouter refuses implementations
without a verifier for each provider, and a provider's verifier runs before
the rate limit, the body limit and the permission check of its routes, the
manual one included. The route reads the body the verifier read, and a
route that is not a webhook runs no verifier. The service step (D37) runs
after the verifier too. The runtime's jwtBodyHashVerifier (D81) is a
provider's verifier as it is, with no generated code of its own. A
webhook's input drops the keys its type does not declare, at the top level
and in a nested @allowUnknownFields type, and checks the declared ones,
unless its type is @strictJSON (D87).
*/
import { describe, expect, test } from 'bun:test';
import { createHash, createHmac } from 'node:crypto';
import { Hono } from 'hono';
import { HttpProblem } from '@superschematic/http-runtime';
import { errorHandler, jwtBodyHashVerifier, notFoundHandler, type WebhookVerifier } from '@superschematic/http-runtime/hono';

const apiDir = process.env.API_DIR;
if (!apiDir) throw new Error('API_DIR is required');
const { buildRouter } = await import(`${apiDir}/router.ts`);

const secrets: Record<string, string> = { stripe: 'whsec_stripe', github: 'whsec_github' };
const headers: Record<string, string> = { stripe: 'stripe-signature', github: 'x-hub-signature-256' };

function signatureOf(provider: string, body: string): string {
  return createHmac('sha256', secrets[provider]!).update(body).digest('hex');
}

// The providers whose verifiers ran, in order.
const verified: string[] = [];
// What the implementations received.
const received: unknown[] = [];

function verifierFor(provider: string): WebhookVerifier {
  return async (c, next) => {
    verified.push(provider);
    const body = await c.req.text();
    if (c.req.header(headers[provider]!) !== signatureOf(provider, body)) {
      throw new HttpProblem(401, 'The webhook signature does not match', { code: 'invalid_signature' });
    }
    await next();
  };
}

const implementations = {
  event: {
    getEvent: async (args: { id: string }) => ({ id: args.id, received: true }),
    submitLenientEvent: async (args: { input: { id: string } }) => {
      received.push(args);
      return { id: args.input.id, received: true };
    },
  },
  webhook: {
    receiveStripeEvent: async (args: { input: { id: string } }) => {
      received.push(args);
      return { id: args.input.id, received: true };
    },
    receiveGithubEvent: async (args: { id: string; action: string }) => {
      received.push(args);
      return { id: args.id, received: true };
    },
    receivePlaidEvent: async (args: { input: { item_id: string } }) => {
      received.push(args);
      return { id: args.input.item_id, received: true };
    },
    receiveLedgerEvent: async (args: { input: { id: string } }) => {
      received.push(args);
      return { id: args.input.id, received: true };
    },
    receiveComplexEvent: async (args: { input: { id: string } }) => {
      received.push(args);
      return { id: args.input.id, received: true };
    },
  },
  webhookVerifiers: { stripe: verifierFor('stripe'), github: verifierFor('github') },
};

function app(extra: Record<string, unknown> = {}) {
  const root = new Hono();
  root.route(
    '/',
    buildRouter(implementations, {
      ...extra,
      authenticate: async (ctx: { headers: Headers }) =>
        ctx.headers.get('x-user') === 'github-app' ? { subject: 'github-app', permissions: ['webhooks.receive'] } : null,
      bodyLimits: { receiveStripeEvent: 64 },
      manualRoutes: {
        receiveRawGithubEvent: async (c: { req: { text(): Promise<string> }; text(body: string): Response }) => c.text(`raw ${await c.req.text()}`),
      },
    })
  );
  root.notFound(notFoundHandler());
  root.onError(errorHandler());
  return root;
}

async function post(router: Hono, provider: string, path: string, body: string, options: { signed?: boolean; user?: string; service?: string } = {}) {
  const sent: Record<string, string> = { 'content-type': 'application/json', 'x-real-ip': '198.51.100.20' };
  sent[headers[provider]!] = options.signed === false ? 'forged' : signatureOf(provider, body);
  if (options.user) sent['x-user'] = options.user;
  if (options.service) sent['service-authorization'] = options.service;
  return router.request(path, { method: 'POST', headers: sent, body });
}

async function expectRefusedSignature(response: Response) {
  expect(response.status).toBe(401);
  expect(await response.json()).toMatchObject({ status: 401, code: 'invalid_signature' });
}

describe('generated fixture-webhooks-api router', () => {
  test('buildRouter throws without a verifier for each provider', () => {
    const { webhookVerifiers: _, ...withoutVerifiers } = implementations;
    expect(() => buildRouter(withoutVerifiers)).toThrow('Implementations.webhookVerifiers for provider github is required');
    expect(() => buildRouter({ ...implementations, webhookVerifiers: { github: verifierFor('github') } })).toThrow(
      'Implementations.webhookVerifiers for provider stripe is required'
    );
  });

  test('a signed Stripe event reaches the implementation with the body the verifier read', async () => {
    const body = JSON.stringify({ id: 'evt_1', type: 'invoice.paid' });
    verified.length = 0;
    const response = await post(app(), 'stripe', '/api/webhooks/stripe', body);
    expect(response.status).toBe(200);
    expect((await response.json()).data).toEqual({ id: 'evt_1', received: true });
    expect(verified).toEqual(['stripe']);
    expect(received.at(-1)).toEqual({ input: { id: 'evt_1', type: 'invoice.paid' } });
  });

  test('the Stripe verifier runs before the rate limit and the body limit', async () => {
    const router = app();
    const body = JSON.stringify({ id: 'evt_2', type: 'invoice.paid' });
    const large = JSON.stringify({ id: 'evt_3', type: 'x'.repeat(100) });
    const before = received.length;
    await expectRefusedSignature(await post(router, 'stripe', '/api/webhooks/stripe', large, { signed: false }));
    await expectRefusedSignature(await post(router, 'stripe', '/api/webhooks/stripe', body, { signed: false }));
    expect(received.length).toBe(before);
    // The refused requests took no token of the one a minute.
    expect((await post(router, 'stripe', '/api/webhooks/stripe', body)).status).toBe(200);
    expect((await post(router, 'stripe', '/api/webhooks/stripe', body)).status).toBe(429);
    await expectRefusedSignature(await post(router, 'stripe', '/api/webhooks/stripe', body, { signed: false }));
    expect((await post(app(), 'stripe', '/api/webhooks/stripe', large)).status).toBe(413);
  });

  test('the GitHub verifier runs before the permission check', async () => {
    const router = app();
    const body = JSON.stringify({ id: 'delivery-1', action: 'opened' });
    await expectRefusedSignature(await post(router, 'github', '/api/webhooks/github', body, { signed: false }));
    const anonymous = await post(router, 'github', '/api/webhooks/github', body);
    expect(anonymous.status).toBe(401);
    expect(await anonymous.json()).toMatchObject({ code: 'unauthorized' });
    const accepted = await post(router, 'github', '/api/webhooks/github', body, { user: 'github-app' });
    expect(accepted.status).toBe(200);
    expect(received.at(-1)).toEqual({ id: 'delivery-1', action: 'opened' });
  });

  test('the GitHub verifier runs before the service step, which checks a service credential on a webhook route too', async () => {
    const services: string[] = [];
    const router = app({
      authenticateService: async (ctx: { headers: Headers }) => {
        services.push(ctx.headers.get('service-authorization') ?? '');
        throw new HttpProblem(401, 'Invalid service credential', { code: 'service_unauthorized' });
      },
    });
    const body = JSON.stringify({ id: 'delivery-2', action: 'opened' });
    await expectRefusedSignature(await post(router, 'github', '/api/webhooks/github', body, { signed: false, user: 'github-app', service: 'Bearer forged' }));
    expect(services).toEqual([]);
    const refused = await post(router, 'github', '/api/webhooks/github', body, { user: 'github-app', service: 'Bearer forged' });
    expect(refused.status).toBe(401);
    expect(await refused.json()).toMatchObject({ code: 'service_unauthorized' });
    expect(services).toEqual(['Bearer forged']);
  });

  test("the manual route is verified before the service's handler, which reads the body", async () => {
    const body = JSON.stringify({ payload: 'ping' });
    verified.length = 0;
    const accepted = await post(app(), 'github', '/api/webhooks/github/raw', body);
    expect(accepted.status).toBe(200);
    expect(await accepted.text()).toBe(`raw ${body}`);
    expect(verified).toEqual(['github']);
    await expectRefusedSignature(await post(app(), 'github', '/api/webhooks/github/raw', body, { signed: false }));
  });

  test("the runtime's jwtBodyHashVerifier is a provider's verifier, before the body limit (D81)", async () => {
    const pair = await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, true, ['sign', 'verify']);
    const { x, y } = await crypto.subtle.exportKey('jwk', pair.publicKey);
    const stripe = jwtBodyHashVerifier({
      header: 'stripe-jwt',
      jwks: async kid => (kid === 'k1' ? { kty: 'EC', crv: 'P-256', x, y } : null),
      alg: 'ES256',
      maxAge: '5m',
      bodyHashClaim: 'request_body_sha256',
    });
    const root = new Hono();
    root.route('/', buildRouter({ ...implementations, webhookVerifiers: { ...implementations.webhookVerifiers, stripe } }, { bodyLimits: { receiveStripeEvent: 64 } }));
    root.onError(errorHandler());
    const body = JSON.stringify({ id: 'evt_9', type: 'invoice.paid' });
    const segment = (value: unknown) => Buffer.from(JSON.stringify(value)).toString('base64url');
    const claims = { iat: Math.floor(Date.now() / 1000), request_body_sha256: createHash('sha256').update(body).digest('hex') };
    const input = `${segment({ alg: 'ES256', kid: 'k1' })}.${segment(claims)}`;
    const signature = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, pair.privateKey, new TextEncoder().encode(input));
    const token = `${input}.${Buffer.from(signature).toString('base64url')}`;
    const send = (sent: string, jwt = token) =>
      root.request('/api/webhooks/stripe', { method: 'POST', headers: { 'content-type': 'application/json', 'stripe-jwt': jwt }, body: sent });

    const accepted = await send(body);
    expect(accepted.status).toBe(200);
    expect(received.at(-1)).toEqual({ input: { id: 'evt_9', type: 'invoice.paid' } });
    // Another body under the same token, and a forged token past the body limit.
    await expectRefusedSignature(await send(JSON.stringify({ id: 'evt_10', type: 'invoice.paid' })));
    await expectRefusedSignature(await send(JSON.stringify({ id: 'x'.repeat(100) }), 'forged'));
  });

  test("a webhook's input drops the keys its type does not declare and checks the ones it does (D87)", async () => {
    const router = app();
    const send = (body: unknown) =>
      router.request('/api/webhooks/plaid', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) });
    const accepted = await send({
      webhook_type: 'TRANSACTIONS',
      webhook_code: 'SYNC_UPDATES_AVAILABLE',
      item_id: 'item-1',
      environment: 'sandbox',
      Item_Id: 'another',
      error: { error_code: 'ITEM_LOGIN_REQUIRED', error_message: 'the login changed', display_message: null },
    });
    expect(accepted.status).toBe(200);
    expect((await accepted.json()).data).toEqual({ id: 'item-1', received: true });
    expect(received.at(-1)).toEqual({
      input: { webhook_type: 'TRANSACTIONS', webhook_code: 'SYNC_UPDATES_AVAILABLE', item_id: 'item-1', error: { error_code: 'ITEM_LOGIN_REQUIRED' } },
    });
    const before = received.length;
    const missing = await send({ webhook_type: 'TRANSACTIONS', webhook_code: 'SYNC_UPDATES_AVAILABLE', environment: 'sandbox' });
    expect(missing.status).toBe(400);
    expect(await missing.json()).toMatchObject({
      code: 'bad_request',
      details: { location: 'body', reason: 'validation failed' },
      errors: { item_id: [{ validator: 'required' }] },
    });
    const mistyped = await send({ webhook_type: 'TRANSACTIONS', webhook_code: 7, item_id: 'item-1', environment: 'sandbox' });
    expect(mistyped.status).toBe(400);
    expect(await mistyped.json()).toMatchObject({ details: { reason: 'validation failed' }, errors: { webhook_code: [{ validator: 'type' }] } });
    expect((await send(['item-1'])).status).toBe(400);
    expect(received.length).toBe(before);
  });

  test('a @strictJSON webhook input refuses a key its type does not declare (D87)', async () => {
    const send = (body: unknown) =>
      app().request('/api/webhooks/ledger', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) });
    const refused = await send({ id: 'ledger-1', environment: 'sandbox' });
    expect(refused.status).toBe(400);
    expect(await refused.json()).toMatchObject({
      details: { location: 'body', reason: 'unknown fields: environment' },
      errors: { environment: [{ validator: 'unknown' }] },
    });
    expect((await send({ id: 'ledger-1' })).status).toBe(200);
    expect(received.at(-1)).toEqual({ input: { id: 'ledger-1' } });
  });

  test('a route that is not a webhook runs no verifier', async () => {
    verified.length = 0;
    const response = await app().request('/api/events/evt_1');
    expect(response.status).toBe(200);
    expect((await response.json()).data).toEqual({ id: 'evt_1', received: true });
    expect(verified).toEqual([]);
  });

  test('recursively strips nested open types, arrays, maps, unions, variants, and cyclic graphs while closed nested types keep rejecting unknown keys (#666)', async () => {
    const router = app();
    const send = (body: unknown) =>
      router.request('/api/webhooks/complex', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) });

    const accepted = await send({
      id: 'cx-1',
      top_extra: 1,
      Id: 'wrong-case',
      open: { code: 'ok', Code: 'wrong-case', extra: 2 },
      strict_child: { name: 's1', inner: { code: 'in1', extra: 3 } },
      deny_child: { token: 't1', inner: { code: 'in2', extra: 4 } },
      items: [{ code: 'a', extra: 1 }, { code: 'b', Code: 'drop' }],
      strict_items: [{ name: 'si1', inner: { code: 'in3', extra: 5 } }],
      matrix: [[{ code: 'm1', extra: 1 }], [{ code: 'm2', extra: 2 }]],
      by_key: { k1: { code: 'd1', extra: 1 } },
      groups: { g1: [{ code: 'gl1', extra: 1 }] },
      disc: { kind: 'open', value: 'v1', extra: 9, detail: { code: 'dd1', extra: 10 } },
      untagged: { open_key: 'u1', extra: 11, detail: { code: 'ud1', extra: 12 } },
      variant_mode: 'open',
      variant_data: { code: 'vo1', extra: 13 },
      tree: { label: 'root', extra: 1, next: { label: 'child', extra: 2 }, children: [{ label: 'leaf', extra: 3 }] },
      cycle: { a: 'a1', extra: 1, b: { b: 'b1', extra: 2, a: { a: 'a2', extra: 3 } } },
    });
    expect(accepted.status).toBe(200);
    expect(received.at(-1)).toEqual({
      input: {
        id: 'cx-1',
        open: { code: 'ok' },
        strict_child: { name: 's1', inner: { code: 'in1' } },
        deny_child: { token: 't1', inner: { code: 'in2' } },
        items: [{ code: 'a' }, { code: 'b' }],
        strict_items: [{ name: 'si1', inner: { code: 'in3' } }],
        matrix: [[{ code: 'm1' }], [{ code: 'm2' }]],
        by_key: { k1: { code: 'd1' } },
        groups: { g1: [{ code: 'gl1' }] },
        disc: { kind: 'open', value: 'v1', detail: { code: 'dd1' } },
        untagged: { open_key: 'u1', detail: { code: 'ud1' } },
        variant_mode: 'open',
        variant_data: { code: 'vo1' },
        tree: { label: 'root', next: { label: 'child' }, children: [{ label: 'leaf' }] },
        cycle: { a: 'a1', b: { b: 'b1', a: { a: 'a2' } } },
      },
    });

    const refusedCases: Array<[string, unknown]> = [
      ['strict child unknown', { id: 'r1', strict_child: { name: 's', bogus: 1 } }],
      ['strict child case mismatch', { id: 'r2', strict_child: { Name: 's' } }],
      ['deny child unknown', { id: 'r3', deny_child: { token: 't', bogus: 1 } }],
      ['deny child case mismatch', { id: 'r4', deny_child: { Token: 't' } }],
      ['strict array element unknown', { id: 'r5', strict_items: [{ name: 's', bogus: 1 }] }],
      ['disc strict unknown', { id: 'r6', disc: { kind: 'strict', strict_val: 'v', bogus: 1 } }],
      ['disc deny unknown', { id: 'r7', disc: { kind: 'deny', deny_val: 'v', bogus: 1 } }],
      ['untagged strict unknown', { id: 'r8', untagged: { strict_key: 's', bogus: 1 } }],
      ['untagged deny unknown', { id: 'r9', untagged: { deny_key: 'd', bogus: 1 } }],
      ['variant strict unknown', { id: 'r10', variant_mode: 'strict', variant_data: { name: 's', bogus: 1 } }],
      ['variant deny unknown', { id: 'r11', variant_mode: 'deny', variant_data: { token: 't', bogus: 1 } }],
    ];
    for (const [label, body] of refusedCases) {
      const response = await send(body);
      expect(response.status, label).toBe(400);
    }

    const validClosed: unknown[] = [
      { id: 'ok1', disc: { kind: 'strict', strict_val: 'v' } },
      { id: 'ok2', disc: { kind: 'deny', deny_val: 'v' } },
      { id: 'ok3', untagged: { strict_key: 's' } },
      { id: 'ok4', untagged: { deny_key: 'd' } },
      { id: 'ok5', variant_mode: 'strict', variant_data: { name: 's', inner: { code: 'c', extra: 1 } } },
      { id: 'ok6', variant_mode: 'deny', variant_data: { token: 't', inner: { code: 'c', extra: 1 } } },
    ];
    for (const body of validClosed) {
      const response = await send(body);
      expect(response.status).toBe(200);
    }
  });

  test('@allowUnknownFields on a non-webhook route stays scoped to its own type (D87)', async () => {
    const response = await app().request('/api/events/lenient', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ id: 'evt_lenient', top_extra: 1, detail: { code: 'c1', future: true } }),
    });
    expect(response.status).toBe(200);
    // Top-level unknown key on the @allowUnknownFields input is dropped, while
    // nested plain OpenDetail (not @allowUnknownFields) is untouched on a
    // non-webhook route.
    expect(received.at(-1)).toEqual({
      input: { id: 'evt_lenient', detail: { code: 'c1', future: true } },
    });
  });
});
