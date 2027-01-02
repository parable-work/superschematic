import { describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { createLogger } from './logger';
import { wakeRunId } from './queue-wake';
import { serviceAuthenticator } from './serviceauth';
import { loadBucket, loadCallers, loadDatabase, loadService } from './stackconfig';
import { WORKER_INSTANCES_VARIABLE, WORKER_SELF_WAKE_VARIABLE, type Firing, type WorkerQueue } from './worker';
import {
  WorkersBindingError,
  binding,
  fanOutFiring,
  fanOutRunId,
  loadSecrets,
  perIsolate,
  requestIP,
  runDrainFiring,
  scheduleSelfWake,
  serviceFetch,
  stackEnvOf,
  stackEnvWithSecrets,
  workerdServiceCredential,
  workerdServiceKeys,
  type WorkersEnv,
} from './workers';

/*
The Workers entry's half of the runtime (D64, section 18.5): a Worker's env
read as the config loaders read a process's, its bindings taken by the
names the config gives, its secrets awaited once per isolate, the client's
address from CF-Connecting-IP, and values built once per isolate.
*/

const d1 = { prepare() {}, batch() {}, exec() {} };
const r2 = { put() {}, get() {}, head() {}, delete() {}, list() {} };

function env(extra: Record<string, unknown> = {}): WorkersEnv {
  return {
    SHOP_DB_DATABASE_D1_BINDING: 'SHOP_DB_DATABASE',
    SHOP_DB_DATABASE_D1_DATABASE: '1c3e5a7b-9d2f-4b6a-8c0e-2f4a6b8c0d1e',
    SHOP_DB_DATABASE: d1,
    SHOP_MEDIA_BUCKET_NAME: 'shop-stack-shop-media',
    SHOP_MEDIA_BUCKET_BINDING: 'SHOP_MEDIA_BUCKET',
    SHOP_MEDIA_BUCKET: r2,
    SHOP_API_SERVICE_URL: 'https://shop-api',
    SHOP_API_SERVICE_BINDING_NAME: 'SHOP_API_SERVICE',
    SHOP_API_SERVICE_BINDING_WORKER: 'shop-api',
    SHOP_API_SERVICE: { fetch: async (input: RequestInfo | URL) => new Response(`bound ${new Request(input).url}`) },
    ...extra,
  };
}

describe('stackEnvOf', () => {
  test('keeps the string bindings the config loaders read', () => {
    const vars = stackEnvOf(env({ RETRIES: '3', FLAG: true, NOTHING: undefined }));
    expect(vars.RETRIES).toBe('3');
    expect('SHOP_DB_DATABASE' in vars).toBe(false);
    expect('FLAG' in vars).toBe(false);
    expect(loadDatabase('SHOP_DB_DATABASE', vars)).toEqual({ d1: { binding: 'SHOP_DB_DATABASE', database: '1c3e5a7b-9d2f-4b6a-8c0e-2f4a6b8c0d1e' } });
    expect(loadBucket('SHOP_MEDIA_BUCKET', vars)).toEqual({ name: 'shop-stack-shop-media', binding: 'SHOP_MEDIA_BUCKET' });
    expect(loadService('SHOP_API_SERVICE', vars)).toEqual({ url: 'https://shop-api', binding: { name: 'SHOP_API_SERVICE', worker: 'shop-api' } });
  });
});

describe('binding', () => {
  test('takes each binding by the name its config gives', async () => {
    const e = env();
    expect(binding(e, 'SHOP_DB_DATABASE', 'd1')).toBe(d1 as never);
    expect(binding(e, 'SHOP_MEDIA_BUCKET', 'r2')).toBe(r2 as never);
    const call = serviceFetch(binding(e, 'SHOP_API_SERVICE', 'service'));
    expect(await (await call('https://shop-api/api/products')).text()).toBe('bound https://shop-api/api/products');
  });

  test('refuses one that is missing or of another kind, naming it', () => {
    expect(() => binding(env(), 'SHOP_DB_DATABASE', 'r2')).toThrow("the Worker's binding SHOP_DB_DATABASE is not an R2 bucket");
    expect(() => binding(env(), 'SHOP_DB_DATABASE_D1_BINDING', 'd1')).toThrow('is not a D1 database');
    expect(() => binding(env(), 'ORDERS_DB', 'd1')).toThrow('the Worker has no binding ORDERS_DB, which its config names as a D1 database');
    expect(() => binding(env(), 'SHOP_API_SERVICE', 'secret')).toThrow(WorkersBindingError);
  });
});

describe('the service keys of a self-hosted workerd bundle', () => {
  /** What stack/workerdconfig ships, as each bundle runs it. */
  type Keys = { default: { fetch(request: Request, env: unknown, ctx: { props?: { signs?: string } }): Promise<Response> } };
  const endpoint = loadService('SHOP_API_SERVICE', stackEnvOf(env()));

  /** The WORKERD_SERVICE_KEYS binding of a server that signs as signs, or that only verifies. */
  async function keysOf(signs?: string) {
    const deployed = (await import('../../../../stack/workerdconfig/service-keys.js')) as unknown as Keys;
    const asked: string[] = [];
    const fetch = (input: RequestInfo | URL, init?: RequestInit) => {
      const request = new Request(input, init);
      asked.push(`${request.method} ${new URL(request.url).pathname}`);
      return deployed.default.fetch(request, {}, signs === undefined ? {} : { props: { signs } });
    };
    return { asked, fetch };
  }

  /** shop-api's callers field, over one caller in the bundle, as the workerd target binds it. */
  const callers = loadCallers('SHOP_API_CALLERS', {
    SHOP_API_CALLERS_ISSUERS: '1',
    SHOP_API_CALLERS_ISSUERS_0_ISSUER: 'web-api',
    SHOP_API_CALLERS_ISSUERS_0_AUDIENCE: 'shop-api',
    SHOP_API_CALLERS_ISSUERS_0_ALGORITHMS: 'EdDSA',
    SHOP_API_CALLERS_ISSUERS_0_JWKS_URL: 'http://service-keys.workerd.internal/keys/web-api',
    SHOP_API_CALLERS_ISSUERS_0_MAX_LIFETIME_SECONDS: '300',
    SHOP_API_CALLERS_ISSUERS_0_CALLERS: '1',
    SHOP_API_CALLERS_ISSUERS_0_CALLERS_0_SUBJECT: 'web-api',
    SHOP_API_CALLERS_ISSUERS_0_CALLERS_0_DEPLOYABLE: 'web-api',
    SHOP_API_CALLERS_ISSUERS_0_CALLERS_0_SERVES: 'web-api',
  });
  const requestWith = (token: string) => ({ headers: new Headers({ 'service-authorization': `Bearer ${token}` }) }) as never;

  test('sign a call the callee verifies, and are asked once for each', async () => {
    const signer = await keysOf('web-api');
    const reader = await keysOf();
    const credential = workerdServiceCredential(env({ WORKERD_SERVICE_KEYS: signer }), 'web-api', endpoint)!;
    const verify = serviceAuthenticator(callers, workerdServiceKeys(env({ WORKERD_SERVICE_KEYS: reader })));

    expect(credential.headers).toEqual(['Service-Authorization']);
    const token = await credential.token(false);
    expect(await credential.token(false)).toBe(token);
    for (let i = 0; i < 2; i++) expect(await verify(requestWith(token))).toEqual({ deployable: 'web-api', serves: ['web-api'], subject: 'web-api' });
    expect(signer.asked).toEqual(['POST /token']);
    expect(reader.asked).toEqual(['GET /keys/web-api']);

    // A 401 asks for another, which the same key signs.
    const fresh = await credential.token(true);
    expect(fresh).not.toBe(token);
    expect((await verify(requestWith(fresh)))?.deployable).toBe('web-api');
  });

  test('sign as no one but the server the binding names', async () => {
    for (const signs of ['shop-api', undefined]) {
      const forged = workerdServiceCredential(env({ WORKERD_SERVICE_KEYS: await keysOf(signs) }), 'web-api', endpoint)!;
      await expect(forged.token(false)).rejects.toThrow("the bundle's service keys answered 403 for a token of web-api");
    }
  });

  test('are no credential for another audience, or another caller', async () => {
    const verify = serviceAuthenticator(callers, workerdServiceKeys(env({ WORKERD_SERVICE_KEYS: await keysOf() })));
    const signed = async (caller: string, worker: string) =>
      workerdServiceCredential(env({ WORKERD_SERVICE_KEYS: await keysOf(caller) }), caller, { url: 'http://any', binding: { name: 'ANY', worker } })!.token(false);
    await expect(verify(requestWith(await signed('web-api', 'orders-api')))).rejects.toMatchObject({ status: 401 });
    await expect(verify(requestWith(await signed('orders-api', 'shop-api')))).rejects.toMatchObject({ status: 401 });
  });

  test('change nothing on a Worker that has no binding of them', async () => {
    expect(workerdServiceCredential(env(), 'web-api', endpoint)).toBeUndefined();
    // The bundle's URL is never fetched: only its binding answers it.
    await expect(workerdServiceKeys(env()).fetchKeys!('http://service-keys.workerd.internal/keys/web-api')).rejects.toThrow(
      'the Worker has no binding WORKERD_SERVICE_KEYS'
    );
    const server = Bun.serve({ port: 0, hostname: '127.0.0.1', fetch: request => Response.json({ keys: [], as: request.headers.get('authorization') }) });
    try {
      const url = `http://127.0.0.1:${server.port}/keys`;
      expect(await workerdServiceKeys(env()).fetchKeys!(url, 'a-bearer')).toEqual({ keys: [], as: 'Bearer a-bearer' });
    } finally {
      await server.stop(true);
    }
  });
});

describe('loadSecrets', () => {
  test('awaits each secret once per isolate', async () => {
    let reads = 0;
    const e = env({ STRIPE_KEY: { get: async () => `sk_${++reads}` } });
    expect(await loadSecrets(e, ['STRIPE_KEY'])).toEqual({ STRIPE_KEY: 'sk_1' });
    expect(await loadSecrets(e, ['STRIPE_KEY'])).toEqual({ STRIPE_KEY: 'sk_1' });
    const vars = await stackEnvWithSecrets(e, ['STRIPE_KEY']);
    expect(vars.STRIPE_KEY).toBe('sk_1');
    expect(vars.SHOP_API_SERVICE_URL).toBe('https://shop-api');
    expect(reads).toBe(1);
    // Another isolate's env reads its own.
    expect(await loadSecrets(env({ STRIPE_KEY: { get: async () => 'other' } }), ['STRIPE_KEY'])).toEqual({ STRIPE_KEY: 'other' });
  });

  test('reads a secret again after its get fails', async () => {
    let reads = 0;
    const e = env({
      STRIPE_KEY: {
        get: async () => {
          if (++reads === 1) throw new Error('the store is unavailable');
          return 'sk_live';
        },
      },
    });
    await expect(loadSecrets(e, ['STRIPE_KEY'])).rejects.toThrow('the Secrets Store secret STRIPE_KEY: the store is unavailable');
    expect(await loadSecrets(e, ['STRIPE_KEY'])).toEqual({ STRIPE_KEY: 'sk_live' });
    await expect(loadSecrets(e, ['MISSING'])).rejects.toThrow('the Worker has no binding MISSING');
    // An optional secret the environment binds no secret for is left out
    // (#702); a required one is still refused.
    expect(await loadSecrets(e, ['STRIPE_KEY', 'VAULT_TOKEN'], ['VAULT_TOKEN'])).toEqual({ STRIPE_KEY: 'sk_live' });
    expect(await stackEnvWithSecrets(e, ['STRIPE_KEY', 'VAULT_TOKEN'], ['VAULT_TOKEN'])).not.toHaveProperty('VAULT_TOKEN');
    await expect(loadSecrets(e, ['VAULT_TOKEN'], [])).rejects.toThrow('the Worker has no binding VAULT_TOKEN');
  });
});

describe('requestIP', () => {
  test("reads the client's address from CF-Connecting-IP, which the Hono adapter takes as Bun's", async () => {
    expect(requestIP(new Request('https://w', { headers: { 'CF-Connecting-IP': ' 203.0.113.7 ' } }))).toEqual({ address: '203.0.113.7' });
    expect(requestIP(new Request('https://w'))).toBeNull();
    const app = new Hono<{ Bindings: { requestIP: typeof requestIP } }>();
    app.get('/ip', c => c.text(c.env.requestIP(c.req.raw)?.address ?? 'none'));
    const response = await app.fetch(new Request('https://w/ip', { headers: { 'CF-Connecting-IP': '2001:db8::1' } }), { requestIP });
    expect(await response.text()).toBe('2001:db8::1');
  });
});

describe('perIsolate', () => {
  test('builds once, shares a build in flight, and builds again after a failure', async () => {
    let builds = 0;
    const deps = perIsolate(async () => {
      builds++;
      if (builds === 1) throw new Error('the secret store is unavailable');
      return { builds };
    });
    await expect(deps()).rejects.toThrow('the secret store is unavailable');
    const [a, b] = await Promise.all([deps(), deps()]);
    expect(a).toBe(b);
    expect(await deps()).toBe(a);
    expect(builds).toBe(2);
  });
});

describe('scheduleSelfWake', () => {
  function relay(failWith?: string) {
    const runs: { id: string; dueAt: number }[] = [];
    return {
      runs,
      create: async (options: { id: string; params: { dueAt: number } }) => {
        if (failWith) throw new Error(failWith);
        runs.push({ id: options.id, dueAt: options.params.dueAt });
        return {};
      },
    };
  }

  test('runDrainFiring drains a slow cron, caps the next wake and leaves a short cron and a Workflow polling', async () => {
    const self = relay();
    const env = { [WORKER_SELF_WAKE_VARIABLE]: 'SELF', SELF: self };
    const queue: WorkerQueue = {
      name: 'work',
      leaseSeconds: 30,
      claim: async () => [],
      extend: async () => {},
      complete: async () => {},
      fail: async () => false,
      release: async () => {},
      slot: async () => { throw new Error('a firing must not take a slot'); },
      nextDue: async () => 15,
    };
    const options = { windowMs: 100, concurrency: 1, graceMs: 100, tickSeconds: 90, isWake: false };
    const dueAt = Date.now() + 30_000;
    const firing = await runDrainFiring(env, [queue], { ...options, dueAt });
    expect(firing.nextDueMs).toBe(15_000);
    expect(self.runs[0]?.dueAt).toBe(Math.ceil(dueAt / 1000) * 1000 + 1000);
    // Neither of these reaches idle before its short claim window ends.
    expect((await runDrainFiring(env, [queue], { ...options, tickSeconds: 60 })).nextDueMs).toBeUndefined();
    expect((await runDrainFiring(env, [queue], { ...options, isWake: true })).nextDueMs).toBeUndefined();
    expect(self.runs).toHaveLength(1);
  });

  function makeLogger() {
    const lines: Record<string, unknown>[] = [];
    return { lines, logger: createLogger({}, { write: line => lines.push(JSON.parse(line)) }) };
  }

  test('schedules continuation when backlog remains after making progress, and avoids colliding with currentDueAt', async () => {
    const r = relay();
    const e: WorkersEnv = { [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF', WAKE_SELF: r };
    const firing: Firing = {
      queues: [{ name: 'Orders', run: { handled: 5, failed: 0, released: 0, backlog: true } }],
      backlog: ['Orders'],
    };
    const futureCurrentDueAt = Date.now() + 60_000;
    await scheduleSelfWake(e, firing, 900_000, undefined, futureCurrentDueAt);
    expect(r.runs).toHaveLength(1);
    expect(r.runs[0]!.id).not.toBe(wakeRunId(futureCurrentDueAt));
    expect(r.runs[0]!.dueAt).toBeGreaterThanOrEqual(Math.ceil(futureCurrentDueAt / 1000) * 1000 + 1_000);
  });

  test('does not spin when backlog occurred with zero handled and zero failed (all handlers timed out and released)', async () => {
    const r = relay();
    const e: WorkersEnv = { [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF', WAKE_SELF: r };
    const firing: Firing = {
      queues: [{ name: 'Orders', run: { handled: 0, failed: 0, released: 2, backlog: true } }],
      backlog: ['Orders'],
    };
    await scheduleSelfWake(e, firing, 900_000);
    expect(r.runs).toEqual([]);
  });

  test('schedules wake for nextDueMs within tickMs and skips when beyond tickMs or empty', async () => {
    const r = relay();
    const e: WorkersEnv = { [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF', WAKE_SELF: r };
    const empty: Firing = { queues: [{ name: 'Orders', run: { handled: 0, failed: 0, released: 0, backlog: false } }], backlog: [] };
    await scheduleSelfWake(e, empty, 900_000);
    expect(r.runs).toEqual([]);

    const far: Firing = { ...empty, nextDueMs: 901_000 };
    await scheduleSelfWake(e, far, 900_000);
    expect(r.runs).toEqual([]);

    const before = Date.now();
    const soon: Firing = { ...empty, nextDueMs: 30_000 };
    await scheduleSelfWake(e, soon, 900_000);
    expect(r.runs).toHaveLength(1);
    expect(r.runs[0]!.dueAt).toBeGreaterThanOrEqual(before + 30_000);
    expect(r.runs[0]!.dueAt).toBeLessThanOrEqual(Date.now() + 30_000);
  });

  test('silently ignores already_exists, warns on other errors or missing binding, and does nothing without WORKER_SELF_WAKE', async () => {
    const { lines, logger } = makeLogger();
    const firing: Firing = {
      queues: [{ name: 'Orders', run: { handled: 1, failed: 0, released: 0, backlog: true } }],
      backlog: ['Orders'],
    };

    await scheduleSelfWake({}, firing, 900_000, logger);
    expect(lines).toEqual([]);

    await scheduleSelfWake({ [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF', WAKE_SELF: relay('instance.already_exists') }, firing, 900_000, logger);
    expect(lines).toEqual([]);

    await scheduleSelfWake({ [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF' }, firing, 900_000, logger);
    expect(lines.at(-1)?.msg).toBe('self-wake skipped: drainer holds no self-wake binding');

    await scheduleSelfWake({ [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF', WAKE_SELF: relay('network down') }, firing, 900_000, logger);
    expect(lines.at(-1)?.msg).toBe('self-wake failed: the fallback cron finds the message');
  });
});

describe('fanOutFiring (#670)', () => {
  function relay(fail?: (id: string) => string | undefined) {
    const runs: { id: string; dueAt: number }[] = [];
    return {
      runs,
      create: async (options: { id: string; params: { dueAt: number } }) => {
        const failWith = fail?.(options.id);
        if (failWith) throw new Error(failWith);
        runs.push({ id: options.id, dueAt: options.params.dueAt });
        return {};
      },
    };
  }

  function makeLogger() {
    const lines: Record<string, unknown>[] = [];
    return { lines, logger: createLogger({}, { write: line => lines.push(JSON.parse(line)) }) };
  }

  const scheduledTime = Date.UTC(2026, 11, 5, 12, 34, 0);

  test("starts one run of the worker's Workflow per instance past the firing's own, due at the firing", async () => {
    const r = relay();
    const e: WorkersEnv = { [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF', [WORKER_INSTANCES_VARIABLE]: '3', WAKE_SELF: r };
    expect(await fanOutFiring(e, 3, scheduledTime)).toBe(2);
    expect([...r.runs].sort((a, b) => a.id.localeCompare(b.id))).toEqual([
      { id: fanOutRunId(scheduledTime, 1), dueAt: scheduledTime },
      { id: fanOutRunId(scheduledTime, 2), dueAt: scheduledTime },
    ]);
    expect(fanOutRunId(scheduledTime, 1)).toBe(`firing-${scheduledTime / 1000}-1`);
    expect(fanOutRunId(scheduledTime, 1)).not.toBe(wakeRunId(scheduledTime));
  });

  test('one instance starts nothing and needs no relay', async () => {
    const { lines, logger } = makeLogger();
    expect(await fanOutFiring({}, 1, scheduledTime, logger)).toBe(0);
    expect(lines).toEqual([]);
  });

  test("a retried firing's existing runs are not counted or warned of, and other failures and a missing relay are warned of without throwing", async () => {
    const { lines, logger } = makeLogger();
    const retried = relay(id => (id.endsWith('-1') ? 'instance.already_exists' : undefined));
    expect(await fanOutFiring({ [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF', WAKE_SELF: retried }, 3, scheduledTime, logger)).toBe(1);
    expect(lines).toEqual([]);

    const down = relay(() => 'network down');
    expect(await fanOutFiring({ [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF', WAKE_SELF: down }, 2, scheduledTime, logger)).toBe(0);
    expect(lines.at(-1)?.msg).toBe('fan-out run failed: this firing runs one claim loop fewer');

    expect(await fanOutFiring({ [WORKER_SELF_WAKE_VARIABLE]: 'WAKE_SELF' }, 2, scheduledTime, logger)).toBe(0);
    expect(lines.at(-1)?.msg).toBe('fan-out skipped: the drainer holds no self-wake binding, so this firing runs one claim loop');
  });
});
