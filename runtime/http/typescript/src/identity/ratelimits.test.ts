import { afterEach, describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { mountManualOperation } from '../hono';
import {
  IdentityService,
  REGISTER_RATE_LIMIT,
  identityHandler,
  identityOperationSpec,
  identityRateLimit,
  mountIdentityOperations,
  parseIdentityConfig,
  relaxesRateLimits,
} from './index';
import { at, databaseKinds, type TestDatabase } from './fixture.testing';

/*
The identity config's rateLimits (#1039) through the router's pipeline, as
a generated router mounts an identity route: mountManualOperation over the
operation's table entry and identityHandler. The default keeps register at
5 a minute a client; enabled false turns the session routes' limits off;
perMinute raises each to at least that many. identity_parity.json's config
and rateLimits sections hold the member's reading and the limit a route
runs with to the Go and Rust runtimes'.
*/

const TEST_CONFIG = { password: { argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 } } };
const PASSWORD = 'a long password';
const sqlite = databaseKinds.find(kind => kind.name === 'bun:sqlite')!;

const open: TestDatabase[] = [];
afterEach(async () => {
  while (open.length > 0) await open.pop()!.close();
});

/** An app over a fresh database whose service runs with rateLimits, and a register of the nth user that answers its status. */
async function app(rateLimits: unknown, mount: 'operations' | 'generated' = 'operations') {
  const db = await sqlite.open();
  open.push(db);
  const service = new IdentityService({ store: db.store(), config: { ...TEST_CONFIG, ...(rateLimits === undefined ? {} : { rateLimits }) }, now: () => at() });
  const hono = new Hono();
  // One clock reading, so no token comes back between two requests.
  const runtime = { rateLimit: { now: () => 0 } };
  if (mount === 'operations') {
    mountIdentityOperations(hono, service, { sessions: { register: true } }, runtime);
  } else {
    // As a generated router mounts it: the table's entry, the handler, and
    // no override of the limit.
    const spec = identityOperationSpec(service, { operation: 'register', method: 'POST', path: '/auth/register' });
    mountManualOperation(hono, spec, identityHandler(service, 'register'), runtime, { rateLimitPerMinute: undefined });
  }
  let n = 0;
  const register = async (): Promise<number> => {
    const response = await hono.request('http://api.example.com/auth/register', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ login: `user${n++}@example.com`, password: PASSWORD }),
    });
    return response.status;
  };
  const registers = async (count: number): Promise<number[]> => {
    const statuses: number[] = [];
    for (let i = 0; i < count; i++) statuses.push(await register());
    return statuses;
  };
  return { service, registers };
}

const ok = (count: number) => Array<number>(count).fill(200);

describe("the identity config's rateLimits", () => {
  for (const mount of ['operations', 'generated'] as const) {
    describe(`mounted as ${mount}`, () => {
      test('by default register allows a client 5 a minute', async () => {
        const { registers } = await app(undefined, mount);
        expect(await registers(REGISTER_RATE_LIMIT + 1)).toEqual([...ok(REGISTER_RATE_LIMIT), 429]);
      });

      test('enabled false turns the limit off', async () => {
        const { registers } = await app({ enabled: false }, mount);
        expect(await registers(REGISTER_RATE_LIMIT * 4)).toEqual(ok(REGISTER_RATE_LIMIT * 4));
      });

      test('perMinute raises the limit to it', async () => {
        const { registers } = await app({ perMinute: 8 }, mount);
        expect(await registers(9)).toEqual([...ok(8), 429]);
      });

      test('perMinute below the limit leaves it', async () => {
        const { registers } = await app({ perMinute: 2 }, mount);
        expect(await registers(REGISTER_RATE_LIMIT + 1)).toEqual([...ok(REGISTER_RATE_LIMIT), 429]);
      });
    });
  }

  test('a handler states its limit from the config, and one of a route with no limit is not asked', async () => {
    const { service } = await app({ perMinute: 600 });
    expect(identityHandler(service, 'register')!.rateLimitPerMinute!(REGISTER_RATE_LIMIT)).toBe(600);
    expect(identityHandler(service, 'me')!.rateLimitPerMinute!(0)).toBe(0);
  });

  test('the member is read with its defaults, and refused when it turns off what it raises', () => {
    const plain = parseIdentityConfig({});
    expect(plain.rateLimits).toEqual({ enabled: true, perMinute: 0 });
    expect(relaxesRateLimits(plain)).toBe(false);
    expect(identityRateLimit(plain, REGISTER_RATE_LIMIT)).toBe(REGISTER_RATE_LIMIT);
    expect(relaxesRateLimits(parseIdentityConfig({ rateLimits: { enabled: false } }))).toBe(true);
    expect(relaxesRateLimits(parseIdentityConfig({ rateLimits: { perMinute: 1 } }))).toBe(true);
    expect(() => parseIdentityConfig({ rateLimits: { enabled: false, perMinute: 600 } })).toThrow(/set one of them/);
    expect(() => parseIdentityConfig({ rateLimits: 'off' })).toThrow(/rateLimits must be a JSON object/);
  });
});
