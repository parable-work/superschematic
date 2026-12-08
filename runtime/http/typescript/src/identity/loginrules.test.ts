import { afterEach, describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { HttpProblem } from '../problem';
import { IdentityService, IdentityDescriptorError, hashPassword, mountIdentityRoutes, parseIdentityDescriptor } from './index';
import { at, databaseKinds, descriptorJSON, descriptorWith, type TestDatabase } from './fixture.testing';

/*
The login field's Validate rules (#1035) end to end, on each database the
store tests run on: register and a login change are held to the
descriptor's user.loginRules, the scalar's parse of the login is what they
check, and a login a store only looks up is not held to them. The rules'
own answers are identity_parity.json's loginRules, which parity.test.ts
runs.
*/

const TEST_CONFIG = { password: { argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 } }, trustedOrigins: ['https://app.example.com'] };
const PASSWORD = 'a long password';

/** The fixture's descriptor with a login pattern that admits one domain. */
const ONE_DOMAIN = descriptorWith(d => {
  d.user.loginRules = { pattern: '@example\\.com$', patternJavaScript: { source: '@example\\.com$', flags: 'u' } };
});

const open: TestDatabase[] = [];
afterEach(async () => {
  while (open.length > 0) await open.pop()!.close();
});

interface Reply {
  status: number;
  body: Record<string, any>;
}

function harness(db: TestDatabase, descriptor: string) {
  const store = db.store(descriptor);
  const service = new IdentityService({ store, config: TEST_CONFIG, now: () => at() });
  const app = new Hono();
  mountIdentityRoutes(app, service, { sessions: { register: true } });
  const post = async (path: string, body: unknown): Promise<Reply> => {
    const response = await app.request(`http://api.example.com${path}`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify(body),
    });
    const text = await response.text();
    return { status: response.status, body: text === '' ? {} : JSON.parse(text) };
  };
  return { store, service, post };
}

for (const kind of databaseKinds) {
  describe(`the login's Validate rules on ${kind.name}`, () => {
    const newDatabase = async () => {
      const db = await kind.open();
      open.push(db);
      return db;
    };

    test('register refuses a login the pattern does not match, and writes no user', async () => {
      const db = await newDatabase();
      const h = harness(db, ONE_DOMAIN);
      const refused = await h.post('/auth/register', { login: 'eve@elsewhere.test', password: PASSWORD });
      expect(refused.status).toBe(400);
      expect(refused.body.errors.login).toEqual([{ validator: 'parse', message: 'the login does not match the pattern its schema declares' }]);
      expect(await h.store.listUsers()).toEqual([]);
    });

    test('register takes a login the pattern matches, checked as the scalar parses it', async () => {
      const db = await newDatabase();
      const h = harness(db, ONE_DOMAIN);
      const taken = await h.post('/auth/register', { login: '  Ada@Example.COM ', password: PASSWORD });
      expect(taken.status).toBe(200);
      expect(taken.body.data.user.login).toBe('ada@example.com');
    });

    test('a login change is held to the rules', async () => {
      const db = await newDatabase();
      const h = harness(db, ONE_DOMAIN);
      const user = await h.store.createUser({ login: 'ada@example.com', name: '', passwordHash: 'x', at: at() });
      const refused = await h.service.changeLogin(user.id, 'ada@elsewhere.test').then(
        () => undefined,
        (error: unknown) => error
      );
      expect(refused).toBeInstanceOf(HttpProblem);
      expect((refused as HttpProblem).status).toBe(400);
      expect((await h.store.listUsers()).map(u => u.login)).toEqual(['ada@example.com']);
      expect((await h.service.changeLogin(user.id, 'lovelace@example.com')).login).toBe('lovelace@example.com');
    });

    test('a user whose login an earlier schema took still signs in', async () => {
      const db = await newDatabase();
      const params = TEST_CONFIG.password.argon2;
      await db.store(descriptorJSON).createUser({ login: 'old@elsewhere.test', name: '', passwordHash: await hashPassword(PASSWORD, params), at: at() });
      const h = harness(db, ONE_DOMAIN);
      const signedIn = await h.post('/auth/login', { login: 'old@elsewhere.test', password: PASSWORD });
      expect(signedIn.status).toBe(200);
    });

    test('without rules every login the scalar parses registers', async () => {
      const db = await newDatabase();
      const h = harness(db, descriptorJSON);
      expect((await h.post('/auth/register', { login: 'eve@elsewhere.test', password: PASSWORD })).status).toBe(200);
    });
  });
}

describe('a descriptor with login rules', () => {
  const refused = (rules: unknown) => () => parseIdentityDescriptor(descriptorWith(d => void (d.user.loginRules = rules)));

  test('is read with them', () => {
    expect(parseIdentityDescriptor(ONE_DOMAIN).user.loginRules?.pattern).toBe('@example\\.com$');
    expect(parseIdentityDescriptor(descriptorJSON).user.loginRules).toBeUndefined();
  });

  test('is refused for a pattern this runtime cannot compile', () => {
    expect(refused({ pattern: '^a$' })).toThrow(IdentityDescriptorError);
    expect(refused({ patternJavaScript: { source: '^a$', flags: 'u' } })).toThrow(/present together/);
    expect(refused({ pattern: '(', patternJavaScript: { source: '(', flags: 'u' } })).toThrow(IdentityDescriptorError);
    expect(refused({ pattern: '^a$', patternJavaScript: { source: '^a$', flags: 'gu' } })).toThrow(/flags/);
  });

  test('is refused for a member or a length it does not know', () => {
    expect(refused({ minLength: -1 })).toThrow(/whole number/);
    expect(refused({ maxLength: 1.5 })).toThrow(/whole number/);
    expect(refused({ minLength: 5, maxLength: 4 })).toThrow(/above maxLength/);
    expect(refused({ format: 'email' })).toThrow(/unknown member user\.loginRules\.format/);
    expect(refused('@example.com')).toThrow(/must be an object/);
  });
});
