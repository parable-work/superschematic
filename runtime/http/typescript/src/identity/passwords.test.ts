import { afterEach, describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { passwordReset } from '../notify';
import { HttpProblem } from '../problem';
import {
  IdentityService,
  hashPassword,
  identityHandler,
  identityRoutes,
  mountIdentityRoutes,
  mountOAuthRoutes,
  type IdentityPrincipal,
  type IdentityServiceOptions,
  type SqlIdentityStore,
} from './index';
import { at, databaseKinds, descriptorWith, sqliteDDL, type TestDatabase } from './fixture.testing';

/*
issueSession, which starts a session for a person the server verified
itself, and a service without passwords (@userSessions({ passwords: false
})), which checks and stores none, on each database the store tests run on.
The two services of a harness share one database, as two APIs over one
authDb do, so a user's stored password is there for the one without to
refuse. passwords_test.go and identity_passwords.rs hold the other runtimes
to the same.
*/

const CONFIG = { cookie: { secure: false }, password: { argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 } } };
const PASSWORD = 'correct horse battery';
const NO_PASSWORDS = 'This API takes no passwords';
const UNKNOWN_USER = '1aB2cD3eF4gH5iJ6kL7mN8';

interface Reply {
  status: number;
  body: any;
  text: string;
  cookies: string[];
}

interface Harness {
  store: SqlIdentityStore;
  /** The service that takes passwords. */
  withPasswords: IdentityService;
  /** The service that takes none, over the same database. */
  without: IdentityService;
  adminId: string;
  memberId: string;
  /** A request to the API without passwords. */
  send(method: string, path: string, body?: unknown, token?: string): Promise<Reply>;
}

const open: TestDatabase[] = [];
afterEach(async () => {
  while (open.length > 0) await open.pop()!.close();
});

async function harness(kind: (typeof databaseKinds)[number], options: Partial<IdentityServiceOptions> = {}): Promise<Harness> {
  const db = await kind.open();
  open.push(db);
  const store = db.store();
  const now = at();
  const withPasswords = new IdentityService({ store, config: CONFIG, now: () => now });
  const without = new IdentityService({ store, config: CONFIG, now: () => now, passwords: false, ...options });
  const app = new Hono();
  mountIdentityRoutes(app, without, { sessions: { register: true }, administration: {} });
  if (without.oauth) mountOAuthRoutes(app, without);
  const passwordHash = await hashPassword(PASSWORD, withPasswords.config.password.argon2);
  const admin = await store.createUser({ login: 'admin@example.com', name: 'Admin', passwordHash, at: now });
  const member = await store.createUser({ login: 'member@example.com', name: 'Member', passwordHash, at: now });
  const role = await store.createRole('admin', ['identity']);
  await store.grantRole(admin.id, role.id, now);
  return {
    store,
    withPasswords,
    without,
    adminId: admin.id,
    memberId: member.id,
    async send(method, path, body, token) {
      const headers = new Headers();
      if (body !== undefined) headers.set('content-type', 'application/json');
      if (token !== undefined) headers.set('authorization', `Bearer ${token}`);
      const response = await app.request(`http://api.example.com${path}`, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
      const text = await response.text();
      return { status: response.status, body: text.startsWith('{') ? JSON.parse(text) : undefined, text, cookies: response.headers.getSetCookie() };
    },
  };
}

/** The status, code and message a call is refused with. */
async function refusal(call: Promise<unknown>): Promise<{ status: number; code: string; detail: string }> {
  try {
    await call;
  } catch (error) {
    if (error instanceof HttpProblem) return { status: error.status, code: error.code, detail: error.message };
    throw error;
  }
  throw new Error('the call was not refused');
}

async function principal(service: IdentityService, token: string): Promise<IdentityPrincipal> {
  const caller = await service.authenticate({ headers: new Headers({ authorization: `Bearer ${token}` }), method: 'GET', url: 'http://api.example.com/' } as never);
  if (!caller) throw new Error('the session signs no one in');
  return caller;
}

for (const kind of databaseKinds) {
  describe(`issueSession and passwords: false on ${kind.name}`, () => {
    test('issueSession starts the session login would, keeps the others and touches no password', async () => {
      const h = await harness(kind);
      const signedIn = await h.withPasswords.login({ login: 'member@example.com', password: PASSWORD });
      const before = await h.store.findCredential(h.memberId);
      for (const service of [h.withPasswords, h.without]) {
        const issued = await service.issueSession(h.memberId);
        expect(Object.keys(issued).sort()).toEqual(Object.keys(signedIn).sort());
        expect(issued.transport).toBe('bearer');
        expect(issued.result).toEqual({ user: signedIn.result.user, expiresAt: signedIn.result.expiresAt, token: issued.token });
        // Either service takes a session the other started.
        for (const api of [h.withPasswords, h.without]) expect((await principal(api, issued.token)).id).toBe(h.memberId);
      }
      const cookie = await h.without.issueSession(h.memberId, 'cookie');
      expect(cookie.transport).toBe('cookie');
      expect(cookie.result.token).toBeUndefined();
      expect(h.without.sessionCookie(cookie.token)).toContain(cookie.token);
      expect((await principal(h.withPasswords, signedIn.token)).id).toBe(h.memberId);
      expect((await h.store.findCredential(h.memberId)).passwordHash).toBe(before.passwordHash);
      expect((await refusal(h.without.issueSession(h.memberId, 'header' as never))).status).toBe(400);
    });

    test('issueSession refuses an unknown, a disabled and a pending user', async () => {
      const h = await harness(kind);
      expect(await refusal(h.without.issueSession(UNKNOWN_USER))).toEqual({ status: 404, code: 'not_found', detail: 'User not found' });
      expect(await refusal(h.without.issueSession('no id'))).toMatchObject({ status: 404, code: 'not_found' });
      await h.store.setDisabled(h.memberId, true, at());
      expect(await refusal(h.without.issueSession(h.memberId))).toEqual({ status: 403, code: 'forbidden', detail: 'The user is disabled' });
      const waits = await h.store.createUser({ login: 'waits@example.com', name: 'Waits', passwordHash: '', at: at(), pending: true });
      expect(await refusal(h.without.issueSession(waits.id))).toMatchObject({ status: 403, code: 'pending_approval' });
    });

    test('issueSession is refused where the auth provider signs users in', async () => {
      const h = await harness(kind);
      const store = Object.create(h.store, { hasExternalIdentities: { value: () => true } }) as SqlIdentityStore;
      const service = new IdentityService({ store, config: CONFIG, signIn: { linkByEmail: false, authenticate: async () => null } });
      expect(await refusal(service.issueSession(h.memberId))).toEqual({
        status: 403,
        code: 'forbidden',
        detail: 'This API issues no session: its auth provider signs its users in',
      });
    });

    test('userOfLogin finds a user by login and no other', async () => {
      const h = await harness(kind);
      expect(await h.without.userOfLogin('member@example.com')).toBe(h.memberId);
      expect(await h.without.userOfLogin('nobody@example.com')).toBeUndefined();
      expect(await h.without.userOfLogin('')).toBeUndefined();
    });

    test('a service without passwords refuses every password, whatever is stored', async () => {
      const h = await harness(kind);
      const caller = await principal(h.without, (await h.without.issueSession(h.adminId)).token);
      const before = await h.store.findCredential(h.memberId);
      const calls = {
        login: () => h.without.login({ login: 'member@example.com', password: PASSWORD }),
        register: () => h.without.register({ login: 'new@example.com', password: PASSWORD }),
        changePassword: () => h.without.changePassword(caller, { current: PASSWORD, password: 'another password' }),
        setUserPassword: () => h.without.setUserPassword(caller, h.memberId, { password: 'another password' }),
        resetPassword: () => h.without.resetPassword(h.memberId, 'another password'),
      };
      for (const [name, call] of Object.entries(calls)) {
        expect({ name, ...(await refusal(call())) }).toEqual({ name, status: 403, code: 'forbidden', detail: NO_PASSWORDS });
      }
      expect((await refusal(h.without.createUser(caller, { login: 'new@example.com', password: PASSWORD }))).status).toBe(400);
      expect(await h.without.userOfLogin('new@example.com')).toBeUndefined();
      expect((await h.store.findCredential(h.memberId)).passwordHash).toBe(before.passwordHash);
      // The other API over the database still takes the password.
      expect((await h.withPasswords.login({ login: 'member@example.com', password: PASSWORD })).result.user.id).toBe(h.memberId);
    });

    test('a password reset over a service without passwords sends no code', async () => {
      const h = await harness(kind);
      const notifier = new Proxy({}, { get: () => () => expect.unreachable('the notifier was used') });
      const reset = passwordReset({ notifier: notifier as never, identity: h.without });
      expect(await refusal(reset.request({ login: 'member@example.com' }))).toMatchObject({ status: 403, detail: NO_PASSWORDS });
      expect(await refusal(reset.complete({ login: 'member@example.com', code: '123456', password: 'another password' }))).toMatchObject({ status: 403, detail: NO_PASSWORDS });
    });

    test('its API serves no route that takes a password, and createUser makes a user with none', async () => {
      const h = await harness(kind);
      const { token } = await h.without.issueSession(h.adminId);
      const names = (service: IdentityService) => identityRoutes(service, { sessions: { register: true }, administration: {} }).map(route => route.name as string);
      const passwords = ['login', 'changePassword', 'register', 'setUserPassword'];
      expect(names(h.without)).toEqual(names(h.withPasswords).filter(name => !passwords.includes(name)));
      for (const name of passwords) {
        expect(identityHandler(h.without, name as never)).toBeUndefined();
        expect(identityHandler(h.withPasswords, name as never)).toBeDefined();
      }
      for (const [method, path] of [
        ['POST', '/auth/login'],
        ['POST', '/auth/register'],
        ['POST', '/auth/password'],
        ['PUT', `/auth/admin/users/${h.memberId}/password`],
      ] as const) {
        expect({ path, status: (await h.send(method, path, { login: 'member@example.com', password: PASSWORD }, token)).status }).toEqual({ path, status: 404 });
      }
      for (const path of ['/auth/me', '/auth/capabilities', '/auth/sessions', '/auth/admin/users']) {
        expect({ path, status: (await h.send('GET', path, undefined, token)).status }).toEqual({ path, status: 200 });
      }

      expect((await h.send('POST', '/auth/admin/users', { login: 'new@example.com', name: 'New', password: PASSWORD }, token)).status).toBe(400);
      const made = await h.send('POST', '/auth/admin/users', { login: 'new@example.com', name: 'New' }, token);
      expect(made.status).toBe(200);
      expect((await h.store.findCredential(made.body.data.id)).passwordHash).toBe('');
      expect(await refusal(h.withPasswords.login({ login: 'new@example.com', password: PASSWORD }))).toMatchObject({ status: 401, code: 'invalid_credentials' });
      expect((await h.without.issueSession(made.body.data.id)).result.user.login).toBe('new@example.com');
      expect((await h.send('POST', '/auth/logout', undefined, token)).status).toBe(200);
      expect((await h.send('GET', '/auth/me', undefined, token)).status).toBe(401);
    });

    test('the consent page has no form, and goes to the sign-in path with a path of its own origin', async () => {
      const named = await harness(kind, { oauth: { signInPath: '/auth/login' } });
      const page = await named.send('GET', '/oauth/consent?request=abc');
      expect(page.status).toBe(200);
      expect(page.text).not.toContain('login-password');
      expect(page.text).not.toContain("'/login'");
      expect(page.text).toContain('"signIn":{"path":"/auth/login","returnTo":"/oauth/consent?request="}');
      expect(page.text).toContain('<a id="sign-in">Sign in</a>');

      const unnamed = await harness(kind, { oauth: {} });
      const plain = await unnamed.send('GET', '/oauth/consent?request=abc');
      expect(plain.text).not.toContain('login-password');
      expect(plain.text).toContain('Sign in to this site, then open this page again.');
      expect(plain.text).toContain('"signIn":{"path":null,"returnTo":"/oauth/consent?request="}');
    });
  });
}

test('issueSession needs no tenant, as login needs none, where role grants are per tenant', async () => {
  const db = await databaseKinds[0]!.open(`${sqliteDDL}\nALTER TABLE "user_role_grant" ADD COLUMN "tenant_id" TEXT;`);
  open.push(db);
  const store = db.store(
    descriptorWith(d => {
      d.roleGrant.columns.tenant = 'tenant_id';
    })
  );
  const service = new IdentityService({ store, config: CONFIG, passwords: false });
  const user = await store.createUser({ login: 'ada@example.com', name: 'Ada', passwordHash: '', at: at() });
  expect((await service.issueSession(user.id)).result.user.id).toBe(user.id);
});

describe('oauth.signInPath', () => {
  test('is a path on the API origin, for a service without passwords', async () => {
    const db = await databaseKinds[0]!.open();
    open.push(db);
    const make = (signInPath: string, passwords = false) => new IdentityService({ store: db.store(), config: CONFIG, passwords, oauth: { signInPath } });
    for (const path of ['/', '/auth/login', '/sign-in/okta']) expect(make(path).oauth!.signInPath).toBe(path);
    for (const path of ['', 'sign-in', '//evil.example.com', '/\\evil.example.com', 'https://evil.example.com', '/a?b=c', '/a#b', '/a b', '/a\n']) {
      expect(() => make(path)).toThrow('signInPath');
    }
    expect(() => make('/auth/login', true)).toThrow('needs passwords: false');
  });

  test('the return path never reads as another host', async () => {
    const db = await databaseKinds[0]!.open();
    open.push(db);
    const { oauth } = new IdentityService({ store: db.store(), config: CONFIG, passwords: false, oauth: {} });
    expect(oauth!.consentSignIn('https://app.example.com//evil.example.com')!.returnTo).toBe('/evil.example.com/oauth/consent?request=');
    expect(oauth!.consentSignIn('https://app.example.com/api/notes')!.returnTo).toBe('/api/notes/oauth/consent?request=');
  });
});
