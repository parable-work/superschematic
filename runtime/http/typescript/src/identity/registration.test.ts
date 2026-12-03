import { afterEach, describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import {
  IdentityService,
  hashPassword,
  mountIdentityRoutes,
  type EmailVerifier,
  type IdentityServiceOptions,
  type RegistrationOptions,
  type SqlIdentityStore,
} from './index';
import { at, databaseKinds, descriptorWith, postgresDDL, sqliteDDL, type TestDatabase } from './fixture.testing';

/*
The registration modes of D81 end to end through Hono's app.request, on each
database the store tests run on, as the Go runtime's registration_test.go
holds them: approval-gated registration (202 and no session, a pending
login refused with its own code, the administrator's pending list and
approveUser), default roles, and the first administrator, two of whom at
once make one. And the login's email identity (#815): register writes it
unverified, a sign-in writes it for a user who has none, and the email
confirmation routes send and check its code through the notifier's
verification functions.
*/

const TEST_CONFIG = { password: { argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 } }, trustedOrigins: ['https://app.example.com'] };
const ADMIN_PASSWORD = 'admin password';
const USER_PASSWORD = 'user password';
const NEW_PASSWORD = 'new user password';

const APPROVAL: RegistrationOptions = { approval: true, defaultRoles: ['member'] };
const FIRST_USER: RegistrationOptions = { approval: true, defaultRoles: ['member'], firstUser: { role: 'admin', permissions: ['identity', 'orders'] } };

interface Reply {
  status: number;
  body: Record<string, any>;
  cookies: string[];
}

interface Harness {
  store: SqlIdentityStore;
  adminId: string;
  memberId: string;
  do(method: string, path: string, body?: unknown, ...headers: string[]): Promise<Reply>;
  login(login: string, password: string): Promise<string>;
}

const open: TestDatabase[] = [];
afterEach(async () => {
  while (open.length > 0) await open.pop()!.close();
});

/** A service with registration over db, and, when seed is true, an admin holding admin (identity, orders) and a member holding none. */
async function harness(db: TestDatabase, registration: RegistrationOptions, seed = true): Promise<Harness> {
  const store = db.store();
  const now = at();
  const service = new IdentityService({ store, config: TEST_CONFIG, now: () => now, registration });
  const app = new Hono();
  mountIdentityRoutes(app, service, { sessions: { register: true }, administration: {} });
  let adminId = '';
  let memberId = '';
  if (seed) {
    const params = service.config.password.argon2;
    const admin = await store.createUser({ login: 'admin@example.com', name: 'Admin', passwordHash: await hashPassword(ADMIN_PASSWORD, params), at: now });
    const member = await store.createUser({ login: 'member@example.com', name: 'Member', passwordHash: await hashPassword(USER_PASSWORD, params), at: now });
    const role = await store.createRole('admin', ['identity', 'orders']);
    await store.grantRole(admin.id, role.id, now);
    adminId = admin.id;
    memberId = member.id;
  }
  const h: Harness = {
    store,
    adminId,
    memberId,
    async do(method, path, body, ...headers) {
      const init: RequestInit = { method, headers: [] as [string, string][] };
      for (let i = 0; i < headers.length; i += 2) (init.headers as [string, string][]).push([headers[i]!, headers[i + 1]!]);
      if (body !== undefined) {
        init.body = JSON.stringify(body);
        (init.headers as [string, string][]).push(['content-type', 'application/json']);
      }
      const response = await app.request(`http://api.example.com${path}`, init);
      const text = await response.text();
      return { status: response.status, body: text === '' ? {} : JSON.parse(text), cookies: response.headers.getSetCookie() };
    },
    async login(login, password) {
      const r = await h.do('POST', '/auth/login', { login, password });
      expect(r.status).toBe(200);
      return r.body.data.token as string;
    },
  };
  return h;
}

function expectReply(r: Reply, status: number, code?: string): void {
  expect({ status: r.status, code: r.body.code }).toEqual({ status, code: code ?? r.body.code });
}

const bearer = (token: string) => ['Authorization', `Bearer ${token}`];
const names = (roles: { name: string }[]) => roles.map(role => role.name);

for (const kind of databaseKinds) {
  describe(`registration on ${kind.name}`, () => {
    const newHarness = async (registration: RegistrationOptions, seed = true) => {
      const db = await kind.open();
      open.push(db);
      return harness(db, registration, seed);
    };

    test('under approval register answers 202 with no session, login is refused as pending, and approval lets the user in with the default roles', async () => {
      const h = await newHarness(APPROVAL);
      for (const session of ['cookie', 'bearer']) {
        const login = `${session}@example.com`;
        const r = await h.do('POST', '/auth/register', { login, name: 'New', password: NEW_PASSWORD, session }, 'Sec-Fetch-Site', 'same-origin');
        expectReply(r, 202);
        expect(r.cookies).toEqual([]);
        expect(r.body.data).toEqual({ pending: true, user: { id: r.body.data.user.id, login, name: 'New' } });
      }

      expectReply(await h.do('POST', '/auth/login', { login: 'bearer@example.com', password: NEW_PASSWORD }), 403, 'pending_approval');
      expectReply(await h.do('POST', '/auth/login', { login: 'bearer@example.com', password: 'wrong password' }), 401, 'invalid_credentials');

      const admin = bearer(await h.login('admin@example.com', ADMIN_PASSWORD));
      const pending = await h.do('GET', '/auth/admin/users?pending=true', undefined, ...admin);
      expectReply(pending, 200);
      expect(pending.body.data.map((u: { login: string }) => u.login)).toEqual(['bearer@example.com', 'cookie@example.com']);
      for (const user of pending.body.data) {
        expect({ pending: user.pending, disabled: user.disabled, roles: names(user.roles) }).toEqual({ pending: true, disabled: false, roles: ['member'] });
      }
      expect((await h.do('GET', '/auth/admin/users?pending=false', undefined, ...admin)).body.data).toHaveLength(2);
      expect((await h.do('GET', '/auth/admin/users', undefined, ...admin)).body.data).toHaveLength(4);
      expectReply(await h.do('GET', '/auth/admin/users?pending=yes', undefined, ...admin), 400, 'bad_request');

      const id = pending.body.data[0].id as string;
      const member = bearer(await h.login('member@example.com', USER_PASSWORD));
      expectReply(await h.do('POST', `/auth/admin/users/${id}/approve`, undefined, ...member), 403, 'forbidden');
      expectReply(await h.do('POST', `/auth/admin/users/${id}/approve`), 401, 'unauthorized');
      const approved = await h.do('POST', `/auth/admin/users/${id}/approve`, undefined, ...admin);
      expectReply(approved, 200);
      expect(approved.body.data.pending).toBe(false);
      expectReply(await h.do('POST', `/auth/admin/users/${id}/approve`, undefined, ...admin), 409, 'not_pending');
      expectReply(await h.do('POST', `/auth/admin/users/${h.adminId}/approve`, undefined, ...admin), 409, 'not_pending');
      expectReply(await h.do('POST', '/auth/admin/users/1aB2cD3eF4gH5iJ6kL7mN8/approve', undefined, ...admin), 404, 'not_found');

      const me = await h.do('GET', '/auth/me', undefined, ...bearer(await h.login('bearer@example.com', NEW_PASSWORD)));
      expect(names(me.body.data.roles)).toEqual(['member']);
      expectReply(await h.do('POST', '/auth/login', { login: 'cookie@example.com', password: NEW_PASSWORD }), 403, 'pending_approval');
    });

    test("approval needs the caller to cover the roles register granted the user", async () => {
      const h = await newHarness(APPROVAL);
      await h.store.createRole('member', ['orders.read']);
      const clerk = await h.store.createRole('clerk', ['identity.users']);
      await h.store.grantRole(h.memberId, clerk.id, at());
      expectReply(await h.do('POST', '/auth/register', { login: 'new@example.com', password: NEW_PASSWORD }), 202);
      const admin = bearer(await h.login('admin@example.com', ADMIN_PASSWORD));
      const id = (await h.do('GET', '/auth/admin/users?pending=true', undefined, ...admin)).body.data[0].id as string;
      const r = await h.do('POST', `/auth/admin/users/${id}/approve`, undefined, ...bearer(await h.login('member@example.com', USER_PASSWORD)));
      expectReply(r, 403, 'forbidden');
      expect(r.body.details.permissions).toEqual(['orders.read']);
    });

    test('open registration signs the user in with the default roles, creating one no role has the name of', async () => {
      const h = await newHarness({ defaultRoles: ['member', 'reader'] });
      await h.store.createRole('reader', ['orders.read']);
      const r = await h.do('POST', '/auth/register', { login: 'new@example.com', password: NEW_PASSWORD });
      expectReply(r, 200);
      expect(r.body.data.pending).toBeUndefined();
      const me = await h.do('GET', '/auth/me', undefined, ...bearer(r.body.data.token));
      expect(names(me.body.data.roles)).toEqual(['member', 'reader']);
      expect(me.body.data.permissions).toEqual(['orders.read']);
    });

    test('the first registrant of a database with no grant is the administrator, signed in; the next waits for them', async () => {
      const h = await newHarness(FIRST_USER, false);
      const first = await h.do('POST', '/auth/register', { login: 'ada@example.com', password: "ada's password" });
      expectReply(first, 200);
      expect(first.body.data.pending).toBe(false);
      expect(first.body.data.expiresAt).toBeString();
      const token = first.body.data.token as string;
      const me = await h.do('GET', '/auth/me', undefined, ...bearer(token));
      expect(names(me.body.data.roles)).toEqual(['admin', 'member']);
      expect(me.body.data.permissions).toEqual(['identity', 'orders']);

      expectReply(await h.do('POST', '/auth/register', { login: 'bob@example.com', password: "bob's password" }), 202);
      expectReply(await h.do('POST', '/auth/login', { login: 'bob@example.com', password: "bob's password" }), 403, 'pending_approval');
      const bob = (await h.do('GET', '/auth/admin/users?pending=true', undefined, ...bearer(token))).body.data;
      expect(bob).toHaveLength(1);
      expectReply(await h.do('POST', `/auth/admin/users/${bob[0].id}/approve`, undefined, ...bearer(token)), 200);
      await h.login('bob@example.com', "bob's password");
    });

    test('a database with a grant has its administrator, so no registrant becomes one', async () => {
      const h = await newHarness(FIRST_USER);
      expectReply(await h.do('POST', '/auth/register', { login: 'eve@example.com', password: "eve's password" }), 202);
    });

    test('registrations that race on an empty database make one administrator', async () => {
      const h = await newHarness(FIRST_USER, false);
      const replies = await Promise.all(
        Array.from({ length: 8 }, (_, i) => h.do('POST', '/auth/register', { login: `racer${i}@example.com`, password: "racer's password" }))
      );
      expect(replies.filter(r => r.status === 200)).toHaveLength(1);
      expect(replies.filter(r => r.status === 202)).toHaveLength(7);
      const users = await h.store.listUsers();
      expect(users.filter(u => u.roles.some(role => role.name === 'admin'))).toHaveLength(1);
    });
  });
}

test('a registration a store cannot write is refused when the service is built', () => {
  const store = {} as SqlIdentityStore;
  expect(() => new IdentityService({ store, registration: { firstUser: { role: 'admin', permissions: [] } } })).toThrow(/needs a role and at least one permission/u);
  expect(() => new IdentityService({ store, registration: { firstUser: { role: 'admin', permissions: ['a..b'] } } })).toThrow(/is not dotted segments/u);
  expect(() => new IdentityService({ store, registration: { defaultRoles: [''] } })).toThrow(/a default role has no name/u);
});

/*
The login's email identity (#815), over a database that declares the
@channelIdentities table, as the sql generator writes it, and a descriptor
that names it, as identitydesc writes one for an email login and a UUID key.
*/

const CHANNEL_IDENTITY_DDL = {
  sqlite: `
CREATE TABLE "channel_identity" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL PRIMARY KEY,
  "kind" TEXT NOT NULL,
  "address" TEXT NOT NULL,
  "principal_kind" TEXT DEFAULT 'user' NOT NULL,
  "principal_table" TEXT,
  "principal" TEXT NOT NULL,
  "trust" TEXT DEFAULT 'unverified' NOT NULL,
  "verified_at" TEXT,
  "code_hash" TEXT,
  "code_purpose" TEXT,
  "code_expires_at" TEXT,
  "code_attempts" INTEGER DEFAULT 0 NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "revoked_at" TEXT,
  "opted_out_at" TEXT
);`,
  postgres: `
CREATE TABLE channel_identity (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  kind TEXT NOT NULL,
  address TEXT NOT NULL,
  principal_kind TEXT DEFAULT 'user' NOT NULL,
  principal_table TEXT,
  principal UUID NOT NULL,
  trust TEXT DEFAULT 'unverified' NOT NULL,
  verified_at TIMESTAMPTZ,
  code_hash TEXT,
  code_purpose TEXT,
  code_expires_at TIMESTAMPTZ,
  code_attempts BIGINT DEFAULT 0 NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  revoked_at TIMESTAMPTZ,
  opted_out_at TIMESTAMPTZ
);`,
};

const withChannelIdentity = descriptorWith(d => {
  d.channelIdentity = {
    table: 'channel_identity',
    columns: {
      id: 'id',
      kind: 'kind',
      address: 'address',
      principalKind: 'principal_kind',
      principal: 'principal',
      trust: 'trust',
      verifiedAt: 'verified_at',
      createdAt: 'created_at',
      revokedAt: 'revoked_at',
    },
  };
});

/** A verifier that stands in for the notifier: it records each code it sends, and verifies the row when given the last one. */
function fakeVerifier(db: TestDatabase) {
  const sent: string[] = [];
  const verifier: EmailVerifier = {
    async startVerification(identity) {
      sent.push(identity);
    },
    async confirmIdentity(identity, code) {
      if (code !== '123456' || sent.at(-1) !== identity) return false;
      const rows = await db.query('SELECT id FROM channel_identity');
      const row = rows.find(r => String(r.id).replaceAll('-', '') !== '' && identityMatches(String(r.id), identity));
      if (!row) return false;
      await db.query(`UPDATE channel_identity SET trust = 'verified' WHERE id = ?`, [String(row.id)]);
      return true;
    },
  };
  return { sent, verifier };
}

/** Whether a row's id, hyphenated in the database, is the identity's wire id (its base62 form, or the same text). */
function identityMatches(dbId: string, wireId: string): boolean {
  if (dbId === wireId) return true;
  const hex = BigInt(`0x${dbId.replaceAll('-', '')}`);
  const alphabet = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';
  let n = 0n;
  for (const ch of wireId) n = n * 62n + BigInt(alphabet.indexOf(ch));
  return n === hex;
}

interface IdentityRow {
  kind: string;
  address: string;
  principal_kind: string;
  principal: string;
  trust: string;
  verified_at: unknown;
  revoked_at: unknown;
}

async function identityRows(db: TestDatabase): Promise<IdentityRow[]> {
  return (await db.query(
    'SELECT kind, address, principal_kind, CAST(principal AS TEXT) AS principal, trust, verified_at, revoked_at FROM channel_identity ORDER BY address'
  )) as unknown as IdentityRow[];
}

for (const kind of databaseKinds) {
  describe(`login email identities on ${kind.name} (#815)`, () => {
    const openWith = async () => {
      const db = await kind.open(kind.name === 'postgres' ? postgresDDL + CHANNEL_IDENTITY_DDL.postgres : sqliteDDL + CHANNEL_IDENTITY_DDL.sqlite);
      open.push(db);
      return db;
    };
    const serve = (db: TestDatabase, store: SqlIdentityStore, options: Partial<IdentityServiceOptions>) => {
      const now = at();
      const service = new IdentityService({ store, config: TEST_CONFIG, now: () => now, apiKeys: true, ...options });
      const app = new Hono();
      mountIdentityRoutes(app, service, { sessions: { register: true } });
      const call = async (method: string, path: string, body?: unknown, token?: string): Promise<Reply> => {
        const headers: [string, string][] = [];
        if (token) headers.push(['Authorization', `Bearer ${token}`]);
        if (body !== undefined) headers.push(['content-type', 'application/json']);
        const response = await app.request(`http://api.example.com${path}`, { method, headers, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
        const text = await response.text();
        // A route the app does not serve answers Hono's plain text 404.
        const json = response.headers.get('content-type')?.includes('json') ?? false;
        return { status: response.status, body: text === '' || !json ? {} : JSON.parse(text), cookies: response.headers.getSetCookie() };
      };
      return { service, call };
    };

    test('register writes the login as an unverified email identity, and a taken login writes none', async () => {
      const db = await openWith();
      const { call } = serve(db, db.store(withChannelIdentity), {});
      const r = await call('POST', '/auth/register', { login: 'Ada@Example.com', password: NEW_PASSWORD });
      expectReply(r, 200);
      expectReply(await call('POST', '/auth/register', { login: 'ada@example.com', password: NEW_PASSWORD }), 409, 'conflict');
      const rows = await identityRows(db);
      expect(rows.map(row => [row.kind, row.address, row.principal_kind, row.trust, row.verified_at ?? null, row.revoked_at ?? null])).toEqual([
        ['email', 'ada@example.com', 'user', 'unverified', null, null],
      ]);
      expect(identityMatches(rows[0]!.principal, r.body.data.user.id)).toBe(true);
    });

    test('trusted writes the identity entered, for a user an administrator creates as for one who registers', async () => {
      const db = await openWith();
      const store = db.store(withChannelIdentity);
      const { service, call } = serve(db, store, { emailConfirmation: 'trusted' });
      expectReply(await call('POST', '/auth/register', { login: 'bob@example.com', password: NEW_PASSWORD }), 200);
      const admin = await store.createRole('admin', ['identity']);
      const params = service.config.password.argon2;
      const root = await store.createUser({ login: 'root@example.com', name: '', passwordHash: await hashPassword(ADMIN_PASSWORD, params), at: at(), identityTrust: 'entered' });
      await store.grantRole(root.id, admin.id, at());
      const p = await service.authenticateToken((await service.login({ login: 'root@example.com', password: ADMIN_PASSWORD })).token, 'bearer');
      await service.createUser(p, { login: 'cy@example.com', password: NEW_PASSWORD });
      const rows = await identityRows(db);
      expect(rows.map(row => [row.address, row.trust, row.verified_at !== null && row.verified_at !== undefined])).toEqual([
        ['bob@example.com', 'entered', true],
        ['cy@example.com', 'entered', true],
        ['root@example.com', 'entered', true],
      ]);
    });

    test('a sign-in writes the identity of a user created before the table was, once', async () => {
      const db = await openWith();
      const before = db.store();
      const params = { memoryKiB: 64, iterations: 1, parallelism: 1 };
      await before.createUser({ login: 'dee@example.com', name: '', passwordHash: await hashPassword(USER_PASSWORD, params), at: at() });
      expect(await identityRows(db)).toEqual([]);
      const { call } = serve(db, db.store(withChannelIdentity), {});
      for (let i = 0; i < 2; i++) expectReply(await call('POST', '/auth/login', { login: 'dee@example.com', password: USER_PASSWORD }), 200);
      expect((await identityRows(db)).map(row => [row.address, row.trust])).toEqual([['dee@example.com', 'unverified']]);
    });

    test('the confirmation routes send a code to the login address and confirm it, and are the caller own', async () => {
      const db = await openWith();
      const { sent, verifier } = fakeVerifier(db);
      const { call } = serve(db, db.store(withChannelIdentity), { emailConfirmation: true, verifier });
      const token = (await call('POST', '/auth/register', { login: 'eve@example.com', password: NEW_PASSWORD })).body.data.token as string;
      expectReply(await call('POST', '/auth/email/code'), 401, 'unauthorized');
      expectReply(await call('POST', '/auth/email/code', undefined, token), 200);
      expect(sent).toHaveLength(1);
      const wrong = await call('POST', '/auth/email/confirm', { code: '000000' }, token);
      expectReply(wrong, 400, 'bad_request');
      expect(wrong.body.errors.code[0].validator).toBe('invalid');
      const empty = await call('POST', '/auth/email/confirm', { code: '' }, token);
      expectReply(empty, 400, 'bad_request');
      expect(empty.body.errors.code[0].validator).toBe('required');
      expect((await identityRows(db))[0]!.trust).toBe('unverified');
      const confirmed = await call('POST', '/auth/email/confirm', { code: '123456' }, token);
      expectReply(confirmed, 200);
      expect(confirmed.body.data).toBe(true);
      expect((await identityRows(db))[0]!.trust).toBe('verified');
      // A verified address is sent nothing more, and confirming it again is true.
      expectReply(await call('POST', '/auth/email/code', undefined, token), 200);
      expect(sent).toHaveLength(1);
      expectReply(await call('POST', '/auth/email/confirm', { code: 'anything' }, token), 200);
      // An API key does not act on its own account.
      const key = (await call('POST', '/auth/keys', { name: 'script' }, token)).body.data.token as string;
      expectReply(await call('POST', '/auth/email/code', undefined, key), 403, 'forbidden');
      expectReply(await call('POST', '/auth/email/confirm', { code: '123456' }, key), 403, 'forbidden');
    });

    test('without emailConfirmation the routes are not served, and a descriptor without the table writes no identity', async () => {
      const db = await openWith();
      const { call } = serve(db, db.store(withChannelIdentity), {});
      const token = (await call('POST', '/auth/register', { login: 'fay@example.com', password: NEW_PASSWORD })).body.data.token as string;
      expect((await call('POST', '/auth/email/code', undefined, token)).status).toBe(404);
      const plain = serve(db, db.store(), { emailConfirmation: true, verifier: fakeVerifier(db).verifier });
      const other = (await plain.call('POST', '/auth/register', { login: 'gus@example.com', password: NEW_PASSWORD })).body.data.token as string;
      expect((await identityRows(db)).map(row => row.address)).toEqual(['fay@example.com']);
      expectReply(await plain.call('POST', '/auth/email/code', undefined, other), 404, 'not_found');
    });
  });
}
